// Package ownership binds one metadata root to one engine. The caller holds
// the supervisor lifetime lock and must complete metadata/engine admission
// before acquiring a fresh claim.
package ownership

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

const identityFile = "lab-identity.json"
const bindingKey = "lifecycle.lab_binding"

type sidecar struct {
	Schema         int    `json:"schema"`
	LabID          string `json:"lab_id"`
	Token          string `json:"claim_token"`
	RootDigest     string `json:"root_digest"`
	EngineID       string `json:"engine_id"`
	SnapshotDigest string `json:"snapshot_sha256,omitempty"`
	PreviewDigest  string `json:"migration_preview_sha256,omitempty"`
}

type binding struct {
	IdentityDigest        string `json:"identity_sha256"`
	State                 string `json:"state"`
	CreatedAt             string `json:"marker_created_at,omitempty"`
	PendingIdentityDigest string `json:"pending_identity_sha256,omitempty"`
	MaintenanceID         string `json:"maintenance_id,omitempty"`
}

// Claim holds only non-secret data safe to report to the owner.
type Claim struct {
	LabID     string
	EngineID  string
	CreatedAt string
}

var labUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
var secretToken = regexp.MustCompile(`^[A-Z2-7]{26}$`)

// AcquireFresh claims an engine only when no claim or ATL inventory has been
// observed. An interrupted claim attempt is observed but never issued again.
// Existing matching claims are verified and returned without an engine write.
func AcquireFresh(ctx context.Context, e engine.Engine, s *store.Store) (Claim, error) {
	return acquireFresh(ctx, e, s, "")
}

func acquireFresh(ctx context.Context, e engine.Engine, s *store.Store, expectedEngine string) (Claim, error) {
	row, err := s.DB.QueryRow("PRAGMA user_version")
	if err != nil || row.Int("user_version") != int64(store.SchemaVersion) {
		return Claim{}, errors.New("lab ownership requires the admitted schema-3 store")
	}
	root, err := canonicalRoot(s.DB.Path())
	if err != nil {
		return Claim{}, err
	}
	raw, rev, err := s.GetSetting(bindingKey)
	if err != nil {
		return Claim{}, err
	}
	id, err := e.ID(ctx)
	if err != nil {
		return Claim{}, err
	}
	if expectedEngine != "" && expectedEngine != id {
		return Claim{}, errors.New("lab_engine_conflict: engine changed after initialization")
	}
	record, err := readIdentity(root, s.DB.Path(), id)
	if rev != 0 {
		if err != nil {
			return Claim{}, fmt.Errorf("verify recorded lab identity: %w", err)
		}
		var saved binding
		if json.Unmarshal([]byte(raw), &saved) != nil || saved.IdentityDigest != identityDigest(record) ||
			(saved.State != "claim_intent" && saved.State != "established") {
			return Claim{}, errors.New("lab_engine_conflict: store and sidecar identity do not match")
		}
		marker, err := verifyMarker(ctx, e, record)
		if err != nil {
			return Claim{}, err
		}
		if saved.State == "claim_intent" {
			return establish(s, rev, record, marker)
		}
		if saved.CreatedAt != marker.CreatedAt {
			return Claim{}, errors.New("lab_engine_conflict: recorded marker timestamp changed; explicit recovery is required")
		}
		return claimResult(record, marker), nil
	}
	if err == nil {
		return Claim{}, errors.New("lab_engine_conflict: identity sidecar exists without its store binding; explicit recovery is required")
	}
	if !errors.Is(err, os.ErrNotExist) {
		return Claim{}, err
	}
	if err := e.RequireUnclaimedEngine(ctx); err != nil {
		return Claim{}, err
	}
	record, err = prepareIdentity(root, s.DB.Path(), id)
	if err != nil {
		return Claim{}, err
	}
	if err := writeBinding(s, 0, binding{IdentityDigest: identityDigest(record), State: "claim_intent"}); err != nil {
		return Claim{}, err
	}
	if err := e.RequireUnclaimedEngine(ctx); err != nil {
		return Claim{}, err
	}
	marker, err := e.CreateLabClaim(ctx, id, record.LabID, record.Token, record.RootDigest)
	if err != nil {
		return Claim{}, err
	}
	return establish(s, 1, record, marker)
}

// VerifyEstablished admits no new claims and finishes no interrupted writes.
// Effect callers use it immediately before acting on an already bound lab.
func VerifyEstablished(ctx context.Context, e engine.Engine, s *store.Store) (Claim, error) {
	root, err := canonicalRoot(s.DB.Path())
	if err != nil {
		return Claim{}, err
	}
	selected, err := e.ID(ctx)
	if err != nil {
		return Claim{}, err
	}
	record, err := readIdentity(root, s.DB.Path(), selected)
	if err != nil {
		return Claim{}, err
	}
	raw, _, err := s.GetSetting(bindingKey)
	if err != nil {
		return Claim{}, err
	}
	var saved binding
	if json.Unmarshal([]byte(raw), &saved) != nil || saved.State != "established" || saved.IdentityDigest != identityDigest(record) {
		return Claim{}, errors.New("lab_engine_conflict: the established store and sidecar do not match")
	}
	marker, err := verifyMarker(ctx, e, record)
	if err != nil {
		return Claim{}, err
	}
	if saved.CreatedAt != marker.CreatedAt {
		return Claim{}, errors.New("lab_engine_conflict: recorded marker timestamp changed; explicit recovery is required")
	}
	return claimResult(record, marker), nil
}

func verifyMarker(ctx context.Context, e engine.Engine, record sidecar) (engine.VolumeInfo, error) {
	marker, err := e.VerifyLabClaim(ctx, record.LabID, record.Token, record.RootDigest)
	if errors.Is(err, engine.ErrNotFound) {
		return engine.VolumeInfo{}, errors.New("lab_engine_conflict: recorded marker is missing; explicit recovery is required")
	}
	if err != nil {
		return engine.VolumeInfo{}, err
	}
	id, err := e.ID(ctx)
	if err != nil || id != record.EngineID {
		return engine.VolumeInfo{}, errors.New("lab_engine_conflict: engine identity changed while verifying the marker")
	}
	return marker, nil
}

func establish(s *store.Store, rev int64, record sidecar, marker engine.VolumeInfo) (Claim, error) {
	if err := writeBinding(s, rev, binding{
		IdentityDigest: identityDigest(record), State: "established", CreatedAt: marker.CreatedAt,
	}); err != nil {
		return Claim{}, err
	}
	return claimResult(record, marker), nil
}

func claimResult(record sidecar, marker engine.VolumeInfo) Claim {
	return Claim{LabID: record.LabID, EngineID: record.EngineID, CreatedAt: marker.CreatedAt}
}

func canonicalRoot(metadata string) (string, error) {
	dir, err := filepath.Abs(filepath.Dir(metadata))
	if err != nil {
		return "", err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return "", errors.New("lab identity requires an owner-only metadata directory")
	}
	return dir, nil
}

func readIdentity(root, metadata, intendedEngine string) (sidecar, error) {
	f, err := openPrivateFile(filepath.Join(root, identityFile))
	if err != nil {
		return sidecar{}, err
	}
	defer f.Close()
	var record sidecar
	info, err := f.Stat()
	if err != nil || info.Size() > 4096 {
		return sidecar{}, errors.New("lab identity sidecar could not be read safely")
	}
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	if d.Decode(&record) != nil || !errors.Is(d.Decode(new(any)), io.EOF) ||
		record.Schema != 3 || !labUUID.MatchString(record.LabID) || !secretToken.MatchString(record.Token) ||
		record.PreviewDigest != "" && !migrationDigestPattern.MatchString(record.PreviewDigest) {
		return sidecar{}, errors.New("lab identity sidecar is invalid")
	}
	if record.RootDigest != digest([]byte(root)) || record.EngineID == "" || intendedEngine != "" && record.EngineID != intendedEngine {
		return sidecar{}, errors.New("lab_engine_conflict: root or engine differs from the lab identity")
	}
	snapshot, err := snapshotDigest(metadata)
	if err != nil {
		return sidecar{}, err
	}
	if record.SnapshotDigest != snapshot {
		return sidecar{}, errors.New("lab_engine_conflict: snapshot differs from the lab identity")
	}
	return record, nil
}

func prepareIdentity(root, metadata, intendedEngine string) (sidecar, error) {
	record, err := newIdentity(root, metadata, intendedEngine)
	if err != nil {
		return sidecar{}, err
	}
	return record, publishPrivateRecord(root, identityFile, record, false)
}

func newIdentity(root, metadata, intendedEngine string) (sidecar, error) {
	snapshot, err := snapshotDigest(metadata)
	if err != nil {
		return sidecar{}, err
	}
	var bytes [16]byte
	rand.Read(bytes[:])
	bytes[6] = bytes[6]&0x0f | 0x40
	bytes[8] = bytes[8]&0x3f | 0x80
	id := fmt.Sprintf("%x-%x-%x-%x-%x", bytes[:4], bytes[4:6], bytes[6:8], bytes[8:10], bytes[10:])
	record := sidecar{Schema: 3, LabID: id, Token: rand.Text(), RootDigest: digest([]byte(root)),
		EngineID: intendedEngine, SnapshotDigest: snapshot}
	return record, nil
}

func publishPrivateRecord(root, name string, record any, replace bool) error {
	stage, err := os.CreateTemp(root, ".lifecycle-record-")
	if err != nil {
		return err
	}
	defer os.Remove(stage.Name())
	writeErr := json.NewEncoder(stage).Encode(record)
	if writeErr == nil {
		writeErr = stage.Sync()
	}
	if err := errors.Join(writeErr, stage.Close()); err != nil {
		return err
	}
	dir, err := os.Open(root)
	if err != nil {
		return err
	}
	defer dir.Close()
	target := filepath.Join(root, name)
	if replace {
		err = os.Rename(stage.Name(), target)
	} else {
		err = os.Link(stage.Name(), target)
	}
	if err != nil {
		return err
	}
	return dir.Sync()
}

func snapshotDigest(metadata string) (string, error) {
	f, err := openPrivateFile(metadata + ".v2.snapshot")
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func openPrivateFile(path string) (*os.File, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return nil, errors.New("lab identity evidence must be an owner-only regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		f.Close()
		return nil, errors.New("lab identity evidence changed during inspection")
	}
	return f, nil
}

func writeBinding(s *store.Store, rev int64, v binding) error {
	data, _ := json.Marshal(v)
	return s.SetSetting(bindingKey, string(data), rev)
}

func identityDigest(record sidecar) string {
	data, _ := json.Marshal(record)
	return digest(data)
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
