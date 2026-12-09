package atl

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/config"
	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/release"
	"github.com/alexchwong/ai-trial-lab/internal/resources"
	"github.com/alexchwong/ai-trial-lab/internal/store"
	"github.com/alexchwong/ai-trial-lab/internal/testutil"
)

type client struct {
	t      *testing.T
	srv    *httptest.Server
	l      *Lab
	cookie *http.Cookie
	csrf   string
}

func TestGrantRevocationReportsUnverifiedStopAdmission(t *testing.T) {
	t.Setenv("AILAB_HOME", t.TempDir())
	lab, err := New(Options{Engine: testutil.NewFakeEngine(), NoHelperImage: true, Port: 4321})
	if err != nil {
		t.Fatal(err)
	}
	defer lab.Close()
	now := store.Now()
	if _, _, err := lab.S.DB.Exec(`INSERT INTO grant_(id,resource_id,subject,mode,scope,state,created_at,updated_at)
VALUES('revoke-fixture','res_loopback','missing-runtime','publish','runtime','committed',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	owner := signInTestOwner(t, lab)
	var response map[string]any
	if code := owner.do("POST", "/api/v1/grants/revoke-fixture/revoke", struct{}{}, nil, &response); code != 200 ||
		response["revoked"] != "revoke-fixture" || response["stop_state"] != "unverified" || response["stopped_app"] != nil {
		t.Fatalf("revocation misreported the stop outcome: %d %+v", code, response)
	}
	row, err := lab.S.DB.QueryRow("SELECT state FROM grant_ WHERE id='revoke-fixture'")
	if err != nil || row.Str("state") != "revoked" {
		t.Fatalf("stop admission failure changed the grant revocation: %+v %v", row, err)
	}
}

func newClient(t *testing.T) *client {
	t.Helper()
	return newClientWith(t, Options{Engine: testutil.NewFakeEngine()})
}

// newClientWith starts a supervisor with the given engine and HTTP client
// and signs in one owner session.
func newClientWith(t *testing.T, opt Options) *client {
	t.Helper()
	t.Setenv("AILAB_HOME", t.TempDir())
	opt.NoHelperImage, opt.Devices, opt.Port = true, []resources.Device{}, 4321
	l, err := New(opt)
	if err != nil {
		t.Fatal(err)
	}
	if fake, ok := opt.Engine.(*testutil.FakeEngine); ok {
		fake.Images[l.HelperImage] = "sha256:fixturehelper"
	}
	t.Cleanup(func() { l.Close() })
	return signInTestOwner(t, l)
}

func signInTestOwner(t *testing.T, l *Lab) *client {
	t.Helper()
	l.Port = 4321
	srv := httptest.NewServer(l.Handler())
	t.Cleanup(srv.Close)
	c := &client{t: t, srv: srv, l: l}
	// Redeem a bootstrap link.
	tok := l.MintBootstrap()
	req, _ := http.NewRequest("GET", srv.URL+"/bootstrap?t="+tok, nil)
	req.Host = fmt.Sprintf("%s:%d", MgmtHost, l.Port)
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	for _, ck := range resp.Cookies() {
		if ck.Name == sessionCookie {
			c.cookie = ck
		}
	}
	if c.cookie == nil {
		t.Fatal("no session cookie")
	}
	var s map[string]any
	c.do("GET", "/api/v1/session", nil, nil, &s)
	c.csrf = s["csrf"].(string)
	return c
}

func (c *client) do(method, path string, body any, hdr map[string]string, out any) int {
	c.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.srv.URL+path, rd)
	req.Host = fmt.Sprintf("%s:%d", MgmtHost, c.l.Port)
	if c.cookie != nil {
		req.AddCookie(c.cookie)
	}
	if method != "GET" {
		req.Header.Set("Origin", c.l.Origin())
		req.Header.Set("X-CSRF-Token", c.csrf)
	}
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		_ = json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

func TestWindowsLaunchUsesScopedSessionAndIndependentBootstrap(t *testing.T) {
	c := newClient(t)
	control := httptest.NewRecorder()
	c.l.controlHandler().ServeHTTP(control, httptest.NewRequest("GET", "/windows-launch", nil))
	var launch release.WindowsLaunch
	if err := json.Unmarshal(control.Body.Bytes(), &launch); err != nil || control.Code != http.StatusOK ||
		launch.Identity != ControlIdentity(c.l.buildIdentity.ManifestDigest) || launch.Proof == "" {
		t.Fatal("control socket did not return a proof for the live supervisor")
	}
	c.cookie = &http.Cookie{Name: sessionCookie, Value: launch.ProbeCookie}
	var session map[string]any
	if code := c.do("GET", release.ManagementSessionPath, nil, nil, &session); code != http.StatusOK || session["csrf"] != launch.Proof {
		t.Fatal("authenticated management session did not return the matching proof")
	}
	c.csrf = launch.Proof
	if code := c.do("POST", "/api/v1/quit", nil, nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("probe could request Quit (HTTP %d)", code)
	}
	if code := c.do("GET", "/", nil, nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("probe could access the management page (HTTP %d)", code)
	}
	c.l.sessions.mu.Lock()
	probe := c.l.sessions.sessions[launch.ProbeCookie]
	probe.created = time.Now().Add(-time.Minute)
	c.l.sessions.sessions[launch.ProbeCookie] = probe
	c.l.sessions.mu.Unlock()
	if code := c.do("GET", release.ManagementSessionPath, nil, nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("expired probe was accepted (HTTP %d)", code)
	}
	browserURL, err := url.Parse(launch.BrowserURL)
	if err != nil {
		t.Fatal("malformed browser sign-in URL")
	}
	for _, status := range []int{http.StatusSeeOther, http.StatusForbidden} {
		req := httptest.NewRequest("GET", browserURL.String(), nil)
		response := httptest.NewRecorder()
		c.l.Handler().ServeHTTP(response, req)
		if response.Code != status {
			t.Fatalf("browser sign-in returned HTTP %d, want %d", response.Code, status)
		}
	}
}

func TestGuardRefusesUnauthenticatedCrossOriginAndBadHost(t *testing.T) {
	c := newClient(t)
	ck := c.cookie
	c.cookie = nil
	var e apiError
	if code := c.do("GET", "/api/v1/apps", nil, nil, &e); code != 401 || e.Code != "unauthenticated" {
		t.Fatalf("unauthenticated read: %d %+v", code, e)
	}
	c.cookie = ck
	if code := c.do("POST", "/api/v1/settings", map[string]string{"search.enabled": "true"}, map[string]string{"X-CSRF-Token": "bad"}, nil); code != 403 {
		t.Fatalf("bad CSRF: %d", code)
	}
	if code := c.do("POST", "/api/v1/settings", map[string]string{"search.enabled": "true"}, map[string]string{"Origin": "http://evil.example"}, nil); code != 403 {
		t.Fatalf("cross-origin mutation: %d", code)
	}
	req, _ := http.NewRequest("GET", c.srv.URL+"/api/v1/apps", nil)
	req.Host = "evil.example:4321"
	req.AddCookie(ck)
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusMisdirectedRequest {
		t.Fatalf("invalid Host: %d", resp.StatusCode)
	}
	resp, _ = http.Get(c.srv.URL + "/")
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "frame-src 'none'") || !strings.Contains(csp, "script-src 'self'") {
		t.Fatalf("CSP %q", csp)
	}
}

func TestAPIErrorsAndInventory(t *testing.T) {
	c := newClient(t)
	var e apiError
	// Missing idempotency key → 400 with stable code.
	if code := c.do("POST", "/api/v1/operations", map[string]any{"action": "install"}, map[string]string{"Idempotency-Key": ""}, &e); code != 400 || e.Code != "idempotency_key_required" {
		t.Fatalf("%d %+v", code, e)
	}
	// Unknown field → 400 malformed.
	if code := c.do("POST", "/api/v1/operations", map[string]any{"action": "install", "bogus": 1}, map[string]string{"Idempotency-Key": "a"}, &e); code != 400 {
		t.Fatalf("unknown field: %d %+v", code, e)
	}
	// Unknown route → 403 policy denial (installer route blocked), never a fallback.
	body := map[string]any{"action": "install", "name": "x", "official_url": "https://example.com", "goal": "g", "installer_route_id": "route_none",
		"app_route_policy": map[string]any{"route_id": nil, "require_known_billing": true}, "resource_ids": []string{},
		"checks": []map[string]any{{"id": "c1", "feature": "f", "mandatory": true, "kind": "http", "fixture": "GET /", "expected": "200", "http": nil, "cli": nil}}}
	if code := c.do("POST", "/api/v1/operations", body, map[string]string{"Idempotency-Key": "b"}, &e); code != 403 || e.Code != "installer_route_blocked" {
		t.Fatalf("%d %+v", code, e)
	}
	if code := c.do("GET", "/api/v1/operations/op_missing", nil, nil, &e); code != 404 {
		t.Fatalf("missing op: %d", code)
	}
	// Lifecycle without a model route; unknown app → 404; bad action → 400.
	if code := c.do("POST", "/api/v1/apps/app_x/lifecycle", map[string]string{"action": "start"}, map[string]string{"Idempotency-Key": "l"}, &e); code != 404 {
		t.Fatalf("lifecycle unknown app: %d", code)
	}
	if code := c.do("POST", "/api/v1/apps/app_x/lifecycle", map[string]string{"action": "reboot"}, map[string]string{"Idempotency-Key": "l2"}, &e); code != 400 {
		t.Fatalf("lifecycle bad action: %d", code)
	}
	// Shortcut registration and its actual management level.
	var reg map[string]string
	if code := c.do("POST", "/api/v1/apps/register", map[string]string{"kind": "shortcut", "name": "NotebookLM", "url": "https://notebooklm.google.com"}, nil, &reg); code != 200 {
		t.Fatalf("register: %d", code)
	}
	var apps []map[string]any
	c.do("GET", "/api/v1/apps", nil, nil, &apps)
	if len(apps) != 1 || apps[0]["management_kind"] != "shortcut" || apps[0]["cloud_capable"] != true {
		t.Fatalf("%+v", apps)
	}
	if code := c.do("POST", "/api/v1/apps/"+reg["app_id"]+"/lifecycle", map[string]string{"action": "start"}, map[string]string{"Idempotency-Key": "l3"}, nil); code != 202 {
		t.Fatalf("lifecycle queue: %d", code)
	}
	// Folders: traversal-free registration, protected state refused.
	dir := filepath.Join(t.TempDir(), "in")
	os.MkdirAll(dir, 0o755)
	var res resources.Resource
	if code := c.do("POST", "/api/v1/resources/folders", map[string]string{"label": "In", "path": dir, "sensitivity": "normal"}, nil, &res); code != 200 || res.ID == "" {
		t.Fatalf("folder: %d", code)
	}
	if code := c.do("POST", "/api/v1/resources/folders", map[string]string{"label": "Bad", "path": c.l.Paths.Config, "sensitivity": "normal"}, nil, &e); code != 400 {
		t.Fatalf("protected folder accepted: %d %+v", code, e)
	}
	var cat map[string]any
	c.do("GET", "/api/v1/catalogue?q=inference", nil, nil, &cat)
	if len(cat["entries"].([]any)) == 0 {
		t.Fatal("catalogue search empty")
	}
	var schema map[string]any
	if code := c.do("GET", "/api/v1/schemas/proposal", nil, nil, &schema); code != 200 || schema["$id"] == nil {
		t.Fatalf("schema: %d", code)
	}
	// Routes start disabled; enabling an unverified route is refused.
	var rt map[string]any
	c.do("POST", "/api/v1/routes", map[string]string{"kind": "openrouter", "label": "OR", "model": "x/y"}, nil, &rt)
	if rt["enabled"] != false {
		t.Fatal("paid route started enabled")
	}
	if code := c.do("POST", "/api/v1/routes/"+rt["id"].(string)+"/enable", nil, nil, &e); code != 403 {
		t.Fatalf("unverified route enabled: %d", code)
	}
	// Bootstrap approval must match the plan's digest.
	if code := c.do("POST", "/api/v1/bootstrap/approve", map[string]string{"digest": "sha256:" + strings.Repeat("0", 64)}, nil, &e); code != 409 {
		t.Fatalf("bootstrap without plan: %d", code)
	}
}

// The llama.cpp evidence adapter reads that backend's own log grammar; the
// device label is anonymous and several outcomes are covered.
func TestLlamaCppAdapter(t *testing.T) {
	cases := []struct {
		logs     string
		dev      string
		n, total int
	}{
		{"ggml_vulkan: 0 = Example GPU 1234 (EXAMPLE DRIVER) | uma: 1\nload_tensors: offloaded 12/40 layers to GPU\n", "Example GPU 1234 (EXAMPLE DRIVER)", 12, 40},
		{"ggml_vulkan: 0 = Example GPU\nload_tensors: offloaded 0/40 layers to GPU\n", "Example GPU", 0, 40},
		{"load_tensors: CPU model buffer size = 100 MiB\n", "", 0, 0},
		{"", "", 0, 0},
	}
	for _, c := range cases {
		dev, n, total := parseLlamaLogs(c.logs)
		if dev != c.dev || n != c.n || total != c.total {
			t.Errorf("%q: got %q %d/%d", c.logs, dev, n, total)
		}
	}
}

// Audit regressions: a fresh lab issues no unexercised pass; app checks
// need an explicitly named app; observations bind to their exact subject and
// candidate, so another route, app or candidate cannot reuse them.
func TestCandidateEvidenceIsBoundToItsSubject(t *testing.T) {
	c := newClient(t)
	var rep QualReport
	if code := c.do("POST", "/api/v1/qualification/run", map[string]string{}, nil, &rep); code != 200 {
		t.Fatalf("run: %d", code)
	}
	for _, k := range rep.Checks {
		// Observed engine facts, and the private-to-Cloud service refusal ATL exercises itself.
		if k.Outcome == "pass" && k.ID != "engine_ready" && k.ID != "engine_private_capable" && k.ID != "private_to_cloud_denied_service" {
			t.Errorf("unexercised check passed: %s (%s)", k.ID, k.Observed)
		}
		if strings.Contains(strings.ToLower(k.ID+k.Title), "llama") || strings.Contains(strings.ToLower(k.ID+k.Title), "gpu") {
			t.Errorf("backend-specific check in the general report: %s", k.ID)
		}
	}
	if outcome(rep, "app_install_verified") != "untested" {
		t.Fatal("app check ran without a named app")
	}
	var e apiError
	if code := c.do("POST", "/api/v1/qualification/run", map[string]string{"app_id": "app_missing"}, nil, &rep); code != 200 || outcome(rep, "app_install_verified") != "fail" {
		t.Fatalf("missing app: %d %s", code, outcome(rep, "app_install_verified"))
	}
	if code := c.do("POST", "/api/v1/qualification/run", map[string]string{"accelerator_adapter": "unknown"}, nil, &e); code != 400 {
		t.Fatalf("unknown adapter accepted: %d", code)
	}
	var r1, r2 map[string]any
	c.do("POST", "/api/v1/routes", map[string]string{"kind": "chatgpt_subscription", "label": "A", "model": "m"}, nil, &r1)
	c.do("POST", "/api/v1/routes", map[string]string{"kind": "chatgpt_subscription", "label": "B", "model": "m"}, nil, &r2)
	if code := c.do("POST", "/api/v1/qualification/observe", map[string]string{"check_id": "persistent_login", "outcome": "pass", "note": "ok"}, nil, &e); code != 400 {
		t.Fatalf("observation without its subject accepted: %d", code)
	}
	if code := c.do("POST", "/api/v1/qualification/observe", map[string]string{"check_id": "persistent_login", "outcome": "pass", "route_id": r1["id"].(string)}, nil, nil); code != 200 {
		t.Fatalf("observe: %d", code)
	}
	if code := c.do("POST", "/api/v1/qualification/observe", map[string]string{"check_id": "private_to_cloud_denied", "outcome": "pass"}, nil, nil); code != 200 {
		t.Fatalf("observe candidate-level: %d", code)
	}
	c.do("POST", "/api/v1/qualification/run", map[string]string{}, nil, &rep)
	if outcome(rep, "private_to_cloud_denied") != "pass" {
		t.Fatal("candidate-level observation not reported")
	}
	if outcome(rep, "persistent_login") == "pass" {
		t.Fatal("route-bound observation reported without the tested route")
	}
	// Amendment §8: the superseded v1.4 private checks are gone and the
	// replacements are reported.
	for _, gone := range []string{"private_view_local_render", "exact_copy_disclosure", "private_repair_release_controls"} {
		if outcome(rep, gone) != "" {
			t.Fatalf("superseded check %s still reported", gone)
		}
	}
	if outcome(rep, "private_to_cloud_denied_service") != "pass" || outcome(rep, "private_installer_local_only") != "untested" || outcome(rep, "private_native_interface") != "untested" {
		t.Fatalf("replacement checks: %s %s %s", outcome(rep, "private_to_cloud_denied_service"), outcome(rep, "private_installer_local_only"), outcome(rep, "private_native_interface"))
	}
	old := SourceSHA
	SourceSHA = "different-candidate"
	defer func() { SourceSHA = old }()
	c.do("POST", "/api/v1/qualification/run", map[string]string{}, nil, &rep)
	if outcome(rep, "private_to_cloud_denied") != "untested" {
		t.Fatal("observation reused on a different candidate")
	}
}

// v1.4 §3: bootstrap never creates the personal instance; creating it
// needs explicit approval.
func TestPersonalInstanceIsOptIn(t *testing.T) {
	c := newClient(t)
	var st map[string]any
	c.do("GET", "/api/v1/personal", nil, nil, &st)
	if st["created"] != false {
		t.Fatalf("personal instance reported as created: %v", st)
	}
	var e apiError
	if code := c.do("POST", "/api/v1/personal/configure", map[string]any{"route_id": "route_x", "approve_create": false}, nil, &e); code != 409 || e.Code != "approval_required" {
		t.Fatalf("created without approval: %d %+v", code, e)
	}
}

func outcome(r QualReport, id string) string {
	for _, k := range r.Checks {
		if k.ID == id {
			return k.Outcome
		}
	}
	return ""
}

// Audit regression: model files other than GGUF register as opaque,
// read-only model resources.
func TestOpaqueModelRegistration(t *testing.T) {
	c := newClient(t)
	p := filepath.Join(t.TempDir(), "weights.safetensors")
	os.WriteFile(p, []byte("not gguf"), 0o644)
	var out map[string]any
	if code := c.do("POST", "/api/v1/models/import", map[string]any{"path": p}, nil, &out); code != 200 || out["format"] != "opaque" {
		t.Fatalf("%d %v", code, out)
	}
	res := out["resource"].(map[string]any)
	if res["kind"] != "model" {
		t.Fatalf("%v", res)
	}
}

// Audit 6a39fbb L4: the package manifest is found at the package root above
// a macOS bundle, and its nested source commit and target are reported.
func TestCandidateIdentityFindsPackageManifest(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "AI Trial Lab.app", "Contents", "MacOS")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(root, "MANIFEST.json"), []byte(`{"kind":"pr","target":"macos-arm64","safety_disposition":"safety_test_only","source":{"commit":"abc123","dirty":false}}`), 0o644)
	l := &Lab{ManifestDir: bin}
	id := l.candidateIdentity("")
	if id["manifest_sha256"] == nil || id["manifest_commit"] != "abc123" || id["manifest_target"] != "macos-arm64" || id["manifest_safety_disposition"] != "safety_test_only" {
		t.Fatalf("%v", id)
	}
}

// Audit 6a39fbb L7: a personal instance left by an earlier build is shown as
// created, and reconciling it does not start it.
func TestLegacyPersonalInstanceReconciled(t *testing.T) {
	c := newClient(t)
	fe := c.l.Eng.R.(*testutil.FakeEngine)
	name := installer.InstanceFor(installer.Personal).Container
	fe.Containers["legacy1"] = &testutil.FakeContainer{ID: "legacy1", Name: name, Labels: map[string]string{}, Networks: []string{"atl_app_personal"}}
	var st map[string]any
	if code := c.do("GET", "/api/v1/personal", nil, nil, &st); code != 200 || st["created"] != true {
		t.Fatalf("%d %v", code, st)
	}
	if fe.Containers["legacy1"].Running {
		t.Fatal("reconciliation started the legacy instance")
	}
}

func TestSafetyCheckpointSupervisorDoesNotMigrateToSchema3(t *testing.T) {
	t.Run("fresh schema", func(t *testing.T) {
		c := newClient(t)
		row, err := c.l.S.DB.QueryRow("PRAGMA user_version")
		if err != nil || row.Int("user_version") != 2 {
			t.Fatalf("supervisor opened unexpected schema: %v, %v", row, err)
		}
	})
	t.Run("existing schema 3", func(t *testing.T) {
		t.Setenv("AILAB_HOME", t.TempDir())
		p, err := config.Resolve()
		if err != nil {
			t.Fatal(err)
		}
		db, err := store.Open(p.DB)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		fe := testutil.NewFakeEngine()
		lab, err := New(Options{Engine: fe, NoHelperImage: true})
		if err == nil {
			lab.Close()
			t.Fatal("test-only supervisor started with unsupported schema")
		}
		if len(fe.Calls) != 0 {
			t.Fatal("engine used before schema refusal")
		}
	})
}
