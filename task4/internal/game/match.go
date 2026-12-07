package game

import (
	"errors"
	"fmt"
	"math"
	"math/rand"
	"unicode/utf8"
)

const MaxPlayers = 6

var (
	ErrPlayerLimit       = errors.New("player limit reached")
	ErrUnknownPlayer     = errors.New("unknown player")
	ErrPlayerIDExhausted = errors.New("player ID range exhausted")
)

type PlayerStatus uint8

const (
	Playing PlayerStatus = iota
	Viewing
)

type Player struct {
	ID     PlayerID
	Name   string
	Score  int32
	Status PlayerStatus
}

type Match struct {
	board      Board
	foodStatic int
	rng        *rand.Rand

	nextPlayerID PlayerID
	players      map[PlayerID]Player
	snakes       map[PlayerID]Snake
	food         map[Cell]struct{}
}

func NewMatch(board Board, foodStatic int, rng *rand.Rand) (*Match, error) {
	if board.width < 10 || board.width > 100 ||
		board.height < 10 || board.height > 100 {
		return nil, errors.New("invalid board")
	}
	if foodStatic < 0 || foodStatic > 10 {
		return nil, fmt.Errorf("invalid food reserve: %d", foodStatic)
	}
	if rng == nil {
		return nil, errors.New("random source is required")
	}

	// Start with an empty field. Adding the first player spawns
	// their snake before filling food to the initial target.
	return &Match{
		board:        board,
		foodStatic:   foodStatic,
		rng:          rng,
		nextPlayerID: 1,
		players:      make(map[PlayerID]Player),
		snakes:       make(map[PlayerID]Snake),
		food:         make(map[Cell]struct{}),
	}, nil
}

func (m *Match) AddPlayer(name string, status PlayerStatus) (PlayerID, error) {
	if !validPlayerName(name) {
		return 0, errors.New("player name must contain 1..24 valid UTF-8 bytes")
	}
	if status != Playing && status != Viewing {
		return 0, fmt.Errorf("invalid player status: %d", status)
	}
	if len(m.players) >= MaxPlayers {
		return 0, ErrPlayerLimit
	}
	if m.nextPlayerID == PlayerID(math.MaxInt32) {
		return 0, ErrPlayerIDExhausted
	}

	id := m.nextPlayerID
	if status == Playing {
		snake, err := m.spawn()
		if err != nil {
			return 0, err
		}
		m.snakes[id] = snake
	}

	m.players[id] = Player{ID: id, Name: name, Status: status}
	m.nextPlayerID++
	m.fillFood()
	return id, nil
}

func validPlayerName(name string) bool {
	return len(name) > 0 && len(name) <= 24 && utf8.ValidString(name)
}

func (m *Match) SetStatus(id PlayerID, status PlayerStatus) error {
	player, ok := m.players[id]
	if !ok {
		return ErrUnknownPlayer
	}
	if player.Status == status {
		return nil
	}

	switch status {
	case Viewing:
		delete(m.snakes, id)
	case Playing:
		snake, err := m.spawn()
		if err != nil {
			return err
		}
		m.snakes[id] = snake
	default:
		return fmt.Errorf("invalid player status: %d", status)
	}

	player.Status = status
	m.players[id] = player
	m.fillFood()
	return nil
}

// RemovePlayer returns false if the player was not in the match.
func (m *Match) RemovePlayer(id PlayerID) bool {
	if _, ok := m.players[id]; !ok {
		return false
	}
	delete(m.players, id)
	delete(m.snakes, id)
	m.fillFood()
	return true
}

// Tick applies one move. Call it only on the authoritative game instance.
func (m *Match) Tick(turns map[PlayerID]Direction) {
	result := m.board.Step(m.snakes, m.food, turns)

	for id, points := range result.Points {
		player := m.players[id]
		score := int64(player.Score) + int64(points)
		if score > math.MaxInt32 {
			score = math.MaxInt32
		}
		player.Score = int32(score)
		m.players[id] = player
	}

	for id := range result.Dead {
		player := m.players[id]
		player.Status = Viewing
		m.players[id] = player
	}

	m.snakes = result.Survivors
	for cell := range result.Eaten {
		delete(m.food, cell)
	}
	m.fillFood()
}

func (m *Match) FoodTarget() int {
	return m.foodStatic + len(m.snakes)
}

func (m *Match) FoodCount() int {
	return len(m.food)
}

func (m *Match) Player(id PlayerID) (Player, bool) {
	player, ok := m.players[id]
	return player, ok
}

func (m *Match) spawn() (Snake, error) {
	snakes := make([]Snake, 0, len(m.snakes))
	for _, snake := range m.snakes {
		snakes = append(snakes, snake)
	}
	return m.board.Spawn(snakes, m.food, m.rng)
}

func (m *Match) fillFood() {
	missing := m.FoodTarget() - len(m.food)
	if missing <= 0 {
		return
	}

	occupied := make(map[Cell]struct{})
	for _, snake := range m.snakes {
		for _, cell := range snake.Body {
			occupied[cell] = struct{}{}
		}
	}

	free := make([]Cell, 0, m.board.width*m.board.height)
	for y := 0; y < m.board.height; y++ {
		for x := 0; x < m.board.width; x++ {
			cell := Cell{X: x, Y: y}
			if _, blocked := occupied[cell]; blocked {
				continue
			}
			if _, hasFood := m.food[cell]; hasFood {
				continue
			}
			free = append(free, cell)
		}
	}

	for missing > 0 && len(free) > 0 {
		i := m.rng.Intn(len(free))
		m.food[free[i]] = struct{}{}

		// Remove the chosen cell without shifting the remaining cells.
		last := len(free) - 1
		free[i] = free[last]
		free = free[:last]
		missing--
	}
}
