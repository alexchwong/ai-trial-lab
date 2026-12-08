package atl

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/ownership"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

type stopAttemptResult struct {
	State   string              `json:"state"`
	Quit    bool                `json:"quit"`
	Reason  string              `json:"reason,omitempty"`
	Targets []stopAttemptTarget `json:"targets"`
}

type stopAttemptTarget struct {
	Identity string                    `json:"identity"`
	Name     string                    `json:"name"`
	Observed store.ShutdownObservation `json:"observed"`
}

// runShutdownAttempt runs only the already admitted, exact plan. A Wait uses
// the same worker and journal: previous signals are observed without replay.
func (l *Lab) runShutdownAttempt(ctx context.Context, attempt string) (stopAttemptResult, error) {
	l.shutdown.attempt.Lock()
	defer l.shutdown.attempt.Unlock()
	plan, err := l.S.ShutdownPlan(attempt)
	if err != nil {
		return stopAttemptResult{}, err
	}
	m, err := l.S.Maintenance(attempt)
	if err != nil || m.State != store.MaintenanceRunning {
		return stopAttemptResult{}, errors.Join(err, store.ErrMaintenanceBusy)
	}
	positions := make(map[string]int, len(plan.Targets))
	result := stopAttemptResult{State: store.MaintenanceSucceeded, Quit: plan.Quit,
		Targets: make([]stopAttemptTarget, len(plan.Targets))}
	for i, target := range plan.Targets {
		positions[target.ObjectID] = i
		result.Targets[i] = stopAttemptTarget{Identity: target.Identity, Name: target.Name,
			Observed: store.ShutdownObservation{Outcome: "not_yet_stopped"}}
	}
	if err := l.verifyShutdownInventory(ctx, plan, false); err != nil {
		result.State = store.MaintenanceAttention
		for i := range result.Targets {
			result.Targets[i].Observed = store.ShutdownObservation{Outcome: "stop_outcome_unknown", Reason: err.Error()}
		}
		return result, l.finishShutdownAttempt(attempt, result)
	}
	providers := make([][]int, len(plan.Targets))
	for i, target := range plan.Targets {
		for _, id := range target.Providers {
			p, exists := positions[id]
			if !exists {
				return result, store.ErrMaintenancePreview
			}
			providers[i] = append(providers[i], p)
		}
	}
	work, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	outcomes := stopInDependencyOrder(work, providers, func(ctx context.Context, pos int) error {
		observed, stopErr, journalErr := l.stopShutdownTarget(ctx, attempt, plan, pos)
		result.Targets[pos].Observed = observed
		if journalErr != nil {
			stop(journalErr)
			return journalErr
		}
		return stopErr
	})
	for _, outcome := range outcomes {
		if outcome != nil {
			result.State = store.MaintenanceAttention
		}
	}
	if err := context.Cause(work); err != nil {
		return result, err
	}
	if result.State == store.MaintenanceSucceeded {
		if err := l.verifyShutdownInventory(ctx, plan, true); err != nil {
			result.State = store.MaintenanceAttention
			result.Reason = err.Error()
		}
	}
	return result, l.finishShutdownAttempt(attempt, result)
}

func (l *Lab) finishShutdownAttempt(attempt string, result stopAttemptResult) error {
	body, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return l.S.FinishMaintenance(attempt, result.State, body)
}

func (l *Lab) verifyShutdownInventory(ctx context.Context, plan store.ShutdownPlan, settle bool) error {
	claim, err := ownership.VerifyEstablished(ctx, l.Eng, l.S)
	if err != nil || claim.EngineID != plan.Engine || claim.LabID != plan.Lab {
		return errors.New("the selected engine and ownership claim could not be verified")
	}
	targets := make(map[string]bool, len(plan.Targets))
	for _, t := range plan.Targets {
		targets[t.Identity] = true
	}
	raw, _, err := l.Eng.R.Run(ctx, nil, "ps", "-a", "--no-trunc", "--format", `{{.ID}}|{{.Names}}|{{.Label "atl.managed"}}|{{.State}}`)
	if err != nil {
		return errors.New("the complete container inventory could not be observed")
	}
	for _, row := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if row == "" {
			continue
		}
		fields := strings.Split(row, "|")
		if len(fields) != 4 || fields[0] == "" || fields[1] == "" {
			return errors.New("the complete container inventory could not be parsed")
		}
		if !targets[fields[0]] && (strings.HasPrefix(fields[1], "atl_") || fields[2] == "true") {
			return errors.New("the engine contains an ATL-pattern container without a recorded shutdown target")
		}
		if settle && targets[fields[0]] && fields[3] != "exited" && fields[3] != "dead" && fields[3] != "created" {
			return errors.New("a planned container could not be verified as stopped")
		}
	}
	return nil
}

func (l *Lab) stopShutdownTarget(ctx context.Context, attempt string, plan store.ShutdownPlan, pos int) (store.ShutdownObservation, error, error) {
	target := plan.Targets[pos]
	unknown := store.ShutdownObservation{Outcome: "stop_outcome_unknown"}
	claim, err := ownership.VerifyEstablished(ctx, l.Eng, l.S)
	if err != nil || claim.EngineID != plan.Engine || claim.LabID != plan.Lab {
		unknown.Reason = "the selected engine and claim could not be verified"
		return unknown, engine.ErrStopUnknown, nil
	}
	previous, hasIntent, err := l.S.ShutdownEffect(attempt, pos)
	if err != nil {
		return unknown, nil, err
	}
	container, inspectErr := l.Eng.ContainerState(ctx, target.Identity)
	if inspectErr == nil && (container.ID != target.Identity || container.Name != target.Name || container.Labels[engine.LabelManaged] != "true") {
		unknown.Reason = "the recorded container identity could not be verified"
		return unknown, engine.ErrStopUnknown, nil
	}
	if inspectErr != nil && !errors.Is(inspectErr, engine.ErrNotFound) {
		unknown.Reason = "the recorded container could not be inspected"
		return unknown, engine.ErrStopUnknown, nil
	}
	if hasIntent && (previous.Outcome == "stopped" || previous.Outcome == "already_stopped" || previous.Outcome == "stopped_externally" || previous.Outcome == "forced") {
		if errors.Is(inspectErr, engine.ErrNotFound) || !container.Running && (container.State == "exited" || container.State == "dead" || container.State == "created") {
			return previous, nil, nil
		}
		unknown.Reason = "the container changed after the recorded stop"
		return unknown, engine.ErrStopUnknown, nil
	}
	if !hasIntent {
		if err := l.S.BeginShutdownSignal(attempt, pos, target, plan); err != nil {
			if errors.Is(err, store.ErrOwnershipChanged) {
				unknown.Reason = "the recorded ownership changed"
				return unknown, engine.ErrStopUnknown, nil
			}
			return unknown, nil, err
		}
	}
	var result engine.StopResult
	if errors.Is(inspectErr, engine.ErrNotFound) {
		result.Outcome = "stopped_externally"
		result.Fallback = "data consistency was not verified"
	} else if hasIntent {
		result, err = l.Eng.ObserveStop(ctx, target.Identity)
	} else {
		result, err = l.Eng.StopAndObserve(ctx, target.Identity)
	}
	observed := store.ShutdownObservation{Outcome: result.Outcome, Signal: result.Signal, Reason: result.Fallback}
	if hasIntent && observed.Signal == "" {
		observed.Signal = previous.Signal
	}
	return observed, err, l.S.ObserveShutdownEffect(attempt, pos, observed)
}
