package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

type imageOwnership struct {
	Engine, Ref, ID, Operation, State string
}

func imageOwnershipKey(ref string) string { return "image.ownership:" + contract.Digest([]byte(ref)) }

func (m *Manager) imageOwnershipFor(ref string) (imageOwnership, error) {
	raw, _, err := m.S.GetSetting(imageOwnershipKey(ref))
	if err != nil || raw == "" {
		return imageOwnership{}, err
	}
	var claim imageOwnership
	err = json.Unmarshal([]byte(raw), &claim)
	return claim, err
}

func (m *Manager) saveImageOwnership(claim imageOwnership) error {
	body, err := json.Marshal(claim)
	if err != nil {
		return err
	}
	if err := m.S.SetSetting(imageOwnershipKey(claim.Ref), string(body), -1); err != nil {
		return fmt.Errorf("%w: write image acquisition evidence: %v", errJournalUnavailable, err)
	}
	return nil
}

// acquireOperationImage reserves provenance before pulling a registry digest.
// An already cached or interrupted reference remains outside deletion authority.
func (m *Manager) acquireOperationImage(ctx context.Context, operation, ref string) (string, int64, error) {
	m.resMu.Lock()
	defer m.resMu.Unlock()
	if m.E.Ownership != nil {
		id, size, err := m.E.ImageInfo(ctx, ref)
		if err == nil {
			return id, size, m.E.RecordExistingImage(ctx, ref, id)
		}
		if !errors.Is(err, engine.ErrNotFound) {
			return "", 0, err
		}
		if err := m.E.Pull(ctx, ref); err != nil {
			return "", 0, err
		}
		return m.E.ImageInfo(ctx, ref)
	}
	selected, err := m.E.ID(ctx)
	if err != nil {
		return "", 0, err
	}
	claim, err := m.imageOwnershipFor(ref)
	if err != nil {
		return "", 0, err
	}
	id, size, err := m.E.ImageInfo(ctx, ref)
	if err == nil {
		if err := m.E.RecordExistingImage(ctx, ref, id); err != nil {
			return "", 0, err
		}
		if claim.State != "" {
			return id, size, nil
		}
		return id, size, m.saveImageOwnership(imageOwnership{Engine: selected, Ref: ref, ID: id, Operation: operation, State: "borrowed"})
	}
	if !errors.Is(err, engine.ErrNotFound) {
		return "", 0, err
	}
	state := "create_intent"
	if claim.State == "create_intent" || claim.State == "unresolved" {
		state = "unresolved"
	}
	claim = imageOwnership{Engine: selected, Ref: ref, Operation: operation, State: state}
	if err := m.saveImageOwnership(claim); err != nil {
		return "", 0, err
	}
	if err := m.E.Pull(ctx, ref); err != nil {
		return "", 0, err
	}
	id, size, err = m.E.ImageInfo(ctx, ref)
	if err != nil {
		return "", 0, err
	}
	if actual, err := m.E.ID(ctx); err != nil || actual != selected || id == "" {
		return "", 0, errors.New("the acquired image or its engine could not be confirmed")
	}
	claim.ID = id
	if claim.State == "create_intent" {
		claim.State = "created"
	}
	return id, size, m.saveImageOwnership(claim)
}

func (m *Manager) isCreatedImage(ctx context.Context, ref, id string) (bool, error) {
	if m.E.Ownership != nil {
		err := m.E.Ownership.CanChange(ctx, "image_ref", ref, id)
		if errors.Is(err, store.ErrOwnershipChanged) {
			return false, nil
		}
		return err == nil, err
	}
	claim, err := m.imageOwnershipFor(ref)
	if err != nil || claim.State != "created" || claim.Ref != ref || claim.ID != id || claim.Engine == "" {
		return false, err
	}
	selected, err := m.E.ID(ctx)
	return err == nil && selected == claim.Engine, err
}
