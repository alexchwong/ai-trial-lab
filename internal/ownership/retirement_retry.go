package ownership

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

const RetirementRetryAction = "retry_retirement"

type retirementRetryPreview struct {
	Lab, Engine, MarkerCreated string
	BindingRevision            int64
	Warning                    string `json:"warning"`
}

func PreviewRetirementRetry(ctx context.Context, e engine.Engine, s *store.Store, parent string) (store.Maintenance, error) {
	m, err := s.Maintenance(parent)
	if err != nil || m.Action != "remove_lab" || m.State != store.MaintenanceAttention {
		return store.Maintenance{}, store.ErrMaintenancePreview
	}
	p, _, err := observeRetirementRetry(ctx, e, s, parent)
	if err != nil {
		return store.Maintenance{}, err
	}
	body, err := json.Marshal(p)
	if err != nil {
		return store.Maintenance{}, err
	}
	return s.CreateMaintenancePreview(RetirementRetryAction, parent, 0, body)
}

func observeRetirementRetry(ctx context.Context, e engine.Engine, s *store.Store, parent string) (retirementRetryPreview, sidecar, error) {
	raw, version, err := s.GetSetting(bindingKey)
	var pending binding
	if err != nil || json.Unmarshal([]byte(raw), &pending) != nil || pending.State != "retired_marker_pending" || pending.MaintenanceID != parent {
		return retirementRetryPreview{}, sidecar{}, ErrReconnectEvidence
	}
	root, err := canonicalRoot(s.DB.Path())
	if err != nil {
		return retirementRetryPreview{}, sidecar{}, err
	}
	identity, err := readIdentity(root, s.DB.Path(), "")
	if err != nil || identityDigest(identity) != pending.IdentityDigest {
		return retirementRetryPreview{}, sidecar{}, ErrReconnectEvidence
	}
	if _, err := s.DB.QueryRow(`SELECT 1 FROM lifecycle_effect WHERE maintenance_id=? AND name=? AND identity=?
AND effect='retire_marker' AND state IN ('intent','unresolved')`, parent, engine.LabOwnerVolume, pending.IdentityDigest); err != nil {
		return retirementRetryPreview{}, sidecar{}, err
	}
	if _, err := s.DB.QueryRow("SELECT id FROM owned_object WHERE lab_id=? AND state<>'absent' AND provenance<>'borrowed' LIMIT 1",
		identity.LabID); !errors.Is(err, sqlite.ErrNoRows) {
		return retirementRetryPreview{}, sidecar{}, store.ErrOwnershipChanged
	}
	if err := detectUnknownObjects(ctx, e, nil); err != nil {
		return retirementRetryPreview{}, sidecar{}, err
	}
	marker, err := verifyMarker(ctx, e, identity)
	if err != nil || marker.CreatedAt != pending.CreatedAt {
		return retirementRetryPreview{}, sidecar{}, ErrReconnectEvidence
	}
	return retirementRetryPreview{Lab: identity.LabID, Engine: identity.EngineID, MarkerCreated: marker.CreatedAt,
		BindingRevision: version, Warning: "Only the last ownership marker is included. The prior lab remains retired."}, identity, nil
}

func RunRetirementRetry(ctx context.Context, e engine.Engine, s *store.Store, admitted store.MaintenanceAdmission) error {
	if !admitted.Acquired || admitted.Action != RetirementRetryAction || admitted.ParentID == "" {
		return store.ErrMaintenancePreview
	}
	p, identity, err := observeRetirementRetry(ctx, e, s, admitted.ParentID)
	data, encodeErr := json.Marshal(p)
	if err != nil || encodeErr != nil || string(data) != string(admitted.Preview) {
		return errors.Join(ErrReconnectEvidence, err, encodeErr, s.FinishMaintenance(admitted.ID, store.MaintenanceCancelled,
			[]byte(`{"reason":"The exact retirement marker or engine inventory changed."}`)))
	}
	if err := s.BeginMaintenanceEffect(admitted.ID, 0, store.MaintenanceEffect{Kind: "volume", Name: engine.LabOwnerVolume,
		Identity: identityDigest(identity), Action: RetirementRetryAction}); err != nil {
		return err
	}
	if err := e.RemoveLabClaim(ctx, p.Engine, p.Lab, identity.Token, identity.RootDigest, p.MarkerCreated); err != nil {
		return errors.Join(err, s.FinishMaintenance(admitted.ID, store.MaintenanceAttention,
			[]byte(`{"reason":"The marker removal is still unverified."}`)))
	}
	observed, err := ObserveLabRetirement(ctx, e, s)
	if err != nil || observed != "retired" {
		return errors.Join(ErrReconnectEvidence, err)
	}
	return nil
}
