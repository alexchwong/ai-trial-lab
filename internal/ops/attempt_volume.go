package ops

import (
	"context"
	"errors"
	"fmt"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

const acquireAttemptVolume = "acquire_attempt_volume"

func (m *Manager) ensureAttemptVolume(ctx context.Context, st *execState, name string) (engine.VolumeInfo, error) {
	volume, err := m.E.InspectVolume(ctx, name)
	app := st.op.AppID
	if st.prior != nil {
		for _, previous := range st.prior.Volumes {
			if previous.Name != name {
				continue
			}
			if err != nil || previous.Identity == "" || volume.Identity() != previous.Identity || volume.Labels[engine.LabelApp] != app {
				return engine.VolumeInfo{}, fmt.Errorf("recorded data volume %s is missing or has changed generation; preserved", name)
			}
			return volume, nil
		}
	}
	if err == nil {
		return engine.VolumeInfo{}, fmt.Errorf("volume %s already exists without an approved data-generation binding; preserved", name)
	}
	if !errors.Is(err, engine.ErrNotFound) {
		return engine.VolumeInfo{}, err
	}
	claim := store.NewID("vol")
	var seq int
	if m.E.Ownership == nil {
		seq, err = m.nextEffectSeq(st.op.ID)
		if err != nil {
			return engine.VolumeInfo{}, err
		}
		if err := m.journalEffect(st.op.ID, seq, Item{Kind: "volume", Name: name, Identity: claim}, acquireAttemptVolume, effIntent, ""); err != nil {
			return engine.VolumeInfo{}, err
		}
	}
	labels := map[string]string{engine.LabelManaged: "true", engine.LabelApp: app, engine.LabelRole: "state", engine.LabelCreated: claim, engine.LabelOperation: st.op.ID}
	if err := m.E.EnsureVolume(ctx, name, labels); err != nil {
		return engine.VolumeInfo{}, err
	}
	volume, err = m.E.InspectVolume(ctx, name)
	if err != nil || volume.Name != name || volume.CreatedAt == "" || volume.Labels[engine.LabelCreated] != claim ||
		volume.Labels[engine.LabelApp] != app || volume.Labels[engine.LabelManaged] != "true" {
		return engine.VolumeInfo{}, fmt.Errorf("%w: data volume %s could not be verified after creation", errJournalUnavailable, name)
	}
	if m.E.Ownership == nil {
		if err := m.journalEffect(st.op.ID, seq, Item{Kind: "volume", Name: name, Identity: volume.Identity()}, acquireAttemptVolume, effDone, "owned volume identity observed"); err != nil {
			return engine.VolumeInfo{}, err
		}
	}
	return volume, nil
}
