package resources

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

func TestSharedSearchIsCloudCapableWithEitherGrantOrder(t *testing.T) {
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "atl.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r := &Registry{S: s}
	if err := r.EnsureBuiltins(nil); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(dir, "private")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	private, err := r.RegisterFolder("Private", folder, "private", "owner")
	if err != nil {
		t.Fatal(err)
	}
	shared := contract.Grant{ResourceID: SharedSearch}
	data := contract.Grant{ResourceID: private.ID}
	if err := r.CheckPrivacy([]contract.Grant{shared}, false); err != nil {
		t.Fatal(err)
	}
	if err := r.CheckPrivacy([]contract.Grant{shared}, true); !errors.Is(err, ErrPolicy) {
		t.Fatalf("private app gained shared search: %v", err)
	}
	for _, grants := range [][]contract.Grant{{shared, data}, {data, shared}} {
		if err := r.CheckPrivacy(grants, false); !errors.Is(err, ErrPolicy) {
			t.Fatalf("public app gained both shared search and private data: %v", err)
		}
	}
}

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
