package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOpenMigratesAndRefusesNewerSchema(t *testing.T) {
	p := filepath.Join(t.TempDir(), "atl.db")
	s, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetSetting("k", "v", 0); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSetting("k", "w", 5); err != ErrStale {
		t.Fatalf("stale write accepted: %v", err)
	}
	if _, _, err := s.DB.Exec("PRAGMA user_version=99"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := Open(p); err == nil {
		t.Fatal("newer schema accepted")
	}
}

// One active mutation per app is enforced by the schema itself.
func TestOneActiveMutationPerApp(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "atl.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := Now()
	if _, _, err := s.DB.Exec("INSERT INTO app(id,name,target_json,management_kind,state,created_at,updated_at) VALUES('a','a','{}','pending','new',?,?)", now, now); err != nil {
		t.Fatal(err)
	}
	ins := "INSERT INTO operation(id,app_id,action,state,request_sha256,request_json,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)"
	if _, _, err := s.DB.Exec(ins, "o1", "a", "install", "researching", "x", "{}", now, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.DB.Exec(ins, "o2", "a", "install", "applying", "x", "{}", now, now); err == nil {
		t.Fatal("second active mutation accepted")
	}
	if _, _, err := s.DB.Exec(ins, "o3", "a", "install", "failed", "x", "{}", now, now); err != nil {
		t.Fatal(err)
	}
}

// Amendment §6: the v2 migration is additive and transactional; a legacy
// removed managed app is not silently treated as reinstallable, and pending
// approvals made under the superseded private disclosure rules are discarded.
func TestMigrationV2MapsLegacyRecordsConservatively(t *testing.T) {
	p := filepath.Join(t.TempDir(), "atl.db")
	SchemaVersion = 1
	s, err := Open(p)
	SchemaVersion = 2
	if err != nil {
		t.Fatal(err)
	}
	now := Now()
	for _, a := range [][]string{{"rm", "managed", "removed"}, {"ok", "managed", "ready"}, {"ext", "external", "removed"}} {
		if _, _, err := s.DB.Exec("INSERT INTO app(id,name,target_json,management_kind,state,created_at,updated_at) VALUES(?,?,'{}',?,?,?,?)", a[0], a[0], a[1], a[2], now, now); err != nil {
			t.Fatal(err)
		}
	}
	for _, k := range []string{"release.pending:op_1", "release.approved:op_1", "keep"} {
		if err := s.SetSetting(k, "x", -1); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	s, err = Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	want := map[string]string{"rm": "inspection_required", "ok": "ready", "ext": "removed"}
	for id, st := range want {
		r, _ := s.DB.QueryRow("SELECT state FROM app WHERE id=?", id)
		if r.Str("state") != st {
			t.Fatalf("%s: %s, want %s", id, r.Str("state"), st)
		}
	}
	for k, v := range map[string]string{"release.pending:op_1": "", "release.approved:op_1": "", "keep": "x"} {
		if got, _, _ := s.GetSetting(k); got != v {
			t.Fatalf("%s=%q", k, got)
		}
	}
	if _, err := s.DB.Query("SELECT * FROM lifecycle_preview"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p + ".v1.snapshot"); err != nil {
		t.Fatalf("no metadata snapshot before migration: %v", err)
	}
}

func TestMigrationSnapshotFailurePreservesOriginal(t *testing.T) {
	p := filepath.Join(t.TempDir(), "atl.db")
	current := SchemaVersion
	SchemaVersion = 1
	s, err := Open(p)
	SchemaVersion = current
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetSetting("before", "kept", 0); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// An occupied publication path must stop migration and preserve its contents.
	snap := p + ".v1.snapshot"
	if err := os.Mkdir(snap, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(snap, "keep")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(p); err == nil {
		s.Close()
		t.Fatal("migration proceeded without a published snapshot")
	}
	if got, err := os.ReadFile(sentinel); err != nil || string(got) != "keep" {
		t.Fatalf("publication changed existing contents: %q, %v", got, err)
	}

	SchemaVersion = 1
	s, err = Open(p)
	SchemaVersion = current
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	row, err := s.DB.QueryRow("PRAGMA user_version")
	if err != nil || row.Int("user_version") != 1 {
		t.Fatalf("original schema changed: %v, %v", row, err)
	}
	if got, _, err := s.GetSetting("before"); err != nil || got != "kept" {
		t.Fatalf("original data changed: %q, %v", got, err)
	}
}
