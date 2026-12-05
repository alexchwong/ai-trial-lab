package folders

import (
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
	os.WriteFile(filepath.Join(src.Path, "r.txt"), []byte("private"), 0o600)
	req := TransferRequest{SourceFolder: "private-outbox", DestFolder: "exchange", Files: []string{"r.txt"}}
	p, _ := m.PreviewTransfer(req)
	if !p.NeedsHumanApproval || p.Classification != "private_to_cloud" {
		t.Fatal(p)
	}
	if _, err := m.ExecuteTransfer(req, false); err == nil {
		t.Fatal("private → cloud without approval")
	}
	rc, err := m.ExecuteTransfer(req, true)
	if err != nil || rc.State != "complete" {
		t.Fatal(err)
	}
	r, _ := m.S.DB.QueryRow("SELECT approved_by_human, classification FROM transfer WHERE id=?", rc.ID)
	if r.Int("approved_by_human") != 1 {
		t.Fatal("approval not logged")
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
	obs := map[string][]engine.ContainerState{"app": {{Service: "web", Mounts: []engine.Mount{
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
