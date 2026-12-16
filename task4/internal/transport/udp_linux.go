//go:build linux

package transport

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sync"
	"syscall"

	"task4/internal/wire"

	"golang.org/x/net/ipv4"
)

var multicastGroup = &net.UDPAddr{
	IP:   net.IPv4(239, 192, 0, 4),
	Port: 9193,
}

type Packet struct {
	Data      []byte
	From      netip.AddrPort
	Multicast bool
}

type UDP struct {
	game *net.UDPConn
	lan  net.PacketConn
	out  *ipv4.PacketConn

	interfaces []net.Interface
	incoming   chan Packet
	done       chan struct{}
	readers    sync.WaitGroup
	closeOnce  sync.Once
}

// Open returns non-fatal multicast problems separately from fatal errors.
// A working game socket is enough to use the course server.
func Open() (*UDP, []error, error) {
	game, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	if err != nil {
		return nil, nil, fmt.Errorf("bind game socket: %w", err)
	}

	u := &UDP{
		game:     game,
		out:      ipv4.NewPacketConn(game),
		incoming: make(chan Packet, 128),
		done:     make(chan struct{}),
	}

	var warnings []error
	if err := u.out.SetMulticastTTL(1); err != nil {
		warnings = append(warnings, fmt.Errorf("set multicast TTL: %w", err))
	}
	if err := u.out.SetMulticastLoopback(true); err != nil {
		warnings = append(warnings, fmt.Errorf("enable multicast loopback: %w", err))
	}

	lc := net.ListenConfig{Control: reuseAddr}
	u.lan, err = lc.ListenPacket(context.Background(), "udp4", "0.0.0.0:9193")
	if err != nil {
		warnings = append(warnings, fmt.Errorf("bind LAN multicast socket: %w", err))
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		warnings = append(warnings, fmt.Errorf("list interfaces: %w", err))
	}

	var lan *ipv4.PacketConn
	if u.lan != nil {
		lan = ipv4.NewPacketConn(u.lan)
	}

	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagMulticast == 0 {
			continue
		}

		addrs, err := iface.Addrs()
		if err != nil {
			warnings = append(warnings, fmt.Errorf("%s: list addresses: %w", iface.Name, err))
			continue
		}

		hasIPv4 := false
		for _, addr := range addrs {
			ip, _, err := net.ParseCIDR(addr.String())
			if err == nil && ip.To4() != nil {
				hasIPv4 = true
				break
			}
		}
		if !hasIPv4 {
			continue
		}

		// A failed receive-side join does not rule out sending.
		u.interfaces = append(u.interfaces, iface)
		if lan != nil {
			if err := lan.JoinGroup(&iface, multicastGroup); err != nil {
				warnings = append(warnings, fmt.Errorf("%s: join multicast: %w", iface.Name, err))
			}
		}
	}

	u.readers.Add(1)
	go u.read(u.game, false)
	if u.lan != nil {
		u.readers.Add(1)
		go u.read(u.lan, true)
	}

	return u, warnings, nil
}

func reuseAddr(_, _ string, raw syscall.RawConn) error {
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		sockErr = syscall.SetsockoptInt(
			int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1,
		)
	}); err != nil {
		return err
	}
	return sockErr
}

func (u *UDP) Incoming() <-chan Packet {
	return u.incoming
}

func (u *UDP) LocalAddr() netip.AddrPort {
	return u.game.LocalAddr().(*net.UDPAddr).AddrPort()
}

func (u *UDP) Send(data []byte, to netip.AddrPort) error {
	if len(data) > wire.MaxDatagramSize {
		return wire.ErrDatagramTooLarge
	}
	if !to.IsValid() || !to.Addr().Is4() || to.Port() == 0 {
		return fmt.Errorf("invalid IPv4 destination: %s", to)
	}
	_, err := u.game.WriteToUDPAddrPort(data, to)
	return err
}

// Announce sends on every eligible interface using the game socket.
func (u *UDP) Announce(data []byte) []error {
	if len(data) > wire.MaxDatagramSize {
		return []error{wire.ErrDatagramTooLarge}
	}

	only := os.Getenv("SNAKE_LAN_IFACE")
	matched := false
	var failures []error

	for _, iface := range u.interfaces {
		if only != "" && iface.Name != only {
			continue
		}
		matched = true
		_, err := u.out.WriteTo(
			data,
			&ipv4.ControlMessage{IfIndex: iface.Index},
			multicastGroup,
		)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: send multicast: %w", iface.Name, err))
		}
	}

	if only != "" && !matched {
		failures = append(failures, fmt.Errorf(
			"SNAKE_LAN_IFACE=%q: нет подходящего IPv4 multicast-интерфейса",
			only,
		))
	}

	return failures
}

func (u *UDP) read(conn net.PacketConn, multicast bool) {
	defer u.readers.Done()

	// An oversized datagram cannot masquerade as an exact 1200-byte packet.
	buf := make([]byte, wire.MaxDatagramSize+1)
	for {
		n, addr, err := conn.ReadFrom(buf)
		if err != nil {
			return
		}
		if n > wire.MaxDatagramSize {
			continue
		}

		udpAddr, ok := addr.(*net.UDPAddr)
		if !ok {
			continue
		}
		from := udpAddr.AddrPort()
		from = netip.AddrPortFrom(from.Addr().Unmap(), from.Port())
		if !from.IsValid() || !from.Addr().Is4() || from.Port() == 0 {
			continue
		}

		p := Packet{
			Data:      append([]byte(nil), buf[:n]...),
			From:      from,
			Multicast: multicast,
		}
		select {
		case <-u.done:
			return
		case u.incoming <- p:
		default:
			// Keep the socket reader running if the consumer is behind.
		}
	}
}

func (u *UDP) Close() {
	u.closeOnce.Do(func() {
		close(u.done)
		_ = u.game.Close()
		if u.lan != nil {
			_ = u.lan.Close()
		}
		u.readers.Wait()
		close(u.incoming)
	})
}
