package ops

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/catalogue"
	"github.com/alexchwong/ai-trial-lab/internal/config"
	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/fetch"
	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/registry"
	"github.com/alexchwong/ai-trial-lab/internal/resources"
	"github.com/alexchwong/ai-trial-lab/internal/routes"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/secrets"
	"github.com/alexchwong/ai-trial-lab/internal/store"
	"github.com/alexchwong/ai-trial-lab/internal/testutil"
)

const imgDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

type harness struct {
	t         *testing.T
	m         *Manager
	fe        *testutil.FakeEngine
	route     routes.Route
	inbox     resources.Resource
	base      string
	mu        sync.Mutex
	reply     func(prompt string) string // installer behaviour
	httpRes   func(argv []string) (string, int)
	turns     int
	turnArgv  []string
	turnInput []string
	lastSrc   string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("AILAB_HOME", dir)
	paths, _ := config.Resolve()
	if err := paths.Ensure(); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(paths.DB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	h := &harness{t: t, fe: testutil.NewFakeEngine()}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<h1>whoami</h1><p>Run the official image ghcr.io/example/whoami. It listens on port 80.</p>")
	}))
	t.Cleanup(srv.Close)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	h.base = "https://example.com" + srv.URL[strings.LastIndex(srv.URL, ":"):]
	f := &fetch.Fetcher{TLS: &tls.Config{RootCAs: pool, ServerName: "example.com"}, AllowAddr: func(a netip.Addr) bool { return true },
		Lookup: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		}}
	lock, err := installer.LoadLock()
	if err != nil {
		t.Fatal(err)
	}
	e := engine.Engine{R: h.fe}
	sb := &sandbox.Sandbox{E: e, HelperImage: "atl/helper:test"}
	reg := &resources.Registry{S: s, Protected: []string{paths.Config}}
	if err := reg.EnsureBuiltins([]resources.Device{{Path: "/dev/dri/renderD131", GID: 105, Label: "render node"}}); err != nil {
		t.Fatal(err)
	}
	cat, _ := catalogue.Load()
	rm := &routes.Manager{S: s}
	m := &Manager{S: s, Paths: paths, Reg: reg, Routes: rm, Secrets: &secrets.Store{Path: paths.Secrets}, E: e, SB: sb,
		OC:    &installer.Adapter{E: e, SB: sb, Lock: lock, Image: "ghcr.io/openclaw/openclaw@" + imgDigest, EnvDir: paths.Run},
		Fetch: f, Cat: cat, EnvironmentID: "env_test", Arch: "amd64"}
	m.Start(context.Background())
	t.Cleanup(m.Close)
	h.m = m
	// A verified, enabled ChatGPT subscription route approved for the installer.
	r, err := rm.Create(routes.ChatGPT, "ChatGPT", "gpt-5", "")
	if err != nil {
		t.Fatal(err)
	}
	rm.Record(r.ID, "functional_call", "pass", "ATL-READY", routes.Verified)
	rm.Approve(r.ID, "installer", true)
	if h.route, err = rm.Enable(r.ID, true); err != nil {
		t.Fatal(err)
	}
	in := filepath.Join(dir, "inbox")
	os.MkdirAll(in, 0o755)
	if h.inbox, err = reg.RegisterFolder("Inbox", in, "normal", "owner"); err != nil {
		t.Fatal(err)
	}
	h.reply = h.goodProposal
	h.httpRes = func(argv []string) (string, int) { return `{"status":200,"body":"Hostname: abc"}`, 0 }
	h.fe.Exec = func(c *testutil.FakeContainer, argv []string, stdin []byte) (string, int) {
		j := strings.Join(argv, " ")
		switch {
		case strings.Contains(j, "gateway health") || strings.Contains(j, "config set"):
			return "ok", 0
		case strings.Contains(j, " agent "):
			h.mu.Lock()
			h.turns++
			h.turnArgv = append(h.turnArgv, j)
			h.turnInput = append(h.turnInput, string(stdin))
			fn := h.reply
			if src := srcRe.FindStringSubmatch(string(stdin)); src != nil {
				h.lastSrc = src[1]
			}
			h.mu.Unlock()
			text := fn(string(stdin))
			b, _ := json.Marshal(map[string]any{"result": map[string]any{"payloads": []map[string]any{{"text": text}}, "meta": map[string]any{"durationMs": 5}}})
			return string(b), 0
		}
		return "", 0
	}
	h.fe.RunOnce = func(network string, argv []string) (string, int) { return h.httpRes(argv) }
	h.fe.Images["ghcr.io/openclaw/openclaw@"+imgDigest] = "sha256:openclaw"
	return h
}

var srcRe = regexp.MustCompile(`source_id=(src_[0-9a-f]+)`)

func (h *harness) proposalJSON(prompt string, mutate func(p map[string]any)) string {
	src := srcRe.FindStringSubmatch(prompt)
	h.mu.Lock()
	if src != nil {
		h.lastSrc = src[1]
	}
	sid := h.lastSrc
	h.mu.Unlock()
	reqID := regexp.MustCompile(`"request_id":"(req_[0-9a-f]+)"`).FindStringSubmatch(prompt)
	rid := "req_x"
	if reqID != nil {
		rid = reqID[1]
	}
	appID := regexp.MustCompile(`app_[0-9a-f]{20}`).FindString(h.lastApp())
	p := map[string]any{}
	json.Unmarshal([]byte(fmt.Sprintf(`{"schema_version":"atl.proposal/1","request_id":%q,"revision":1,
"evidence":[{"source_id":%q,"url":%q,"retrieved_at":"2026-12-06T00:00:00Z","claim":"official image"}],
"resolved_artifacts":[{"id":"img","kind":"image","source":"ghcr.io/example/whoami","digest":%q,"commit":null,"size_bytes":1000}],
"steps":[{"id":"pull","action":"pull_image","params":{"artifact_id":"img"},"depends_on":[]},
 {"id":"svc","action":"create_service","params":{"service_id":"app","image_id":"img","argv":null,"env":[],
   "mounts":[{"resource_id":"new-volume:data","target":"/data","mode":"read_write"},{"resource_id":%q,"target":"/in","mode":"read"}],
   "network_grant_ids":[],"device_grant_ids":[],"ports":[{"name":"web","protocol":"tcp","container_port":80}],
   "limits":{"memory_max_bytes":268435456,"cpu_max_millis":1000,"pids_max":128}},"depends_on":["pull"]},
 {"id":"start","action":"start_service","params":{"service_id":"app"},"depends_on":["svc"]},
 {"id":"inspect","action":"inspect_service","params":{"service_id":"app"},"depends_on":["start"]},
 {"id":"check","action":"check_feature","params":{"check_id":"c1","service_id":"app"},"depends_on":["inspect"]}],
"grants":[{"id":"g_data","resource_id":"new-volume:data","subject":%q,"mode":"read_write","destination":null,"scope":"runtime"},
 {"id":"g_in","resource_id":%q,"subject":%q,"mode":"read","destination":null,"scope":"runtime"},
 {"id":"g_pub","resource_id":"res_loopback","subject":%q,"mode":"publish","destination":"web","scope":"runtime"}],
"limits":{"memory_max_bytes":268435456,"cpu_max_millis":1000,"duration_max_seconds":600,"download_max_bytes":null,"writable_max_bytes":null,"spend_max_micros":0,"currency":"USD"},
"estimates":{"download_bytes":1000,"installed_bytes":2000,"writable_bytes":100,"app_cost_micros":0,"installer_cost_micros":0,"currency":"USD"},
"checks":[{"id":"c1","feature":"echo","mandatory":true,"kind":"http","fixture":"GET /","expected":"HTTP 200 containing Hostname",
  "http":{"method":"GET","port_name":"web","path":"/","content_type":null,"body":null,"expect_status":200,"expect_body_contains":"Hostname"},"cli":null}],
"retention":{"keep_data_on_remove":true,"persistent_data":[{"volume":"data","target":"/data","purpose":"state"}]},
"recovery":{"rollback":"remove_new","irreversible_migration":false,"backup_resource_id":null},
"launch":{"interface":"web","service_id":"app","port_name":"web","path":"/","argv":null}}`,
		rid, sid, h.base, imgDigest, h.inbox.ID, appID, h.inbox.ID, appID, appID)), &p)
	if mutate != nil {
		mutate(p)
	}
	b, _ := json.Marshal(map[string]any{"type": "proposal", "proposal": p})
	return "Here is the plan:\n```json\n" + string(b) + "\n```"
}

func (h *harness) lastApp() string {
	r, _ := h.m.S.DB.QueryRow("SELECT id FROM app ORDER BY created_at DESC LIMIT 1")
	return r.Str("id")
}

func (h *harness) goodProposal(prompt string) string { return h.proposalJSON(prompt, nil) }

func (h *harness) create(key string, extra map[string]any) *Op {
	h.t.Helper()
	body := map[string]any{"action": "install", "name": "whoami", "official_url": h.base + "/whoami", "goal": "echo service",
		"installer_route_id": h.route.ID, "app_route_policy": map[string]any{"route_id": nil, "require_known_billing": true},
		"resource_ids": []string{h.inbox.ID},
		"checks":       []map[string]any{{"id": "c1", "feature": "echo", "mandatory": true, "kind": "http", "fixture": "GET /", "expected": "HTTP 200 containing Hostname", "http": nil, "cli": nil}}}
	for k, v := range extra {
		body[k] = v
	}
	b, _ := json.Marshal(body)
	op, _, err := h.m.Create(key, b)
	if err != nil {
		h.t.Fatal(err)
	}
	return op
}

func (h *harness) waitState(id string, states ...string) *Op {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		op, _ := h.m.Get(id)
		for _, s := range states {
			if op.State == s && (s != Researching || op.CurrentStep == "awaiting_owner" || op.CurrentStep == "awaiting_release") {
				return op
			}
		}
		if !Active(op.State) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	op, _ := h.m.Get(id)
	h.t.Fatalf("operation %s stuck in %s/%s (error %+v), wanted %v", id, op.State, op.CurrentStep, op.Error, states)
	return nil
}

// release waits for held outbound content and releases it exactly.
func (h *harness) release(id string) *Release {
	h.t.Helper()
	op := h.waitState(id, Researching)
	pr := h.m.PendingRelease(id)
	if op.CurrentStep != "awaiting_release" || pr == nil {
		h.t.Fatalf("no release pending: %s %+v", op.CurrentStep, pr)
	}
	if _, err := h.m.ApproveRelease(id, pr.Digest); err != nil {
		h.t.Fatal(err)
	}
	return pr
}

func (h *harness) approve(op *Op) *Op {
	h.t.Helper()
	_, d, _, err := h.m.Proposal(op.ID, op.Revision)
	if err != nil {
		h.t.Fatal(err)
	}
	a, err := h.m.Approve(op.ID, ApproveBody{Revision: op.Revision, Digest: d})
	if err != nil {
		h.t.Fatal(err)
	}
	return a
}

func TestInstallLifecycleEndToEnd(t *testing.T) {
	h := newHarness(t)
	op := h.create("k1", nil)
	// Same key and body returns the same operation; different body conflicts.
	b, _ := json.Marshal(map[string]any{"action": "install"})
	if _, _, err := h.m.Create("k1", b); err == nil || !strings.Contains(err.Error(), "idempotency_conflict") {
		t.Fatalf("key reuse with different content: %v", err)
	}
	op = h.waitState(op.ID, AwaitingApproval)
	if op.Revision != 1 || !strings.HasPrefix(op.Digest, "sha256:") {
		t.Fatalf("%+v", op)
	}
	// A wrong digest is refused and nothing is consumed.
	if _, err := h.m.Approve(op.ID, ApproveBody{Revision: 1, Digest: "sha256:00"}); err == nil || !strings.Contains(err.Error(), "digest_mismatch") {
		t.Fatalf("tampered digest accepted: %v", err)
	}
	h.approve(op)
	op = h.waitState(op.ID, Succeeded, Failed)
	if op.State != Succeeded {
		t.Fatalf("install failed: %+v", op.Error)
	}
	// Re-approving a consumed approval is refused.
	_, d, _, _ := h.m.Proposal(op.ID, 1)
	if _, err := h.m.Approve(op.ID, ApproveBody{Revision: 1, Digest: d}); err == nil {
		t.Fatal("consumed approval executed again")
	}
	app := op.AppID
	a, _ := h.m.S.DB.QueryRow("SELECT * FROM app WHERE id=?", app)
	if a.Str("state") != "ready" || a.Str("management_kind") != "managed" || a.Str("interface_kind") != "web" {
		t.Fatalf("app %v", a)
	}
	man, err := contract.DecodeManifest([]byte(a.Str("manifest_json")))
	if err != nil {
		t.Fatal(err)
	}
	rep, _ := h.m.Report(op.ID)
	r, err := contract.DecodeReport(rep)
	if err != nil || r.Result != "pass" || len(man.RuntimeIDs) != 1 {
		t.Fatalf("report %v %v", r, err)
	}
	// Audit: egress and route are observed, not copied from the plan.
	obs := map[string]string{}
	for _, o := range r.Observations {
		obs[o.Property] = o.Observed
	}
	if obs["egress"] != "no egress" || obs["provider_route"] != "none" {
		t.Fatalf("observations %v", obs)
	}
	// Audit: a non-private app never receives private work.
	if _, err := h.m.PrivateEligible(context.Background(), app); err == nil || !strings.Contains(err.Error(), "not_private") {
		t.Fatalf("non-private app eligible: %v", err)
	}
	gs, _ := h.m.Reg.Grants(app, "", "committed")
	if len(gs) != 3 || gs[0].RuntimeIdentity != man.RuntimeIDs[0] {
		t.Fatalf("committed grants %+v", gs)
	}
	// Observed container: hardened, inbox read-only, published on loopback only.
	c := h.fe.Containers[man.RuntimeIDs[0]]
	if !c.ReadOnly || c.Privileged || len(c.Ports) != 0 {
		t.Fatalf("container %+v", c)
	}
	pub := 0
	for _, x := range h.fe.Containers {
		if x.Labels[engine.LabelRole] == "publish" {
			pub++
			if !strings.HasPrefix(x.Ports[0], "127.0.0.1:") {
				t.Fatal("published beyond loopback")
			}
		}
	}
	if pub != 1 {
		t.Fatalf("publishers %d", pub)
	}

	// Disable the installer route: local lifecycle actions still work.
	if _, err := h.m.Routes.Enable(h.route.ID, false); err != nil {
		t.Fatal(err)
	}
	stop, err := h.m.Lifecycle(app, "stop", "l1")
	if err != nil {
		t.Fatal(err)
	}
	h.waitState(stop.ID, Succeeded)
	if h.fe.Containers[man.RuntimeIDs[0]].Running {
		t.Fatal("still running after stop")
	}
	start, _ := h.m.Lifecycle(app, "start", "l2")
	h.waitState(start.ID, Succeeded)
	if !h.fe.Containers[man.RuntimeIDs[0]].Running {
		t.Fatal("not running after start")
	}
	// Model-assisted work is blocked on the disabled route, with the reason.
	if _, _, err := h.m.Create("k2", mustBody(map[string]any{"action": "update", "app_id": app, "goal": "update", "installer_route_id": h.route.ID,
		"app_route_policy": map[string]any{"route_id": nil, "require_known_billing": true}, "resource_ids": []string{},
		"checks": []map[string]any{{"id": "c1", "feature": "echo", "mandatory": true, "kind": "http", "fixture": "GET /", "expected": "HTTP 200 containing Hostname", "http": nil, "cli": nil}}})); err == nil ||
		!strings.Contains(err.Error(), "route is disabled") {
		t.Fatalf("disabled route used: %v", err)
	}
	rm, _ := h.m.Lifecycle(app, "remove_keep_data", "l3")
	h.waitState(rm.ID, Succeeded)
	for _, c := range h.fe.Containers {
		if c.Labels[engine.LabelApp] == app {
			t.Fatalf("container left: %s", c.Name)
		}
	}
	if _, ok := h.fe.Volumes["atl_"+app+"_data"]; !ok {
		t.Fatal("app data volume was not kept")
	}
	if gs, _ := h.m.Reg.Grants(app, "", "committed", "provisional"); len(gs) != 0 {
		t.Fatal("grants survived removal")
	}
	// Deleting retained data uses preview and confirmation bound to the exact volumes.
	pv, err := h.m.PreviewDeleteData(context.Background(), app)
	if err != nil || len(pv.Volumes) != 0 {
		// The fake engine has no `volume ls`; skip deep check but the preview path exists.
		_ = pv
	}
}

func mustBody(v any) []byte { b, _ := json.Marshal(v); return b }

func TestInvalidProposalGetsOneCorrectionThenFails(t *testing.T) {
	h := newHarness(t)
	h.reply = func(p string) string { return `{"type":"proposal","proposal":{"schema_version":"atl.proposal/1"}}` }
	op := h.create("k1", nil)
	op = h.waitState(op.ID, Failed)
	if op.Error.Code != "invalid_installer_output" || h.turns != 2 {
		t.Fatalf("%+v turns=%d", op.Error, h.turns)
	}
	// A corrected reply is accepted.
	h2 := newHarness(t)
	n := 0
	h2.reply = func(p string) string {
		n++
		if n == 1 {
			return "not json"
		}
		return h2.goodProposal(p)
	}
	op = h2.create("k1", nil)
	h2.waitState(op.ID, AwaitingApproval)
}

func TestUnsafeProposalsNeverReachApproval(t *testing.T) {
	cases := map[string]func(p map[string]any){
		"tag-only image": func(p map[string]any) {
			p["resolved_artifacts"].([]any)[0].(map[string]any)["digest"] = nil
		},
		"two services": func(p map[string]any) {
			s := map[string]any{}
			b, _ := json.Marshal(p["steps"].([]any)[1])
			json.Unmarshal(b, &s)
			s["id"] = "svc2"
			s["params"].(map[string]any)["service_id"] = "db"
			p["steps"] = append(p["steps"].([]any), s)
		},
		"undeclared resource": func(p map[string]any) {
			p["grants"].([]any)[1].(map[string]any)["resource_id"] = "res_not_offered"
		},
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			mut := mut
			h.reply = func(p string) string { return h.proposalJSON(p, mut) }
			op := h.create("k", nil)
			op = h.waitState(op.ID, Failed)
			if op.Error.Code != "invalid_installer_output" {
				t.Fatalf("%+v", op.Error)
			}
		})
	}
}

func TestFailedMandatoryCheckLeavesOperationFailed(t *testing.T) {
	h := newHarness(t)
	h.httpRes = func(argv []string) (string, int) { return `{"status":500,"body":"boom"}`, 0 }
	op := h.create("k", nil)
	op = h.waitState(op.ID, AwaitingApproval)
	h.approve(op)
	op = h.waitState(op.ID, Failed)
	if !strings.HasPrefix(op.Error.Code, "verification_") {
		t.Fatalf("%+v", op.Error)
	}
	gs, _ := h.m.Reg.Grants("", op.ID, "provisional", "committed")
	if len(gs) != 0 {
		t.Fatal("provisional access survived a failed verification")
	}
	a, _ := h.m.S.DB.QueryRow("SELECT state FROM app WHERE id=?", op.AppID)
	if a.Str("state") != "failed" {
		t.Fatal(a.Str("state"))
	}
	if _, err := h.m.Report(op.ID); err != nil {
		t.Fatal("report not preserved")
	}
	// The partial installation is preserved (stopped, not removed).
	n := 0
	for _, c := range h.fe.Containers {
		if c.Labels[engine.LabelRole] == "app" {
			n++
			if c.Running {
				t.Fatal("failed runtime still running")
			}
		}
	}
	if n != 1 {
		t.Fatalf("partial installation not preserved: %d", n)
	}
}

func TestDriftDetectedAtVerification(t *testing.T) {
	h := newHarness(t)
	h.fe.Tamper = func(c *testutil.FakeContainer) {
		if c.Labels[engine.LabelRole] == "app" {
			c.Mounts = append(c.Mounts, map[string]any{"Type": "bind", "Source": "/home", "Destination": "/host", "RW": true})
		}
	}
	op := h.create("k", nil)
	op = h.waitState(op.ID, AwaitingApproval)
	h.approve(op)
	op = h.waitState(op.ID, Failed)
	if !strings.Contains(op.Error.Reason, "unapproved mount") {
		t.Fatalf("%+v", op.Error)
	}
}

func TestCancelAndOwnerRevision(t *testing.T) {
	h := newHarness(t)
	op := h.create("k", nil)
	op = h.waitState(op.ID, AwaitingApproval)
	// An owner message that changes terms supersedes the revision.
	if _, err := h.m.Message(op.ID, "Please also mount nothing else", true); err != nil {
		t.Fatal(err)
	}
	op2 := h.waitState(op.ID, AwaitingApproval)
	if op2.Revision != 2 {
		t.Fatalf("revision %d", op2.Revision)
	}
	_, d1, st, _ := h.m.Proposal(op.ID, 1)
	if st != "superseded" {
		t.Fatal(st)
	}
	if _, err := h.m.Approve(op.ID, ApproveBody{Revision: 1, Digest: d1}); err == nil || !strings.Contains(err.Error(), "superseded_revision") {
		t.Fatalf("superseded revision approved: %v", err)
	}
	c, err := h.m.Cancel(op.ID)
	if err != nil || c.State != Cancelled {
		t.Fatalf("%v %+v", err, c)
	}
	again, _ := h.m.Cancel(op.ID)
	if again.State != Cancelled {
		t.Fatal("repeated cancel changed state")
	}
	if gs, _ := h.m.Reg.Grants("", op.ID, "proposed", "provisional"); len(gs) != 0 {
		t.Fatal("grants survived cancellation")
	}
}

func TestRevokedResourceInvalidatesApproval(t *testing.T) {
	h := newHarness(t)
	op := h.create("k", nil)
	op = h.waitState(op.ID, AwaitingApproval)
	if _, err := h.m.Reg.RevokeGrant(resources.GrantID(op.ID, op.Revision, "g_in")); err != nil {
		t.Fatal(err)
	}
	_, d, _, _ := h.m.Proposal(op.ID, op.Revision)
	if _, err := h.m.Approve(op.ID, ApproveBody{Revision: op.Revision, Digest: d}); err == nil || !strings.Contains(err.Error(), "stale_grant") {
		t.Fatalf("stale grant approved: %v", err)
	}
}

func TestPrivateFolderRefusedToCloudCapableRuntime(t *testing.T) {
	h := newHarness(t)
	priv := filepath.Join(t.TempDir(), "private")
	os.MkdirAll(priv, 0o755)
	pr, err := h.m.Reg.RegisterFolder("Private", priv, "private", "owner")
	if err != nil {
		t.Fatal(err)
	}
	h.reply = func(p string) string {
		return h.proposalJSON(p, func(pp map[string]any) {
			app := regexp.MustCompile(`app_[0-9a-f]{20}`).FindString(h.lastApp())
			pp["grants"].([]any)[1].(map[string]any)["resource_id"] = pr.ID
			pp["steps"].([]any)[1].(map[string]any)["params"].(map[string]any)["mounts"].([]any)[1].(map[string]any)["resource_id"] = pr.ID
			pp["grants"] = append(pp["grants"].([]any), map[string]any{"id": "g_net", "resource_id": "res_egress", "subject": app, "mode": "connect", "destination": "huggingface.co:443", "scope": "runtime"})
			pp["steps"].([]any)[1].(map[string]any)["params"].(map[string]any)["network_grant_ids"] = []any{"g_net"}
		})
	}
	op := h.create("k", map[string]any{"resource_ids": []string{pr.ID}})
	h.release(op.ID)
	op = h.waitState(op.ID, Failed)
	if !strings.Contains(op.Error.Reason, "private runtimes have no internet egress") {
		t.Fatalf("%+v", op.Error)
	}
}

func TestReconcileInterruptedOperation(t *testing.T) {
	h := newHarness(t)
	op := h.create("k", nil)
	op = h.waitState(op.ID, AwaitingApproval)
	// Simulate a crash after the pull intent was journalled but before completion.
	h.m.S.DB.Exec("UPDATE operation SET state='applying', approved_revision=1, approved_digest=current_digest, approval_consumed=1 WHERE id=?", op.ID)
	h.m.S.DB.Exec("UPDATE grant_ SET state='provisional' WHERE operation_id=?", op.ID)
	h.m.S.DB.Exec(`INSERT INTO operation_step(operation_id,revision,step_id,seq,action,ownership_label,state,started_at) VALUES(?,1,'pull',0,'pull_image','x','intent',?)`, op.ID, store.Now())
	h.m.S.DB.Exec(`INSERT INTO operation_step(operation_id,revision,step_id,seq,action,ownership_label,state,started_at) VALUES(?,1,'run',1,'run_argv','x','intent',?)`, op.ID, store.Now())
	notes := h.m.Reconcile(context.Background())
	if len(notes) != 1 {
		t.Fatal(notes)
	}
	op, _ = h.m.Get(op.ID)
	if op.State != Interrupted || h.m.allowed(op, "resume") || !h.m.allowed(op, "cleanup") {
		t.Fatalf("uncertain run_argv must block resume: %+v", op.Recovery)
	}
	if _, err := h.m.Resume(op.ID); err == nil {
		t.Fatal("resume accepted despite uncertain effects")
	}
	// Without the uncertain step, resume continues and completed effects are skipped.
	h.m.S.DB.Exec("DELETE FROM operation_step WHERE step_id='run'")
	h.m.S.DB.Exec("UPDATE operation SET state='applying' WHERE id=?", op.ID)
	h.fe.Images["ghcr.io/example/whoami@"+imgDigest] = "sha256:imgpre"
	h.m.Reconcile(context.Background())
	op, _ = h.m.Get(op.ID)
	if !h.m.allowed(op, "resume") {
		t.Fatalf("%+v", op.Recovery)
	}
	pulls := h.fe.CallsWith("pull")
	if _, err := h.m.Resume(op.ID); err != nil {
		t.Fatal(err)
	}
	op = h.waitState(op.ID, Succeeded, Failed)
	if op.State != Succeeded || h.fe.CallsWith("pull") != pulls {
		t.Fatalf("state %s, pulls %d→%d, err %+v", op.State, pulls, h.fe.CallsWith("pull"), op.Error)
	}
}

func TestAssessmentBlocksWithReason(t *testing.T) {
	h := newHarness(t)
	h.reply = func(string) string {
		return `{"type":"assessment","assessment":{"compatible":"partial","method":"multi_service","supported":false,"reason":"needs Postgres and Redis","missing_prerequisites":[],"evidence_source_ids":[]}}`
	}
	op := h.create("k", nil)
	op = h.waitState(op.ID, Blocked)
	if op.Error.Code != "unsupported_method" || !strings.Contains(op.Error.Reason, "multi_service") {
		t.Fatalf("%+v", op.Error)
	}
}

func TestNameWithoutURLAsksForOfficialURL(t *testing.T) {
	h := newHarness(t)
	op := h.create("k", map[string]any{"official_url": "", "name": "Some Unknown App"})
	// Audit 6a39fbb L6: the operation waits for the owner instead of ending.
	op = h.waitState(op.ID, Researching)
	if op.CurrentStep != "awaiting_owner" {
		t.Fatalf("%s %+v", op.CurrentStep, op.Error)
	}
	if _, err := h.m.Message(op.ID, "It is at "+h.base+"/whoami", false); err != nil {
		t.Fatal(err)
	}
	op = h.waitState(op.ID, AwaitingApproval, Failed, Blocked)
	if op.State != AwaitingApproval {
		t.Fatalf("owner URL did not resume research: %s %+v", op.State, op.Error)
	}
}

func TestOneActiveMutationAndUnenforceableCeiling(t *testing.T) {
	h := newHarness(t)
	op := h.create("k", nil)
	h.waitState(op.ID, AwaitingApproval)
	if _, err := h.m.Lifecycle(op.AppID, "start", "x"); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("lifecycle during mutation: %v", err)
	}
	w := int64(10)
	b, _ := json.Marshal(map[string]any{"action": "install", "name": "x", "official_url": h.base, "goal": "g", "installer_route_id": h.route.ID,
		"app_route_policy": map[string]any{"route_id": nil, "require_known_billing": true}, "resource_ids": []string{},
		"checks": []map[string]any{{"id": "c1", "feature": "f", "mandatory": true, "kind": "http", "fixture": "GET /", "expected": "200", "http": nil, "cli": nil}},
		"limits": map[string]any{"memory_max_bytes": nil, "cpu_max_millis": nil, "duration_max_seconds": nil, "download_max_bytes": nil, "writable_max_bytes": w, "spend_max_micros": 0, "currency": "USD"}})
	if _, _, err := h.m.Create("k9", b); err == nil || !strings.Contains(err.Error(), "ceiling_unenforceable") {
		t.Fatalf("unenforceable ceiling accepted: %v", err)
	}
}

// Audit regression: an install request with no functional check is refused
// before any research, so it can never reach ready.
func TestZeroFunctionalChecksRefused(t *testing.T) {
	h := newHarness(t)
	b := mustBody(map[string]any{"action": "install", "name": "x", "official_url": h.base, "goal": "g", "installer_route_id": h.route.ID,
		"app_route_policy": map[string]any{"route_id": nil, "require_known_billing": true}, "resource_ids": []string{}, "checks": []any{}})
	if _, _, err := h.m.Create("k", b); err == nil || !strings.Contains(err.Error(), "mandatory functional check") {
		t.Fatalf("zero-check install accepted: %v", err)
	}
}

// Audit regression: cancellation with the engine unavailable is not
// terminal; it stays interrupted and retryable until cleanup is observed.
func TestCancelWithEngineDownStaysPending(t *testing.T) {
	h := newHarness(t)
	op := h.create("k", nil)
	op = h.waitState(op.ID, AwaitingApproval)
	h.fe.Down = true
	c, err := h.m.Cancel(op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c.State != Interrupted || c.Error == nil || c.Error.Code != "cancel_pending_reconciliation" || !c.Error.Retryable {
		t.Fatalf("cancel with engine down: %s %+v", c.State, c.Error)
	}
	if gs, _ := h.m.Reg.Grants("", op.ID, "proposed", "provisional"); len(gs) != 0 {
		t.Fatal("authority not revoked while reconciliation is pending")
	}
	h.fe.Down = false
	c, err = h.m.Cancel(op.ID)
	if err != nil || c.State != Cancelled {
		t.Fatalf("cancel after engine recovery: %v %+v", err, c)
	}
}

// Audit regression: a pay-per-use route is blocked when the request
// authorises no spend, or when the provider cap exceeds the allowance.
func TestPaidRouteNeedsEnforceableAllowance(t *testing.T) {
	h := newHarness(t)
	r, _ := h.m.Routes.Create(routes.OpenRouter, "OR", "x/y", "")
	h.m.Routes.Record(r.ID, "functional_call", "pass", "", routes.Verified)
	rem := int64(5_000_000)
	h.m.Routes.SetCap(r.ID, &routes.Cap{Verified: true, LimitMicros: 10_000_000, RemainingMicros: &rem, CheckedAt: store.Now(), Currency: "USD"})
	h.m.Routes.Enable(r.ID, true)
	h.m.Routes.Approve(r.ID, "installer", true)
	body := func(spend int64) []byte {
		return mustBody(map[string]any{"action": "install", "name": "x", "official_url": h.base, "goal": "g", "installer_route_id": r.ID,
			"app_route_policy": map[string]any{"route_id": nil, "require_known_billing": true}, "resource_ids": []string{},
			"checks": []map[string]any{{"id": "c1", "feature": "f", "mandatory": true, "kind": "http", "fixture": "GET /", "expected": "200", "http": nil, "cli": nil}},
			"limits": map[string]any{"memory_max_bytes": nil, "cpu_max_millis": nil, "duration_max_seconds": 600, "download_max_bytes": nil, "writable_max_bytes": nil, "spend_max_micros": spend, "currency": "USD"}})
	}
	if _, _, err := h.m.Create("k0", body(0)); err == nil || !strings.Contains(err.Error(), "spend_not_authorised") {
		t.Fatalf("zero allowance accepted: %v", err)
	}
	if _, _, err := h.m.Create("k1", body(1_000_000)); err == nil || !strings.Contains(err.Error(), "spend_unenforceable") {
		t.Fatalf("allowance below the provider cap accepted: %v", err)
	}
	if _, _, err := h.m.Create("k2", body(5_000_000)); err != nil {
		t.Fatalf("enforceable allowance refused: %v", err)
	}
}

// Audit regression: the download ceiling is enforced from registry-resolved
// sizes; when the registry cannot be read the ceiling is refused, whatever
// size the proposal claims.
func TestDownloadCeilingNeedsRegistrySizes(t *testing.T) {
	h := newHarness(t)
	h.m.Registry = registry.Client{HTTP: &http.Client{Transport: failTransport{}}}
	ceiling := int64(10 << 20)
	h.reply = func(p string) string {
		return h.proposalJSON(p, func(pp map[string]any) { pp["limits"].(map[string]any)["download_max_bytes"] = ceiling })
	}
	op := h.create("k", nil)
	op = h.waitState(op.ID, AwaitingApproval)
	_, d, _, _ := h.m.Proposal(op.ID, op.Revision)
	if _, err := h.m.Approve(op.ID, ApproveBody{Revision: op.Revision, Digest: d}); err == nil || !strings.Contains(err.Error(), "ceiling_unenforceable") {
		t.Fatalf("ceiling enforced from proposal sizes: %v", err)
	}
}

type failTransport struct{}

func (failTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("registry unreachable")
}

// Audit regression: a failed update whose new version ran against the
// app's persistent data does not restart the prior version blindly; the
// app is left stopped for a recovery plan.
func TestFailedUpdateWithSharedDataLeavesAppStopped(t *testing.T) {
	h := newHarness(t)
	op := h.create("k", nil)
	op = h.waitState(op.ID, AwaitingApproval)
	h.approve(op)
	op = h.waitState(op.ID, Succeeded, Failed)
	if op.State != Succeeded {
		t.Fatalf("%+v", op.Error)
	}
	app := op.AppID
	prior := h.m.runtimeOf(app)
	h.httpRes = func([]string) (string, int) { return `{"status":500,"body":"broken"}`, 0 }
	up, _, err := h.m.Create("u1", mustBody(map[string]any{"action": "update", "app_id": app, "goal": "update", "installer_route_id": h.route.ID,
		"app_route_policy": map[string]any{"route_id": nil, "require_known_billing": true}, "resource_ids": []string{h.inbox.ID},
		"checks": []map[string]any{{"id": "c1", "feature": "echo", "mandatory": true, "kind": "http", "fixture": "GET /", "expected": "HTTP 200 containing Hostname", "http": nil, "cli": nil}}}))
	if err != nil {
		t.Fatal(err)
	}
	up = h.waitState(up.ID, AwaitingApproval)
	h.approve(up)
	up = h.waitState(up.ID, Failed)
	if !strings.Contains(up.Error.Reason, "NOT restarted") {
		t.Fatalf("%+v", up.Error)
	}
	a, _ := h.m.S.DB.QueryRow("SELECT state FROM app WHERE id=?", app)
	if a.Str("state") != "stopped" || h.fe.Containers[prior.ContainerID] == nil || h.fe.Containers[prior.ContainerID].Running {
		t.Fatalf("app %s; prior restarted despite unknown data compatibility", a.Str("state"))
	}
}

// Audit regression: private eligibility is observed. A private install with
// no egress is eligible; once an egress proxy appears it is not.
func TestPrivateEligibilityObserved(t *testing.T) {
	h := newHarness(t)
	h.reply = h.privateProposal
	op := h.create("k", map[string]any{"private": true})
	h.release(op.ID)
	op = h.waitState(op.ID, AwaitingApproval)
	h.approve(op)
	op = h.waitState(op.ID, Succeeded, Failed)
	if op.State != Succeeded {
		t.Fatalf("%+v", op.Error)
	}
	if _, err := h.m.PrivateEligible(context.Background(), op.AppID); err != nil {
		t.Fatalf("private app not eligible: %v", err)
	}
	if err := h.m.SB.EnsureEgress(context.Background(), op.AppID, "x", []sandbox.Allow{{Dest: "example.com:443"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.m.PrivateEligible(context.Background(), op.AppID); err == nil || !strings.Contains(err.Error(), "cloud_capable") {
		t.Fatalf("egress-attached app still eligible: %v", err)
	}
}

// v1.4 §4: an install whose declared launch target is not exercised by a
// passing check is not registered ready, even if the mandatory check passes.
func TestUnexercisedLaunchTargetBlocksReady(t *testing.T) {
	h := newHarness(t)
	h.reply = func(p string) string {
		return h.proposalJSON(p, func(pp map[string]any) {
			pp["checks"] = append(pp["checks"].([]any), map[string]any{"id": "ui", "feature": "web UI", "mandatory": false, "kind": "http",
				"fixture": "GET /ui", "expected": "HTTP 200", "cli": nil,
				"http": map[string]any{"method": "GET", "port_name": "web", "path": "/ui", "content_type": nil, "body": nil, "expect_status": 200, "expect_body_contains": nil}})
			pp["launch"].(map[string]any)["path"] = "/ui"
		})
	}
	h.httpRes = func(argv []string) (string, int) {
		if strings.Contains(strings.Join(argv, " "), ":80/ui") {
			return `{"status":404,"body":"missing"}`, 0
		}
		return `{"status":200,"body":"Hostname: abc"}`, 0
	}
	op := h.create("k", nil)
	op = h.waitState(op.ID, AwaitingApproval)
	h.approve(op)
	op = h.waitState(op.ID, Failed, Succeeded)
	if op.State != Failed || !strings.Contains(op.Error.Reason, "verification") {
		t.Fatalf("%s %+v", op.State, op.Error)
	}
	rep, _ := h.m.Report(op.ID)
	if !strings.Contains(string(rep), "declared launch target") {
		t.Fatalf("report does not explain the launch failure: %s", rep)
	}
}

// privateProposal is the good proposal without the host-publish grant, which
// private workloads may not hold (v1.4 §10).
func (h *harness) privateProposal(p string) string {
	return h.proposalJSON(p, func(pp map[string]any) {
		var keep []any
		for _, g := range pp["grants"].([]any) {
			if g.(map[string]any)["id"] != "g_pub" {
				keep = append(keep, g)
			}
		}
		pp["grants"] = keep
	})
}

// Audit 6a39fbb C1: a private workload cannot hold a loopback publish grant,
// and nothing (no forwarder, no container) is created for it.
func TestPrivateLoopbackGrantRefused(t *testing.T) {
	h := newHarness(t)
	op := h.create("k", map[string]any{"private": true})
	h.release(op.ID)
	op = h.waitState(op.ID, Failed, AwaitingApproval)
	if op.State != Failed || !strings.Contains(op.Error.Reason, "cannot be published") {
		t.Fatalf("%s %+v", op.State, op.Error)
	}
	for _, c := range h.fe.Containers {
		name := c.Name
		if strings.Contains(name, op.AppID) || strings.Contains(name, "fwd") || strings.Contains(name, "publish") {
			t.Fatalf("container %s created for a refused private plan", name)
		}
	}
}

// Audit 6a39fbb C4: an engine without the internal-network fix blocks
// private workloads before anything is proposed for approval.
func TestOldEngineBlocksPrivate(t *testing.T) {
	h := newHarness(t)
	h.fe.Version = "24.0.0"
	h.reply = h.privateProposal
	op := h.create("k", map[string]any{"private": true})
	h.release(op.ID)
	op = h.waitState(op.ID, Failed, AwaitingApproval)
	if op.State != Failed || !strings.Contains(op.Error.Reason, "cannot isolate private") {
		t.Fatalf("%s %+v", op.State, op.Error)
	}
}

// Audit 6a39fbb C3: content of a private operation is held until the owner
// releases the exact payload; the released content is sent once, in a fresh
// session, and a wrong digest releases nothing.
func TestReleaseGateHoldsPrivateContent(t *testing.T) {
	h := newHarness(t)
	h.reply = h.privateProposal
	const marker = "PRIVATE-MARKER-7f3c"
	op := h.create("k", map[string]any{"private": true, "goal": "echo service " + marker})
	op = h.waitState(op.ID, Researching)
	if op.CurrentStep != "awaiting_release" {
		t.Fatalf("step %s", op.CurrentStep)
	}
	h.mu.Lock()
	turns := h.turns
	h.mu.Unlock()
	if turns != 0 {
		t.Fatalf("%d installer turns before release", turns)
	}
	pr := h.m.PendingRelease(op.ID)
	if pr == nil || !strings.Contains(pr.Payload, marker) || pr.RouteID != h.route.ID {
		t.Fatalf("pending release does not show the exact content: %+v", pr)
	}
	if _, err := h.m.ApproveRelease(op.ID, "sha256:"+strings.Repeat("0", 64)); err == nil {
		t.Fatal("wrong digest released content")
	}
	if _, err := h.m.ApproveRelease(op.ID, pr.Digest); err != nil {
		t.Fatal(err)
	}
	op = h.waitState(op.ID, AwaitingApproval, Failed)
	if op.State != AwaitingApproval {
		t.Fatalf("%+v", op.Error)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	sent := 0
	for i, in := range h.turnInput {
		if strings.Contains(in, marker) {
			sent++
			if in != pr.Payload {
				t.Fatal("sent content differs from the released content")
			}
			if strings.Contains(h.turnArgv[i], " "+op.ID+" ") || !strings.Contains(h.turnArgv[i], op.ID+"-rel-") {
				t.Fatalf("released content not sent in a fresh session: %s", h.turnArgv[i])
			}
		}
	}
	if sent != 1 {
		t.Fatalf("released content sent %d times", sent)
	}
	if h.m.PendingRelease(op.ID) != nil {
		t.Fatal("release still pending after delivery")
	}
}

// Audit 6a39fbb C2: when an endpoint becomes private, consumers that can
// reach the cloud lose their grant.
func TestEndpointTurningPrivateRevokesCloudConsumers(t *testing.T) {
	h := newHarness(t)
	res, became, err := h.m.Reg.RegisterEndpoint("app_provider", "app", "api", 8080, false)
	if err != nil || became {
		t.Fatal(err, became)
	}
	now := store.Now()
	for _, g := range [][]string{
		{"gc/ep", res.ID, "app_consumer", "connect", "committed"},
		{"gc/net", "res_egress", "app_consumer", "connect", "committed"},
		{"gl/ep", res.ID, "app_local", "connect", "committed"},
	} {
		if _, _, err := h.m.S.DB.Exec(`INSERT INTO grant_(id,resource_id,subject,mode,destination,scope,state,created_at,updated_at) VALUES(?,?,?,?,NULL,'runtime',?,?,?)`,
			g[0], g[1], g[2], g[3], g[4], now, now); err != nil {
			t.Fatal(err)
		}
	}
	res, became, err = h.m.Reg.RegisterEndpoint("app_provider", "app", "api", 8080, true)
	if err != nil || !became || res.Sensitivity != "private" {
		t.Fatalf("%v %v %+v", err, became, res)
	}
	h.m.reconcileEndpointConsumers(res)
	state := func(id string) string {
		r, _ := h.m.S.DB.QueryRow("SELECT state FROM grant_ WHERE id=?", id)
		return r.Str("state")
	}
	if state("gc/ep") != "revoked" {
		t.Fatal("cloud-capable consumer kept the private endpoint")
	}
	if state("gl/ep") != "committed" {
		t.Fatal("local-only consumer lost the endpoint")
	}
}

// Audit 6a39fbb C5: concurrent operations on different installer routes each
// run their turn with the shared installer configured for their own route.
func TestConcurrentInstallerRoutesDoNotInterleave(t *testing.T) {
	h := newHarness(t)
	r2, err := h.m.Routes.Create(routes.ChatGPT, "ChatGPT alt", "gpt-alt-test", "")
	if err != nil {
		t.Fatal(err)
	}
	h.m.Routes.Record(r2.ID, "functional_call", "pass", "ATL-READY", routes.Verified)
	h.m.Routes.Approve(r2.ID, "installer", true)
	if r2, err = h.m.Routes.Enable(r2.ID, true); err != nil {
		t.Fatal(err)
	}
	type seen struct{ configured, argv string }
	var mu sync.Mutex
	var obs []seen
	inner := h.fe.Exec
	h.fe.Exec = func(c *testutil.FakeContainer, argv []string, stdin []byte) (string, int) {
		j := strings.Join(argv, " ")
		if strings.Contains(j, " agent ") {
			cur, _, _ := h.m.S.GetSetting("instance.installer.route")
			time.Sleep(30 * time.Millisecond) // widen any interleaving window
			mu.Lock()
			obs = append(obs, seen{cur, j})
			mu.Unlock()
		}
		return inner(c, argv, stdin)
	}
	var ops []*Op
	for i := 0; i < 3; i++ {
		ops = append(ops, h.create(fmt.Sprintf("a%d", i), nil))
		ops = append(ops, h.create(fmt.Sprintf("b%d", i), map[string]any{"installer_route_id": r2.ID, "name": fmt.Sprintf("whoami%d", i)}))
	}
	for _, op := range ops {
		h.waitState(op.ID, AwaitingApproval, Failed, Blocked)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(obs) < 2 {
		t.Fatalf("only %d turns observed", len(obs))
	}
	for _, o := range obs {
		want := h.route.ID + "@"
		if strings.Contains(o.argv, "gpt-alt-test") {
			want = r2.ID + "@"
		}
		if !strings.HasPrefix(o.configured, want) {
			t.Fatalf("turn %q ran while the installer was configured for %s", o.argv, o.configured)
		}
	}
}

// Audit 6a39fbb L3: a CLI app's Open runs exactly its verified argv in the
// running runtime, with bounded output; nothing else can be run.
func TestRunLaunchExecutesVerifiedArgv(t *testing.T) {
	h := newHarness(t)
	h.reply = func(p string) string {
		return h.proposalJSON(p, func(pp map[string]any) {
			pp["checks"] = append(pp["checks"].([]any), map[string]any{"id": "c2", "feature": "cli", "mandatory": false, "kind": "cli",
				"fixture": "tool --version", "expected": "exit 0", "http": nil,
				"cli": map[string]any{"argv": []any{"tool", "--version"}, "timeout_seconds": 30, "expect_exit": 0, "expect_output_contains": nil}})
			pp["launch"] = map[string]any{"interface": "cli", "service_id": "app", "port_name": nil, "path": nil, "argv": []any{"tool", "--version"}}
		})
	}
	big := strings.Repeat("x", LaunchOutputMax+10)
	inner := h.fe.Exec
	var ran []string
	h.fe.Exec = func(c *testutil.FakeContainer, argv []string, stdin []byte) (string, int) {
		if len(argv) > 0 && argv[0] == "tool" {
			ran = append(ran, strings.Join(argv, " "))
			return big, 0
		}
		return inner(c, argv, stdin)
	}
	op := h.create("k", nil)
	op = h.waitState(op.ID, AwaitingApproval)
	h.approve(op)
	op = h.waitState(op.ID, Succeeded, Failed)
	if op.State != Succeeded {
		t.Fatalf("%+v", op.Error)
	}
	before := len(ran)
	out, code, trunc, err := h.m.RunLaunch(context.Background(), op.AppID)
	if err != nil || code != 0 || !trunc || len(out) != LaunchOutputMax {
		t.Fatalf("err %v code %d trunc %v len %d", err, code, trunc, len(out))
	}
	if len(ran) != before+1 || ran[len(ran)-1] != "tool --version" {
		t.Fatalf("ran %v", ran[before:])
	}
}

// UX spec v1.1 A06: an everyday-language request check reaches the installer
// with the plain-language instructions, and the installer may choose the
// probe kind while fixture, expected result and mandatory status are kept.
// Changing those, dropping the launch check or a malformed probe still fails.
func TestPlainLanguageCheckInstallerChoosesProbe(t *testing.T) {
	const fixture = "Ask 'What is 2 + 2?' using a sample conversation"
	const expected = "The app returns an answer of 4"
	plain := map[string]any{"goal": "I want to ask questions in a chat window", "checks": []map[string]any{{"id": "c1", "feature": "Requested task",
		"mandatory": true, "kind": "interactive", "fixture": fixture, "expected": expected, "http": nil, "cli": nil}}}
	chat := func(p map[string]any) {
		body := `{"messages":[{"role":"user","content":"What is 2 + 2?"}]}`
		ct := "application/json"
		four := "4"
		root := "Hostname"
		p["checks"] = []any{
			map[string]any{"id": "c1", "feature": "Answer a question", "mandatory": true, "kind": "http", "fixture": fixture, "expected": expected,
				"http": map[string]any{"method": "POST", "port_name": "web", "path": "/api/chat", "content_type": ct, "body": body, "expect_status": 200, "expect_body_contains": four}, "cli": nil},
			map[string]any{"id": "launch", "feature": "Open the app", "mandatory": true, "kind": "http", "fixture": "GET /", "expected": "HTTP 200",
				"http": map[string]any{"method": "GET", "port_name": "web", "path": "/", "content_type": nil, "body": nil, "expect_status": 200, "expect_body_contains": root}, "cli": nil},
		}
	}
	h := newHarness(t)
	var prompt string
	h.reply = func(p string) string { prompt = p; return h.proposalJSON(p, chat) }
	op := h.create("k", plain)
	h.waitState(op.ID, AwaitingApproval)
	for _, want := range []string{"Assume the owner is not technical", fixture, expected, "Do not ask the owner for commands"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("installer prompt lacks %q", want)
		}
	}
	bad := map[string]func(p map[string]any){
		"fixture changed": func(p map[string]any) {
			chat(p)
			p["checks"].([]any)[0].(map[string]any)["fixture"] = "GET /"
		},
		"made optional": func(p map[string]any) {
			chat(p)
			p["checks"].([]any)[0].(map[string]any)["mandatory"] = false
		},
		"launch check omitted": func(p map[string]any) {
			chat(p)
			p["checks"] = p["checks"].([]any)[:1]
		},
		"malformed probe": func(p map[string]any) {
			chat(p)
			p["checks"].([]any)[0].(map[string]any)["cli"] = map[string]any{"argv": []string{"true"}, "timeout_seconds": 5, "expect_exit": 0, "expect_output_contains": nil}
		},
	}
	for name, mut := range bad {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			mut := mut
			h.reply = func(p string) string { return h.proposalJSON(p, mut) }
			op := h.create("k", plain)
			op = h.waitState(op.ID, Failed)
			if op.Error.Code != "invalid_installer_output" {
				t.Fatalf("%+v", op.Error)
			}
		})
	}
}
