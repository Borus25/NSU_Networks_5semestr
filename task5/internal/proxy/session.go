package proxy

import (
	"fmt"
	"net/netip"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// sessionState is the per-client finite state machine.
//
//	           accept
//	             │
//	             ▼
//	        ┌──────────┐ no 0x00 offered  ┌─────────┐
//	        │ Greeting │─────────────────>│ Closing │ flush 05 FF / error REP
//	        └────┬─────┘                  └────┬────┘
//	             │ 05 00 queued                │ queue empty
//	             ▼                             ▼
//	        ┌──────────┐ bad CMD/ATYP     ┌─────────┐
//	        │ Request  │─────────────────>│ Linger  │ FIN sent, wait client FIN
//	        └────┬─────┘                  └────┬────┘
//	   domain    │     IPv4                    │ EOF / timeout
//	     ┌───────┴───────┐                     ▼
//	     ▼               │                  [closed]
//	┌───────────┐        │                     ▲
//	│ Resolving │────────┤ DNS fail ───────────┤ (via Closing)
//	└───────────┘  A rec │                     │
//	                     ▼                     │
//	              ┌────────────┐ connect error │
//	              │ Connecting │───────────────┘ (via Closing)
//	              └─────┬──────┘
//	                    │ SO_ERROR == 0, REP=00 queued
//	                    ▼
//	              ┌────────────┐  both directions finished
//	              │   Relay    │──────────────────────────> [closed]
//	              └────────────┘
type sessionState int

const (
	stGreeting sessionState = iota
	stRequest
	stResolving
	stConnecting
	stRelay
	stClosing
	stLinger
)

const (
	hupRetryDelay = 10 * time.Millisecond
)

func (s *session) backoffOnHUP(revents int16, retryAt *time.Time) func() {
	if revents&unix.POLLHUP == 0 {
		return func() {}
	}

	state := s.state
	c2r, r2c := s.c2r.Len(), s.r2c.Len()
	up, down := s.bytesUp, s.bytesDown
	clientEOF, remoteEOF := s.clientEOF, s.remoteEOF
	clientShut, remoteShut := s.clientShut, s.remoteShut

	return func() {
		if s.closed ||
			s.state != state ||
			s.c2r.Len() != c2r || s.r2c.Len() != r2c ||
			s.bytesUp != up || s.bytesDown != down ||
			s.clientEOF != clientEOF || s.remoteEOF != remoteEOF ||
			s.clientShut != clientShut || s.remoteShut != remoteShut {
			return
		}

		*retryAt = s.srv.now.Add(hupRetryDelay)
	}
}

func (st sessionState) String() string {
	return [...]string{"greeting", "request", "resolving", "connecting", "relay", "closing", "linger"}[st]
}

type session struct {
	id    uint64
	srv   *Server
	state sessionState

	client int // accepted socket
	remote int // upstream socket, -1 until connect starts

	// c2r: client → remote. During the handshake it also collects SOCKS
	// messages; bytes the client pipelined after CONNECT stay here and
	// are forwarded once the upstream connection is ready.
	c2r buffer
	// r2c: remote → client. SOCKS replies are queued here too, so a reply
	// always leaves before any upstream data (FIFO).
	r2c buffer

	clientEOF  bool // read(client) returned 0
	remoteEOF  bool // read(remote) returned 0
	clientShut bool // shutdown(client, SHUT_WR) done
	remoteShut bool // shutdown(remote, SHUT_WR) done

	deadline time.Time // zero means "no timer"
	timer    *sessionTimer

	dnsPending bool
	dnsID      uint16

	peer    netip.AddrPort
	target  string
	dstPort uint16
	dst     netip.AddrPort

	started   time.Time
	bytesUp   uint64
	bytesDown uint64
	closed    bool

	clientHUP bool // POLLHUP уже получен; это не означает EOF
	remoteHUP bool
}

// ---------------------------------------------------------------------
// poll interest
// ---------------------------------------------------------------------

// clientEvents returns the poll mask for the client socket. A zero mask
// means "do not poll this fd at all": with level-triggered poll, keeping
// an fd whose POLLHUP is permanently set would wake us forever.
func (s *session) clientEvents() int16 {
	if s.closed || s.client < 0 {
		return 0
	}

	var ev int16

	switch s.state {
	case stGreeting, stRequest, stResolving, stConnecting, stRelay:
		if !s.clientEOF && s.c2r.Free() > 0 {
			ev |= unix.POLLIN
		}
	case stLinger:
		ev |= unix.POLLIN
	}

	// После POLLHUP не держим fd в poll только ради записи:
	// обработчик HUP сам делает последнюю неблокирующую попытку.
	if !s.clientHUP && !s.clientShut &&
		s.state != stLinger && s.r2c.Len() > 0 {
		ev |= unix.POLLOUT
	}

	return ev
}

func (s *session) remoteEvents() int16 {
	if s.closed || s.remote < 0 {
		return 0
	}

	switch s.state {
	case stConnecting:
		return unix.POLLOUT
	case stRelay:
		var ev int16
		if !s.remoteEOF && s.r2c.Free() > 0 {
			ev |= unix.POLLIN
		}
		if !s.remoteHUP && !s.remoteShut && s.c2r.Len() > 0 {
			ev |= unix.POLLOUT
		}
		return ev
	default:
		return 0
	}
}

func (s *session) onClientEvent(revents int16) {
	if revents&unix.POLLNVAL != 0 {
		s.close("client fd invalid")
		return
	}

	hup := revents&unix.POLLHUP != 0
	if hup {
		s.clientHUP = true
	}

	// Для stLinger чтение выбрасывает данные, поэтому по длинам
	// буферов нельзя определить, был ли прогресс.
	if s.state == stLinger {
		if revents&(unix.POLLIN|unix.POLLHUP|unix.POLLERR) != 0 {
			s.drainLinger()
		}
		return
	}

	readable := s.state != stClosing &&
		!s.clientEOF && s.c2r.Free() > 0
	stateBefore := s.state
	bufferedBefore := s.c2r.Len()
	bytesBefore := s.bytesUp

	if readable && revents&(unix.POLLIN|unix.POLLHUP|unix.POLLERR) != 0 {
		s.readClient()
	}
	if s.closed {
		return
	}

	if revents&(unix.POLLOUT|unix.POLLERR|unix.POLLHUP) != 0 {
		s.flushToClient()
	}
	if s.closed || !hup {
		return
	}

	if s.r2c.Len() > 0 {
		s.close("client hangup with undeliverable output")
		return
	}

	// Если читать было нельзя из-за полного буфера, ничего не
	// закрываем: POLLOUT на remote может освободить место.
	// Если читать было можно, но HUP не дал ни данных, ни EOF,
	// повторное включение fd создало бы цикл без прогресса.
	if readable && !s.clientEOF && s.state == stateBefore &&
		s.c2r.Len() == bufferedBefore && s.bytesUp == bytesBefore {
		s.close("client hangup without read progress")
	}
}

func (s *session) readClient() {
	if s.state == stLinger {
		s.drainLinger()
		return
	}
	if s.state == stClosing || s.c2r.Free() == 0 || (s.state == stRelay && s.clientEOF) {
		return
	}

	n, err := s.c2r.ReadFrom(s.client)
	if err != nil {
		if !isTemporary(err) {
			s.close("client read: " + err.Error())
		}
		return
	}
	if n == 0 {
		s.clientEOF = true
		if s.state == stResolving || s.state == stConnecting {
			s.clientEOF = true
			return
		} else if s.state != stRelay {
			// The client gave up before the tunnel existed.
			s.close("client closed during " + s.state.String())
			return
		}
		s.flushToRemote() // forwards the FIN once c2r is drained
		return
	}

	switch s.state {
	case stGreeting, stRequest:
		s.advanceHandshake()
	case stRelay:
		s.bytesUp += uint64(n)
		s.flushToRemote() // try at once: saves a poll round trip
	}
	// stResolving/stConnecting: early data just waits in c2r.
}

// advanceHandshake parses as many complete SOCKS messages as are buffered.
func (s *session) advanceHandshake() {
	for !s.closed {
		switch s.state {
		case stGreeting:
			res, n, method := parseGreeting(s.c2r.Bytes())
			switch res {
			case parseNeedMore:
				return
			case parseBad:
				s.close("bad greeting: not SOCKS5")
				return
			}
			s.c2r.Consume(n)
			if method == methodNoAcceptable {
				s.srv.logf("#%d %s: no acceptable auth method", s.id, s.peer)
				s.closeWithReply([]byte{socksVersion, methodNoAcceptable}, "no acceptable method")
				return
			}
			s.r2c.Append([]byte{socksVersion, methodNoAuth})
			s.state = stRequest
			s.flushToClient()

		case stRequest:
			res, n, req, rep := parseRequest(s.c2r.Bytes())
			switch res {
			case parseNeedMore:
				return
			case parseBad:
				s.close("bad request: not SOCKS5")
				return
			case parseReply:
				s.fail(rep, "unsupported request")
				return
			}
			s.c2r.Consume(n)
			s.startTarget(req)
			return

		default:
			return
		}
	}
}

func (s *session) startTarget(req request) {
	now := s.srv.now
	s.deadline = time.Time{}
	s.dstPort = req.port
	if req.domain != "" {
		s.target = req.domain + ":" + strconv.Itoa(int(req.port))
	} else {
		s.target = netip.AddrPortFrom(req.ip, req.port).String()
	}
	s.srv.emit(s, EventRequest, 0, "")

	if req.domain == "" {
		s.connectTo(req.ip)
		return
	}

	id, err := s.srv.dns.resolve(s, req.domain, now)
	if err != nil {
		s.fail(repHostUnreachable, err.Error())
		return
	}
	s.state = stResolving
	s.dnsPending, s.dnsID = true, id
}

// onResolved is the resolver callback.
func (s *session) onResolved(ip netip.Addr, err error) {
	if s.closed || s.state != stResolving {
		return
	}
	s.dnsPending = false
	if err != nil {
		s.fail(repHostUnreachable, err.Error())
		return
	}
	s.connectTo(ip)
}

func (s *session) connectTo(ip netip.Addr) {
	s.dst = netip.AddrPortFrom(ip, s.dstPort)
	fd, done, err := startConnect(s.dst)
	if err != nil {
		s.fail(connectErrorToRep(err), "connect "+s.dst.String()+": "+err.Error())
		return
	}
	s.remote = fd
	if done {
		s.onConnected()
		return
	}
	s.state = stConnecting
	s.deadline = s.srv.now.Add(s.srv.opts.ConnectTimeout)
}

func (s *session) onConnected() {
	s.state = stRelay
	s.deadline = time.Time{}
	s.r2c.Append(encodeReply(repSucceeded, localAddr(s.remote)))
	s.srv.logf("#%d %s -> %s (%s) connected", s.id, s.peer, s.target, s.dst)
	s.srv.emit(s, EventConnected, repSucceeded, "")

	// Bytes pipelined by the client after CONNECT already count as upload.
	s.bytesUp += uint64(s.c2r.Len())
	s.flushToClient()
	if s.closed {
		return
	}

	s.flushToRemote()
	if s.closed {
		return
	}

	s.checkDone()
}

// flushToClient performs one write of r2c to the client and applies the
// state transitions that depend on r2c becoming empty.
func (s *session) flushToClient() {
	if s.closed || s.state == stLinger {
		return
	}

	if s.r2c.Len() > 0 {
		if _, err := s.r2c.WriteTo(s.client); err != nil && !isTemporary(err) {
			s.close("client write: " + err.Error())
			return
		}
	}

	if s.r2c.Len() > 0 {
		if s.clientHUP {
			s.close("client hangup with undeliverable output")
		}
		return
	}

	switch s.state {
	case stClosing:
		s.beginLinger()
	case stRelay:
		if s.remoteEOF && !s.clientShut {
			if err := unix.Shutdown(s.client, unix.SHUT_WR); err != nil {
				s.close("client shutdown(SHUT_WR): " + err.Error())
				return
			}

			s.clientShut = true
			s.checkDone()
		}
	}
}

// ---------------------------------------------------------------------
// remote socket
// ---------------------------------------------------------------------

func (s *session) onRemoteEvent(revents int16) {
	if revents&unix.POLLNVAL != 0 {
		s.close("remote fd invalid")
		return
	}

	if s.state == stConnecting {
		if revents&(unix.POLLOUT|unix.POLLERR|unix.POLLHUP) == 0 {
			return
		}

		// Результат connect определяет SO_ERROR, а не сам POLLHUP.
		s.finishConnect()
		if s.closed || s.state != stRelay {
			return
		}
	}

	if s.state != stRelay {
		return
	}

	hup := revents&unix.POLLHUP != 0
	if hup {
		s.remoteHUP = true
	}

	readable := !s.remoteEOF && s.r2c.Free() > 0
	bytesBefore := s.bytesDown

	if readable && revents&(unix.POLLIN|unix.POLLHUP|unix.POLLERR) != 0 {
		s.readRemote()
	}
	if s.closed {
		return
	}

	if revents&(unix.POLLOUT|unix.POLLERR|unix.POLLHUP) != 0 {
		s.flushToRemote()
	}
	if s.closed || !hup {
		return
	}

	if s.c2r.Len() > 0 {
		s.close("remote hangup with undeliverable output")
		return
	}

	if readable && !s.remoteEOF && s.bytesDown == bytesBefore {
		s.close("remote hangup without read progress")
	}
}

func (s *session) finishConnect() {
	// POLLOUT alone does not mean success: the result is in SO_ERROR.
	if err := connectResult(s.remote); err != nil {
		s.fail(connectErrorToRep(err), "connect "+s.dst.String()+": "+err.Error())
		return
	}
	s.onConnected()
}

func (s *session) readRemote() {
	if s.remoteEOF || s.r2c.Free() == 0 {
		return
	}
	n, err := s.r2c.ReadFrom(s.remote)
	if err != nil {
		if !isTemporary(err) {
			s.close("remote read: " + err.Error())
		}
		return
	}
	if n == 0 {
		s.remoteEOF = true
		s.flushToClient() // forwards the FIN once r2c is drained
		return
	}
	s.bytesDown += uint64(n)
	s.flushToClient()
}

func (s *session) flushToRemote() {
	if s.closed || s.state != stRelay || s.remoteShut {
		return
	}

	if s.c2r.Len() > 0 {
		if _, err := s.c2r.WriteTo(s.remote); err != nil && !isTemporary(err) {
			s.close("remote write: " + err.Error())
			return
		}
	}

	if s.c2r.Len() > 0 {
		if s.remoteHUP {
			s.close("remote hangup with undeliverable output")
		}
		return
	}

	if s.c2r.Len() == 0 && s.clientEOF {
		if err := unix.Shutdown(s.remote, unix.SHUT_WR); err != nil {
			s.close("remote shutdown(SHUT_WR): " + err.Error())
			return
		}

		s.remoteShut = true
		s.checkDone()
	}
}

// checkDone closes the session when both halves are finished:
// each side sent FIN and everything it sent was delivered.
func (s *session) checkDone() {
	if s.clientShut && s.remoteShut {
		s.close("done")
	}
}

// ---------------------------------------------------------------------
// errors, timers, closing
// ---------------------------------------------------------------------

// fail queues an error reply (REP != 0) and closes after it is sent.
func (s *session) fail(rep byte, reason string) {
	s.srv.logf("#%d %s -> %s failed: REP=%#02x %s (%s)", s.id, s.peer, s.target, rep, repName(rep), reason)
	s.srv.emit(s, EventFailed, rep, reason)
	s.closeWithReply(encodeReply(rep, netip.AddrPort{}), reason)
}

func (s *session) closeWithReply(reply []byte, reason string) {
	s.cancelDNS()
	s.closeRemote()
	s.c2r.Consume(s.c2r.Len()) // nothing from the client matters any more
	s.r2c.Append(reply)
	s.state = stClosing
	s.deadline = s.srv.now.Add(s.srv.opts.CloseTimeout)
	s.flushToClient()
}

// beginLinger: the reply is fully written. Send FIN and read until the
// client closes too. Closing a socket that still has unread input makes
// Linux send RST, which may destroy the reply before the client reads it.
func (s *session) beginLinger() {
	if err := unix.Shutdown(s.client, unix.SHUT_WR); err != nil {
		s.close("client shutdown(SHUT_WR) before linger: " + err.Error())
		return
	}

	s.state = stLinger
	s.setDeadline(s.srv.now.Add(s.srv.opts.CloseTimeout))
}

func (s *session) drainLinger() {
	n, err := unix.Read(s.client, s.srv.scratch[:])
	if err != nil && isTemporary(err) && !s.clientHUP {
		return
	}
	if n <= 0 {
		s.close("closed after error reply")
	}
}

func (s *session) onTimeout() {
	switch s.state {
	case stGreeting, stRequest:
		s.close("handshake timeout")
	case stConnecting:
		s.fail(repHostUnreachable, "connect timeout")
	case stClosing, stLinger:
		s.close("close timeout")
	default:
		s.deadline = time.Time{}
	}
}

func (s *session) cancelDNS() {
	if s.dnsPending {
		s.srv.dns.cancel(s.dnsID)
		s.dnsPending = false
	}
}

func (s *session) closeRemote() {
	if s.remote >= 0 {
		unix.Close(s.remote)
		s.remote = -1
	}
}

func (s *session) close(reason string) {
	if s.closed {
		return
	}
	s.closed = true
	s.cancelDNS()
	s.closeRemote()
	unix.Close(s.client)
	s.client = -1
	delete(s.srv.sessions, s.id)

	s.srv.logf("#%d %s -> %s closed: %s (up %d B, down %d B, %s)",
		s.id, s.peer, s.target, reason, s.bytesUp, s.bytesDown,
		s.srv.now.Sub(s.started).Round(time.Millisecond))
	s.srv.emit(s, EventClosed, 0, reason)
}

func (s *session) String() string {
	return fmt.Sprintf("#%d[%s]", s.id, s.state)
}
