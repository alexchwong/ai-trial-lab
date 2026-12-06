package fetch

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func server(t *testing.T, h http.HandlerFunc) (*Fetcher, string) {
	s := httptest.NewTLSServer(h)
	t.Cleanup(s.Close)
	pool := x509.NewCertPool()
	pool.AddCert(s.Certificate())
	port := s.URL[strings.LastIndex(s.URL, ":"):]
	f := &Fetcher{TLS: &tls.Config{RootCAs: pool, ServerName: "example.com"},
		Lookup: func(_ context.Context, h string) ([]netip.Addr, error) {
			if h == "private.example.com" {
				return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		},
		AllowAddr: func(a netip.Addr) bool { return a.IsLoopback() || PublicAddr(a) }}
	return f, "https://example.com" + port
}

func TestFetchHTMLAndLimits(t *testing.T) {
	f, base := server(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/doc":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write([]byte("<html><script>evil()</script><h1>Install</h1><p>docker pull x</p></html>"))
		case "/big":
			w.Header().Set("Content-Type", "text/plain")
			w.Write([]byte(strings.Repeat("a", MaxBytes+10)))
		case "/bin":
			w.Header().Set("Content-Type", "application/octet-stream")
		case "/redir-private":
			http.Redirect(w, r, "https://private.example.com/x", http.StatusFound)
		case "/redir-http":
			http.Redirect(w, r, "http://example.com/x", http.StatusFound)
		}
	})
	res, err := f.Fetch(context.Background(), base+"/doc")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Text, "evil") || !strings.Contains(res.Text, "docker pull x") || res.CanonicalURL != base+"/doc" {
		t.Fatalf("%+v", res)
	}
	for path, want := range map[string]string{"/big": "limit", "/bin": "unsupported content type",
		"/redir-private": "non-public", "/redir-http": "only https"} {
		if _, err := f.Fetch(context.Background(), base+path); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q, got %v", path, want, err)
		}
	}
}

func TestCheckURLRefusals(t *testing.T) {
	for _, u := range []string{"http://example.com", "https://user:pw@example.com", "https://localhost/x", "https://127.0.0.1/",
		"https://169.254.169.254/latest", "https://[::1]/", "https://10.1.2.3/", "https://host.docker.internal/", "https://intranet/"} {
		if _, err := CheckURL(u); err == nil {
			t.Errorf("%s accepted", u)
		}
	}
	if _, err := CheckURL("https://github.com/x/y"); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"100.64.1.1", "::ffff:10.0.0.1", "fd00::1", "0.0.0.0"} {
		if PublicAddr(netip.MustParseAddr(a)) {
			t.Errorf("%s treated as public", a)
		}
	}
}
