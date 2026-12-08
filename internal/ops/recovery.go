package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

const ActRollbackSafely = "rollback_safely"

// RollbackPlan identifies the exact older runtime and the failed candidate.
// Grant and data details stay in the signed digest and existing journals.
type RollbackPlan struct {
	Attempt        string `json:"attempt_id"`
	Container      string `json:"previous_container"`
	Image          string `json:"previous_image"`
	Candidate      string `json:"candidate_container,omitempty"`
	AppRevision    int64  `json:"app_revision"`
	BoundaryDigest string `json:"boundary_digest"`
}

func (p RollbackPlan) digest() string {
	body, _ := json.Marshal(p)
	return contract.Digest(body)
}

func (m *Manager) planRollback(ctx context.Context, app string) (RollbackPlan, *Runtime, error) {
	var plan RollbackPlan
	refuse := func(reason string) (RollbackPlan, *Runtime, error) {
		return RollbackPlan{}, nil, errf(409, "rollback_unverified", false, "%s", reason)
	}
	a, err := m.S.DB.QueryRow("SELECT state,management_kind,runtime_json,version FROM app WHERE id=?", app)
	if err != nil || a.Str("management_kind") != "managed" || a.Str("state") != "stopped" {
		return refuse("safe rollback requires an observed stopped, previously installed app")
	}
	var previous Runtime
	if json.Unmarshal([]byte(a.Str("runtime_json")), &previous) != nil || previous.ContainerID == "" {
		return refuse("the previous runtime has no exact recorded identity")
	}
	latest, err := m.S.DB.QueryRow(`SELECT id,state,approved_revision FROM operation WHERE app_id=? AND action='update'
ORDER BY created_at DESC,rowid DESC LIMIT 1`, app)
	if err != nil || !in(latest.Str("state"), []string{Failed, Cancelled, Interrupted}) {
		return refuse("the most recent update is not an eligible failed or interrupted attempt")
	}
	attempt := latest.Str("id")
	if err := m.requireSafeRuntimeStart(app, previous.ContainerID); err != nil {
		return RollbackPlan{}, nil, err
	}
	receipt, err := m.S.DB.QueryRow(`SELECT detail FROM lifecycle_effect WHERE operation_id=? AND effect=?
AND name=? AND identity=? AND state='done' ORDER BY seq DESC LIMIT 1`, attempt, candidateWriteExclusion, previous.ContainerName, previous.ContainerID)
	var exposure writeExposureEvidence
	if err != nil || json.Unmarshal([]byte(receipt.Str("detail")), &exposure) != nil || exposure.Possible || exposure.Candidate == "" {
		return refuse("the candidate's persistent write exclusion could not be verified")
	}
	candidate := m.opRuntime(attempt, int(latest.Int("approved_revision")))
	c, err := m.E.ContainerState(ctx, exposure.Candidate)
	if !errors.Is(err, engine.ErrNotFound) {
		if err != nil || candidate == nil || !matchesRuntime(c, app, candidate) || c.Running || !in(c.State, []string{"created", "exited"}) {
			return refuse("the exact candidate could not be verified stopped")
		}
		plan.Candidate = c.ID
	}
	ids, err := m.E.ListContainers(ctx, map[string]string{engine.LabelManaged: "true", engine.LabelApp: app, engine.LabelRole: "app", engine.LabelOperation: attempt})
	if err != nil || len(ids) > 1 || len(ids) == 1 && ids[0] != plan.Candidate {
		return refuse("the attempt still has a possible additional writer")
	}
	old, err := m.E.ContainerState(ctx, previous.ContainerID)
	if err != nil || !matchesRuntime(old, app, &previous) || old.Running || !in(old.State, []string{"created", "exited"}) {
		return refuse("the exact previous runtime could not be verified stopped")
	}
	if bad := m.revalidate(ctx, app, &previous); len(bad) != 0 {
		return refuse("the previous runtime or its grants changed: " + strings.Join(bad, "; "))
	}
	for _, v := range previous.Volumes {
		current, err := m.E.InspectVolume(ctx, v.Name)
		if err != nil || v.Identity == "" || current.Identity() != v.Identity {
			return refuse("the original data volume " + v.Name + " could not be verified")
		}
	}
	for _, bind := range previous.Binds {
		id, err := recoveryBindIdentity(bind.Source)
		if err != nil || exposure.PriorBindIDs[bind.Source] != id {
			return refuse("an original host folder or model file changed identity")
		}
	}
	plan.Attempt, plan.Container, plan.Image = attempt, previous.ContainerID, previous.ImageRef
	plan.AppRevision = a.Int("version")
	plan.BoundaryDigest = contract.Digest([]byte(a.Str("runtime_json") + "\n" + receipt.Str("detail")))
	return plan, &previous, nil
}

func (m *Manager) runSafeRollback(ctx context.Context, op *Op, approved *Preview) {
	plan, previous, err := m.planRollback(ctx, op.AppID)
	if err != nil || plan.digest() != approved.Digest {
		m.fail(op.ID, Failed, "rollback_unverified", "The previous runtime or candidate changed. Review a new rollback preview.")
		return
	}
	const action = ActRollbackSafely
	item := Item{Kind: "container", Name: previous.ContainerName, Identity: previous.ContainerID}
	if err := m.journalEffect(op.ID, 0, item, action, effIntent, "restart exact previous approved runtime"); err != nil {
		m.recordJournalFailure(op.ID, err)
		return
	}
	if err := m.startRuntime(ctx, previous, op.ID); err != nil {
		if journalErr := m.journalEffect(op.ID, 0, item, action, effUnresolved, err.Error()); journalErr != nil {
			m.recordJournalFailure(op.ID, journalErr)
			return
		}
		m.fail(op.ID, Failed, "rollback_incomplete", "The previous runtime could not be verified after the start request. Inspect its current state.")
		return
	}
	observed, err := m.E.ContainerState(ctx, previous.ContainerID)
	if err != nil || !matchesRuntime(observed, op.AppID, previous) || !observed.Running {
		m.recordJournalFailure(op.ID, fmt.Errorf("%w: previous runtime start could not be verified", errJournalUnavailable))
		return
	}
	if err := m.S.DB.Tx(func(tx *sqlite.Tx) error {
		_, written, err := tx.Exec(`UPDATE lifecycle_effect SET state='done',detail='previous exact runtime observed running',at=?
WHERE operation_id=? AND seq=0 AND effect=? AND identity=? AND state='intent'`, store.Now(), op.ID, action, previous.ContainerID)
		if err != nil || written != 1 {
			return errors.Join(err, errJournalUnavailable)
		}
		_, written, err = tx.Exec(`UPDATE app SET state='ready',version=version+1,updated_at=? WHERE id=? AND version=?`, store.Now(), op.AppID, plan.AppRevision)
		if err != nil || written != 1 {
			return errors.Join(err, errJournalUnavailable)
		}
		return setStateTx(tx, op.ID, Succeeded, map[string]any{"current_step": nil})
	}); err != nil {
		m.recordJournalFailure(op.ID, err)
	}
}

const ActRetrySameVersion = "retry_same_version"

type RetrySamePlan struct {
	Attempt   string `json:"attempt_id"`
	Approval  string `json:"approved_digest"`
	Container string `json:"candidate_container"`
	Image     string `json:"image"`
	Revision  int    `json:"revision"`
}

func (p RetrySamePlan) digest() string {
	body, _ := json.Marshal(p)
	return contract.Digest(body)
}

func (m *Manager) planRetrySame(ctx context.Context, app string) (RetrySamePlan, error) {
	var plan RetrySamePlan
	conflict := errf(409, "retry_unverified", false, "the exact approved candidate has no reconciled continuation; review a fresh plan")
	row, err := m.S.DB.QueryRow(`SELECT * FROM operation WHERE app_id=? AND action='update' ORDER BY created_at DESC,rowid DESC LIMIT 1`, app)
	if err != nil {
		return plan, conflict
	}
	op := rowOp(row)
	if op.State != Interrupted || !m.allowed(op, "resume") || op.ApprovedRevision == 0 {
		return plan, conflict
	}
	raw, digest, _, err := m.Proposal(op.ID, op.ApprovedRevision)
	p, decodeErr := contract.DecodeProposal(raw)
	grants, grantErr := m.Reg.Grants("", op.ID, "provisional")
	if err != nil || decodeErr != nil || grantErr != nil || len(grants) != len(p.Grants) || digest != row.Str("approved_digest") {
		return plan, conflict
	}
	if err := m.policyRecheck(op, p); err != nil {
		return plan, err
	}
	candidate := m.opRuntime(op.ID, op.ApprovedRevision)
	if candidate == nil || candidate.OperationID != op.ID || candidate.ImageID == "" {
		return plan, conflict
	}
	previous := m.runtimeOf(app)
	if previous == nil || previous.ContainerID == candidate.ContainerID {
		return plan, conflict
	}
	prior, err := m.E.ContainerState(ctx, previous.ContainerID)
	if err != nil || prior.Running || !matchesRuntime(prior, app, previous) {
		return plan, conflict
	}
	if _, err := m.S.DB.QueryRow(`SELECT 1 FROM operation_step WHERE operation_id=? AND revision=?
AND (state<>'done' OR action IN ('start_service','run_argv','check_feature')) LIMIT 1`, op.ID, op.ApprovedRevision); !errors.Is(err, sqlite.ErrNoRows) {
		return plan, conflict
	}
	c, err := m.E.ContainerState(ctx, candidate.ContainerID)
	if err != nil || c.Running || c.State != "created" || !matchesRuntime(c, app, candidate) || len(engine.Verify(*c, candidate.Expect())) != 0 {
		return plan, conflict
	}
	for _, volume := range candidate.Volumes {
		observed, err := m.E.InspectVolume(ctx, volume.Name)
		if err != nil || volume.Identity == "" || observed.Identity() != volume.Identity {
			return plan, conflict
		}
	}
	if len(candidate.Binds) != 0 {
		row, err := m.S.DB.QueryRow(`SELECT detail FROM lifecycle_effect WHERE operation_id=? AND identity=?
AND effect IN (?,?) ORDER BY seq DESC LIMIT 1`, op.ID, previous.ContainerID, candidateWriteExposure, candidateWriteExclusion)
		var evidence writeExposureEvidence
		if err != nil || json.Unmarshal([]byte(row.Str("detail")), &evidence) != nil || evidence.Candidate != candidate.ContainerName {
			return plan, conflict
		}
		for _, bind := range candidate.Binds {
			id, err := recoveryBindIdentity(bind.Source)
			if err != nil || evidence.CandidateBindIDs[bind.Source] != id {
				return plan, conflict
			}
		}
	}
	return RetrySamePlan{Attempt: op.ID, Approval: digest, Container: candidate.ContainerID, Image: candidate.ImageRef, Revision: op.ApprovedRevision}, nil
}

type retryConfirmation struct {
	Hash    string
	Attempt string
}

func retryConfirmationKey(idempotency string) string {
	return "lifecycle.retry:" + bodyHash([]byte(idempotency))
}

func (m *Manager) confirmRetrySame(ctx context.Context, preview Preview, digest, key, hash string) (*Op, error) {
	if preview.RetrySame == nil {
		return nil, errf(409, "preview_invalid", false, "retry preview is incomplete")
	}
	plan, err := m.planRetrySame(ctx, preview.AppID)
	if err != nil {
		return nil, err
	}
	if plan.digest() != digest {
		return nil, errf(409, "preview_changed", false, "the approved candidate changed; review a new retry preview")
	}
	m.mu.Lock()
	if _, busy := m.workers[plan.Attempt]; busy {
		m.mu.Unlock()
		return nil, errf(409, "conflict", true, "the previous update worker is still settling")
	}
	err = m.S.DB.Tx(func(tx *sqlite.Tx) error {
		row, err := tx.QueryRow("SELECT state,approved_digest FROM operation WHERE id=?", plan.Attempt)
		if err != nil || row.Str("state") != Interrupted || row.Str("approved_digest") != plan.Approval {
			return errf(409, "preview_changed", false, "the approved candidate changed before retry")
		}
		stored, err := tx.QueryRow("SELECT expires_at FROM lifecycle_preview WHERE id=? AND state='open' AND digest=?", preview.ID, digest)
		until, timeErr := parseTime(stored.Str("expires_at"))
		if err != nil || timeErr != nil || !m.now().Before(until) {
			return errf(409, "preview_invalid", false, "the retry preview was used, cancelled or expired")
		}
		_, amount, err := tx.Exec(`UPDATE lifecycle_preview SET state='consumed',operation_id=? WHERE id=? AND state='open'`, plan.Attempt, preview.ID)
		if err != nil || amount != 1 {
			return errf(409, "preview_invalid", false, "the retry preview was used, cancelled or expired")
		}
		payload, err := json.Marshal(retryConfirmation{Hash: hash, Attempt: plan.Attempt})
		if err != nil {
			return err
		}
		if _, _, err := tx.Exec("INSERT INTO settings(key,value,version) VALUES(?,?,1)", retryConfirmationKey(key), string(payload)); err != nil {
			return err
		}
		return setStateTx(tx, plan.Attempt, Applying, map[string]any{"current_step": "resuming exact approved version", "error_json": nil})
	})
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	m.spawn(plan.Attempt, func(ctx context.Context) { m.execute(ctx, plan.Attempt) })
	return m.Get(plan.Attempt)
}
