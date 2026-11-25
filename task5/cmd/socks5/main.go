// Command socks5 is a single-threaded non-blocking SOCKS5 proxy.
//
//	socks5 PORT [DNS_IPv4:PORT]
package main

import (
	"fmt"
	"net/netip"
	"os"
	"time"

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
	if cfg.Verbose {
		lines := make(chan string, 256)
		defer close(lines)

		go func() {
			for line := range lines {
				_, _ = fmt.Fprintln(os.Stderr, line)
			}
		}()

		opts.Logf = func(format string, args ...any) {
			line := time.Now().Format("15:04:05.000") + " " +
				fmt.Sprintf(format, args...)

			select {
			case lines <- line:
			default:
				// Очередь полна: пропускаем отладочную запись.
			}
		}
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
	if !cfg.Verbose {
		fmt.Println("Set SOCKS5_VERBOSE=1 to log connections.")
	}

	return srv.Serve()
}
