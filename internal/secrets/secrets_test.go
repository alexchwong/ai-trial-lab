package secrets

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSecretsFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cfg")
	s := &Store{Path: filepath.Join(dir, "secrets.env")}
	name := EntryName("openrouter", "hermes-agent")
	if name != "OPENROUTER__HERMES_AGENT" {
		t.Fatal(name)
	}
	val := "sk-or-v1-$(rm -rf /)`x`"
	if err := s.Set(name, val); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(s.Path)
	di, _ := os.Stat(dir)
	if fi.Mode().Perm() != 0o600 || di.Mode().Perm() != 0o700 {
		t.Fatalf("perms %o %o", fi.Mode().Perm(), di.Mode().Perm())
	}
	got, ok, _ := s.Get(name)
	if !ok || got != val {
		t.Fatal("value not stored literally:", got)
	}
	if err := s.Set(name, "a\nB=c"); err == nil {
		t.Fatal("multi-line value accepted")
	}
	g := filepath.Join(dir, "grant")
	if err := s.WriteGrantFile(name, g, "OPENROUTER_API_KEY"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(g)
	if string(b) != "OPENROUTER_API_KEY="+val+"\n" {
		t.Fatal(string(b))
	}
	os.Chmod(s.Path, 0o644)
	if _, _, err := s.Get(name); err == nil {
		t.Fatal("world-readable secrets file accepted")
	}
}
