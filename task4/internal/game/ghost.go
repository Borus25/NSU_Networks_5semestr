package game

import "math"

// TickGhost is used only by the explicitly enabled LAN debug match.
func (m *Match) TickGhost(turns map[PlayerID]Direction, ghost PlayerID) {
	result := m.board.stepGhost(m.snakes, m.food, turns, ghost)
	for id, points := range result.Points {
		p := m.players[id]
		score := int64(p.Score) + int64(points)
		if score > math.MaxInt32 {
			score = math.MaxInt32
		}
		p.Score = int32(score)
		m.players[id] = p
	}
	for id := range result.Dead {
		p := m.players[id]
		p.Status = Viewing
		m.players[id] = p
	}
	m.snakes = result.Survivors
	for c := range result.Eaten {
		delete(m.food, c)
	}
	m.fillFood()
}
