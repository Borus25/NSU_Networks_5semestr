package proxy

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/sys/unix"
)

// resolver is a non-blocking DNS stub resolver driven by the event loop.
//
//	session ── resolve(name) ──> pending[id] ── UDP query ──> recursive DNS
//	                                 │                           │
//	        onResolved(addr|err) <── handleRead() <── UDP reply ─┘
//	                                 │
//	                         expire(): retry or fail
//
// There is exactly one UDP socket for all clients. Queries are matched to
// sessions by the 16-bit DNS message ID plus the question section.
//
// dnsmessage only packs/unpacks bytes; it never touches the network,
// so it is safe to call from the event loop.
type resolver struct {
	fd       int
	server   netip.AddrPort
	timeout  time.Duration
	attempts int

	nextID  uint16
	pending map[uint16]*dnsQuery
	// sendQueue holds IDs whose datagram could not be sent yet (EAGAIN).
	sendQueue []uint16

	readBuf [1500]byte // UDP replies without EDNS are at most 512 bytes

	onResolved func(s *session, ip netip.Addr, err error)
}

type dnsQuery struct {
	id       uint16
	name     dnsmessage.Name // FQDN, e.g. "example.com."
	packet   []byte
	attempt  int // attempts sent so far
	deadline time.Time
	queued   bool
	sess     *session
}

const maxPendingQueries = 8192

var (
	errDNSTimeout  = errors.New("DNS: no reply after all attempts")
	errDNSNoRecord = errors.New("DNS: no A record")
)

func newResolver(server netip.AddrPort, timeout time.Duration, attempts int, now time.Time) (*resolver, error) {
	fd, err := newUDPConnected(server)
	if err != nil {
		return nil, fmt.Errorf("create DNS socket: %w", err)
	}
	return &resolver{
		fd:       fd,
		server:   server,
		timeout:  timeout,
		attempts: attempts,
		nextID:   uint16(now.UnixNano()),
		pending:  make(map[uint16]*dnsQuery),
	}, nil
}

func (r *resolver) close() { unix.Close(r.fd) }

// resolve registers a query for name. The answer arrives asynchronously
// through onResolved; the function itself never waits.
func (r *resolver) resolve(s *session, domain string, now time.Time) (uint16, error) {
	if len(r.pending) >= maxPendingQueries {
		return 0, errors.New("DNS: too many pending queries")
	}
	fqdn := domain
	if !strings.HasSuffix(fqdn, ".") {
		fqdn += "."
	}
	name, err := dnsmessage.NewName(fqdn)
	if err != nil {
		return 0, fmt.Errorf("DNS: bad name %q: %w", domain, err)
	}

	id := r.allocID()
	msg := dnsmessage.Message{
		Header: dnsmessage.Header{ID: id, RecursionDesired: true},
		Questions: []dnsmessage.Question{{
			Name:  name,
			Type:  dnsmessage.TypeA,
			Class: dnsmessage.ClassINET,
		}},
	}
	packet, err := msg.Pack() // fails e.g. on labels longer than 63 bytes
	if err != nil {
		return 0, fmt.Errorf("DNS: bad name %q: %w", domain, err)
	}

	q := &dnsQuery{id: id, name: name, packet: packet, sess: s}
	r.pending[id] = q
	r.send(q, now)
	return id, nil
}

// cancel forgets a query, e.g. when its client disconnected.
// A late reply with this ID will then be ignored.
func (r *resolver) cancel(id uint16) {
	delete(r.pending, id)
}

func (r *resolver) allocID() uint16 {
	for {
		r.nextID++
		if _, busy := r.pending[r.nextID]; !busy {
			return r.nextID
		}
	}
}

// send makes one attempt. The deadline starts now even if the datagram
// is queued: a resolver we cannot even write to counts as not answering.
func (r *resolver) send(q *dnsQuery, now time.Time) {
	q.attempt++
	q.deadline = now.Add(r.timeout)
	if q.queued {
		return
	}
	if err := r.write(q); isTemporary(err) {
		q.queued = true
		r.sendQueue = append(r.sendQueue, q.id)
	}
	// Other write errors (e.g. ECONNREFUSED from a previous ICMP error)
	// are treated as packet loss: the timeout will trigger a retry.
}

func (r *resolver) write(q *dnsQuery) error {
	_, err := unix.Write(r.fd, q.packet)
	return err
}

// wantWrite tells the loop whether to poll the UDP socket for POLLOUT.
func (r *resolver) wantWrite() bool { return len(r.sendQueue) > 0 }

// flush is called on POLLOUT and sends queued datagrams.
func (r *resolver) flush() {
	for len(r.sendQueue) > 0 {
		q := r.pending[r.sendQueue[0]]
		if q == nil { // cancelled meanwhile
			r.sendQueue = r.sendQueue[1:]
			continue
		}
		if err := r.write(q); isTemporary(err) {
			return
		}
		q.queued = false
		r.sendQueue = r.sendQueue[1:]
	}
	r.sendQueue = nil
}

// handleRead is called on POLLIN and drains available datagrams.
func (r *resolver) handleRead() {
	for i := 0; i < 64; i++ {
		n, err := unix.Read(r.fd, r.readBuf[:])
		if err != nil {
			// EAGAIN: nothing more. ECONNREFUSED: ICMP port unreachable
			// from the resolver; ignore, retries are timer-driven.
			if isTemporary(err) {
				return
			}
			continue
		}
		r.handleReply(r.readBuf[:n])
	}
}

func (r *resolver) handleReply(b []byte) {
	var p dnsmessage.Parser
	h, err := p.Start(b)
	if err != nil || !h.Response {
		return
	}
	q := r.pending[h.ID]
	if q == nil {
		return // unknown or already answered/cancelled
	}

	// Protect against stray datagrams that reuse an ID: the question
	// must match what we asked.
	question, err := p.Question()
	if err != nil || question.Type != dnsmessage.TypeA ||
		!strings.EqualFold(question.Name.String(), q.name.String()) {
		return
	}
	if err := p.SkipAllQuestions(); err != nil {
		return
	}

	ip, err := r.extractA(&p, h)
	r.finish(q, ip, err)
}

func (r *resolver) extractA(p *dnsmessage.Parser, h dnsmessage.Header) (netip.Addr, error) {
	if h.RCode != dnsmessage.RCodeSuccess {
		return netip.Addr{}, fmt.Errorf("DNS: %s", h.RCode)
	}
	for {
		ah, err := p.AnswerHeader()
		if err != nil {
			break // ErrSectionDone or a broken packet
		}
		if ah.Type == dnsmessage.TypeA && ah.Class == dnsmessage.ClassINET {
			a, err := p.AResource()
			if err != nil {
				break
			}
			return netip.AddrFrom4(a.A), nil
		}
		if err := p.SkipAnswer(); err != nil {
			break
		}
	}
	// TC=1 without a usable address is a resolution error by the task spec.
	if h.Truncated {
		return netip.Addr{}, errors.New("DNS: truncated reply without A record")
	}
	return netip.Addr{}, errDNSNoRecord
}

func (r *resolver) finish(q *dnsQuery, ip netip.Addr, err error) {
	delete(r.pending, q.id)
	r.onResolved(q.sess, ip, err)
}

// nextDeadline returns the earliest retry deadline, if any.
func (r *resolver) nextDeadline() (time.Time, bool) {
	var best time.Time
	for _, q := range r.pending {
		if best.IsZero() || q.deadline.Before(best) {
			best = q.deadline
		}
	}
	return best, !best.IsZero()
}

// expire retries timed-out queries or fails them after the last attempt.
func (r *resolver) expire(now time.Time) {
	var failed []*dnsQuery
	for _, q := range r.pending {
		if now.Before(q.deadline) {
			continue
		}
		if q.attempt < r.attempts {
			r.send(q, now)
		} else {
			failed = append(failed, q)
		}
	}
	// Callbacks may close sessions and mutate the map, so call them
	// after the iteration.
	for _, q := range failed {
		r.finish(q, netip.Addr{}, errDNSTimeout)
	}
}
