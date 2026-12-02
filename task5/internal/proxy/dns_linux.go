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
	// sendQueue holds queries whose datagram could not be sent yet (EAGAIN).
	sendQueue []*dnsQuery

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
	errDNSTimeout     = errors.New("DNS: no reply after all attempts")
	errDNSNoRecord    = errors.New("DNS: no A record")
	errDNSSendTimeout = errors.New("DNS: timed out waiting to send query")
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

func (r *resolver) close() {
	_ = unix.Close(r.fd)
}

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
		Header: dnsmessage.Header{
			ID:               id,
			RecursionDesired: true,
		},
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

	if err := r.send(q, now); err != nil {
		delete(r.pending, id)
		return 0, err
	}

	return id, nil
}

// cancel forgets a query, e.g. when its client disconnected.
// A late reply with this ID will then be ignored.
func (r *resolver) cancel(id uint16) {
	q := r.pending[id]
	if q == nil {
		return
	}

	delete(r.pending, id)
	r.removeQueued(q)
	q.sess = nil
}

func (r *resolver) removeQueued(q *dnsQuery) {
	if !q.queued {
		return
	}
	q.queued = false

	for i, queued := range r.sendQueue {
		if queued != q {
			continue
		}

		// Сохраняем порядок остальных датаграмм.
		copy(r.sendQueue[i:], r.sendQueue[i+1:])

		// Обнуляем хвост, чтобы массив среза не удерживал указатель.
		last := len(r.sendQueue) - 1
		r.sendQueue[last] = nil
		r.sendQueue = r.sendQueue[:last]
		return
	}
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
func (r *resolver) send(q *dnsQuery, now time.Time) error {
	if q.queued {
		return nil
	}

	err := r.write(q)
	switch {
	case err == nil:
		r.markSent(q, time.Now())
	case isTemporary(err):
		q.queued = true
		q.deadline = now.Add(r.timeout)
		r.sendQueue = append(r.sendQueue, q)
	default:
		return fmt.Errorf("DNS: send query: %w", err)
	}

	return nil
}

func (r *resolver) markSent(q *dnsQuery, now time.Time) {
	q.queued = false
	q.attempt++
	q.deadline = now.Add(r.timeout)
}

func (r *resolver) write(q *dnsQuery) error {
	_, err := unix.Write(r.fd, q.packet)
	return err
}

// wantWrite tells the loop whether to poll the UDP socket for POLLOUT.
func (r *resolver) wantWrite() bool {
	for len(r.sendQueue) > 0 {
		q := r.sendQueue[0]
		if r.pending[q.id] == q && q.queued {
			return true
		}
		r.popSendQueue()
	}
	return false
}

// flush is called on POLLOUT and sends queued datagrams.
func (r *resolver) flush() {
	for len(r.sendQueue) > 0 {
		q := r.sendQueue[0]

		// Проверка по указателю важна: DNS ID мог быть переиспользован.
		if r.pending[q.id] != q || !q.queued {
			r.popSendQueue()
			continue
		}

		if !time.Now().Before(q.deadline) {
			r.popSendQueue()
			r.finish(q, netip.Addr{}, errDNSSendTimeout)
			continue
		}

		err := r.write(q)
		if err != nil && isTemporary(err) {
			return // Оставляем голову очереди и её дедлайн без изменений.
		}

		r.popSendQueue()

		if err != nil {
			r.finish(q, netip.Addr{}, fmt.Errorf("DNS: send query: %w", err))
			continue
		}

		r.markSent(q, time.Now())
	}
}

func (r *resolver) popSendQueue() {
	r.sendQueue[0] = nil
	r.sendQueue = r.sendQueue[1:]
}

// handleRead is called on POLLIN and drains available datagrams.
func (r *resolver) handleRead() {
	for range 64 {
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
		return
	}

	question, err := p.Question()
	if err != nil ||
		question.Type != dnsmessage.TypeA ||
		question.Class != dnsmessage.ClassINET ||
		!strings.EqualFold(question.Name.String(), q.name.String()) {
		return
	}

	// После первого вопроса секция должна закончиться.
	// nil означает, что есть второй вопрос; другая ошибка —
	// что он заявлен, но его не удалось прочитать.
	if err := p.SkipQuestion(); err != dnsmessage.ErrSectionDone {
		return
	}

	ip, err := r.extractA(&p, h, q.name)
	r.finish(q, ip, err)
}

func (r *resolver) extractA(p *dnsmessage.Parser, h dnsmessage.Header, requested dnsmessage.Name) (netip.Addr, error) {
	if h.RCode != dnsmessage.RCodeSuccess {
		return netip.Addr{}, fmt.Errorf("DNS: response code %v", h.RCode)
	}

	addresses := make(map[string]netip.Addr)
	aliases := make(map[string]string)
	conflicts := make(map[string]bool)

	for {
		answer, err := p.AnswerHeader()
		if err == dnsmessage.ErrSectionDone {
			break
		}
		if err == nil {
			owner := strings.ToLower(answer.Name.String())

			switch {
			case answer.Class == dnsmessage.ClassINET &&
				answer.Type == dnsmessage.TypeA:
				var a dnsmessage.AResource
				a, err = p.AResource()
				if err == nil {
					if _, exists := addresses[owner]; !exists {
						addresses[owner] = netip.AddrFrom4(a.A)
					}
				}

			case answer.Class == dnsmessage.ClassINET &&
				answer.Type == dnsmessage.TypeCNAME:
				var cname dnsmessage.CNAMEResource
				cname, err = p.CNAMEResource()
				if err == nil {
					target := strings.ToLower(cname.CNAME.String())
					if prev, exists := aliases[owner]; exists && prev != target {
						conflicts[owner] = true
					} else {
						aliases[owner] = target
					}
				}

			default:
				err = p.SkipAnswer()
			}
		}

		if err != nil {
			if h.Truncated {
				// В усечённом ответе проверяем, достаточно ли
				// уже полностью прочитанных записей.
				break
			}
			return netip.Addr{}, fmt.Errorf("DNS: parse answer: %w", err)
		}
	}

	name := strings.ToLower(requested.String())
	visited := make(map[string]bool)

	for {
		if visited[name] {
			return netip.Addr{}, fmt.Errorf("DNS: CNAME loop at %s", name)
		}
		visited[name] = true

		if conflicts[name] {
			return netip.Addr{}, fmt.Errorf("DNS: conflicting CNAME records for %s", name)
		}

		target, hasCNAME := aliases[name]
		ip, hasAddress := addresses[name]

		switch {
		case hasCNAME && hasAddress:
			return netip.Addr{}, fmt.Errorf("DNS: both CNAME and A for %s", name)
		case hasCNAME:
			name = target
		case hasAddress:
			return ip, nil
		default:
			return netip.Addr{}, errDNSNoRecord
		}
	}
}

func (r *resolver) finish(q *dnsQuery, ip netip.Addr, err error) {
	if r.pending[q.id] != q {
		return
	}

	delete(r.pending, q.id)
	r.removeQueued(q)

	sess := q.sess
	q.sess = nil
	r.onResolved(sess, ip, err)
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
	type failure struct {
		q   *dnsQuery
		err error
	}

	var failed []failure

	for _, q := range r.pending {
		if now.Before(q.deadline) {
			continue
		}

		switch {
		case q.queued:
			failed = append(failed, failure{q, errDNSSendTimeout})

		case q.attempt >= r.attempts:
			failed = append(failed, failure{q, errDNSTimeout})

		default:
			if err := r.send(q, now); err != nil {
				failed = append(failed, failure{q, err})
			}
		}
	}

	for _, f := range failed {
		if r.pending[f.q.id] == f.q {
			r.finish(f.q, netip.Addr{}, f.err)
		}
	}
}
