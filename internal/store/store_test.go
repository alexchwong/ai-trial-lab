package store

import (
	"fmt"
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
	cur := SchemaVersion
	migrations[cur+1] = "CREATE TABLE extra(a INTEGER)"
	SchemaVersion = cur + 1
	defer func() { delete(migrations, cur+1); SchemaVersion = cur }()
	s, err = Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := os.Stat(p + fmt.Sprintf(".v%d.snapshot", cur)); err != nil {
		t.Fatalf("no snapshot kept: %v", err)
	}
	if _, err := s.DB.Query("SELECT a FROM extra"); err != nil {
		t.Fatal(err)
	}
	if v, _, _ := s.GetSetting("keep"); v != "me" {
		t.Fatal("data lost in migration")
	}
}

// A version-1 database keeps its transfer receipts and operations across the
// UI-simplification migration; legacy operations carry no recovery metadata.
func TestMigrationV2PreservesReceipts(t *testing.T) {
	p := filepath.Join(t.TempDir(), "lab.db")
	SchemaVersion = 1
	s, err := Open(p)
	SchemaVersion = 2
	if err != nil {
		t.Fatal(err)
	}
	_, _, _ = s.DB.Exec(`INSERT INTO transfer(id,source_folder,dest_folder,classification,files_json,state,approved_by_human,created_at)
		VALUES('xfer_old','private-outbox','exchange','private_to_cloud','{"id":"xfer_old","state":"complete"}','complete',1,'t')`)
	_, _, _ = s.DB.Exec(`INSERT INTO operation(id,app_id,profile,kind,state,created_at,updated_at) VALUES('op_old','a','cloud','update','failed','t','t')`)
	s.Close()
	s, err = Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r, err := s.DB.QueryRow("SELECT state, preview_ref FROM transfer WHERE id='xfer_old'")
	if err != nil || r.Str("state") != "complete" || r.Str("preview_ref") != "" {
		t.Fatal(r, err)
	}
	o, err := s.DB.QueryRow("SELECT recovery FROM operation WHERE id='op_old'")
	if err != nil || o.Str("recovery") != "" {
		t.Fatal(o, err)
	}
}
