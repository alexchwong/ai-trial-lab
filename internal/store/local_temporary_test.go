package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLocalTemporaryRecoveryPreservesPublishedAndUnverifiedFiles(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "metadata.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	create := func(kind string) *LocalTemporary {
		t.Helper()
		stage, err := s.CreateLocalTemporary(dir, ".stage-", kind, "fixture")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := stage.File.WriteString("contents"); err != nil {
			t.Fatal(err)
		}
		if err := stage.File.Sync(); err != nil {
			t.Fatal(err)
		}
		if err := stage.File.Close(); err != nil {
			t.Fatal(err)
		}
		return stage
	}
	staged := create("transfer_publish")
	dest := filepath.Join(dir, "completed.txt")
	if err := PublishTemporary(staged.Path, dest); err != nil {
		t.Fatal(err)
	}
	replaced := create("model_copy")
	if err := os.Rename(replaced.Path, filepath.Join(dir, "saved-partial")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dest, replaced.Path); err != nil {
		t.Fatal(err)
	}
	inUse := create("engine_env")
	unrecorded := filepath.Join(dir, ".stage-legacy")
	if err := os.WriteFile(unrecorded, []byte("legacy"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.DB.Script(`CREATE TRIGGER fail_identity BEFORE UPDATE ON local_temporary
WHEN NEW.state='present' BEGIN SELECT RAISE(ABORT, 'database full'); END`); err != nil {
		t.Fatal(err)
	}
	if stage, err := s.CreateLocalTemporary(dir, ".stage-", "model_copy", "fixture"); err == nil || stage != nil {
		t.Fatal("temporary bytes could be written without a committed identity")
	}
	removed, preserved, err := s.RecoverLocalTemporaries()
	if err != nil || removed != 1 || preserved != 3 {
		t.Fatalf("temporary recovery removed %d and preserved %d: %v", removed, preserved, err)
	}
	if _, err := os.Stat(staged.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owned abandoned staging file remained: %v", err)
	}
	if data, err := os.ReadFile(dest); err != nil || string(data) != "contents" {
		t.Fatal("completed publication changed")
	}
	for _, path := range []string{replaced.Path, inUse.Path, unrecorded} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("unverified or potentially active file was removed: %v", err)
		}
	}
}
