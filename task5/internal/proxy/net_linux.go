package proxy

import (
	"errors"
	"net/netip"

	"golang.org/x/sys/unix"
)

// Thin wrappers over Linux socket syscalls. Every socket is created with
// SOCK_NONBLOCK, so no call here can put the thread to sleep.

func newListener(addr netip.AddrPort, backlog int) (int, error) {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	if err = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	if err = unix.Bind(fd, toSockaddr(addr)); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	if err = unix.Listen(fd, backlog); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

// newUDPConnected creates a non-blocking UDP socket "connected" to peer.
// connect(2) on UDP sends nothing: it only fixes the default destination
// and makes the kernel drop datagrams from any other source.
func newUDPConnected(peer netip.AddrPort) (int, error) {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	if err = unix.Connect(fd, toSockaddr(peer)); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

// startConnect begins a non-blocking TCP connect.
// done == true: connected immediately (typical for loopback).
// done == false: EINPROGRESS, wait for POLLOUT and check SO_ERROR.
func startConnect(dst netip.AddrPort) (fd int, done bool, err error) {
	fd, err = unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, false, err
	}
	setNoDelay(fd)
	err = unix.Connect(fd, toSockaddr(dst))
	switch {
	case err == nil:
		return fd, true, nil
	case errors.Is(err, unix.EINPROGRESS) || errors.Is(err, unix.EINTR):
		return fd, false, nil
	default:
		_ = unix.Close(fd)
		return -1, false, err
	}
}

// connectResult reads the outcome of an asynchronous connect.
func connectResult(fd int) error {
	v, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
	if err != nil {
		return err
	}
	if v != 0 {
		return unix.Errno(v)
	}
	return nil
}

// setNoDelay disables Nagle: the proxy forwards whatever it got at once,
// otherwise small writes could be delayed by up to ~40ms on each hop.
func setNoDelay(fd int) {
	_ = unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_NODELAY, 1)
}

func localAddr(fd int) netip.AddrPort {
	sa, err := unix.Getsockname(fd)
	if err != nil {
		return netip.AddrPort{}
	}
	return fromSockaddr(sa)
}

func toSockaddr(ap netip.AddrPort) unix.Sockaddr {
	return &unix.SockaddrInet4{Addr: ap.Addr().As4(), Port: int(ap.Port())}
}

func fromSockaddr(sa unix.Sockaddr) netip.AddrPort {
	if v4, ok := sa.(*unix.SockaddrInet4); ok {
		return netip.AddrPortFrom(netip.AddrFrom4(v4.Addr), uint16(v4.Port))
	}
	return netip.AddrPort{}
}

// connectErrorToRep maps connect(2) errors to SOCKS5 REP codes.
func connectErrorToRep(err error) byte {
	var errno unix.Errno
	if !errors.As(err, &errno) {
		return repGeneralFailure
	}
	switch {
	case errors.Is(errno, unix.ECONNREFUSED):
		return repConnectionRefused
	case errors.Is(errno, unix.ENETUNREACH), errors.Is(errno, unix.ENETDOWN):
		return repNetworkUnreachable
	case errors.Is(errno, unix.EHOSTUNREACH), errors.Is(errno, unix.EHOSTDOWN), errors.Is(errno, unix.ETIMEDOUT):
		return repHostUnreachable
	case errors.Is(errno, unix.EACCES), errors.Is(errno, unix.EPERM):
		return repNotAllowed
	}
	return repGeneralFailure
}

// isTemporary reports errors meaning "not ready yet, wait for poll".
func isTemporary(err error) bool {
	return errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR)
}
