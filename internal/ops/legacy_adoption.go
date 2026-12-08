package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/ownership"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

type LegacyReconciliation struct {
	AppID     string   `json:"app_id"`
	Verified  []string `json:"verified,omitempty"`
	Preserved []string `json:"unverified_preserved,omitempty"`
}

// ReconcileLegacyApps reads the saved app runtime, then independently
// observes exact container, volume and image evidence. The daemon receives
// no mutations from this reconciliation.
func (m *Manager) ReconcileLegacyApps(ctx context.Context, admitted store.MaintenanceAdmission) ([]LegacyReconciliation, error) {
	if !admitted.Acquired || admitted.Action != "legacy_reconcile" {
		return nil, store.ErrMaintenancePreview
	}
	claim, err := ownership.VerifyEstablished(ctx, m.E, m.S)
	if err != nil {
		return nil, err
	}
	rows, err := m.S.DB.Query(`SELECT id,runtime_json FROM app WHERE management_kind='managed' AND runtime_json IS NOT NULL
AND runtime_json <> '' AND state NOT IN ('removed','retained') ORDER BY id`)
	if err != nil {
		return nil, err
	}
	results := make([]LegacyReconciliation, 0, len(rows))
	var evidence []store.LegacyObjectEvidence
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		d, items := m.observeLegacyApp(ctx, claim, row.Str("id"), row.Str("runtime_json"))
		results = append(results, d)
		evidence = append(evidence, items...)
	}
	if again, err := ownership.VerifyEstablished(ctx, m.E, m.S); err != nil || again != claim {
		return results, fmt.Errorf("legacy runtime inventory could not be committed for the selected engine")
	}
	if err := m.S.RecordLegacyEvidence(admitted.ID, evidence); err != nil {
		return results, err
	}
	body, err := json.Marshal(results)
	if err != nil {
		return results, err
	}
	return results, m.S.FinishMaintenance(admitted.ID, store.MaintenanceSucceeded, body)
}

func (m *Manager) observeLegacyApp(ctx context.Context, claim ownership.Claim, appID, raw string) (LegacyReconciliation, []store.LegacyObjectEvidence) {
	result := LegacyReconciliation{AppID: appID}
	var rt Runtime
	if err := json.Unmarshal([]byte(raw), &rt); err != nil || rt.ContainerID == "" || rt.OperationID == "" {
		result.Preserved = append(result.Preserved, "runtime record is incomplete")
		return result, nil
	}
	op, err := m.Get(rt.OperationID)
	if err != nil || op.AppID != appID {
		result.Preserved = append(result.Preserved, "the historical operation does not corroborate the runtime")
		return result, nil
	}
	c, err := m.E.ContainerState(ctx, rt.ContainerID)
	if err != nil || !matchesRuntime(c, appID, &rt) || len(engine.Verify(*c, rt.Expect())) != 0 {
		result.Preserved = append(result.Preserved, "container identity, mounts or networks could not be verified")
		return result, nil
	}
	makeEvidence := func(kind, name, identity, token, provenance, role, config string) store.LegacyObjectEvidence {
		return store.LegacyObjectEvidence{Object: store.OwnedObject{LabID: claim.LabID, EngineID: claim.EngineID, Kind: kind,
			Locator: name, Creation: token, Identity: identity, ConfigDigest: contract.Digest([]byte(config)),
			Provenance: provenance, Scope: "app", OwnerID: appID},
			Reference: store.ObjectReference{OwnerType: "app", OwnerID: appID, Role: role}}
	}
	items := []store.LegacyObjectEvidence{makeEvidence("container", rt.ContainerName, rt.ContainerID, rt.OperationID, "legacy_verified", "runtime", raw)}
	result.Verified = append(result.Verified, "container "+rt.ContainerName)
	for _, v := range rt.Volumes {
		observed, err := m.E.InspectVolume(ctx, v.Name)
		if err != nil || v.Identity == "" || observed.Identity() != v.Identity || observed.Labels[engine.LabelCreated] == "" ||
			observed.Labels[engine.LabelManaged] != "true" || observed.Labels[engine.LabelApp] != appID {
			result.Preserved = append(result.Preserved, "volume "+v.Name+" generation could not be verified")
			continue
		}
		users, _, err := m.E.R.Run(ctx, nil, "ps", "-aq", "--no-trunc", "--filter", "volume="+v.Name)
		if err != nil || strings.TrimSpace(string(users)) != rt.ContainerID {
			result.Preserved = append(result.Preserved, "volume "+v.Name+" has unverified attachments")
			continue
		}
		items = append(items, makeEvidence("volume", v.Name, v.Identity, observed.Labels[engine.LabelCreated], "legacy_verified", "data", v.Identity))
		result.Verified = append(result.Verified, "volume "+v.Name)
	}
	if rt.ImageRef != "" {
		id, _, err := m.E.ImageInfo(ctx, rt.ImageRef)
		if err == nil && id == rt.ImageID {
			items = append(items, makeEvidence("image_ref", rt.ImageRef, id, "", "borrowed", "runtime", id))
			result.Verified = append(result.Verified, "borrowed image "+rt.ImageRef)
		} else {
			result.Preserved = append(result.Preserved, "image reference could not be verified")
		}
	}
	return result, items
}
