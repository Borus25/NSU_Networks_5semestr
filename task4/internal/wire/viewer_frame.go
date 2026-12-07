package wire

import (
	"fmt"

	"task4/internal/localgame"
	pb "task4/internal/protocol"
)

func DecodeViewerFrame(
	msg *pb.GameMessage, viewerID int32, width, height int,
) (localgame.Snapshot, int32, error) {
	state := msg.GetState().GetState()
	if state == nil || state.StateOrder == nil || state.GetStateOrder() < 0 ||
		viewerID <= 0 || msg.GetReceiverId() != viewerID ||
		!validBoard(width, height) {
		return localgame.Snapshot{}, 0, fmt.Errorf("некорректный StateMsg")
	}

	viewerFound := false
	for _, p := range state.GetPlayers().GetPlayers() {
		if p.GetId() == viewerID && p.GetStatus() == pb.PlayerStatus_VIEWING {
			viewerFound = true
			break
		}
	}
	if !viewerFound {
		return localgame.Snapshot{}, 0, fmt.Errorf("наблюдателя нет в GameState")
	}

	out := localgame.Snapshot{Width: width, Height: height}
	snakes := state.GetSnakes()
	switch len(snakes) {
	case 0:
		// Кадр без змейки можно отобразить как пустое поле с едой.
	case 1:
		body, err := DecodeSnakeBody(snakes[0], width, height)
		if err != nil {
			return localgame.Snapshot{}, 0, err
		}
		out.Body, out.Alive = body, true
		for _, p := range state.GetPlayers().GetPlayers() {
			if p.GetId() == snakes[0].GetPlayerId() {
				out.Score = int(p.GetScore())
				break
			}
		}
	default:
		return localgame.Snapshot{}, 0, fmt.Errorf(
			"этот экран пока поддерживает только одну змейку",
		)
	}

	for _, p := range state.GetFoods() {
		if p == nil {
			return localgame.Snapshot{}, 0, fmt.Errorf("пустая координата еды")
		}
		cell := localgame.Point{X: int(p.GetX()), Y: int(p.GetY())}
		if !onBoard(cell, width, height) {
			return localgame.Snapshot{}, 0, fmt.Errorf("еда вне поля: %v", cell)
		}
		out.Food = append(out.Food, cell)
	}

	return out, state.GetStateOrder(), nil
}
