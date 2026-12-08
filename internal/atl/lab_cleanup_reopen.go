package atl

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/ownership"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// observeInterruptedLabCleanup only settles already-issued work. Any targets
// outside those receipts need another owner-approved preview.
func (l *Lab) observeInterruptedLabCleanup(ctx context.Context, attempt store.Maintenance) error {
	if attempt.Action != "remove_lab" {
		return store.ErrMaintenancePreview
	}
	retirement, err := ownership.ObserveLabRetirement(ctx, l.claimEngine(), l.S)
	if err != nil || retirement == "retired" {
		return err
	}
	if retirement == "pending" {
		return l.finishLabCleanup(attempt.ID, labCleanupResult{State: store.MaintenanceAttention,
			RetirementPending: true, Message: "The last ownership marker remains. Review its exact removal before retrying."})
	}
	var plan store.LabCleanupPreview
	if json.Unmarshal(attempt.Preview, &plan) != nil {
		return store.ErrMaintenancePreview
	}
	claim, err := ownership.VerifyEstablished(ctx, l.claimEngine(), l.S)
	if err != nil || claim.LabID != plan.Lab || claim.EngineID != plan.Engine {
		return store.ErrOwnershipChanged
	}
	result := labCleanupResult{State: store.MaintenanceAttention}
	result.DataDeleted = plan.DeleteData
	result.Message = "Previous cleanup effects were observed. Remaining resources need a fresh removal preview."
	for index, target := range plan.Plan.Targets {
		r, err := l.S.DB.QueryRow(`SELECT name,identity,owned_object_id,state FROM lifecycle_effect
WHERE maintenance_id=? AND seq=? AND effect='stop'`, attempt.ID, index)
		if errors.Is(err, sqlite.ErrNoRows) {
			continue
		}
		if err != nil || r.Str("name") != target.Name || r.Str("identity") != target.Identity || r.Str("owned_object_id") != target.ObjectID {
			return store.ErrOwnershipChanged
		}
		if r.Str("state") == "done" {
			continue
		}
		container, err := l.Eng.ContainerState(ctx, target.Identity)
		stopped := err == nil && container.ID == target.Identity && container.Name == target.Name && !container.Running &&
			(container.State == "exited" || container.State == "dead" || container.State == "created")
		if errors.Is(err, engine.ErrNotFound) || stopped {
			if err := l.S.ObserveMaintenanceEffect(attempt.ID, index, "done", `{"outcome":"stopped_externally","data_consistency":"unverified"}`); err != nil {
				return err
			}
		}
	}
	seq := len(plan.Plan.Targets)
	for _, target := range plan.Targets {
		o := target.Object
		item := labCleanupItem{Kind: o.Kind, Locator: o.Locator, Outcome: target.Disposition, Reason: target.Reason}
		if target.Disposition == "remove" {
			item, err = l.observeLabRemoval(ctx, attempt.ID, seq, o)
			if err != nil {
				return err
			}
			seq++
		}
		result.Targets = append(result.Targets, item)
	}
	if again, err := ownership.VerifyEstablished(ctx, l.claimEngine(), l.S); err != nil || again != claim {
		return store.ErrOwnershipChanged
	}
	return l.finishLabCleanup(attempt.ID, result)
}

func (l *Lab) observeLabRemoval(ctx context.Context, attempt string, seq int, o store.OwnedObject) (labCleanupItem, error) {
	item := labCleanupItem{Kind: o.Kind, Locator: o.Locator}
	r, err := l.S.DB.QueryRow(`SELECT name,kind,identity,owned_object_id,state,detail FROM lifecycle_effect
WHERE maintenance_id=? AND seq=? AND effect='remove'`, attempt, seq)
	if errors.Is(err, sqlite.ErrNoRows) {
		item.Outcome, item.Reason = "not_attempted", "The prior cleanup did not issue this removal."
		return item, nil
	}
	if err != nil || r.Str("name") != o.Locator || r.Str("identity") != o.Identity || r.Str("kind") != o.Kind || r.Str("owned_object_id") != o.ID {
		return item, store.ErrOwnershipChanged
	}
	switch r.Str("state") {
	case "done":
		item.Outcome, item.Reason = "absent", r.Str("detail")
	case "preserved":
		item.Outcome, item.Reason = "preserved", r.Str("detail")
	case "intent", "unresolved":
		switch o.Kind {
		case "container":
			_, err = l.Eng.ContainerState(ctx, o.Identity)
		case "network":
			_, err = l.Eng.InspectNetwork(ctx, o.Locator)
		case "volume":
			_, err = l.Eng.InspectVolume(ctx, o.Locator)
		case "image_ref":
			_, _, err = l.Eng.ImageInfo(ctx, o.Locator)
		default:
			return item, store.ErrOwnershipChanged
		}
		item.Outcome, item.Reason = "unresolved", "Removal still needs an exact engine observation."
		if errors.Is(err, engine.ErrNotFound) {
			item.Outcome, item.Reason = "absent", "Observed absent after interruption."
		}
		return item, l.S.ObserveLabCleanupTarget(attempt, seq, item.Outcome, item.Reason)
	default:
		return item, store.ErrMaintenanceUnreconciled
	}
	return item, nil
}
