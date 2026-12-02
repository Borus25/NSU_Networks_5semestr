// Package proxy implements a single-threaded, non-blocking SOCKS5
// (RFC 1928, CONNECT only) proxy on top of raw Linux sockets and poll(2).
package proxy

import (
	"container/heap"
	"errors"
	"fmt"
	"net/netip"
	"runtime"
	"time"

	"golang.org/x/sys/unix"
)

// Server owns every socket and runs the event loop.
//
//	                 ┌───────────────── Serve() ─────────────────┐
//	                 │  1. now = time.Now()                      │
//	                 │  2. fire expired timers                   │
//	                 │  3. build pollfd[] from current states    │
//	                 │  4. poll(pollfd[], nearest deadline)  ◄── │ the only
//	                 │  5. dispatch revents to owners            │ blocking call
//	                 └───────────────────────────────────────────┘
//
//	pollfd[i] ──► owners[i] = {listener | dns | client(s) | remote(s)}
type Server struct {
	opts Options

	listener int
	addr     netip.AddrPort
	dns      *resolver

	sessions map[uint64]*session
	nextID   uint64

	// acceptPausedUntil is set after EMFILE/ENFILE: the pending connection
	// stays in the backlog and the listener stays readable, so polling it
	// right away would spin. We retry after a short pause instead.
	acceptPausedUntil time.Time

	polls  []unix.PollFd
	owners []owner

	// Ближайший дедлайн сессий и пауз POLLHUP.
	// Пересчитывается в buildPollSet перед каждым poll.
	pollIndex map[pollKey]int
	dirty     map[*session]struct{}
	timers    sessionTimerHeap

	now     time.Time  // cached per loop iteration
	scratch [4096]byte // sink for bytes discarded in stLinger
}

type ownerKind int

const (
	ownListener ownerKind = iota
	ownDNS
	ownClient
	ownRemote
)

type owner struct {
	kind ownerKind
	s    *session
	fd   int
}

const (
	listenBacklog   = 512
	acceptBatch     = 64
	acceptPauseTime = 100 * time.Millisecond
)

// New binds the listener and creates the DNS socket. It does not start
// serving; call Serve.
func New(opts Options) (*Server, error) {
	opts.setDefaults()
	now := time.Now()

	lfd, err := newListener(opts.Listen, listenBacklog)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", opts.Listen, err)
	}

	dns, err := newResolver(opts.DNS, opts.DNSTimeout, opts.DNSAttempts, now)
	if err != nil {
		_ = unix.Close(lfd)
		return nil, err
	}

	s := &Server{
		opts:      opts,
		listener:  lfd,
		addr:      localAddr(lfd),
		dns:       dns,
		sessions:  make(map[uint64]*session),
		now:       now,
		pollIndex: make(map[pollKey]int),
		dirty:     make(map[*session]struct{}),
	}
	dns.onResolved = func(sess *session, ip netip.Addr, err error) {
		sess.onResolved(ip, err)
		s.markDirty(sess)
	}
	return s, nil
}

// Addr is the actual listening address (useful with port 0 in tests).
func (s *Server) Addr() netip.AddrPort { return s.addr }

// Serve runs the event loop until a fatal error.
func (s *Server) Serve() error {
	// Pin this goroutine to one OS thread: all socket work happens here.
	// The Go runtime still has its own service threads (sysmon, GC
	// workers); they never touch our sockets.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	defer s.closeAll()

	for {
		s.now = time.Now()
		s.fireTimers()
		s.syncPollSet()

		_, err := unix.Poll(s.polls, s.pollTimeout())
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return fmt.Errorf("poll: %w", err)
		}

		s.now = time.Now()
		if err = s.dispatch(); err != nil {
			return err
		}
	}
}

// Ключ описывает роль сокета, а не номер fd. Номер fd может
// измениться или быть переиспользован после закрытия.
type pollKey struct {
	kind ownerKind
	sess *session
}

func (s *Server) markDirty(sess *session) {
	s.dirty[sess] = struct{}{}
}

func (s *Server) setPoll(kind ownerKind, sess *session, fd int, events int16) {
	key := pollKey{kind: kind, sess: sess}
	i, exists := s.pollIndex[key]

	if fd < 0 || events == 0 {
		if !exists {
			return
		}

		last := len(s.polls) - 1
		if i != last {
			s.polls[i] = s.polls[last]
			s.owners[i] = s.owners[last]

			moved := s.owners[i]
			s.pollIndex[pollKey{kind: moved.kind, sess: moved.s}] = i
		}

		s.owners[last] = owner{} // не удерживаем ссылку на удалённую сессию
		s.polls = s.polls[:last]
		s.owners = s.owners[:last]
		delete(s.pollIndex, key)
		return
	}

	pfd := unix.PollFd{Fd: int32(fd), Events: events}
	o := owner{kind: kind, s: sess, fd: fd}

	if exists {
		s.polls[i] = pfd
		s.owners[i] = o
		return
	}

	s.pollIndex[key] = len(s.polls)
	s.polls = append(s.polls, pfd)
	s.owners = append(s.owners, o)
}

func (s *Server) syncPollSet() {
	var listenerEvents int16
	if len(s.sessions) < s.opts.MaxSessions &&
		!s.now.Before(s.acceptPausedUntil) {
		listenerEvents = unix.POLLIN
	}
	s.setPoll(ownListener, nil, s.listener, listenerEvents)

	dnsEvents := int16(unix.POLLIN)
	if s.dns.wantWrite() {
		dnsEvents |= unix.POLLOUT
	}
	s.setPoll(ownDNS, nil, s.dns.fd, dnsEvents)

	for sess := range s.dirty {
		if sess.closed {
			s.setPoll(ownClient, sess, -1, 0)
			s.setPoll(ownRemote, sess, -1, 0)
		} else {
			s.setPoll(ownClient, sess, sess.client, sess.clientEvents())
			s.setPoll(ownRemote, sess, sess.remote, sess.remoteEvents())
		}
		delete(s.dirty, sess)
	}
}

func earlierDeadline(a, b time.Time) time.Time {
	if b.IsZero() {
		return a
	}
	if a.IsZero() || b.Before(a) {
		return b
	}
	return a
}

func (s *Server) dispatch() error {
	for i := range s.polls {
		rev := s.polls[i].Revents
		if rev == 0 {
			continue
		}
		o := s.owners[i]

		switch o.kind {
		case ownListener:
			if rev&(unix.POLLERR|unix.POLLNVAL) != 0 {
				return fmt.Errorf("listener failed: revents=%#x", rev)
			}
			s.acceptClients()

		case ownDNS:
			if rev&unix.POLLOUT != 0 {
				s.dns.flush()
			}
			if rev&(unix.POLLIN|unix.POLLERR) != 0 {
				s.dns.handleRead()
			}

		case ownClient, ownRemote:
			sess := o.s
			if sess.closed {
				continue
			}

			if o.kind == ownClient && sess.client == o.fd {
				sess.onClientEvent(rev)
				s.markDirty(sess)
			} else if o.kind == ownRemote && sess.remote == o.fd {
				sess.onRemoteEvent(rev)
				s.markDirty(sess)
			}
		}
	}
	return nil
}

func (s *Server) acceptClients() {
	for i := 0; i < acceptBatch && len(s.sessions) < s.opts.MaxSessions; i++ {
		fd, sa, err := unix.Accept4(s.listener, unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC)
		if err != nil {
			switch {
			case isTemporary(err):
				return // backlog is empty
			case errors.Is(err, unix.ECONNABORTED), errors.Is(err, unix.EPROTO):
				continue // client went away while queued
			case errors.Is(err, unix.EMFILE), errors.Is(err, unix.ENFILE),
				errors.Is(err, unix.ENOBUFS), errors.Is(err, unix.ENOMEM):
				s.logf("accept: %v; pausing accept for %s", err, acceptPauseTime)
				s.acceptPausedUntil = s.now.Add(acceptPauseTime)
				return
			default:
				s.logf("accept: %v", err)
				return
			}
		}
		setNoDelay(fd)

		s.nextID++
		sess := &session{
			id:      s.nextID,
			srv:     s,
			state:   stGreeting,
			client:  fd,
			remote:  -1,
			c2r:     newBuffer(s.opts.BufferSize),
			r2c:     newBuffer(s.opts.BufferSize),
			peer:    fromSockaddr(sa),
			started: s.now,
		}
		s.sessions[sess.id] = sess
		sess.setDeadline(s.now.Add(s.opts.HandshakeTimeout))
		s.markDirty(sess)
		s.emit(sess, EventAccepted, 0, "")
	}
}

func (s *Server) fireTimers() {
	s.dns.expire(s.now)

	for len(s.timers) > 0 {
		sess := s.timers[0].sess
		if s.now.Before(sess.deadline) {
			break
		}

		heap.Pop(&s.timers)
		sess.timer = nil
		sess.deadline = time.Time{}

		if !sess.closed {
			sess.onTimeout()
			s.markDirty(sess)
		}
	}
}

func (s *Server) pollTimeout() int {
	var next time.Time

	if len(s.timers) > 0 {
		next = s.timers[0].sess.deadline
	}
	if deadline, ok := s.dns.nextDeadline(); ok {
		next = earlierDeadline(next, deadline)
	}
	if s.acceptPausedUntil.After(s.now) {
		next = earlierDeadline(next, s.acceptPausedUntil)
	}

	if next.IsZero() {
		return -1
	}

	d := next.Sub(s.now)
	if d <= 0 {
		return 0
	}

	ms := 1 + (d-1)/time.Millisecond
	const maxPollMS = 1<<31 - 1
	if ms > maxPollMS {
		return maxPollMS
	}
	return int(ms)
}

func (s *Server) closeAll() {
	for _, sess := range s.sessions {
		sess.close("server stopped")
	}
	s.dns.close()
	_ = unix.Close(s.listener)
}

func (s *Server) logf(format string, args ...any) {
	if s.opts.Logf != nil {
		s.opts.Logf(format, args...)
	}
}

func (s *Server) emit(sess *session, kind EventKind, rep byte, reason string) {
	if s.opts.OnEvent == nil {
		return
	}
	s.opts.OnEvent(Event{
		Kind:      kind,
		Time:      s.now,
		SessionID: sess.id,
		Client:    sess.peer,
		Target:    sess.target,
		Remote:    sess.dst,
		Rep:       rep,
		BytesUp:   sess.bytesUp,
		BytesDown: sess.bytesDown,
		Duration:  s.now.Sub(sess.started),
		Reason:    reason,
	})
}
