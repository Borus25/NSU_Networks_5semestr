package proxy

import (
	"net/netip"
	"time"
)

// Options configures the server. Zero values are replaced by defaults.
type Options struct {
	Listen netip.AddrPort // TCP address for SOCKS5 clients
	DNS    netip.AddrPort // recursive resolver for ATYP=0x03

	// BufferSize is the capacity of EACH of the two per-session queues
	// (client→remote and remote→client). Memory per client is therefore
	// bounded by about 2*BufferSize plus a few hundred bytes of state.
	BufferSize  int
	MaxSessions int

	HandshakeTimeout time.Duration // greeting + request must arrive in time
	ConnectTimeout   time.Duration // outgoing TCP connect
	DNSTimeout       time.Duration // per DNS attempt
	DNSAttempts      int           // total attempts: initial + retries
	CloseTimeout     time.Duration // flush an error reply and wait for client FIN

	// Logf receives human-readable log lines. Nil disables logging.
	// NOTE: it is called from the event loop, so a slow sink (a blocked
	// terminal) slows the proxy down. Leave it nil for strict runs.
	Logf func(format string, args ...any)

	// OnEvent receives structured session events. It is the hook for the
	// future web page with connections/visited hosts. Called from the event
	// loop: it must be fast and must not block.
	OnEvent func(Event)
}

const (
	defaultBufferSize       = 64 << 10
	defaultMaxSessions      = 2048
	defaultHandshakeTimeout = 30 * time.Second
	defaultConnectTimeout   = 10 * time.Second
	defaultDNSTimeout       = 2 * time.Second
	defaultDNSAttempts      = 3
	defaultCloseTimeout     = 5 * time.Second
)

func (o *Options) setDefaults() {
	if o.BufferSize <= 0 {
		o.BufferSize = defaultBufferSize
	}
	if o.MaxSessions <= 0 {
		o.MaxSessions = defaultMaxSessions
	}
	if o.HandshakeTimeout <= 0 {
		o.HandshakeTimeout = defaultHandshakeTimeout
	}
	if o.ConnectTimeout <= 0 {
		o.ConnectTimeout = defaultConnectTimeout
	}
	if o.DNSTimeout <= 0 {
		o.DNSTimeout = defaultDNSTimeout
	}
	if o.DNSAttempts <= 0 {
		o.DNSAttempts = defaultDNSAttempts
	}
	if o.CloseTimeout <= 0 {
		o.CloseTimeout = defaultCloseTimeout
	}
}

// EventKind identifies a session lifecycle event.
type EventKind int

const (
	EventAccepted  EventKind = iota // TCP client accepted
	EventRequest                    // CONNECT target is known
	EventConnected                  // upstream connection established, REP=00 queued
	EventFailed                     // error REP queued
	EventClosed                     // session finished, counters are final
)

func (k EventKind) String() string {
	switch k {
	case EventAccepted:
		return "accepted"
	case EventRequest:
		return "request"
	case EventConnected:
		return "connected"
	case EventFailed:
		return "failed"
	case EventClosed:
		return "closed"
	}
	return "unknown"
}

// Event is a snapshot of a session at the moment of a lifecycle change.
type Event struct {
	Kind      EventKind
	Time      time.Time
	SessionID uint64
	Client    netip.AddrPort
	Target    string         // "host:port" as requested by the client
	Remote    netip.AddrPort // resolved upstream address
	Rep       byte           // SOCKS reply code for Connected/Failed
	BytesUp   uint64         // client → remote
	BytesDown uint64         // remote → client
	Duration  time.Duration
	Reason    string
}
