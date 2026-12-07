//go:build linux

package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/netip"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"
	"google.golang.org/protobuf/proto"

	"task4/internal/discovery"
	"task4/internal/localgame"
	pb "task4/internal/protocol"
	"task4/internal/transport"
	"task4/internal/wire"
)

const (
	courseHost = "snakes.ippolitov.me"
	coursePort = 9193
)

type catalogGameKey struct {
	endpoint netip.AddrPort
	name     string
}

type catalogGameSize struct {
	width, height int
}

func keyOf(e discovery.Entry) catalogGameKey {
	return catalogGameKey{endpoint: e.Endpoint, name: e.Name}
}

func main() {
	a := app.New()
	w := a.NewWindow("Змейка по сети")
	w.Resize(fyne.NewSize(900, 440))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w.SetOnClosed(cancel)

	hosted := &hostedGames{}
	viewerJoins := make(chan viewerJoinRequest, 1)

	courseStatus := widget.NewLabel("Сервер курса: разрешаем адрес…")
	catalogStatus := widget.NewLabel("Поиск игр…")
	columns := []string{"Игра", "Источник", "Адрес ведущего", "Участники", "Змейки"}

	// Состояние интерфейса меняется только в UI-потоке.
	var rows []discovery.Entry
	var catalog fyne.CanvasObject
	var selected catalogGameKey
	selectedRow := -1
	watchBusy := false
	searchStopped := false

	table := widget.NewTable(
		func() (int, int) {
			return len(rows) + 1, len(columns)
		},
		func() fyne.CanvasObject {
			label := widget.NewLabel("")
			label.Truncation = fyne.TextTruncateEllipsis
			return label
		},
		func(id widget.TableCellID, obj fyne.CanvasObject) {
			label := obj.(*widget.Label)
			switch {
			case id.Row == 0:
				label.SetText(columns[id.Col])
			case id.Row > 0 && id.Row <= len(rows):
				label.SetText(entryColumn(rows[id.Row-1], id.Col))
			default:
				label.SetText("")
			}
		},
	)
	for col, width := range []float32{210, 145, 180, 110, 90} {
		table.SetColumnWidth(col, width)
	}

	createButton := widget.NewButton("Создать игру", nil)
	watchButton := widget.NewButton("Наблюдать", nil)

	updateButtons := func() {
		if watchBusy {
			createButton.Disable()
		} else {
			createButton.Enable()
		}
		if searchStopped || watchBusy || selectedRow < 0 {
			watchButton.Disable()
		} else {
			watchButton.Enable()
		}
	}

	table.OnSelected = func(id widget.TableCellID) {
		i := id.Row - 1
		selectedRow = -1
		if i >= 0 && i < len(rows) {
			selectedRow = i
			selected = keyOf(rows[i])
		}
		updateButtons()
	}
	table.OnUnselected = func(widget.TableCellID) {
		selectedRow = -1
		updateButtons()
	}

	watchButton.OnTapped = func() {
		if watchBusy || searchStopped ||
			selectedRow < 0 || selectedRow >= len(rows) {
			return
		}
		target := rows[selectedRow]
		if keyOf(target) != selected {
			return
		}
		if target.Source == discovery.Course {
			dialog.ShowInformation(
				"Наблюдение",
				"Этот экран пока поддерживает просмотр только LAN-игр.",
				w,
			)
			return
		}
		if !target.CanView {
			dialog.ShowInformation("Наблюдение", "Нет места для наблюдателя.", w)
			return
		}

		done := make(chan struct{})
		watchBusy = true
		updateButtons()

		stopWatching := func() {
			select {
			case <-done:
				return
			default:
				close(done)
			}
			watchBusy = false
			w.SetContent(catalog)
			updateButtons()
		}

		var board *canvas.Image
		var score *widget.Label

		req := viewerJoinRequest{
			endpoint: target.Endpoint,
			game:     target.Name,
			player:   "Зритель",
			done:     done,
			finish: func(err error) {
				if err == nil || ctx.Err() != nil {
					return
				}
				fyne.Do(func() {
					if ctx.Err() != nil {
						return
					}
					select {
					case <-done:
						return
					default:
					}
					stopWatching()
					dialog.ShowError(err, w)
				})
			},
			draw: func(s localgame.Snapshot) {
				if ctx.Err() != nil {
					return
				}
				fyne.Do(func() {
					if ctx.Err() != nil {
						return
					}
					select {
					case <-done:
						return
					default:
					}

					img := matchFrame(s)
					if board == nil {
						board = canvas.NewImageFromImage(img)
						board.FillMode = canvas.ImageFillContain
						board.ScaleMode = canvas.ImageScalePixels
						board.SetMinSize(fyne.NewSize(300, 240))
						score = widget.NewLabel("")

						back := widget.NewButton("Вернуться в каталог", stopWatching)
						w.Canvas().SetOnTypedKey(nil)
						w.SetContent(container.NewBorder(
							container.NewVBox(
								widget.NewLabel("Наблюдение: "+target.Name),
								score,
							),
							back, nil, nil, board,
						))
					} else {
						board.Image = img
						board.Refresh()
					}

					score.SetText(fmt.Sprintf("Счёт: %d", s.Score))
				})
			},
		}

		select {
		case viewerJoins <- req:
		default:
			stopWatching()
			dialog.ShowInformation("Наблюдение", "Запрос уже в очереди.", w)
		}
	}

	catalog = container.NewBorder(
		container.NewVBox(
			widget.NewLabelWithStyle(
				"Доступные игры",
				fyne.TextAlignLeading,
				fyne.TextStyle{Bold: true},
			),
			courseStatus,
			createButton,
			watchButton,
		),
		catalogStatus, nil, nil, table,
	)
	createButton.OnTapped = func() {
		showCreateGame(w, catalog, cancel, hosted)
	}
	updateButtons()
	w.SetContent(catalog)

	exited := make(chan struct{})
	go func() {
		defer close(exited)
		err := runDiscovery(ctx, hosted, viewerJoins, func(s discovery.BrowserSnapshot) {
			if ctx.Err() != nil {
				return
			}
			fyne.Do(func() {
				if ctx.Err() != nil {
					return
				}
				if selectedRow >= 0 &&
					(selectedRow >= len(s.Games) ||
						keyOf(s.Games[selectedRow]) != selected) {
					selectedRow = -1
					table.UnselectAll()
				}

				rows = s.Games
				table.Refresh()
				updateButtons()
				courseStatus.SetText(courseStatusText(s))
				if len(rows) == 0 {
					catalogStatus.SetText("Пока нет доступных игр")
				} else {
					catalogStatus.SetText(fmt.Sprintf("Записей в каталоге: %d", len(rows)))
				}
			})
		})

		if err != nil && ctx.Err() == nil {
			fyne.Do(func() {
				if ctx.Err() != nil {
					return
				}
				searchStopped = true
				updateButtons()
				courseStatus.SetText("Поиск остановлен")
				catalogStatus.SetText(err.Error())
			})
		}
	}()

	w.ShowAndRun()
	cancel()
	<-exited
}

func runDiscovery(
	ctx context.Context,
	hosted *hostedGames,
	viewerJoins <-chan viewerJoinRequest,
	publish func(discovery.BrowserSnapshot),
) error {
	u, warnings, err := transport.Open()
	if err != nil {
		return err
	}
	defer u.Close()

	for _, warning := range warnings {
		log.Printf("LAN warning: %v", warning)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	resolved := make(chan netip.AddrPort, 1)
	go resolveCourse(ctx, resolved)

	var browser discovery.Browser
	var hostJoins hostViewerJoins
	var hostStates hostStateStream
	var pendingJoin *pendingViewerJoin
	var pendingLeave *pendingViewerLeave
	var pendingSize catalogGameSize
	var viewing *viewerSession
	var nextPublish, nextAnnounce time.Time
	sizes := make(map[catalogGameKey]catalogGameSize)

	var seq int64
	nextSeq := func() int64 {
		n := seq
		seq++
		return n
	}

	// Кнопка закрывает экран сразу. Сетевой цикл сохраняет данные
	// сессии в pendingLeave, прежде чем отбросить viewing.
	takeViewerExit := func(now time.Time) {
		v := viewing
		if v == nil {
			return
		}
		select {
		case <-v.req.done:
			viewing = nil
			p, err := beginViewerLeave(now, nextSeq(), v)
			if err != nil {
				log.Printf("encode viewer Leave: %v", err)
				return
			}
			pendingLeave = p
		default:
		}
	}

	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil

		case ep := <-resolved:
			if err := browser.SetCourse(ep); err != nil {
				log.Printf("course endpoint: %v", err)
			}

		case req, ok := <-viewerJoins:
			if !ok {
				viewerJoins = nil
				continue
			}

			takeViewerExit(time.Now())
			if pendingLeave != nil {
				req.finish(fmt.Errorf(
					"предыдущий выход ещё не подтверждён; повтори попытку",
				))
				continue
			}
			if pendingJoin != nil || viewing != nil {
				req.finish(fmt.Errorf("другой просмотр уже запущен или ожидает ответа"))
				continue
			}

			key := catalogGameKey{endpoint: req.endpoint, name: req.game}
			size, exists := sizes[key]
			if !exists {
				req.finish(fmt.Errorf("нет размеров поля из LAN-анонса игры %q", req.game))
				continue
			}

			p, err := beginViewerJoin(time.Now(), nextSeq(), req)
			if err != nil {
				req.finish(err)
				continue
			}
			pendingJoin, pendingSize = p, size

		case packet, ok := <-u.Incoming():
			if !ok {
				if pendingJoin != nil {
					pendingJoin.req.finish(fmt.Errorf("UDP-поиск остановлен"))
				} else if viewing != nil {
					viewing.req.finish(fmt.Errorf("UDP-поиск остановлен"))
				}
				return fmt.Errorf("UDP input closed")
			}

			msg, err := wire.DecodeDatagram(packet.Data)
			if err != nil {
				continue
			}

			now := time.Now()
			takeViewerExit(now)

			if !packet.Multicast && msg.GetLeave() != nil {
				ack, removed := hostJoins.leave(hosted, packet.From, msg)
				if ack != nil {
					data, err := wire.EncodeDatagram(ack)
					if err == nil {
						err = u.Send(data, packet.From)
					}
					if err != nil {
						log.Printf("viewer Leave ACK to %s: %v", packet.From, err)
					}
				}
				if removed {
					log.Printf("viewer left: endpoint=%s player_id=%d",
						packet.From, msg.GetSenderId())
					hostStates.publish(hosted, &hostJoins, nextSeq, u.Send, true)
					hostStates.forget(packet.From)
				}
				continue
			}

			if p := pendingLeave; p != nil && !packet.Multicast &&
				p.matchesACK(packet.From, msg) {
				log.Printf("viewer Leave confirmed: endpoint=%s player_id=%d",
					packet.From, p.session.playerID)
				pendingLeave = nil
				continue
			}

			if !packet.Multicast &&
				hostStates.acceptACK(now, hosted, &hostJoins, packet.From, msg) {
				continue
			}

			if !packet.Multicast && msg.GetJoin() != nil {
				reply := hostJoins.reply(hosted, packet.From, msg)
				if reply == nil {
					continue
				}
				data, err := wire.EncodeDatagram(reply)
				if err == nil {
					err = u.Send(data, packet.From)
				}
				if err != nil {
					log.Printf("viewer Join ACK to %s: %v", packet.From, err)
					continue
				}

				log.Printf("viewer Join ACK: game=%q endpoint=%s seq=%d player_id=%d",
					reply.GetGameName(), packet.From,
					reply.GetMsgSeq(), reply.GetReceiverId())
				hostStates.publish(hosted, &hostJoins, nextSeq, u.Send, true)
				continue
			}

			if p := pendingJoin; p != nil && !packet.Multicast {
				playerID, matched := wire.MatchViewerJoinACK(
					msg, packet.From, p.req.endpoint, p.req.game, p.seq,
				)
				if matched && msg.GetSenderId() > 0 {
					viewing = &viewerSession{
						req:           p.req,
						masterID:      msg.GetSenderId(),
						playerID:      playerID,
						width:         pendingSize.width,
						height:        pendingSize.height,
						lastOrder:     -1,
						firstDeadline: now.Add(4 * time.Second),
					}
					pendingJoin = nil
					continue
				}
			}

			if v := viewing; v != nil && !packet.Multicast &&
				packet.From == v.req.endpoint &&
				msg.GetProtocolVersion() == 2 &&
				msg.GetGameName() == v.req.game &&
				msg.GetSenderId() == v.masterID &&
				msg.GetState() != nil {

				select {
				case <-v.req.done:
					takeViewerExit(now)
					continue
				default:
				}

				frame, order, err := wire.DecodeViewerFrame(
					msg, v.playerID, v.width, v.height,
				)
				if err != nil {
					log.Printf("viewer StateMsg: %v", err)
					continue
				}

				// Повторный кадр подтверждаем, но не рисуем и не
				// продлеваем им таймаут получения новых кадров.
				ack := &pb.GameMessage{
					MsgSeq:          proto.Int64(msg.GetMsgSeq()),
					ProtocolVersion: proto.Uint32(2),
					GameName:        proto.String(v.req.game),
					SenderId:        proto.Int32(v.playerID),
					ReceiverId:      proto.Int32(v.masterID),
					Type:            &pb.GameMessage_Ack{Ack: &pb.GameMessage_AckMsg{}},
				}
				data, err := wire.EncodeDatagram(ack)
				if err == nil {
					err = u.Send(data, packet.From)
				}
				if err != nil {
					log.Printf("viewer StateMsg ACK: %v", err)
				}

				if order > v.lastOrder {
					v.lastOrder = order
					v.lastFrameAt = now
					v.req.draw(frame)
				}
				continue
			}

			if announcement := msg.GetAnnouncement(); announcement != nil {
				result, accepted := browser.Accept(
					now, packet.From, packet.Multicast, announcement,
				)
				if !accepted {
					continue
				}
				for _, err := range result.Rejected {
					log.Printf("announcement from %s: %v", packet.From, err)
				}

				if packet.Multicast {
					cacheLANGameSizes(
						sizes, packet.From, announcement, browser.Snapshot(now).Games,
					)
				}
			}

		case <-tick.C:
			now := time.Now()
			takeViewerExit(now)

			if p := pendingLeave; p != nil {
				switch {
				case !now.Before(p.deadline):
					log.Printf("viewer Leave not confirmed: %s", p.session.req.endpoint)
					pendingLeave = nil
				case !now.Before(p.retryAt):
					p.retryAt = now.Add(100 * time.Millisecond)
					if err := u.Send(p.data, p.session.req.endpoint); err != nil {
						log.Printf("viewer Leave to %s: %v", p.session.req.endpoint, err)
					}
				}
			}

			if v := viewing; v != nil {
				switch {
				case v.lastOrder < 0 && !now.Before(v.firstDeadline):
					viewing = nil
					v.req.finish(fmt.Errorf("Join подтверждён, но первый кадр не пришёл"))
				case v.lastOrder >= 0 &&
					!v.lastFrameAt.IsZero() &&
					now.Sub(v.lastFrameAt) >= 7*time.Second:
					viewing = nil
					v.req.finish(fmt.Errorf(
						"от ведущего %s не было новых кадров 7 секунд",
						v.req.endpoint,
					))
				}
			}

			if p := pendingJoin; p != nil {
				switch {
				case !now.Before(p.deadline):
					pendingJoin = nil
					p.req.finish(fmt.Errorf(
						"ведущий %s не подтвердил Join за 3 секунды",
						p.req.endpoint,
					))
				case !now.Before(p.retryAt):
					p.retryAt = now.Add(100 * time.Millisecond)
					if err := u.Send(p.data, p.req.endpoint); err != nil {
						log.Printf("viewer Join to %s: %v", p.req.endpoint, err)
					}
				}
			}

			viewersChanged := hostJoins.expire(now, hosted)
			if viewersChanged {
				// recent может содержать записи даже после ACK последнего кадра,
				// когда соответствующей записи в sent уже нет.
				for endpoint := range hostStates.recent {
					if _, active := hostJoins.ids[endpoint]; !active {
						hostStates.forget(endpoint)
					}
				}
				log.Printf("viewer timeout: active viewers=%d", len(hostJoins.ids))
			}

			if game := hosted.active.Load(); game == nil {
				nextAnnounce = time.Time{}
			} else if !now.Before(nextAnnounce) {
				nextAnnounce = now.Add(time.Second)
				outgoing := proto.Clone(game).(*pb.GameAnnouncement)
				outgoing.Players = hostJoins.playersWithViewers(
					outgoing, hosted.generation.Load(),
				)

				data, err := wire.EncodeDatagram(wire.NewAnnouncement(nextSeq(), outgoing))
				if err != nil {
					log.Printf("encode hosted announcement: %v", err)
				} else {
					for _, err := range u.Announce(data) {
						log.Printf("broadcast hosted game: %v", err)
					}
				}
			}

			// Сначала публикуем новый кадр, если он есть. Только потом
			// повторяем неподтверждённый, чтобы не пересылать вытесненный снимок.
			hostStates.publish(hosted, &hostJoins, nextSeq, u.Send, viewersChanged)
			hostStates.retry(now, hosted, &hostJoins, u.Send)

			if _, err := browser.Poll(now, nextSeq, u.Send); err != nil {
				log.Printf("course poll: %v", err)
			}
			if !now.Before(nextPublish) {
				s := browser.Snapshot(now)
				pruneGameSizes(sizes, s.Games)
				publish(s)
				nextPublish = now.Add(500 * time.Millisecond)
			}
		}
	}
}

func cacheLANGameSizes(
	sizes map[catalogGameKey]catalogGameSize,
	from netip.AddrPort,
	announcement *pb.GameMessage_AnnouncementMsg,
	live []discovery.Entry,
) {
	for _, game := range announcement.GetGames() {
		cfg := game.GetConfig()
		if cfg == nil {
			continue
		}
		width, height := int(cfg.GetWidth()), int(cfg.GetHeight())
		if width < 10 || width > 100 || height < 10 || height > 100 {
			continue
		}

		key := catalogGameKey{endpoint: from, name: game.GetGameName()}
		for _, e := range live {
			if e.Source != discovery.Course && keyOf(e) == key {
				sizes[key] = catalogGameSize{width: width, height: height}
				break
			}
		}
	}
}

func pruneGameSizes(
	sizes map[catalogGameKey]catalogGameSize,
	live []discovery.Entry,
) {
	keep := make(map[catalogGameKey]struct{}, len(live))
	for _, e := range live {
		if e.Source != discovery.Course {
			keep[keyOf(e)] = struct{}{}
		}
	}
	for key := range sizes {
		if _, ok := keep[key]; !ok {
			delete(sizes, key)
		}
	}
}

func resolveCourse(ctx context.Context, out chan<- netip.AddrPort) {
	for {
		query, cancel := context.WithTimeout(ctx, 2*time.Second)
		ips, err := net.DefaultResolver.LookupNetIP(query, "ip4", courseHost)
		cancel()

		if ctx.Err() != nil {
			return
		}
		if err == nil && len(ips) > 0 {
			ep := netip.AddrPortFrom(ips[0].Unmap(), coursePort)
			select {
			case out <- ep:
			case <-ctx.Done():
			}
			return
		}

		log.Printf("course DNS: no IPv4 address (err=%v); retrying in 5s", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func courseStatusText(s discovery.BrowserSnapshot) string {
	switch {
	case s.CourseResponding:
		return "Сервер курса: отвечает по UDP"
	case s.CourseResolved:
		return "Сервер курса: адрес известен, свежего ответа нет"
	default:
		return "Сервер курса: IPv4-адрес ещё не получен"
	}
}

func entryColumn(e discovery.Entry, col int) string {
	switch col {
	case 0:
		return e.Name
	case 1:
		if e.Source == discovery.Course {
			return "Сервер курса"
		}
		return "Локальная сеть"
	case 2:
		return e.Endpoint.String()
	case 3:
		return fmt.Sprintf("%d/6", e.Players)
	case 4:
		return fmt.Sprintf("%d/4", e.Snakes)
	default:
		return ""
	}
}
