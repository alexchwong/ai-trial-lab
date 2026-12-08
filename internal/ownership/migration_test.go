package ownership

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/release"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

func TestMigrationApprovalBindsExactPackageEngineRootAndSnapshot(t *testing.T) {
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "config")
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
	if err := ConfirmMigration(ctx, e, path, candidate, preview.Challenge); err != nil {
		t.Fatal(err)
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
}
