package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"time"
)

// relay is a private local link (amendment §3): a one-way, fixed-target TCP
// relay from one named consumer to one provider endpoint. It listens only on
// its address inside the consumer network's subnet, accepts connections only
// from the consumer's own address, and dials only the fixed provider name,
// which must resolve inside the provider network's subnet. It is never a
// general-purpose proxy: there is no destination in the request.

// LinkPolicy is the relay's fixed policy.
type LinkPolicy struct {
	ListenCIDRs []netip.Prefix // consumer network subnets (IPv4 and IPv6)
	Peer        string         // consumer's unique alias
	To          string         // provider unique alias
	Port        int
	ToCIDRs     []netip.Prefix // provider network subnets
	Lookup      func(ctx context.Context, host string) ([]netip.Addr, error)
	Addrs       func() ([]netip.Addr, error) // local interface addresses
}

func inAny(a netip.Addr, ps []netip.Prefix) bool {
	a = a.Unmap()
	for _, p := range ps {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

func (p *LinkPolicy) lookup(ctx context.Context, h string) ([]netip.Addr, error) {
	if p.Lookup != nil {
		return p.Lookup(ctx, h)
	}
	return net.DefaultResolver.LookupNetIP(ctx, "ip", h)
}

// ListenAddrs returns the local addresses inside the consumer subnets.
func (p *LinkPolicy) ListenAddrs() ([]netip.Addr, error) {
	addrs := p.Addrs
	if addrs == nil {
		addrs = interfaceAddrs
	}
	all, err := addrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, a := range all {
		if inAny(a, p.ListenCIDRs) && !inAny(a, p.ToCIDRs) {
			out = append(out, a.Unmap())
		}
	}
	return out, nil
}

func interfaceAddrs() ([]netip.Addr, error) {
	as, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, a := range as {
		if pn, ok := a.(*net.IPNet); ok {
			if ip, ok := netip.AddrFromSlice(pn.IP); ok {
				out = append(out, ip.Unmap())
			}
		}
	}
	return out, nil
}

// PeerAllowed reports whether a connection comes from the named consumer.
func (p *LinkPolicy) PeerAllowed(ctx context.Context, remote netip.Addr) bool {
	remote = remote.Unmap()
	if !inAny(remote, p.ListenCIDRs) {
		return false
	}
	ips, err := p.lookup(ctx, p.Peer)
	if err != nil {
		return false
	}
	for _, ip := range ips {
		if ip.Unmap() == remote {
			return true
		}
	}
	return false
}

// Target resolves the fixed provider name and checks it stays inside the
// provider network.
func (p *LinkPolicy) Target(ctx context.Context) (string, error) {
	ips, err := p.lookup(ctx, p.To)
	if err != nil || len(ips) == 0 {
		return "", fmt.Errorf("provider %s did not resolve", p.To)
	}
	for _, ip := range ips {
		if inAny(ip, p.ToCIDRs) {
			return net.JoinHostPort(ip.Unmap().String(), strconv.Itoa(p.Port)), nil
		}
	}
	return "", fmt.Errorf("provider %s resolves outside the provider network", p.To)
}

func relay(args []string) error {
	fs := flag.NewFlagSet("relay", flag.ExitOnError)
	var listen, toNet multi
	fs.Var(&listen, "listen-cidr", "consumer network subnet")
	fs.Var(&toNet, "to-cidr", "provider network subnet")
	peer := fs.String("peer", "", "consumer unique alias")
	to := fs.String("to", "", "provider unique alias")
	observeSearch := fs.Bool("observe-search", false, "log successful search connections without request data")
	port := fs.Int("port", 0, "provider port (also the listen port)")
	_ = fs.Parse(args)
	if len(listen) == 0 || len(toNet) == 0 || *peer == "" || *to == "" || *port <= 0 || *port > 65535 {
		return errors.New("relay needs --listen-cidr, --to-cidr, --peer, --to and --port")
	}
	p := &LinkPolicy{Peer: *peer, To: *to, Port: *port}
	for _, c := range listen {
		pf, err := netip.ParsePrefix(c)
		if err != nil {
			return err
		}
		p.ListenCIDRs = append(p.ListenCIDRs, pf)
	}
	for _, c := range toNet {
		pf, err := netip.ParsePrefix(c)
		if err != nil {
			return err
		}
		p.ToCIDRs = append(p.ToCIDRs, pf)
	}
	var addrs []netip.Addr
	for i := 0; i < 50; i++ {
		var err error
		if addrs, err = p.ListenAddrs(); err == nil && len(addrs) > 0 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if len(addrs) == 0 {
		return errors.New("no address inside the consumer network")
	}
	errc := make(chan error, len(addrs))
	for _, a := range addrs {
		ln, err := net.Listen("tcp", net.JoinHostPort(a.String(), strconv.Itoa(*port)))
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stdout, "relay listening on %s → %s:%d\n", ln.Addr(), *to, *port)
		go func() { errc <- serveRelay(ln, p, *observeSearch) }()
	}
	return <-errc
}

func serveRelay(ln net.Listener, p *LinkPolicy, observeSearch bool) error {
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer c.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			ra, _ := netip.ParseAddrPort(c.RemoteAddr().String())
			if !p.PeerAllowed(ctx, ra.Addr()) {
				fmt.Fprintf(os.Stdout, "relay refused peer %s\n", ra.Addr())
				return
			}
			dst, err := p.Target(ctx)
			if err != nil {
				fmt.Fprintf(os.Stdout, "relay refused: %v\n", err)
				return
			}
			var d net.Dialer
			up, err := d.DialContext(ctx, "tcp", dst)
			if err != nil {
				return
			}
			defer up.Close()
			if observeSearch {
				fmt.Fprintln(os.Stdout, "search relay connected")
			}
			go func() { _, _ = io.Copy(up, c); _ = up.(*net.TCPConn).CloseWrite() }()
			_, _ = io.Copy(c, up)
		}()
	}
}
