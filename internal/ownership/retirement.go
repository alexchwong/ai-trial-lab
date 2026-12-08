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
	if err := s.BeginLabRetirement(attempt, identity.LabID, raw, string(body), sequence, version, identityDigest(identity)); err != nil {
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
