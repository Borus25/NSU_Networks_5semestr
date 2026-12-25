//go:build linux

package main

import (
	"context"
	"errors"
	"log"
	"math"
	"math/rand"
	"net"
	"net/netip"
	"os"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"task4/internal/discovery"
	"task4/internal/game"
	pb "task4/internal/protocol"
	"task4/internal/transport"
	"task4/internal/wire"

	"google.golang.org/protobuf/proto"
)

type command struct {
	lan          bool
	kind         string
	name, player string
	cfg          *pb.GameConfig
	ep           netip.AddrPort
	status       pb.PlayerStatus
	dir          game.Direction
}
type screen struct {
	Rows              []discovery.Entry
	State             *wire.State
	Me                game.PlayerID
	Name, Info, Error string
	Busy, Exit        bool
}
type joining struct {
	ghostLAN                         bool
	ep                               netip.AddrPort
	name                             string
	seq                              int64
	id, master                       game.PlayerID
	hint                             game.PlayerID
	cfg                              *pb.GameConfig
	early                            *pb.GameMessage
	deadline, nextDiscover, lastRecv time.Time
	searching                        bool
	recovered                        bool
	request                          *pb.GameMessage
}
type deferredRole struct {
	sender, receiver *pb.NodeRole
	order            int32
}

type session struct {
	ghostLAN               bool
	ghost                  bool
	deferredStatus         *pb.PlayerStatus
	deferredRoles          map[game.PlayerID]deferredRole
	leavePeer              game.PlayerID
	name                   string
	cfg                    *pb.GameConfig
	me, master             game.PlayerID
	state                  wire.State
	match                  *game.Match
	turns                  map[game.PlayerID]game.Direction
	steerSeq, statusSeq    map[game.PlayerID]int64
	received               map[netip.AddrPort]time.Time
	retired                map[netip.AddrPort]bool
	nextTick, nextAnnounce time.Time
	leaving                bool
	quit                   bool
	leaveAt                time.Time
	leaveStage             string
	leaveSeq               int64
	roleOrder              int32
	statusCheck            *statusCheck
}
type statusCheck struct {
	want       pb.PlayerStatus
	afterOrder int32
}
type node struct {
	u                *transport.UDP
	r                reliability
	cat              discovery.Catalog
	course           netip.AddrPort
	seq              int64
	session          *session
	joining          *joining
	output           chan screen
	info, err        string
	nextUI, nextPoll time.Time
	exit             bool
}

func validName(s string, n int) bool { return len(s) > 0 && len(s) <= n && utf8.ValidString(s) }
func configOK(c *pb.GameConfig) bool {
	return c != nil && c.GetWidth() >= 10 && c.GetWidth() <= 100 && c.GetHeight() >= 10 && c.GetHeight() <= 100 && c.GetFoodStatic() >= 0 && c.GetFoodStatic() <= 10 && c.GetStateDelayMs() >= 100 && c.GetStateDelayMs() <= 3000
}
func (n *node) number() int64 {
	if n.seq == math.MaxInt64 {
		n.fail("исчерпан msg_seq")
		n.exit = true
		return math.MaxInt64
	}
	v := n.seq
	n.seq++
	return v
}
func (n *node) message() *pb.GameMessage {
	m := &pb.GameMessage{MsgSeq: proto.Int64(n.number()), ProtocolVersion: proto.Uint32(2)}
	if s := n.session; s != nil {
		m.GameName = proto.String(s.name)
		m.SenderId = proto.Int32(int32(s.me))
	}
	return m
}
func (n *node) queue(ep netip.AddrPort, m *pb.GameMessage, kind string) error {
	if n.exit {
		return context.Canceled
	}
	s := n.session
	var expired *statusCheck

	if s != nil && !s.isMaster() && !s.leaving && ep == s.masterEndpoint() {
		for k, p := range n.r.pending {
			if k.ep != ep || k.game != m.GetGameName() ||
				p.kind != "status" || k.seq > m.GetMsgSeq()-1024 {
				continue
			}

			if change := p.msg.GetPlayerStatusChange(); change != nil {
				expired = &statusCheck{
					want:       change.GetStatus(),
					afterOrder: s.state.Order,
				}
				break
			}
		}
	}

	err := n.r.queue(ep, m, kind, n.u.Send)
	if err != nil && !errors.Is(err, errReliableFull) {
		n.fail(err.Error())
		return err
	}

	if expired != nil {
		s.statusCheck = expired
		n.info = "Ответ на смену статуса не получен; ждём свежий снимок"
	}

	return err
}
func (n *node) plain(ep netip.AddrPort, m *pb.GameMessage) []byte {
	if n.exit {
		return nil
	}
	b, err := wire.EncodeDatagram(m)
	if err != nil {
		n.fail(err.Error())
		return nil
	}
	n.r.transmit(ep, b, n.u.Send)
	return b
}
func (n *node) fail(text string) {
	n.err = text
	n.info = "Сессия завершена"
	n.session = nil
	n.joining = nil
	n.r = reliability{}
	n.r.init()
}
func (n *node) finish() {
	quit := n.session != nil && n.session.quit
	n.session = nil
	n.joining = nil
	n.r = reliability{}
	n.r.init()
	n.info = "Каталог"
	if quit {
		n.exit = true
	}
}
func (n *node) reply(ep netip.AddrPort, in *pb.GameMessage, id game.PlayerID, problem error) {
	sender := game.PlayerID(0)
	if n.session != nil {
		sender = n.session.me
	} else if n.joining != nil {
		sender = n.joining.id
	}
	m := &pb.GameMessage{MsgSeq: proto.Int64(in.GetMsgSeq()), ProtocolVersion: proto.Uint32(2), GameName: proto.String(in.GetGameName()), Type: &pb.GameMessage_Ack{Ack: &pb.GameMessage_AckMsg{}}}
	if sender > 0 {
		m.SenderId = proto.Int32(int32(sender))
	}
	if id > 0 {
		m.ReceiverId = proto.Int32(int32(id))
	}
	if problem != nil {
		text := problem.Error()
		for len(text) > 128 {
			_, size := utf8.DecodeLastRuneInString(text)
			text = text[:len(text)-size]
		}
		m.MsgSeq = proto.Int64(n.number())
		m.Type = &pb.GameMessage_Error{Error: &pb.GameMessage_ErrorMsg{ErrorMessage: proto.String(text), RequestSeq: proto.Int64(in.GetMsgSeq())}}
		if err := n.queue(ep, m, "error"); err != nil {
			return
		}
		if p := n.r.pending[wireKey{m.GetGameName(), ep, m.GetMsgSeq()}]; p != nil {
			n.r.remember(in.GetGameName(), ep, in, p.bytes)
		}
		return
	}
	b := n.plain(ep, m)
	n.r.remember(in.GetGameName(), ep, in, b)
}
func (s *session) isMaster() bool                 { return s.me == s.master }
func (s *session) masterEndpoint() netip.AddrPort { return s.state.Peers[s.master].Endpoint }
func (s *session) deputy() game.PlayerID {
	for id, p := range s.state.Peers {
		if p.Role == pb.NodeRole_DEPUTY {
			return id
		}
	}
	return 0
}
func (n *node) chooseDeputy() (game.PlayerID, bool) {
	s := n.session
	if s == nil {
		return 0, false
	}
	if id := s.deputy(); id > 0 {
		return id, false
	}
	ids := make([]int, 0, len(s.state.Peers))
	for id := range s.state.Peers {
		if id != s.me {
			ids = append(ids, int(id))
		}
	}
	sort.Ints(ids)
	if len(ids) == 0 {
		return 0, false
	}
	id := game.PlayerID(ids[0])
	p := s.state.Peers[id]
	p.Role = pb.NodeRole_DEPUTY
	s.state.Peers[id] = p
	return id, true
}
func (n *node) roleNotice(id game.PlayerID, sender, receiver *pb.NodeRole, order int32) {
	s := n.session
	if s == nil {
		return
	}
	if s.deferredRoles == nil {
		s.deferredRoles = make(map[game.PlayerID]deferredRole)
	}
	if prev, ok := s.deferredRoles[id]; ok && prev.sender != nil && receiver != nil {
		sender = prev.sender
	}
	s.deferredRoles[id] = deferredRole{sender, receiver, order}
	n.flushRole(id)
}

func (n *node) flushRole(id game.PlayerID) {
	s := n.session
	if s == nil || !s.isMaster() || s.leaving {
		return
	}
	role, ok := s.deferredRoles[id]
	if !ok {
		return
	}
	p, exists := s.state.Peers[id]
	if !exists || (role.receiver != nil && p.Role != *role.receiver) {
		delete(s.deferredRoles, id)
		return
	}
	m := n.message()
	m.ReceiverId = proto.Int32(int32(id))
	m.Type = &pb.GameMessage_NodeRoleChange{NodeRoleChange: &pb.GameMessage_NodeRoleChangeMsg{
		SenderRole: role.sender, ReceiverRole: role.receiver, StateOrder: proto.Int32(role.order),
	}}
	if n.queue(p.Endpoint, m, "role") == nil {
		delete(s.deferredRoles, id)
	}
}
func (n *node) publish(changed bool) {
	s := n.session
	if s == nil || !s.isMaster() {
		return
	}
	if changed {
		if s.state.Order == math.MaxInt32 {
			n.fail("исчерпан state_order")
			return
		}
		s.state.Order++
	}
	s.state.Game = s.match.Snapshot()
	if len(s.state.Game.Players) == 0 {
		n.finish()
		return
	}
	id, assigned := n.chooseDeputy()
	if assigned {
		role := pb.NodeRole_DEPUTY
		n.roleNotice(id, nil, &role, s.state.Order)
		if n.session != s || n.exit {
			return
		}
	}
	payload, err := wire.EncodeState(s.state, s.me, s.ghostLAN)
	if err != nil {
		n.fail("State: " + err.Error())
		return
	}
	for id, p := range s.state.Peers {
		if id == s.me {
			continue
		}
		m := n.message()
		if n.session != s || n.exit {
			return
		}
		m.ReceiverId = proto.Int32(int32(id))
		m.Type = &pb.GameMessage_State{State: &pb.GameMessage_StateMsg{State: payload}}
		n.queue(p.Endpoint, m, "state")
		if n.session != s || n.exit {
			return
		}
	}
}
func (n *node) announce(to netip.AddrPort) {
	if n.session != nil && n.session.ghostLAN && to.IsValid() && to == n.course {
		return
	}
	s := n.session
	if s == nil || !s.isMaster() {
		return
	}
	payload, err := wire.EncodeState(s.state, s.me, s.ghostLAN)
	if err != nil {
		n.fail(err.Error())
		return
	}
	g := &pb.GameAnnouncement{GameName: proto.String(s.name), Config: proto.Clone(s.cfg).(*pb.GameConfig), Players: payload.Players, CanJoin: proto.Bool(!s.leaving && s.match.CanAddPlaying())}
	m := wire.NewAnnouncement(n.number(), g)
	b, err := wire.EncodeDatagram(m)
	if err != nil {
		n.fail(err.Error())
		return
	}
	if to.IsValid() {
		n.r.transmit(to, b, n.u.Send)
	} else {
		for _, err := range n.u.Announce(b) {
			log.Print(err)
		}
	}
}
func localEndpoint(port uint16) netip.AddrPort {
	ifaces, _ := net.Interfaces()
	for _, i := range ifaces {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			p, e := netip.ParsePrefix(a.String())
			if e == nil && p.Addr().Is4() {
				return netip.AddrPortFrom(p.Addr(), port)
			}
		}
	}
	return netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), port)
}
func (n *node) create(c command) {
	ghostLAN := os.Getenv("SNAKE_CHEATS") == "1"
	if ghostLAN && !strings.HasPrefix(c.name, "[GHOST] ") {
		c.name = "[GHOST] " + c.name
	}

	if !validName(c.name, 32) || !validName(c.player, 24) || !configOK(c.cfg) {
		n.err = "Некорректное имя или параметры"
		return
	}
	b, _ := game.NewBoard(int(c.cfg.GetWidth()), int(c.cfg.GetHeight()))
	m, e := game.NewMatch(b, int(c.cfg.GetFoodStatic()), rand.New(rand.NewSource(time.Now().UnixNano())))
	if e != nil {
		n.err = e.Error()
		return
	}
	id, e := m.AddPlayer(c.player, game.Playing)
	if e != nil {
		n.err = e.Error()
		return
	}
	now := time.Now()
	n.r = reliability{}
	n.r.init()
	n.session = &session{ghostLAN: ghostLAN, name: c.name, cfg: proto.Clone(c.cfg).(*pb.GameConfig), me: id, master: id, match: m, state: wire.State{Order: 0, Game: m.Snapshot(), Peers: map[game.PlayerID]wire.Peer{id: {Role: pb.NodeRole_MASTER, Type: pb.PlayerType_HUMAN, Endpoint: localEndpoint(n.u.LocalAddr().Port())}}}, turns: make(map[game.PlayerID]game.Direction), steerSeq: make(map[game.PlayerID]int64), statusSeq: make(map[game.PlayerID]int64), received: make(map[netip.AddrPort]time.Time), nextTick: now.Add(time.Duration(c.cfg.GetStateDelayMs()) * time.Millisecond)}
	n.publish(false)
	n.info = "Матч создан"
}
func (n *node) startJoin(c command) {
	if !validName(c.name, 32) || !validName(c.player, 24) || !c.ep.IsValid() || (c.status != pb.PlayerStatus_PLAYING && c.status != pb.PlayerStatus_VIEWING) {
		n.err = "Некорректный запрос входа"
		return
	}
	n.r = reliability{}
	n.r.init()
	n.r.reserve(c.name, c.ep)
	m := n.message()
	m.GameName = proto.String(c.name)
	m.Type = &pb.GameMessage_Join{Join: &pb.GameMessage_JoinMsg{GameName: proto.String(c.name), PlayerName: proto.String(c.player), RequestedStatus: c.status.Enum(), PlayerType: pb.PlayerType_HUMAN.Enum()}}
	n.joining = &joining{ghostLAN: c.lan && c.ep != n.course && os.Getenv("SNAKE_CHEATS") == "1" && strings.HasPrefix(c.name, "[GHOST] "), ep: c.ep, name: c.name, seq: m.GetMsgSeq(), cfg: c.cfg, request: proto.Clone(m).(*pb.GameMessage), deadline: time.Now().Add(5 * time.Second)}
	n.queue(c.ep, m, "join")
	n.info = "Подключение…"
}
func (n *node) steer(d game.Direction) {
	s := n.session
	if s == nil || s.leaving || d < game.Up || d > game.Right {
		return
	}
	var player game.Player
	found := false
	for _, p := range s.state.Game.Players {
		if p.ID == s.me {
			player = p
			found = true
		}
	}
	if !found || player.Status != game.Playing {
		return
	}
	if s.isMaster() {
		n.acceptTurn(s.me, d)
		return
	}
	m := n.message()
	m.ReceiverId = proto.Int32(int32(s.master))
	m.Type = &pb.GameMessage_Steer{Steer: &pb.GameMessage_SteerMsg{Direction: pb.Direction(d).Enum()}}
	n.queue(s.masterEndpoint(), m, "steer")
}
func (n *node) acceptTurn(id game.PlayerID, d game.Direction) bool {
	s := n.session
	if d < game.Up || d > game.Right {
		return false
	}
	b, _ := game.NewBoard(s.state.Game.Width, s.state.Game.Height)
	for _, snake := range s.state.Game.Snakes {
		if snake.PlayerID == id {
			next, _ := b.Next(snake.Body[0], d)
			if next != snake.Body[1] {
				s.turns[id] = d
				return true
			}
			return false
		}
	}
	return false
}
func (n *node) status(status pb.PlayerStatus) {
	s := n.session
	if s == nil || s.leaving {
		return
	}
	if s.isMaster() {
		old, _ := s.match.Player(s.me)
		if e := s.match.SetStatus(s.me, game.PlayerStatus(status)); e != nil {
			n.err = e.Error()
			return
		}
		delete(s.turns, s.me)
		n.publish(old.Status != game.PlayerStatus(status))
		return
	}
	if s.deferredStatus != nil {
		n.info = "Предыдущий запрос ждёт места в очереди"
		return
	}
	if s.statusCheck != nil {
		n.info = "Дождись свежего снимка после предыдущего запроса"
		return
	}

	for k, p := range n.r.pending {
		if k.ep == s.masterEndpoint() && p.kind == "status" {
			n.err = "Предыдущая смена статуса ещё ожидает ответа"
			return
		}
	}
	m := n.message()
	m.ReceiverId = proto.Int32(int32(s.master))
	m.Type = &pb.GameMessage_PlayerStatusChange{PlayerStatusChange: &pb.GameMessage_PlayerStatusChangeMsg{Status: status.Enum()}}
	if errors.Is(n.queue(s.masterEndpoint(), m, "status"), errReliableFull) {
		s.deferredStatus = status.Enum()
		n.info = "Смена статуса ждёт места в очереди"
	}
}
func (n *node) leave(quit bool) {
	s := n.session
	if s == nil {
		n.joining = nil
		n.r = reliability{}
		n.r.init()
		if quit {
			n.exit = true
		}
		return
	}
	if s.leaving {
		s.quit = s.quit || quit
		return
	}
	s.leaving = true
	s.quit = quit
	s.leavePeer = s.master
	s.leaveStage = "queue-leave"
	n.info = "Выход…"
	if s.isMaster() {
		s.leavePeer = s.deputy()
		if s.leavePeer == 0 {
			n.finish()
			return
		}
		s.leaveStage = "queue-snapshot"
	}
	n.flushLeave(time.Now())
}

func (n *node) flushLeave(now time.Time) {
	s := n.session
	if s == nil || !s.leaving {
		return
	}
	stage := s.leaveStage
	switch stage {
	case "snapshot", "transfer", "leave":
		if now.Sub(s.leaveAt) >= deadDelay {
			n.finish()
		}
		return
	}
	peer, ok := s.state.Peers[s.leavePeer]
	if !ok || now.Sub(s.received[peer.Endpoint]) >= deadDelay {
		n.finish()
		return
	}
	m := n.message()
	m.ReceiverId = proto.Int32(int32(s.leavePeer))
	var kind, waiting string
	switch stage {
	case "queue-leave":
		kind, waiting = "leave", "leave"
		m.Type = &pb.GameMessage_Leave{Leave: &pb.GameMessage_LeaveMsg{}}
	case "queue-snapshot":
		kind, waiting = "handoff-state", "snapshot"
		payload, err := wire.EncodeState(s.state, s.me, s.ghostLAN)
		if err != nil {
			n.fail(err.Error())
			return
		}
		m.Type = &pb.GameMessage_State{State: &pb.GameMessage_StateMsg{State: payload}}
	case "queue-transfer":
		if s.state.Order == math.MaxInt32 {
			n.finish()
			return
		}
		kind, waiting = "transfer", "transfer"
		m.Type = &pb.GameMessage_NodeRoleChange{NodeRoleChange: &pb.GameMessage_NodeRoleChangeMsg{
			SenderRole: pb.NodeRole_NORMAL.Enum(), ReceiverRole: pb.NodeRole_MASTER.Enum(),
			StateOrder: proto.Int32(s.state.Order + 1),
		}}
	default:
		return
	}
	if n.queue(peer.Endpoint, m, kind) == nil {
		s.leaveStage, s.leaveSeq, s.leaveAt = waiting, m.GetMsgSeq(), now
	}
}
func (n *node) command(c command) {
	if c.kind == "quit" {
		n.leave(true)
		return
	}
	switch c.kind {
	case "create":
		if n.session == nil && n.joining == nil {
			n.create(c)
		}
	case "join":
		if n.session == nil && n.joining == nil {
			n.startJoin(c)
		}
	case "server":
		if n.session == nil && n.joining == nil {
			if !n.course.IsValid() {
				n.err = "DNS сервера курса ещё не разрешён"
			} else {
				c.ep = n.course
				n.startJoin(c)
			}
		}
	case "ghost":
		s := n.session
		if s == nil || !s.isMaster() || !s.ghostLAN || s.leaving {
			n.info = "F9: только ведущий LAN-матча [GHOST], созданного с SNAKE_CHEATS=1"
			return
		}
		s.ghost = !s.ghost
		return
	case "steer":
		n.steer(c.dir)
	case "status":
		n.status(c.status)
	case "leave":
		n.leave(false)
	case "invite":
		if n.session != nil && n.session.ghostLAN {
			n.info = "В отладочный матч [GHOST] нельзя приглашать сервер курса"
			return
		}
		if n.course.IsValid() {
			n.announce(n.course)
		} else {
			n.err = "Адрес сервера курса пока не разрешён"
		}
	}
}

func (n *node) handleJoin(ep netip.AddrPort, m *pb.GameMessage) {
	s := n.session
	j := m.GetJoin()
	if s == nil || !s.isMaster() || s.leaving || m.GetGameName() != s.name || j.GetGameName() != s.name {
		return
	}
	if !validName(j.GetPlayerName(), 24) || (j.GetRequestedStatus() != pb.PlayerStatus_PLAYING && j.GetRequestedStatus() != pb.PlayerStatus_VIEWING) || (j.GetPlayerType() != pb.PlayerType_HUMAN && j.GetPlayerType() != pb.PlayerType_ROBOT) {
		return
	}
	if b, found := n.r.lookup(s.name, ep, m); found {
		if b != nil {
			n.r.transmit(ep, b, n.u.Send)
			for _, p := range s.state.Peers {
				if p.Endpoint == ep {
					s.received[ep] = time.Now()
				}
			}
		}
		return
	}
	known := game.PlayerID(0)
	for id, p := range s.state.Peers {
		if p.Endpoint == ep {
			known = id
		}
	}
	if m.ReceiverId != nil && m.GetReceiverId() != int32(s.me) {
		return
	}
	if m.SenderId != nil && (known == 0 || m.GetSenderId() != int32(known)) {
		return
	}
	if !n.r.reserve(s.name, ep) {
		return
	}
	outstanding := 0
	for k := range n.r.pending {
		if k.ep == ep {
			outstanding++
		}
	}
	if outstanding >= 60 {
		return
	}
	for id, p := range s.state.Peers {
		if p.Endpoint == ep {
			s.received[ep] = time.Now()
			n.reply(ep, m, id, nil)
			n.publish(false)
			return
		}
	}
	id, err := s.match.AddPlayer(j.GetPlayerName(), game.PlayerStatus(j.GetRequestedStatus()))
	if err != nil {
		n.reply(ep, m, 0, err)
		return
	}
	s.state.Peers[id] = wire.Peer{Endpoint: ep, Role: pb.NodeRole_NORMAL, Type: j.GetPlayerType()}
	s.received[ep] = time.Now()
	n.reply(ep, m, id, nil)
	n.publish(true)
}
func (n *node) remove(id game.PlayerID) {
	s := n.session
	p := s.state.Peers[id]
	s.match.RemovePlayer(id)
	delete(s.state.Peers, id)
	delete(s.deferredRoles, id)
	delete(s.received, p.Endpoint)
	delete(s.turns, id)
	delete(s.steerSeq, id)
	delete(s.statusSeq, id)
	n.r.drop(p.Endpoint)
}
func (n *node) masterRequest(ep netip.AddrPort, m *pb.GameMessage) {
	s := n.session
	id := game.PlayerID(m.GetSenderId())
	p, ok := s.state.Peers[id]
	if !ok || id == s.me || p.Endpoint != ep || m.GetReceiverId() != int32(s.me) {
		return
	}
	valid := m.GetPing() != nil || m.GetLeave() != nil
	if st := m.GetPlayerStatusChange(); st != nil {
		valid = st.GetStatus() == pb.PlayerStatus_PLAYING || st.GetStatus() == pb.PlayerStatus_VIEWING
	}
	if st := m.GetSteer(); st != nil {
		player, _ := s.match.Player(id)
		valid = player.Status == game.Playing && st.GetDirection() >= pb.Direction_UP && st.GetDirection() <= pb.Direction_RIGHT
	}
	if !valid {
		return
	}
	if !n.r.reserve(s.name, ep) {
		return
	}
	s.received[ep] = time.Now()
	// Defer, do not execute or cache, a status request if no reliable response
	// capacity remains. Its sender will retry with the same sequence.
	if m.GetPlayerStatusChange() != nil {
		controls := 0
		for k, p := range n.r.pending {
			if k.ep == ep && p.kind != "state" && p.kind != "steer" && p.kind != "ping" {
				controls++
			}
		}
		if controls >= 60 {
			return
		}
	}
	switch {
	case m.GetPing() != nil:
		n.reply(ep, m, id, nil)
	case m.GetLeave() != nil:
		n.reply(ep, m, id, nil)
		n.remove(id)
		n.publish(true)
	case m.GetSteer() != nil:
		old, seen := s.steerSeq[id]
		if !seen || m.GetMsgSeq() > old {
			if n.acceptTurn(id, game.Direction(m.GetSteer().GetDirection())) {
				s.steerSeq[id] = m.GetMsgSeq()
			}
		}
		n.reply(ep, m, id, nil)
	case m.GetPlayerStatusChange() != nil:
		old, seen := s.statusSeq[id]
		if seen && m.GetMsgSeq() <= old {
			n.reply(ep, m, id, nil)
			n.publish(false)
			return
		}
		s.statusSeq[id] = m.GetMsgSeq()
		player, _ := s.match.Player(id)
		status := game.PlayerStatus(m.GetPlayerStatusChange().GetStatus())
		err := s.match.SetStatus(id, status)
		n.reply(ep, m, id, err)
		if err == nil {
			changed := player.Status != status
			if changed {
				delete(s.turns, id)
			}
			n.publish(changed)
		}
	}
}
func (n *node) switchMaster(id game.PlayerID, ep netip.AddrPort) {
	s := n.session
	old := s.masterEndpoint()
	if s.retired == nil {
		s.retired = make(map[netip.AddrPort]bool)
	}
	s.retired[old] = true
	s.master = id
	n.r.migrate(s.name, old, ep, int32(id))
	s.received[ep] = time.Now()
	n.info = "Переключение на нового ведущего"
}
func (n *node) promote(order int32) {
	s := n.session
	if s == nil || s.isMaster() {
		return
	}
	old := s.master
	oldEP := s.masterEndpoint()
	if s.retired == nil {
		s.retired = make(map[netip.AddrPort]bool)
	}
	s.retired[oldEP] = true
	m, err := game.RestoreMatch(s.state.Game, rand.New(rand.NewSource(time.Now().UnixNano())), s.ghostLAN)
	if err != nil {
		n.fail("Восстановление: " + err.Error())
		return
	}
	localRequests := make([]*pending, 0)
	for k, p := range n.r.pending {
		if k.ep == oldEP && (p.kind == "status" || p.kind == "steer") {
			localRequests = append(localRequests, p)
		}
	}
	sort.Slice(localRequests, func(i, j int) bool { return localRequests[i].msg.GetMsgSeq() < localRequests[j].msg.GetMsgSeq() })
	m.RemovePlayer(old)
	delete(s.state.Peers, old)
	n.r.drop(oldEP)
	s.master = s.me
	s.match = m
	p := s.state.Peers[s.me]
	p.Role = pb.NodeRole_MASTER
	s.state.Peers[s.me] = p
	if s.roleOrder > s.state.Order {
		s.state.Order = s.roleOrder
	}
	if order <= s.state.Order {
		if s.state.Order == math.MaxInt32 {
			n.fail("исчерпан state_order")
			return
		}
		order = s.state.Order + 1
	}
	s.state.Order = order
	s.turns = make(map[game.PlayerID]game.Direction)
	s.steerSeq = make(map[game.PlayerID]int64)
	s.statusSeq = make(map[game.PlayerID]int64)
	now := time.Now()
	s.received = make(map[netip.AddrPort]time.Time)
	for id, p := range s.state.Peers {
		if id != s.me {
			s.received[p.Endpoint] = now
		}
	}
	s.nextTick = now.Add(time.Duration(s.cfg.GetStateDelayMs()) * time.Millisecond)
	for _, request := range localRequests {
		if change := request.msg.GetPlayerStatusChange(); change != nil {
			if err := m.SetStatus(s.me, game.PlayerStatus(change.GetStatus())); err != nil {
				n.err = err.Error()
			}
			delete(s.turns, s.me)
		}
		s.state.Game = m.Snapshot()
		if steer := request.msg.GetSteer(); steer != nil {
			n.acceptTurn(s.me, game.Direction(steer.GetDirection()))
		}
	}
	n.publish(false)
	role := pb.NodeRole_MASTER
	for id := range s.state.Peers {
		if id != s.me {
			n.roleNotice(id, &role, nil, s.state.Order)
		}
	}
	n.info = "Этот узел стал MASTER"
}
func (n *node) applyState(ep netip.AddrPort, m *pb.GameMessage) bool {
	s := n.session
	sender := game.PlayerID(m.GetSenderId())
	if m.GetReceiverId() != int32(s.me) {
		return false
	}
	current := sender == s.master && ep == s.masterEndpoint()
	deputy := s.deputy()
	candidate := sender == deputy && sender != s.me && s.state.Peers[deputy].Endpoint == ep && m.GetState().GetState().GetStateOrder() > s.state.Order
	if !current && !candidate {
		return false
	}
	decoded, err := wire.DecodeState(s.cfg, m.GetState().GetState(), sender, ep, s.ghostLAN)
	if err != nil {
		return false
	}
	if _, ok := decoded.Peers[s.me]; !ok {
		return false
	}
	if candidate {
		n.switchMaster(sender, ep)
	}
	n.r.reserve(s.name, ep)
	n.reply(ep, m, sender, nil)
	s.received[ep] = time.Now()
	if decoded.Order > s.state.Order && decoded.Order >= s.roleOrder {
		s.state = decoded
		s.roleOrder = decoded.Order
		n.info = "Подключено"
		n.reconcileStatus()
	}
	return true
}

func (n *node) reconcileStatus() {
	s := n.session
	if s == nil || s.statusCheck == nil {
		return
	}

	check := s.statusCheck
	if s.state.Order <= check.afterOrder {
		return
	}

	for _, p := range s.state.Game.Players {
		if p.ID != s.me {
			continue
		}

		s.statusCheck = nil
		if pb.PlayerStatus(p.Status) == check.want {
			n.info = "Запрошенный статус виден в игровом состоянии"
		} else {
			n.info = "Текущий статус: " + pb.PlayerStatus(p.Status).String() +
				"; результат запроса не подтверждён"
		}
		return
	}
}

func (n *node) roleMessage(ep netip.AddrPort, m *pb.GameMessage) {
	s := n.session
	r := m.GetNodeRoleChange()
	sender := game.PlayerID(m.GetSenderId())
	if r.StateOrder == nil || r.GetStateOrder() < 0 || (r.SenderRole == nil && r.ReceiverRole == nil) || m.GetReceiverId() != int32(s.me) {
		return
	}
	current := sender == s.master && ep == s.masterEndpoint()
	deputy := sender == s.deputy() && s.state.Peers[sender].Endpoint == ep
	if !current && !deputy {
		return
	}
	assignment := current && r.ReceiverRole != nil && r.GetReceiverRole() == pb.NodeRole_DEPUTY && (r.SenderRole == nil || r.GetSenderRole() == pb.NodeRole_MASTER)
	transfer := current && r.SenderRole != nil && r.ReceiverRole != nil && r.GetSenderRole() == pb.NodeRole_NORMAL && r.GetReceiverRole() == pb.NodeRole_MASTER && s.deputy() == s.me
	promotion := deputy && r.SenderRole != nil && r.GetSenderRole() == pb.NodeRole_MASTER && (r.ReceiverRole == nil || r.GetReceiverRole() == pb.NodeRole_DEPUTY)
	if !assignment && !transfer && !promotion {
		return
	}
	n.r.reserve(s.name, ep)
	n.reply(ep, m, sender, nil)
	s.received[ep] = time.Now()
	if r.GetStateOrder() <= s.state.Order || r.GetStateOrder() <= s.roleOrder {
		return
	}
	assignSelfDeputy := func() {
		s.roleOrder = r.GetStateOrder()
		for id, p := range s.state.Peers {
			switch {
			case id == s.master:
				p.Role = pb.NodeRole_MASTER
			case id == s.me:
				p.Role = pb.NodeRole_DEPUTY
			case p.Role == pb.NodeRole_DEPUTY || p.Role == pb.NodeRole_MASTER:
				p.Role = pb.NodeRole_NORMAL
			}
			s.state.Peers[id] = p
		}
	}

	switch {
	case promotion:
		// Сначала меняем s.master и переносим ожидающие запросы.
		n.switchMaster(sender, ep)
		if r.ReceiverRole != nil {
			assignSelfDeputy()
		}
	case assignment:
		assignSelfDeputy()
	case transfer:
		n.promote(r.GetStateOrder())
	}
}
func (n *node) joinPacket(ep netip.AddrPort, m *pb.GameMessage) {
	j := n.joining
	if j == nil || ep != j.ep || m.GetGameName() != j.name {
		return
	}
	if m.GetAck() != nil {
		if j.id > 0 {
			if _, ok := n.r.ack(ep, m); ok {
				j.lastRecv = time.Now()
				return
			}
		}
		p, ok := n.r.pending[wireKey{j.name, ep, m.GetMsgSeq()}]
		if !ok || p.kind != "join" || m.GetSenderId() <= 0 || m.GetReceiverId() <= 0 {
			return
		}
		if (j.id > 0 && j.id != game.PlayerID(m.GetReceiverId())) || (j.hint > 0 && j.hint != game.PlayerID(m.GetReceiverId())) {
			return
		}
		delete(n.r.pending, wireKey{j.name, ep, m.GetMsgSeq()})
		j.id = game.PlayerID(m.GetReceiverId())
		j.master = game.PlayerID(m.GetSenderId())
		j.lastRecv = time.Now()
		n.finishJoin()
		return
	}
	if er := m.GetError(); er != nil {
		if er.GetRequestSeq() != j.seq || !validName(er.GetErrorMessage(), 128) || m.GetSenderId() <= 0 {
			return
		}
		n.r.reserve(j.name, ep)
		j.master = game.PlayerID(m.GetSenderId())
		n.reply(ep, m, j.master, nil)
		n.err = er.GetErrorMessage()
		delete(n.r.pending, wireKey{j.name, ep, j.seq})
		n.joining = nil
		return
	}
	if m.GetPing() == nil && m.GetState() == nil {
		return
	}
	if m.GetSenderId() <= 0 || m.GetReceiverId() <= 0 {
		return
	}
	if (j.master > 0 && j.master != game.PlayerID(m.GetSenderId())) || (j.id > 0 && j.id != game.PlayerID(m.GetReceiverId())) || (j.hint > 0 && j.hint != game.PlayerID(m.GetReceiverId())) {
		return
	}
	if m.GetState() != nil {
		if j.id == 0 {
			return
		}

		payload := m.GetState().GetState()
		found := false
		for _, p := range payload.GetPlayers().GetPlayers() {
			if p.GetId() == m.GetReceiverId() {
				found = true
			}
		}
		if !found || payload.GetStateOrder() < 0 {
			return
		}
		if j.cfg != nil {
			if _, err := wire.DecodeState(j.cfg, payload, game.PlayerID(m.GetSenderId()), ep, j.ghostLAN); err != nil {
				return
			}
		}
		j.hint = game.PlayerID(m.GetReceiverId())
		if j.early == nil || payload.GetStateOrder() > j.early.GetState().GetState().GetStateOrder() {
			j.early = proto.Clone(m).(*pb.GameMessage)
		}
	}
	// ID in an early State is provisional until the Join ACK confirms it.
	old := j.id
	if j.id == 0 {
		j.id = game.PlayerID(m.GetReceiverId())
	}
	n.r.reserve(j.name, ep)
	n.reply(ep, m, game.PlayerID(m.GetSenderId()), nil)
	j.id = old
	j.lastRecv = time.Now()
}
func (n *node) finishJoin() {
	j := n.joining
	if j == nil || j.id <= 0 || j.master <= 0 || !configOK(j.cfg) {
		return
	}
	now := time.Now()
	s := &session{ghostLAN: j.ghostLAN, name: j.name, cfg: proto.Clone(j.cfg).(*pb.GameConfig), me: j.id, master: j.master, state: wire.State{Order: -1, Peers: map[game.PlayerID]wire.Peer{j.master: {Role: pb.NodeRole_MASTER, Endpoint: j.ep}}}, received: map[netip.AddrPort]time.Time{j.ep: now}}
	n.session = s
	n.joining = nil
	n.info = "Join подтверждён, ожидается состояние"
	if j.early != nil {
		n.applyState(j.ep, j.early)
	}
}
func (n *node) packet(p transport.Packet) {
	m, err := wire.DecodeDatagram(p.Data)
	if err != nil {
		return
	}
	now := time.Now()
	ep := p.From
	if a := m.GetAnnouncement(); a != nil {
		source := discovery.LAN
		if !p.Multicast {
			if ep != n.course && (n.joining == nil || ep != n.joining.ep) && (n.session == nil || ep != n.session.masterEndpoint()) {
				return
			}
			source = discovery.Course
		}
		_ = n.cat.Apply(now, ep, source, a)
		if j := n.joining; j != nil && j.searching && ep != j.ep {
			for _, g := range a.GetGames() {
				if g.GetGameName() == j.name && configOK(g.GetConfig()) {
					n.r.drop(j.ep)
					j.ep = ep
					j.ghostLAN = j.ghostLAN && p.Multicast && ep != n.course
					j.cfg = proto.Clone(g.GetConfig()).(*pb.GameConfig)
					j.deadline = now.Add(5 * time.Second)
					j.searching = false
					j.recovered = true
					j.early = nil
					j.hint = 0
					n.r.reserve(j.name, ep)
					n.queue(ep, j.request, "join")
					break
				}
			}
		}
		if j := n.joining; j != nil && ep == j.ep {
			for _, g := range a.GetGames() {
				if g.GetGameName() == j.name && configOK(g.GetConfig()) {
					j.cfg = proto.Clone(g.GetConfig()).(*pb.GameConfig)
					n.finishJoin()
					break
				}
			}
		}
		return
	}
	if p.Multicast {
		return
	}
	if m.GetDiscover() != nil {
		n.announce(ep)
		return
	}
	if n.joining != nil && n.session == nil {
		n.joinPacket(ep, m)
		return
	}
	s := n.session
	if s == nil || m.GetGameName() != s.name || s.retired[ep] {
		return
	}
	if m.GetJoin() != nil {
		n.handleJoin(ep, m)
		return
	}
	if m.GetAck() != nil {
		_, ok := n.r.ack(ep, m)
		if !ok {
			return
		}
		s.received[ep] = now
		if s.leaving && m.GetMsgSeq() == s.leaveSeq {
			switch s.leaveStage {
			case "snapshot":
				s.leaveStage = "queue-transfer"
				n.flushLeave(now)
			case "transfer", "leave":
				n.finish()
			}
		}
		return
	}
	// Cached replies survive removal of their sender from the match.
	if b, found := n.r.lookup(s.name, ep, m); found {
		if b != nil {
			n.r.transmit(ep, b, n.u.Send)
			if peer, ok := s.state.Peers[game.PlayerID(m.GetSenderId())]; ok && peer.Endpoint == ep && m.GetReceiverId() == int32(s.me) {
				s.received[ep] = now
			}
		}
		return
	}
	if er := m.GetError(); er != nil {
		if ep != s.masterEndpoint() || m.GetSenderId() != int32(s.master) || m.GetReceiverId() != int32(s.me) || !validName(er.GetErrorMessage(), 128) {
			return
		}
		k := wireKey{s.name, ep, er.GetRequestSeq()}
		p := n.r.pending[k]
		if p == nil {
			return
		}
		if p.kind != "status" {
			return
		}
		delete(n.r.pending, k)
		n.r.reserve(s.name, ep)
		n.reply(ep, m, s.master, nil)
		s.received[ep] = now
		n.err = er.GetErrorMessage()
		return
	}
	if m.GetNodeRoleChange() != nil {
		n.roleMessage(ep, m)
		return
	}
	if s.isMaster() {
		n.masterRequest(ep, m)
		return
	}
	if m.GetState() != nil {
		n.applyState(ep, m)
		return
	}
	if ep == s.masterEndpoint() && m.GetSenderId() == int32(s.master) && m.GetReceiverId() == int32(s.me) && m.GetPing() != nil {
		n.r.reserve(s.name, ep)
		n.reply(ep, m, s.master, nil)
		s.received[ep] = now
	}
}
func (n *node) timers(now time.Time) {
	if !now.Before(n.nextPoll) && n.course.IsValid() {
		n.nextPoll = now.Add(time.Second)
		if n.session == nil {
			n.plain(n.course, wire.NewDiscover(n.number()))
		}
	}
	if j := n.joining; j != nil {
		if !now.Before(j.deadline) {
			if !j.searching && !j.recovered && j.id == 0 {
				j.searching = true
				j.deadline = now.Add(3 * time.Second)
				n.r.drop(j.ep)
				n.info = "Ищем новый анонс после отказа ведущего"
			} else {
				n.joining = nil
				n.r = reliability{}
				n.r.init()
				n.err = "Истёк срок подключения / поиска нового ведущего"
			}
		} else if !j.searching {
			if j.id > 0 && !j.lastRecv.IsZero() && now.Sub(j.lastRecv) >= deadDelay {
				n.fail("Ведущий пропал до получения конфигурации")
				return
			}
			if j.id > 0 && !now.Before(j.nextDiscover) {
				n.plain(j.ep, wire.NewDiscover(n.number()))
				j.nextDiscover = now.Add(500 * time.Millisecond)
			}
			if j.id > 0 && now.Sub(n.r.sent[j.ep]) >= retryDelay {
				m := n.message()
				m.GameName = proto.String(j.name)
				m.SenderId = proto.Int32(int32(j.id))
				m.ReceiverId = proto.Int32(int32(j.master))
				m.Type = &pb.GameMessage_Ping{Ping: &pb.GameMessage_PingMsg{}}
				n.queue(j.ep, m, "ping")
			}
		}
	}
	s := n.session
	if s != nil {
		if s.leaving {
			n.flushLeave(now)
		} else if s.isMaster() {
			changed := false
			for id, p := range s.state.Peers {
				if id != s.me && now.Sub(s.received[p.Endpoint]) >= deadDelay {
					n.remove(id)
					changed = true
				}
			}
			if changed {
				n.publish(true)
			}
			if n.session != nil && !now.Before(s.nextTick) {
				if s.ghostLAN && s.ghost {
					s.match.TickGhost(s.turns, s.me)
				} else {
					s.match.Tick(s.turns)
				}
				clear(s.turns)
				s.nextTick = s.nextTick.Add(time.Duration(s.cfg.GetStateDelayMs()) * time.Millisecond)
				if !s.nextTick.After(now) {
					s.nextTick = now.Add(time.Duration(s.cfg.GetStateDelayMs()) * time.Millisecond)
				}
				n.publish(true)
			}
			if n.session != nil && !now.Before(s.nextAnnounce) {
				s.nextAnnounce = now.Add(time.Second)
				n.announce(netip.AddrPort{})
			}
		} else if now.Sub(s.received[s.masterEndpoint()]) >= deadDelay {
			deputy := s.deputy()
			if deputy == s.me {
				n.promote(s.state.Order + 1)
			} else if deputy > 0 && deputy != s.master {
				n.switchMaster(deputy, s.state.Peers[deputy].Endpoint)
			} else {
				n.fail("Ведущий недоступен, доступного заместителя нет")
			}
		}
	}
	s = n.session
	if s != nil && !s.leaving {
		if want := s.deferredStatus; want != nil && s.statusCheck == nil {
			s.deferredStatus = nil
			n.status(*want)
		}
		for id := range s.deferredRoles {
			n.flushRole(id)
			if n.session != s {
				break
			}
		}
	}
	s = n.session
	if s != nil && !s.leaving {
		for id, p := range s.state.Peers {
			if id == s.me || (!s.isMaster() && id != s.master) {
				continue
			}
			if now.Sub(n.r.sent[p.Endpoint]) >= retryDelay {
				m := n.message()
				m.ReceiverId = proto.Int32(int32(id))
				m.Type = &pb.GameMessage_Ping{Ping: &pb.GameMessage_PingMsg{}}
				n.queue(p.Endpoint, m, "ping")
			}
		}
	}
	for k, p := range n.r.pending {
		if p.kind == "error" && now.Sub(p.created) >= deadDelay {
			member := false
			if s := n.session; s != nil {
				for _, peer := range s.state.Peers {
					if peer.Endpoint == k.ep {
						member = true
					}
				}
			}
			if !member {
				delete(n.r.pending, k)
			}
		}
	}
	n.r.retry(now, n.u.Send)
	if err := n.r.migrationError; err != nil {
		n.info = err.Error()
		n.r.migrationError = nil
	}
	if !now.Before(n.nextUI) || n.exit {
		n.nextUI = now.Add(100 * time.Millisecond)
		n.emit(now)
	}
}
func (n *node) emit(now time.Time) {
	out := screen{Rows: n.cat.List(now), Info: n.info, Error: n.err, Busy: n.session != nil || n.joining != nil, Exit: n.exit}
	if s := n.session; s != nil {
		if s.ghostLAN {
			label := "LAN [GHOST] — изменённые правила"
			if s.isMaster() {
				if s.ghost {
					label += " | F9: призрак ВКЛ"
				} else {
					label += " | F9: призрак ВЫКЛ"
				}
			}
			out.Info = label + " | " + out.Info
		}
		detached := s.state
		detached.Peers = make(map[game.PlayerID]wire.Peer, len(s.state.Peers))
		for id, p := range s.state.Peers {
			detached.Peers[id] = p
		}
		detached.Game.Players = append([]game.Player(nil), s.state.Game.Players...)
		detached.Game.Food = append([]game.Cell(nil), s.state.Game.Food...)
		detached.Game.Snakes = make([]game.SnakeSnapshot, len(s.state.Game.Snakes))
		for i, snake := range s.state.Game.Snakes {
			detached.Game.Snakes[i] = snake
			detached.Game.Snakes[i].Body = append([]game.Cell(nil), snake.Body...)
		}
		out.State = &detached
		out.Me = s.me
		out.Name = s.name
	}
	n.err = ""
	select {
	case n.output <- out:
	default:
		select {
		case previous := <-n.output:
			if out.Error == "" {
				out.Error = previous.Error
			}
		default:
		}
		n.output <- out
	}
}
func resolve(ctx context.Context, out chan<- netip.AddrPort) {
	for {
		q, cancel := context.WithTimeout(ctx, 2*time.Second)
		ips, err := net.DefaultResolver.LookupNetIP(q, "ip4", "snakes.ippolitov.me")
		cancel()
		if err == nil && len(ips) > 0 {
			select {
			case out <- netip.AddrPortFrom(ips[0].Unmap(), 9193):
			case <-ctx.Done():
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}
func run(ctx context.Context, input <-chan command, output chan screen) {
	defer close(output)
	u, warnings, err := transport.Open()
	if err != nil {
		output <- screen{Error: err.Error(), Exit: true}
		return
	}
	defer u.Close()
	for _, e := range warnings {
		log.Print(e)
	}
	n := &node{u: u, output: output, info: "Каталог"}
	n.r.init()
	dns := make(chan netip.AddrPort, 1)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go resolve(ctx, dns)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for !n.exit {
		select {
		case <-ctx.Done():
			return
		case ep := <-dns:
			n.course = ep
		case c := <-input:
			n.command(c)
		case p, ok := <-u.Incoming():
			if !ok {
				n.fail("UDP закрыт")
				n.exit = true
			} else {
				n.packet(p)
			}
		case now := <-ticker.C:
			n.timers(now)
		}
	}
	n.emit(time.Now())
}
