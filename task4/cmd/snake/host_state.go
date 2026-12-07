//go:build linux

package main

import (
	"fmt"
	"log"
	"net/netip"
	"sort"
	"time"

	"google.golang.org/protobuf/proto"

	pb "task4/internal/protocol"
	"task4/internal/wire"
)

type hostStateStream struct {
	generation uint64
	order      int32
	last       *hostedFrame
	sent       map[netip.AddrPort]sentViewerFrame
	recent     map[netip.AddrPort][]stateACKRef
}

type sentViewerFrame struct {
	seq     int64
	id      int32
	data    []byte
	retryAt time.Time
}

type stateACKRef struct {
	seq int64
	id  int32
}

func (s *hostStateStream) publish(
	hosted *hostedGames,
	joins *hostViewerJoins,
	nextSeq func() int64,
	send func([]byte, netip.AddrPort) error,
	force bool,
) {
	generation := hosted.generation.Load()
	if generation != s.generation {
		*s = hostStateStream{generation: generation}
	}

	if joins.generation != generation || len(joins.ids) == 0 {
		return
	}

	frame := hosted.frame.Load()
	if frame == nil || frame.announcement != hosted.active.Load() ||
		generation != hosted.generation.Load() {
		return
	}
	if !force && frame == s.last {
		return
	}

	// Не повторяем одну и ту же ошибку кодирования на каждом тике.
	s.last = frame

	state, err := buildHostedState(frame, joins, s.order)
	if err != nil {
		log.Printf("build hosted state: %v", err)
		return
	}
	s.order++

	for endpoint, id := range joins.ids {
		seq := nextSeq()

		msg := &pb.GameMessage{
			MsgSeq:          proto.Int64(seq),
			ProtocolVersion: proto.Uint32(2),
			GameName:        proto.String(frame.announcement.GetGameName()),
			SenderId:        proto.Int32(1),
			ReceiverId:      proto.Int32(id),
			Type: &pb.GameMessage_State{
				State: &pb.GameMessage_StateMsg{State: state},
			},
		}

		data, err := wire.EncodeDatagram(msg)
		if err != nil {
			log.Printf("encode hosted StateMsg: %v", err)
			continue
		}
		if err := send(data, endpoint); err != nil {
			log.Printf("send StateMsg to %s: %v", endpoint, err)
			continue
		}

		if s.sent == nil {
			s.sent = make(map[netip.AddrPort]sentViewerFrame)
			s.recent = make(map[netip.AddrPort][]stateACKRef)
		}

		s.sent[endpoint] = sentViewerFrame{
			seq:     seq,
			id:      id,
			data:    data,
			retryAt: time.Now().Add(100 * time.Millisecond),
		}

		// Храним номера, а не содержимое старых кадров.
		const ackWindow = 64
		refs := s.recent[endpoint]
		if len(refs) == ackWindow {
			copy(refs, refs[1:])
			refs = refs[:ackWindow-1]
		}
		s.recent[endpoint] = append(refs, stateACKRef{seq: seq, id: id})

		if err := send(data, endpoint); err != nil {
			log.Printf("send StateMsg to %s: %v", endpoint, err)
			continue
		}

		log.Printf("StateMsg sent: order=%d viewer=%d endpoint=%s",
			state.GetStateOrder(), id, endpoint)
	}
}

func buildHostedState(
	frame *hostedFrame,
	joins *hostViewerJoins,
	order int32,
) (*pb.GameState, error) {
	const masterID int32 = 1

	hosts := frame.announcement.GetPlayers().GetPlayers()
	if len(hosts) != 1 || hosts[0].GetId() != masterID {
		return nil, fmt.Errorf("ожидался один ведущий с ID %d", masterID)
	}

	snake, err := wire.EncodeLocalSnake(masterID, frame.snapshot)
	if err != nil {
		return nil, err
	}

	foods := make([]*pb.GameState_Coord, 0, len(frame.snapshot.Food))
	for _, p := range frame.snapshot.Food {
		foods = append(foods, &pb.GameState_Coord{
			X: proto.Int32(int32(p.X)),
			Y: proto.Int32(int32(p.Y)),
		})
	}

	return &pb.GameState{
		StateOrder:   proto.Int32(order),
		NextPlayerId: proto.Int32(joins.nextID),
		Players:      joins.playersWithViewers(frame.announcement, joins.generation),
		Snakes:       []*pb.GameState_Snake{snake},
		Foods:        foods,
	}, nil
}

func (s *hostStateStream) acceptACK(
	now time.Time,
	hosted *hostedGames,
	joins *hostViewerJoins,
	from netip.AddrPort,
	msg *pb.GameMessage,
) bool {
	gen := hosted.generation.Load()
	game := hosted.active.Load()
	if game == nil || gen != hosted.generation.Load() ||
		s.generation != gen || joins.generation != gen ||
		msg.GetAck() == nil || msg.GetProtocolVersion() != 2 ||
		msg.GetGameName() != game.GetGameName() ||
		msg.GetReceiverId() != 1 || msg.MsgSeq == nil {
		return false
	}

	id := msg.GetSenderId()
	if id <= 1 || joins.ids[from] != id {
		return false
	}

	seq := msg.GetMsgSeq()
	refs := s.recent[from]
	for i, ref := range refs {
		if ref.seq != seq || ref.id != id {
			continue
		}

		// Один и тот же ACK обновляет активность не более одного раза.
		refs[i] = refs[len(refs)-1]
		s.recent[from] = refs[:len(refs)-1]
		joins.lastSeen[from] = now

		// ACK старого кадра не отменяет повторы нового.
		if p, ok := s.sent[from]; ok && p.seq == seq && p.id == id {
			delete(s.sent, from)
		}
		return true
	}
	return false
}

func (s *hostStateStream) forget(endpoint netip.AddrPort) {
	delete(s.sent, endpoint)
	delete(s.recent, endpoint)
}

func (s *hostStateStream) retry(
	now time.Time,
	hosted *hostedGames,
	joins *hostViewerJoins,
	send func([]byte, netip.AddrPort) error,
) {
	gen := hosted.generation.Load()
	if hosted.active.Load() == nil || gen != hosted.generation.Load() ||
		s.generation != gen || joins.generation != gen {
		return
	}

	for endpoint, p := range s.sent {
		if joins.ids[endpoint] != p.id {
			s.forget(endpoint)
			continue
		}
		if now.Before(p.retryAt) {
			continue
		}

		p.retryAt = now.Add(100 * time.Millisecond)
		s.sent[endpoint] = p

		// Не вызываем nextSeq и не кодируем заново: это тот же пакет.
		if err := send(p.data, endpoint); err != nil {
			log.Printf("retry StateMsg to %s seq=%d: %v", endpoint, p.seq, err)
		}
	}
}

func (h *hostViewerJoins) playersWithViewers(
	game *pb.GameAnnouncement,
	generation uint64,
) *pb.GamePlayers {
	// Создаём новый срез. Исходный анонс публикуется из UI
	// и остаётся неизменным.
	players := append([]*pb.GamePlayer(nil), game.GetPlayers().GetPlayers()...)

	if h.generation == generation {
		for endpoint, id := range h.ids {
			players = append(players, &pb.GamePlayer{
				Id:        proto.Int32(id),
				Name:      proto.String(h.names[endpoint]),
				IpAddress: proto.String(endpoint.Addr().Unmap().String()),
				Port:      proto.Int32(int32(endpoint.Port())),
				Score:     proto.Int32(0),
				Role:      pb.NodeRole_NORMAL.Enum(),
				Status:    pb.PlayerStatus_VIEWING.Enum(),
			})
		}
	}

	sort.Slice(players, func(i, j int) bool {
		return players[i].GetId() < players[j].GetId()
	})
	return &pb.GamePlayers{Players: players}
}
