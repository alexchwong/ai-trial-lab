package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
)

// MigrationSnapshot describes a consistent, owner-only copy of the v2
// metadata. It contains no application data.
type MigrationSnapshot struct {
	Schema int    `json:"schema"`
	Path   string `json:"path,omitempty"`
	Digest string `json:"sha256,omitempty"`
}

func V2SnapshotPath(path string) string { return path + ".v2.snapshot" }

// PrepareMigrationSnapshot reads the existing store without a writable
// connection. The caller owns the lifetime lock and the metadata directory.
// An established recovery snapshot is preserved if it differs from today's
// metadata. The owner can restore the matching records through recovery.
func PrepareMigrationSnapshot(path string) (MigrationSnapshot, error) {
	return inspectMigrationSnapshot(path, true)
}

// ObserveMigrationSnapshot returns the digest of a fresh read-only snapshot
// without replacing the approved on-disk snapshot.
func ObserveMigrationSnapshot(path string) (MigrationSnapshot, error) {
	return inspectMigrationSnapshot(path, false)
}

// OpenWithMigrationSnapshot migrates metadata using the already published
// snapshot. The launcher must hold the lifetime lock and consume its approval
// before calling this path.
func OpenWithMigrationSnapshot(path string, approved MigrationSnapshot) (*Store, error) {
	current, err := ObserveMigrationSnapshot(path)
	if err != nil {
		return nil, err
	}
	if current != approved {
		return nil, errors.New("metadata changed after migration approval")
	}
	return openAtSchemaWithSnapshot(path, SchemaVersion, &approved)
}

func inspectMigrationSnapshot(path string, publish bool) (MigrationSnapshot, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if _, err := os.Lstat(V2SnapshotPath(path)); !errors.Is(err, os.ErrNotExist) {
			return MigrationSnapshot{}, errors.New("pre-existing migration snapshot requires matching metadata")
		}
		return MigrationSnapshot{}, nil
	}
	if err != nil {
		return MigrationSnapshot{}, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return MigrationSnapshot{}, errors.New("migration requires existing metadata to be a nonempty regular file")
	}
	db, err := sqlite.OpenReadOnly(path)
	if err != nil {
		return MigrationSnapshot{}, err
	}
	defer db.Close()
	row, err := db.QueryRow("PRAGMA user_version")
	if err != nil {
		return MigrationSnapshot{}, err
	}
	current := int(row.Int("user_version"))
	if current != legacySchemaVersion {
		return MigrationSnapshot{}, fmt.Errorf("migration preview requires schema %d metadata, observed schema %d", legacySchemaVersion, current)
	}
	target := V2SnapshotPath(path)
	previous, priorErr := MetadataSnapshotDigest(target)
	// A closed, byte-for-byte restoration is already the approved snapshot.
	// VACUUM can otherwise change SQLite header fields on a second copy.
	if priorErr == nil {
		wal, walErr := os.Lstat(path + "-wal")
		if errors.Is(walErr, os.ErrNotExist) || walErr == nil && wal.Mode().IsRegular() && wal.Size() == 0 {
			if exact, err := MetadataSnapshotDigest(path); err == nil && exact == previous {
				return MigrationSnapshot{Schema: current, Path: target, Digest: previous}, nil
			}
		}
	}
	parent := filepath.Dir(path)
	stage, err := os.MkdirTemp(parent, ".migration-preview-")
	if err != nil {
		return MigrationSnapshot{}, err
	}
	defer os.RemoveAll(stage)
	stagedPath := filepath.Join(stage, "metadata.db")
	if err := (&Store{DB: db, path: path}).snapshot(stagedPath); err != nil {
		return MigrationSnapshot{}, err
	}
	observed, err := MetadataSnapshotDigest(stagedPath)
	if err != nil {
		return MigrationSnapshot{}, err
	}
	previous, err = MetadataSnapshotDigest(target)
	if err == nil && previous != observed {
		return MigrationSnapshot{}, errors.New("the current metadata differs from the preserved migration snapshot")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return MigrationSnapshot{}, err
	}
	if errors.Is(err, os.ErrNotExist) {
		if !publish {
			return MigrationSnapshot{}, errors.New("approved migration snapshot is missing")
		}
		// Link publishes a new snapshot atomically and refuses an existing
		// destination, including an unexpected symlink or other file.
		if err := os.Link(stagedPath, target); err != nil {
			return MigrationSnapshot{}, err
		}
		dir, err := os.Open(parent)
		if err != nil {
			return MigrationSnapshot{}, err
		}
		defer dir.Close()
		if err := dir.Sync(); err != nil {
			return MigrationSnapshot{}, err
		}
	}
	return MigrationSnapshot{Schema: current, Path: target, Digest: observed}, nil
}

// MetadataSnapshotDigest verifies the file identity before and after reading.
func MetadataSnapshotDigest(path string) (string, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !before.Mode().IsRegular() || before.Mode().Perm()&0o077 != 0 {
		return "", errors.New("migration snapshot is not an owner-only regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	selected, err := file.Stat()
	if err != nil || !os.SameFile(before, selected) {
		return "", errors.New("migration snapshot identity changed before reading")
	}
	h := sha256.New()
	if _, err := io.Copy(h, file); err != nil {
		return "", err
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() || before.ModTime() != after.ModTime() {
		return "", errors.New("migration snapshot identity changed while reading")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
