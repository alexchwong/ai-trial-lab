package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// ActMakePrivate is the deterministic supervisor reconfiguration that turns
// an installed local model service into the first private endpoint
// (amendment §3, "Private installer and first setup"). The service is
// installed through the ordinary nonprivate workflow with public inputs; the
// owner then selects it here and approves the exact grant changes. No model
// route or installer conversation is involved.
const ActMakePrivate = "make_private"

// PrivatizePlan is what the owner approves.
type PrivatizePlan struct {
	AppID             string           `json:"app_id"`
	Name              string           `json:"name"`
	Endpoint          string           `json:"endpoint"`
	KeepGrants        []contract.Grant `json:"keep_grants"`
	RevokeGrants      []contract.Grant `json:"revoke_grants"`
	RevokeConsumers   []string         `json:"revoke_consumers"`
	FreshState        bool             `json:"fresh_state"`
	RetainedOldState  []string         `json:"retained_old_state"`
	RemovePublication bool             `json:"remove_publication"`
	Blocked           []string         `json:"blocked"`
}

// Digest binds the approval to the reviewed changes.
func (p *PrivatizePlan) Digest() string {
	b, _ := json.Marshal(p)
	return contract.Digest(b)
}

func (m *Manager) planPrivatize(ctx context.Context, appID string) (*PrivatizePlan, error) {
	a, err := m.S.DB.QueryRow("SELECT * FROM app WHERE id=?", appID)
	if err != nil {
		return nil, errf(404, "not_found", false, "app not found")
	}
	if a.Str("management_kind") != "managed" || !installed(a.Str("state")) {
		return nil, errf(409, "state_conflict", false, "only an installed managed service can become a private endpoint")
	}
	rec := m.reinstallRecord(appID)
	man := m.manifestOf(appID)
	if rec == nil || man == nil {
		return nil, errf(409, "state_conflict", false, "the app has no verified record; install it again through the ordinary workflow")
	}
	p := &PrivatizePlan{AppID: appID, Name: a.Str("name"), KeepGrants: []contract.Grant{}, RevokeGrants: []contract.Grant{}, RevokeConsumers: []string{},
		RetainedOldState: []string{}, Blocked: []string{}}
	if man.InterfaceKind != "api" || man.Launch.PortName == nil {
		p.Blocked = append(p.Blocked, "only a verified API service can serve as the local model endpoint")
	} else if eps, err := m.Reg.List("endpoint"); err == nil {
		for _, e := range eps {
			if e.Owner == appID && e.Detail["port_name"] == *man.Launch.PortName {
				p.Endpoint = e.Location
				gs, _ := m.Reg.Grants("", "", "committed", "provisional", "proposed")
				for _, g := range gs {
					if g.ResourceID == e.ID && g.Subject != appID && m.consumerCloudCapable(g.Subject) {
						p.RevokeConsumers = append(p.RevokeConsumers, g.Subject)
					}
				}
			}
		}
	}
	if p.Endpoint == "" && len(p.Blocked) == 0 {
		p.Blocked = append(p.Blocked, "the service has no registered endpoint")
	}
	cloud := false
	for _, g := range rec.Grants {
		kind := "volume"
		if !strings.HasPrefix(g.ResourceID, contract.NewVolumePrefix) {
			res, err := m.Reg.Get(g.ResourceID)
			if err != nil {
				p.Blocked = append(p.Blocked, "granted resource "+g.ResourceID+" no longer exists")
				continue
			}
			kind = res.Kind
		}
		switch kind {
		case "destination", "credential":
			cloud = true
			p.RevokeGrants = append(p.RevokeGrants, g)
		case "port":
			p.RemovePublication = true
			p.RevokeGrants = append(p.RevokeGrants, g)
		default:
			p.KeepGrants = append(p.KeepGrants, g)
		}
	}
	if cloud {
		// Earlier state was cloud-capable: recreate with fresh private state.
		p.FreshState = true
		for _, v := range rec.Volumes {
			p.RetainedOldState = append(p.RetainedOldState, v.Name)
		}
	}
	if err := m.privateEngine(); err != nil {
		p.Blocked = append(p.Blocked, err.Error())
	}
	return p, nil
}

// freshName maps an app-owned volume to its fresh private generation.
func freshName(id string) string { return id + "-private" }

// runPrivatize performs the approved reconfiguration.
func (m *Manager) runPrivatize(ctx context.Context, op *Op) {
	plan, err := m.planPrivatize(ctx, op.AppID)
	if err != nil {
		m.fail(op.ID, Failed, "privatize_failed", err.Error())
		return
	}
	if len(plan.Blocked) > 0 {
		m.fail(op.ID, Blocked, "privatize_blocked", strings.Join(plan.Blocked, "; "))
		return
	}
	rec := m.reinstallRecord(op.AppID)
	// 1. Stop and revoke: displays, research, the runtime, egress,
	// publication, links; then the app's grants and cloud-capable consumers.
	if m.OnRevoke != nil {
		m.OnRevoke(op.AppID)
	}
	m.step(op.ID, "stopping")
	if rt := m.runtimeOf(op.AppID); rt != nil && rt.ContainerID != "" {
		if _, err := m.stopRecordedRuntime(ctx, op, rt); err != nil {
			if errors.Is(err, errJournalUnavailable) {
				m.recordJournalFailure(op.ID, err)
				return
			}
			m.fail(op.ID, Failed, "privatize_failed", "the service could not be stopped: "+err.Error())
			return
		}
		if err := m.journaledRemoveStopped(ctx, op.ID, Item{Kind: "container", Name: rt.ContainerName, Identity: rt.ContainerID}); err != nil {
			if errors.Is(err, errJournalUnavailable) {
				m.recordJournalFailure(op.ID, err)
				return
			}
			m.fail(op.ID, Failed, "privatize_failed", "the stopped service could not be removed: "+err.Error())
			return
		}
	}
	if err := m.SB.RemoveAuxiliary(ctx, op.AppID); err != nil {
		m.fail(op.ID, Failed, "privatize_failed", err.Error())
		return
	}
	if err := m.SB.RemoveLinksTo(ctx, op.AppID); err != nil {
		m.fail(op.ID, Failed, "privatize_failed", err.Error())
		return
	}
	if err := m.S.DB.Tx(func(tx *sqlite.Tx) error {
		if err := m.Reg.RevokeApp(tx, op.AppID); err != nil {
			return err
		}
		_, _, err := tx.Exec("UPDATE app SET private=1, state='stopped', updated_at=? WHERE id=?", store.Now(), op.AppID)
		return err
	}); err != nil {
		m.fail(op.ID, Failed, "privatize_failed", err.Error())
		return
	}
	if gs, err := m.Reg.Grants("", "", "committed", "provisional", "proposed"); err == nil {
		for _, g := range gs {
			if g.Subject != op.AppID && strings.HasPrefix(g.ResourceID, "res_ep_"+op.AppID+"_") && m.consumerCloudCapable(g.Subject) {
				_, _ = m.Reg.RevokeGrant(g.ID)
				if g.State == "committed" {
					_, _ = m.Lifecycle(g.Subject, "stop", "privatize-"+op.ID+"-"+g.ID)
				}
			}
		}
	}
	// 2. Recreate on its internal network with only the kept grants.
	nrec := *rec
	nrec.Private = true
	nrec.Grants = append([]contract.Grant{}, plan.KeepGrants...)
	nrec.Volumes = nil
	svc := rec.Service
	svc.NetworkGrantIDs = []string{}
	var env []contract.EnvVar
	for _, e := range svc.Env {
		if e.CredentialRef != nil {
			continue // no cloud credentials in a private workload
		}
		env = append(env, e)
	}
	svc.Env = env
	if plan.FreshState {
		for i := range nrec.Grants {
			if strings.HasPrefix(nrec.Grants[i].ResourceID, contract.NewVolumePrefix) {
				nrec.Grants[i].ResourceID = freshName(nrec.Grants[i].ResourceID)
			}
		}
		mounts := append([]contract.Mount{}, svc.Mounts...)
		for i := range mounts {
			if strings.HasPrefix(mounts[i].ResourceID, contract.NewVolumePrefix) {
				mounts[i].ResourceID = freshName(mounts[i].ResourceID)
			}
		}
		svc.Mounts = mounts
	}
	nrec.Service = svc
	if err := m.S.DB.Tx(func(tx *sqlite.Tx) error {
		if err := m.Reg.RecordProposed(tx, op.ID, 0, nrec.Grants); err != nil {
			return err
		}
		return m.Reg.Activate(tx, op.ID, op.AppID)
	}); err != nil {
		m.fail(op.ID, Failed, "privatize_failed", err.Error())
		return
	}
	failed := func(candidate *Runtime, why string) {
		cctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		if candidate != nil && candidate.ContainerID != "" {
			if _, err := m.stopRecordedRuntime(cctx, op, candidate); err != nil {
				m.recordJournalFailure(op.ID, fmt.Errorf("private candidate stop unconfirmed: %w", err))
				return
			}
		}
		if err := m.SB.RemoveAuxiliary(cctx, op.AppID); err != nil {
			m.recordJournalFailure(op.ID, fmt.Errorf("private candidate helper cleanup unconfirmed: %w", err))
			return
		}
		if _, _, err := m.S.DB.Exec("UPDATE app SET state='stopped', updated_at=? WHERE id=?", store.Now(), op.AppID); err != nil {
			m.recordJournalFailure(op.ID, err)
			return
		}
		m.fail(op.ID, Failed, "privatize_check_failed", "the launch failed: "+why)
	}
	rt, man, results, err := m.recreateAndVerify(ctx, op, &nrec, false)
	if err != nil {
		if errors.Is(err, errJournalUnavailable) {
			m.recordJournalFailure(op.ID, err)
			return
		}
		failed(rt, err.Error())
		return
	}
	nrec.Volumes = rt.Volumes
	nrec.VerifiedOperation = op.ID
	ids := []string{rt.ContainerID}
	man.RuntimeIDs = ids
	opID := op.ID
	man.OperationID = &opID
	man.Resources = nrec.Grants
	mb, _ := contract.Encode(man)
	nrec.Manifest = mb
	rtb, _ := json.Marshal(rt)
	rep := &contract.Report{SchemaVersion: contract.VerificationV1, OperationID: op.ID, Checks: results, Deviations: []string{}, Result: "pass", Unresolved: []string{},
		Observations: []contract.Observation{{Subject: rt.ContainerID, Property: "boundary", Expected: "private: no egress, no publication, no credentials", Observed: "verified", At: store.Now()}}}
	repb, _ := contract.Encode(rep)
	if err := m.S.DB.Tx(func(tx *sqlite.Tx) error {
		if err := m.Reg.Commit(tx, op.ID, op.AppID, rt.ContainerID); err != nil {
			return err
		}
		if _, _, err := tx.Exec("INSERT INTO verification_report(operation_id,revision,body,result,at) VALUES(?,?,?,?,?)", op.ID, 0, repb, "pass", store.Now()); err != nil {
			return err
		}
		if _, _, err := tx.Exec(`UPDATE app SET state='ready', private=1, manifest_json=?, manifest_operation=?, runtime_json=?, prior_runtime_json=NULL, updated_at=?, version=version+1 WHERE id=?`,
			string(mb), op.ID, string(rtb), store.Now(), op.AppID); err != nil {
			return err
		}
		return putRecordTx(tx, &nrec)
	}); err != nil {
		m.recordJournalFailure(op.ID, fmt.Errorf("%w: commit private runtime: %v", errJournalUnavailable, err))
		return
	}
	for _, pm := range rt.Ports {
		if man.Launch.PortName != nil && pm.Name == *man.Launch.PortName {
			res, becamePrivate, err := m.Reg.RegisterEndpoint(op.AppID, rt.ServiceID, pm.Name, pm.ContainerPort, true)
			if err == nil && becamePrivate {
				m.reconcileEndpointConsumers(res)
			}
		}
	}
	// 3. Verify the endpoint and its runtime as private before eligible.
	if _, err := m.PrivateEligible(ctx, op.AppID); err != nil {
		failed(rt, "private verification failed: "+err.Error())
		return
	}
	_ = m.setState(op.ID, []string{Applying}, Succeeded, map[string]any{"current_step": nil})
	m.relinkConsumers(ctx, op.AppID)
	m.S.Audit("supervisor", "endpoint.made_private", op.AppID, map[string]any{"operation": op.ID, "fresh_state": plan.FreshState})
}
