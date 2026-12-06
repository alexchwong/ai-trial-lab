package main

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func policy(lookup map[string]string) *Policy {
	return &Policy{Public: map[string]bool{"api.example.com:443": true, "dl.example.com:80": true, "rebind.example.com:443": true},
		Internal: map[string]bool{"llama:8080": true},
		Lookup: func(_ context.Context, h string) ([]netip.Addr, error) {
			a, ok := lookup[h]
			if !ok {
				return nil, fmt.Errorf("nx")
			}
			return []netip.Addr{netip.MustParseAddr(a)}, nil
		}}
}

func TestEgressPolicy(t *testing.T) {
	p := policy(map[string]string{"api.example.com": "93.184.216.34", "rebind.example.com": "169.254.169.254", "llama": "172.20.0.5", "evil.example.com": "93.184.216.35"})
	ctx := context.Background()
	if _, err := p.Resolve(ctx, "api.example.com:443"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Resolve(ctx, "llama:8080"); err != nil {
		t.Fatal("internal endpoint grant refused:", err)
	}
	for _, d := range []string{"evil.example.com:443", "api.example.com:22", "rebind.example.com:443", "93.184.216.34:443", "llama:9000"} {
		if _, err := p.Resolve(ctx, d); err == nil {
			t.Errorf("%s allowed", d)
		}
	}
}

func TestEgressProxyRefusesConnectOutsideAllowlist(t *testing.T) {
	p := policy(map[string]string{})
	srv := httptest.NewServer(p)
	defer srv.Close()
	c, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "CONNECT evil.example.com:443 HTTP/1.1\r\nHost: evil.example.com:443\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestPublicAddr(t *testing.T) {
	for _, a := range []string{"127.0.0.1", "10.1.1.1", "172.17.0.1", "192.168.1.1", "169.254.169.254", "::1", "fd00::1", "100.64.0.1", "::ffff:127.0.0.1"} {
		if PublicAddr(netip.MustParseAddr(a)) {
			t.Errorf("%s public", a)
		}
	}
	if !PublicAddr(netip.MustParseAddr("1.1.1.1")) {
		t.Fatal("public refused")
	}
}
