package transfer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/resources"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

func setup(t *testing.T) (*Manager, resources.Resource, resources.Resource) {
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "atl.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	reg := &resources.Registry{S: s}
	for _, d := range []string{"src", "dst", "stage"} {
		os.MkdirAll(filepath.Join(dir, d), 0o755)
	}
	src, _ := reg.RegisterFolder("Private", filepath.Join(dir, "src"), "private", "owner")
	dst, _ := reg.RegisterFolder("Share", filepath.Join(dir, "dst"), "normal", "owner")
	os.WriteFile(filepath.Join(dir, "src", "a.txt"), []byte("hello"), 0o644)
	os.WriteFile(filepath.Join(dir, "dst", "a.txt"), []byte("existing"), 0o644)
	now := store.Now()
	s.DB.Exec(`INSERT INTO grant_(id,resource_id,subject,mode,scope,state,created_at,updated_at) VALUES('g1',?,'app_cloud','read','runtime','committed',?,?)`, dst.ID, now, now)
	return &Manager{S: s, Reg: reg, Staging: filepath.Join(dir, "stage"), CloudCapable: func(a string) bool { return a == "app_cloud" }}, src, dst
}

func TestPreviewConfirmCopy(t *testing.T) {
	m, src, dst := setup(t)
	p, err := m.NewPreview(src.ID, dst.ID, []string{"a.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if !p.Disclosure || len(p.Recipients) != 1 || p.Items[0].Dest != "a (1).txt" || !p.Items[0].Renamed {
		t.Fatalf("%+v", p)
	}
	if _, err := m.Confirm(p.ID, "sha256:wrong"); err != ErrInvalid {
		t.Fatal("wrong digest accepted")
	}
	rc, err := m.Confirm(p.ID, p.Digest)
	if err != nil || rc.State != "complete" {
		t.Fatalf("%v %+v", err, rc)
	}
	b, _ := os.ReadFile(filepath.Join(dst.Location, "a.txt"))
	c, _ := os.ReadFile(filepath.Join(dst.Location, "a (1).txt"))
	if string(b) != "existing" || string(c) != "hello" {
		t.Fatal("existing file not preserved or copy wrong")
	}
	if _, err := m.Confirm(p.ID, p.Digest); err != ErrInvalid {
		t.Fatal("consumed preview reused")
	}
}

func TestChangedContentOrRecipientsNeedFreshPreview(t *testing.T) {
	m, src, dst := setup(t)
	p, _ := m.NewPreview(src.ID, dst.ID, []string{"a.txt"})
	os.WriteFile(filepath.Join(src.Location, "a.txt"), []byte("HELLO"), 0o644)
	if _, err := m.Confirm(p.ID, p.Digest); err != ErrChanged {
		t.Fatalf("changed content copied: %v", err)
	}
	os.WriteFile(filepath.Join(src.Location, "a.txt"), []byte("hello"), 0o644)
	p, _ = m.NewPreview(src.ID, dst.ID, []string{"a.txt"})
	now := store.Now()
	m.S.DB.Exec(`INSERT INTO grant_(id,resource_id,subject,mode,scope,state,created_at,updated_at) VALUES('g2',?,'app_new','read','runtime','committed',?,?)`, dst.ID, now, now)
	if _, err := m.Confirm(p.ID, p.Digest); err != ErrChanged {
		t.Fatalf("changed recipients copied: %v", err)
	}
}

func TestSafeJoin(t *testing.T) {
	root := t.TempDir()
	os.Symlink("/etc", filepath.Join(root, "link"))
	for _, bad := range []string{"../x", "/etc/passwd", "link/passwd", "", "a/../../b"} {
		if _, err := SafeJoin(root, bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := SafeJoin(root, "sub/ok.txt"); err != nil {
		t.Fatal(err)
	}
}
