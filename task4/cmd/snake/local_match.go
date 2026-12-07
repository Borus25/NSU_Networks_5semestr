//go:build linux

package main

import (
	"fmt"
	"image"
	"image/color"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"

	"task4/internal/localgame"
)

func showCreateGame(
	w fyne.Window,
	catalog fyne.CanvasObject,
	catalogOnClosed func(),
	hosted *hostedGames,
) {
	entry := func(value string) *widget.Entry {
		e := widget.NewEntry()
		e.SetText(value)
		return e
	}

	playerName := entry("Игрок")
	gameName := entry("Моя игра")
	width := entry("40")
	height := entry("30")
	food := entry("1")
	delay := entry("1000")

	fields := []*widget.FormItem{
		widget.NewFormItem("Имя игрока", playerName),
		widget.NewFormItem("Имя игры", gameName),
		widget.NewFormItem("Ширина", width),
		widget.NewFormItem("Высота", height),
		widget.NewFormItem("Статическая еда", food),
		widget.NewFormItem("Ход, мс", delay),
	}

	form := dialog.NewForm("Создать игру", "Начать", "Отмена", fields, func(ok bool) {
		if !ok {
			return
		}

		player := strings.TrimSpace(playerName.Text)
		name := strings.TrimSpace(gameName.Text)
		if !validMatchName(player, 24) || !validMatchName(name, 32) {
			dialog.ShowError(fmt.Errorf(
				"имя игрока должно занимать 1–24 байта UTF-8, имя игры — 1–32 байта",
			), w)
			return
		}

		var values [4]int
		for i, field := range []*widget.Entry{width, height, food, delay} {
			n, err := strconv.Atoi(strings.TrimSpace(field.Text))
			if err != nil {
				dialog.ShowError(fmt.Errorf(
					"«%s»: введите целое число", fields[i+2].Text,
				), w)
				return
			}
			values[i] = n
		}

		// Проверяем до преобразования в Duration, чтобы избежать переполнения.
		if values[3] < 100 || values[3] > 3000 {
			dialog.ShowError(fmt.Errorf(
				"интервал хода должен быть от 100 до 3000 мс",
			), w)
			return
		}

		cfg := localgame.Config{
			Width:      values[0],
			Height:     values[1],
			FoodStatic: values[2],
			Tick:       time.Duration(values[3]) * time.Millisecond,
		}

		match, err := localgame.New(cfg)
		if err != nil {
			dialog.ShowError(err, w)
			return
		}

		showLocalMatch(w, catalog, catalogOnClosed, name, player, match, cfg, hosted)
	}, w)

	form.Show()
	size := form.MinSize()
	if size.Width < 460 {
		size.Width = 460
	}
	form.Resize(size)
}

func validMatchName(s string, maxBytes int) bool {
	return s != "" && len(s) <= maxBytes && utf8.ValidString(s)
}

func showLocalMatch(
	w fyne.Window,
	catalog fyne.CanvasObject,
	catalogOnClosed func(),
	name, player string,
	match *localgame.Match,
	cfg localgame.Config,
	hosted *hostedGames,
) {
	initial := match.Snapshot()
	board := canvas.NewImageFromImage(hostedMatchFrame(match.SnapshotAll()))
	board.FillMode = canvas.ImageFillContain
	board.ScaleMode = canvas.ImageScalePixels
	board.SetMinSize(fyne.NewSize(300, 240))

	score := widget.NewLabel("")
	draw := func(s localgame.Snapshot) {
		status := fmt.Sprintf("%s — счёт: %d", player, s.Score)
		if !s.Alive {
			status += " — игра окончена"
		}
		hosted.update(name, player, cfg, s)
		score.SetText(status)
		board.Image = hostedMatchFrame(match.SnapshotAll())
		board.Refresh()
	}
	draw(initial)

	hosted.commands.Store(&hostedMatchCommands{
		addSnake: func(id int32) error {
			if err := match.AddSnake(id); err != nil {
				return err
			}
			draw(match.Snapshot())
			return nil
		},
	})

	// Состояние матча и stopped доступны только из UI-потока.
	// Таймер передаёт в него не больше одного ожидающего хода.
	done := make(chan struct{})
	pending := make(chan struct{}, 1)
	stopped := false

	stop := func() {
		if stopped {
			return
		}
		hosted.clear()
		stopped = true
		close(done)
		w.Canvas().SetOnTypedKey(nil)
	}

	back := widget.NewButton("Завершить матч", func() {
		stop()
		w.SetOnClosed(catalogOnClosed)
		w.SetContent(catalog)
	})

	w.SetContent(container.NewBorder(
		container.NewVBox(widget.NewLabel(name), score),
		container.NewVBox(
			widget.NewLabel("Управление: стрелки или WASD"),
			back,
		),
		nil, nil,
		board,
	))

	w.Canvas().SetOnTypedKey(func(e *fyne.KeyEvent) {
		switch e.Name {
		case fyne.KeyUp, fyne.KeyW:
			match.Steer(localgame.Up)
		case fyne.KeyDown, fyne.KeyS:
			match.Steer(localgame.Down)
		case fyne.KeyLeft, fyne.KeyA:
			match.Steer(localgame.Left)
		case fyne.KeyRight, fyne.KeyD:
			match.Steer(localgame.Right)
		}
	})

	w.SetOnClosed(func() {
		stop()
		if catalogOnClosed != nil {
			catalogOnClosed()
		}
	})

	go func() {
		timer := time.NewTicker(cfg.Tick)
		defer timer.Stop()

		for {
			select {
			case <-done:
				return

			case <-timer.C:
				select {
				case pending <- struct{}{}:
					fyne.Do(func() {
						defer func() { <-pending }()
						if stopped {
							return
						}

						match.Step()
						s := match.Snapshot()
						draw(s)
						if !s.Alive {
							stop()
						}
					})
				default:
					// Предыдущий ход ещё не обработан.
				}
			}
		}
	}()
}

func matchFrame(s localgame.Snapshot) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, s.Width, s.Height))

	background := color.RGBA{R: 28, G: 32, B: 38, A: 255}
	food := color.RGBA{R: 240, G: 87, B: 72, A: 255}
	body := color.RGBA{R: 45, G: 166, B: 95, A: 255}
	head := color.RGBA{R: 139, G: 242, B: 143, A: 255}

	for y := 0; y < s.Height; y++ {
		for x := 0; x < s.Width; x++ {
			img.SetRGBA(x, y, background)
		}
	}

	for _, p := range s.Food {
		img.SetRGBA(p.X, p.Y, food)
	}

	for i, p := range s.Body {
		c := body
		if i == 0 {
			c = head
		}
		img.SetRGBA(p.X, p.Y, c)
	}

	return img
}

func hostedMatchFrame(s localgame.MatchSnapshot) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, s.Width, s.Height))

	background := color.RGBA{R: 28, G: 32, B: 38, A: 255}
	food := color.RGBA{R: 240, G: 87, B: 72, A: 255}
	guestColors := [...]color.RGBA{
		{R: 70, G: 140, B: 230, A: 255},
		{R: 218, G: 151, B: 48, A: 255},
		{R: 171, G: 101, B: 220, A: 255},
	}

	for y := 0; y < s.Height; y++ {
		for x := 0; x < s.Width; x++ {
			img.SetRGBA(x, y, background)
		}
	}
	for _, p := range s.Food {
		img.SetRGBA(p.X, p.Y, food)
	}

	for _, snake := range s.Snakes {
		if !snake.Alive {
			continue
		}

		body := color.RGBA{R: 45, G: 166, B: 95, A: 255}
		if snake.PlayerID != localgame.HostPlayerID {
			i := int(snake.PlayerID-2) % len(guestColors)
			body = guestColors[i]
		}

		head := color.RGBA{
			R: uint8((int(body.R) + 255) / 2),
			G: uint8((int(body.G) + 255) / 2),
			B: uint8((int(body.B) + 255) / 2),
			A: 255,
		}
		for i, p := range snake.Body {
			c := body
			if i == 0 {
				c = head
			}
			img.SetRGBA(p.X, p.Y, c)
		}
	}
	return img
}
