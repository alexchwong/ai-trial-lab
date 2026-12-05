package folders

import (
	"errors"
	"sync"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/config"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

func mgr(t *testing.T) *Manager {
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
	m := &Manager{S: s, Paths: p}
	if err := m.EnsureDefaults(); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestTransferCopyCollisionAndReceipt(t *testing.T) {
	m := mgr(t)
	src, _ := m.Get("public-inbox")
	dst, _ := m.Get("exchange")
	os.WriteFile(filepath.Join(src.Path, "a.txt"), []byte("hello"), 0o644)
	os.WriteFile(filepath.Join(dst.Path, "a.txt"), []byte("existing"), 0o644)
	rc, err := m.ExecuteTransfer(TransferRequest{SourceFolder: "public-inbox", DestFolder: "exchange", Files: []string{"a.txt"}}, false)
	if err != nil || rc.State != "complete" {
		t.Fatal(err, rc)
	}
	if rc.Files[0].Dest != "a (2).txt" {
		t.Fatalf("collision not renamed: %s", rc.Files[0].Dest)
	}
	if b, _ := os.ReadFile(filepath.Join(dst.Path, "a.txt")); string(b) != "existing" {
		t.Fatal("existing file overwritten")
	}
	if _, err := os.Stat(filepath.Join(src.Path, "a.txt")); err != nil {
		t.Fatal("original not preserved")
	}
	if rc.Files[0].SHA256 != "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824" {
		t.Fatal(rc.Files[0].SHA256)
	}
}

func TestTransferSafety(t *testing.T) {
	m := mgr(t)
	src, _ := m.Get("public-inbox")
	os.WriteFile("/tmp/ailab-outside.txt", []byte("secret"), 0o644)
	defer os.Remove("/tmp/ailab-outside.txt")
	os.Symlink("/tmp/ailab-outside.txt", filepath.Join(src.Path, "link.txt"))
	for _, f := range []string{"../../x", "/etc/passwd", "link.txt"} {
		p, err := m.PreviewTransfer(TransferRequest{SourceFolder: "public-inbox", DestFolder: "exchange", Files: []string{f}})
		if err == nil && len(p.Problems) == 0 {
			t.Errorf("%s accepted", f)
		}
	}
	// Directory with a symlink inside: link skipped and reported.
	os.MkdirAll(filepath.Join(src.Path, "d"), 0o755)
	os.WriteFile(filepath.Join(src.Path, "d", "ok.txt"), []byte("x"), 0o644)
	os.Symlink("/etc/passwd", filepath.Join(src.Path, "d", "bad"))
	p, _ := m.PreviewTransfer(TransferRequest{SourceFolder: "public-inbox", DestFolder: "exchange", Files: []string{"d"}})
	if len(p.Problems) == 0 || !strings.Contains(p.Problems[0], "symbolic link") {
		t.Fatal("symlink inside directory not reported", p.Problems)
	}
}

func TestPrivateToCloudNeedsApproval(t *testing.T) {
	m := mgr(t)
	src, _ := m.Get("private-outbox")
	dst, _ := m.Get("exchange")
	os.WriteFile(filepath.Join(src.Path, "r.txt"), []byte("private"), 0o600)
	req := TransferRequest{SourceFolder: "private-outbox", DestFolder: "exchange", Files: []string{"r.txt"}}
	p, err := m.PreviewTransfer(req)
	if err != nil || !p.NeedsHumanApproval || p.Classification != "private_to_cloud" || p.PreviewRef == "" {
		t.Fatal(p, err)
	}
	if p.Items[0].SHA256 == "" {
		t.Fatal("preview did not bind a content digest")
	}
	if _, err := m.ExecuteTransfer(req, true); !errors.Is(err, ErrPreviewRequired) {
		t.Fatalf("unbound private → cloud accepted: %v", err)
	}
	if _, err := m.CommitBound(p.PreviewRef, false, false); err == nil {
		t.Fatal("private → cloud without approval")
	}
	if _, err := m.CommitBound(p.PreviewRef, true, true); !errors.Is(err, ErrBoundMove) {
		t.Fatalf("move accepted on a bound commit: %v", err)
	}
	rc, err := m.CommitBound(p.PreviewRef, false, true)
	if err != nil || rc.State != "complete" {
		t.Fatal(rc, err)
	}
	r, _ := m.S.DB.QueryRow("SELECT approved_by_human, classification FROM transfer WHERE id=?", rc.ID)
	if r.Int("approved_by_human") != 1 {
		t.Fatal("approval not logged")
	}
	// Repeating the commit returns the same receipt and publishes nothing new.
	again, err := m.CommitBound(p.PreviewRef, false, true)
	if err != nil || again.ID != rc.ID {
		t.Fatal(again, err)
	}
	if ents, _ := os.ReadDir(dst.Path); len(ents) != 1 {
		t.Fatalf("duplicate publication: %d entries", len(ents))
	}
	if _, err := os.Stat(filepath.Join(src.Path, "r.txt")); err != nil {
		t.Fatal("original not preserved")
	}
}

func TestBoundCommitRevalidates(t *testing.T) {
	m := mgr(t)
	src, _ := m.Get("private-outbox")
	dst, _ := m.Get("exchange")
	write := func(name, body string) { os.WriteFile(filepath.Join(src.Path, name), []byte(body), 0o600) }
	preview := func(files ...string) Preview {
		p, err := m.PreviewTransfer(TransferRequest{SourceFolder: "private-outbox", DestFolder: "exchange", Files: files})
		if err != nil || p.PreviewRef == "" {
			t.Fatal(p, err)
		}
		return p
	}
	// Content changed with the same size: that file is not published.
	write("a.txt", "aaaa")
	write("b.txt", "bbbb")
	p := preview("a.txt", "b.txt")
	write("b.txt", "BBBB")
	rc, err := m.CommitBound(p.PreviewRef, false, true)
	if err != nil || rc.State != "partial" || len(rc.Failed) != 1 || rc.Failed[0].State != "needs_review" {
		t.Fatal(rc, err)
	}
	if _, err := os.Stat(filepath.Join(dst.Path, "b.txt")); err == nil {
		t.Fatal("changed content published without review")
	}
	// Size change, collision outcome change and recipient scope change each
	// require a fresh review of the whole handoff.
	write("c.txt", "cc")
	p = preview("c.txt")
	write("c.txt", "ccc")
	if _, err := m.CommitBound(p.PreviewRef, false, true); !errors.Is(err, ErrReviewChanged) {
		t.Fatalf("size change accepted: %v", err)
	}
	write("d.txt", "dd")
	p = preview("d.txt")
	os.WriteFile(filepath.Join(dst.Path, "d.txt"), []byte("other"), 0o644)
	if _, err := m.CommitBound(p.PreviewRef, false, true); !errors.Is(err, ErrReviewChanged) {
		t.Fatalf("collision change accepted: %v", err)
	}
	write("e.txt", "ee")
	scope := RecipientScope{Complete: true}
	m.Recipients = func(Folder) RecipientScope { return scope }
	p = preview("e.txt")
	scope.Apps = []Recipient{{AppID: "agent", Basis: "grant", Exposure: "configured"}}
	if _, err := m.CommitBound(p.PreviewRef, false, true); !errors.Is(err, ErrReviewChanged) {
		t.Fatalf("recipient change accepted: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dst.Path, "d.txt")); string(b) != "other" {
		t.Fatal("existing destination overwritten")
	}
}

func TestBoundCommitInterruptedAtPublication(t *testing.T) {
	m := mgr(t)
	src, _ := m.Get("private-outbox")
	dst, _ := m.Get("exchange")
	for _, n := range []string{"1.txt", "2.txt", "3.txt"} {
		os.WriteFile(filepath.Join(src.Path, n), []byte("data "+n), 0o600)
	}
	p, _ := m.PreviewTransfer(TransferRequest{SourceFolder: "private-outbox", DestFolder: "exchange", Files: []string{"1.txt", "2.txt", "3.txt"}})
	// Crash after publishing file 2 but before recording its outcome.
	crashHook = func(stage string, seq int) bool { return stage == "after_publish" && seq == 1 }
	func() {
		defer func() { recover() }()
		_, _ = m.CommitBound(p.PreviewRef, false, true)
	}()
	crashHook = nil
	r, _ := m.S.DB.QueryRow("SELECT state FROM transfer WHERE preview_ref=?", p.PreviewRef)
	if r.Str("state") != "pending" {
		t.Fatal("transfer not left pending by the crash", r)
	}
	if _, err := m.ReconcileTransfers(); err != nil {
		t.Fatal(err)
	}
	rc, err := m.CommitBound(p.PreviewRef, false, true)
	if err != nil {
		t.Fatal(err)
	}
	// File 1 complete, file 2 established from its published bytes, file 3
	// never started: one durable receipt, no duplicate, explicit partial.
	if rc.State != "partial" || len(rc.Files) != 2 || len(rc.Failed) != 1 || rc.Failed[0].Source != "3.txt" {
		t.Fatalf("%+v", rc)
	}
	n, _ := m.S.DB.QueryRow("SELECT COUNT(*) AS n FROM transfer WHERE preview_ref=?", p.PreviewRef)
	if n.Int("n") != 1 {
		t.Fatal("more than one receipt")
	}
	if ents, _ := os.ReadDir(dst.Path); len(ents) != 2 {
		t.Fatalf("unexpected destination entries: %d", len(ents))
	}

	// Crash before publication: the staged copy is discarded, nothing published.
	os.WriteFile(filepath.Join(src.Path, "4.txt"), []byte("four"), 0o600)
	p, _ = m.PreviewTransfer(TransferRequest{SourceFolder: "private-outbox", DestFolder: "exchange", Files: []string{"4.txt"}})
	crashHook = func(stage string, seq int) bool { return stage == "before_publish" }
	func() {
		defer func() { recover() }()
		_, _ = m.CommitBound(p.PreviewRef, false, true)
	}()
	crashHook = nil
	rc, _ = m.CommitBound(p.PreviewRef, false, true)
	if rc.State != "failed" {
		t.Fatalf("%+v", rc)
	}
	if ents, _ := os.ReadDir(dst.Path); len(ents) != 2 {
		t.Fatal("staged copy left behind or published after interruption")
	}

	// Published bytes that no longer match the review cannot be established.
	os.WriteFile(filepath.Join(src.Path, "5.txt"), []byte("five"), 0o600)
	p, _ = m.PreviewTransfer(TransferRequest{SourceFolder: "private-outbox", DestFolder: "exchange", Files: []string{"5.txt"}})
	crashHook = func(stage string, seq int) bool { return stage == "after_publish" }
	func() {
		defer func() { recover() }()
		_, _ = m.CommitBound(p.PreviewRef, false, true)
	}()
	crashHook = nil
	os.WriteFile(filepath.Join(dst.Path, "5.txt"), []byte("FIVE"), 0o644)
	rc, _ = m.CommitBound(p.PreviewRef, false, true)
	if rc.State != "unresolved" || rc.Failed[0].State != "unresolved" {
		t.Fatalf("%+v", rc)
	}
}

func TestBoundCommitInProgress(t *testing.T) {
	m := mgr(t)
	src, _ := m.Get("private-outbox")
	os.WriteFile(filepath.Join(src.Path, "x.txt"), []byte("x"), 0o600)
	p, _ := m.PreviewTransfer(TransferRequest{SourceFolder: "private-outbox", DestFolder: "exchange", Files: []string{"x.txt"}})
	lk, _ := refLocks.LoadOrStore(p.PreviewRef, &sync.Mutex{})
	lk.(*sync.Mutex).Lock()
	_, err := m.CommitBound(p.PreviewRef, false, true)
	lk.(*sync.Mutex).Unlock()
	if !errors.Is(err, ErrInProgress) {
		t.Fatalf("concurrent commit not refused: %v", err)
	}
}

func TestUnboundCloudMoveKept(t *testing.T) {
	m := mgr(t)
	src, _ := m.Get("public-inbox")
	os.WriteFile(filepath.Join(src.Path, "m.txt"), []byte("m"), 0o644)
	rc, err := m.ExecuteTransfer(TransferRequest{SourceFolder: "public-inbox", DestFolder: "exchange", Files: []string{"m.txt"}, Move: true}, false)
	if err != nil || rc.State != "complete" {
		t.Fatal(rc, err)
	}
	if _, err := os.Stat(filepath.Join(src.Path, "m.txt")); !os.IsNotExist(err) {
		t.Fatal("unbound move no longer moves")
	}
}

func TestSecretsFolderNotShareable(t *testing.T) {
	m := mgr(t)
	if err := m.upsert(Folder{ID: "bad", Path: filepath.Join(m.Paths.Config, "x"), Zone: "cloud", Kind: "exchange"}); err == nil {
		t.Fatal("config path accepted as shareable folder")
	}
}

func TestMatrixLiveDriftAndNative(t *testing.T) {
	m := mgr(t)
	in, out, _ := m.EnsureAppFolders("app", "cloud")
	_ = m.SetGrant(in.ID, "app", "read", "/in", -1)
	_ = m.ConfirmGrant(in.ID, "app")
	_ = out
	obs := map[string][]engine.ContainerState{"app": {{Service: "web", State: "running", Mounts: []engine.Mount{
		{Type: "bind", Source: in.Path, Destination: "/in", RW: true},          // drift: granted read, observed rw
		{Type: "bind", Source: "/home/someone", Destination: "/h", RW: false}, // unmanaged
	}}}}
	mx, err := m.BuildMatrix([]Instance{{AppID: "app", Kind: "container", Running: true}, {AppID: "native-x", Kind: "native"}}, obs)
	if err != nil {
		t.Fatal(err)
	}
	w := strings.Join(mx.Warnings, "|")
	if !strings.Contains(w, "drift") || !strings.Contains(w, "unmanaged mount") {
		t.Fatal(w)
	}
	if mx.Cells[in.ID]["native-x"].State != "host_account" {
		t.Fatal("native app not shown as host-account access")
	}
	// Stopped instance shows intent, not live access.
	mx, _ = m.BuildMatrix([]Instance{{AppID: "app", Kind: "container", Running: false}}, nil)
	c := mx.Cells[in.ID]["app"]
	if c.Live || c.State != "read" {
		t.Fatal(c)
	}
}

// Running, stopped, mixed-service and inspection-failed apps produce
// distinguishable observation states; live mounts aggregate across running
// services; host-account and website scope is stated once per app.
func TestMatrixObservationStates(t *testing.T) {
	m := mgr(t)
	in, out, _ := m.EnsureAppFolders("mix", "cloud")
	_ = m.SetGrant(out.ID, "mix", "read_write", "/out", -1)
	_ = m.ConfirmGrant(out.ID, "mix")
	obs := map[string][]engine.ContainerState{
		"mix": {
			{Service: "web", State: "running", Mounts: []engine.Mount{{Type: "bind", Source: in.Path, Destination: "/in"}}},
			{Service: "worker", State: "running", Mounts: []engine.Mount{{Type: "bind", Source: out.Path, Destination: "/out", RW: true}}},
			{Service: "cron", State: "exited"},
		},
		"off": {{Service: "web", State: "exited"}},
	}
	mx, err := m.BuildMatrix([]Instance{
		{AppID: "mix", Kind: "container"}, {AppID: "off", Kind: "container"},
		{AppID: "gone", Kind: "container", Observation: "inspection_unavailable"},
		{AppID: "nat", Kind: "native"}, {AppID: "site", Kind: "web"},
	}, obs)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, i := range mx.Instances {
		got[i.AppID] = i.Observation
	}
	want := map[string]string{"mix": "partial", "off": "stopped", "gone": "inspection_unavailable", "nat": "scope", "site": "scope"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %s, want %s", k, got[k], v)
		}
	}
	if c := mx.Cells[in.ID]["mix"]; c.State != "read" || c.Basis != "observed" || c.Warning == "" {
		t.Errorf("web service mount not aggregated or drift missed: %+v", c)
	}
	if c := mx.Cells[out.ID]["mix"]; c.State != "read_write" || c.Warning != "" {
		t.Errorf("worker mount not aggregated: %+v", c)
	}
	if c := mx.Cells[out.ID]["gone"]; c.Basis != "remembered" || c.Live {
		t.Errorf("uninspected app shown as observed: %+v", c)
	}
	for _, i := range mx.Instances {
		if (i.AppID == "nat" && i.Scope != HostAccountScope) || (i.AppID == "site" && i.Scope != ExplicitUploadScope) {
			t.Errorf("scope missing for %s", i.AppID)
		}
	}
}
