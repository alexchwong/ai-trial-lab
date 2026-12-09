package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetupArgumentsAndSavedSelection(t *testing.T) {
	t.Parallel()
	valid := []string{"--unattended", "--engine", "existing", "--distro", "A distro", "--result-file", "C:\\test.json"}
	opt, err := parseSetup(valid)
	if err != nil || opt.selection() != "existing:A distro" {
		t.Fatalf("parse explicit existing selection: %+v %v", opt, err)
	}
	if err := validateSelection(state{Engine: "existing:A distro"}, opt); err != nil {
		t.Fatal(err)
	}
	for _, engine := range []string{"dedicated", "existing:Other distro", "docker-desktop"} {
		if err := validateSelection(state{Engine: engine}, opt); err == nil || !strings.Contains(err.Error(), "installation_selection_conflict") {
			t.Fatalf("accepted conflicting selection for %s: %v", engine, err)
		}
	}
	for _, args := range [][]string{
		{"--prepare-only"}, {"--unattended"}, {"--unattended", "--result-file", ""},
		append(append([]string{}, valid...), "--engine", "dedicated"),
		{"--unattended", "--engine", "existing", "--result-file", "C:\\result.json"},
		{"--unattended", "--engine", "docker-desktop", "--result-file", "C:\\result.json"},
		{"--unattended", "--distro", "other", "--result-file", "C:\\result.json"},
	} {
		if _, err := parseSetup(args); err == nil {
			t.Fatalf("accepted invalid arguments %v", args)
		}
	}
	if err := validateSelection(state{}, setupOptions{unattended: true}); err == nil {
		t.Fatal("unattended resume was allowed to select a new environment implicitly")
	}
}

func TestDedicatedRecommendedBeforeProbingAlternatives(t *testing.T) {
	t.Parallel()
	answer := chooseEnvironment([]string{"docker-desktop", "ailab"}, func(question string) bool {
		if !strings.HasPrefix(question, "Create a dedicated ATL environment") {
			t.Fatalf("unexpected first choice: %s", question)
		}
		return true
	}, func() bool {
		t.Fatal("Docker Desktop was queried before accepting the dedicated route")
		return false
	}, func(string, string) error {
		return errors.New("existing distro should not be consulted")
	})
	if answer != "dedicated" {
		t.Fatalf("unexpected answer %s", answer)
	}
	answer = chooseEnvironment([]string{"ailab"}, func(question string) bool {
		return strings.Contains(question, "working Docker engine")
	}, func() bool { return false }, func(string, string) error { return nil })
	if answer != "existing:ailab" {
		t.Fatalf("the explicit unowned existing-distro choice was lost: %s", answer)
	}
}

func TestSetupReceiptRefusesOverwrite(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "result.json")
	report, err := newSetupReport(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("unrelated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := report.publish("prepared", "prepared"); err == nil {
		t.Fatal("publication replaced a file created after preflight")
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != "unrelated" {
		t.Fatal("publication changed the unrelated file")
	}
	if _, err := newSetupReport(path + ":stream"); err == nil {
		t.Fatal("Windows alternate data stream accepted")
	}
}

func TestUnattendedMissingPrerequisiteDoesNotChangeSelection(t *testing.T) {
	var st state
	err := preflightWithWSL(&st, true, func() bool { return false })
	if err == nil || !strings.HasPrefix(err.Error(), "prerequisite_required:") ||
		st.Stage != "" || st.Engine != "" || st.InstallationID != "" {
		t.Fatalf("missing prerequisite returned %v and state %+v", err, st)
	}
}
