package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMigrationSnapshotPreviewLeavesSchemaAndPreservesExactCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "atl.db")
	s, err := OpenLegacy(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.SetSetting("fixture", "before-approval", -1); err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareMigrationSnapshot(path)
	if err != nil || prepared.Schema != 2 || prepared.Digest == "" {
		t.Fatalf("migration snapshot: %+v %v", prepared, err)
	}
	reobserved, err := ObserveMigrationSnapshot(path)
	if err != nil || reobserved != prepared {
		t.Fatalf("unchanged metadata no longer matches: %+v %v", reobserved, err)
	}
	row, err := s.DB.QueryRow("PRAGMA user_version")
	if err != nil || row.Int("user_version") != 2 {
		t.Fatalf("preview changed metadata schema: %v %v", row, err)
	}
	if err := s.SetSetting("fixture", "after-approval", -1); err != nil {
		t.Fatal(err)
	}
	if _, err := ObserveMigrationSnapshot(path); err == nil {
		t.Fatal("migration approval survived a metadata change")
	}
	if _, err := PrepareMigrationSnapshot(path); err == nil {
		t.Fatal("existing recovery snapshot was silently replaced")
	}
	digest, err := MetadataSnapshotDigest(prepared.Path)
	if err != nil || digest != prepared.Digest {
		t.Fatalf("the original snapshot was not preserved: %s %v", digest, err)
	}
}

func TestFreshMigrationPreviewRequiresNoMetadataFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "atl.db")
	prepared, err := PrepareMigrationSnapshot(path)
	if err != nil || prepared != (MigrationSnapshot{}) {
		t.Fatalf("unexpected fresh root preview: %+v %v", prepared, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("preparing approval created metadata: %v", err)
	}
}
