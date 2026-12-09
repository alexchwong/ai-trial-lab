package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestBootstrapCheckpointReplaysUnappliedUserConfiguration(t *testing.T) {
	oldDir := appDir
	appDir = t.TempDir()
	t.Cleanup(func() { appDir = oldDir })

	for _, legacy := range []bool{false, true} {
		st := state{Engine: "dedicated"}
		if legacy {
			st.Notes = []string{"done:user"} // Older launcher wrote this before restarting.
		}
		if err := saveState(&st); err != nil {
			t.Fatal(err)
		}
		configured, applied := false, false
		configure := func() error { configured = true; return nil }
		restartError := errors.New("interrupted before distro restart")
		err := ensureDedicatedUser(&st, func() bool { return applied }, configure, func() error { return restartError })
		if !errors.Is(err, restartError) || !configured {
			t.Fatalf("attempt did not reach the restart: %v", err)
		}
		st, err = loadState()
		if err != nil || hasNote(&st, "done:user") != legacy {
			t.Fatalf("interrupted restart advanced the checkpoint: %+v %v", st, err)
		}
		configured = false
		err = ensureDedicatedUser(&st, func() bool { return applied }, configure, func() error {
			applied = true
			return nil
		})
		if err != nil || !configured || !applied {
			t.Fatalf("retry did not reapply the configuration: %v", err)
		}
		st, err = loadState()
		if err != nil || !hasNote(&st, "done:user") {
			t.Fatalf("verified restart was not recorded: %+v %v", st, err)
		}
		unexpected := func() error { return errors.New("reconfigured a working distro") }
		if err := ensureDedicatedUser(&st, func() bool { return applied }, unexpected, unexpected); err != nil {
			t.Fatal(err)
		}
	}
}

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
