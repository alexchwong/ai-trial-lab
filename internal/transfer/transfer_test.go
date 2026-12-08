package transfer

import (
	"errors"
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
	src, _ := reg.RegisterFolder("Notes", filepath.Join(dir, "src"), "normal", "owner")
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
	if p.Private || len(p.Recipients) != 1 || p.Items[0].Dest != "a (1).txt" || !p.Items[0].Renamed {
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

// Amendment §3: private content never reaches a Cloud recipient or a
// non-private folder; copies between verified private recipients work.
func TestPrivateToCloudCopyRefused(t *testing.T) {
	m, _, dst := setup(t)
	dir := filepath.Dir(dst.Location)
	os.MkdirAll(filepath.Join(dir, "psrc"), 0o755)
	os.MkdirAll(filepath.Join(dir, "pdst"), 0o755)
	os.WriteFile(filepath.Join(dir, "psrc", "p.txt"), []byte("canary"), 0o644)
	psrc, _ := m.Reg.RegisterFolder("Private", filepath.Join(dir, "psrc"), "private", "owner")
	pdst, _ := m.Reg.RegisterFolder("Private out", filepath.Join(dir, "pdst"), "private", "owner")
	if _, err := m.NewPreview(psrc.ID, dst.ID, []string{"p.txt"}); !errors.Is(err, ErrPrivate) {
		t.Fatalf("private to a normal folder with a cloud recipient: %v", err)
	}
	now := store.Now()
	m.S.DB.Exec(`INSERT INTO grant_(id,resource_id,subject,mode,scope,state,created_at,updated_at) VALUES('gp',?,'app_priv','read','runtime','committed',?,?)`, pdst.ID, now, now)
	m.PrivateApp = func(a string) bool { return a == "app_priv" }
	p, err := m.NewPreview(psrc.ID, pdst.ID, []string{"p.txt"})
	if err != nil || !p.Private {
		t.Fatalf("private to private: %v", err)
	}
	// A cloud-capable recipient appearing later refuses the copy at confirm.
	m.S.DB.Exec(`INSERT INTO grant_(id,resource_id,subject,mode,scope,state,created_at,updated_at) VALUES('gc',?,'app_cloud','read','runtime','committed',?,?)`, pdst.ID, now, now)
	if _, err := m.Confirm(p.ID, p.Digest); err == nil {
		t.Fatal("copy to a newly cloud-capable recipient allowed")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "pdst", "p.txt")); len(b) != 0 {
		t.Fatal("private content copied")
	}
}

// A09: progress counts only files actually published; a failure after one
// committed file reports a partial receipt with that count, never success.
func TestConfirmProgressCountsPublishedFilesOnly(t *testing.T) {
	m, src, dst := setup(t)
	os.WriteFile(filepath.Join(src.Location, "b.txt"), []byte("second"), 0o644)
	p, err := m.NewPreview(src.ID, dst.ID, []string{"a.txt", "b.txt"})
	if err != nil {
		t.Fatal(err)
	}
	type ev struct {
		stage            string
		committed, total int
	}
	var evs []ev
	rc, err := m.ConfirmWith(p.ID, p.Digest, func(stage string, committed, total int) {
		evs = append(evs, ev{stage, committed, total})
		if stage == "copying and publishing files" && committed == 1 {
			// Another writer creates the second destination mid-copy.
			os.WriteFile(filepath.Join(dst.Location, "b.txt"), []byte("theirs"), 0o644)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if rc.State != "partial" || len(rc.Copied) != 1 {
		t.Fatalf("receipt: %+v", rc)
	}
	last := evs[len(evs)-1]
	if last.committed != 1 || last.total != 2 || evs[0].stage != "checking the reviewed files" || evs[0].committed != 0 {
		t.Fatalf("progress events: %+v", evs)
	}
	for _, e := range evs {
		if e.committed > 1 {
			t.Fatalf("a failed file was counted as published: %+v", evs)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dst.Location, "b.txt")); string(b) != "theirs" {
		t.Fatal("existing destination overwritten")
	}
}

func TestTransferJournalFailureStopsPublication(t *testing.T) {
	for _, tc := range []struct {
		name, trigger, first string
	}{
		{"before intent", "BEFORE INSERT ON transfer_item", ""},
		{"after publication", "AFTER UPDATE ON transfer_item WHEN NEW.state='complete'", "hello"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, src, dst := setup(t)
			if err := os.WriteFile(filepath.Join(src.Location, "z.txt"), []byte("later"), 0o600); err != nil {
				t.Fatal(err)
			}
			p, err := m.NewPreview(src.ID, dst.ID, []string{"a.txt", "z.txt"})
			if err != nil {
				t.Fatal(err)
			}
			if err := m.S.DB.Script("CREATE TRIGGER fail_item " + tc.trigger + " BEGIN SELECT RAISE(ABORT, 'journal unavailable'); END"); err != nil {
				t.Fatal(err)
			}
			if receipt, err := m.Confirm(p.ID, p.Digest); err == nil || receipt != nil {
				t.Fatalf("unexpected confirmation: %+v, %v", receipt, err)
			}
			first, err := os.ReadFile(filepath.Join(dst.Location, "a (1).txt"))
			if tc.first == "" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected first publication: %q, %v", first, err)
				}
			} else if err != nil || string(first) != tc.first {
				t.Fatalf("first publication missing: %q, %v", first, err)
			}
			if _, err := os.Stat(filepath.Join(dst.Location, "z.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("later file published after journal failure: %v", err)
			}
			row, err := m.S.DB.QueryRow("SELECT state FROM transfer WHERE preview_id=?", p.ID)
			if err != nil || row.Str("state") != "copying" {
				t.Fatalf("transfer recorded as completed: %v, %v", row, err)
			}
		})
	}
}

func TestCopyHashRemovesIncompleteCopyAndPreservesExistingFile(t *testing.T) {
	m, _, _ := setup(t)
	stage, err := m.S.CreateLocalTemporary(m.Staging, ".transfer-", "transfer_copy", "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := copyHash(m.Staging, stage.File, "unused"); err == nil {
		t.Fatal("directory copy unexpectedly succeeded")
	}
	_ = stage.File.Close()
	if err := stage.Remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stage.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("incomplete copy leaked: %v", err)
	}
	staged := filepath.Join(m.Staging, "complete")
	dest := filepath.Join(m.Staging, "owner-file")
	if err := os.WriteFile(staged, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.publish(staged, dest, "unused", "test"); !errors.Is(err, os.ErrExist) {
		t.Fatalf("existing file was not refused: %v", err)
	}
	if got, err := os.ReadFile(dest); err != nil || string(got) != "keep" {
		t.Fatalf("existing file changed: %q, %v", got, err)
	}
}
