package ownership

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// RetireLab releases the marker last. The metadata remains in place after
// retirement and a normal startup cannot silently reclaim the selected engine.
func RetireLab(ctx context.Context, e engine.Engine, s *store.Store, attempt string, sequence int, receipt []byte) error {
	claim, err := VerifyEstablished(ctx, e, s)
	if err != nil {
		return err
	}
	if err := detectUnknownObjects(ctx, e, map[string]map[string]bool{}); err != nil {
		return err
	}
	root, err := canonicalRoot(s.DB.Path())
	if err != nil {
		return err
	}
	identity, err := readIdentity(root, s.DB.Path(), claim.EngineID)
	if err != nil {
		return err
	}
	raw, version, err := s.GetSetting(bindingKey)
	if err != nil {
		return err
	}
	var saved binding
	if json.Unmarshal([]byte(raw), &saved) != nil || saved.State != "established" || saved.IdentityDigest != identityDigest(identity) {
		return errors.New("the established lab identity could not be verified for retirement")
	}
	pending := saved
	pending.State, pending.MaintenanceID = "retired_marker_pending", attempt
	body, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	if err := s.BeginLabRetirement(attempt, identity.LabID, raw, string(body), sequence, version, identityDigest(identity), receipt); err != nil {
		return err
	}
	if err := e.RemoveLabClaim(ctx, identity.EngineID, identity.LabID, identity.Token, identity.RootDigest, claim.CreatedAt); err != nil {
		return err
	}
	pending.State = "retired"
	body, err = json.Marshal(pending)
	if err != nil {
		return err
	}
	return s.CompleteLabRetirement(attempt, string(body), sequence, version+1, receipt)
}

// ObserveLabRetirement completes a receipt only when the exact selected
// engine proves the marker is already absent. It never retries a deletion.
func ObserveLabRetirement(ctx context.Context, e engine.Engine, s *store.Store) (string, error) {
	raw, version, err := s.GetSetting(bindingKey)
	if err != nil || version == 0 {
		return "", err
	}
	var pending binding
	if json.Unmarshal([]byte(raw), &pending) != nil {
		return "", ErrReconnectEvidence
	}
	if pending.State == "retired" {
		return "retired", nil
	}
	if pending.State != "retired_marker_pending" {
		return "", nil
	}
	selected, err := e.ID(ctx)
	if err != nil {
		return "pending", err
	}
	root, err := canonicalRoot(s.DB.Path())
	if err != nil {
		return "pending", err
	}
	identity, err := readIdentity(root, s.DB.Path(), selected)
	if err != nil || identityDigest(identity) != pending.IdentityDigest {
		return "pending", ErrReconnectEvidence
	}
	if marker, err := e.VerifyLabClaim(ctx, identity.LabID, identity.Token, identity.RootDigest); err == nil && marker.CreatedAt == pending.CreatedAt {
		return "pending", nil
	} else if !errors.Is(err, engine.ErrNotFound) {
		return "pending", ErrReconnectEvidence
	}
	if err := detectUnknownObjects(ctx, e, nil); err != nil {
		return "pending", err
	}
	if actual, err := e.ID(ctx); err != nil || actual != selected {
		return "pending", ErrReconnectEvidence
	}
	effect, err := s.DB.QueryRow(`SELECT seq,detail FROM lifecycle_effect WHERE maintenance_id=?
AND effect='retire_marker' AND state IN ('intent','unresolved') AND identity=?`, pending.MaintenanceID, pending.IdentityDigest)
	if err != nil {
		return "pending", err
	}
	pending.State = "retired"
	data, err := json.Marshal(pending)
	if err != nil {
		return "pending", err
	}
	if err := s.CompleteLabRetirement(pending.MaintenanceID, string(data), int(effect.Int("seq")), version, []byte(effect.Str("detail"))); err != nil {
		return "pending", err
	}
	return "retired", nil
}
