package ownership

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

var immutableImageRef = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]*@sha256:[a-f0-9]{64}$`)
var immutableImageID = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
var contentNamedHelper = regexp.MustCompile(`^atl/helper:[a-zA-Z0-9._-]+-([a-f0-9]{16})$`)

// CacheImageEligible accepts immutable references and ATL-created local
// helpers whose name embeds the recorded payload digest prefix.
func CacheImageEligible(object store.OwnedObject) bool {
	return object.Kind == "image_ref" && immutableImageID.MatchString(object.Identity) &&
		(immutableImageRef.MatchString(object.Locator) || object.Provenance == "created" && contentNamedHelper.MatchString(object.Locator))
}

func HelperContentMatches(ctx context.Context, e engine.Engine, ref string) bool {
	match := contentNamedHelper.FindStringSubmatch(ref)
	if len(match) == 0 {
		return true
	}
	out, _, err := e.R.Run(ctx, nil, "image", "inspect", "--format", `{{index .Config.Labels "atl.helper.sha256"}}`, ref)
	digest := strings.TrimSpace(string(out))
	return err == nil && len(digest) == 64 && immutableImageID.MatchString("sha256:"+digest) && strings.HasPrefix(digest, match[1])
}

type CacheResult struct {
	ObjectID string `json:"object_id"`
	Outcome  string `json:"outcome"`
	Reason   string `json:"reason,omitempty"`
}

// CleanupUnusedImages executes an admitted, exact preview on its established
// engine. The caller invokes it only if confirmation acquired the gate.
func CleanupUnusedImages(ctx context.Context, e engine.Engine, s *store.Store, admission store.MaintenanceAdmission) ([]CacheResult, error) {
	if !admission.Acquired || admission.Action != "cleanup_unused" {
		return nil, store.ErrMaintenancePreview
	}
	m, err := s.Maintenance(admission.ID)
	if err != nil {
		return nil, err
	}
	if m.State != store.MaintenanceRunning || m.Action != "cleanup_unused" || m.Digest != admission.Digest {
		return nil, store.ErrMaintenancePreview
	}
	claim, err := VerifyEstablished(ctx, e, s)
	if err != nil {
		return nil, err
	}
	var preview []store.OwnedObject
	if err := json.Unmarshal(m.Preview, &preview); err != nil {
		return nil, store.ErrMaintenancePreview
	}
	results := make([]CacheResult, 0, len(preview))
	state := store.MaintenanceSucceeded
	for seq, target := range preview {
		if target.LabID != claim.LabID {
			return results, store.ErrMaintenancePreview
		}
		if !CacheImageEligible(target) {
			results = append(results, CacheResult{target.ID, "preserved", "exact immutable image identity required"})
			continue
		}
		if target.EngineID != claim.EngineID {
			results = append(results, CacheResult{target.ID, "preserved", "different recorded engine"})
			continue
		}
		object, err := s.ReserveUnusedCacheObject(m.ID, seq, target.ID)
		if errors.Is(err, store.ErrOwnershipChanged) {
			results = append(results, CacheResult{target.ID, "preserved", "ownership or active references changed"})
			continue
		}
		if err != nil {
			return results, err
		}
		outcome, reason := removeUnusedImage(ctx, e, s, claim, object, m.ID, seq)
		if err := s.ObserveCacheRemoval(m.ID, seq, outcome); err != nil {
			return results, err
		}
		results = append(results, CacheResult{target.ID, outcome, reason})
		if outcome == "unresolved" || outcome == "not_dispatched" {
			state = store.MaintenanceAttention
			break
		}
	}
	body, err := json.Marshal(results)
	if err != nil {
		return results, err
	}
	return results, s.FinishMaintenance(m.ID, state, body)
}

func removeUnusedImage(ctx context.Context, e engine.Engine, s *store.Store, claim Claim, object store.OwnedObject, attempt string, seq int) (string, string) {
	if observed, err := VerifyEstablished(ctx, e, s); err != nil || observed != claim {
		return "not_dispatched", "engine ownership changed"
	}
	id, _, err := e.ImageInfo(ctx, object.Locator)
	if errors.Is(err, engine.ErrNotFound) {
		return "absent", "reference already absent"
	}
	if err != nil || id != object.Identity || !HelperContentMatches(ctx, e, object.Locator) {
		return "not_dispatched", "image identity could not be verified"
	}
	users, err := e.ContainersUsingImage(ctx, id)
	if err != nil {
		return "not_dispatched", "image users could not be inspected"
	}
	if len(users) != 0 {
		return "preserved", "running or stopped containers use this image"
	}
	current, _, err := e.ImageInfo(ctx, object.Locator)
	if err != nil || current != id {
		return "not_dispatched", "image identity changed before removal"
	}
	if err := s.BeginCacheRemovalDispatch(attempt, seq); err != nil {
		return "not_dispatched", "removal dispatch could not be journalled"
	}
	removeErr := e.RemoveImageRef(ctx, object.Locator)
	current, _, err = e.ImageInfo(ctx, object.Locator)
	if errors.Is(err, engine.ErrNotFound) {
		return "absent", "reference observed absent"
	}
	if removeErr != nil || err != nil || current != id {
		return "unresolved", "reference removal could not be verified"
	}
	return "unresolved", "reference is still present"
}

// ObserveInterruptedCache checks only effects from the original confirmed
// plan. An observed absence completes the durable receipt without a replay.
func ObserveInterruptedCache(ctx context.Context, e engine.Engine, s *store.Store, attempt store.Maintenance) error {
	if attempt.Action != "cleanup_unused" || attempt.State == store.MaintenancePreview {
		return store.ErrMaintenancePreview
	}
	claim, err := VerifyEstablished(ctx, e, s)
	if err != nil {
		return err
	}
	var targets []store.OwnedObject
	if json.Unmarshal(attempt.Preview, &targets) != nil {
		return store.ErrMaintenancePreview
	}
	state := store.MaintenanceSucceeded
	results := make([]CacheResult, 0, len(targets))
	for seq, target := range targets {
		if target.LabID != claim.LabID {
			return store.ErrOwnershipChanged
		}
		r, err := s.DB.QueryRow(`SELECT state,detail,owned_object_id,name,identity FROM lifecycle_effect WHERE maintenance_id=? AND seq=? AND effect='remove'`, attempt.ID, seq)
		if errors.Is(err, sqlite.ErrNoRows) {
			if target.EngineID != claim.EngineID || !CacheImageEligible(target) {
				results = append(results, CacheResult{target.ID, "preserved", "outside the eligible cache inventory"})
				continue
			}
			results = append(results, CacheResult{target.ID, "not_attempted", "a fresh review is required"})
			state = store.MaintenanceAttention
			continue
		}
		if err != nil || target.EngineID != claim.EngineID || !CacheImageEligible(target) || r.Str("owned_object_id") != target.ID || r.Str("identity") != target.Identity || r.Str("name") != target.Locator {
			return store.ErrOwnershipChanged
		}
		switch r.Str("state") {
		case "done":
			results = append(results, CacheResult{target.ID, "absent", "already recorded absent"})
		case "preserved":
			results = append(results, CacheResult{target.ID, "preserved", "previous effect preserved this reference"})
		case "intent", "unresolved":
			if r.Str("state") == "intent" && r.Str("detail") == "pre_dispatch" {
				if err := s.ObserveCacheRemoval(attempt.ID, seq, "not_dispatched"); err != nil {
					return err
				}
				results = append(results, CacheResult{target.ID, "preserved", "removal was not dispatched"})
				continue
			}
			_, _, err := e.ImageInfo(ctx, target.Locator)
			if errors.Is(err, engine.ErrNotFound) {
				if err := s.ObserveCacheRemoval(attempt.ID, seq, "absent"); err != nil {
					return err
				}
				results = append(results, CacheResult{target.ID, "absent", "observed absent after interruption"})
			} else {
				results = append(results, CacheResult{target.ID, "unresolved", "removal needs an exact observation and fresh review"})
				state = store.MaintenanceAttention
			}
		default:
			return fmt.Errorf("unexpected cache-effect state: %s", r.Str("state"))
		}
	}
	if again, err := VerifyEstablished(ctx, e, s); err != nil || again != claim {
		return store.ErrOwnershipChanged
	}
	body, err := json.Marshal(results)
	if err != nil {
		return err
	}
	return s.FinishMaintenance(attempt.ID, state, body)
}
