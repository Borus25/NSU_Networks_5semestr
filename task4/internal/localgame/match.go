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

const (
	HostPlayerID  int32 = 1
	maxLiveSnakes       = 4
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

type SnakeSnapshot struct {
	PlayerID  int32
	Body      []Point
	Score     int
	Alive     bool
	Direction Direction
}

type MatchSnapshot struct {
	Width, Height int
	Food          []Point
	Snakes        []SnakeSnapshot // По возрастанию PlayerID.
}

type snake struct {
	body    []Point
	dir     Direction
	nextDir Direction
	score   int
	alive   bool
}

// Match изменяется только из одного игрового цикла.
type Match struct {
	cfg    Config
	snakes map[int32]*snake
	food   []Point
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
		cfg: cfg,
		snakes: map[int32]*snake{
			HostPlayerID: {
				body:    []Point{{x, y}, {x - 1, y}},
				dir:     Right,
				nextDir: Right,
				alive:   true,
			},
		},
	}
	m.fillFood()
	return m, nil
}

func (m *Match) AddSnake(id int32) error {
	if id <= 0 {
		return fmt.Errorf("некорректный ID игрока: %d", id)
	}
	if _, exists := m.snakes[id]; exists {
		return fmt.Errorf("ID игрока %d уже использовался в матче", id)
	}
	if m.liveCount() >= maxLiveSnakes {
		return fmt.Errorf("достигнут лимит змеек: %d", maxLiveSnakes)
	}

	used := m.occupied()
	for y := 0; y < m.cfg.Height; y++ {
		for x := 0; x < m.cfg.Width; x++ {
			// Для первого шага ищем три свободные клетки подряд:
			// хвост, голова и клетка перед головой.
			tail := Point{x, y}
			head := m.advance(tail, Right)
			ahead := m.advance(head, Right)
			if used[tail] || used[head] || used[ahead] {
				continue
			}
			m.snakes[id] = &snake{
				body:    []Point{head, tail},
				dir:     Right,
				nextDir: Right,
				alive:   true,
			}
			m.fillFood()
			return nil
		}
	}
	return fmt.Errorf("нет места для новой змейки")
}

func (m *Match) Steer(d Direction) {
	m.SteerPlayer(HostPlayerID, d)
}

func (m *Match) SteerPlayer(id int32, d Direction) {
	s := m.snakes[id]
	if s == nil || !s.alive || int(d) >= len(offsets) || d == s.dir^1 {
		return
	}
	// Сравниваем с последним выполненным ходом, а не с очередью.
	s.nextDir = d
}

func (m *Match) Step() {
	type move struct {
		s    *snake
		head Point
		eats bool
		dead bool
	}

	moves := make([]move, 0, maxLiveSnakes)
	heads := make(map[Point]int)
	occupied := make(map[Point]bool)

	// Сначала планируем ходы, не меняя ни одного тела.
	for _, s := range m.snakes {
		if !s.alive {
			continue
		}
		head := m.advance(s.body[0], s.nextDir)
		eats := slices.Contains(m.food, head)
		moves = append(moves, move{s: s, head: head, eats: eats})
		heads[head]++

		n := len(s.body)
		if !eats {
			n-- // Хвост освобождает клетку на этом ходу.
		}
		for _, p := range s.body[:n] {
			occupied[p] = true
		}
	}

	// Одна клетка для двух голов — обе змейки погибают.
	for i := range moves {
		p := &moves[i]
		p.dead = heads[p.head] > 1 || occupied[p.head]
	}

	consumed := make(map[Point]bool)
	for _, p := range moves {
		s := p.s
		s.dir = s.nextDir
		if p.dead {
			s.alive = false
			continue
		}
		if p.eats {
			s.body = append(s.body, Point{})
			s.score++
			consumed[p.head] = true
		}
		copy(s.body[1:], s.body)
		s.body[0] = p.head
	}

	if len(consumed) > 0 {
		m.food = slices.DeleteFunc(m.food, func(p Point) bool {
			return consumed[p]
		})
	}

	// После гибели змейки уменьшаем цель пополнения, но не удаляем
	// уже лежащую на поле еду.
	if len(moves) > 0 {
		m.fillFood()
	}
}

func (m *Match) Snapshot() Snapshot {
	s := m.snakes[HostPlayerID]
	return Snapshot{
		Width:     m.cfg.Width,
		Height:    m.cfg.Height,
		Body:      slices.Clone(s.body),
		Food:      slices.Clone(m.food),
		Score:     s.score,
		Alive:     s.alive,
		Direction: s.dir,
	}
}

func (m *Match) SnapshotAll() MatchSnapshot {
	out := MatchSnapshot{
		Width:  m.cfg.Width,
		Height: m.cfg.Height,
		Food:   slices.Clone(m.food),
		Snakes: make([]SnakeSnapshot, 0, len(m.snakes)),
	}
	for id, s := range m.snakes {
		out.Snakes = append(out.Snakes, SnakeSnapshot{
			PlayerID:  id,
			Body:      slices.Clone(s.body),
			Score:     s.score,
			Alive:     s.alive,
			Direction: s.dir,
		})
	}
	slices.SortFunc(out.Snakes, func(a, b SnakeSnapshot) int {
		switch {
		case a.PlayerID < b.PlayerID:
			return -1
		case a.PlayerID > b.PlayerID:
			return 1
		default:
			return 0
		}
	})
	return out
}

func (m *Match) advance(p Point, d Direction) Point {
	delta := offsets[d]
	return Point{
		X: (p.X + delta.X + m.cfg.Width) % m.cfg.Width,
		Y: (p.Y + delta.Y + m.cfg.Height) % m.cfg.Height,
	}
}

func (m *Match) liveCount() int {
	n := 0
	for _, s := range m.snakes {
		if s.alive {
			n++
		}
	}
	return n
}

func (m *Match) occupied() map[Point]bool {
	used := make(map[Point]bool)
	for _, s := range m.snakes {
		if s.alive {
			for _, p := range s.body {
				used[p] = true
			}
		}
	}
	for _, p := range m.food {
		used[p] = true
	}
	return used
}

func (m *Match) fillFood() {
	need := m.cfg.FoodStatic + m.liveCount() - len(m.food)
	if need <= 0 {
		return
	}

	used := m.occupied()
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
