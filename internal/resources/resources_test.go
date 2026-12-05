package resources

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// Regression (macOS CI): system symlinks such as /var -> /private/var must
// not make every folder unregistrable; the resolved path is stored instead.
func TestRegisterFolderStoresResolvedPath(t *testing.T) {
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "atl.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	real := filepath.Join(dir, "real")
	os.MkdirAll(real, 0o755)
	link := filepath.Join(dir, "link")
	os.Symlink(real, link)
	r := &Registry{S: s, Protected: []string{filepath.Join(dir, "config")}}
	res, err := r.RegisterFolder("L", link, "normal", "owner")
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(real)
	if res.Location != want {
		t.Fatalf("stored %q, want %q", res.Location, want)
	}
	os.MkdirAll(filepath.Join(dir, "config"), 0o700)
	if _, err := r.RegisterFolder("C", filepath.Join(dir, "config"), "normal", "owner"); err == nil {
		t.Fatal("protected path accepted")
	}
	if _, err := r.RegisterFolder("bad", "/", "normal", "owner"); err == nil {
		t.Fatal("root accepted")
	}
}
