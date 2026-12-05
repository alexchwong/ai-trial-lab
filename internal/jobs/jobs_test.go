package jobs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/config"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/folders"
	"github.com/alexchwong/ai-trial-lab/internal/host"
	"github.com/alexchwong/ai-trial-lab/internal/models"
	"github.com/alexchwong/ai-trial-lab/internal/recipe"
	"github.com/alexchwong/ai-trial-lab/internal/registry"
	"github.com/alexchwong/ai-trial-lab/internal/secrets"
	"github.com/alexchwong/ai-trial-lab/internal/store"
	"github.com/alexchwong/ai-trial-lab/internal/testutil"
)

var dg = "sha256:" + strings.Repeat("b", 64)

type fakeResolver struct{ bytes int64 }

func (f fakeResolver) Resolve(_ context.Context, ref registry.Ref, _, _ string) (registry.Resolution, error) {
	return registry.Resolution{IndexDigest: dg, CompressedBytes: f.bytes}, nil
}

func webRecipe() *recipe.Recipe {
	return &recipe.Recipe{Schema: recipe.SchemaID, ID: "web", Name: "Web", Version: "1",
		Publisher: recipe.Publisher{Name: "x", URL: "https://x.example"}, Sources: []recipe.Source{{URL: "https://x.example", Kind: "docs"}},
		InstallKind: recipe.KindContainer, Profiles: []string{"cloud"}, Platforms: []recipe.Platform{{OS: "linux", Arch: "amd64"}},
		Features:  []recipe.Feature{{ID: "run", Routes: []string{"none", "openrouter"}}},
		Routes:    []recipe.Route{{ID: "none", Provider: "none", Billing: "none", Mechanism: "x"}, {ID: "openrouter", Provider: "openrouter", Billing: "capped_api", Mechanism: "x"}},
		UI:        recipe.UI{Type: "browser", Service: "web", Port: 80, Path: "/"},
		Artifacts: []recipe.Artifact{{Kind: "oci", Ref: "example.org/web:1", Verification: "oci_digest"}},
		Services:  []recipe.Service{{Name: "web", Artifact: 0, Ports: []recipe.Port{{Container: 80}}}},
		Mounts:    []recipe.Mount{{Folder: "app_inbox", Target: "/in", Access: "read"}, {Folder: "app_outbox", Target: "/out", Access: "read_write"}},
		ManagedPaths: []recipe.ManagedPath{{Name: "data", Target: "/data", Kind: "app_data"}},
		FunctionalTest: &recipe.Check{Kind: "exec", Service: "web", Exec: []string{"true"}, ExpectBody: "ok"},
		Retention:  recipe.Retention{Outputs: "keep", AppData: "keep"},
		Provenance: recipe.Provenance{GeneratedBy: "curated", Reviewed: true}}
}

type env struct {
	x  *Executor
	fd *testutil.FakeDocker
	rs map[string]*recipe.Recipe
}

func setup(t *testing.T, size int64) *env {
	t.Setenv("AILAB_HOME", t.TempDir())
	p, _ := config.Resolve()
	if err := p.Ensure(); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(p.DB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	fm := &folders.Manager{S: s, Paths: p}
	if err := fm.EnsureDefaults(); err != nil {
		t.Fatal(err)
	}
	fd := testutil.NewFakeDocker()
	rs := map[string]*recipe.Recipe{"web": webRecipe()}
	x := &Executor{S: s, Eng: engine.Engine{R: fd}, Paths: p, Folders: fm, Secrets: &secrets.Store{Path: p.Secrets},
		Models: &models.Inventory{S: s, ManagedDir: p.Models}, Bus: &Bus{}, Resolver: fakeResolver{size}, HelperImage: "ailab/helper:test",
		Recipes: func(id string) (*recipe.Recipe, error) {
			if r, ok := rs[id]; ok {
				return r, nil
			}
			return nil, fmt.Errorf("no recipe %s", id)
		},
		HostCaps:   func() host.Capabilities { return host.Capabilities{OS: "linux", Arch: "amd64", DataFreeMiB: 100000} },
		MgmtOrigin: func() string { return "http://lab.localhost:1" }}
	t.Cleanup(x.Wait)
	return &env{x, fd, rs}
}

func (e *env) install(t *testing.T) (string, string) {
	p, err := e.x.PlanInstall(context.Background(), PlanRequest{RecipeID: "web", Profile: "cloud", Route: "none", RequestedBy: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	op, err := e.x.Approve(p.ID, 1, "k-"+p.ID, "owner")
	if err != nil {
		t.Fatal(err)
	}
	e.x.Wait()
	return p.ID, op
}

func opState(t *testing.T, x *Executor, id string) (string, string) {
	r, err := x.S.DB.QueryRow("SELECT state, error FROM operation WHERE id=?", id)
	if err != nil {
		t.Fatal(err)
	}
	return r.Str("state"), r.Str("error")
}

func TestInstallFlow(t *testing.T) {
	e := setup(t, 50<<20)
	planID, op := e.install(t)
	if st, msg := opState(t, e.x, op); st != "succeeded" {
		t.Fatalf("operation %s: %s", st, msg)
	}
	steps, _ := e.x.S.DB.Query("SELECT name, state FROM operation_step WHERE operation_id=? ORDER BY seq", op)
	var names []string
	for _, s := range steps {
		if s.Str("state") != "done" {
			t.Fatalf("step %s %s", s.Str("name"), s.Str("state"))
		}
		names = append(names, s.Str("name"))
	}
	want := "register validate_host stage_verify create_start verify_mounts functional_test ready"
	if strings.Join(names, " ") != want {
		t.Fatalf("steps %v", names)
	}
	if !e.fd.Called("pull", "--quiet", "example.org/web@"+dg) {
		t.Fatal("image not pulled by digest")
	}
	a, _ := e.x.S.DB.QueryRow("SELECT state, ui_url FROM app WHERE id='web'")
	if a.Str("state") != "ready" || !strings.HasPrefix(a.Str("ui_url"), "http://app-web.localhost:") {
		t.Fatal(a)
	}
	g, _ := e.x.S.DB.Query("SELECT state FROM grant_ WHERE app_id='web'")
	for _, r := range g {
		if r.Str("state") != "applied" {
			t.Fatal("grant not confirmed")
		}
	}
	v, _ := e.x.S.DB.QueryRow("SELECT result FROM verification WHERE app_id='web'")
	if v.Str("result") != "pass" {
		t.Fatal(v)
	}
	if _, st, _, _ := e.x.GetPlan(planID); st != "applied" {
		t.Fatal(st)
	}
}

func TestApprovalRules(t *testing.T) {
	e := setup(t, 50<<20)
	p, _ := e.x.PlanInstall(context.Background(), PlanRequest{RecipeID: "web", Profile: "cloud", Route: "none", RequestedBy: "agent"})
	if _, err := e.x.Approve(p.ID, 1, "", "agent"); err == nil {
		t.Fatal("agent approved its own plan")
	}
	if _, err := e.x.Approve(p.ID, 7, "", "owner"); !errors.Is(err, store.ErrStale) {
		t.Fatalf("stale version accepted: %v", err)
	}
	op1, err := e.x.Approve(p.ID, 1, "idem", "owner")
	if err != nil {
		t.Fatal(err)
	}
	op2, err := e.x.Approve(p.ID, 1, "idem", "owner")
	if err != nil || op1 != op2 {
		t.Fatalf("repeated approval applied twice: %s %s %v", op1, op2, err)
	}
	e.x.Wait()
	op3, _ := e.x.Approve(p.ID, 2, "", "owner")
	if op3 != op1 {
		t.Fatal("approving an applied plan created a new operation")
	}
	n, _ := e.x.S.DB.QueryRow("SELECT COUNT(*) AS n FROM operation")
	if n.Int("n") != 1 {
		t.Fatal("more than one operation")
	}
}

func TestSupersededPlanRefused(t *testing.T) {
	e := setup(t, 1)
	p1, _ := e.x.PlanInstall(context.Background(), PlanRequest{RecipeID: "web", Route: "none"})
	p2, _ := e.x.PlanInstall(context.Background(), PlanRequest{RecipeID: "web", Route: "none"})
	if _, err := e.x.Approve(p1.ID, 1, "", "owner"); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("superseded plan approved: %v", err)
	}
	_ = e.x.Cancel(p2.ID)
}

func TestTamperedPlanBodyRefused(t *testing.T) {
	e := setup(t, 1)
	p, _ := e.x.PlanInstall(context.Background(), PlanRequest{RecipeID: "web", Route: "none"})
	_, _, _ = e.x.S.DB.Exec(`UPDATE install_plan SET body_json=replace(body_json,'"access":"read"','"access":"read_write"') WHERE id=?`, p.ID)
	if _, err := e.x.Approve(p.ID, 1, "", "owner"); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("tampered plan approved: %v", err)
	}
}

func TestUnknownSizeNeedsBudget(t *testing.T) {
	e := setup(t, 0)
	e.x.Resolver = nil
	e.rs["web"].Artifacts[0].Digest = dg // pinned, size unknown
	p, err := e.x.PlanInstall(context.Background(), PlanRequest{RecipeID: "web", Route: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.x.Approve(p.ID, 1, "", "owner"); err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("unknown size approved without budget: %v", err)
	}
}

func TestPaidRouteNeedsVerifiedCap(t *testing.T) {
	e := setup(t, 1)
	if _, err := e.x.PlanInstall(context.Background(), PlanRequest{RecipeID: "web", Route: "openrouter"}); err == nil {
		t.Fatal("OpenRouter planned without an enabled, capped key")
	}
	_, _, _ = e.x.S.DB.Exec(`INSERT INTO provider_route(id,app_id,provider,kind,state,enabled,cap_json,updated_at) VALUES('o','web','openrouter','openrouter','connected',1,'{"verified":false}','x')`)
	if _, err := e.x.PlanInstall(context.Background(), PlanRequest{RecipeID: "web", Route: "openrouter"}); err == nil {
		t.Fatal("OpenRouter planned with an unverified cap")
	}
	_, _, _ = e.x.S.DB.Exec(`UPDATE provider_route SET cap_json='{"verified":true}' WHERE id='o'`)
	if _, err := e.x.PlanInstall(context.Background(), PlanRequest{RecipeID: "web", Route: "openrouter"}); err != nil {
		t.Fatal(err)
	}
}

func TestMountDriftFailsAndCleanup(t *testing.T) {
	e := setup(t, 1)
	e.fd.Tamper = func(_ string, cs []testutil.FakeContainer) []testutil.FakeContainer {
		for i := range cs {
			for _, m := range cs[i].Mounts {
				m["RW"] = true // engine mounted the read-only inbox writable
			}
		}
		return cs
	}
	_, op := e.install(t)
	st, msg := opState(t, e.x, op)
	if st != "failed" || !strings.Contains(msg, "writable") {
		t.Fatalf("drift not caught: %s %s", st, msg)
	}
	a, _ := e.x.S.DB.QueryRow("SELECT state FROM app WHERE id='web'")
	if a.Str("state") != "failed" {
		t.Fatal(a)
	}
	if err := e.x.Cleanup(context.Background(), op); err != nil {
		t.Fatal(err)
	}
	if len(e.fd.Containers["ailab-web"]) != 0 {
		t.Fatal("cleanup left containers")
	}
}

func TestCrashReconcileAndResume(t *testing.T) {
	e := setup(t, 1)
	p, _ := e.x.PlanInstall(context.Background(), PlanRequest{RecipeID: "web", Route: "none"})
	// Simulate a crash: approved, operation running, step intent recorded.
	_, _, _ = e.x.S.DB.Exec("UPDATE install_plan SET status='approved' WHERE id=?", p.ID)
	_, _, _ = e.x.S.DB.Exec(`INSERT INTO operation(id,plan_id,app_id,profile,kind,state,created_at,updated_at) VALUES('op_c',?,'web','cloud','install','running','t','t')`, p.ID)
	_, _, _ = e.x.S.DB.Exec(`INSERT INTO operation_step(operation_id,seq,name,state,started_at) VALUES('op_c',1,'register','done','t'),('op_c',2,'validate_host','done','t'),('op_c',3,'stage_verify','intent','t')`)
	ids, err := e.x.Reconcile(context.Background())
	if err != nil || len(ids) != 1 {
		t.Fatal(ids, err)
	}
	if st, _ := opState(t, e.x, "op_c"); st != "interrupted" {
		t.Fatal(st)
	}
	if err := e.x.Resume("op_c"); err != nil {
		t.Fatal(err)
	}
	e.x.Wait()
	if st, msg := opState(t, e.x, "op_c"); st != "succeeded" {
		t.Fatal(st, msg)
	}
	regs, _ := e.x.S.DB.Query("SELECT 1 FROM operation_step WHERE operation_id='op_c' AND name='register'")
	if len(regs) != 1 {
		t.Fatal("done step re-run on resume")
	}
}

func TestRemoveKeepsDataDeleteRemovesIt(t *testing.T) {
	e := setup(t, 1)
	e.install(t)
	outbox, _ := e.x.Folders.Get("web-outbox")
	os.WriteFile(filepath.Join(outbox.Path, "result.txt"), []byte("r"), 0o644)
	op, err := e.x.RequestLifecycle("web", "remove")
	if err != nil {
		t.Fatal(err)
	}
	e.x.Wait()
	if st, msg := opState(t, e.x, op); st != "succeeded" {
		t.Fatal(st, msg)
	}
	if len(e.fd.Volumes) != 1 {
		t.Fatal("remove deleted app data")
	}
	if _, err := os.Stat(filepath.Join(outbox.Path, "result.txt")); err != nil {
		t.Fatal("remove deleted outputs")
	}
	op, _ = e.x.RequestLifecycle("web", "delete_data")
	e.x.Wait()
	if st, msg := opState(t, e.x, op); st != "succeeded" || len(e.fd.Volumes) != 0 {
		t.Fatal("delete data", st, msg, e.fd.Volumes)
	}
	if _, err := os.Stat(filepath.Join(outbox.Path, "result.txt")); err != nil {
		t.Fatal("delete data removed outputs")
	}
}

func TestLifecycleConflict(t *testing.T) {
	e := setup(t, 1)
	e.install(t)
	_, _, _ = e.x.S.DB.Exec(`INSERT INTO operation(id,app_id,profile,kind,state,created_at,updated_at) VALUES('busy','web','cloud','install','running','t','t')`)
	if _, err := e.x.RequestLifecycle("web", "remove"); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting lifecycle operation allowed: %v", err)
	}
}

func TestPrivateNeedsMinimumEngine(t *testing.T) {
	e := setup(t, 1)
	r := webRecipe()
	r.ID, r.Profiles = "pweb", []string{"private"}
	r.Routes = []recipe.Route{{ID: "local", Provider: "local", Billing: "local", Mechanism: "x"}}
	r.Features[0].Routes = []string{"local"}
	r.Mounts = []recipe.Mount{{Folder: "private_inbox", Target: "/in", Access: "read"}}
	e.rs["pweb"] = r
	e.fd.Version = "24.0.7"
	p, err := e.x.PlanInstall(context.Background(), PlanRequest{RecipeID: "pweb", Profile: "private", Route: "local"})
	if err != nil {
		t.Fatal(err)
	}
	op, _ := e.x.Approve(p.ID, 1, "", "owner")
	e.x.Wait()
	if st, msg := opState(t, e.x, op); st != "failed" || !strings.Contains(msg, "25.0.5") {
		t.Fatal(st, msg)
	}
}
