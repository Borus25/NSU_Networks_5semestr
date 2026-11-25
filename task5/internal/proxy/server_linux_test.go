package proxy

// Integration tests: a real Server on 127.0.0.1:0, real TCP targets and a
// fake UDP DNS server. Test helpers use goroutines and blocking net.Conn
// freely — only the proxy itself must stay single-threaded.

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// ---------------------------------------------------------------------
// fixtures
// ---------------------------------------------------------------------

type dnsBehaviour func(name string, n int64) (ip netip.Addr, rcode dnsmessage.RCode, drop bool)

type fakeDNS struct {
	conn    *net.UDPConn
	queries atomic.Int64
	// behaviour(name, query number) -> answer IP, rcode, drop
	behaviour atomic.Pointer[dnsBehaviour]
}

func (d *fakeDNS) set(b dnsBehaviour) { d.behaviour.Store(&b) }

func startFakeDNS(t *testing.T) *fakeDNS {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	d := &fakeDNS{conn: c}
	d.set(func(string, int64) (netip.Addr, dnsmessage.RCode, bool) {
		return netip.MustParseAddr("127.0.0.1"), dnsmessage.RCodeSuccess, false
	})
	go d.serve()
	t.Cleanup(func() { c.Close() })
	return d
}

func (d *fakeDNS) addr() netip.AddrPort {
	return d.conn.LocalAddr().(*net.UDPAddr).AddrPort()
}

func (d *fakeDNS) serve() {
	buf := make([]byte, 1500)
	for {
		n, from, err := d.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		var msg dnsmessage.Message
		if msg.Unpack(buf[:n]) != nil || len(msg.Questions) != 1 {
			continue
		}
		cnt := d.queries.Add(1)
		q := msg.Questions[0]
		ip, rcode, drop := (*d.behaviour.Load())(strings.TrimSuffix(q.Name.String(), "."), cnt)
		if drop {
			continue
		}
		resp := dnsmessage.Message{
			Header:    dnsmessage.Header{ID: msg.ID, Response: true, RecursionAvailable: true, RCode: rcode},
			Questions: msg.Questions,
		}
		if rcode == dnsmessage.RCodeSuccess && ip.IsValid() {
			resp.Answers = []dnsmessage.Resource{{
				Header: dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60},
				Body:   &dnsmessage.AResource{A: ip.As4()},
			}}
		}
		out, _ := resp.Pack()
		d.conn.WriteToUDP(out, from)
	}
}

type testEnv struct {
	srv    *Server
	dns    *fakeDNS
	proxy  string
	events chan Event
}

func startProxy(t *testing.T, tweak func(*Options)) *testEnv {
	t.Helper()
	d := startFakeDNS(t)
	env := &testEnv{dns: d, events: make(chan Event, 4096)}
	opts := Options{
		Listen:       netip.MustParseAddrPort("127.0.0.1:0"),
		DNS:          d.addr(),
		DNSTimeout:   150 * time.Millisecond,
		CloseTimeout: time.Second,
		OnEvent: func(e Event) {
			select {
			case env.events <- e:
			default:
			}
		},
	}
	if os.Getenv("PROXY_TEST_LOG") != "" {
		opts.Logf = t.Logf
	}
	if tweak != nil {
		tweak(&opts)
	}
	srv, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	env.srv = srv
	env.proxy = srv.Addr().String()
	go srv.Serve() // the proxy's single event-loop goroutine
	return env
}

// echoServer echoes until EOF, then half-closes its side.
func echoServer(t *testing.T) netip.AddrPort {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				io.Copy(c, c)
				c.(*net.TCPConn).CloseWrite()
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).AddrPort()
}

func dialProxy(t *testing.T, env *testEnv) *net.TCPConn {
	t.Helper()
	c, err := net.DialTimeout("tcp4", env.proxy, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(20 * time.Second))
	t.Cleanup(func() { c.Close() })
	return c.(*net.TCPConn)
}

func readN(t *testing.T, c net.Conn, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := io.ReadFull(c, b); err != nil {
		t.Fatalf("read %d bytes: %v", n, err)
	}
	return b
}

func connectIPv4(dst netip.AddrPort) []byte {
	a := dst.Addr().As4()
	b := []byte{5, 1, 0, 1, a[0], a[1], a[2], a[3], 0, 0}
	binary.BigEndian.PutUint16(b[8:], dst.Port())
	return b
}

func connectDomain(name string, port uint16) []byte {
	b := append([]byte{5, 1, 0, 3, byte(len(name))}, name...)
	return binary.BigEndian.AppendUint16(b, port)
}

// handshake performs greeting + CONNECT and returns REP.
func handshake(t *testing.T, c net.Conn, req []byte) byte {
	t.Helper()
	if _, err := c.Write([]byte{5, 1, 0}); err != nil {
		t.Fatal(err)
	}
	if got := readN(t, c, 2); !bytes.Equal(got, []byte{5, 0}) {
		t.Fatalf("method reply %x, want 0500", got)
	}
	if _, err := c.Write(req); err != nil {
		t.Fatal(err)
	}
	reply := readN(t, c, 10)
	if reply[0] != 5 || reply[2] != 0 || reply[3] != 1 {
		t.Fatalf("bad reply header %x", reply)
	}
	return reply[1]
}

func expectEOF(t *testing.T, c net.Conn) {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	b := make([]byte, 1)
	n, err := c.Read(b)
	if n != 0 || err != io.EOF {
		t.Fatalf("expected EOF, got n=%d err=%v", n, err)
	}
}

// ---------------------------------------------------------------------
// method negotiation
// ---------------------------------------------------------------------

func TestGreetingSelectsNoAuth(t *testing.T) {
	env := startProxy(t, nil)
	c := dialProxy(t, env)
	c.Write([]byte{5, 2, 2, 0}) // offers user/pass and no-auth
	if got := readN(t, c, 2); !bytes.Equal(got, []byte{5, 0}) {
		t.Fatalf("got %x, want 0500", got)
	}
}

func TestGreetingRejectsWithoutNoAuth(t *testing.T) {
	env := startProxy(t, nil)
	c := dialProxy(t, env)
	c.Write([]byte{5, 1, 2})
	if got := readN(t, c, 2); !bytes.Equal(got, []byte{5, 0xff}) {
		t.Fatalf("got %x, want 05ff", got)
	}
	expectEOF(t, c)
}

func TestGreetingZeroMethodsRejected(t *testing.T) {
	env := startProxy(t, nil)
	c := dialProxy(t, env)
	c.Write([]byte{5, 0})
	if got := readN(t, c, 2); !bytes.Equal(got, []byte{5, 0xff}) {
		t.Fatalf("got %x, want 05ff", got)
	}
	expectEOF(t, c)
}

func TestWrongVersionClosed(t *testing.T) {
	env := startProxy(t, nil)
	c := dialProxy(t, env)
	c.Write([]byte{4, 1, 0, 80, 127, 0, 0, 1, 0})
	expectEOF(t, c)
}

// Every byte in its own TCP segment: the parser must not assume framing.
func TestByteByByteHandshake(t *testing.T) {
	env := startProxy(t, nil)
	echo := echoServer(t)
	c := dialProxy(t, env)
	c.SetNoDelay(true)

	send := func(b []byte) {
		for _, x := range b {
			c.Write([]byte{x})
			time.Sleep(5 * time.Millisecond)
		}
	}
	send([]byte{5, 1, 0})
	if got := readN(t, c, 2); !bytes.Equal(got, []byte{5, 0}) {
		t.Fatalf("method reply %x", got)
	}
	send(connectIPv4(echo))
	if rep := readN(t, c, 10)[1]; rep != 0 {
		t.Fatalf("REP=%#x", rep)
	}
	c.Write([]byte("ping"))
	if got := readN(t, c, 4); string(got) != "ping" {
		t.Fatalf("echo %q", got)
	}
}

// Greeting, CONNECT and application data in a single write.
func TestPipelinedHandshakeAndData(t *testing.T) {
	env := startProxy(t, nil)
	echo := echoServer(t)
	c := dialProxy(t, env)

	msg := append([]byte{5, 1, 0}, connectIPv4(echo)...)
	msg = append(msg, "early-data"...)
	c.Write(msg)

	if got := readN(t, c, 2); !bytes.Equal(got, []byte{5, 0}) {
		t.Fatalf("method %x", got)
	}
	if rep := readN(t, c, 10)[1]; rep != 0 {
		t.Fatalf("REP=%#x", rep)
	}
	if got := readN(t, c, 10); string(got) != "early-data" {
		t.Fatalf("got %q", got)
	}
}

// ---------------------------------------------------------------------
// CONNECT and errors
// ---------------------------------------------------------------------

func TestConnectReplyHasBoundAddress(t *testing.T) {
	env := startProxy(t, nil)
	echo := echoServer(t)
	c := dialProxy(t, env)
	c.Write([]byte{5, 1, 0})
	readN(t, c, 2)
	c.Write(connectIPv4(echo))
	r := readN(t, c, 10)
	if r[1] != 0 {
		t.Fatalf("REP=%#x", r[1])
	}
	if !bytes.Equal(r[4:8], []byte{127, 0, 0, 1}) || binary.BigEndian.Uint16(r[8:]) == 0 {
		t.Fatalf("BND.ADDR/PORT not filled: %x", r)
	}
}

func TestUnsupportedCommand(t *testing.T) {
	env := startProxy(t, nil)
	c := dialProxy(t, env)
	c.Write([]byte{5, 1, 0})
	readN(t, c, 2)
	c.Write([]byte{5, 2, 0, 1, 127, 0, 0, 1, 0, 80}) // BIND
	if rep := readN(t, c, 10)[1]; rep != repCommandNotSupported {
		t.Fatalf("REP=%#x, want 07", rep)
	}
	expectEOF(t, c)
}

func TestIPv6NotSupported(t *testing.T) {
	env := startProxy(t, nil)
	c := dialProxy(t, env)
	c.Write([]byte{5, 1, 0})
	readN(t, c, 2)
	req := append([]byte{5, 1, 0, 4}, make([]byte, 16)...)
	c.Write(append(req, 0, 80))
	if rep := readN(t, c, 10)[1]; rep != repAddressNotSupported {
		t.Fatalf("REP=%#x, want 08", rep)
	}
	expectEOF(t, c)
}

func TestConnectionRefused(t *testing.T) {
	env := startProxy(t, nil)
	ln, _ := net.Listen("tcp4", "127.0.0.1:0")
	closed := ln.Addr().(*net.TCPAddr).AddrPort()
	ln.Close()

	c := dialProxy(t, env)
	if rep := handshake(t, c, connectIPv4(closed)); rep != repConnectionRefused {
		t.Fatalf("REP=%#x, want 05", rep)
	}
	expectEOF(t, c)
}

// ---------------------------------------------------------------------
// data relay
// ---------------------------------------------------------------------

// 16 MiB in both directions at the same time through 64 KiB buffers.
func TestBidirectionalBulk(t *testing.T) {
	env := startProxy(t, nil)
	echo := echoServer(t)
	c := dialProxy(t, env)
	if rep := handshake(t, c, connectIPv4(echo)); rep != 0 {
		t.Fatalf("REP=%#x", rep)
	}

	const size = 16 << 20
	data := make([]byte, size)
	rand.Read(data)
	want := sha256.Sum256(data)

	errc := make(chan error, 1)
	go func() {
		_, err := c.Write(data)
		if err == nil {
			err = c.CloseWrite() // half-close: we still read the echo
		}
		errc <- err
	}()

	h := sha256.New()
	n, err := io.Copy(h, c) // until the echo server's FIN
	if err != nil {
		t.Fatal(err)
	}
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	if n != size || !bytes.Equal(h.Sum(nil), want[:]) {
		t.Fatalf("got %d bytes, checksum mismatch=%v", n, !bytes.Equal(h.Sum(nil), want[:]))
	}
}

// Client half-closes first; the server replies only after seeing EOF.
// The proxy must keep the remote→client direction alive.
func TestHalfCloseFromClient(t *testing.T) {
	env := startProxy(t, nil)
	ln, _ := net.Listen("tcp4", "127.0.0.1:0")
	defer ln.Close()
	go func() {
		s, err := ln.Accept()
		if err != nil {
			return
		}
		defer s.Close()
		req, _ := io.ReadAll(s) // returns on proxy-forwarded FIN
		time.Sleep(100 * time.Millisecond)
		fmt.Fprintf(s, "got %d bytes", len(req))
	}()

	c := dialProxy(t, env)
	if rep := handshake(t, c, connectIPv4(ln.Addr().(*net.TCPAddr).AddrPort())); rep != 0 {
		t.Fatalf("REP=%#x", rep)
	}
	c.Write([]byte("hello, half-close"))
	c.CloseWrite()
	resp, err := io.ReadAll(c)
	if err != nil {
		t.Fatal(err)
	}
	if string(resp) != "got 17 bytes" {
		t.Fatalf("resp %q", resp)
	}
}

// Server half-closes first; the client must still be able to send.
func TestHalfCloseFromServer(t *testing.T) {
	env := startProxy(t, nil)
	ln, _ := net.Listen("tcp4", "127.0.0.1:0")
	defer ln.Close()
	got := make(chan string, 1)
	go func() {
		s, err := ln.Accept()
		if err != nil {
			return
		}
		defer s.Close()
		s.Write([]byte("banner"))
		s.(*net.TCPConn).CloseWrite()
		b, _ := io.ReadAll(s)
		got <- string(b)
	}()

	c := dialProxy(t, env)
	handshake(t, c, connectIPv4(ln.Addr().(*net.TCPAddr).AddrPort()))
	b, _ := io.ReadAll(c) // banner + EOF
	if string(b) != "banner" {
		t.Fatalf("banner %q", b)
	}
	c.Write([]byte("still writing"))
	c.CloseWrite()
	select {
	case s := <-got:
		if s != "still writing" {
			t.Fatalf("server got %q", s)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("server did not receive data after its own half-close")
	}
}

// A client that does not read must not make the proxy buffer unboundedly:
// the upstream writer must eventually block.
func TestBackpressureBoundsMemory(t *testing.T) {
	env := startProxy(t, func(o *Options) { o.BufferSize = 16 << 10 })
	ln, _ := net.Listen("tcp4", "127.0.0.1:0")
	defer ln.Close()
	written := make(chan int64, 1)
	go func() {
		s, err := ln.Accept()
		if err != nil {
			return
		}
		defer s.Close()
		chunk := make([]byte, 4096)
		var total int64
		for {
			s.SetWriteDeadline(time.Now().Add(500 * time.Millisecond))
			n, err := s.Write(chunk)
			total += int64(n)
			if err != nil {
				written <- total
				return
			}
		}
	}()

	c := dialProxy(t, env)
	c.SetReadBuffer(16 << 10)
	handshake(t, c, connectIPv4(ln.Addr().(*net.TCPAddr).AddrPort()))
	total := <-written // client never reads

	// Kernel socket buffers on loopback can hold several MiB; the point is
	// that the total is finite and stops growing.
	if total > 64<<20 {
		t.Fatalf("upstream wrote %d bytes into a non-reading client", total)
	}
	t.Logf("writer stalled after %d bytes (proxy buffer 16 KiB)", total)
}

func TestManyParallelClients(t *testing.T) {
	env := startProxy(t, nil)
	echo := echoServer(t)
	var wg sync.WaitGroup
	errs := make(chan error, 200)
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c, err := net.Dial("tcp4", env.proxy)
			if err != nil {
				errs <- err
				return
			}
			defer c.Close()
			c.SetDeadline(time.Now().Add(15 * time.Second))
			var req []byte
			if i%2 == 0 {
				req = connectIPv4(echo)
			} else {
				req = connectDomain("echo"+strconv.Itoa(i)+".test", echo.Port())
			}
			c.Write(append([]byte{5, 1, 0}, req...))
			hdr := make([]byte, 12)
			if _, err := io.ReadFull(c, hdr); err != nil || hdr[3] != 0 {
				errs <- fmt.Errorf("client %d: handshake %x %v", i, hdr, err)
				return
			}
			payload := bytes.Repeat([]byte{byte(i)}, 100_000)
			go c.Write(payload)
			got := make([]byte, len(payload))
			if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(got, payload) {
				errs <- fmt.Errorf("client %d: echo mismatch: %v", i, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// ---------------------------------------------------------------------
// DNS
// ---------------------------------------------------------------------

func TestDomainResolved(t *testing.T) {
	env := startProxy(t, nil)
	echo := echoServer(t)
	c := dialProxy(t, env)
	if rep := handshake(t, c, connectDomain("echo.test", echo.Port())); rep != 0 {
		t.Fatalf("REP=%#x", rep)
	}
	c.Write([]byte("via dns"))
	if got := readN(t, c, 7); string(got) != "via dns" {
		t.Fatalf("got %q", got)
	}
}

func TestDomainIPv4Literal(t *testing.T) {
	env := startProxy(t, nil)
	echo := echoServer(t)
	c := dialProxy(t, env)
	if rep := handshake(t, c, connectDomain("127.0.0.1", echo.Port())); rep != 0 {
		t.Fatalf("REP=%#x", rep)
	}
	if q := env.dns.queries.Load(); q != 0 {
		t.Fatalf("IP literal must not hit DNS, got %d queries", q)
	}
}

func TestDNSNXDomain(t *testing.T) {
	env := startProxy(t, nil)
	env.dns.set(func(string, int64) (netip.Addr, dnsmessage.RCode, bool) {
		return netip.Addr{}, dnsmessage.RCodeNameError, false
	})
	c := dialProxy(t, env)
	if rep := handshake(t, c, connectDomain("nope.test", 80)); rep != repHostUnreachable {
		t.Fatalf("REP=%#x, want 04", rep)
	}
	expectEOF(t, c)
}

func TestDNSRetrySucceedsOnThirdAttempt(t *testing.T) {
	env := startProxy(t, nil)
	echo := echoServer(t)
	env.dns.set(func(_ string, n int64) (netip.Addr, dnsmessage.RCode, bool) {
		return netip.MustParseAddr("127.0.0.1"), dnsmessage.RCodeSuccess, n < 3
	})
	c := dialProxy(t, env)
	if rep := handshake(t, c, connectDomain("lossy.test", echo.Port())); rep != 0 {
		t.Fatalf("REP=%#x", rep)
	}
	if q := env.dns.queries.Load(); q != 3 {
		t.Fatalf("queries=%d, want 3", q)
	}
}

func TestDNSTimeoutAfterThreeAttempts(t *testing.T) {
	env := startProxy(t, nil)
	env.dns.set(func(string, int64) (netip.Addr, dnsmessage.RCode, bool) {
		return netip.Addr{}, 0, true // drop everything
	})
	c := dialProxy(t, env)
	start := time.Now()
	if rep := handshake(t, c, connectDomain("silent.test", 80)); rep != repHostUnreachable {
		t.Fatalf("REP=%#x, want 04", rep)
	}
	elapsed := time.Since(start)
	expectEOF(t, c)
	if q := env.dns.queries.Load(); q != 3 {
		t.Fatalf("queries=%d, want exactly 3", q)
	}
	if elapsed < 400*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("failed after %v, want ≈ 3×150ms", elapsed)
	}
}

// A silent DNS for one client must not delay another client.
func TestSlowDNSDoesNotBlockOthers(t *testing.T) {
	env := startProxy(t, func(o *Options) { o.DNSTimeout = time.Second })
	echo := echoServer(t)
	env.dns.set(func(name string, _ int64) (netip.Addr, dnsmessage.RCode, bool) {
		return netip.MustParseAddr("127.0.0.1"), dnsmessage.RCodeSuccess, name == "silent.test"
	})

	slow := dialProxy(t, env)
	slow.Write(append([]byte{5, 1, 0}, connectDomain("silent.test", 80)...))

	start := time.Now()
	fast := dialProxy(t, env)
	if rep := handshake(t, fast, connectIPv4(echo)); rep != 0 {
		t.Fatalf("REP=%#x", rep)
	}
	fast.Write([]byte("x"))
	readN(t, fast, 1)
	if d := time.Since(start); d > 300*time.Millisecond {
		t.Fatalf("second client waited %v", d)
	}
}

func TestClientLeavesDuringDNS(t *testing.T) {
	const dnsTimeout = 200 * time.Millisecond

	env := startProxy(t, func(o *Options) {
		o.DNSTimeout = dnsTimeout
		o.DNSAttempts = 3
	})

	firstQuery := make(chan struct{}, 1)
	env.dns.set(func(name string, n int64) (netip.Addr, dnsmessage.RCode, bool) {
		if name == "gone.test" && n == 1 {
			firstQuery <- struct{}{}
		}
		return netip.Addr{}, 0, true // Не отвечаем: запрос останется в pending.
	})

	c := dialProxy(t, env)
	defer c.Close()

	msg := append([]byte{5, 1, 0}, connectDomain("gone.test", 80)...)
	if _, err := c.Write(msg); err != nil {
		t.Fatalf("write SOCKS greeting and CONNECT: %v", err)
	}

	if got := readN(t, c, 2); !bytes.Equal(got, []byte{5, 0}) {
		t.Fatalf("method reply = %x, want 0500", got)
	}

	select {
	case <-firstQuery:
		// DNS-запрос уже отправлен; теперь проверяем его отмену.
	case <-time.After(2 * time.Second):
		t.Fatal("DNS server did not receive the first query")
	}

	if err := c.SetLinger(0); err != nil {
		t.Fatalf("set abortive TCP close: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("abort client connection: %v", err)
	}

	deadline := time.After(2 * time.Second)
	for {
		select {
		case e := <-env.events:
			if e.Kind != EventClosed {
				continue
			}

			// Если DNS не отменён, за это время успеют пройти все повторы.
			time.Sleep(4 * dnsTimeout)
			if got := env.dns.queries.Load(); got != 1 {
				t.Fatalf("DNS queries after client reset = %d, want exactly 1", got)
			}
			return

		case <-deadline:
			t.Fatal("session did not close after client reset")
		}
	}
}

// ---------------------------------------------------------------------
// event loop properties
// ---------------------------------------------------------------------

// processCPU returns user+system CPU time of the whole test process.
func processCPU() time.Duration {
	var ru syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// With idle clients in every state the loop must sleep in poll.
func TestNoBusyWaitWhenIdle(t *testing.T) {
	env := startProxy(t, func(o *Options) { o.DNSTimeout = time.Second })
	echo := echoServer(t)
	env.dns.set(func(string, int64) (netip.Addr, dnsmessage.RCode, bool) {
		return netip.Addr{}, 0, true
	})

	idleGreeting := dialProxy(t, env) // waiting for greeting
	_ = idleGreeting
	resolving := dialProxy(t, env) // waiting for DNS
	resolving.Write(append([]byte{5, 1, 0}, connectDomain("silent.test", 80)...))
	relay := dialProxy(t, env) // established, no traffic
	handshake(t, relay, connectIPv4(echo))

	time.Sleep(100 * time.Millisecond)
	before := processCPU()
	time.Sleep(time.Second)
	used := processCPU() - before
	if used > 100*time.Millisecond {
		t.Fatalf("idle proxy used %v CPU in 1s — busy waiting?", used)
	}
	t.Logf("CPU during 1s idle: %v", used)
}
