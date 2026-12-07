package wire

import (
	"fmt"

	"task4/internal/game"
	pb "task4/internal/protocol"

	"google.golang.org/protobuf/proto"
)

var steps = [...]struct {
	dir   game.Direction
	delta game.Cell
}{
	{game.Up, game.Cell{Y: -1}},
	{game.Down, game.Cell{Y: 1}},
	{game.Left, game.Cell{X: -1}},
	{game.Right, game.Cell{X: 1}},
}

func EncodeSnake(b game.Board, s game.SnakeSnapshot) (*pb.GameState_Snake, error) {
	if s.PlayerID <= 0 || len(s.Body) < 2 || len(s.Body) > game.MaxSnakeLength {
		return nil, fmt.Errorf("invalid snake owner or length")
	}

	dir, err := encodeDirection(s.Dir)
	if err != nil {
		return nil, err
	}

	out := &pb.GameState_Snake{
		PlayerId:      proto.Int32(int32(s.PlayerID)),
		HeadDirection: dir.Enum(),
		Points:        []*pb.GameState_Coord{coord(s.Body[0])},
	}

	var run, previous game.Cell
	for i, cell := range s.Body {
		if b.Wrap(cell) != cell {
			return nil, fmt.Errorf("body cell %d is outside the board", i)
		}
		if i == 0 {
			continue
		}

		delta, ok := adjacentDelta(b, s.Body[i-1], cell)
		if !ok {
			return nil, fmt.Errorf("body cells %d and %d are not adjacent", i-1, i)
		}

		if i > 1 && delta != previous {
			out.Points = append(out.Points, coord(run))
			run = game.Cell{}
		}
		run.X += delta.X
		run.Y += delta.Y
		previous = delta
	}
	out.Points = append(out.Points, coord(run))
	return out, nil
}

func DecodeSnake(b game.Board, in *pb.GameState_Snake) (game.SnakeSnapshot, error) {
	if in == nil || in.GetPlayerId() <= 0 ||
		len(in.Points) < 2 || len(in.Points) > game.MaxSnakeLength {
		return game.SnakeSnapshot{}, fmt.Errorf("invalid snake owner or point count")
	}

	dir, err := decodeDirection(in.GetHeadDirection())
	if err != nil {
		return game.SnakeSnapshot{}, err
	}

	head := in.Points[0]
	if head == nil {
		return game.SnakeSnapshot{}, fmt.Errorf("missing head coordinate")
	}
	at := game.Cell{X: int(head.GetX()), Y: int(head.GetY())}
	if b.Wrap(at) != at {
		return game.SnakeSnapshot{}, fmt.Errorf("head is outside the board")
	}

	body := make([]game.Cell, 1, game.MaxSnakeLength)
	body[0] = at

	for i, point := range in.Points[1:] {
		if point == nil {
			return game.SnakeSnapshot{}, fmt.Errorf("missing segment %d", i+1)
		}

		x, y := point.GetX(), point.GetY()
		if (x == 0) == (y == 0) {
			return game.SnakeSnapshot{}, fmt.Errorf("segment %d must be nonzero and axial", i+1)
		}

		// Check the bound before negating the length or expanding the segment.
		n := x
		if y != 0 {
			n = y
		}
		remaining := int32(game.MaxSnakeLength - len(body))
		if n < -remaining || n > remaining {
			return game.SnakeSnapshot{}, fmt.Errorf("snake exceeds maximum length")
		}

		dx, dy := sign(x), sign(y)
		if n < 0 {
			n = -n
		}

		for j := int32(0); j < n; j++ {
			at = b.Wrap(game.Cell{X: at.X + dx, Y: at.Y + dy})
			body = append(body, at)
		}
	}

	return game.SnakeSnapshot{
		PlayerID: game.PlayerID(in.GetPlayerId()),
		Dir:      dir,
		Body:     body,
	}, nil
}

func adjacentDelta(b game.Board, from, to game.Cell) (game.Cell, bool) {
	for _, step := range steps {
		next, _ := b.Next(from, step.dir)
		if next == to {
			return step.delta, true
		}
	}
	return game.Cell{}, false
}

func coord(c game.Cell) *pb.GameState_Coord {
	out := &pb.GameState_Coord{}
	if c.X != 0 {
		out.X = proto.Int32(int32(c.X))
	}
	if c.Y != 0 {
		out.Y = proto.Int32(int32(c.Y))
	}
	return out
}

func sign(n int32) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	default:
		return 0
	}
}

func encodeDirection(d game.Direction) (pb.Direction, error) {
	switch d {
	case game.Up:
		return pb.Direction_UP, nil
	case game.Down:
		return pb.Direction_DOWN, nil
	case game.Left:
		return pb.Direction_LEFT, nil
	case game.Right:
		return pb.Direction_RIGHT, nil
	default:
		return 0, fmt.Errorf("invalid game direction: %d", d)
	}
}

func decodeDirection(d pb.Direction) (game.Direction, error) {
	switch d {
	case pb.Direction_UP:
		return game.Up, nil
	case pb.Direction_DOWN:
		return game.Down, nil
	case pb.Direction_LEFT:
		return game.Left, nil
	case pb.Direction_RIGHT:
		return game.Right, nil
	default:
		return 0, fmt.Errorf("invalid protobuf direction: %d", d)
	}
}
