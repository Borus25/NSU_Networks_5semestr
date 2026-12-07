//go:build linux

package main

import (
	"fmt"
	"net/netip"
	"task4/internal/localgame"
	"time"

	pb "task4/internal/protocol"
	"task4/internal/wire"

	"google.golang.org/protobuf/proto"
)

type viewerJoinRequest struct {
	endpoint netip.AddrPort
	game     string
	player   string
	finish   func(error)
	draw     func(localgame.Snapshot)
	done     <-chan struct{}
}

type viewerSession struct {
	req           viewerJoinRequest
	masterID      int32
	playerID      int32
	width, height int
	lastOrder     int32
	firstDeadline time.Time
	lastFrameAt   time.Time
}

type pendingViewerJoin struct {
	req      viewerJoinRequest
	seq      int64
	data     []byte
	retryAt  time.Time
	deadline time.Time
}

type pendingViewerLeave struct {
	session  *viewerSession
	seq      int64
	data     []byte
	retryAt  time.Time
	deadline time.Time
}

func beginViewerLeave(
	now time.Time, seq int64, v *viewerSession,
) (*pendingViewerLeave, error) {
	msg := &pb.GameMessage{
		MsgSeq:          proto.Int64(seq),
		ProtocolVersion: proto.Uint32(2),
		GameName:        proto.String(v.req.game),
		SenderId:        proto.Int32(v.playerID),
		ReceiverId:      proto.Int32(v.masterID),
		Type:            &pb.GameMessage_Leave{Leave: &pb.GameMessage_LeaveMsg{}},
	}
	data, err := wire.EncodeDatagram(msg)
	if err != nil {
		return nil, err
	}
	return &pendingViewerLeave{
		session:  v,
		seq:      seq,
		data:     data,
		retryAt:  now,
		deadline: now.Add(3 * time.Second),
	}, nil
}

func (p *pendingViewerLeave) matchesACK(
	from netip.AddrPort, msg *pb.GameMessage,
) bool {
	v := p.session
	return from == v.req.endpoint &&
		msg.GetAck() != nil &&
		msg.GetProtocolVersion() == 2 &&
		msg.GetGameName() == v.req.game &&
		msg.MsgSeq != nil && msg.GetMsgSeq() == p.seq &&
		msg.GetSenderId() == v.masterID &&
		msg.GetReceiverId() == v.playerID
}

func beginViewerJoin(
	now time.Time, seq int64, req viewerJoinRequest,
) (*pendingViewerJoin, error) {
	if !req.endpoint.IsValid() || req.endpoint.Port() == 0 {
		return nil, fmt.Errorf("у игры нет корректного UDP-адреса")
	}

	msg, err := wire.NewViewerJoin(seq, req.game, req.player)
	if err != nil {
		return nil, err
	}
	data, err := wire.EncodeDatagram(msg)
	if err != nil {
		return nil, err
	}

	return &pendingViewerJoin{
		req:      req,
		seq:      seq,
		data:     data,
		retryAt:  now,
		deadline: now.Add(3 * time.Second),
	}, nil
}

func (p *pendingViewerJoin) accept(
	from netip.AddrPort, msg *pb.GameMessage,
) bool {
	id, ok := wire.MatchViewerJoinACK(msg, from, p.req.endpoint, p.req.game, p.seq)
	if !ok {
		return false
	}

	// Диагностика рукопожатия. Когда появится клиентская сессия,
	// передадим ей id и продолжим ждать первый StateMsg.
	fmt.Printf("viewer Join ACK: game=%q master=%s player_id=%d\n",
		p.req.game, from, id)
	p.req.finish(nil)
	return true
}
