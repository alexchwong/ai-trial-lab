package lab

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/testutil"
)

type nopHost struct{}

func (nopHost) OpenFolder(string) error                                      { return nil }
func (nopHost) OpenURL(string) error                                         { return nil }
func (nopHost) Launch(string) error                                          { return nil }
func (nopHost) VerifySignature(string, string, string) (string, error)       { return "", nil }
func (nopHost) PackageInstall(context.Context, string, string) error         { return nil }
func (nopHost) PackageUninstall(context.Context, string, string) error       { return nil }
func (nopHost) PackageInstalled(context.Context, string, string) (bool, error) { return true, nil }

func newLab(t *testing.T) (*Lab, *testutil.FakeDocker) {
	t.Setenv("AILAB_HOME", t.TempDir())
	fd := testutil.NewFakeDocker()
	l, err := New(Options{Engine: fd, Host: nopHost{}, Port: 47811})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	return l, fd
}

type client struct {
	t      *testing.T
	h      http.Handler
	host   string
	origin string
	cookie *http.Cookie
	csrf   string
}

func (c *client) do(method, path, body string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = c.host
	if method != "GET" && c.origin != "" {
		r.Header.Set("Origin", c.origin)
	}
	if c.cookie != nil {
		r.AddCookie(c.cookie)
	}
	if c.csrf != "" {
		r.Header.Set("X-CSRF-Token", c.csrf)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	return w
}

func signIn(t *testing.T, l *Lab) *client {
	c := &client{t: t, h: l.Handler(), host: fmt.Sprintf("lab.localhost:%d", l.Port), origin: l.Origin()}
	u := l.BootstrapURL()
	w := c.do("GET", strings.TrimPrefix(u, l.Origin()), "")
	if w.Code != http.StatusSeeOther {
		t.Fatalf("bootstrap: %d", w.Code)
	}
	c.cookie = w.Result().Cookies()[0]
	if !c.cookie.HttpOnly || c.cookie.SameSite != http.SameSiteStrictMode || c.cookie.Domain != "" {
		t.Fatalf("session cookie flags: %+v", c.cookie)
	}
	if w2 := c.do("GET", strings.TrimPrefix(u, l.Origin()), ""); w2.Code != http.StatusForbidden {
		t.Fatal("bootstrap token reusable")
	}
	var s struct{ CSRF string }
	_ = json.Unmarshal(c.do("GET", "/api/v1/session", "").Body.Bytes(), &s)
	c.csrf = s.CSRF
	return c
}

func TestManagementAuth(t *testing.T) {
	l, _ := newLab(t)
	c := signIn(t, l)
	if w := c.do("GET", "/api/v1/status", ""); w.Code != 200 {
		t.Fatalf("status %d %s", w.Code, w.Body)
	}
	anon := &client{h: l.Handler(), host: c.host}
	if w := anon.do("GET", "/api/v1/apps", ""); w.Code != http.StatusUnauthorized {
		t.Fatal("anonymous API access")
	}
	if w := anon.do("GET", "/", ""); w.Code != http.StatusUnauthorized {
		t.Fatal("anonymous UI access")
	}
	bad := *c
	bad.host = fmt.Sprintf("127.0.0.1:%d", l.Port)
	if w := bad.do("GET", "/api/v1/apps", ""); w.Code != http.StatusMisdirectedRequest {
		t.Fatal("wrong Host accepted")
	}
	bad = *c
	bad.origin = fmt.Sprintf("http://app-x.localhost:%d", l.Port)
	if w := bad.do("POST", "/api/v1/plans", `{}`); w.Code != http.StatusForbidden {
		t.Fatal("other zone's origin accepted")
	}
	bad = *c
	bad.csrf = "nope"
	if w := bad.do("POST", "/api/v1/plans", `{}`); w.Code != http.StatusForbidden {
		t.Fatal("bad CSRF accepted")
	}
	if w := c.do("GET", "/api/v1/apps", "", "Sec-Fetch-Site", "cross-site", "Sec-Fetch-Mode", "cors"); w.Code != http.StatusForbidden {
		t.Fatal("cross-site fetch accepted")
	}
	w := c.do("GET", "/", "")
	if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Security-Policy"), "script-src 'self'") {
		t.Fatalf("UI/CSP: %d %q", w.Code, w.Header().Get("Content-Security-Policy"))
	}
}

func TestPlanApproveViaAPI(t *testing.T) {
	l, _ := newLab(t)
	c := signIn(t, l)
	w := c.do("POST", "/api/v1/plans", `{"recipe_id":"notebooklm","profile":"cloud","route":"google_account"}`)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var p struct{ ID string }
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	w = c.do("POST", "/api/v1/plans/"+p.ID+"/approve", `{"version":1,"idempotency_key":"k1"}`)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	l.X.Wait()
	w = c.do("GET", "/api/v1/apps", "")
	if !strings.Contains(w.Body.String(), `"state":"ready"`) || !strings.Contains(w.Body.String(), "notebooklm.google.com") {
		t.Fatal(w.Body.String())
	}
	w = c.do("POST", "/api/v1/plans", `{"recipe_id":"openclaw","profile":"cloud","route":"claude_plan"}`)
	if w.Code == 200 || !strings.Contains(w.Body.String(), "experimental") {
		t.Fatalf("experimental route planned without opt-in: %s", w.Body)
	}
	w = c.do("POST", "/api/v1/routes/claude_plan/enable", `{"enabled":true,"version":1}`)
	if w.Code == 200 {
		t.Fatal("experimental route enabled without acknowledgement")
	}
}

func TestAdapterScope(t *testing.T) {
	l, _ := newLab(t)
	h := l.adapterHandler()
	req := func(method, path, body, tok string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if tok != "" {
			r.Header.Set("Authorization", "Bearer "+tok)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := req("GET", "/adapter/v1/inventory", "", "wrong"); w.Code != http.StatusUnauthorized {
		t.Fatal("adapter without token")
	}
	w := req("POST", "/adapter/v1/plans", `{"recipe_id":"notebooklm","profile":"cloud","route":"google_account"}`, l.adapterTok)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Agents cannot approve") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var out struct {
		PlanID string `json:"plan_id"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	for _, p := range []string{"/adapter/v1/plans/" + out.PlanID + "/approve", "/api/v1/plans/" + out.PlanID + "/approve", "/adapter/v1/secrets", "/adapter/v1/grants"} {
		if w := req("POST", p, `{}`, l.adapterTok); w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
			t.Errorf("adapter exposes %s: %d", p, w.Code)
		}
	}
	r, _ := l.S.DB.QueryRow("SELECT requested_by, status FROM install_plan WHERE id=?", out.PlanID)
	if r.Str("requested_by") != "agent" || r.Str("status") != "proposed" {
		t.Fatal(r)
	}
}

func TestDiagnosticsExcludeSecretsAndPaths(t *testing.T) {
	l, _ := newLab(t)
	c := signIn(t, l)
	secret := "sk-or-v1-" + strings.Repeat("9", 40)
	_ = l.Secrets.Set("OPENROUTER__X", secret)
	l.S.Audit("owner", "x", "y", nil)
	_, _, _ = l.S.DB.Exec(`INSERT INTO operation(id,app_id,profile,kind,state,error,created_at,updated_at) VALUES('o','a','cloud','install','failed',?, 't','t')`,
		"failed reading "+filepath.Join(l.Paths.Private, "Inbox", "patient.pdf")+" with key "+secret)
	w := c.do("GET", "/api/v1/diagnostics", "")
	body := w.Body.String()
	if strings.Contains(body, secret) || strings.Contains(body, l.Paths.Private) || !strings.Contains(body, "<private>") {
		t.Fatal(body)
	}
}

func TestRunChecksWithFakeEngine(t *testing.T) {
	l, _ := newLab(t)
	rep := l.RunChecks(context.Background())
	byID := map[string]CheckResult{}
	for _, r := range rep.Results {
		byID[r.ID] = r
	}
	for _, id := range []string{"auth.bootstrap_one_use", "auth.host_and_origin", "auth.csrf_and_session", "permissions.agent_cannot_approve",
		"permissions.stale_plan_fails", "secrets.permissions_and_diagnostics", "providers.no_implicit_paid_route", "transfer.copy_checksum_and_rules"} {
		if byID[id].Status != "pass" {
			t.Errorf("%s: %s %s", id, byID[id].Status, byID[id].Detail)
		}
	}
	if byID["provider.real_calls"].Status != "skipped" {
		t.Fatal("paid provider check ran implicitly")
	}
}

func TestControlSocketMintsURL(t *testing.T) {
	l, _ := newLab(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l.Port = ln.Addr().(*net.TCPAddr).Port
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- l.Serve(ctx, ln) }()
	defer func() { cancel(); <-done }()
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		sock, _ := l.Paths.SocketPath("control.sock")
		return d.DialContext(ctx, "unix", sock)
	}}}
	var resp *http.Response
	for i := 0; i < 50; i++ {
		if resp, err = hc.Get("http://control/url"); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	if !strings.HasPrefix(string(b), fmt.Sprintf("http://lab.localhost:%d/bootstrap?t=", l.Port)) {
		t.Fatal(string(b))
	}
}

func TestSingleInstance(t *testing.T) {
	l, _ := newLab(t)
	_ = l
	if _, err := New(Options{Engine: testutil.NewFakeDocker(), Host: nopHost{}}); err != ErrAlreadyRunning {
		t.Fatalf("second supervisor started: %v", err)
	}
}
