package atl

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/ownership"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

type labCleanupResult struct {
	State             string            `json:"state"`
	Message           string            `json:"message"`
	Targets           []labCleanupItem  `json:"targets"`
	HostPaths         map[string]string `json:"host_paths"`
	DataDeleted       bool              `json:"delete_data_requested"`
	Retired           bool              `json:"retired"`
	RetirementPending bool              `json:"retirement_pending,omitempty"`
}

type labCleanupItem struct {
	Kind, Locator, Outcome, Reason string
}

func (l *Lab) previewLabCleanup(ctx context.Context, deleteData bool) (store.Maintenance, store.LabCleanupPreview, error) {
	preview, err := l.observeLabCleanup(ctx, deleteData)
	if err != nil {
		return store.Maintenance{}, preview, err
	}
	body, err := json.Marshal(preview)
	if err != nil {
		return store.Maintenance{}, preview, err
	}
	m, err := l.S.CreateMaintenancePreview("remove_lab", "", 0, body)
	return m, preview, err
}

func (l *Lab) observeLabCleanupRetry(ctx context.Context, parent string, requestedDeleteData *bool) (store.LabCleanupPreview, error) {
	m, err := l.S.Maintenance(parent)
	var prior store.LabCleanupPreview
	if err != nil || m.Action != "remove_lab" || json.Unmarshal(m.Preview, &prior) != nil {
		return store.LabCleanupPreview{}, store.ErrMaintenancePreview
	}
	if requestedDeleteData != nil && *requestedDeleteData != prior.DeleteData {
		return store.LabCleanupPreview{}, errors.New("Requested managed-data deletion conflicts with the parent cleanup plan.")
	}
	current, err := l.observeLabCleanup(ctx, prior.DeleteData)
	if err != nil || current.Lab != prior.Lab || current.Engine != prior.Engine {
		return current, errors.Join(store.ErrOwnershipChanged, err)
	}
	previous := make(map[string]store.LabCleanupTarget, len(prior.Targets))
	for _, target := range prior.Targets {
		previous[target.Object.ID] = target
	}
	for i, target := range current.Targets {
		before, known := previous[target.Object.ID]
		if target.Disposition == "remove" && (!known || before.Disposition != "remove" ||
			before.Object.Locator != target.Object.Locator || before.Object.Identity != target.Object.Identity) {
			current.Targets[i].Disposition, current.Targets[i].Reason = "preserve", "Outside the previous confirmed removal."
		}
	}
	previousRuntimes := make(map[string]string, len(prior.Plan.Targets))
	for _, target := range prior.Plan.Targets {
		previousRuntimes[target.ObjectID] = target.Identity
	}
	for _, target := range current.Plan.Targets {
		if previousRuntimes[target.ObjectID] != target.Identity {
			return current, store.ErrOwnershipChanged
		}
	}
	current.RetryOf = parent
	return current, nil
}

func (l *Lab) observeLabCleanup(ctx context.Context, deleteData bool) (store.LabCleanupPreview, error) {
	plan, err := l.planShutdown(ctx, false)
	if err != nil {
		return store.LabCleanupPreview{}, err
	}
	preview := store.LabCleanupPreview{Lab: plan.Lab, Engine: plan.Engine, DeleteData: deleteData, Plan: plan}
	objects, err := l.S.OwnedObjects(plan.Lab)
	if err != nil {
		return preview, err
	}
	removedRuntimes := map[string]bool{}
	for _, target := range plan.Targets {
		removedRuntimes[target.ObjectID] = true
	}
	for _, o := range objects {
		if o.State == "absent" {
			continue
		}
		target := store.LabCleanupTarget{Object: o, Disposition: "preserve"}
		switch {
		case o.Provenance == "borrowed":
			target.Reason = "Pre-existing or borrowed resource."
		case o.State != "present" || o.EngineID != plan.Engine || o.Provenance != "created" && o.Provenance != "legacy_verified":
			target.Disposition, target.Reason = "unresolved", "Recorded ownership or engine state requires reconciliation."
		case o.Kind == "volume" && !deleteData:
			target.Reason = "Keep app data was selected."
		case o.Kind == "image_ref" && !ownership.CacheImageEligible(o):
			target.Reason = "This image reference does not have a verified immutable digest."
		case o.Kind == "container" || o.Kind == "network" || o.Kind == "image_ref" || o.Kind == "volume":
			refs, err := l.S.ActiveObjectReferences(o.ID)
			if err != nil {
				return preview, err
			}
			target.Disposition = "remove"
			for _, ref := range refs {
				if ref.Role == "runtime" && ref.OwnerType == "container" && removedRuntimes[ref.OwnerID] {
					continue // this attachment must be retired by observed container removal first
				}
				if ref.Role == "attempt" || ref.Role == "recovery" || o.Kind == "volume" && (ref.OwnerID != o.OwnerID || ref.Role != "data") {
					target.Disposition, target.Reason = "preserve", "Still shared or required by an active attempt or recovery."
					break
				}
			}
		default:
			target.Reason = "Controller files, local metadata and user-selected files remain on the host."
		}
		preview.Targets = append(preview.Targets, target)
	}
	// Containers precede networks and images. Data is the last removal
	// category before the dedicated retirement check on the marker.
	rank := map[string]int{"container": 0, "network": 1, "image_ref": 2, "volume": 3, "local_path": 4}
	sort.SliceStable(preview.Targets, func(i, j int) bool {
		return rank[preview.Targets[i].Object.Kind] < rank[preview.Targets[j].Object.Kind]
	})
	return preview, nil
}

func (l *Lab) runLabCleanup(ctx context.Context, admission store.MaintenanceAdmission) (labCleanupResult, error) {
	result := labCleanupResult{State: store.MaintenanceAttention, Message: "Cleanup incomplete.", HostPaths: map[string]string{
		"metadata": l.Paths.Config, "data": l.Paths.Data, "runtime_files": l.Paths.Run, "package": l.ManifestDir}}
	if !admission.Acquired || admission.Action != "remove_lab" {
		return result, store.ErrMaintenancePreview
	}
	var signed store.LabCleanupPreview
	if err := json.Unmarshal(admission.Preview, &signed); err != nil {
		return result, store.ErrMaintenancePreview
	}
	result.DataDeleted = signed.DeleteData
	var current store.LabCleanupPreview
	var err error
	if signed.RetryOf == "" {
		current, err = l.observeLabCleanup(ctx, signed.DeleteData)
	} else {
		current, err = l.observeLabCleanupRetry(ctx, signed.RetryOf, &signed.DeleteData)
	}
	body, encodeErr := json.Marshal(current)
	if err != nil || encodeErr != nil || string(body) != string(admission.Preview) {
		result.Message = "The lab inventory changed. Review a fresh removal preview."
		return result, l.finishLabCleanup(admission.ID, result)
	}
	if err := l.stopLabCleanupTargets(ctx, admission.ID, signed.Plan); err != nil {
		if errors.Is(err, engine.ErrStopIncomplete) || errors.Is(err, engine.ErrStopUnknown) || errors.Is(err, errShutdownDependency) {
			result.Message = "A managed writer or its provider could not be verified stopped. Resources were preserved."
			return result, l.finishLabCleanup(admission.ID, result)
		}
		return result, err
	}
	retire, incomplete := true, false
	seq := len(signed.Plan.Targets)
	for pos, target := range signed.Targets {
		object := target.Object
		item := labCleanupItem{Kind: object.Kind, Locator: object.Locator, Outcome: target.Disposition, Reason: target.Reason}
		if target.Disposition != "remove" {
			retire = retire && object.Provenance == "borrowed"
			incomplete = incomplete || target.Disposition == "unresolved"
			result.Targets = append(result.Targets, item)
			continue
		}
		if err := l.S.ReserveLabCleanupTarget(admission.ID, seq, object); err != nil {
			return result, err
		}
		item.Outcome, item.Reason = l.removeLabCleanupTarget(ctx, signed, object)
		if err := l.S.ObserveLabCleanupTarget(admission.ID, seq, item.Outcome, item.Reason); err != nil {
			return result, err
		}
		result.Targets = append(result.Targets, item)
		seq++
		if item.Outcome != "absent" {
			retire = false
		}
		if item.Outcome == "unresolved" {
			incomplete = true
			for _, rest := range signed.Targets[pos+1:] {
				result.Targets = append(result.Targets, labCleanupItem{Kind: rest.Object.Kind, Locator: rest.Object.Locator,
					Outcome: "not_attempted", Reason: "A previous removal could not be verified."})
			}
			break
		}
	}
	if incomplete {
		return result, l.finishLabCleanup(admission.ID, result)
	}
	result.State, result.Message = store.MaintenanceSucceeded, "ATL runtime cleanup complete."
	if !retire {
		return result, l.finishLabCleanup(admission.ID, result)
	}
	result.Retired = true
	body, err = json.Marshal(result)
	if err != nil {
		return result, err
	}
	if err := ownership.RetireLab(ctx, l.claimEngine(), l.S, admission.ID, seq, body); err != nil {
		result.State, result.Message, result.Retired = store.MaintenanceAttention, "Lab marker finalisation requires review.", false
		_, intentErr := l.S.DB.QueryRow("SELECT 1 FROM lifecycle_effect WHERE maintenance_id=? AND seq=? AND effect='retire_marker'", admission.ID, seq)
		result.RetirementPending = intentErr == nil
		return result, errors.Join(err, l.finishLabCleanup(admission.ID, result))
	}
	return result, nil
}

func (l *Lab) finishLabCleanup(id string, result labCleanupResult) error {
	body, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return l.S.FinishMaintenance(id, result.State, body)
}

func (l *Lab) stopLabCleanupTargets(ctx context.Context, attempt string, plan store.ShutdownPlan) error {
	if err := l.verifyShutdownInventory(ctx, plan, false); err != nil {
		return engine.ErrStopUnknown
	}
	positions := map[string]int{}
	for i, target := range plan.Targets {
		positions[target.ObjectID] = i
	}
	providers := make([][]int, len(plan.Targets))
	for i, target := range plan.Targets {
		for _, provider := range target.Providers {
			p, ok := positions[provider]
			if !ok {
				return store.ErrMaintenancePreview
			}
			providers[i] = append(providers[i], p)
		}
	}
	work, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	outcomes := stopInDependencyOrder(work, providers, func(ctx context.Context, n int) error {
		target := plan.Targets[n]
		claim, err := ownership.VerifyEstablished(ctx, l.Eng, l.S)
		if err != nil || claim.LabID != plan.Lab || claim.EngineID != plan.Engine {
			return engine.ErrStopUnknown
		}
		container, err := l.Eng.ContainerState(ctx, target.Identity)
		if errors.Is(err, engine.ErrNotFound) {
			return nil
		}
		if err != nil || container.ID != target.Identity || container.Name != target.Name || container.Labels[engine.LabelManaged] != "true" {
			return engine.ErrStopUnknown
		}
		if err := l.S.BeginMaintenanceEffect(attempt, n, store.MaintenanceEffect{Kind: "container", Name: target.Name,
			Identity: target.Identity, ObjectID: target.ObjectID, Action: "stop"}); err != nil {
			cancel(err)
			return err
		}
		result, stopErr := l.Eng.StopAndObserve(ctx, target.Identity)
		state := "done"
		if stopErr != nil {
			state = "unresolved"
		}
		body, _ := json.Marshal(result)
		if err := l.S.ObserveMaintenanceEffect(attempt, n, state, string(body)); err != nil {
			cancel(err)
			return err
		}
		return stopErr
	})
	if err := context.Cause(work); err != nil {
		return err
	}
	if err := errors.Join(outcomes...); err != nil {
		return err
	}
	if err := l.verifyShutdownInventory(ctx, plan, true); err != nil {
		return engine.ErrStopUnknown
	}
	return nil
}

func (l *Lab) removeLabCleanupTarget(ctx context.Context, preview store.LabCleanupPreview, o store.OwnedObject) (string, string) {
	claim, err := ownership.VerifyEstablished(ctx, l.Eng, l.S)
	if err != nil || claim.LabID != preview.Lab || claim.EngineID != preview.Engine {
		return "unresolved", "The selected engine or claim changed."
	}
	switch o.Kind {
	case "container":
		c, err := l.Eng.ContainerState(ctx, o.Identity)
		if errors.Is(err, engine.ErrNotFound) {
			return "absent", "The exact container is absent."
		}
		if err != nil || c.Name != o.Locator || c.ID != o.Identity || c.Labels[engine.LabelManaged] != "true" {
			return "unresolved", "The exact container identity could not be confirmed."
		}
		if err := l.Eng.RemoveStopped(ctx, o.Identity); err != nil {
			return "unresolved", "Container removal could not be verified."
		}
	case "network":
		n, err := l.Eng.InspectNetwork(ctx, o.Locator)
		if errors.Is(err, engine.ErrNotFound) {
			return "absent", "The network was observed absent."
		}
		if err != nil || n.ID != o.Identity || n.Labels[engine.LabelCreated] != o.Creation || n.Labels[engine.LabelManaged] != "true" {
			return "unresolved", "The exact network identity could not be confirmed."
		}
		removeErr := l.Eng.RemoveNetworkID(ctx, o.Identity)
		if _, err := l.Eng.InspectNetwork(ctx, o.Identity); !errors.Is(err, engine.ErrNotFound) {
			if removeErr != nil {
				return "unresolved", "The engine did not complete exact network removal."
			}
			return "unresolved", "Network removal could not be verified."
		}
	case "image_ref":
		image, _, err := l.Eng.ImageInfo(ctx, o.Locator)
		if errors.Is(err, engine.ErrNotFound) {
			return "absent", "The exact image reference is absent."
		}
		if err != nil || image != o.Identity || !ownership.CacheImageEligible(o) || !ownership.HelperContentMatches(ctx, l.Eng, o.Locator) {
			return "unresolved", "The exact image reference could not be confirmed."
		}
		users, err := l.Eng.ContainersUsingImage(ctx, image)
		if err != nil {
			return "unresolved", "Image consumers could not be inspected."
		}
		if len(users) != 0 {
			return "preserved", "Running or stopped containers still use this image."
		}
		removeErr := l.Eng.RemoveImageRef(ctx, o.Locator)
		if _, _, err := l.Eng.ImageInfo(ctx, o.Locator); !errors.Is(err, engine.ErrNotFound) {
			if removeErr != nil {
				return "unresolved", "The engine did not complete exact image reference removal."
			}
			return "unresolved", "Image reference removal could not be verified."
		}
	case "volume":
		v, err := l.Eng.InspectVolume(ctx, o.Locator)
		if errors.Is(err, engine.ErrNotFound) {
			return "absent", "The volume was observed absent."
		}
		if !preview.DeleteData || o.Locator == engine.LabOwnerVolume || err != nil || v.Identity() != o.Identity || v.Labels[engine.LabelCreated] != o.Creation {
			return "unresolved", "The exact approved data volume could not be confirmed."
		}
		users, _, err := l.Eng.R.Run(ctx, nil, "ps", "-aq", "--no-trunc", "--filter", "volume="+o.Locator)
		if err != nil {
			return "unresolved", "Data volume attachments could not be inspected."
		}
		if strings.TrimSpace(string(users)) != "" {
			return "preserved", "The data volume still has container attachments."
		}
		latest, err := l.Eng.InspectVolume(ctx, o.Locator)
		if err != nil || latest.Identity() != v.Identity() {
			return "unresolved", "The data volume changed before removal."
		}
		removeErr := l.Eng.RemoveVolume(ctx, o.Locator)
		if _, err := l.Eng.InspectVolume(ctx, o.Locator); !errors.Is(err, engine.ErrNotFound) {
			if removeErr != nil {
				return "unresolved", "The engine did not complete exact data volume removal."
			}
			return "unresolved", "Data volume removal could not be verified."
		}
	default:
		return "preserved", "This resource is outside engine cleanup."
	}
	return "absent", "Removal was observed."
}
