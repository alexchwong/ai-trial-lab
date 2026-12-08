package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
)

func (m *Manager) nextEffectSeq(opID string) (int, error) {
	row, err := m.S.DB.QueryRow("SELECT COALESCE(MAX(seq), -1) + 1 AS next FROM lifecycle_effect WHERE operation_id=?", opID)
	if err != nil {
		return 0, fmt.Errorf("%w: allocate lifecycle sequence: %v", errJournalUnavailable, err)
	}
	return int(row.Int("next")), nil
}

// stopRecordedRuntime requires the persisted runtime ID and its current engine
// identity before authorizing a signal. Drift does not confer stop authority.
func (m *Manager) stopRecordedRuntime(ctx context.Context, op *Op, rt *Runtime) (engine.StopResult, error) {
	c, err := m.E.ContainerState(ctx, rt.ContainerID)
	if err != nil {
		return engine.StopResult{}, err
	}
	if !matchesRuntime(c, op.AppID, rt) {
		return engine.StopResult{}, errf(409, "ownership_unverified", false, "recorded runtime identity changed")
	}
	return m.journaledStop(ctx, op.ID, Item{Kind: "container", Identity: c.ID, Name: c.Name})
}

func matchesRuntime(c *engine.Container, appID string, rt *Runtime) bool {
	return c.ID == rt.ContainerID && c.Name == rt.ContainerName && c.ImageID == rt.ImageID &&
		rt.OperationID != "" && c.Labels[engine.LabelOperation] == rt.OperationID &&
		c.Labels[engine.LabelManaged] == "true" && c.Labels[engine.LabelApp] == appID &&
		c.Labels[engine.LabelRole] == "app"
}

// journaledStop takes an independently verified target. Removal, where
// authorized, requires its own intent and result.
func (m *Manager) journaledStop(ctx context.Context, opID string, target Item) (engine.StopResult, error) {
	seq, err := m.nextEffectSeq(opID)
	if err != nil {
		return engine.StopResult{}, err
	}
	if err := m.journalEffect(opID, seq, target, "stop", effIntent, ""); err != nil {
		return engine.StopResult{}, err
	}
	result, stopErr := m.E.StopAndObserve(ctx, target.Identity)
	receipt := struct {
		engine.StopResult
		Error string `json:"error,omitempty"`
	}{StopResult: result}
	state := effDone
	if stopErr != nil {
		state, receipt.Error = effUnresolved, stopErr.Error()
	}
	data, _ := json.Marshal(receipt)
	if err := m.journalEffect(opID, seq, target, "stop", state, string(data)); err != nil {
		return result, err
	}
	return result, stopErr
}

func stopErrorCode(err error) string {
	switch {
	case errors.Is(err, engine.ErrStopIncomplete):
		return "stop_incomplete"
	case errors.Is(err, engine.ErrStopUnknown):
		return "stop_outcome_unknown"
	default:
		return "lifecycle_failed"
	}
}

// journaledRemoveStopped requires an exact recorded runtime. The non-force
// path refuses a runtime that started again.
func (m *Manager) journaledRemoveStopped(ctx context.Context, opID string, target Item) error {
	seq, err := m.nextEffectSeq(opID)
	if err != nil {
		return err
	}
	if err := m.journalEffect(opID, seq, target, "remove", effIntent, ""); err != nil {
		return err
	}
	removeErr := m.E.RemoveStopped(ctx, target.Identity)
	state, detail := effDone, "observed removed"
	if removeErr != nil {
		state, detail = effUnresolved, removeErr.Error()
	}
	return errors.Join(removeErr, m.journalEffect(opID, seq, target, "remove", state, detail))
}
