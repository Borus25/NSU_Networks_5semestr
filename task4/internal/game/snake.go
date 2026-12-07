package game

import (
	"errors"
	"math/rand"
)

const MaxSnakes = 4

var (
	ErrSnakeLimit   = errors.New("snake limit reached")
	ErrNoSpawnSpace = errors.New("no space to spawn a snake")
)

type Snake struct {
	Body []Cell // Head first, tail last.
	Dir  Direction
}

// Spawn finds a position for a new snake without modifying the board,
// existing snakes, or food. The caller must provide a non-nil rng.
func (b Board) Spawn(
	snakes []Snake,
	food map[Cell]struct{},
	rng *rand.Rand,
) (Snake, error) {
	if len(snakes) >= MaxSnakes {
		return Snake{}, ErrSnakeLimit
	}

	occupied := make(map[Cell]struct{})
	for _, snake := range snakes {
		for _, cell := range snake.Body {
			occupied[cell] = struct{}{}
		}
	}

	directions := [...]Direction{Up, Down, Left, Right}

	for _, index := range rng.Perm(b.width * b.height) {
		head := Cell{
			X: index % b.width,
			Y: index / b.width,
		}

		if _, hasFood := food[head]; hasFood {
			continue
		}
		if !b.spawnSquareFree(head, occupied) {
			continue
		}

		var candidates [4]struct {
			tail Cell
			dir  Direction
		}
		count := 0

		for _, dir := range directions {
			// If the snake faces dir, its tail is one cell behind its head.
			tail, _ := b.Next(head, opposite(dir))
			if _, hasFood := food[tail]; hasFood {
				continue
			}

			candidates[count].tail = tail
			candidates[count].dir = dir
			count++
		}

		if count > 0 {
			chosen := candidates[rng.Intn(count)]
			return Snake{
				Body: []Cell{head, chosen.tail},
				Dir:  chosen.dir,
			}, nil
		}
	}

	return Snake{}, ErrNoSpawnSpace
}

func (b Board) spawnSquareFree(
	center Cell,
	occupied map[Cell]struct{},
) bool {
	for dy := -2; dy <= 2; dy++ {
		for dx := -2; dx <= 2; dx++ {
			cell := b.Wrap(Cell{X: center.X + dx, Y: center.Y + dy})
			if _, exists := occupied[cell]; exists {
				return false
			}
		}
	}
	return true
}

// opposite is only called with one of the four valid directions.
func opposite(dir Direction) Direction {
	switch dir {
	case Up:
		return Down
	case Down:
		return Up
	case Left:
		return Right
	case Right:
		return Left
	default:
		panic("opposite: invalid direction")
	}
}
