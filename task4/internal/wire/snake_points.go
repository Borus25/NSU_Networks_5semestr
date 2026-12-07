package wire

import (
	"fmt"

	"google.golang.org/protobuf/proto"

	"task4/internal/localgame"
	pb "task4/internal/protocol"
)

func EncodeLocalSnake(
	playerID int32, s localgame.Snapshot,
) (*pb.GameState_Snake, error) {
	if !s.Alive || len(s.Body) < 2 || len(s.Body) > 32 {
		return nil, fmt.Errorf("ожидалась живая змейка длиной 2–32 клетки")
	}
	if !validBoard(s.Width, s.Height) {
		return nil, fmt.Errorf("некорректный размер поля")
	}

	var direction pb.Direction
	switch s.Direction {
	case localgame.Up:
		direction = pb.Direction_UP
	case localgame.Down:
		direction = pb.Direction_DOWN
	case localgame.Left:
		direction = pb.Direction_LEFT
	case localgame.Right:
		direction = pb.Direction_RIGHT
	default:
		return nil, fmt.Errorf("неизвестное направление: %d", s.Direction)
	}

	for _, p := range s.Body {
		if !onBoard(p, s.Width, s.Height) {
			return nil, fmt.Errorf("клетка вне поля: %v", p)
		}
	}

	head := s.Body[0]
	points := []*pb.GameState_Coord{snakeCoord(head.X, head.Y)}

	var dx, dy, run int
	flush := func() {
		if run != 0 {
			points = append(points, snakeCoord(dx*run, dy*run))
		}
	}

	for i := 1; i < len(s.Body); i++ {
		a, b := s.Body[i-1], s.Body[i]
		x := wrappedStep(b.X-a.X, s.Width)
		y := wrappedStep(b.Y-a.Y, s.Height)
		if !((x == 0 && (y == -1 || y == 1)) ||
			(y == 0 && (x == -1 || x == 1))) {
			return nil, fmt.Errorf("несмежные клетки тела: %v → %v", a, b)
		}

		if x != dx || y != dy {
			flush()
			dx, dy, run = x, y, 0
		}
		run++
	}
	flush()

	return &pb.GameState_Snake{
		PlayerId:      proto.Int32(playerID),
		HeadDirection: direction.Enum(),
		Points:        points,
	}, nil
}

func DecodeSnakeBody(
	snake *pb.GameState_Snake, width, height int,
) ([]localgame.Point, error) {
	points := snake.GetPoints()
	if !validBoard(width, height) || len(points) < 2 || len(points) > 32 {
		return nil, fmt.Errorf("некорректный размер поля или список точек")
	}
	if points[0] == nil {
		return nil, fmt.Errorf("нет координаты головы")
	}

	p := localgame.Point{X: int(points[0].GetX()), Y: int(points[0].GetY())}
	if !onBoard(p, width, height) {
		return nil, fmt.Errorf("голова вне поля: %v", p)
	}
	body := []localgame.Point{p}

	for _, v := range points[1:] {
		if v == nil {
			return nil, fmt.Errorf("пустой сегмент тела")
		}
		x, y := int64(v.GetX()), int64(v.GetY())
		if (x == 0) == (y == 0) {
			return nil, fmt.Errorf("сегмент должен быть ненулевым и идти по одной оси")
		}
		count := x + y // Ровно одна компонента ненулевая.
		dx, dy := 0, 0
		if x > 0 {
			dx = 1
		} else if x < 0 {
			dx = -1
		} else if y > 0 {
			dy = 1
		} else {
			dy = -1
		}
		if count < 0 {
			count = -count
		}
		if count > int64(width*height-len(body)) {
			return nil, fmt.Errorf("тело длиннее площади поля")
		}

		for i := int64(0); i < count; i++ {
			p.X = (p.X + dx + width) % width
			p.Y = (p.Y + dy + height) % height
			body = append(body, p)
		}
	}
	return body, nil
}

func snakeCoord(x, y int) *pb.GameState_Coord {
	return &pb.GameState_Coord{X: proto.Int32(int32(x)), Y: proto.Int32(int32(y))}
}

func validBoard(width, height int) bool {
	return width >= 10 && width <= 100 && height >= 10 && height <= 100
}

func onBoard(p localgame.Point, width, height int) bool {
	return p.X >= 0 && p.X < width && p.Y >= 0 && p.Y < height
}

func wrappedStep(delta, size int) int {
	switch delta {
	case size - 1:
		return -1
	case 1 - size:
		return 1
	default:
		return delta
	}
}
