package game

import "fmt"

type Cell struct {
	X, Y int
}

type Direction uint8

const (
	Up Direction = iota + 1
	Down
	Left
	Right
)

type Board struct {
	width, height int
}

func NewBoard(width, height int) (Board, error) {
	if width < 10 || width > 100 || height < 10 || height > 100 {
		return Board{}, fmt.Errorf(
			"invalid board size %dx%d: width and height must be in [10, 100]",
			width, height,
		)
	}
	return Board{width: width, height: height}, nil
}

// Wrap maps a cell to the equivalent position on the toroidal board.
func (b Board) Wrap(c Cell) Cell {
	return Cell{
		X: wrap(c.X, b.width),
		Y: wrap(c.Y, b.height),
	}
}

// Next returns the adjacent cell in dir. It does not check collisions.
func (b Board) Next(c Cell, dir Direction) (Cell, error) {
	c = b.Wrap(c)

	switch dir {
	case Up:
		c.Y--
	case Down:
		c.Y++
	case Left:
		c.X--
	case Right:
		c.X++
	default:
		return Cell{}, fmt.Errorf("invalid direction: %d", dir)
	}

	return b.Wrap(c), nil
}

func wrap(value, size int) int {
	value %= size
	if value < 0 {
		value += size
	}
	return value
}
