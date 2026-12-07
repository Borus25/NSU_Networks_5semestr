//go:build linux

package main

import (
	"fmt"

	"fyne.io/fyne/v2"
)

type hostedMatchCommands struct {
	addSnake func(int32) error // Вызывать только в UI-потоке.
}

// Результат читает сетевой цикл. Канал буферизован, чтобы UI
// не ждал, если сетевой цикл уже остановился.
func (h *hostedGames) requestAddSnake(id int32) <-chan error {
	result := make(chan error, 1)
	target := h.commands.Load()
	if target == nil {
		result <- fmt.Errorf("нет активного матча")
		return result
	}

	fyne.Do(func() {
		if h.commands.Load() != target {
			result <- fmt.Errorf("матч уже завершён или заменён")
			return
		}
		result <- target.addSnake(id)
	})
	return result
}
