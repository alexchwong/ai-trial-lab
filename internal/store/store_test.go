package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestMigrateAndSettings(t *testing.T) {
	p := filepath.Join(t.TempDir(), "lab.db")
	s, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetSetting("k", "v1", 0); err != nil {
		t.Fatal(err)
	}
	v, ver, _ := s.GetSetting("k")
	if v != "v1" || ver != 1 {
		t.Fatal(v, ver)
	}
	if err := s.SetSetting("k", "v2", 5); !errors.Is(err, ErrStale) {
		t.Fatalf("stale write accepted: %v", err)
	}
	if err := s.SetSetting("k", "v2", 1); err != nil {
		t.Fatal(err)
	}
	s.Audit("owner", "test", "x", map[string]int{"a": 1})
	s.Close()
	// Reopen: no migration, data intact.
	s, err = Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if v, _, _ := s.GetSetting("k"); v != "v2" {
		t.Fatal(v)
	}
}

func TestRefusesNewerSchema(t *testing.T) {
	p := filepath.Join(t.TempDir(), "lab.db")
	s, _ := Open(p)
	_, _, _ = s.DB.Exec("PRAGMA user_version=99")
	s.Close()
	if _, err := Open(p); err == nil {
		t.Fatal("newer schema accepted")
	}
}

func TestSnapshotBeforeMigration(t *testing.T) {
	p := filepath.Join(t.TempDir(), "lab.db")
	s, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.SetSetting("keep", "me", -1)
	s.Close()
	migrations[2] = "CREATE TABLE extra(a INTEGER)"
	SchemaVersion = 2
	defer func() { delete(migrations, 2); SchemaVersion = 1 }()
	s, err = Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := os.Stat(p + ".v1.snapshot"); err != nil {
		t.Fatalf("no snapshot kept: %v", err)
	}
	if _, err := s.DB.Query("SELECT a FROM extra"); err != nil {
		t.Fatal(err)
	}
	if v, _, _ := s.GetSetting("keep"); v != "me" {
		t.Fatal("data lost in migration")
	}
}
