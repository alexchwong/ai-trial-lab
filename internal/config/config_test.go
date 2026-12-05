package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Regression: macOS limits Unix socket paths to 104 bytes; long run
// directories must fall back to a short owner-only directory.
func TestSocketPathShortensLongPaths(t *testing.T) {
	short := Paths{Run: "/x/run"}
	if p, _ := short.SocketPath("control.sock"); p != "/x/run/control.sock" {
		t.Fatal(p)
	}
	long := Paths{Run: filepath.Join(t.TempDir(), strings.Repeat("d", 120), "run")}
	p, err := long.SocketPath("control.sock")
	if err != nil {
		t.Fatal(err)
	}
	if len(p) > maxSocketPath || !strings.HasPrefix(p, "/tmp/ailab-") {
		t.Fatalf("socket path %q (%d bytes)", p, len(p))
	}
	fi, _ := os.Stat(filepath.Dir(p))
	if fi.Mode().Perm() != 0o700 {
		t.Fatalf("socket dir mode %o", fi.Mode().Perm())
	}
	p2, _ := long.SocketPath("control.sock")
	if p2 != p {
		t.Fatal("socket path not stable")
	}
	os.Chmod(filepath.Dir(p), 0o755)
	defer os.Remove(filepath.Dir(p))
	if _, err := long.SocketPath("control.sock"); err == nil {
		t.Fatal("non-owner-only socket directory accepted")
	}
}
