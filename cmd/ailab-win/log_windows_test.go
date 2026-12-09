package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLauncherLogBoundsAndRedaction(t *testing.T) {
	dir := t.TempDir()
	log, err := openLauncherLog(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprint(log, "Authorization: Bearer "); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintln(log, "test-secret-abcdefgh"); err != nil {
		t.Fatal(err)
	}
	line := strings.Repeat("x", launcherLineLimit-1) + "\n"
	for i := 0; i < launcherLogLimit/launcherLineLimit*4; i++ {
		if _, err := fmt.Fprint(log, line); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := fmt.Fprintln(log, "token=another-test-secret"); err != nil {
		t.Fatal(err)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 3 {
		t.Fatalf("rotation inventory: %v %v", entries, err)
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || info.Size() > launcherLogLimit {
			t.Fatalf("unbounded log %s: %v", entry.Name(), err)
		}
		body, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil || strings.Contains(string(body), "another-test-secret") || strings.Contains(string(body), "test-secret-abcdefgh") {
			t.Fatalf("unredacted log %s: %v", entry.Name(), err)
		}
	}
}
