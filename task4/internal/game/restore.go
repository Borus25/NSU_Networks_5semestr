package game

import (
	"fmt"
	"math"
	"math/rand"
)

// RestoreMatch restores a detached snapshot. Network topology is validated by wire.DecodeState.
func RestoreMatch(s Snapshot, rng *rand.Rand) (*Match, error) {
	b, err := NewBoard(s.Width, s.Height)
	if err != nil {
		return nil, err
	}
	m, err := NewMatch(b, s.FoodStatic, rng)
	if err != nil {
		return nil, err
	}
	if s.NextPlayerID <= 0 || len(s.Players) == 0 || len(s.Players) > MaxPlayers || len(s.Snakes) > MaxSnakes || len(s.Food) > s.FoodStatic+MaxSnakes {
		return nil, fmt.Errorf("invalid snapshot counters")
	}
	m.nextPlayerID = s.NextPlayerID
	for _, p := range s.Players {
		if p.ID <= 0 || p.ID >= s.NextPlayerID || !validPlayerName(p.Name) || p.Score < 0 || (p.Status != Playing && p.Status != Viewing) {
			return nil, fmt.Errorf("invalid player")
		}
		if _, ok := m.players[p.ID]; ok {
			return nil, fmt.Errorf("duplicate player")
		}
		m.players[p.ID] = p
	}
	used := make(map[Cell]bool)
	for _, s := range s.Snakes {
		p, ok := m.players[s.PlayerID]
		if !ok || p.Status != Playing || len(s.Body) < 2 || len(s.Body) > MaxSnakeLength || s.Dir < Up || s.Dir > Right {
			return nil, fmt.Errorf("invalid snake")
		}
		if _, ok := m.snakes[s.PlayerID]; ok {
			return nil, fmt.Errorf("duplicate snake")
		}
		head, _ := b.Next(s.Body[1], s.Dir)
		if head != s.Body[0] {
			return nil, fmt.Errorf("invalid head direction")
		}
		for i, c := range s.Body {
			if b.Wrap(c) != c || used[c] {
				return nil, fmt.Errorf("invalid occupied cell")
			}
			if i > 0 {
				adjacent := false
				for d := Up; d <= Right; d++ {
					n, _ := b.Next(s.Body[i-1], d)
					if n == c {
						adjacent = true
					}
				}
				if !adjacent {
					return nil, fmt.Errorf("nonadjacent body")
				}
			}
			used[c] = true
		}
		m.snakes[s.PlayerID] = Snake{Dir: s.Dir, Body: append([]Cell(nil), s.Body...)}
	}
	for id, p := range m.players {
		_, has := m.snakes[id]
		if has != (p.Status == Playing) {
			return nil, fmt.Errorf("inconsistent status")
		}
	}
	for _, c := range s.Food {
		if b.Wrap(c) != c || used[c] {
			return nil, fmt.Errorf("invalid food")
		}
		used[c] = true
		m.food[c] = struct{}{}
	}
	return m, nil
}

// CanAddPlaying tests placement without changing food, players, or ID allocation.
func (m *Match) CanAddPlaying() bool {
	if len(m.players) >= MaxPlayers || m.nextPlayerID >= PlayerID(math.MaxInt32) {
		return false
	}
	_, err := m.spawn()
	return err == nil
}
