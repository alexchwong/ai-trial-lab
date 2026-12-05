// Command ailab-helper is a small static binary packaged as the local image
// "atl/helper". It provides ATL's network plane and typed calls:
//
//	egress     per-app allowlisting HTTP(S) proxy; every connection's resolved
//	           destination is revalidated (no private, loopback, link-local or
//	           metadata addresses unless an internal endpoint is granted)
//	forward    loopback publication forwarder (TCP)
//	http-call  one typed HTTP request from inside an app network (JSON result)
//	dial, resolve  network probes used by qualification
//	write-file engine bind-mount probe
//	fake-llm, fake-app  test doubles for the integration suite only
//
// It is built with CGO_ENABLED=0 and runs as an unprivileged user.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: atl-helper egress|forward|http-call|dial|resolve|write-file|fake-llm|fake-app ...")
		os.Exit(2)
	}
	var err error
	args := os.Args[2:]
	switch os.Args[1] {
	case "egress":
		err = egress(args)
	case "forward":
		err = forward(args)
	case "http-call":
		err = httpCall(args)
	case "dial":
		err = dial(args)
	case "resolve":
		err = resolve(args)
	case "write-file":
		if len(args) != 2 {
			err = errors.New("write-file PATH CONTENT")
		} else {
			err = os.WriteFile(args[0], []byte(args[1]+"\n"), 0o644)
		}
	case "proxy-probe":
		err = proxyProbe(args)
	case "fake-llm":
		err = fakeLLM(args)
	case "fake-app":
		err = fakeApp(args)
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "atl-helper:", err)
		os.Exit(1)
	}
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(s string) error { *m = append(*m, strings.ToLower(s)); return nil }

// ---------------- egress proxy ----------------

// Policy is the egress allowlist.
type Policy struct {
	Public   map[string]bool // host:port that must resolve to public addresses
	Internal map[string]bool // host:port of granted endpoints on attached networks
	Lookup   func(ctx context.Context, host string) ([]netip.Addr, error)
	Log      io.Writer
}

// PublicAddr reports whether an address is public unicast.
func PublicAddr(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsMulticast() || a.IsUnspecified() {
		return false
	}
	for _, p := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "198.18.0.0/15", "240.0.0.0/4", "64:ff9b::/96", "fc00::/7", "fec0::/10"} {
		if netip.MustParsePrefix(p).Contains(a) {
			return false
		}
	}
	return true
}

var errUnresolved = errors.New("unresolved")

func denyStatus(err error) int {
	if errors.Is(err, errUnresolved) {
		return http.StatusBadGateway
	}
	return http.StatusForbidden
}

// Resolve checks a destination against the policy and returns a validated
// address to dial. It is called for every connection.
func (p *Policy) Resolve(ctx context.Context, hostport string) (string, error) {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		return "", err
	}
	key := strings.ToLower(host) + ":" + port
	internal := p.Internal[key]
	if !p.Public[key] && !internal {
		return "", fmt.Errorf("destination %s is not approved", key)
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return "", fmt.Errorf("destination %s must be a name, not an address", key)
	}
	lookup := p.Lookup
	if lookup == nil {
		lookup = func(ctx context.Context, h string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", h)
		}
	}
	ips, err := lookup(ctx, host)
	if err != nil || len(ips) == 0 {
		return "", fmt.Errorf("%w: could not resolve %s", errUnresolved, host)
	}
	for _, ip := range ips {
		ip = ip.Unmap()
		if internal {
			if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsMulticast() {
				return "", fmt.Errorf("%s resolves to a refused address %s", host, ip)
			}
		} else if !PublicAddr(ip) {
			return "", fmt.Errorf("%s resolves to non-public %s", host, ip)
		}
	}
	return net.JoinHostPort(ips[0].Unmap().String(), port), nil
}

func (p *Policy) logf(format string, a ...any) {
	if p.Log != nil {
		fmt.Fprintf(p.Log, time.Now().UTC().Format(time.RFC3339)+" "+format+"\n", a...)
	}
}

// ServeHTTP handles CONNECT tunnels and absolute-form HTTP requests.
func (p *Policy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		addr, err := p.Resolve(r.Context(), r.Host)
		if err != nil {
			p.logf("deny CONNECT %s: %v", r.Host, err)
			http.Error(w, "egress denied: "+err.Error(), denyStatus(err))
			return
		}
		up, err := net.DialTimeout("tcp", addr, 15*time.Second)
		if err != nil {
			http.Error(w, "upstream unreachable", http.StatusBadGateway)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			up.Close()
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		c, buf, err := hj.Hijack()
		if err != nil {
			up.Close()
			return
		}
		p.logf("allow CONNECT %s", r.Host)
		_, _ = c.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
		splice(c, buf, up)
		return
	}
	if r.URL.Scheme != "http" || r.URL.Host == "" {
		http.Error(w, "egress proxy: absolute http URL or CONNECT required", http.StatusBadRequest)
		return
	}
	hostport := r.URL.Host
	if !strings.Contains(hostport, ":") {
		hostport += ":80"
	}
	addr, err := p.Resolve(r.Context(), hostport)
	if err != nil {
		p.logf("deny %s %s: %v", r.Method, hostport, err)
		http.Error(w, "egress denied: "+err.Error(), denyStatus(err))
		return
	}
	tr := &http.Transport{Proxy: nil, DialContext: func(ctx context.Context, n, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, n, addr)
	}}
	out := r.Clone(r.Context())
	out.RequestURI = ""
	for _, h := range []string{"Proxy-Authorization", "Proxy-Connection", "Connection"} {
		out.Header.Del(h)
	}
	resp, err := tr.RoundTrip(out)
	if err != nil {
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func splice(c net.Conn, buf *bufio.ReadWriter, up net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if n := buf.Reader.Buffered(); n > 0 {
			b, _ := buf.Reader.Peek(n)
			_, _ = up.Write(b)
		}
		_, _ = io.Copy(up, c)
		if t, ok := up.(*net.TCPConn); ok {
			_ = t.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(c, up)
		if t, ok := c.(*net.TCPConn); ok {
			_ = t.CloseWrite()
		}
	}()
	wg.Wait()
	c.Close()
	up.Close()
}

func egress(args []string) error {
	fs := flag.NewFlagSet("egress", flag.ExitOnError)
	listen := fs.String("listen", ":3128", "")
	var allow, internal multi
	fs.Var(&allow, "allow", "host:port")
	fs.Var(&internal, "allow-internal", "host:port")
	_ = fs.Parse(args)
	p := &Policy{Public: map[string]bool{}, Internal: map[string]bool{}, Log: os.Stdout}
	for _, a := range allow {
		p.Public[a] = true
	}
	for _, a := range internal {
		p.Internal[a] = true
	}
	srv := &http.Server{Addr: *listen, Handler: p, ReadHeaderTimeout: 15 * time.Second}
	return srv.ListenAndServe()
}

// ---------------- forward ----------------

func forward(args []string) error {
	fs := flag.NewFlagSet("forward", flag.ExitOnError)
	listen := fs.String("listen", ":8080", "")
	to := fs.String("to", "", "service:port on the app network")
	_ = fs.Parse(args)
	if *to == "" {
		return errors.New("--to is required")
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go func() {
			up, err := net.DialTimeout("tcp", *to, 10*time.Second)
			if err != nil {
				c.Close()
				return
			}
			go func() { _, _ = io.Copy(up, c); up.Close() }()
			_, _ = io.Copy(c, up)
			c.Close()
		}()
	}
}

// ---------------- http-call ----------------

func httpCall(args []string) error {
	fs := flag.NewFlagSet("http-call", flag.ExitOnError)
	u := fs.String("url", "", "")
	method := fs.String("method", "GET", "")
	body := fs.String("body", "", "")
	ct := fs.String("content-type", "", "")
	timeout := fs.Int("timeout", 30, "seconds")
	_ = fs.Parse(args)
	out := map[string]any{}
	defer func() { _ = json.NewEncoder(os.Stdout).Encode(out) }()
	var rd io.Reader
	if *body != "" {
		rd = strings.NewReader(*body)
	}
	req, err := http.NewRequest(*method, *u, rd)
	if err != nil {
		out["error"] = err.Error()
		return nil
	}
	if *ct != "" {
		req.Header.Set("Content-Type", *ct)
	}
	hc := &http.Client{Timeout: time.Duration(*timeout) * time.Second, Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := hc.Do(req)
	if err != nil {
		out["error"] = err.Error()
		return nil
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	out["status"] = resp.StatusCode
	if len(b) > 1<<20 {
		b, out["truncated"] = b[:1<<20], true
	}
	out["body"] = string(b)
	return nil
}

// ---------------- probes ----------------

func dial(args []string) error {
	fs := flag.NewFlagSet("dial", flag.ExitOnError)
	t := fs.Int("timeout", 5, "")
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		return errors.New("dial HOST:PORT")
	}
	c, err := net.DialTimeout("tcp", fs.Arg(0), time.Duration(*t)*time.Second)
	if err != nil {
		return err
	}
	c.Close()
	fmt.Println("connected")
	return nil
}

func resolve(args []string) error {
	if len(args) != 1 {
		return errors.New("resolve NAME")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupHost(ctx, args[0])
	if err != nil {
		return err
	}
	fmt.Println(strings.Join(addrs, " "))
	return nil
}

// proxyProbe sends one CONNECT through a proxy and prints the status code
// (qualification and integration tests).
func proxyProbe(args []string) error {
	fs := flag.NewFlagSet("proxy-probe", flag.ExitOnError)
	proxy := fs.String("proxy", "atl-egress:3128", "")
	target := fs.String("target", "", "host:port")
	_ = fs.Parse(args)
	c, err := net.DialTimeout("tcp", *proxy, 5*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", *target, *target)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return err
	}
	fmt.Println(resp.StatusCode)
	return nil
}

// ---------------- test doubles ----------------

// fakeLLM answers OpenAI-compatible chat completions with a fixed reply and
// logs a llama.cpp-style offload line. Integration tests only.
func fakeLLM(args []string) error {
	fs := flag.NewFlagSet("fake-llm", flag.ExitOnError)
	listen := fs.String("listen", ":8080", "")
	_ = fs.Parse(args)
	fmt.Println("build: 0 (test-double)")
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"status":"ok"}`) })
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"model": "test-double", "choices": []map[string]any{{"message": map[string]string{"role": "assistant",
			"content": "fixture reply <script>alert(1)</script><img src=https://example.com/x.png>"}}}, "usage": map[string]int{"completion_tokens": 4}})
	})
	return http.ListenAndServe(*listen, mux)
}

// fakeApp is a tiny echo service (integration tests only).
func fakeApp(args []string) error {
	fs := flag.NewFlagSet("fake-app", flag.ExitOnError)
	listen := fs.String("listen", ":8080", "")
	_ = fs.Parse(args)
	return http.ListenAndServe(*listen, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h, _ := os.Hostname()
		fmt.Fprintf(w, "Hostname: %s\nPath: %s\n", h, r.URL.Path)
	}))
}
