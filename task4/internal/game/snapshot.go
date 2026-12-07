package game

import "sort"

type SnakeSnapshot struct {
	PlayerID PlayerID
	Dir      Direction
	Body     []Cell // Head first, tail last.
}

type Snapshot struct {
	Width, Height int

	FoodStatic int
	FoodTarget int
	Food       []Cell

	NextPlayerID PlayerID
	Players      []Player
	Snakes       []SnakeSnapshot
}

// Snapshot returns a detached copy of the current match state.
// Call it from the goroutine that owns the match.
func (m *Match) Snapshot() Snapshot {
	s := Snapshot{
		Width:        m.board.width,
		Height:       m.board.height,
		FoodStatic:   m.foodStatic,
		FoodTarget:   m.FoodTarget(),
		NextPlayerID: m.nextPlayerID,
		Players:      make([]Player, 0, len(m.players)),
		Snakes:       make([]SnakeSnapshot, 0, len(m.snakes)),
		Food:         make([]Cell, 0, len(m.food)),
	}

	for _, player := range m.players {
		s.Players = append(s.Players, player)
	}
	sort.Slice(s.Players, func(i, j int) bool {
		return s.Players[i].ID < s.Players[j].ID
	})

	for _, player := range s.Players {
		snake, ok := m.snakes[player.ID]
		if !ok {
			continue
		}
		s.Snakes = append(s.Snakes, SnakeSnapshot{
			PlayerID: player.ID,
			Dir:      snake.Dir,
			Body:     append([]Cell(nil), snake.Body...),
		})
	}

	for cell := range m.food {
		s.Food = append(s.Food, cell)
	}
	sort.Slice(s.Food, func(i, j int) bool {
		a, b := s.Food[i], s.Food[j]
		if a.Y != b.Y {
			return a.Y < b.Y
		}
		return a.X < b.X
	})

	return s
}
