package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func linkPolicy() *LinkPolicy {
	return &LinkPolicy{ListenCIDRs: []netip.Prefix{netip.MustParsePrefix("172.30.0.0/16"), netip.MustParsePrefix("fd00:30::/64")},
		ToCIDRs: []netip.Prefix{netip.MustParsePrefix("172.31.0.0/16")}, Peer: "consumer-x", To: "provider-y", Port: 8080,
		Lookup: func(_ context.Context, h string) ([]netip.Addr, error) {
			switch h {
			case "consumer-x":
				return []netip.Addr{netip.MustParseAddr("172.30.0.5"), netip.MustParseAddr("fd00:30::5")}, nil
			case "provider-y":
				return []netip.Addr{netip.MustParseAddr("172.31.0.9")}, nil
			}
			return nil, errors.New("nx")
		},
		Addrs: func() ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("172.30.0.2"), netip.MustParseAddr("172.31.0.3")}, nil
		}}
}

func TestRelayBindsOnlyConsumerSide(t *testing.T) {
	a, err := linkPolicy().ListenAddrs()
	if err != nil || len(a) != 1 || a[0].String() != "172.30.0.2" {
		t.Fatalf("listen addrs %v %v", a, err)
	}
}

func TestRelayAcceptsOnlyTheConsumer(t *testing.T) {
	p := linkPolicy()
	ctx := context.Background()
	for addr, want := range map[string]bool{"172.30.0.5": true, "fd00:30::5": true, "172.30.0.6": false, "172.31.0.9": false, "10.0.0.1": false} {
		if got := p.PeerAllowed(ctx, netip.MustParseAddr(addr)); got != want {
			t.Fatalf("peer %s: %v", addr, got)
		}
	}
}

func TestRelayTargetStaysInProviderNetwork(t *testing.T) {
	p := linkPolicy()
	if d, err := p.Target(context.Background()); err != nil || d != "172.31.0.9:8080" {
		t.Fatalf("%s %v", d, err)
	}
	p.Lookup = func(_ context.Context, h string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	if _, err := p.Target(context.Background()); err == nil {
		t.Fatal("relay would dial outside the provider network")
	}
}

func TestGatewayFramesRequestsAndMatchesResponses(t *testing.T) {
	pr, pw := io.Pipe()
	g := &Gateway{out: pw, pending: map[int64]chan GatewayResponse{}, Timeout: 5 * time.Second}
	go func() {
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			var r GatewayRequest
			_ = json.Unmarshal(sc.Bytes(), &r)
			if r.Path != "/mcp" || r.Headers["Authorization"] != "Bearer cap" || r.Headers["Cookie"] != "" {
				t.Errorf("framed request %+v", r)
			}
			b, _ := json.Marshal(GatewayResponse{ID: r.ID, Status: 200, Headers: map[string]string{"Content-Type": "application/json"}, Body: "echo:" + r.Body})
			g.Deliver(b)
		}
	}()
	srv := httptest.NewServer(g)
	defer srv.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/mcp", strings.NewReader(`{"x":1}`))
	req.Header.Set("Authorization", "Bearer cap")
	req.Header.Set("Cookie", "secret=1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(b) != `echo:{"x":1}` {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	if r, _ := http.Get(srv.URL + "/other"); r.StatusCode != 404 {
		t.Fatal("non-MCP path relayed")
	}
}
