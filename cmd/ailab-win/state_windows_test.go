package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBootstrapCheckpoint(t *testing.T) {
	oldDir := appDir
	appDir = t.TempDir()
	t.Cleanup(func() { appDir = oldDir })
	s, err := loadState()
	if err != nil {
		t.Fatal(err)
	}
	s.Engine = "dedicated"
	if err := saveState(&s); err != nil {
		t.Fatal(err)
	}
	id := s.InstallationID
	s.Stage = "ready"
	if err := saveState(&s); err != nil {
		t.Fatal(err)
	}
	observed, err := loadState()
	if err != nil || observed.Stage != s.Stage || observed.InstallationID != id || !validInstallationID(id) {
		t.Fatalf("checkpoint replacement lost the installation: %+v %v", observed, err)
	}
	previous, err := readState("bootstrap.previous.json")
	if err != nil || previous.InstallationID != id || previous.Stage == s.Stage {
		t.Fatalf("the previous checked checkpoint was lost: %+v %v", previous, err)
	}
	path := filepath.Join(appDir, "bootstrap.json")
	const damaged = "{"
	if err := os.WriteFile(path, []byte(damaged), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadState(); err == nil {
		t.Fatal("accepted a corrupt checkpoint")
	}
	body, err := os.ReadFile(path)
	if err != nil || string(body) != damaged {
		t.Fatalf("lost corrupt state evidence: %q %v", body, err)
	}
}
