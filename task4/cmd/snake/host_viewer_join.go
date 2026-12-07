//go:build linux

package main

import (
	"net/netip"
	"time"

	"google.golang.org/protobuf/proto"

	pb "task4/internal/protocol"
)

type hostViewerJoins struct {
	generation uint64
	ids        map[netip.AddrPort]int32
	names      map[netip.AddrPort]string
	nextID     int32
	left       map[netip.AddrPort]viewerDeparture
	lastSeen   map[netip.AddrPort]time.Time
	joinSeq    map[netip.AddrPort]int64
}

type viewerDeparture struct {
	id  int32
	seq int64
}

func (h *hostViewerJoins) reply(
	hosted *hostedGames,
	from netip.AddrPort,
	msg *pb.GameMessage,
) *pb.GameMessage {
	join := msg.GetJoin()
	if join == nil ||
		msg.GetProtocolVersion() != 2 ||
		msg.MsgSeq == nil || msg.GetMsgSeq() < 0 ||
		join.RequestedStatus == nil ||
		join.GetRequestedStatus() != pb.PlayerStatus_VIEWING ||
		!validMatchName(join.GetPlayerName(), 24) ||
		!from.IsValid() || from.Port() == 0 {
		return nil
	}

	generation := hosted.generation.Load()
	game := hosted.active.Load()
	if game == nil || generation != hosted.generation.Load() ||
		join.GetGameName() != game.GetGameName() ||
		msg.GetGameName() != game.GetGameName() {
		return nil
	}

	if h.ids == nil || h.generation != generation {
		h.generation = generation
		h.ids = make(map[netip.AddrPort]int32)
		h.names = make(map[netip.AddrPort]string)
		h.nextID = 2 // ID 1 занят ведущим.
		h.left = make(map[netip.AddrPort]viewerDeparture)
		h.lastSeen = make(map[netip.AddrPort]time.Time)
		h.joinSeq = make(map[netip.AddrPort]int64)
	}

	if old, ok := h.left[from]; ok && msg.GetMsgSeq() <= old.seq {
		return nil // Старый Join не должен восстановить вышедшего зрителя.
	}

	const masterID int32 = 1
	const maxParticipants = 6

	id, known := h.ids[from]
	if !known {
		// В текущем движке один участник уже занят ведущим.
		if len(h.ids) >= maxParticipants-1 {
			return nil
		}
		if h.nextID == 1<<31-1 {
			return nil
		}
		id = h.nextID
		h.nextID++
		h.ids[from] = id
		h.names[from] = join.GetPlayerName()
		h.lastSeen[from] = time.Now()
		h.joinSeq[from] = msg.GetMsgSeq()
	}

	if msg.GetMsgSeq() > h.joinSeq[from] {
		h.joinSeq[from] = msg.GetMsgSeq()
	}

	return &pb.GameMessage{
		MsgSeq:          proto.Int64(msg.GetMsgSeq()),
		ProtocolVersion: proto.Uint32(2),
		GameName:        proto.String(game.GetGameName()),
		SenderId:        proto.Int32(masterID),
		ReceiverId:      proto.Int32(id),
		Type:            &pb.GameMessage_Ack{Ack: &pb.GameMessage_AckMsg{}},
	}
}

func (h *hostViewerJoins) leave(
	hosted *hostedGames,
	from netip.AddrPort,
	msg *pb.GameMessage,
) (ack *pb.GameMessage, removed bool) {
	const masterID int32 = 1

	if msg.GetLeave() == nil || msg.GetProtocolVersion() != 2 ||
		msg.MsgSeq == nil || msg.GetMsgSeq() < 0 ||
		msg.GetReceiverId() != masterID || msg.GetSenderId() <= masterID {
		return nil, false
	}

	generation := hosted.generation.Load()
	game := hosted.active.Load()
	if game == nil || generation != hosted.generation.Load() ||
		h.generation != generation || msg.GetGameName() != game.GetGameName() {
		return nil, false
	}

	id, seq := msg.GetSenderId(), msg.GetMsgSeq()

	// Повтор того же Leave: отвечаем снова, но никого не удаляем.
	if old, ok := h.left[from]; !ok || old.id != id || old.seq != seq {
		if h.ids[from] != id {
			return nil, false
		}
		delete(h.ids, from)
		delete(h.names, from)
		h.left[from] = viewerDeparture{id: id, seq: seq}
		removed = true
	}

	return &pb.GameMessage{
		MsgSeq:          proto.Int64(seq),
		ProtocolVersion: proto.Uint32(2),
		GameName:        proto.String(game.GetGameName()),
		SenderId:        proto.Int32(masterID),
		ReceiverId:      proto.Int32(id),
		Type:            &pb.GameMessage_Ack{Ack: &pb.GameMessage_AckMsg{}},
	}, removed
}

func (h *hostViewerJoins) expire(
	now time.Time, hosted *hostedGames,
) bool {
	const viewerTimeout = 7 * time.Second

	if hosted.active.Load() == nil || h.generation != hosted.generation.Load() {
		return false
	}

	changed := false
	for endpoint, seen := range h.lastSeen {
		if now.Sub(seen) < viewerTimeout {
			continue
		}

		// Не даём запоздавшему Join восстановить удалённую запись.
		// id=0 отличает таймаут от настоящего Leave.
		h.left[endpoint] = viewerDeparture{seq: h.joinSeq[endpoint]}
		delete(h.ids, endpoint)
		delete(h.names, endpoint)
		delete(h.lastSeen, endpoint)
		delete(h.joinSeq, endpoint)
		changed = true
	}
	return changed
}
