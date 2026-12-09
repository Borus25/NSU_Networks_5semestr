package proxy

import (
	"container/heap"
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

	deadlines dnsDeadlineHeap

	readBuf [1500]byte // UDP replies without EDNS are at most 512 bytes

	onResolved func(s *session, ip netip.Addr, err error)
}

type dnsQuery struct {
	id       uint16
	name     dnsmessage.Name // FQDN, e.g. "example.com."
	packet   []byte
	attempt  int // attempts sent so far
	deadline time.Time
	heapPos  int // индекс в куче + 1; 0 означает, что записи нет
	queued   bool
	sess     *session
}

const (
	maxPendingQueries = 8192
	dnsFlushBatch     = 64
)

var (
	errDNSTimeout     = errors.New("DNS: no reply after all attempts")
	errDNSNoRecord    = errors.New("DNS: no A record")
	errDNSSendTimeout = errors.New("DNS: timed out waiting to send query")
)

type dnsDeadlineHeap []*dnsQuery

func (h dnsDeadlineHeap) Len() int { return len(h) }

func (h dnsDeadlineHeap) Less(i, j int) bool {
	return h[i].deadline.Before(h[j].deadline)
}

func (h dnsDeadlineHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].heapPos = i + 1
	h[j].heapPos = j + 1
}

func (h *dnsDeadlineHeap) Push(x any) {
	q := x.(*dnsQuery)
	*h = append(*h, q)
	q.heapPos = len(*h)
}

func (h *dnsDeadlineHeap) Pop() any {
	last := len(*h) - 1
	q := (*h)[last]
	(*h)[last] = nil
	*h = (*h)[:last]
	q.heapPos = 0
	return q
}

func (r *resolver) setDNSDeadline(q *dnsQuery, deadline time.Time) {
	q.deadline = deadline
	if q.heapPos == 0 {
		heap.Push(&r.deadlines, q)
		return
	}
	heap.Fix(&r.deadlines, q.heapPos-1)
}

func (r *resolver) clearDNSDeadline(q *dnsQuery) {
	if q.heapPos != 0 {
		heap.Remove(&r.deadlines, q.heapPos-1)
	}
	q.deadline = time.Time{}
}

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
		ID:               id,
		RecursionDesired: true,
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
	r.clearDNSDeadline(q)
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
	case dnsWriteDeferred(err):
		q.queued = true
		r.setDNSDeadline(q, now.Add(r.timeout))
		r.sendQueue = append(r.sendQueue, q)
	default:
		return fmt.Errorf("DNS: send query: %w", err)
	}

	return nil
}

func (r *resolver) markSent(q *dnsQuery, now time.Time) {
	q.queued = false
	q.attempt++
	r.setDNSDeadline(q, now.Add(r.timeout))
}

func (r *resolver) write(q *dnsQuery) error {
	_, err := unix.Write(r.fd, q.packet)
	if errors.Is(err, unix.ECONNREFUSED) {
		// Ошибка общего UDP-сокета может относиться к предыдущей
		// датаграмме. Повторяем запись не больше одного раза здесь.
		_, err = unix.Write(r.fd, q.packet)
	}
	return err
}

func dnsWriteDeferred(err error) bool {
	return err != nil &&
		(isTemporary(err) || errors.Is(err, unix.ECONNREFUSED))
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
	for processed := 0; processed < dnsFlushBatch && len(r.sendQueue) > 0; processed++ {
		q := r.sendQueue[0]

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
		if dnsWriteDeferred(err) {
			// Оставляем датаграмму в голове очереди.
			// Счётчик попыток и дедлайн не меняем.
			return
		}

		r.popSendQueue()
		q.queued = false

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
	r.clearDNSDeadline(q)
	r.removeQueued(q)

	sess := q.sess
	q.sess = nil
	r.onResolved(sess, ip, err)
}

// nextDeadline returns the earliest retry deadline, if any.
func (r *resolver) nextDeadline() (time.Time, bool) {
	if len(r.deadlines) == 0 {
		return time.Time{}, false
	}
	return r.deadlines[0].deadline, true
}

// expire retries timed-out queries or fails them after the last attempt.
func (r *resolver) expire(now time.Time) {
	for len(r.deadlines) > 0 {
		q := r.deadlines[0]
		if now.Before(q.deadline) {
			return
		}

		// Снимаем старый таймер до повтора: send() может поставить новый.
		r.clearDNSDeadline(q)

		switch {
		case q.queued:
			r.finish(q, netip.Addr{}, errDNSSendTimeout)

		case q.attempt >= r.attempts:
			r.finish(q, netip.Addr{}, errDNSTimeout)

		default:
			if err := r.send(q, now); err != nil {
				r.finish(q, netip.Addr{}, err)
			}
		}
	}
}
