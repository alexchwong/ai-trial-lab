package ownership

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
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
const migrationClaimIntentFile = "lifecycle-migration-claim.json"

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
	if build.Disposition != "safety_rollout_candidate" || (!strings.HasPrefix(build.Target, "linux-") && !strings.HasPrefix(build.Target, "windows-")) ||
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
	if build.Kind == "candidate" {
		preview.Warning += " Confirm normal use only after independent qualification of this exact package manifest."
	}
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
	encoded, err := json.Marshal(preview)
	if err != nil {
		return err
	}
	previewDigest := digest(encoded)
	identity, err := readIdentity(root, path, selected)
	if errors.Is(err, os.ErrNotExist) {
		identity, err = newIdentity(root, path, selected)
		if err == nil {
			identity.PreviewDigest = previewDigest
			err = publishPrivateRecord(root, identityFile, identity, false)
		}
	}
	if err != nil {
		return err
	}
	// After a crash before the approval receipt, only the exact original
	// challenge can finish publishing the approval for this private identity.
	if identity.SnapshotDigest != preview.Snapshot.Digest || identity.PreviewDigest != previewDigest {
		return ErrMigrationApproval
	}
	return publishPrivateRecord(root, migrationApprovalFile, migrationApproval{
		PreviewDigest: previewDigest, IdentityDigest: identityDigest(identity), ConfirmedAt: store.Now(),
	}, false)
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
	preview, identity, err := approvedMigrationEvidence(ctx, e, path, build)
	if err != nil {
		return nil, err
	}
	if _, _, err := observeMigrationClaim(ctx, e, preview, identity); err != nil {
		return nil, err
	}
	return store.OpenWithMigrationSnapshot(filepath.Join(preview.Root, filepath.Base(path)), preview.Snapshot)
}

// Preserving the claim intent outside SQLite excludes automatic recreation
// after a v2 restore, even though its database cannot contain that intent.
func observeMigrationClaim(ctx context.Context, e engine.Engine, preview MigrationPreview, identity sidecar) (marker engine.VolumeInfo, present bool, err error) {
	var intent string
	intentErr := readMigrationRecord(filepath.Join(preview.Root, migrationClaimIntentFile), &intent)
	if intentErr != nil && !errors.Is(intentErr, os.ErrNotExist) || intentErr == nil && intent != identityDigest(identity) {
		return marker, false, ErrMigrationApproval
	}
	marker, err = e.VerifyLabClaim(ctx, identity.LabID, identity.Token, identity.RootDigest)
	if errors.Is(err, engine.ErrNotFound) && errors.Is(intentErr, os.ErrNotExist) {
		return marker, false, nil
	}
	if err != nil || preview.Snapshot.Schema != 2 {
		return marker, false, errors.Join(ErrMigrationApproval, err)
	}
	actual, err := e.ID(ctx)
	if err != nil || actual != identity.EngineID {
		return marker, false, ErrMigrationApproval
	}
	return marker, true, nil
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
	if approval.IdentityDigest != identityDigest(identity) || identity.SnapshotDigest != preview.Snapshot.Digest ||
		identity.PreviewDigest != "" && identity.PreviewDigest != approval.PreviewDigest {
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
	return ActivateWithLegacy(ctx, e, s, build, nil)
}

type LegacyObserver func(context.Context, Claim) ([]store.LegacyObjectEvidence, json.RawMessage, error)

// ActivateWithLegacy keeps arbitrary inventory outside deletion authority.
// A corroborated historical runtime or network can identify a non-empty
// engine, while a fresh root must still prove that the engine is unclaimed.
func ActivateWithLegacy(ctx context.Context, e engine.Engine, s *store.Store, build release.Identity, observe LegacyObserver) (Claim, error) {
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
	marker, existing, err := observeMigrationClaim(ctx, e, preview, identity)
	if err != nil {
		return Claim{}, err
	}
	if preview.Snapshot.Schema != 0 && observe == nil {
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
	if preview.Snapshot.Schema != 0 && (observe != nil || existing) {
		if err := reconcileInitialLegacy(ctx, e, s, preview, identity, observe, existing); err != nil {
			return Claim{}, err
		}
	} else {
		if err := e.RequireUnclaimedEngine(ctx); err != nil {
			return Claim{}, err
		}
	}
	if err := writeBinding(s, 0, binding{IdentityDigest: identityDigest(identity), State: "claim_intent"}); err != nil {
		return Claim{}, err
	}
	if _, err := os.Lstat(filepath.Join(preview.Root, migrationClaimIntentFile)); errors.Is(err, os.ErrNotExist) {
		if err := publishPrivateRecord(preview.Root, migrationClaimIntentFile, identityDigest(identity), false); err != nil {
			return Claim{}, err
		}
	} else if err != nil {
		return Claim{}, err
	}
	if existing {
		current, err := verifyMarker(ctx, e, identity)
		if err != nil || current.CreatedAt != marker.CreatedAt {
			return Claim{}, errors.Join(ErrMigrationApproval, err)
		}
		return establish(s, 1, identity, current)
	}
	marker, err = e.CreateLabClaim(ctx, identity.EngineID, identity.LabID, identity.Token, identity.RootDigest)
	if err != nil {
		return Claim{}, err
	}
	return establish(s, 1, identity, marker)
}

func reconcileInitialLegacy(ctx context.Context, e engine.Engine, s *store.Store, preview MigrationPreview, identity sidecar, observe LegacyObserver, restored bool) error {
	claim := Claim{LabID: identity.LabID, EngineID: identity.EngineID}
	var evidence []store.LegacyObjectEvidence
	var apps json.RawMessage
	if observe != nil {
		var err error
		evidence, apps, err = observe(ctx, claim)
		if err != nil {
			return err
		}
	}
	known := map[string]map[string]bool{"container": {}, "network": {}, "volume": {}, "image_ref": {}}
	corroborates := false
	for _, item := range evidence {
		object := item.Object
		if object.LabID != claim.LabID || object.EngineID != claim.EngineID || known[object.Kind] == nil {
			return store.ErrOwnershipChanged
		}
		state, err := observeEngineObject(ctx, e, object)
		if err != nil || state != "present" {
			return fmt.Errorf("legacy %s %s changed during migration", object.Kind, object.Locator)
		}
		key := object.Locator
		if object.Kind == "container" || object.Kind == "network" {
			key = object.Identity
			corroborates = corroborates || (object.Creation != "" && object.Provenance == "legacy_verified")
		}
		known[object.Kind][key] = true
	}
	unknown, err := unknownEngineObjects(ctx, e, known)
	if err != nil {
		return err
	}
	report, err := json.Marshal(struct {
		Scope               json.RawMessage `json:"recorded_scope"`
		Preserved           []string        `json:"unverified_preserved"`
		BindingCorroborated bool            `json:"engine_corroborated"`
	}{apps, unknown, corroborates})
	if err != nil {
		return err
	}
	if confirmed, err := e.ID(ctx); err != nil || confirmed != identity.EngineID {
		return ErrMigrationApproval
	}
	if err := s.RecordMigrationAdoption(claim.LabID, preview.Snapshot.Digest, evidence, report); err != nil {
		return err
	}
	if restored {
		if len(unknown) != 0 {
			return fmt.Errorf("%w: restored metadata cannot identify all ATL-pattern engine objects", ErrReconnectEvidence)
		}
		_, err := verifyMarker(ctx, e, identity)
		return err
	}
	if !corroborates {
		return e.RequireUnclaimedEngine(ctx)
	}
	if _, err := e.InspectVolume(ctx, engine.LabOwnerVolume); !errors.Is(err, engine.ErrNotFound) {
		return errors.New("an engine claim appeared during legacy migration")
	}
	return nil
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
