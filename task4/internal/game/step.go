package game

const MaxSnakeLength = 32

type PlayerID int32

type StepResult struct {
	Survivors map[PlayerID]Snake
	Dead      map[PlayerID]struct{}
	Eaten     map[Cell]struct{}
	Points    map[PlayerID]int
}

// Step preserves the standard rules.
func (b Board) Step(snakes map[PlayerID]Snake, food map[Cell]struct{}, turns map[PlayerID]Direction) StepResult {
	return b.stepGhost(snakes, food, turns, 0)
}

func (b Board) stepGhost(snakes map[PlayerID]Snake, food map[Cell]struct{}, turns map[PlayerID]Direction, ghost PlayerID) StepResult {
	moved := make(map[PlayerID]Snake, len(snakes))
	result := StepResult{Survivors: make(map[PlayerID]Snake), Dead: make(map[PlayerID]struct{}), Eaten: make(map[Cell]struct{}), Points: make(map[PlayerID]int)}
	for id, snake := range snakes {
		dir := snake.Dir
		if requested, ok := turns[id]; ok {
			next, err := b.Next(snake.Body[0], requested)
			if err == nil && next != snake.Body[1] {
				dir = requested
			}
		}
		head, _ := b.Next(snake.Body[0], dir)
		_, eats := food[head]
		length := len(snake.Body)
		if eats {
			result.Eaten[head] = struct{}{}
			result.Points[id]++
			if length < MaxSnakeLength {
				length++
			}
		}
		body := make([]Cell, length)
		body[0] = head
		copy(body[1:], snake.Body)
		moved[id] = Snake{Body: body, Dir: dir}
	}
	for id, snake := range moved {
		head := snake.Body[0]
		for owner, other := range moved {
			for i, cell := range other.Body {
				if owner == id && i == 0 {
					continue
				}
				// Only the designated head may pass through foreign body cells.
				if ghost > 0 && id == ghost && owner != id && i > 0 {
					continue
				}
				if head != cell {
					continue
				}
				result.Dead[id] = struct{}{}
				if owner != id {
					result.Points[owner]++
				}
				break
			}
		}
	}
	for id, snake := range moved {
		if _, dead := result.Dead[id]; !dead {
			result.Survivors[id] = snake
		}
	}
	return result
}
