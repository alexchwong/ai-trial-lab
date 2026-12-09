package ownership

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

func TestNormalAdmissionPublishesCurrentSchemaAndObservesOneClaim(t *testing.T) {
	d := &testDaemon{id: "prepared-engine"}
	e := engine.Engine{R: d}
	root := filepath.Join(t.TempDir(), "metadata")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "atl.db")
	s, err := OpenNormal(t.Context(), e, path, true, d.id)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if version, err := store.MetadataSchema(path); err != nil || version != store.SchemaVersion {
		t.Fatalf("interrupted launch exposed a partial database: %d, %v", version, err)
	}
	if _, err := os.Lstat(path + ".v2.snapshot"); !os.IsNotExist(err) || d.creates != 0 {
		t.Fatal("initialization created a snapshot or claimed the engine before admission")
	}
	s, err = OpenNormal(t.Context(), e, path, false, "")
	if err != nil {
		t.Fatal(err)
	}
	d.id = "switched-engine"
	if _, err := AdmitCurrentClaim(t.Context(), e, s); err == nil || d.creates != 0 {
		t.Fatal("the persisted initialization authorized a changed engine")
	}
	d.id = "prepared-engine"
	claim, err := AdmitCurrentClaim(t.Context(), e, s)
	if err != nil || claim.LabID == "" || d.creates != 1 {
		t.Fatalf("could not recover and establish the exact fresh claim: %v", err)
	}
	if repeat, err := AdmitCurrentClaim(t.Context(), e, s); err != nil || repeat != claim || d.creates != 1 {
		t.Fatalf("current schema did not reopen its original claim: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".lost"); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenNormal(t.Context(), e, path, true, d.id); err == nil || d.creates != 1 {
		t.Fatal("missing DB with surviving claim was admitted as fresh")
	}
}

func TestNormalAdmissionPreservesIncompatibleFiles(t *testing.T) {
	for _, fixture := range []struct {
		name    string
		version int
		body    []byte
	}{
		{"empty", -1, []byte{}},
		{"corrupt", -1, []byte("not a database")},
		{"schema-zero", 0, nil},
		{"older", 2, nil},
		{"newer", store.SchemaVersion + 1, nil},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			d := &testDaemon{id: "engine"}
			e := engine.Engine{R: d}
			path := filepath.Join(t.TempDir(), "atl.db")
			if fixture.version >= 0 {
				db, err := sqlite.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := db.Exec("CREATE TABLE sentinel (name TEXT)"); err != nil {
					t.Fatal(err)
				}
				if _, _, err := db.Exec("PRAGMA user_version=" + strconv.Itoa(fixture.version)); err != nil {
					t.Fatal(err)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(path, fixture.body, 0o600); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := OpenNormal(t.Context(), e, path, true, d.id); err == nil {
				t.Fatal("admitted unsupported metadata")
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) || d.creates != 0 {
				t.Fatal("admission changed unsupported data or engine")
			}
		})
	}
}

func TestNormalAdmissionRefusesUnprovenAndInterruptedState(t *testing.T) {
	d := &testDaemon{id: "engine"}
	e := engine.Engine{R: d}
	s := claimStore(t)
	if _, err := AdmitCurrentClaim(t.Context(), e, s); err == nil || d.creates != 0 {
		t.Fatal("schema alone was sufficient to authorize an engine claim")
	}
	path := filepath.Join(t.TempDir(), "atl.db")
	root := filepath.Dir(path)
	if err := publishPrivateRecord(root, initializationFile, initialization{Attempt: "interrupted", Root: root, Engine: d.id}, false); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(root, ".initializing-db-interrupted")
	if err := os.WriteFile(stage, []byte("incomplete database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenNormal(t.Context(), e, path, true, d.id); err == nil || d.creates != 0 {
		t.Fatal("interrupted unpublished state was silently replaced")
	}
	if body, err := os.ReadFile(stage); err != nil || string(body) != "incomplete database" {
		t.Fatal("the interrupted stage was not preserved")
	}
}

func TestNormalAdmissionRefusesRemoteDockerBeforePublishing(t *testing.T) {
	root := filepath.Join(t.TempDir(), "metadata")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "atl.db")
	d := &testDaemon{id: "remote", endpoint: "ssh://docker.example"}
	e := engine.Engine{R: d}
	if _, err := OpenNormal(t.Context(), e, path, true, d.id); err == nil {
		t.Fatal("accepted an empty remote Docker context")
	}
	d.endpoint = "unix:///var/run/docker.sock"
	t.Setenv("DOCKER_HOST", "tcp://docker.example:2375")
	if _, err := OpenNormal(t.Context(), e, path, true, d.id); err == nil {
		t.Fatal("accepted a remote explicit Docker endpoint")
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 || d.creates != 0 {
		t.Fatal("remote refusal created initialization or ownership state")
	}
}
