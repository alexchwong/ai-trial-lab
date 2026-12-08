package ownership

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/release"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

const migrationPreviewFile = "lifecycle-migration-preview.json"
const migrationApprovalFile = "lifecycle-migration-approval.json"

var migrationDigestPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

var ErrMigrationApproval = errors.New("an owner approval bound to the exact migration preview is required")

type MigrationPreview struct {
	Schema       string                  `json:"schema"`
	Build        release.Identity        `json:"build"`
	Snapshot     store.MigrationSnapshot `json:"snapshot"`
	Root         string                  `json:"metadata_root"`
	IdentityPath string                  `json:"identity_path"`
	EngineID     string                  `json:"engine_id"`
	ExpiresAt    time.Time               `json:"expires_at"`
	Challenge    string                  `json:"challenge"`
	Warning      string                  `json:"warning"`
}

type migrationApproval struct {
	PreviewDigest  string `json:"preview_sha256"`
	IdentityDigest string `json:"identity_sha256"`
	ConfirmedAt    string `json:"confirmed_at"`
}

// PreviewMigration prepares non-destructive evidence. Its caller has verified
// the extracted build and holds the metadata root's lifetime lock.
func PreviewMigration(ctx context.Context, e engine.Engine, path string, build release.Identity) (MigrationPreview, error) {
	if build.Disposition != "safety_rollout_candidate" || !strings.HasPrefix(build.Target, "linux-") ||
		!migrationDigestPattern.MatchString(build.ManifestDigest) {
		return MigrationPreview{}, ErrMigrationApproval
	}
	root, path, selected, err := migrationTarget(ctx, e, path)
	if err != nil {
		return MigrationPreview{}, err
	}
	for _, key := range []string{migrationApprovalFile, identityFile} {
		if _, err := os.Lstat(filepath.Join(root, key)); !errors.Is(err, os.ErrNotExist) {
			return MigrationPreview{}, errors.New("existing migration or ownership evidence requires recovery")
		}
	}
	snap, err := store.PrepareMigrationSnapshot(path)
	if err != nil {
		return MigrationPreview{}, err
	}
	preview := MigrationPreview{Schema: "atl.migration-preview/1", Build: build, Snapshot: snap, Root: root,
		IdentityPath: filepath.Join(root, identityFile), EngineID: selected, ExpiresAt: time.Now().UTC().Add(15 * time.Minute),
		Challenge: rand.Text(), Warning: "Migration and engine claim prevent ordinary use of older ATL builds. The metadata snapshot contains no application data."}
	if f, err := openPrivateFile(filepath.Join(root, migrationPreviewFile)); err == nil {
		f.Close()
	} else if !errors.Is(err, os.ErrNotExist) {
		return MigrationPreview{}, err
	}
	if err := publishPrivateRecord(root, migrationPreviewFile, preview, true); err != nil {
		return MigrationPreview{}, err
	}
	return preview, nil
}

// ConfirmMigration prepares the stable identity sidecar for the reviewed
// snapshot and consumes the exact challenge. It starts no daemon mutation.
func ConfirmMigration(ctx context.Context, e engine.Engine, path string, build release.Identity, challenge string) error {
	if challenge == "" {
		return ErrMigrationApproval
	}
	root, path, selected, err := migrationTarget(ctx, e, path)
	if err != nil {
		return err
	}
	var preview MigrationPreview
	if err := readMigrationRecord(filepath.Join(root, migrationPreviewFile), &preview); err != nil {
		return err
	}
	if !preview.matches(build, root, selected) || preview.Challenge != challenge || !time.Now().Before(preview.ExpiresAt) {
		return ErrMigrationApproval
	}
	if _, err := os.Lstat(filepath.Join(root, migrationApprovalFile)); !errors.Is(err, os.ErrNotExist) {
		return ErrMigrationApproval
	}
	current, err := store.ObserveMigrationSnapshot(path)
	if err != nil {
		return err
	}
	if current != preview.Snapshot {
		return ErrMigrationApproval
	}
	if actual, err := e.ID(ctx); err != nil || actual != selected {
		return ErrMigrationApproval
	}
	if _, err := os.Lstat(filepath.Join(root, identityFile)); !errors.Is(err, os.ErrNotExist) {
		return ErrMigrationApproval
	}
	identity, err := newIdentity(root, path, selected)
	if err != nil {
		return err
	}
	if identity.SnapshotDigest != preview.Snapshot.Digest {
		return ErrMigrationApproval
	}
	encoded, err := json.Marshal(preview)
	if err != nil {
		return err
	}
	if err := publishPrivateRecord(root, migrationApprovalFile, migrationApproval{
		PreviewDigest: digest(encoded), IdentityDigest: identityDigest(identity), ConfirmedAt: store.Now(),
	}, false); err != nil {
		return err
	}
	return publishPrivateRecord(root, identityFile, identity, false)
}

func (p MigrationPreview) matches(build release.Identity, root, selected string) bool {
	return build.Disposition == "safety_rollout_candidate" && migrationDigestPattern.MatchString(build.ManifestDigest) &&
		p.Schema == "atl.migration-preview/1" && p.Root == root && p.IdentityPath == filepath.Join(root, identityFile) &&
		p.EngineID == selected && p.Build.ManifestDigest == build.ManifestDigest && p.Build.Commit == build.Commit &&
		p.Build.Target == build.Target && p.Build.Version == build.Version && p.Build.Disposition == build.Disposition
}

// OpenApprovedMigration applies only the metadata transaction. Binding the
// engine or adopting legacy resources are separate checked lifecycle steps.
func OpenApprovedMigration(ctx context.Context, e engine.Engine, path string, build release.Identity) (*store.Store, error) {
	preview, _, err := approvedMigrationEvidence(ctx, e, path, build)
	if err != nil {
		return nil, err
	}
	return store.OpenWithMigrationSnapshot(filepath.Join(preview.Root, filepath.Base(path)), preview.Snapshot)
}

func approvedMigrationEvidence(ctx context.Context, e engine.Engine, path string, build release.Identity) (MigrationPreview, sidecar, error) {
	root, path, selected, err := migrationTarget(ctx, e, path)
	if err != nil {
		return MigrationPreview{}, sidecar{}, err
	}
	var preview MigrationPreview
	if err := readMigrationRecord(filepath.Join(root, migrationPreviewFile), &preview); err != nil {
		return preview, sidecar{}, err
	}
	var approval migrationApproval
	if err := readMigrationRecord(filepath.Join(root, migrationApprovalFile), &approval); err != nil {
		return preview, sidecar{}, err
	}
	data, err := json.Marshal(preview)
	if err != nil {
		return preview, sidecar{}, err
	}
	confirmed, err := time.Parse(time.RFC3339Nano, approval.ConfirmedAt)
	if err != nil || !confirmed.Before(preview.ExpiresAt) || !preview.matches(build, root, selected) ||
		approval.PreviewDigest != digest(data) {
		return preview, sidecar{}, ErrMigrationApproval
	}
	identity, err := readIdentity(root, path, selected)
	if err != nil {
		return preview, sidecar{}, err
	}
	if approval.IdentityDigest != identityDigest(identity) || identity.SnapshotDigest != preview.Snapshot.Digest {
		return preview, sidecar{}, ErrMigrationApproval
	}
	if actual, err := e.ID(ctx); err != nil || actual != selected {
		return preview, sidecar{}, ErrMigrationApproval
	}
	return preview, identity, nil
}

// ActivateApprovedClaim completes the approved first binding for a clean lab.
// Existing legacy objects require reconciliation before they can be managed.
func ActivateApprovedClaim(ctx context.Context, e engine.Engine, s *store.Store, build release.Identity) (Claim, error) {
	_, rev, err := s.GetSetting(bindingKey)
	if err != nil {
		return Claim{}, err
	}
	if rev != 0 {
		// Observe an existing or interrupted intent. AcquireFresh never
		// repeats a durable but unobserved creation effect.
		return AcquireFresh(ctx, e, s)
	}
	preview, identity, err := approvedMigrationEvidence(ctx, e, s.DB.Path(), build)
	if err != nil {
		return Claim{}, err
	}
	if preview.Snapshot.Schema != 0 {
		apps, err := s.DB.QueryRow("SELECT COUNT(*) AS managed FROM app WHERE management_kind='managed'")
		if err != nil {
			return Claim{}, err
		}
		bootstrap, _, err := s.GetSetting("bootstrap")
		if err != nil {
			return Claim{}, err
		}
		if apps.Int("managed") != 0 || bootstrap != "" {
			return Claim{}, errors.New("legacy app or setup records require ownership reconciliation before a claim can be created")
		}
	}
	if err := e.RequireUnclaimedEngine(ctx); err != nil {
		return Claim{}, err
	}
	if err := writeBinding(s, 0, binding{IdentityDigest: identityDigest(identity), State: "claim_intent"}); err != nil {
		return Claim{}, err
	}
	marker, err := e.CreateLabClaim(ctx, identity.EngineID, identity.LabID, identity.Token, identity.RootDigest)
	if err != nil {
		return Claim{}, err
	}
	return establish(s, 1, identity, marker)
}

func migrationTarget(ctx context.Context, e engine.Engine, database string) (root, path, selected string, err error) {
	root, err = canonicalRoot(database)
	if err != nil {
		return "", "", "", err
	}
	selected, err = e.ID(ctx)
	return root, filepath.Join(root, filepath.Base(database)), selected, err
}

func readMigrationRecord(path string, out any) error {
	file, err := openPrivateFile(path)
	if err != nil {
		return err
	}
	defer file.Close()
	decoder := json.NewDecoder(io.LimitReader(file, 16384))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil || !errors.Is(decoder.Decode(new(any)), io.EOF) {
		return ErrMigrationApproval
	}
	return nil
}
