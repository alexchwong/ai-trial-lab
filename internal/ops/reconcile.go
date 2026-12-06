package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// Reconcile runs once per supervisor start. Operations that were active
// become interrupted; each pending step's intent is compared with labelled
// engine objects and observed digests. Completed effects are recorded so
// they are skipped; uncertain effects require a fresh plan or bounded
// cleanup. Nothing is replayed blindly.
// destructive lists journalled lifecycle actions that are never replayed:
// after a restart they are reconciled resource by resource.
var destructive = map[string]bool{ActRemoveKeep: true, ActUninstall: true, ActDeleteData: true, ActRetryCleanup: true, ActReinstall: true}

func (m *Manager) Reconcile(ctx context.Context) []string {
	rows, err := m.S.DB.Query("SELECT * FROM operation WHERE state IN ('researching','applying','verifying')")
	if err != nil {
		return []string{"reconcile: " + err.Error()}
	}
	var notes []string
	for _, r := range rows {
		op := rowOp(r)
		if destructive[op.Action] {
			m.reconcileLifecycle(ctx, op)
			notes = append(notes, fmt.Sprintf("lifecycle operation %s (%s) reconciled after restart", op.ID, op.Action))
			continue
		}
		rec := map[string]any{"previous_state": op.State, "actions": []string{}}
		var actions []string
		switch {
		case op.State == Researching:
			actions = []string{"resume", "cancel"}
			rec["detail"] = "the installer session was interrupted before a proposal was stored"
		case lifecycleActions[op.Action]:
			actions = []string{"resume", "cancel"}
			rec["detail"] = "the lifecycle action is deterministic and safe to run again"
		default:
			uncertain, observed := m.classifySteps(ctx, op)
			rec["uncertain_steps"], rec["observed_complete"] = uncertain, observed
			if len(uncertain) == 0 {
				actions = []string{"resume", "cleanup", "cancel"}
			} else {
				actions = []string{"cleanup", "retry", "cancel"}
				rec["detail"] = "effects of " + strings.Join(uncertain, ", ") + " are uncertain; resume is not offered"
			}
		}
		rec["actions"] = actions
		rj, _ := json.Marshal(rec)
		_ = m.S.DB.Tx(func(tx *sqlite.Tx) error {
			return setStateTx(tx, op.ID, Interrupted, map[string]any{"recovery_json": string(rj), "current_step": nil})
		})
		notes = append(notes, fmt.Sprintf("operation %s interrupted while %s", op.ID, op.State))
	}
	return notes
}

// classifySteps checks journal intents against observed engine state.
func (m *Manager) classifySteps(ctx context.Context, op *Op) (uncertain, observed []string) {
	rows, err := m.S.DB.Query("SELECT * FROM operation_step WHERE operation_id=? AND revision=? AND state='intent'", op.ID, op.ApprovedRevision)
	if err != nil {
		return []string{"journal"}, nil
	}
	raw, _, _, _ := m.Proposal(op.ID, op.ApprovedRevision)
	p, _ := contract.DecodeProposal(raw)
	for _, r := range rows {
		id, action := r.Str("step_id"), r.Str("action")
		switch action {
		case "pull_image":
			var x contract.PullImage
			if s := stepByID(p, id); s != nil {
				_ = json.Unmarshal(s.Params, &x)
			}
			done := false
			for _, a := range p.ResolvedArtifacts {
				if a.ID == x.ArtifactID && a.Digest != nil {
					if imgID, _, err := m.E.ImageInfo(ctx, a.Source+"@"+*a.Digest); err == nil {
						obs, _ := json.Marshal(map[string]any{"ref": a.Source + "@" + *a.Digest, "image_id": imgID, "reconciled": true})
						m.markDone(op, id, string(obs))
						done = true
					}
				}
			}
			if done {
				observed = append(observed, id)
			} // a missing image is safe to pull again
		case "create_service":
			ids, err := m.E.ListContainers(ctx, map[string]string{engine.LabelOperation: op.ID, engine.LabelRole: "app"})
			if err != nil {
				uncertain = append(uncertain, id)
				continue
			}
			if len(ids) > 1 {
				uncertain = append(uncertain, id)
			}
			// Zero or one: create removes any half-created container before retrying.
		case "check_feature", "inspect_service", "stop_service", "start_service":
			// Idempotent observations or state changes: safe to perform again.
		default: // run_argv, remove_runtime: side effects cannot be observed
			uncertain = append(uncertain, id)
		}
	}
	return uncertain, observed
}

func stepByID(p *contract.Proposal, id string) *contract.Step {
	if p == nil {
		return nil
	}
	for i := range p.Steps {
		if p.Steps[i].ID == id {
			return &p.Steps[i]
		}
	}
	return nil
}

func (m *Manager) markDone(op *Op, stepID, obs string) {
	_, _, _ = m.S.DB.Exec("UPDATE operation_step SET state='done', observation_json=?, finished_at=? WHERE operation_id=? AND revision=? AND step_id=?",
		obs, store.Now(), op.ID, op.ApprovedRevision, stepID)
}

func (m *Manager) allowed(op *Op, action string) bool {
	acts, _ := op.Recovery["actions"].([]any)
	for _, a := range acts {
		if a == action {
			return true
		}
	}
	return false
}

// Resume continues an interrupted operation when its pending steps are safe
// and the original approval and grants are still valid.
func (m *Manager) Resume(opID string) (*Op, error) {
	op, err := m.Get(opID)
	if err != nil {
		return nil, err
	}
	if op.State != Interrupted || !m.allowed(op, "resume") {
		return nil, errf(409, "not_eligible", false, "resume is not available for this operation")
	}
	prev, _ := op.Recovery["previous_state"].(string)
	switch {
	case prev == Researching:
		if err := m.setState(opID, []string{Interrupted}, Researching, map[string]any{"current_step": "resuming"}); err != nil {
			return nil, err
		}
		m.spawn(opID, func(ctx context.Context) { m.research(ctx, opID) })
	case lifecycleActions[op.Action]:
		if err := m.setState(opID, []string{Interrupted}, Applying, map[string]any{"current_step": "resuming"}); err != nil {
			return nil, err
		}
		m.spawn(opID, func(ctx context.Context) { m.runLifecycle(ctx, opID) })
	default:
		gs, _ := m.Reg.Grants("", opID, "provisional")
		raw, d, _, _ := m.Proposal(opID, op.ApprovedRevision)
		p, _ := contract.DecodeProposal(raw)
		if p == nil || len(gs) != len(p.Grants) || d != m.approvedDigest(opID) {
			return nil, errf(409, "not_eligible", false, "the original approval or grants are no longer valid; prepare a fresh plan")
		}
		if err := m.policyRecheck(op, p); err != nil {
			return nil, err
		}
		if err := m.setState(opID, []string{Interrupted}, Applying, map[string]any{"current_step": "resuming"}); err != nil {
			return nil, err
		}
		m.spawn(opID, func(ctx context.Context) { m.execute(ctx, opID) })
	}
	return m.Get(opID)
}

func (m *Manager) approvedDigest(opID string) string {
	r, err := m.S.DB.QueryRow("SELECT approved_digest FROM operation WHERE id=?", opID)
	if err != nil {
		return ""
	}
	return r.Str("approved_digest")
}

// Cleanup performs bounded cleanup of an interrupted operation: it removes
// operation-owned containers (never volumes) and ends the attempt.
func (m *Manager) Cleanup(ctx context.Context, opID string) (*Op, error) {
	op, err := m.Get(opID)
	if err != nil {
		return nil, err
	}
	if op.State != Interrupted || !m.allowed(op, "cleanup") {
		return nil, errf(409, "not_eligible", false, "cleanup is not available for this operation")
	}
	note, complete := m.cleanupOperation(ctx, op)
	if !complete {
		m.pendingReconciliation(opID, "cleanup_incomplete", "Cleanup could not be completed: "+note+". Try again once the engine is available.")
		return m.Get(opID)
	}
	m.fail(opID, Failed, "cleaned_up", "interrupted operation cleaned up: "+note)
	return m.Get(opID)
}

// Retry links a new attempt to a terminal or interrupted operation, with
// the same request, starting from research.
func (m *Manager) Retry(opID, idemKey string) (*Op, error) {
	op, err := m.Get(opID)
	if err != nil {
		return nil, err
	}
	if lifecycleActions[op.Action] || op.Request == nil {
		return nil, errf(422, "unsupported", false, "lifecycle actions are retried by repeating the action")
	}
	if op.State == Interrupted {
		if !m.allowed(op, "retry") && !m.allowed(op, "cleanup") {
			return nil, errf(409, "not_eligible", false, "retry is not available")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		note, complete := m.cleanupOperation(ctx, op)
		cancel()
		if !complete {
			return nil, errf(409, "cleanup_incomplete", true, "the interrupted attempt is not reconciled yet: %s", note)
		}
		m.fail(opID, Failed, "superseded_by_retry", note)
	} else if Active(op.State) {
		return nil, errf(409, "state_conflict", false, "operation is still %s", op.State)
	}
	if strings.TrimSpace(idemKey) == "" {
		return nil, errf(400, "idempotency_key_required", false, "an Idempotency-Key header is required")
	}
	if r, err := m.S.DB.QueryRow("SELECT * FROM operation WHERE idempotency_key=?", idemKey); err == nil {
		if r.Str("attempt_of") != opID {
			return nil, &Error{Code: "idempotency_conflict", Reason: "this Idempotency-Key was used with different content", OperationID: r.Str("id"), HTTP: 409}
		}
		return rowOp(r), nil
	}
	req := *op.Request
	req.RequestID = store.NewID("req")
	enc, _ := contract.Encode(&req)
	newID := store.NewID("op")
	now := store.Now()
	err = m.S.DB.Tx(func(tx *sqlite.Tx) error {
		if act, err := tx.QueryRow("SELECT id FROM operation WHERE app_id=? AND state IN ('researching','awaiting_approval','applying','verifying','interrupted')", op.AppID); err == nil {
			return &Error{Code: "conflict", Reason: "another operation is active for this app", OperationID: act.Str("id"), Retryable: true, HTTP: 409}
		}
		if op.Action == "install" {
			if _, _, err := tx.Exec("UPDATE app SET state='assessing', updated_at=? WHERE id=? AND management_kind='pending'", now, op.AppID); err != nil {
				return err
			}
		}
		_, _, err := tx.Exec(`INSERT INTO operation(id,app_id,action,state,attempt_of,idempotency_key,request_sha256,request_json,installer_route_id,created_at,updated_at)
VALUES(?,?,?,?,?,?,?,?,?,?,?)`, newID, op.AppID, op.Action, Researching, opID, idemKey, bodyHash(enc), string(enc), req.InstallerRouteID, now, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	if pf := m.Routes.Check(req.InstallerRouteID, "installer", m.subscriptionOnly(), false); !pf.OK {
		m.fail(newID, Blocked, "installer_route_blocked", strings.Join(pf.Reasons, "; "))
		return m.Get(newID)
	}
	m.spawn(newID, func(ctx context.Context) { m.research(ctx, newID) })
	return m.Get(newID)
}
