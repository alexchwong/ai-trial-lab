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
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

const initializationFile = "lifecycle-initialization.json"
const initializationKey = "lifecycle.initialization"

type initialization struct {
	Attempt string `json:"attempt"`
	Root    string `json:"root"`
	Engine  string `json:"engine"`
}

// OpenNormal admits a current-schema database or initializes a genuinely empty
// target. The caller holds both applicable lifetime locks. expectedEngine is
// the engine observed during Windows setup and is required for a new WSL lab.
func OpenNormal(ctx context.Context, e engine.Engine, path string, allowFresh bool, expectedEngine string) (*store.Store, error) {
	info, err := os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() {
			return nil, errors.New("metadata_unsupported: preserve the existing non-regular database path")
		}
		version, err := store.MetadataSchema(path)
		if err != nil || version != store.SchemaVersion && version != store.PriorSafetySchema {
			return nil, errors.New("metadata_unsupported: preserve the existing database with an unsupported schema")
		}
		if err := inspectCurrentMetadata(path, version); err != nil {
			return nil, fmt.Errorf("metadata_unsupported: preserve the existing database: %w", err)
		}
		if version == store.PriorSafetySchema {
			db, err := sqlite.OpenReadOnly(path)
			if err != nil {
				return nil, err
			}
			_, verifyErr := VerifyEstablished(ctx, e, &store.Store{DB: db})
			closeErr := db.Close()
			if err := errors.Join(verifyErr, closeErr); err != nil {
				return nil, fmt.Errorf("metadata_unsupported: verify established engine ownership before transition: %w", err)
			}
			if err := store.AdvanceSafetyMetadata(path); err != nil {
				return nil, fmt.Errorf("metadata_unsupported: %w", err)
			}
		}
		s, err := store.OpenExistingSafety(path)
		if err != nil {
			return nil, fmt.Errorf("metadata_unsupported: preserve the existing database: %w", err)
		}
		return s, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if !allowFresh {
		return nil, errors.New("metadata_unsupported: database is missing from a previously selected installation")
	}
	root, err := canonicalRoot(path)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		// The launcher and instance lock can already have created these directories.
		if entry.IsDir() && (entry.Name() == "run" || entry.Name() == "logs") {
			continue
		}
		return nil, errors.New("metadata_unsupported: database is absent but local installation evidence remains; preserve the lab for inspection")
	}
	if err := RequireLocalSetupEngine(ctx, e); err != nil {
		return nil, err
	}
	id, err := e.ID(ctx)
	if err != nil || (expectedEngine != "" && expectedEngine != id) {
		return nil, errors.New("lab_engine_conflict: the selected engine could not be verified for initialization")
	}
	if err := e.RequireUnclaimedEngine(ctx); err != nil {
		return nil, err
	}
	intent := initialization{Attempt: rand.Text(), Root: root, Engine: id}
	if err := publishPrivateRecord(root, initializationFile, intent, false); err != nil {
		return nil, err
	}
	if err := store.InitializeCurrent(path, initializationKey, intent.Attempt); err != nil {
		return nil, fmt.Errorf("metadata_unsupported: preserve the interrupted initialization: %w", err)
	}
	return store.OpenExistingSafety(path)
}

// AdmitCurrentClaim verifies or observes an existing claim. A current schema
// alone cannot authorize a new claim: only the atomically published DB bearing
// the matching first-initialization receipt can do that.
func AdmitCurrentClaim(ctx context.Context, e engine.Engine, s *store.Store) (Claim, error) {
	_, rev, err := s.GetSetting(bindingKey)
	if err != nil {
		return Claim{}, err
	}
	if rev != 0 {
		return AcquireFresh(ctx, e, s)
	}
	intent, err := readInitialization(s)
	if err != nil {
		return Claim{}, err
	}
	if err := RequireLocalSetupEngine(ctx, e); err != nil {
		return Claim{}, err
	}
	return acquireFresh(ctx, e, s, intent.Engine)
}

// RequireLocalSetupEngine verifies the actual selected Docker context before
// first-setup authorization or Windows installation readiness.
func RequireLocalSetupEngine(ctx context.Context, e engine.Engine) error {
	if endpoint := os.Getenv("DOCKER_HOST"); endpoint != "" && !strings.HasPrefix(endpoint, "unix://") {
		return errors.New("engine_unavailable: setup requires a local Linux Docker endpoint")
	}
	p := e.Probe(ctx)
	if !p.Reachable || !p.Local || p.OS != "linux" {
		return errors.New("engine_unavailable: setup requires a reachable local Linux Docker engine")
	}
	return nil
}

func readInitialization(s *store.Store) (initialization, error) {
	root, err := canonicalRoot(s.DB.Path())
	if err != nil {
		return initialization{}, err
	}
	f, err := openPrivateFile(filepath.Join(root, initializationFile))
	if err != nil {
		return initialization{}, errors.New("metadata_unsupported: current database lacks established ownership or first-initialization evidence")
	}
	defer f.Close()
	const limit = 8192
	body, err := io.ReadAll(io.LimitReader(f, limit+1))
	var intent initialization
	if err != nil || len(body) > limit || contract.DecodeJSON(body, &intent) != nil ||
		intent.Root != root || !secretToken.MatchString(intent.Attempt) || intent.Engine == "" {
		return initialization{}, errors.New("metadata_unsupported: unverified first initialization")
	}
	attempt, _, err := s.GetSetting(initializationKey)
	if err != nil || attempt != intent.Attempt {
		return initialization{}, errors.New("metadata_unsupported: database differs from the first-initialization receipt")
	}
	return intent, nil
}

// Reject orphaned local identity before a writable SQLite handle or ordinary
// recovery workers can touch its evidence. A matched local envelope alone
// confers no engine authority; Startup verifies or observes the live claim.
func inspectCurrentMetadata(path string, expected int) error {
	db, err := sqlite.OpenReadOnly(path)
	if err != nil {
		return err
	}
	defer db.Close()
	version, err := db.QueryRow("PRAGMA user_version")
	if err != nil || version.Int("user_version") != int64(expected) {
		return errors.New("the database does not use the current schema")
	}
	s := &store.Store{DB: db}
	raw, rev, err := s.GetSetting(bindingKey)
	if err != nil {
		return err
	}
	if rev == 0 {
		_, err := readInitialization(s)
		return err
	}
	root, err := canonicalRoot(path)
	if err != nil {
		return err
	}
	sidecar, err := readIdentity(root, path, "")
	if err != nil {
		return err
	}
	var saved binding
	if err := contract.DecodeJSON([]byte(raw), &saved); err != nil {
		return err
	}
	d := identityDigest(sidecar)
	switch saved.State {
	case "established", "claim_intent", "retired", "retired_marker_pending":
		if d == saved.IdentityDigest {
			return nil
		}
	case "fresh_lab_intent", "rebind_intent":
		if d == saved.IdentityDigest || d == saved.PendingIdentityDigest {
			return nil
		}
	}
	return errors.New("local ownership binding and lab identity differ")
}

func VerifiedRetired(s *store.Store) bool {
	root, err := canonicalRoot(s.DB.Path())
	if err != nil {
		return false
	}
	identity, err := readIdentity(root, s.DB.Path(), "")
	if err != nil {
		return false
	}
	raw, _, err := s.GetSetting(bindingKey)
	var saved binding
	if err != nil || json.Unmarshal([]byte(raw), &saved) != nil || saved.State != "retired" ||
		saved.IdentityDigest != identityDigest(identity) {
		return false
	}
	retirement, err := s.Maintenance(saved.MaintenanceID)
	return err == nil && retirement.Action == "remove_lab" && retirement.State == store.MaintenanceSucceeded
}
