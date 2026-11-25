package proxy

import (
	"encoding/binary"
	"net/netip"
	"slices"
)

// SOCKS5 constants from RFC 1928.
const (
	socksVersion = 0x05

	methodNoAuth       = 0x00
	methodNoAcceptable = 0xFF

	cmdConnect = 0x01

	atypIPv4   = 0x01
	atypDomain = 0x03
	atypIPv6   = 0x04

	repSucceeded           = 0x00
	repGeneralFailure      = 0x01
	repNotAllowed          = 0x02
	repNetworkUnreachable  = 0x03
	repHostUnreachable     = 0x04
	repConnectionRefused   = 0x05
	repTTLExpired          = 0x06
	repCommandNotSupported = 0x07
	repAddressNotSupported = 0x08
)

// parseResult is returned by incremental parsers.
//
// SOCKS runs over a TCP byte stream: one read(2) may return half of a
// message or several messages glued together. Parsers therefore never
// assume message boundaries and report "need more bytes" instead.
type parseResult int

const (
	parseNeedMore parseResult = iota // wait for the next POLLIN
	parseOK                          // message complete, n bytes consumed
	parseBad                         // protocol violation, close silently
	parseReply                       // valid framing, but answer with an error REP
)

// greeting:
//
//	+-----+----------+----------+
//	| VER | NMETHODS | METHODS  |
//	+-----+----------+----------+
//	|  1  |    1     | 1 to 255 |
//	+-----+----------+----------+
func parseGreeting(b []byte) (res parseResult, n int, method byte) {
	if len(b) < 2 {
		return parseNeedMore, 0, 0
	}
	if b[0] != socksVersion {
		return parseBad, 0, 0
	}
	n = 2 + int(b[1])
	if len(b) < n {
		return parseNeedMore, 0, 0
	}
	if slices.Contains(b[2:n], methodNoAuth) {
		return parseOK, n, methodNoAuth
	}
	return parseOK, n, methodNoAcceptable
}

// request is a decoded CONNECT request.
type request struct {
	ip     netip.Addr // set for ATYP=0x01 or a domain that is an IPv4 literal
	domain string     // set for ATYP=0x03
	port   uint16
}

// request:
//
//	+-----+-----+-------+------+----------+----------+
//	| VER | CMD |  RSV  | ATYP | DST.ADDR | DST.PORT |
//	+-----+-----+-------+------+----------+----------+
//	|  1  |  1  | X'00' |  1   | Variable |    2     |
//	+-----+-----+-------+------+----------+----------+
func parseRequest(b []byte) (res parseResult, n int, req request, rep byte) {
	if len(b) < 4 {
		return parseNeedMore, 0, req, 0
	}
	if b[0] != socksVersion || b[2] != 0x00 {
		return parseBad, 0, req, 0
	}
	if b[1] != cmdConnect {
		return parseReply, 0, req, repCommandNotSupported
	}

	switch b[3] {
	case atypIPv4:
		n = 4 + 4 + 2
		if len(b) < n {
			return parseNeedMore, 0, req, 0
		}
		req.ip = netip.AddrFrom4([4]byte(b[4:8]))
		req.port = binary.BigEndian.Uint16(b[8:10])

	case atypDomain:
		if len(b) < 5 {
			return parseNeedMore, 0, req, 0
		}
		l := int(b[4])
		n = 5 + l + 2
		if len(b) < n {
			return parseNeedMore, 0, req, 0
		}
		if l == 0 {
			return parseReply, 0, req, repHostUnreachable
		}
		name := string(b[5 : 5+l])
		req.port = binary.BigEndian.Uint16(b[5+l : n])
		// Some clients put an IP literal into a domain field.
		if ip, err := netip.ParseAddr(name); err == nil {
			if !ip.Is4() {
				return parseReply, 0, req, repAddressNotSupported
			}
			req.ip = ip
		} else {
			req.domain = name
		}

	default: // IPv6 and unknown types are out of scope
		return parseReply, 0, req, repAddressNotSupported
	}

	return parseOK, n, req, 0
}

// encodeReply builds a reply with an IPv4 BND.ADDR:
//
//	+-----+-----+-------+------+----------+----------+
//	| VER | REP |  RSV  | ATYP | BND.ADDR | BND.PORT |
//	+-----+-----+-------+------+----------+----------+
//	|  1  |  1  | X'00' | 0x01 |    4     |    2     |
//	+-----+-----+-------+------+----------+----------+
func encodeReply(rep byte, bnd netip.AddrPort) []byte {
	out := make([]byte, 10)
	out[0], out[1], out[2], out[3] = socksVersion, rep, 0x00, atypIPv4
	if bnd.Addr().Is4() {
		a := bnd.Addr().As4()
		copy(out[4:8], a[:])
		binary.BigEndian.PutUint16(out[8:10], bnd.Port())
	}
	return out
}

func repName(rep byte) string {
	switch rep {
	case repSucceeded:
		return "succeeded"
	case repGeneralFailure:
		return "general failure"
	case repNotAllowed:
		return "not allowed"
	case repNetworkUnreachable:
		return "network unreachable"
	case repHostUnreachable:
		return "host unreachable"
	case repConnectionRefused:
		return "connection refused"
	case repTTLExpired:
		return "TTL expired"
	case repCommandNotSupported:
		return "command not supported"
	case repAddressNotSupported:
		return "address type not supported"
	}
	return "unknown"
}
