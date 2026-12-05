package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

const tok = "0123456789abcdef0123456789abcdef0123456789abcdef"

func newRelay(t *testing.T) (*Relay, *httptest.Server, chan *http.Request) {
	got := make(chan *http.Request, 10)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r
		io.WriteString(w, "upstream "+r.URL.Path)
	}))
	t.Cleanup(up.Close)
	rl, err := NewRelay(tok, strings.TrimPrefix(up.URL, "http://"), "http://private.localhost:47900", "http://lab.localhost:47800", []string{"/"})
	if err != nil {
		t.Fatal(err)
	}
	return rl, up, got
}

func do(rl *Relay, method, path string, hdr map[string]string, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "private.localhost:47900"
	for k, v := range hdr {
		if k == "Host" {
			r.Host = v
			continue
		}
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	rl.ServeHTTP(w, r)
	return w
}

func TestRelayRequiresAuthAndHandsOverOnlyFromLab(t *testing.T) {
	rl, _, _ := newRelay(t)
	if w := do(rl, "GET", "/", nil, ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated request: %d", w.Code)
	}
	form := url.Values{"token": {tok}, "next": {"/chat"}}.Encode()
	ct := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	// From another app's origin: refused.
	h := map[string]string{"Content-Type": ct["Content-Type"], "Origin": "http://app-evil.localhost:40001"}
	if w := do(rl, "POST", "/ailab-auth", h, form); w.Code != http.StatusForbidden {
		t.Fatalf("hand-over from another origin: %d", w.Code)
	}
	h["Origin"] = "http://lab.localhost:47800"
	w := do(rl, "POST", "/ailab-auth", h, url.Values{"token": {"wrong"}}.Encode())
	if w.Code != http.StatusForbidden {
		t.Fatalf("wrong token: %d", w.Code)
	}
	w = do(rl, "POST", "/ailab-auth", h, form)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/chat" {
		t.Fatalf("hand-over failed: %d %s", w.Code, w.Header().Get("Location"))
	}
	c := w.Result().Cookies()[0]
	if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Domain != "" {
		t.Fatalf("cookie not host-only/HttpOnly/Lax: %+v", c)
	}
	// Open redirect refused.
	w = do(rl, "POST", "/ailab-auth", h, url.Values{"token": {tok}, "next": {"//evil.example"}}.Encode())
	if w.Header().Get("Location") != "/" {
		t.Fatal("open redirect")
	}
}

func TestRelayCrossOriginAndWebSocket(t *testing.T) {
	rl, _, got := newRelay(t)
	auth := "Bearer " + tok
	if w := do(rl, "GET", "/x", map[string]string{"Authorization": auth}, ""); w.Code != 200 {
		t.Fatalf("authorised request: %d %s", w.Code, w.Body)
	}
	r := <-got
	if r.Header.Get("Authorization") != "" {
		t.Fatal("relay forwarded its own credential upstream")
	}
	// Cookie for the relay is stripped, other cookies pass through.
	cookie := "ailab_private=" + rl.session + "; app=1"
	do(rl, "GET", "/y", map[string]string{"Cookie": cookie}, "")
	r = <-got
	if strings.Contains(r.Header.Get("Cookie"), "ailab_private") || !strings.Contains(r.Header.Get("Cookie"), "app=1") {
		t.Fatalf("cookie handling: %q", r.Header.Get("Cookie"))
	}
	for name, h := range map[string]map[string]string{
		"cross-origin fetch":        {"Authorization": auth, "Origin": "http://app-x.localhost:40001"},
		"cross-site fetch metadata": {"Authorization": auth, "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "cors"},
		"websocket without origin":  {"Cookie": cookie, "Upgrade": "websocket", "Connection": "Upgrade"},
		"websocket other origin":    {"Cookie": cookie, "Upgrade": "websocket", "Connection": "Upgrade", "Origin": "http://app-x.localhost:40001"},
		"wrong host":                {"Authorization": auth, "Host": "127.0.0.1:47900"},
	} {
		if w := do(rl, "GET", "/z", h, ""); w.Code < 400 {
			t.Errorf("%s allowed: %d", name, w.Code)
		}
	}
	// Top-level navigation from another site is allowed (e.g. opening the link).
	if w := do(rl, "GET", "/", map[string]string{"Cookie": cookie, "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate"}, ""); w.Code != 200 {
		t.Fatalf("navigation refused: %d", w.Code)
	}
}

func TestRelayPathAllowlistAndFixedUpstream(t *testing.T) {
	got := make(chan string, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got <- r.URL.String() }))
	defer up.Close()
	rl, _ := NewRelay(tok, strings.TrimPrefix(up.URL, "http://"), "http://private.localhost:47900", "", []string{"/v1/", "/ui/"})
	auth := map[string]string{"Authorization": "Bearer " + tok}
	if w := do(rl, "GET", "/admin", auth, ""); w.Code != http.StatusForbidden {
		t.Fatal("path outside allowlist proxied")
	}
	// An absolute-form request URL must still go to the fixed upstream.
	r := httptest.NewRequest("GET", "http://evil.example/v1/models", nil)
	r.Host = "private.localhost:47900"
	r.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	rl.ServeHTTP(w, r)
	if u := <-got; u != "/v1/models" {
		t.Fatalf("upstream saw %q", u)
	}
	if _, err := NewRelay("short", "x:1", "http://private.localhost:1", "", nil); err == nil {
		t.Fatal("short token accepted")
	}
}
