// Package config parses command-line arguments and environment overrides.
//
// Everything here runs once at startup, before the event loop starts,
// so ordinary blocking file I/O (reading /etc/resolv.conf) is allowed.
package config

import (
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
)

const (
	resolvConfPath = "/etc/resolv.conf"
	defaultDNSPort = 53
	defaultListen  = "127.0.0.1"
)

// Config is the fully validated startup configuration.
type Config struct {
	// Listen is the IPv4 address the proxy binds to (127.0.0.1 by default).
	Listen netip.Addr
	// Port is the TCP port for incoming SOCKS5 clients.
	Port uint16
	// DNS is the recursive resolver used for ATYP=0x03 requests.
	DNS netip.AddrPort
	// DNSFromSystem is true when DNS was taken from /etc/resolv.conf.
	DNSFromSystem bool
	// Verbose enables per-connection logging to stderr.
	Verbose bool
}

// Usage is printed on argument errors.
const Usage = "usage: socks5 PORT [DNS_IPv4:PORT]\n" +
	"  PORT            TCP port for SOCKS5 clients (1-65535)\n" +
	"  DNS_IPv4:PORT   recursive DNS resolver, e.g. 1.1.1.1:53\n" +
	"                  (default: first IPv4 nameserver from /etc/resolv.conf, port 53)\n" +
	"environment:\n" +
	"  SOCKS5_LISTEN=0.0.0.0   bind address (default 127.0.0.1)\n" +
	"  SOCKS5_VERBOSE=1        log every connection to stderr"

// Parse validates args (without the program name) and environment.
func Parse(args []string) (Config, error) {
	if len(args) < 1 || len(args) > 2 {
		return Config{}, fmt.Errorf("wrong number of arguments\n%s", Usage)
	}

	port, err := strconv.ParseUint(args[0], 10, 16)
	if err != nil || port == 0 {
		return Config{}, fmt.Errorf("invalid port %q: expected 1-65535", args[0])
	}

	cfg := Config{Port: uint16(port)}

	if len(args) == 2 {
		dns, err := netip.ParseAddrPort(args[1])
		if err != nil || !dns.Addr().Is4() || dns.Port() == 0 {
			return Config{}, fmt.Errorf(
				"invalid DNS resolver %q: expected IPv4:port, e.g. 1.1.1.1:53", args[1])
		}
		cfg.DNS = dns
	} else {
		dns, err := systemDNS(resolvConfPath)
		if err != nil {
			return Config{}, err
		}
		cfg.DNS = dns
		cfg.DNSFromSystem = true
	}

	listen := defaultListen
	if v := os.Getenv("SOCKS5_LISTEN"); v != "" {
		listen = v
	}
	addr, err := netip.ParseAddr(listen)
	if err != nil || !addr.Is4() {
		return Config{}, fmt.Errorf("invalid SOCKS5_LISTEN %q: expected IPv4 address", listen)
	}
	cfg.Listen = addr

	switch os.Getenv("SOCKS5_VERBOSE") {
	case "", "0", "false", "no":
	default:
		cfg.Verbose = true
	}

	return cfg, nil
}

// systemDNS returns the first IPv4 "nameserver" entry from resolv.conf.
func systemDNS(path string) (netip.AddrPort, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("read system DNS settings: %w", err)
	}

	for _, line := range strings.Split(string(data), "\n") {
		if i := strings.IndexAny(line, "#;"); i >= 0 {
			line = line[:i]
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		ip, err := netip.ParseAddr(fields[1])
		if err == nil && ip.Is4() {
			return netip.AddrPortFrom(ip, defaultDNSPort), nil
		}
	}

	return netip.AddrPort{}, fmt.Errorf(
		"no IPv4 nameserver in %s: pass the resolver as the second argument", path)
}
