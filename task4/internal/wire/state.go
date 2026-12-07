package wire

import (
	"fmt"
	"net/netip"
	"unicode/utf8"

	"task4/internal/game"
	pb "task4/internal/protocol"

	"google.golang.org/protobuf/proto"
)

type Peer struct {
	Role     pb.NodeRole
	Endpoint netip.AddrPort
	Type     pb.PlayerType
}

type State struct {
	Order int32
	Game  game.Snapshot
	Peers map[game.PlayerID]Peer
}

// EncodeState builds the protobuf payload, not the GameMessage envelope.
func EncodeState(s State, sender game.PlayerID) (*pb.GameState, error) {
	b, err := game.NewBoard(s.Game.Width, s.Game.Height)
	if err != nil {
		return nil, err
	}
	host, ok := s.Peers[sender]
	if !ok || !validEndpoint(host.Endpoint) {
		return nil, fmt.Errorf("missing valid sender endpoint")
	}

	out := &pb.GameState{
		StateOrder:   proto.Int32(s.Order),
		NextPlayerId: proto.Int32(int32(s.Game.NextPlayerID)),
		Players:      &pb.GamePlayers{},
	}

	for _, p := range s.Game.Players {
		peer, ok := s.Peers[p.ID]
		if !ok {
			return nil, fmt.Errorf("missing peer metadata for player %d", p.ID)
		}

		var status pb.PlayerStatus
		switch p.Status {
		case game.Playing:
			status = pb.PlayerStatus_PLAYING
		case game.Viewing:
			status = pb.PlayerStatus_VIEWING
		default:
			return nil, fmt.Errorf("invalid status for player %d", p.ID)
		}

		player := &pb.GamePlayer{
			Id:     proto.Int32(int32(p.ID)),
			Name:   proto.String(p.Name),
			Score:  proto.Int32(p.Score),
			Role:   peer.Role.Enum(),
			Type:   peer.Type.Enum(),
			Status: status.Enum(),
		}
		if p.ID != sender {
			if !validEndpoint(peer.Endpoint) {
				return nil, fmt.Errorf("invalid endpoint for player %d", p.ID)
			}
			player.IpAddress = proto.String(peer.Endpoint.Addr().String())
			player.Port = proto.Int32(int32(peer.Endpoint.Port()))
		}
		out.Players.Players = append(out.Players.Players, player)
	}

	for _, snake := range s.Game.Snakes {
		msg, err := EncodeSnake(b, snake)
		if err != nil {
			return nil, fmt.Errorf("encode snake %d: %w", snake.PlayerID, err)
		}
		out.Snakes = append(out.Snakes, msg)
	}
	for _, c := range s.Game.Food {
		if b.Wrap(c) != c {
			return nil, fmt.Errorf("food outside board: %v", c)
		}
		out.Foods = append(out.Foods, coord(c))
	}

	// Reuse the same invariants for outbound and inbound snapshots.
	// This adds an extra pass; the match has at most six participants.
	cfg := &pb.GameConfig{
		Width:      proto.Int32(int32(s.Game.Width)),
		Height:     proto.Int32(int32(s.Game.Height)),
		FoodStatic: proto.Int32(int32(s.Game.FoodStatic)),
	}
	if s.Game.FoodStatic < 0 || s.Game.FoodStatic > 10 {
		return nil, fmt.Errorf("invalid food reserve: %d", s.Game.FoodStatic)
	}
	if _, err := DecodeState(cfg, out, sender, host.Endpoint); err != nil {
		return nil, fmt.Errorf("invalid outgoing state: %w", err)
	}
	return out, nil
}

func DecodeState(
	cfg *pb.GameConfig,
	in *pb.GameState,
	sender game.PlayerID,
	from netip.AddrPort,
) (State, error) {
	if cfg == nil || in == nil || sender <= 0 || !validEndpoint(from) {
		return State{}, fmt.Errorf("missing config, state, or sender")
	}
	if err := proto.CheckInitialized(in); err != nil {
		return State{}, fmt.Errorf("missing required state field: %w", err)
	}

	width, height := int(cfg.GetWidth()), int(cfg.GetHeight())
	b, err := game.NewBoard(width, height)
	if err != nil {
		return State{}, err
	}
	foodStatic := int(cfg.GetFoodStatic())
	if foodStatic < 0 || foodStatic > 10 {
		return State{}, fmt.Errorf("invalid food reserve: %d", foodStatic)
	}

	players := in.GetPlayers().GetPlayers()
	nextID := game.PlayerID(in.GetNextPlayerId())
	if in.GetStateOrder() < 0 || nextID <= 0 ||
		len(players) == 0 || len(players) > game.MaxPlayers ||
		len(in.Snakes) > game.MaxSnakes ||
		len(in.Foods) > foodStatic+game.MaxSnakes {
		return State{}, fmt.Errorf("invalid state counters or collection sizes")
	}

	out := State{
		Order: in.GetStateOrder(),
		Game: game.Snapshot{
			Width:        width,
			Height:       height,
			FoodStatic:   foodStatic,
			FoodTarget:   foodStatic + len(in.Snakes),
			NextPlayerID: nextID,
		},
		Peers: make(map[game.PlayerID]Peer, len(players)),
	}

	statuses := make(map[game.PlayerID]game.PlayerStatus, len(players))
	endpoints := make(map[netip.AddrPort]struct{}, len(players))
	deputies, playing := 0, 0

	for _, p := range players {
		if p == nil {
			return State{}, fmt.Errorf("nil player")
		}
		id := game.PlayerID(p.GetId())
		name := p.GetName()
		if id <= 0 || id >= nextID || len(name) == 0 || len(name) > 24 ||
			!utf8.ValidString(name) || p.GetScore() < 0 {
			return State{}, fmt.Errorf("invalid player %d", id)
		}
		if _, exists := statuses[id]; exists {
			return State{}, fmt.Errorf("duplicate player ID %d", id)
		}

		var status game.PlayerStatus
		switch p.GetStatus() {
		case pb.PlayerStatus_PLAYING:
			status = game.Playing
			playing++
		case pb.PlayerStatus_VIEWING:
			status = game.Viewing
		default:
			return State{}, fmt.Errorf("invalid status for player %d", id)
		}

		role := p.GetRole()
		switch role {
		case pb.NodeRole_MASTER:
			if id != sender {
				return State{}, fmt.Errorf("player %d is not the sending MASTER", id)
			}
		case pb.NodeRole_DEPUTY:
			deputies++
		case pb.NodeRole_NORMAL:
		default:
			return State{}, fmt.Errorf("invalid role for player %d", id)
		}

		kind := p.GetType()
		if kind != pb.PlayerType_HUMAN && kind != pb.PlayerType_ROBOT {
			return State{}, fmt.Errorf("invalid player type for player %d", id)
		}

		ep := from
		if id == sender {
			if role != pb.NodeRole_MASTER || p.IpAddress != nil || p.Port != nil {
				return State{}, fmt.Errorf("sender must be MASTER and omit its endpoint")
			}
		} else {
			ep, err = parsePeerEndpoint(p)
			if err != nil {
				return State{}, fmt.Errorf("player %d: %w", id, err)
			}
		}
		if _, exists := endpoints[ep]; exists {
			return State{}, fmt.Errorf("duplicate endpoint %s", ep)
		}

		endpoints[ep] = struct{}{}
		statuses[id] = status
		out.Peers[id] = Peer{Role: role, Endpoint: ep, Type: kind}
		out.Game.Players = append(out.Game.Players, game.Player{
			ID: id, Name: name, Score: p.GetScore(), Status: status,
		})
	}

	wantDeputies := 0
	if len(players) > 1 {
		wantDeputies = 1
	}
	if _, exists := out.Peers[sender]; !exists ||
		deputies != wantDeputies || playing != len(in.Snakes) {
		return State{}, fmt.Errorf("inconsistent topology or snake count")
	}

	owners := make(map[game.PlayerID]struct{}, len(in.Snakes))
	occupied := make(map[game.Cell]struct{})
	for _, msg := range in.Snakes {
		snake, err := DecodeSnake(b, msg)
		if err != nil {
			return State{}, err
		}
		status, exists := statuses[snake.PlayerID]
		if !exists || status != game.Playing {
			return State{}, fmt.Errorf("snake owner %d is not playing", snake.PlayerID)
		}
		if _, exists := owners[snake.PlayerID]; exists {
			return State{}, fmt.Errorf("duplicate snake for player %d", snake.PlayerID)
		}
		owners[snake.PlayerID] = struct{}{}

		head, _ := b.Next(snake.Body[1], snake.Dir)
		if head != snake.Body[0] {
			return State{}, fmt.Errorf("head direction disagrees with neck for player %d", snake.PlayerID)
		}
		for _, c := range snake.Body {
			if _, exists := occupied[c]; exists {
				return State{}, fmt.Errorf("overlapping snake cells at %v", c)
			}
			occupied[c] = struct{}{}
		}
		out.Game.Snakes = append(out.Game.Snakes, snake)
	}

	for _, p := range in.Foods {
		if p == nil {
			return State{}, fmt.Errorf("nil food coordinate")
		}
		c := game.Cell{X: int(p.GetX()), Y: int(p.GetY())}
		if b.Wrap(c) != c {
			return State{}, fmt.Errorf("food outside board: %v", c)
		}
		if _, exists := occupied[c]; exists {
			return State{}, fmt.Errorf("food overlaps another cell at %v", c)
		}
		occupied[c] = struct{}{}
		out.Game.Food = append(out.Game.Food, c)
	}

	return out, nil
}

func validEndpoint(ep netip.AddrPort) bool {
	return ep.IsValid() && ep.Addr().Is4() && ep.Port() != 0
}

func parsePeerEndpoint(p *pb.GamePlayer) (netip.AddrPort, error) {
	ip, err := netip.ParseAddr(p.GetIpAddress())
	port := p.GetPort()
	if err != nil || !ip.Is4() || ip.String() != p.GetIpAddress() ||
		port < 1 || port > 65535 {
		return netip.AddrPort{}, fmt.Errorf("invalid IPv4 endpoint")
	}
	return netip.AddrPortFrom(ip, uint16(port)), nil
}
