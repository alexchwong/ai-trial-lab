package ownership

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

var immutableImageRef = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]*@sha256:[a-f0-9]{64}$`)
var immutableImageID = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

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
		if target.Kind != "image_ref" || !immutableImageRef.MatchString(target.Locator) || !immutableImageID.MatchString(target.Identity) {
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
		outcome, reason := removeUnusedImage(ctx, e, s, claim, object)
		if err := s.ObserveCacheRemoval(m.ID, seq, outcome); err != nil {
			return results, err
		}
		results = append(results, CacheResult{target.ID, outcome, reason})
		if outcome == "unresolved" {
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

func removeUnusedImage(ctx context.Context, e engine.Engine, s *store.Store, claim Claim, object store.OwnedObject) (string, string) {
	if observed, err := VerifyEstablished(ctx, e, s); err != nil || observed != claim {
		return "unresolved", "engine ownership changed"
	}
	id, _, err := e.ImageInfo(ctx, object.Locator)
	if errors.Is(err, engine.ErrNotFound) {
		return "absent", "reference already absent"
	}
	if err != nil || id != object.Identity {
		return "unresolved", "image identity could not be verified"
	}
	users, err := e.ContainersUsingImage(ctx, id)
	if err != nil {
		return "unresolved", "image users could not be inspected"
	}
	if len(users) != 0 {
		return "preserved", "running or stopped containers use this image"
	}
	current, _, err := e.ImageInfo(ctx, object.Locator)
	if err != nil || current != id {
		return "unresolved", "image identity changed before removal"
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
