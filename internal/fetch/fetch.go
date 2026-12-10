// Package fetch is ATL's public HTTPS fetch path (spec v1.3 §8). It fetches
// official pages for the installer's research: HTTPS only, no URL
// credentials, 15-second timeout, 1 MiB decoded limit, text and HTML only,
// and every redirect and connection destination revalidated against local,
// private and control-plane addresses. Retrieved text is research input and
// grants no execution permissions.
package fetch

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Limits.
const (
	Timeout  = 15 * time.Second
	MaxBytes = 1 << 20
	MaxText  = 64 << 10 // bounded plain text handed to the installer session
)

// Result is one retrieved page.
type Result struct {
	RequestedURL string `json:"requested_url"`
	CanonicalURL string `json:"canonical_url"`
	Status       int    `json:"status"`
	ContentType  string `json:"content_type"`
	RetrievedAt  string `json:"retrieved_at"`
	Bytes        int64  `json:"bytes"`
	Text         string `json:"text"`
	Truncated    bool   `json:"truncated"`
}

// Fetcher performs public fetches.
type Fetcher struct {
	// AllowAddr overrides the destination policy (tests only).
	AllowAddr func(netip.Addr) bool
	// RootCAs/Resolver are overridable for tests.
	TLS    *tls.Config
	Lookup func(ctx context.Context, host string) ([]netip.Addr, error)
}

// ErrDestination marks a refused destination.
var ErrDestination = errors.New("destination refused")

// PublicAddr reports whether an address is a public unicast destination.
// Loopback, private, link-local (including cloud metadata), CGNAT,
// unspecified, multicast, documentation and IPv4-mapped forms are refused.
func PublicAddr(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() ||
		a.IsMulticast() || a.IsUnspecified() || a.IsInterfaceLocalMulticast() {
		return false
	}
	for _, p := range blocked {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

var blocked = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "255.255.255.255/32", "64:ff9b::/96", "100::/64",
		"2001:db8::/32", "fc00::/7", "fec0::/10", "2002::/16"} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// CheckURL validates a URL before any connection.
func CheckURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "https" {
		return nil, fmt.Errorf("%w: only https is fetched", ErrDestination)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: URLs with credentials are refused", ErrDestination)
	}
	h := strings.ToLower(u.Hostname())
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") ||
		strings.HasSuffix(h, ".internal") || h == "host.docker.internal" || !strings.Contains(h, ".") {
		if _, err := netip.ParseAddr(h); err != nil {
			return nil, fmt.Errorf("%w: %s is not a public host", ErrDestination, h)
		}
	}
	if a, err := netip.ParseAddr(h); err == nil && !PublicAddr(a) {
		return nil, fmt.Errorf("%w: %s is not a public address", ErrDestination, h)
	}
	return u, nil
}

func (f *Fetcher) allow(a netip.Addr) bool {
	if f.AllowAddr != nil {
		return f.AllowAddr(a)
	}
	return PublicAddr(a)
}

// dial resolves host, refuses any non-public address and connects to a
// validated IP (so DNS rebinding cannot swap the destination afterwards).
func (f *Fetcher) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	lookup := f.Lookup
	if lookup == nil {
		lookup = func(ctx context.Context, h string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", h)
		}
	}
	ips, err := lookup(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("%w: %s did not resolve", ErrDestination, host)
	}
	for _, ip := range ips {
		if !f.allow(ip) {
			return nil, fmt.Errorf("%w: %s resolves to non-public %s", ErrDestination, host, ip)
		}
	}
	var d net.Dialer
	return d.DialContext(ctx, network, net.JoinHostPort(ips[0].Unmap().String(), port))
}

// PublicClient restricts the original request and all redirects to the
// supplied HTTPS origins and dials an independently checked public address.
func (f *Fetcher) PublicClient(origins ...string) *http.Client {
	check := func(req *http.Request) error {
		u, err := CheckURL(req.URL.String())
		if err != nil {
			return err
		}
		for _, origin := range origins {
			if u.Scheme+"://"+u.Host == origin {
				return nil
			}
		}
		return fmt.Errorf("%w: origin %s://%s was not approved", ErrDestination, u.Scheme, u.Host)
	}
	var tlsConfig *tls.Config
	if f.TLS != nil {
		tlsConfig = f.TLS.Clone()
	}
	transport := &http.Transport{
		DialContext: f.dial, TLSClientConfig: tlsConfig, ForceAttemptHTTP2: true,
		TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: Timeout, DisableKeepAlives: true,
	}
	return &http.Client{Transport: publicRoundTripper{transport: transport, check: check}, Timeout: Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			req.Header.Del("Authorization")
			return check(req)
		},
	}
}

type publicRoundTripper struct {
	transport *http.Transport
	check     func(*http.Request) error
}

func (p publicRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := p.check(req); err != nil {
		return nil, err
	}
	return p.transport.RoundTrip(req)
}

// Fetch retrieves one official page.
func (f *Fetcher) Fetch(ctx context.Context, raw string) (*Result, error) {
	u, err := CheckURL(raw)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	// Each transport gets its own TLS config: net/http mutates it (ALPN), and
	// concurrent operations fetch at the same time.
	var tc *tls.Config
	if f.TLS != nil {
		tc = f.TLS.Clone()
	}
	tr := &http.Transport{Proxy: nil, DialContext: f.dial, TLSClientConfig: tc, ForceAttemptHTTP2: true,
		TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: Timeout, DisableKeepAlives: true}
	client := &http.Client{Transport: tr, Timeout: Timeout, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		_, err := CheckURL(req.URL.String())
		return err
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "AI-Trial-Lab/0.1 (+research fetch)")
	req.Header.Set("Accept", "text/html, text/plain;q=0.9, text/markdown;q=0.9")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if !(strings.HasPrefix(ct, "text/") || ct == "application/xhtml+xml") {
		return nil, fmt.Errorf("unsupported content type %q; supply another official URL", ct)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > MaxBytes {
		return nil, fmt.Errorf("page exceeds the %d-byte limit; supply another official URL", MaxBytes)
	}
	res := &Result{RequestedURL: raw, CanonicalURL: resp.Request.URL.String(), Status: resp.StatusCode, ContentType: ct,
		RetrievedAt: time.Now().UTC().Format(time.RFC3339), Bytes: int64(len(body))}
	text := string(body)
	if ct == "text/html" || ct == "application/xhtml+xml" {
		text = HTMLText(text)
	}
	if len(text) > MaxText {
		text, res.Truncated = text[:MaxText], true
	}
	res.Text = text
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return res, fmt.Errorf("official page returned HTTP %d", resp.StatusCode)
	}
	return res, nil
}

var (
	dropRe  = regexp.MustCompile(`(?is)<(script|style|noscript|svg|template)[^>]*>.*?</(script|style|noscript|svg|template)>`)
	blockRe = regexp.MustCompile(`(?i)</?(p|div|br|li|h[1-6]|tr|pre|section|article|header|footer|table)[^>]*>`)
	tagRe   = regexp.MustCompile(`(?s)<[^>]*>`)
	wsRe    = regexp.MustCompile(`[ \t\r\f\v]+`)
	nlRe    = regexp.MustCompile(`\n\s*\n+`)
)

// HTMLText reduces HTML to bounded plain text.
func HTMLText(s string) string {
	s = dropRe.ReplaceAllString(s, " ")
	s = blockRe.ReplaceAllString(s, "\n")
	s = tagRe.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	s = wsRe.ReplaceAllString(s, " ")
	s = nlRe.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

// Redirect is a redirect the broker fetch policy stopped at.
type Redirect struct {
	Status int    `json:"status"`
	From   string `json:"from"`
	To     string `json:"to"` // canonical, validated destination
}

// FetchOnce is the Web Research broker's fetch policy (amendment §5): one
// anonymous HTTPS GET with fixed headers, no cookies, no redirects followed.
// A redirect returns its validated canonical destination for fresh owner
// approval; it is started later as a fresh request.
func (f *Fetcher) FetchOnce(ctx context.Context, raw string) (*Result, *Redirect, error) {
	u, err := CheckURL(raw)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	var tc *tls.Config
	if f.TLS != nil {
		tc = f.TLS.Clone()
	}
	tr := &http.Transport{Proxy: nil, DialContext: f.dial, TLSClientConfig: tc, ForceAttemptHTTP2: true,
		TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: Timeout, DisableKeepAlives: true}
	client := &http.Client{Transport: tr, Timeout: Timeout, Jar: nil,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header = http.Header{}
	req.Header.Set("User-Agent", "AI-Trial-Lab/0.1 (+web research)")
	req.Header.Set("Accept", "text/html, text/plain;q=0.9, text/markdown;q=0.9")
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		loc := resp.Header.Get("Location")
		if loc == "" {
			return nil, nil, fmt.Errorf("HTTP %d without a destination", resp.StatusCode)
		}
		next, err := u.Parse(loc)
		if err != nil {
			return nil, nil, fmt.Errorf("unusable redirect destination: %v", err)
		}
		next.Fragment = ""
		if _, err := CheckURL(next.String()); err != nil {
			return nil, nil, err
		}
		return nil, &Redirect{Status: resp.StatusCode, From: u.String(), To: next.String()}, nil
	}
	ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if !(strings.HasPrefix(ct, "text/") || ct == "application/xhtml+xml") {
		return nil, nil, fmt.Errorf("unsupported content type %q", ct)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if len(body) > MaxBytes {
		return nil, nil, fmt.Errorf("page exceeds the %d-byte limit", MaxBytes)
	}
	res := &Result{RequestedURL: raw, CanonicalURL: u.String(), Status: resp.StatusCode, ContentType: ct,
		RetrievedAt: time.Now().UTC().Format(time.RFC3339), Bytes: int64(len(body)), Text: string(body)}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return res, nil, fmt.Errorf("the page returned HTTP %d", resp.StatusCode)
	}
	return res, nil, nil
}

var headingRe = regexp.MustCompile(`(?is)<h([1-6])[^>]*>(.*?)</h[1-6]\s*>`)

// Headings extracts up to max headings from HTML as inert plain text.
func Headings(html string, max int) []string {
	html = dropRe.ReplaceAllString(html, " ")
	var out []string
	for _, m := range headingRe.FindAllStringSubmatch(html, -1) {
		t := strings.TrimSpace(wsRe.ReplaceAllString(HTMLText(m[2]), " "))
		if t == "" {
			continue
		}
		out = append(out, "h"+m[1]+" "+t)
		if len(out) >= max {
			break
		}
	}
	return out
}
