package localgame

import (
	"fmt"
	"math/rand"
	"slices"
	"time"
)

type Config struct {
	Width, Height int
	FoodStatic    int
	Tick          time.Duration
}

type Point struct{ X, Y int }

type Direction uint8

const (
	Up Direction = iota
	Down
	Left
	Right
)

var offsets = [...]Point{
	Up:    {0, -1},
	Down:  {0, 1},
	Left:  {-1, 0},
	Right: {1, 0},
}

type Snapshot struct {
	Width, Height int
	Body          []Point // Голова — первый элемент.
	Food          []Point
	Score         int
	Alive         bool
	Direction     Direction
}

// Match изменяется только из одного игрового цикла.
type Match struct {
	cfg     Config
	body    []Point
	food    []Point
	dir     Direction
	nextDir Direction
	score   int
	alive   bool
}

func New(cfg Config) (*Match, error) {
	switch {
	case cfg.Width < 10 || cfg.Width > 100 ||
		cfg.Height < 10 || cfg.Height > 100:
		return nil, fmt.Errorf("ширина и высота должны быть от 10 до 100")
	case cfg.FoodStatic < 0 || cfg.FoodStatic > 10:
		return nil, fmt.Errorf("запас еды должен быть от 0 до 10")
	case cfg.Tick < 100*time.Millisecond || cfg.Tick > 3*time.Second:
		return nil, fmt.Errorf("интервал хода должен быть от 100 до 3000 мс")
	}

	x, y := cfg.Width/2, cfg.Height/2
	m := &Match{
		cfg:     cfg,
		body:    []Point{{x, y}, {x - 1, y}},
		dir:     Right,
		nextDir: Right,
		alive:   true,
	}
	m.fillFood()
	return m, nil
}

func (m *Match) Steer(d Direction) {
	if !m.alive || int(d) >= len(offsets) || d == m.dir^1 {
		return
	}
	// Сравниваем с направлением последнего хода, а не с очередью:
	// Right → Up → Left между двумя тиками не развернёт змейку в хвост.
	m.nextDir = d
}

func (m *Match) Step() {
	if !m.alive {
		return
	}
	m.dir = m.nextDir
	head, delta := m.body[0], offsets[m.dir]
	next := Point{
		(head.X + delta.X + m.cfg.Width) % m.cfg.Width,
		(head.Y + delta.Y + m.cfg.Height) % m.cfg.Height,
	}

	eaten := -1
	for i, p := range m.food {
		if p == next {
			eaten = i
			break
		}
	}

	occupied := len(m.body)
	if eaten < 0 {
		occupied-- // На этом ходу хвост освободит свою клетку.
	}
	if slices.Contains(m.body[:occupied], next) {
		m.alive = false
		return
	}

	if eaten >= 0 {
		m.body = append(m.body, Point{})
		m.food[eaten] = m.food[len(m.food)-1]
		m.food = m.food[:len(m.food)-1]
		m.score++
	}
	copy(m.body[1:], m.body)
	m.body[0] = next

	if eaten >= 0 {
		m.fillFood()
	}
}

func (m *Match) Snapshot() Snapshot {
	return Snapshot{
		Width:     m.cfg.Width,
		Height:    m.cfg.Height,
		Body:      append([]Point(nil), m.body...),
		Food:      append([]Point(nil), m.food...),
		Score:     m.score,
		Alive:     m.alive,
		Direction: m.dir,
	}
}

func (m *Match) fillFood() {
	need := m.cfg.FoodStatic + 1 - len(m.food)
	if need <= 0 {
		return
	}

	used := make(map[Point]bool, len(m.body)+len(m.food))
	for _, p := range m.body {
		used[p] = true
	}
	for _, p := range m.food {
		used[p] = true
	}

	var free []Point
	for y := 0; y < m.cfg.Height; y++ {
		for x := 0; x < m.cfg.Width; x++ {
			p := Point{x, y}
			if !used[p] {
				free = append(free, p)
			}
		}
	}

	for need > 0 && len(free) > 0 {
		i := rand.Intn(len(free))
		m.food = append(m.food, free[i])
		free[i] = free[len(free)-1]
		free = free[:len(free)-1]
		need--
	}
}
