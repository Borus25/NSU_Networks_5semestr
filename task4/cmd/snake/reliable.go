//go:build linux

package main

import (
	"errors"
	"fmt"
	"net/netip"
	"time"

	pb "task4/internal/protocol"
	"task4/internal/wire"

	"google.golang.org/protobuf/proto"
)

const retryDelay = 100 * time.Millisecond
const deadDelay = time.Second
const maxWindows = 128

var errReliableFull = errors.New("reliable queue full")

type wireKey struct {
	game string
	ep   netip.AddrPort
	seq  int64
}
type windowKey struct {
	game string
	ep   netip.AddrPort
}
type cachedReply struct {
	seq      int64
	sender   int32
	receiver int32
	join     bool
	bytes    []byte
}
type replayWindow struct {
	high  int64
	slots [1024]*cachedReply
}
type pending struct {
	msg     *pb.GameMessage
	bytes   []byte
	at      time.Time
	created time.Time
	kind    string
}
type reliability struct {
	windows map[windowKey]*replayWindow
	pending map[wireKey]*pending
	sent    map[netip.AddrPort]time.Time
}

func (r *reliability) init() {
	if r.windows == nil {
		r.windows = make(map[windowKey]*replayWindow)
		r.pending = make(map[wireKey]*pending)
		r.sent = make(map[netip.AddrPort]time.Time)
	}
}
func (r *reliability) reserve(name string, ep netip.AddrPort) bool {
	r.init()
	k := windowKey{name, ep}
	if r.windows[k] != nil {
		return true
	}
	if len(r.windows) >= maxWindows {
		return false
	}
	r.windows[k] = &replayWindow{high: -1}
	return true
}

// Lookup precedes membership checks so a departed peer can retry Leave.
func (r *reliability) lookup(name string, ep netip.AddrPort, m *pb.GameMessage) ([]byte, bool) {
	r.init()
	w := r.windows[windowKey{name, ep}]
	if w == nil {
		return nil, false
	}
	n := m.GetMsgSeq()
	if n <= w.high-1024 {
		return nil, true
	}
	c := w.slots[n%1024]
	if c != nil && c.seq == n {
		if c.sender == m.GetSenderId() && c.receiver == m.GetReceiverId() && c.join == (m.GetJoin() != nil) {
			return c.bytes, true
		}
		return nil, true
	}
	return nil, false
}
func (r *reliability) remember(name string, ep netip.AddrPort, m *pb.GameMessage, b []byte) {
	w := r.windows[windowKey{name, ep}]
	if w == nil {
		return
	}
	n := m.GetMsgSeq()
	if n > w.high {
		w.high = n
	}
	if n <= w.high-1024 {
		return
	}
	w.slots[n%1024] = &cachedReply{seq: n, sender: m.GetSenderId(), receiver: m.GetReceiverId(), join: m.GetJoin() != nil, bytes: append([]byte(nil), b...)}
}
func (r *reliability) transmit(ep netip.AddrPort, b []byte, send func([]byte, netip.AddrPort) error) {
	_ = send(b, ep)
	if _, exists := r.sent[ep]; exists || len(r.sent) < maxWindows {
		r.sent[ep] = time.Now()
	}
}
func (r *reliability) queue(ep netip.AddrPort, m *pb.GameMessage, kind string, send func([]byte, netip.AddrPort) error) error {
	r.init()
	b, err := wire.EncodeDatagram(m)
	if err != nil {
		return err
	}
	k := wireKey{m.GetGameName(), ep, m.GetMsgSeq()}
	count := 0
	for old, p := range r.pending {
		if old.ep != ep {
			continue
		}
		if old.game == k.game && (old.seq <= k.seq-1024 || ((kind == "state" || kind == "steer" || kind == "ping") && p.kind == kind)) {
			delete(r.pending, old)
			continue
		}
		count++
	}
	if count >= 64 && kind != "state" && kind != "steer" && kind != "ping" {
		for old, p := range r.pending {
			if old.ep == ep && (p.kind == "state" || p.kind == "steer" || p.kind == "ping") {
				delete(r.pending, old)
				count--
				if count < 64 {
					break
				}
			}
		}
	}
	if count >= 64 {
		return fmt.Errorf("%w for %s", errReliableFull, ep)
	}
	r.pending[k] = &pending{msg: proto.Clone(m).(*pb.GameMessage), bytes: b, kind: kind, created: time.Now(), at: time.Now().Add(retryDelay)}
	r.transmit(ep, b, send)
	return nil
}
func (r *reliability) ack(ep netip.AddrPort, m *pb.GameMessage) (*pending, bool) {
	k := wireKey{m.GetGameName(), ep, m.GetMsgSeq()}
	p := r.pending[k]
	if p == nil {
		return nil, false
	}
	if m.GetReceiverId() != p.msg.GetSenderId() || (p.msg.GetReceiverId() != 0 && m.GetSenderId() != p.msg.GetReceiverId()) {
		return nil, false
	}
	delete(r.pending, k)
	return p, true
}
func (r *reliability) drop(ep netip.AddrPort) {
	for k := range r.pending {
		if k.ep == ep {
			delete(r.pending, k)
		}
	}
	delete(r.sent, ep)
}
func (r *reliability) retry(now time.Time, send func([]byte, netip.AddrPort) error) {
	for k, p := range r.pending {
		if !now.Before(p.at) {
			p.at = now.Add(retryDelay)
			r.transmit(k.ep, p.bytes, send)
		}
	}
}
func (r *reliability) migrate(name string, old, next netip.AddrPort, id int32) {
	for k, p := range r.pending {
		if k.game != name || k.ep != old {
			continue
		}
		delete(r.pending, k)
		if p.kind == "ping" {
			continue
		}
		p.msg.ReceiverId = proto.Int32(id)
		b, err := wire.EncodeDatagram(p.msg)
		if err != nil {
			continue
		}
		p.bytes = b
		p.at = time.Time{}
		r.pending[wireKey{name, next, k.seq}] = p
	}
}
