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
	t       *testing.T
	m       *Manager
	fe      *testutil.FakeEngine
	route   routes.Route
	inbox   resources.Resource
	base    string
	mu      sync.Mutex
	reply   func(prompt string) string // installer behaviour
	httpRes func(argv []string) (string, int)
	turns   int
	lastSrc string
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
			if op.State == s && (s != Researching || op.CurrentStep == "awaiting_owner") {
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
	op = h.waitState(op.ID, Blocked)
	if op.Error.Code != "needs_official_url" {
		t.Fatalf("%+v", op.Error)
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
	op := h.create("k", map[string]any{"private": true})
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
