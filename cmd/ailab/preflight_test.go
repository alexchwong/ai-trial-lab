package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestPreflightResolvesRootWithoutCreatingMetadata(t *testing.T) {
	parent := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(parent, alias); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(parent)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AILAB_HOME", filepath.Join(alias, "missing"))
	report, err := inspectPreflight()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(resolved, "missing", "config")
	if report.MetadataRoot != want || report.Database != filepath.Join(want, "atl.db") ||
		report.InstanceLock != filepath.Join(want, "run", "supervisor.lock") ||
		report.Build.Disposition != "source_dev" || report.Build.ManifestDigest != "" {
		t.Fatalf("preflight %+v, expected metadata root %q", report, want)
	}
	if _, err := os.Stat(filepath.Join(parent, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preflight created metadata: %v", err)
	}
}
