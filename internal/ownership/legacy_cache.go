package ownership

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

const LegacyCacheAction = "cleanup_legacy_cache"

var legacyHelperRef = regexp.MustCompile(`^atl/helper:[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$`)

type LegacyCacheImage struct {
	Reference    string   `json:"reference"`
	Identity     string   `json:"identity"`
	Aliases      []string `json:"aliases"`
	Redownload   string   `json:"redownload"`
	PossibleLoss bool     `json:"possible_loss"`
	Disposition  string   `json:"disposition"`
	Reason       string   `json:"reason,omitempty"`
}

type legacyCachePlan struct {
	Lab, Engine string
	Images      []LegacyCacheImage
}

type legacyCacheResult struct {
	Locator, Outcome, Reason string
}

func LegacyCacheInventory(ctx context.Context, e engine.Engine, s *store.Store, locks []string) ([]LegacyCacheImage, error) {
	claim, err := VerifyEstablished(ctx, e, s)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.Query(`SELECT DISTINCT j.value AS ref FROM app a,
json_tree(json_array(a.runtime_json,a.prior_runtime_json,a.manifest_json,a.prior_manifest_json)) outer_value,
json_tree(CASE WHEN json_valid(outer_value.value) THEN outer_value.value ELSE 'null' END) j
WHERE a.management_kind='managed' AND outer_value.type='text' AND j.key='image_ref' AND j.type='text'
UNION SELECT locator FROM owned_object WHERE lab_id=? AND engine_id=? AND kind='image_ref'`, claim.LabID, claim.EngineID)
	if err != nil {
		return nil, err
	}
	out, _, err := e.R.Run(ctx, nil, "image", "ls", "--format", "{{.Repository}}:{{.Tag}}", "atl/helper")
	if err != nil {
		return nil, err
	}
	refs := strings.Fields(string(out))
	for _, row := range rows {
		refs = append(refs, row.Str("ref"))
	}
	refs = append(refs, locks...)
	slices.Sort(refs)
	result := make([]LegacyCacheImage, 0)
	for _, ref := range slices.Compact(refs) {
		if !legacyHelperRef.MatchString(ref) && !immutableImageRef.MatchString(ref) {
			continue
		}
		image, err := inspectLegacyCacheImage(ctx, e, s, claim, ref)
		if errors.Is(err, engine.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		result = append(result, image)
	}
	return result, nil
}

func legacyImageAliases(ctx context.Context, e engine.Engine, ref string) (string, []string, []string, error) {
	id, _, err := e.ImageInfo(ctx, ref)
	if err != nil {
		return "", nil, nil, err
	}
	out, _, err := e.R.Run(ctx, nil, "image", "inspect", "--format", "{{json .RepoTags}}|{{json .RepoDigests}}|{{.Id}}", ref)
	parts := strings.Split(strings.TrimSpace(string(out)), "|")
	var tags, digests []string
	if err != nil || len(parts) != 3 || parts[2] != id || !immutableImageID.MatchString(id) ||
		json.Unmarshal([]byte(parts[0]), &tags) != nil || json.Unmarshal([]byte(parts[1]), &digests) != nil {
		return "", nil, nil, store.ErrOwnershipChanged
	}
	return id, tags, digests, nil
}

func inspectLegacyCacheImage(ctx context.Context, e engine.Engine, s *store.Store, claim Claim, ref string) (LegacyCacheImage, error) {
	id, tags, digests, err := legacyImageAliases(ctx, e, ref)
	if err != nil {
		return LegacyCacheImage{}, err
	}
	all := append(tags, digests...)
	if !slices.Contains(all, ref) {
		return LegacyCacheImage{Reference: ref, Identity: id, Aliases: all, Redownload: "unknown",
			Disposition: "preserved", Reason: "The selected reference is not an exact alias reported by Docker."}, nil
	}
	aliases := make([]string, 0, len(all)-1)
	for _, alias := range all {
		if alias != ref {
			aliases = append(aliases, alias)
		}
	}
	slices.Sort(aliases)
	item := LegacyCacheImage{Reference: ref, Identity: id, Aliases: slices.Compact(aliases), Redownload: "unknown",
		PossibleLoss: len(aliases) == 0, Disposition: "eligible"}
	if legacyHelperRef.MatchString(ref) {
		item.Redownload = "unavailable"
	}
	users, err := e.ContainersUsingImage(ctx, id)
	if err != nil {
		return item, err
	}
	protected, err := s.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM owned_object o
WHERE o.lab_id=? AND o.engine_id=? AND o.kind='image_ref' AND o.state<>'absent'
AND (o.locator=? OR o.observed_identity=?)
AND (o.state<>'present' OR (o.locator=? AND o.provenance IN ('created','legacy_verified'))
OR EXISTS (SELECT 1 FROM owned_object_reference r WHERE r.object_id=o.id AND r.state='active')))
OR EXISTS (SELECT 1 FROM operation op JOIN app a ON a.id=op.app_id
LEFT JOIN proposal p ON p.operation_id=op.id AND p.revision=op.approved_revision,
json_tree(json_array(a.runtime_json,a.prior_runtime_json,op.recovery_json,CAST(p.body AS TEXT))) outer_value,
json_tree(CASE WHEN json_valid(outer_value.value) THEN outer_value.value ELSE 'null' END) j
WHERE op.state IN ('applying','verifying','interrupted') AND outer_value.type='text'
AND j.type='text' AND j.value IN (?,?)) AS protected`, claim.LabID, claim.EngineID, ref, id, ref, ref, id)
	if err != nil {
		return item, err
	}
	switch {
	case len(users) != 0:
		item.Reason = "A running or stopped container uses this image."
	case protected.Int("protected") != 0:
		item.Reason = "The ownership or recovery ledger protects this image."
	case (len(digests) != 0 && legacyHelperRef.MatchString(ref)) || (immutableImageRef.MatchString(ref) && len(aliases) != 0):
		item.Reason = "Docker could remove another reference together with this reference."
	}
	if item.Reason != "" {
		item.Disposition = "preserved"
	}
	return item, nil
}

func PreviewLegacyCache(ctx context.Context, e engine.Engine, s *store.Store, selected, locks []string) (store.Maintenance, error) {
	if len(selected) == 0 || len(selected) > 32 {
		return store.Maintenance{}, store.ErrMaintenancePreview
	}
	claim, err := VerifyEstablished(ctx, e, s)
	if err != nil {
		return store.Maintenance{}, err
	}
	inventory, err := LegacyCacheInventory(ctx, e, s, locks)
	if err != nil {
		return store.Maintenance{}, err
	}
	plan := legacyCachePlan{Lab: claim.LabID, Engine: claim.EngineID}
	for _, ref := range selected {
		index := slices.IndexFunc(inventory, func(item LegacyCacheImage) bool { return item.Reference == ref })
		if index == -1 || inventory[index].Disposition != "eligible" {
			return store.Maintenance{}, store.ErrMaintenancePreview
		}
		plan.Images = append(plan.Images, inventory[index])
		inventory = slices.Delete(inventory, index, index+1)
	}
	body, err := json.Marshal(plan)
	if err != nil {
		return store.Maintenance{}, err
	}
	return s.CreateMaintenancePreview(LegacyCacheAction, "", 0, body)
}

func CheckLegacyCacheAcknowledgements(m store.Maintenance, acknowledged []string) error {
	var plan legacyCachePlan
	if m.Action != LegacyCacheAction || json.Unmarshal(m.Preview, &plan) != nil {
		return store.ErrMaintenancePreview
	}
	for _, image := range plan.Images {
		if image.PossibleLoss && !slices.Contains(acknowledged, image.Reference) {
			return store.ErrMaintenancePreview
		}
	}
	return nil
}

func RunLegacyCache(ctx context.Context, e engine.Engine, s *store.Store, attempt store.Maintenance, observeOnly bool) error {
	var plan legacyCachePlan
	if attempt.Action != LegacyCacheAction || json.Unmarshal(attempt.Preview, &plan) != nil {
		return store.ErrMaintenancePreview
	}
	claim, err := VerifyEstablished(ctx, e, s)
	if err != nil || claim.LabID != plan.Lab || claim.EngineID != plan.Engine {
		return store.ErrOwnershipChanged
	}
	results := make([]legacyCacheResult, 0, len(plan.Images))
	state := store.MaintenanceSucceeded
	for index, target := range plan.Images {
		if again, err := VerifyEstablished(ctx, e, s); err != nil || again != claim {
			return store.ErrOwnershipChanged
		}
		var result legacyCacheResult
		if observeOnly {
			result, err = observeLegacyRemoval(ctx, e, s, attempt.ID, index, target)
		} else {
			result, err = removeLegacyImage(ctx, e, s, claim, attempt.ID, index, target)
		}
		if err != nil {
			return err
		}
		results = append(results, result)
		if result.Outcome == "unresolved" {
			state = store.MaintenanceAttention
			if !observeOnly {
				break
			}
		}
	}
	body, err := json.Marshal(results)
	if err != nil {
		return err
	}
	return s.FinishMaintenance(attempt.ID, state, body)
}

func removeLegacyImage(ctx context.Context, e engine.Engine, s *store.Store, claim Claim, id string, index int, target LegacyCacheImage) (legacyCacheResult, error) {
	result := legacyCacheResult{Locator: target.Reference}
	current, err := inspectLegacyCacheImage(ctx, e, s, claim, target.Reference)
	if err != nil || current.Disposition != "eligible" || current.Identity != target.Identity || !slices.Equal(current.Aliases, target.Aliases) {
		result.Outcome, result.Reason = "preserved", "The confirmed image, aliases or consumers changed."
		return result, nil
	}
	if err := s.BeginMaintenanceEffect(id, index, store.MaintenanceEffect{Kind: "image_ref", Name: target.Reference, Identity: target.Identity, Action: "remove_legacy"}); err != nil {
		return result, err
	}
	current, err = inspectLegacyCacheImage(ctx, e, s, claim, target.Reference)
	if again, claimErr := VerifyEstablished(ctx, e, s); claimErr != nil || again != claim || err != nil ||
		current.Disposition != "eligible" || current.Identity != target.Identity || !slices.Equal(current.Aliases, target.Aliases) {
		result.Outcome, result.Reason = "preserved", "The exact image or engine changed before removal."
		return result, s.ObserveMaintenanceEffect(id, index, "preserved", result.Reason)
	}
	_ = e.RemoveImageRef(ctx, target.Reference)
	return observeLegacyRemoval(ctx, e, s, id, index, target)
}

func observeLegacyRemoval(ctx context.Context, e engine.Engine, s *store.Store, id string, index int, target LegacyCacheImage) (legacyCacheResult, error) {
	result := legacyCacheResult{Locator: target.Reference}
	row, err := s.DB.QueryRow(`SELECT name,identity,state,detail FROM lifecycle_effect WHERE maintenance_id=? AND seq=? AND effect='remove_legacy'`, id, index)
	if errors.Is(err, sqlite.ErrNoRows) {
		result.Outcome, result.Reason = "preserved", "No removal was issued."
		return result, nil
	}
	if err != nil || row.Str("name") != target.Reference || row.Str("identity") != target.Identity {
		return result, store.ErrOwnershipChanged
	}
	if row.Str("state") == "done" {
		result.Outcome, result.Reason = "absent", row.Str("detail")
		return result, nil
	}
	if row.Str("state") == "preserved" {
		result.Outcome, result.Reason = "preserved", row.Str("detail")
		return result, nil
	}
	if _, _, err := e.ImageInfo(ctx, target.Reference); !errors.Is(err, engine.ErrNotFound) {
		result.Outcome, result.Reason = "unresolved", "The exact reference could not be verified absent."
		return result, s.ObserveMaintenanceEffect(id, index, "unresolved", result.Reason)
	}
	for _, alias := range target.Aliases {
		if observed, _, err := e.ImageInfo(ctx, alias); err != nil || observed != target.Identity {
			result.Outcome, result.Reason = "unresolved", "Another reference could not be verified unchanged."
			return result, s.ObserveMaintenanceEffect(id, index, "unresolved", result.Reason)
		}
	}
	result.Outcome, result.Reason = "absent", "The selected reference is absent and its other aliases are unchanged."
	return result, s.ObserveMaintenanceEffect(id, index, "done", result.Reason)
}
