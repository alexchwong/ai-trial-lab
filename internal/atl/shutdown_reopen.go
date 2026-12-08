package atl

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/ownership"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

func (l *Lab) recoverShutdown(ctx context.Context) error {
	if !l.safetyStore {
		return nil
	}
	attempt, err := l.S.ActiveShutdown()
	if errors.Is(err, sqlite.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	l.shutdown.mu.Lock()
	l.shutdown.maintenance = attempt.ID
	l.shutdown.mu.Unlock()
	plan, err := l.S.ShutdownPlan(attempt.ID)
	if err != nil && !errors.Is(err, store.ErrMaintenancePreview) {
		return err
	}
	claim, claimErr := ownership.VerifyEstablished(ctx, l.Eng, l.S)
	verified := claimErr == nil && claim.LabID == plan.Lab && claim.EngineID == plan.Engine
	receipt := stopAttemptResult{State: "shutdown_interrupted", Quit: plan.Quit, Reason: "The previous shutdown was interrupted. No stop request was replayed."}
	outcomes := make([]store.ShutdownObservation, 0, len(plan.Targets))
	for _, target := range plan.Targets {
		seen := store.ShutdownObservation{Outcome: "stop_outcome_unknown"}
		if verified {
			c, err := l.Eng.ContainerState(ctx, target.Identity)
			switch {
			case errors.Is(err, engine.ErrNotFound):
				seen.Outcome, seen.DataConsistency = "stopped_externally", "unverified"
			case err == nil && c.ID == target.Identity && c.Name == target.Name && c.Labels[engine.LabelManaged] == "true":
				if c.Running {
					seen.Outcome = "still_running"
				} else if c.State == "exited" || c.State == "dead" || c.State == "created" {
					seen.Outcome, seen.DataConsistency = "stopped_externally", "unverified"
				}
			}
		}
		outcomes = append(outcomes, seen)
		receipt.Targets = append(receipt.Targets, stopAttemptTarget{Identity: target.Identity, Name: target.Name, Observed: seen})
	}
	body, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	if err := l.S.RecoverShutdownReceipt(attempt.ID, outcomes, body); err != nil {
		return err
	}
	l.shutdown.mu.Lock()
	l.shutdown.maintenance = ""
	l.shutdown.mu.Unlock()
	return nil
}
