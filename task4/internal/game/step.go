package game

const MaxSnakeLength = 32

type PlayerID int32

type StepResult struct {
	Survivors map[PlayerID]Snake
	Dead      map[PlayerID]struct{}
	Eaten     map[Cell]struct{}
	Points    map[PlayerID]int
}

// Step computes one simultaneous move and does not mutate its inputs.
// Snakes must have valid directions and bodies of length 2..MaxSnakeLength.
// turns contains at most one selected direction per player.
func (b Board) Step(
	snakes map[PlayerID]Snake,
	food map[Cell]struct{},
	turns map[PlayerID]Direction,
) StepResult {
	moved := make(map[PlayerID]Snake, len(snakes))
	result := StepResult{
		Survivors: make(map[PlayerID]Snake, len(snakes)),
		Dead:      make(map[PlayerID]struct{}),
		Eaten:     make(map[Cell]struct{}),
		Points:    make(map[PlayerID]int),
	}

	// Phase 1: calculate every new body from the same pre-tick state.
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

		// If not growing, copy drops the old tail.
		copy(body[1:], snake.Body)
		moved[id] = Snake{Body: body, Dir: dir}
	}

	// Phase 2: resolve collisions against all new bodies,
	// including bodies of snakes that also die this tick.
	for id, snake := range moved {
		head := snake.Body[0]

		for owner, other := range moved {
			body := other.Body
			if owner == id {
				body = body[1:] // A snake cannot hit its own head.
			}

			for _, cell := range body {
				if head != cell {
					continue
				}

				result.Dead[id] = struct{}{}
				if owner != id {
					result.Points[owner]++
				}

				// One point per hitting head, not per matching cell.
				break
			}
		}
	}

	// Phase 3: keep only surviving snakes.
	for id, snake := range moved {
		if _, dead := result.Dead[id]; !dead {
			result.Survivors[id] = snake
		}
	}

	return result
}
