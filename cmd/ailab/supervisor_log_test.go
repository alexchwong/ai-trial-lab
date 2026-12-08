package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/redact"
)

func TestSupervisorLogRetention(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	redactor := redact.Redactor{Paths: map[string]string{"/private/abc": "<private>"}}
	first, err := openSupervisorLog(dir, redactor)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := openSupervisorLog(dir, redactor)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	var workers sync.WaitGroup
	for _, log := range []*supervisorLog{first, second} {
		workers.Add(1)
		go func() {
			defer workers.Done()
			message := append(bytes.Repeat([]byte("x"), supervisorMessageLimit-1), '\n')
			for range 175 {
				if _, err := log.Write(message); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	workers.Wait()
	if _, err := first.Write(bytes.Repeat([]byte("z"), supervisorMessageLimit+1)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintln(second, "an error in /private/abc with token=testingsecret"); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(dir, supervisorLogName+"*"))
	if err != nil || len(files) != 3 {
		t.Fatalf("expected active and two rotated logs, got %v %v", files, err)
	}
	for _, path := range files {
		info, err := os.Stat(path)
		if err != nil || info.Size() > supervisorLogLimit || info.Mode().Perm() != 0o600 {
			t.Fatalf("invalid log %s: %v %v", path, info, err)
		}
	}
	active, err := os.ReadFile(filepath.Join(dir, supervisorLogName))
	if err != nil || !strings.Contains(string(active), "[oversized diagnostic omitted]\nan error in <private> with token=[REDACTED]\n") {
		t.Fatal("bounded diagnostic and redaction were not retained")
	}
}

func TestSupervisorLogPreservesUnverifiedFile(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "logs")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "user.log")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, supervisorLogName+".2")); err != nil {
		t.Fatal(err)
	}
	log, err := openSupervisorLog(dir, redact.Redactor{})
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	if _, err := fmt.Fprintln(log, "diagnostic"); err == nil {
		t.Fatal("accepted an unverified rotated file")
	}
	if contents, err := os.ReadFile(outside); err != nil || string(contents) != "keep" {
		t.Fatalf("user file changed: %v", err)
	}
}
