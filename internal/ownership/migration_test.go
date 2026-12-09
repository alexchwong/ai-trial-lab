package ownership

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/release"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

func TestApprovedLegacyMigrationAdoptsOnlyCorroboratedInventory(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "config", "atl.db")
	legacy, err := store.OpenLegacy(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.SetSetting("bootstrap", `{"recorded":true}`, -1); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	runner := &reconnectTestDaemon{testDaemon: &testDaemon{id: "legacy-engine"}, foreign: true, containerID: strings.Repeat("c", 64)}
	e := engine.Engine{R: runner}
	build := release.Identity{Target: "linux-amd64", Disposition: "safety_rollout_candidate", Commit: strings.Repeat("a", 40),
		ManifestDigest: strings.Repeat("b", 64), Version: "0.1.0"}
	preview, err := PreviewMigration(ctx, e, path, build)
	if err != nil {
		t.Fatal(err)
	}
	if err := ConfirmMigration(ctx, e, path, build, preview.Challenge); err != nil {
		t.Fatal(err)
	}
	s, err := OpenApprovedMigration(ctx, e, path, build)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := ActivateApprovedClaim(ctx, e, s, build); err == nil || runner.creates != 0 {
		t.Fatal("legacy activation without historical observation attempted to claim the engine")
	}
	observe := func(_ context.Context, expected Claim) ([]store.LegacyObjectEvidence, json.RawMessage, error) {
		if runner.creates != 0 || expected.EngineID != "legacy-engine" {
			t.Fatal("observation ran after claim creation or on another engine")
		}
		return []store.LegacyObjectEvidence{{Object: store.OwnedObject{LabID: expected.LabID, EngineID: expected.EngineID,
			Kind: "container", Locator: "atl_runtime", Identity: runner.containerID, Creation: "historical-operation",
			ConfigDigest: "historic-config", Provenance: "legacy_verified", Scope: "app", OwnerID: "app"},
			Reference: store.ObjectReference{OwnerType: "app", OwnerID: "app", Role: "runtime"}}}, json.RawMessage(`{"apps":[]}`), nil
	}
	claim, err := ActivateWithLegacy(ctx, e, s, build, observe)
	if err != nil || runner.creates != 1 {
		t.Fatalf("could not activate the corroborated lab: %v", err)
	}
	result, err := s.Maintenance("legacy_migration_" + claim.LabID)
	if err != nil || !strings.Contains(result.Result, `"network atl_foreign"`) || !runner.foreign {
		t.Fatalf("unverified network was not preserved and reported: %+v %v", result, err)
	}
	owned, err := s.OwnedObjects(claim.LabID)
	if err != nil || len(owned) != 1 || owned[0].Identity != runner.containerID {
		t.Fatalf("migration adopted an unverified object: %+v %v", owned, err)
	}
	if _, err := ActivateWithLegacy(ctx, e, s, build, observe); err != nil || runner.creates != 1 {
		t.Fatalf("reopening repeated migration: %v", err)
	}
}

func TestMigrationApprovalBindsExactPackageEngineRootAndSnapshot(t *testing.T) {
	ctx := t.Context()
	link := filepath.Join(t.TempDir(), "metadata-link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(link, "config")
	path := filepath.Join(root, "atl.db")
	s, err := store.OpenLegacy(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetSetting("owner-data", "preserve me", -1); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	runner := &testDaemon{id: "engine-original"}
	e := engine.Engine{R: runner}
	candidate := release.Identity{Target: "linux-amd64", Disposition: "safety_rollout_candidate", Commit: strings.Repeat("a", 40),
		ManifestDigest: strings.Repeat("b", 64), Version: "0.1.0"}
	wrong := candidate
	wrong.Disposition = "safety_test_only"
	if _, err := PreviewMigration(ctx, e, path, wrong); !errors.Is(err, ErrMigrationApproval) {
		t.Fatalf("test-only package obtained approval: %v", err)
	}
	if _, err := os.Lstat(store.V2SnapshotPath(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("test-only package wrote a snapshot: %v", err)
	}
	preview, err := PreviewMigration(ctx, e, path, candidate)
	if err != nil || preview.Snapshot.Schema != 2 || preview.Challenge == "" {
		t.Fatalf("preview: %+v %v", preview, err)
	}
	wrong = candidate
	wrong.ManifestDigest = strings.Repeat("c", 64)
	if err := ConfirmMigration(ctx, e, path, wrong, preview.Challenge); !errors.Is(err, ErrMigrationApproval) {
		t.Fatalf("other archive with the same commit was approved: %v", err)
	}
	runner.id = "engine-replacement"
	if err := ConfirmMigration(ctx, e, path, candidate, preview.Challenge); !errors.Is(err, ErrMigrationApproval) {
		t.Fatalf("replacement engine was approved: %v", err)
	}
	runner.id = "engine-original"
	if err := ConfirmMigration(ctx, e, path, candidate, "wrong"); !errors.Is(err, ErrMigrationApproval) {
		t.Fatalf("wrong challenge was approved: %v", err)
	}
	prepared, err := newIdentity(preview.Root, path, runner.id)
	if err != nil {
		t.Fatal(err)
	}
	encodedPreview, err := json.Marshal(preview)
	if err != nil {
		t.Fatal(err)
	}
	prepared.PreviewDigest = digest(encodedPreview)
	if err := publishPrivateRecord(preview.Root, identityFile, prepared, false); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenApprovedMigration(ctx, e, path, candidate); err == nil {
		t.Fatal("interrupted approval allowed migration before the durable receipt")
	}
	if err := ConfirmMigration(ctx, e, path, candidate, preview.Challenge); err != nil {
		t.Fatal(err)
	}
	if observed, err := readIdentity(preview.Root, path, runner.id); err != nil || observed != prepared {
		t.Fatal("resuming interrupted approval changed the prepared identity")
	}
	if err := ConfirmMigration(ctx, e, path, candidate, preview.Challenge); !errors.Is(err, ErrMigrationApproval) {
		t.Fatalf("challenge replay was approved: %v", err)
	}
	if _, err := OpenApprovedMigration(ctx, e, path, wrong); !errors.Is(err, ErrMigrationApproval) {
		t.Fatalf("different manifest opened the approved store: %v", err)
	}
	upgraded, err := OpenApprovedMigration(ctx, e, path, candidate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { upgraded.Close() })
	value, _, err := upgraded.GetSetting("owner-data")
	if err != nil || value != "preserve me" || runner.creates != 0 {
		t.Fatalf("migration changed owner data or issued an engine effect: %q %v", value, err)
	}
	if _, err := store.OpenLegacy(path); err == nil {
		t.Fatal("legacy supervisor opened the migrated schema")
	}
	if _, err := OpenApprovedMigration(ctx, e, path, candidate); err == nil {
		t.Fatal("the consumed approval authorized a second migration")
	}
	claim, err := ActivateApprovedClaim(ctx, e, upgraded, candidate)
	if err != nil || runner.creates != 1 || claim.EngineID != runner.id {
		t.Fatalf("approved clean metadata did not bind the selected engine: %+v %v", claim, err)
	}
	if again, err := ActivateApprovedClaim(ctx, e, upgraded, candidate); err != nil || again != claim || runner.creates != 1 {
		t.Fatalf("reopening repeated claim creation: %+v %v", again, err)
	}
	if err := upgraded.Close(); err != nil {
		t.Fatal(err)
	}
	snapshot, err := os.ReadFile(preview.Snapshot.Path)
	if err != nil {
		t.Fatal(err)
	}
	copySnapshot := func() {
		t.Helper()
		copyPath := filepath.Join(root, "restored.db")
		if err := os.WriteFile(copyPath, snapshot, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(copyPath, path); err != nil {
			t.Fatal(err)
		}
	}
	copySnapshot()
	marker := runner.marker
	runner.marker = nil
	if _, err := OpenApprovedMigration(ctx, e, path, candidate); !errors.Is(err, ErrMigrationApproval) {
		t.Fatalf("restored snapshot was admitted on the engine without its marker: %v", err)
	}
	if version, err := store.MetadataSchema(path); err != nil || version != 2 {
		t.Fatalf("unverified recovery changed the v2 snapshot: schema %d, %v", version, err)
	}
	runner.marker = marker
	restored, err := OpenApprovedMigration(ctx, e, path, candidate)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if again, err := ActivateApprovedClaim(ctx, e, restored, candidate); err != nil || again != claim || runner.creates != 1 {
		t.Fatalf("the exact restored snapshot did not recover its claim: %+v %v", again, err)
	}
}
