package store

import (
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
