//go:build linux

package main

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"sort"
	"strconv"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"
	"google.golang.org/protobuf/proto"

	"task4/internal/discovery"
	"task4/internal/game"
	pb "task4/internal/protocol"
)

func main() {
	a := app.New()
	w := a.NewWindow("Змейка — протокол v2")
	w.Resize(fyne.NewSize(1000, 720))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	input := make(chan command, 64)
	output := make(chan screen, 1)
	send := func(c command) bool {
		select {
		case input <- c:
			return true
		default:
			dialog.ShowInformation("Подождите", "Очередь команд занята", w)
			return false
		}
	}
	go run(ctx, input, output)
	player := widget.NewEntry()
	player.SetText("Игрок")
	info := widget.NewLabel("Поиск LAN и сервера курса…")
	rows := []discovery.Entry{}
	selected := -1
	var selectedKey discovery.Key
	list := widget.NewList(func() int { return len(rows) }, func() fyne.CanvasObject { return widget.NewLabel("") }, func(id widget.ListItemID, obj fyne.CanvasObject) {
		e := rows[id]
		source := "LAN"
		if e.Source == discovery.Course {
			source = "COURSE"
		}
		obj.(*widget.Label).SetText(fmt.Sprintf("%s | %s | %s | участники %d/6 | змейки %d/4", e.Name, source, e.Endpoint, e.Players, e.Snakes))
	})
	list.OnSelected = func(id widget.ListItemID) {
		if id < 0 || id >= len(rows) {
			return
		}
		selected = id
		selectedKey = rows[id].Key
	}
	list.OnUnselected = func(widget.ListItemID) { selected = -1 }
	join := func(status pb.PlayerStatus) {
		if selected < 0 || selected >= len(rows) {
			dialog.ShowInformation("Игра", "Выбери игру в каталоге", w)
			return
		}
		e := rows[selected]
		if e.Key != selectedKey {
			return
		}
		if !validName(player.Text, 24) {
			dialog.ShowError(fmt.Errorf("имя: 1–24 байта UTF-8"), w)
			return
		}
		if (status == pb.PlayerStatus_PLAYING && !e.CanPlay) || (status == pb.PlayerStatus_VIEWING && !e.CanView) {
			dialog.ShowInformation("Игра", "Объявление не разрешает такой вход. Дождись обновления каталога.", w)
			return
		}
		cfg := &pb.GameConfig{Width: proto.Int32(e.Width), Height: proto.Int32(e.Height), FoodStatic: proto.Int32(e.FoodStatic), StateDelayMs: proto.Int32(e.StateDelayMS)}
		send(command{lan: e.Source == discovery.LAN, kind: "join", ep: e.Endpoint, name: e.Name, player: player.Text, cfg: cfg, status: status})
	}
	create := widget.NewButton("Создать LAN-игру", func() {
		name := widget.NewEntry()
		name.SetText("Моя игра")
		width := widget.NewEntry()
		width.SetText("40")
		height := widget.NewEntry()
		height.SetText("30")
		food := widget.NewEntry()
		food.SetText("1")
		delay := widget.NewEntry()
		delay.SetText("250")
		fields := []*widget.FormItem{widget.NewFormItem("Имя игры", name), widget.NewFormItem("Ширина", width), widget.NewFormItem("Высота", height), widget.NewFormItem("Запас еды", food), widget.NewFormItem("Ход, мс", delay)}
		dialog.ShowForm("Создать игру", "Создать", "Отмена", fields, func(ok bool) {
			if !ok {
				return
			}
			values := make([]int64, 4)
			for i, e := range []*widget.Entry{width, height, food, delay} {
				v, err := strconv.ParseInt(strings.TrimSpace(e.Text), 10, 32)
				if err != nil {
					dialog.ShowError(err, w)
					return
				}
				values[i] = v
			}
			cfg := &pb.GameConfig{Width: proto.Int32(int32(values[0])), Height: proto.Int32(int32(values[1])), FoodStatic: proto.Int32(int32(values[2])), StateDelayMs: proto.Int32(int32(values[3]))}
			if !configOK(cfg) || !validName(name.Text, 32) || !validName(player.Text, 24) {
				dialog.ShowError(fmt.Errorf("проверь имена, размеры 10..100, еду 0..10 и ход 100..3000 мс"), w)
				return
			}
			send(command{kind: "create", name: name.Text, player: player.Text, cfg: cfg})
		}, w)
	})
	server := widget.NewButton("Создать игру на сервере курса", func() {
		name := widget.NewEntry()
		name.SetText("my server game")
		dialog.ShowForm("Имя новой серверной игры", "Создать / войти", "Отмена", []*widget.FormItem{widget.NewFormItem("Имя игры", name)}, func(ok bool) {
			if !ok {
				return
			}
			if !validName(name.Text, 32) || !validName(player.Text, 24) {
				dialog.ShowError(fmt.Errorf("некорректное имя"), w)
				return
			}
			send(command{kind: "server", name: name.Text, player: player.Text, status: pb.PlayerStatus_PLAYING})
		}, w)
	})
	play := widget.NewButton("Играть", func() { join(pb.PlayerStatus_PLAYING) })
	view := widget.NewButton("Наблюдать", func() { join(pb.PlayerStatus_VIEWING) })
	catalog := container.NewBorder(container.NewVBox(widget.NewLabel("Единый каталог игр"), widget.NewForm(widget.NewFormItem("Имя игрока", player)), container.NewHBox(create, server, play, view, widget.NewButton("Отменить подключение", func() { send(command{kind: "leave"}) }))), nil, nil, nil, list)
	board := canvas.NewImageFromImage(image.NewRGBA(image.Rect(0, 0, 40, 30)))
	board.FillMode = canvas.ImageFillContain
	board.ScaleMode = canvas.ImageScalePixels
	board.SetMinSize(fyne.NewSize(480, 360))
	title := widget.NewLabel("")
	roster := container.NewVBox()
	foodInfo := widget.NewLabel("")
	playAgain := widget.NewButton("Играть / вернуться", func() { send(command{kind: "status", status: pb.PlayerStatus_PLAYING}) })
	watch := widget.NewButton("Смотреть / прекратить играть", func() { send(command{kind: "status", status: pb.PlayerStatus_VIEWING}) })
	leave := widget.NewButton("Выйти из игры", func() { send(command{kind: "leave"}) })
	invite := widget.NewButton("Пригласить серверного робота", func() { send(command{kind: "invite"}) })
	matchScreen := container.NewBorder(container.NewVBox(title, foodInfo), container.NewVBox(widget.NewLabel("Стрелки / WASD"), container.NewHBox(playAgain, watch, leave, invite)), container.NewVScroll(roster), nil, board)
	content := container.NewStack(catalog)
	w.SetContent(container.NewBorder(nil, info, nil, nil, content))
	w.Canvas().SetOnTypedKey(func(e *fyne.KeyEvent) {
		if e.Name == fyne.KeyF9 {
			send(command{kind: "ghost"})
			return
		}

		var d game.Direction
		switch e.Name {
		case fyne.KeyUp, fyne.KeyW:
			d = game.Up
		case fyne.KeyDown, fyne.KeyS:
			d = game.Down
		case fyne.KeyLeft, fyne.KeyA:
			d = game.Left
		case fyne.KeyRight, fyne.KeyD:
			d = game.Right
		default:
			return
		}
		send(command{kind: "steer", dir: d})
	})
	quitting := false
	w.SetCloseIntercept(func() {
		if !quitting {
			quitting = send(command{kind: "quit"})
		}
	})
	go func() {
		for next := range output {
			state := next
			fyne.DoAndWait(func() {
				info.SetText(state.Info)
				if state.Error != "" {
					dialog.ShowError(fmt.Errorf("%s", state.Error), w)
				}
				rows = state.Rows
				selected = -1
				for i, e := range rows {
					if e.Key == selectedKey {
						selected = i
					}
				}
				list.Refresh()
				if state.State == nil || state.State.Order < 0 {
					content.Objects = []fyne.CanvasObject{catalog}
					content.Refresh()
					if state.Busy {
						create.Disable()
						server.Disable()
						play.Disable()
						view.Disable()
					} else {
						create.Enable()
						server.Enable()
						play.Enable()
						view.Enable()
					}
				} else {
					s := state.State
					colors := rosterColors(s.Game.Players, state.Me)
					content.Objects = []fyne.CanvasObject{matchScreen}
					content.Refresh()
					title.SetText(state.Name)
					foodInfo.SetText(fmt.Sprintf("Еда: фактически %d, цель %d | состояние %d", len(s.Game.Food), s.Game.FoodTarget, s.Order))
					players := append([]game.Player(nil), s.Game.Players...)
					sort.Slice(players, func(i, j int) bool {
						if players[i].Score != players[j].Score {
							return players[i].Score > players[j].Score
						}
						return players[i].ID < players[j].ID
					})

					rows := make([]fyne.CanvasObject, 0, len(players))
					for _, p := range players {
						peer := s.Peers[p.ID]
						status := "VIEWING"
						if p.Status == game.Playing {
							status = "PLAYING"
						}
						mark := ""
						if p.ID == state.Me {
							mark = " (вы)"
							if p.Status == game.Playing {
								playAgain.Disable()
								watch.Enable()
							} else {
								playAgain.Enable()
								watch.Disable()
							}
						}
						dotColor := color.Color(color.Transparent)
						if p.Status == game.Playing {
							dotColor = colors[p.ID]
						}
						dot := canvas.NewCircle(dotColor)
						dot.StrokeColor = colors[p.ID]
						dot.StrokeWidth = 2
						badge := container.NewGridWrap(fyne.NewSize(12, 12), dot)
						label := widget.NewLabel(fmt.Sprintf(
							"%s%s\nID %d | %s\n%s | очки %d",
							p.Name, mark, p.ID, peer.Role.String(), status, p.Score,
						))
						rows = append(rows, container.NewHBox(badge, label))
					}
					roster.Objects = rows
					roster.Refresh()
					if peer, ok := s.Peers[state.Me]; ok && peer.Role == pb.NodeRole_MASTER {
						invite.Enable()
					} else {
						invite.Disable()
					}
					board.Image = render(s.Game, colors)
					board.Refresh()
				}
				if state.Exit {
					w.SetCloseIntercept(nil)
					a.Quit()
				}
			})
		}
	}()
	w.ShowAndRun()
	cancel()
}

func rosterColors(players []game.Player, me game.PlayerID) map[game.PlayerID]color.RGBA {
	otherIDs := make([]game.PlayerID, 0, len(players))
	for _, p := range players {
		if p.ID != me {
			otherIDs = append(otherIDs, p.ID)
		}
	}
	sort.Slice(otherIDs, func(i, j int) bool {
		return otherIDs[i] < otherIDs[j]
	})

	palette := [...]color.RGBA{
		{R: 70, G: 140, B: 230, A: 255},  // синий
		{R: 218, G: 151, B: 48, A: 255},  // янтарный
		{R: 171, G: 101, B: 220, A: 255}, // фиолетовый
		{R: 231, G: 111, B: 174, A: 255}, // розовый
		{R: 62, G: 190, B: 205, A: 255},  // бирюзовый
	}

	colors := make(map[game.PlayerID]color.RGBA, len(players))
	colors[me] = color.RGBA{R: 45, G: 166, B: 95, A: 255}
	for i, id := range otherIDs {
		colors[id] = palette[i]
	}
	return colors
}

func render(s game.Snapshot, colors map[game.PlayerID]color.RGBA) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, s.Width, s.Height))
	for y := 0; y < s.Height; y++ {
		for x := 0; x < s.Width; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 28, G: 32, B: 38, A: 255})
		}
	}
	for _, p := range s.Food {
		img.SetRGBA(p.X, p.Y, color.RGBA{R: 240, G: 87, B: 72, A: 255})
	}
	for _, snake := range s.Snakes {
		c := colors[snake.PlayerID]
		for i, p := range snake.Body {
			pixel := c
			if i == 0 {
				pixel.R = uint8((int(c.R) + 255) / 2)
				pixel.G = uint8((int(c.G) + 255) / 2)
				pixel.B = uint8((int(c.B) + 255) / 2)
			}
			img.SetRGBA(p.X, p.Y, pixel)
		}
	}
	occupied := make(map[game.Cell]int)
	for _, snake := range s.Snakes {
		for _, cell := range snake.Body {
			occupied[cell]++
		}
	}
	for cell, count := range occupied {
		if count > 1 {
			img.SetRGBA(cell.X, cell.Y, color.RGBA{R: 220, G: 95, B: 245, A: 255})
		}
	}
	return img
}
