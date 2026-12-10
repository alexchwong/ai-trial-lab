package ops

import (
	"context"
	"errors"
	"fmt"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// recoverSourceBuild retires only disposable resources tied to an interrupted
// build intent and observed on the established engine. It never replays a solve.
func (m *Manager) recoverSourceBuild(ctx context.Context, op *Op) (bool, error) {
	if op.ApprovedRevision == 0 {
		return false, nil
	}
	intent, err := m.S.DB.QueryRow(`SELECT ownership_label FROM operation_step
WHERE operation_id=? AND revision=? AND step_id='build' AND action='build_source' AND state='intent'`, op.ID, op.ApprovedRevision)
	if errors.Is(err, sqlite.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	raw, digest, _, err := m.Proposal(op.ID, op.ApprovedRevision)
	if err != nil || digest != intent.Str("ownership_label") || contract.Digest(raw) != digest {
		return true, errors.New("the interrupted build intent does not match its approved plan")
	}
	p, err := contract.DecodeProposal(raw)
	if err != nil || p.Phase != "build" || p.Build == nil || m.E.Ownership == nil {
		return true, errors.New("the interrupted build plan or engine ownership could not be verified")
	}
	owner := "build_" + op.ID
	if p.Build.Strategy == "railpack" && p.Build.ProxyContainerID != "" {
		owner = "prepare_" + op.ID
	}
	ctx, cancel := context.WithTimeout(ctx, sourceBuildCleanupTimeout(p.Build.Strategy))
	defer cancel()
	volume := "atl_" + owner + "_state"
	if v, err := m.E.InspectVolume(ctx, volume); err == nil {
		if v.Labels[engine.LabelApp] != owner || v.Labels[engine.LabelOperation] != op.ID || v.Labels[engine.LabelRole] != engine.BuildWorkerRole {
			return true, errors.New("the interrupted build state volume has a different owner")
		}
	} else if !errors.Is(err, engine.ErrNotFound) {
		return true, err
	}
	workers, err := m.E.ListContainers(ctx, map[string]string{
		engine.LabelManaged: "true", engine.LabelOperation: op.ID, engine.LabelRole: engine.BuildWorkerRole,
	})
	if err != nil {
		return true, err
	}
	if len(workers) > 1 {
		return true, errors.New("multiple containers claim this interrupted build")
	}
	name := sandbox.ContainerName(owner, "worker")
	if worker, err := m.E.ContainerState(ctx, name); err == nil {
		if len(workers) != 1 || workers[0] != worker.ID || worker.Labels[engine.LabelApp] != owner ||
			m.E.Ownership.CanStart(ctx, worker.ID) != nil {
			return true, errors.New("the interrupted worker identity or profile could not be verified")
		}
		target := Item{Kind: "container", Name: name, Identity: worker.ID}
		if _, err := m.journaledStop(ctx, op.ID, target); err != nil {
			return true, err
		}
		if err := m.journaledRemoveStopped(ctx, op.ID, target); err != nil {
			return true, err
		}
	} else if !errors.Is(err, engine.ErrNotFound) || len(workers) != 0 {
		return true, errors.New("worker absence could not be verified on the selected engine")
	}
	if err := m.cleanBuild(ctx, owner, "", volume); err != nil {
		return true, err
	}
	_, changed, err := m.S.DB.Exec(`UPDATE operation_step SET state='skipped',finished_at=?,error=?
WHERE operation_id=? AND revision=? AND step_id='build' AND state='intent'`,
		store.Now(), "Interrupted build resources reconciled without replaying the solve.", op.ID, op.ApprovedRevision)
	if err != nil || changed != 1 {
		return true, fmt.Errorf("%w: interrupted build cleanup could not be recorded", errJournalUnavailable)
	}
	return true, nil
}
