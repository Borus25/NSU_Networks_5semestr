package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseExplicitDNS(t *testing.T) {
	cfg, err := Parse([]string{"1080", "1.1.1.1:53"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != 1080 || cfg.DNS.String() != "1.1.1.1:53" || cfg.DNSFromSystem {
		t.Fatalf("unexpected config %+v", cfg)
	}
	if cfg.Listen.String() != "127.0.0.1" {
		t.Fatalf("listen %s", cfg.Listen)
	}
}

func TestParseErrors(t *testing.T) {
	for _, args := range [][]string{
		{},
		{"abc"},
		{"0"},
		{"70000"},
		{"1080", "1.1.1.1"},
		{"1080", "[::1]:53"},
		{"1080", "1.1.1.1:0"},
		{"1080", "1.1.1.1:53", "extra"},
	} {
		if _, err := Parse(args); err == nil {
			t.Errorf("Parse(%q) succeeded, want error", args)
		}
	}
}

func TestSystemDNS(t *testing.T) {
	path := filepath.Join(t.TempDir(), "resolv.conf")
	os.WriteFile(path, []byte(
		"# comment\nsearch lan\nnameserver fe80::1\nnameserver 10.0.0.53 # local\nnameserver 8.8.8.8\n"), 0o644)
	got, err := systemDNS(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != "10.0.0.53:53" {
		t.Fatalf("got %s, want first IPv4 nameserver", got)
	}
}

func TestSystemDNSMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "resolv.conf")
	os.WriteFile(path, []byte("nameserver ::1\n"), 0o644)
	if _, err := systemDNS(path); err == nil {
		t.Fatal("want error for IPv6-only resolv.conf")
	}
}
