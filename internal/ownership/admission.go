package ownership

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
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
	root, err := canonicalRoot(s.DB.Path())
	if err != nil {
		return Claim{}, err
	}
	f, err := openPrivateFile(filepath.Join(root, initializationFile))
	if err != nil {
		return Claim{}, errors.New("metadata_unsupported: current database lacks established ownership or first-initialization evidence")
	}
	defer f.Close()
	const limit = 8192
	body, err := io.ReadAll(io.LimitReader(f, limit+1))
	var intent initialization
	if err != nil || len(body) > limit || contract.DecodeJSON(body, &intent) != nil ||
		intent.Root != root || !secretToken.MatchString(intent.Attempt) || intent.Engine == "" {
		return Claim{}, errors.New("metadata_unsupported: unverified first initialization")
	}
	attempt, _, err := s.GetSetting(initializationKey)
	if err != nil || attempt != intent.Attempt {
		return Claim{}, errors.New("metadata_unsupported: database differs from the first-initialization receipt")
	}
	return acquireFresh(ctx, e, s, intent.Engine)
}
