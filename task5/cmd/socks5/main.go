// Command socks5 is a single-threaded non-blocking SOCKS5 proxy.
//
//	socks5 PORT [DNS_IPv4:PORT]
package main

import (
	"fmt"
	"net/netip"
	"os"
	"task5/internal/config"
	"task5/internal/proxy"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "socks5:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cfg, err := config.Parse(args)
	if err != nil {
		return err
	}

	opts := proxy.Options{
		Listen: netip.AddrPortFrom(cfg.Listen, cfg.Port),
		DNS:    cfg.DNS,
	}

	srv, err := proxy.New(opts)
	if err != nil {
		return err
	}

	source := "command line"
	if cfg.DNSFromSystem {
		source = "/etc/resolv.conf"
	}
	fmt.Printf("SOCKS5 proxy listening on %s\n", srv.Addr())
	fmt.Printf("DNS resolver: %s (from %s)\n", cfg.DNS, source)

	return srv.Serve()
}
