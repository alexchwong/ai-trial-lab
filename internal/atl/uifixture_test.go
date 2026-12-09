//go:build uifixture

// Development-only UI fixture (UX spec v1.3 §1, §6.1; adapted from PR #3). It serves the real
// embedded UI and the real API on http://lab.localhost:4321 with a fake
// container engine, a scripted installer and deterministic controlled data.
// Fixture data is not evidence of provider, sandbox or engine behaviour.
//
//	ATL_UI_SCENARIO=lab|setup|planned|down go test -tags uifixture -run TestUIFixture -timeout 0 ./internal/atl
//
// It writes the one-use sign-in URL to $ATL_UI_URLFILE and serves until
// $ATL_UI_STOPFILE exists.
package atl

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/catalogue"
	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/fetch"
	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/ops"
	"github.com/alexchwong/ai-trial-lab/internal/ownership"
	"github.com/alexchwong/ai-trial-lab/internal/resources"
	"github.com/alexchwong/ai-trial-lab/internal/routes"
	"github.com/alexchwong/ai-trial-lab/internal/store"
	"github.com/alexchwong/ai-trial-lab/internal/testutil"
)

const fxDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

var (
	fxSrc = regexp.MustCompile(`source_id=(src_[0-9a-f]+)`)
	fxReq = regexp.MustCompile(`"request_id":"(req_[0-9a-f]+)"`)
)

func TestUIFixture(t *testing.T) {
	scenario := os.Getenv("ATL_UI_SCENARIO")
	home := t.TempDir()
	t.Setenv("AILAB_HOME", home)
	pages := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<h1>Official documentation</h1><p>Run the official image ghcr.io/example/app. It listens on port 80.</p>")
	}))
	defer pages.Close()
	pool := x509.NewCertPool()
	pool.AddCert(pages.Certificate())
	base := "https://example.com" + pages.URL[strings.LastIndex(pages.URL, ":"):]
	f := &fetch.Fetcher{TLS: &tls.Config{RootCAs: pool, ServerName: "example.com"}, AllowAddr: func(netip.Addr) bool { return true },
		Lookup: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		}}
	fe := testutil.NewFakeEngine()
	if scenario == "down" {
		fe.Down = true
	}
	// A provider-cap endpoint for OpenRouter keys (fixture values).
	orAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer sk-or-uncapped" {
			fmt.Fprint(w, `{"data":{"limit":null,"limit_remaining":null,"usage":0}}`)
			return
		}
		fmt.Fprint(w, `{"data":{"limit":5,"limit_remaining":4.5,"usage":0.5}}`)
	}))
	defer orAPI.Close()
	options := Options{Engine: fe, NoHelperImage: true, Devices: []resources.Device{}, Port: 4321, Fetcher: f, OpenRouterBase: orAPI.URL}
	open := store.OpenLegacy
	if scenario == "shutdown" {
		open = store.Open
	}
	l, err := newLab(options, open)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if scenario != "shutdown" {
		fe.Images[l.HelperImage] = "sha256:fixturehelper"
	}
	l.Port = 4321
	l.Startup(context.Background())
	switch scenario {
	case "setup", "down":
	case "shutdown":
		seedShutdownAttention(t, l, fe)
	case "planned":
		// The approved pull is held until the browser check creates
		// <urlfile>.release, so the real POST → running → ready transition
		// is observable (progress spec A01/A03).
		fe.Exec = func(_ *testutil.FakeContainer, argv []string, _ []byte) (string, int) {
			if slices.Contains(argv, "--version") {
				return *l.OC.Lock.Image.Version, 0
			}
			return "{}", 0
		}
		release := os.Getenv("ATL_UI_URLFILE") + ".release"
		fe.Before = func(args []string) {
			if args[0] == "pull" {
				for {
					if _, err := os.Stat(release); err == nil {
						return
					}
					if _, err := os.Stat(os.Getenv("ATL_UI_STOPFILE")); err == nil {
						return
					}
					time.Sleep(100 * time.Millisecond)
				}
			}
		}
		dl := int64(312_000_000)
		l.boot = bootState{State: "planned", Plan: &BootPlan{Repository: "ghcr.io/openclaw/openclaw", Tag: "latest", Digest: fxDigest, DigestSource: "resolved_at_bootstrap",
			Platform: "linux/amd64", DownloadBytes: &dl, LockQualified: false, LockNote: "Unqualified lock (fixture).", StateLocations: []string{"engine volume atl_installer_state", l.Paths.Config},
			Instances: []string{"installer (research and proposals only); your personal OpenClaw is created later, only if you choose to"}}}
	default:
		seedLab(t, l, fe, base)
		// A sign-in command that prints a device instruction, waits 3 s
		// and succeeds (fixture only; not the real provider flow).
		fe.OutputFn = func(args []string) (io.ReadCloser, io.ReadCloser, func() error, error) {
			or, ow := io.Pipe()
			er, ew := io.Pipe()
			go func() {
				fmt.Fprintln(ew, "Open https://auth.openai.com/codex/device and enter code FIX-1234")
				time.Sleep(3 * time.Second)
				ow.Close()
				ew.Close()
			}()
			return or, er, func() error { return nil }, nil
		}
		// Container starts are held while <urlfile>.hold exists, so a
		// lifecycle operation stays active while the browser navigates.
		hold := os.Getenv("ATL_UI_URLFILE") + ".hold"
		stopFile := os.Getenv("ATL_UI_STOPFILE")
		fe.Before = func(args []string) {
			if args[0] == "start" {
				for {
					if _, err := os.Stat(hold); err != nil {
						return
					}
					if _, err := os.Stat(stopFile); err == nil {
						return
					}
					time.Sleep(100 * time.Millisecond)
				}
			}
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:4321")
	if err != nil {
		t.Fatal(err)
	}
	handler := l.Handler()
	if scenario == "phase-two" {
		handler = shopUIFixture(l, handler)
	}
	srv := &http.Server{Handler: handler}
	go srv.Serve(ln)
	defer srv.Close()
	url := fmt.Sprintf("http://%s:%d/bootstrap?t=%s", MgmtHost, l.Port, l.MintBootstrap())
	if p := os.Getenv("ATL_UI_URLFILE"); p != "" {
		os.WriteFile(p+".tmp", []byte(url), 0o600)
		os.Rename(p+".tmp", p)
	}
	t.Log(url)
	stop := os.Getenv("ATL_UI_STOPFILE")
	for {
		if _, err := os.Stat(stop); err == nil || stop == "" {
			return
		}
		// Keep minting so a fresh browser can sign in again.
		if p := os.Getenv("ATL_UI_URLFILE"); p != "" {
			if _, err := os.Stat(p); err != nil {
				u := fmt.Sprintf("http://%s:%d/bootstrap?t=%s", MgmtHost, l.Port, l.MintBootstrap())
				os.WriteFile(p+".tmp", []byte(u), 0o600)
				os.Rename(p+".tmp", p)
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func seedShutdownAttention(t *testing.T, l *Lab, fe *testutil.FakeEngine) {
	t.Helper()
	ctx := t.Context()
	claim, err := ownership.AcquireFresh(ctx, l.Eng, l.S)
	if err != nil {
		t.Fatal(err)
	}
	setup, err := l.S.BeginBootstrapMaintenance("fixture", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 64)
	name := "atl_fixture_writer"
	fe.Containers[id] = &testutil.FakeContainer{ID: id, Name: name, Networks: []string{"none"}, Running: true,
		Labels: map[string]string{engine.LabelManaged: "true", engine.LabelApp: "fixture", engine.LabelRole: "app", engine.LabelStep: "fixture-step"}}
	object, err := l.S.BeginObjectAcquisition(setup.ID, 0, store.OwnedObject{LabID: claim.LabID, EngineID: claim.EngineID,
		Kind: "container", Locator: name, Creation: "fixture-step", ConfigDigest: "approved", Provenance: "created", Scope: "app",
		OwnerID: "fixture"}, store.ObjectReference{OwnerType: "app", OwnerID: "fixture", Role: "runtime"})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.S.ObserveObjectAcquisition(setup.ID, 0, id, false); err != nil {
		t.Fatal(err)
	}
	if err := l.S.FinishMaintenance(setup.ID, store.MaintenanceSucceeded, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	attempt, err := l.S.BeginStopAll("fixture-attention", []byte(`{"quit":false}`))
	if err != nil {
		t.Fatal(err)
	}
	target := store.ShutdownTarget{ObjectID: object.ID, Name: name, Identity: id}
	plan := store.ShutdownPlan{Lab: claim.LabID, Engine: claim.EngineID, Targets: []store.ShutdownTarget{target}}
	if err := l.S.RecordShutdownPlan(attempt.ID, plan); err != nil {
		t.Fatal(err)
	}
	if err := l.S.BeginShutdownSignal(attempt.ID, 0, target, plan); err != nil {
		t.Fatal(err)
	}
	observed := store.ShutdownObservation{Outcome: "stop_incomplete", Signal: "SIGTERM"}
	if err := l.S.ObserveShutdownEffect(attempt.ID, 0, observed); err != nil {
		t.Fatal(err)
	}
	if err := l.finishShutdownAttempt(attempt.ID, stopAttemptResult{State: store.MaintenanceAttention,
		Targets: []stopAttemptTarget{{Identity: id, Name: name, Observed: observed}}}); err != nil {
		t.Fatal(err)
	}
	l.shutdown.maintenance = attempt.ID
	unknown := strings.Repeat("b", 64)
	fe.Containers[unknown] = &testutil.FakeContainer{ID: unknown, Name: "fixture-browser", Networks: []string{"none"}, Running: true}
	l.dmu().Lock()
	l.disp.pending["fixture"] = &display{AppID: "fixture", Container: unknown}
	l.dmu().Unlock()
}

// seedLab builds deterministic controlled state through the real managers.
func seedLab(t *testing.T, l *Lab, fe *testutil.FakeEngine, base string) {
	img := "ghcr.io/openclaw/openclaw@" + fxDigest
	fe.Images[img] = "sha256:openclaw"
	l.OC.Image = img

	rm := l.Routes
	gpt, _ := rm.Create(routes.ChatGPT, "ChatGPT", "gpt-5", "")
	rm.Record(gpt.ID, "functional_call", "pass", "ATL-READY", routes.Verified)
	rm.Approve(gpt.ID, "installer", true)
	rm.Enable(gpt.ID, true)
	alt, _ := rm.Create(routes.ChatGPT, "ChatGPT spare", "gpt-alt", "")
	rm.Record(alt.ID, "functional_call", "pass", "ATL-READY", routes.Verified)
	rm.Approve(alt.ID, "installer", true)
	rm.Enable(alt.ID, true)
	or, _ := rm.Create(routes.OpenRouter, "OpenRouter", "example/model", "")
	_ = or
	rm.Create(routes.Claude, "Claude", "claude-model", "")

	dir := filepath.Join(os.Getenv("AILAB_HOME"), "fixture")
	for _, d := range []string{"inbox", "outbox", "notes"} {
		os.MkdirAll(filepath.Join(dir, d), 0o755)
	}
	os.WriteFile(filepath.Join(dir, "inbox", "sample.pdf"), []byte("%PDF-1.4 public sample blue bicycle"), 0o644)
	os.WriteFile(filepath.Join(dir, "inbox", "readme.txt"), []byte("public sample"), 0o644)
	os.WriteFile(filepath.Join(dir, "notes", "secret.txt"), []byte("synthetic private note"), 0o644)
	inbox, _ := l.Reg.RegisterFolder("Inbox", filepath.Join(dir, "inbox"), "normal", "owner")
	l.Reg.RegisterFolder("Outbox", filepath.Join(dir, "outbox"), "normal", "owner")
	l.Reg.RegisterFolder("Private notes", filepath.Join(dir, "notes"), "private", "owner")

	m := l.Ops
	appOf := func(prompt string) string {
		rid := fxReq.FindStringSubmatch(prompt)
		if rid == nil {
			return ""
		}
		r, _ := m.S.DB.QueryRow("SELECT app_id FROM operation WHERE request_json LIKE ?", "%"+rid[1]+"%")
		return r.Str("app_id")
	}
	var lastSrc string
	fe.Exec = func(c *testutil.FakeContainer, argv []string, stdin []byte) (string, int) {
		j := strings.Join(argv, " ")
		switch {
		case len(argv) > 0 && argv[0] == "toolbox":
			return "toolbox 1.2.0 (fixture)\nsummary: 3 sample files", 0
		case strings.Contains(j, "gateway health") || strings.Contains(j, "config set"):
			return "ok", 0
		case strings.Contains(j, "atl-route-check-"):
			// Connection test outcome chosen by the fixture route's model name.
			reply := l.OC.Lock.TestExpect
			if strings.Contains(j, "signin") {
				return "Error: login required (auth)", 1
			}
			if strings.Contains(j, "broken") {
				reply = "I cannot help with that." // the call returns normally but the test fails
			}
			b, _ := json.Marshal(map[string]any{"result": map[string]any{"payloads": []map[string]any{{"text": reply}}, "meta": map[string]any{"durationMs": 5}}})
			return string(b), 0
		case strings.Contains(j, "login") || strings.Contains(j, "auth"):
			return "Open https://provider.example/device in your browser and enter code ABCD-1234 (fixture).", 0
		case strings.Contains(j, " agent "):
			p := string(stdin)
			if s := fxSrc.FindStringSubmatch(p); s != nil {
				lastSrc = s[1]
			}
			text := fxProposal(p, lastSrc, base, appOf(p), inbox.ID)
			b, _ := json.Marshal(map[string]any{"result": map[string]any{"payloads": []map[string]any{{"text": text}}, "meta": map[string]any{"durationMs": 5}}})
			return string(b), 0
		}
		return "", 0
	}
	if err := l.OC.Ensure(context.Background(), installer.InstanceFor(installer.Installer), nil, "fixture"); err != nil {
		t.Fatal(err)
	}
	rec, _ := json.Marshal(BootRecord{Image: img, Digest: fxDigest, Version: "fixture", At: "2026-12-07T00:00:00Z"})
	if err := l.S.SetSetting("bootstrap", string(rec), -1); err != nil {
		t.Fatal(err)
	}
	fe.RunOnce = func(network string, argv []string) (string, int) {
		if strings.Contains(strings.Join(argv, " "), "/broken") {
			return `{"status":500,"body":"internal error"}`, 0
		}
		return `{"status":200,"body":"Hostname: abc"}`, 0
	}
	spend := int64(0)
	var mem any
	install := func(name, goal string, fixture, expected string, resIDs []string) *ops.Op {
		body := map[string]any{"action": "install", "name": name, "official_url": base + "/" + strings.ToLower(name), "goal": goal,
			"installer_route_id": gpt.ID, "app_route_policy": map[string]any{"route_id": nil, "require_known_billing": true}, "resource_ids": resIDs,
			"checks": []map[string]any{{"id": "c1", "feature": "Requested task", "mandatory": true, "kind": "interactive", "fixture": fixture, "expected": expected, "http": nil, "cli": nil}},
			"limits": map[string]any{"memory_max_bytes": mem, "cpu_max_millis": nil, "duration_max_seconds": 1800, "download_max_bytes": nil, "writable_max_bytes": nil, "spend_max_micros": spend, "currency": "USD"}, "private": false}
		b, _ := json.Marshal(body)
		op, _, err := m.Create("fx-"+name, b)
		if err != nil {
			t.Fatal(err)
		}
		return op
	}
	wait := func(id string, states ...string) *ops.Op {
		for i := 0; i < 500; i++ {
			op, _ := m.Get(id)
			for _, s := range states {
				if op.State == s {
					return op
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		op, _ := m.Get(id)
		t.Fatalf("%s stuck in %s %+v", id, op.State, op.Error)
		return nil
	}
	approve := func(op *ops.Op) {
		_, d, _, _ := m.Proposal(op.ID, op.Revision)
		if _, err := m.Approve(op.ID, ops.ApproveBody{Revision: op.Revision, Digest: d, AcknowledgeUnknowns: true}); err != nil {
			t.Fatal(err)
		}
	}
	full := func(name, goal, fx, ex string, res []string, final string) *ops.Op {
		op := wait(install(name, goal, fx, ex, res).ID, ops.AwaitingApproval)
		approve(op)
		return wait(op.ID, final)
	}
	full("Whoami", "I want a simple page that tells me which machine answered", "Open the app's main page", "The page shows the word Hostname", []string{inbox.ID}, ops.Succeeded)
	full("Toolbox", "I want a command that summarises my sample files", "Run the tool's version command", "It prints its version", nil, ops.Succeeded)
	full("Broken", "I want a demo that fails its check", "Open the app's main page", "The page loads", nil, ops.Failed)
	st := full("Stopper", "A demo app that I will stop", "Open the app's main page", "The page shows the word Hostname", nil, ops.Succeeded)
	lo, _ := m.Lifecycle(st.AppID, "stop", "fx-stop")
	wait(lo.ID, ops.Succeeded)
	gone := full("Gone", "A demo app that I will remove", "Open the app's main page", "The page shows the word Hostname", nil, ops.Succeeded)
	ro, _ := m.Lifecycle(gone.AppID, "remove_keep_data", "fx-remove")
	wait(ro.ID, ops.Succeeded)
	// Ledger: a committed request with a fractional-cent spend allowance and a
	// memory ceiling, then a later update attempt that was cancelled.
	spend, mem = 1234, 536870912
	led := full("Ledger", "I want a page that shows the word Hostname", "Open the app's main page", "The page shows the word Hostname", nil, ops.Succeeded)
	spend, mem = 0, nil
	ub, _ := json.Marshal(map[string]any{"action": "update", "app_id": led.AppID, "goal": "A later attempt that must not be used for prefill",
		"installer_route_id": gpt.ID, "app_route_policy": map[string]any{"route_id": nil, "require_known_billing": true}, "resource_ids": []string{},
		"checks": []map[string]any{{"id": "c1", "feature": "Later", "mandatory": true, "kind": "interactive", "fixture": "LATER fixture", "expected": "LATER expected", "http": nil, "cli": nil}},
		"limits": map[string]any{"memory_max_bytes": nil, "cpu_max_millis": nil, "duration_max_seconds": 900, "download_max_bytes": nil, "writable_max_bytes": nil, "spend_max_micros": 999, "currency": "USD"}, "private": false})
	uo, _, err := m.Create("fx-led-update", ub)
	if err != nil {
		t.Fatal(err)
	}
	m.Cancel(uo.ID)
	wait(uo.ID, ops.Cancelled, ops.Failed)
	wait(install("Chatty", "I want to ask questions about my PDF files", "Use a public sample PDF containing the words 'blue bicycle'", "The app answers that the bicycle is blue", []string{inbox.ID}).ID, ops.AwaitingApproval)
	m.Register(ops.RegisterBody{Kind: "shortcut", Name: "Docs site", URL: "https://docs.example.org/"})
}

// fxProposal returns a valid proposal for the named fixture app.
// shopUIFixture replaces only the model-backed discovery call. The real
// session, Save endpoint, catalogue API and install form remain in use.
func shopUIFixture(l *Lab, ordinary http.Handler) http.Handler {
	discover := l.guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request ops.DiscoveryRequest
		if err := decode(r, &request); err != nil || !request.Approved || request.RouteID == "" {
			http.Error(w, "missing research confirmation", http.StatusBadRequest)
			return
		}
		if strings.Contains(request.Query, "cancel fixture") {
			<-r.Context().Done()
			return
		}
		item := catalogue.Entry{ID: "fixture-document-tool", Name: "Fixture Document Tool",
			OfficialURL: "https://example.com/project", LinkVerified: true, Category: "Other", Description: "Organises public documents.",
			LogoCandidate: "https://example.com/never-fetch-image.png",
			AccessOptions: []catalogue.Option{{Kinds: []string{"claude_subscription", "openrouter_api"},
				Evidence: catalogue.Evidence{Status: "documented", URLs: []string{"https://example.com/project"}, Date: "2026-12-08"}}}}
		id, _ := l.sessionID(r)
		l.sessions.mu.Lock()
		s := l.sessions.sessions[id]
		s.discovered, s.discoveryExpiry = []catalogue.Entry{item}, time.Now().Add(time.Minute)
		l.sessions.sessions[id] = s
		l.sessions.mu.Unlock()
		writeJSON(w, ops.DiscoveryResult{Candidates: []catalogue.Entry{item}, SearchCount: 1})
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/catalogue/discover" {
			discover.ServeHTTP(w, r)
			return
		}
		ordinary.ServeHTTP(w, r)
	})
}

func fxProposal(prompt, src, base, appID, inboxID string) string {
	rid := "req_x"
	if r := fxReq.FindStringSubmatch(prompt); r != nil {
		rid = r[1]
	}
	name := regexp.MustCompile(`"name":"([A-Za-z]+)"`).FindStringSubmatch(prompt)
	n := ""
	if name != nil {
		n = name[1]
	}
	reqChecks := regexp.MustCompile(`"fixture":"([^"]*)","http":null,"id":"c1"`).FindStringSubmatch(prompt)
	_ = reqChecks
	var req contract.Request
	if i := strings.Index(prompt, "REQUEST:\n"); i >= 0 {
		line := prompt[i+9:]
		line = line[:strings.Index(line, "\n")]
		json.Unmarshal([]byte(line), &req)
	}
	c1 := req.Checks[0]
	path, assert := "/", any("Hostname")
	if n == "Broken" {
		path = "/broken"
	}
	mounts := []any{map[string]any{"resource_id": "new-volume:data", "target": "/data", "mode": "read_write"}}
	grants := []any{map[string]any{"id": "g_data", "resource_id": "new-volume:data", "subject": appID, "mode": "read_write", "destination": nil, "scope": "runtime"},
		map[string]any{"id": "g_pub", "resource_id": "res_loopback", "subject": appID, "mode": "publish", "destination": "web", "scope": "runtime"}}
	if len(req.ResourceIDs) > 0 {
		mounts = append(mounts, map[string]any{"resource_id": inboxID, "target": "/in", "mode": "read"})
		grants = append(grants, map[string]any{"id": "g_in", "resource_id": inboxID, "subject": appID, "mode": "read", "destination": nil, "scope": "runtime"})
	}
	checks := []any{map[string]any{"id": "c1", "feature": "Open the main page", "mandatory": true, "kind": "http", "fixture": c1.Fixture, "expected": c1.Expected,
		"http": map[string]any{"method": "GET", "port_name": "web", "path": path, "content_type": nil, "body": nil, "expect_status": 200, "expect_body_contains": assert}, "cli": nil}}
	launch := map[string]any{"interface": "web", "service_id": "app", "port_name": "web", "path": path, "argv": nil}
	est := map[string]any{"download_bytes": 1000, "installed_bytes": 2000, "writable_bytes": 100, "app_cost_micros": 0, "installer_cost_micros": 0, "currency": "USD"}
	switch n {
	case "Toolbox":
		checks = []any{map[string]any{"id": "c1", "feature": "Print version", "mandatory": true, "kind": "cli", "fixture": c1.Fixture, "expected": c1.Expected, "http": nil,
			"cli": map[string]any{"argv": []any{"toolbox", "--version"}, "timeout_seconds": 30, "expect_exit": 0, "expect_output_contains": "toolbox"}}}
		launch = map[string]any{"interface": "cli", "service_id": "app", "port_name": nil, "path": nil, "argv": []any{"toolbox", "--version"}}
	case "Chatty":
		// A deliberately weak probe: status only, while the owner expects a particular answer (A07).
		checks = []any{map[string]any{"id": "c1", "feature": "Answer a question about a PDF", "mandatory": true, "kind": "http", "fixture": c1.Fixture, "expected": c1.Expected,
			"http": map[string]any{"method": "POST", "port_name": "web", "path": "/api/ask", "content_type": "application/json", "body": `{"question":"What colour is the bicycle?","file":"/in/sample.pdf"}`, "expect_status": 200, "expect_body_contains": nil}, "cli": nil},
			map[string]any{"id": "launch", "feature": "Open the app", "mandatory": true, "kind": "http", "fixture": "Open the main page", "expected": "The main page loads",
				"http": map[string]any{"method": "GET", "port_name": "web", "path": "/", "content_type": nil, "body": nil, "expect_status": 200, "expect_body_contains": "Hostname"}, "cli": nil}}
		est = map[string]any{"download_bytes": nil, "installed_bytes": 2_400_000_000, "writable_bytes": nil, "app_cost_micros": nil, "installer_cost_micros": 0, "currency": "USD"}
		grants = append(grants, map[string]any{"id": "g_net", "resource_id": "res_egress", "subject": appID, "mode": "connect", "destination": "huggingface.co:443", "scope": "runtime"})
	}
	ports := []any{map[string]any{"name": "web", "protocol": "tcp", "container_port": 80}}
	netIDs := []any{}
	if n == "Chatty" {
		netIDs = []any{"g_net"}
	}
	steps := []any{
		map[string]any{"id": "pull", "action": "pull_image", "params": map[string]any{"artifact_id": "img"}, "depends_on": []any{}},
		map[string]any{"id": "svc", "action": "create_service", "params": map[string]any{"service_id": "app", "image_id": "img", "argv": nil, "env": []any{}, "mounts": mounts,
			"network_grant_ids": netIDs, "device_grant_ids": []any{}, "ports": ports, "limits": map[string]any{"memory_max_bytes": 268435456, "cpu_max_millis": 1000, "pids_max": 128}}, "depends_on": []any{"pull"}},
		map[string]any{"id": "start", "action": "start_service", "params": map[string]any{"service_id": "app"}, "depends_on": []any{"svc"}},
		map[string]any{"id": "inspect", "action": "inspect_service", "params": map[string]any{"service_id": "app"}, "depends_on": []any{"start"}},
		map[string]any{"id": "check", "action": "check_feature", "params": map[string]any{"check_id": "c1", "service_id": "app"}, "depends_on": []any{"inspect"}},
	}
	p := map[string]any{"schema_version": "atl.proposal/1", "request_id": rid, "revision": 1,
		"evidence":           []any{map[string]any{"source_id": src, "url": base, "retrieved_at": "2026-12-07T00:00:00Z", "claim": "official image and port"}},
		"resolved_artifacts": []any{map[string]any{"id": "img", "kind": "image", "source": "ghcr.io/example/" + strings.ToLower(n), "digest": fxDigest, "commit": nil, "size_bytes": 1000}},
		"steps":              steps, "grants": grants,
		"limits":    map[string]any{"memory_max_bytes": 268435456, "cpu_max_millis": 1000, "duration_max_seconds": 1800, "download_max_bytes": nil, "writable_max_bytes": nil, "spend_max_micros": 0, "currency": "USD"},
		"estimates": est, "checks": checks,
		"retention": map[string]any{"keep_data_on_remove": true, "persistent_data": []any{map[string]any{"volume": "data", "target": "/data", "purpose": "app state"}}},
		"recovery":  map[string]any{"rollback": "remove_new", "irreversible_migration": false, "backup_resource_id": nil},
		"launch":    launch}
	b, _ := json.Marshal(map[string]any{"type": "proposal", "proposal": p})
	return string(b)
}
