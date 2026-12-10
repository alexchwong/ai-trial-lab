package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/redact"
	"github.com/alexchwong/ai-trial-lab/internal/resources"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// verify independently inspects permissions, runtime, version, route and
// the requested features, then commits the manifest, runtime grants and
// report together, or fails while preserving the partial installation.
func (m *Manager) verify(ctx context.Context, st *execState) {
	rep := &contract.Report{SchemaVersion: contract.VerificationV1, OperationID: st.op.ID, Revision: st.rev}
	now := func() string { return time.Now().UTC().Format(time.RFC3339) }
	if st.rt == nil {
		rep.Unresolved = append(rep.Unresolved, "no runtime was created")
	} else {
		cs, err := m.E.Inspect(ctx, st.rt.ContainerID)
		if err != nil || len(cs) != 1 {
			rep.Unresolved = append(rep.Unresolved, "runtime inspection unavailable")
		} else {
			c := cs[0]
			add := func(prop, exp, got string) {
				rep.Observations = append(rep.Observations, contract.Observation{Subject: c.Name, Property: prop, Expected: exp, Observed: got, At: now()})
			}
			add("image_id", st.rt.ImageID, c.ImageID)
			add("container_id", st.rt.ContainerID, c.ID)
			add("running", "true", fmt.Sprint(c.Running))
			add("read_only_root", "true", fmt.Sprint(c.ReadonlyRootfs))
			add("networks", st.rt.Network, strings.Join(c.Networks, ","))
			add("devices", strings.Join(st.rt.Devices, ","), strings.Join(c.Devices, ","))
			var mounts []string
			for _, mt := range c.Mounts {
				mounts = append(mounts, fmt.Sprintf("%s:%s:rw=%v", mt.Type, mt.Destination, mt.RW))
			}
			sort.Strings(mounts)
			add("mounts", fmt.Sprintf("%d binds, %d volumes", len(st.rt.Binds), len(st.rt.Volumes)), strings.Join(mounts, ","))
			// Egress: observed from the running proxy's own arguments.
			obsEgress, eerr := m.observeEgress(ctx, st.op.AppID)
			if eerr != nil {
				rep.Unresolved = append(rep.Unresolved, "egress could not be observed: "+eerr.Error())
				add("egress", allowString(st.rt.Allow), "unknown")
			} else {
				add("egress", allowString(st.rt.Allow), obsEgress)
				if obsEgress != allowString(st.rt.Allow) {
					rep.Deviations = append(rep.Deviations, "observed egress "+obsEgress+" differs from approved "+allowString(st.rt.Allow))
				}
			}
			for _, d := range engine.Verify(c, st.rt.Expect()) {
				rep.Deviations = append(rep.Deviations, d)
			}
			if !c.Running {
				rep.Deviations = append(rep.Deviations, "runtime is not running")
			}
			// Route: which credential is actually injected, compared in memory.
			obsRoute, rerr := m.observeRoute(ctx, st.rt)
			if rerr != nil {
				rep.Unresolved = append(rep.Unresolved, "provider route could not be observed: "+rerr.Error())
				obsRoute = "unknown"
			}
			want := routeExpect(st.op)
			add("provider_route", "at most "+want, obsRoute)
			if obsRoute != "none" && obsRoute != "unknown" && obsRoute != want {
				rep.Deviations = append(rep.Deviations, "observed credential "+obsRoute+" is not the authorised app route ("+want+")")
			}
		}
	}
	for _, ch := range st.p.Checks {
		cr, ok := st.checks[ch.ID]
		if !ok && st.rt != nil {
			cr, _ = m.runCheck(ctx, st.rt, ch)
		} else if !ok {
			cr = contract.CheckResult{CheckID: ch.ID, Mandatory: ch.Mandatory, Expected: ch.Expected, Outcome: "blocked", At: now()}
		}
		cr.At = now()
		rep.Checks = append(rep.Checks, cr)
	}
	// v1.4 §4: the declared launch target must be exercised by a passing check.
	// Any matching check that passed counts.
	if lcs := contract.LaunchChecks(st.p); len(lcs) > 0 {
		passed := false
		var ids []string
		for _, lc := range lcs {
			ids = append(ids, lc.ID)
			for _, c := range rep.Checks {
				if c.CheckID == lc.ID && c.Outcome == "pass" {
					passed = true
				}
			}
		}
		if !passed {
			rep.Unresolved = append(rep.Unresolved, "the declared launch target ("+st.p.Launch.Interface+") was not exercised by a passing check ("+strings.Join(ids, ", ")+")")
		}
	} else {
		rep.Unresolved = append(rep.Unresolved, "no check exercises the declared launch target")
	}
	m.finishVerification(ctx, st, rep)
}

func routeExpect(op *Op) string {
	if op.Request != nil && op.Request.AppRoutePolicy.RouteID != nil {
		return "credential injected: res_cred_" + *op.Request.AppRoutePolicy.RouteID
	}
	return "none"
}

// observeEgress reads the allowlist from the app's running egress proxy.
func (m *Manager) observeEgress(ctx context.Context, app string) (string, error) {
	ids, err := m.E.ListContainers(ctx, map[string]string{engine.LabelManaged: "true", engine.LabelApp: app, engine.LabelRole: "egress"})
	if err != nil {
		return "", err
	}
	if len(ids) == 0 {
		return "no egress", nil
	}
	cs, err := m.E.Inspect(ctx, ids...)
	if err != nil {
		return "", err
	}
	var dests []sandbox.Allow
	for _, c := range cs {
		if !c.Running {
			continue
		}
		for i := 0; i+1 < len(c.Args); i++ {
			if c.Args[i] == "--allow" || c.Args[i] == "--allow-internal" {
				dests = append(dests, sandbox.Allow{Dest: c.Args[i+1]})
			}
		}
	}
	return allowString(dests), nil
}

// observeRoute reports which credential resource is actually present in the
// runtime's environment ("none" if no credential is injected).
func (m *Manager) observeRoute(ctx context.Context, rt *Runtime) (string, error) {
	if len(rt.CredentialEnv) == 0 {
		return "none", nil
	}
	found := ""
	for name, resID := range rt.CredentialEnv {
		res, err := m.Reg.Get(resID)
		if err != nil {
			return "", err
		}
		val, ok, err := m.Secrets.Get(res.Location)
		if err != nil || !ok {
			return "", fmt.Errorf("credential %s is not stored", resID)
		}
		match, err := m.E.EnvMatches(ctx, rt.ContainerID, name, val)
		if err != nil {
			return "", err
		}
		if !match {
			return "", fmt.Errorf("variable %s does not hold the granted credential", name)
		}
		if found != "" && found != "credential injected: "+resID {
			return "", fmt.Errorf("more than one credential injected")
		}
		found = "credential injected: " + resID
	}
	return found, nil
}

func allowString(a []sandbox.Allow) string {
	var out []string
	for _, x := range a {
		out = append(out, x.Dest)
	}
	sort.Strings(out)
	if len(out) == 0 {
		return "no egress"
	}
	return strings.Join(out, ",")
}

func (m *Manager) finishVerification(ctx context.Context, st *execState, rep *contract.Report) {
	if len(rep.Deviations) > 0 {
		rep.Unresolved = append(rep.Unresolved, "observed runtime differs from the approval")
	}
	rep.Result = rep.Overall()
	awaitingOwner := false
	for _, c := range rep.Checks {
		if c.Mandatory && c.Outcome == "untested" {
			awaitingOwner = true
		}
	}
	if len(rep.Deviations) > 0 {
		rep.Result = "fail"
	}
	b, err := contract.Encode(rep)
	if err != nil {
		m.recordJournalFailure(st.op.ID, fmt.Errorf("%w: encode verification report: %v", errJournalUnavailable, err))
		return
	}
	if _, _, err := m.S.DB.Exec(`INSERT INTO verification_report(operation_id,revision,body,result,at) VALUES(?,?,?,?,?)
ON CONFLICT(operation_id,revision) DO UPDATE SET body=excluded.body, result=excluded.result, at=excluded.at`, st.op.ID, st.rev, b, rep.Result, store.Now()); err != nil {
		m.recordJournalFailure(st.op.ID, fmt.Errorf("%w: write verification report: %v", errJournalUnavailable, err))
		return
	}
	if awaitingOwner && rep.Result == "blocked" && len(rep.Deviations) == 0 && len(rep.Unresolved) == 0 {
		m.step(st.op.ID, "awaiting_owner_observation")
		return
	}
	if rep.Result != "pass" {
		cctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		note, err := m.preserveFailedUpdate(cctx, st)
		if err != nil {
			m.recordJournalFailure(st.op.ID, err)
			return
		}
		failed := []string{}
		for _, c := range rep.Checks {
			if c.Mandatory && c.Outcome != "pass" {
				failed = append(failed, c.CheckID+"="+c.Outcome)
			}
		}
		m.fail(st.op.ID, Failed, "verification_"+rep.Result, fmt.Sprintf("verification %s (%s; deviations: %s). %s", rep.Result,
			strings.Join(failed, ", "), strings.Join(rep.Deviations, "; "), note))
		return
	}
	m.commit(ctx, st, rep)
}

// commit registers ready only after independent observation and a
// successful functional check, with policy rechecked first.
func (m *Manager) commit(ctx context.Context, st *execState, rep *contract.Report) {
	if err := m.policyRecheck(st.op, st.p); err != nil {
		cctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		note, journalErr := m.preserveFailedUpdate(cctx, st)
		if journalErr != nil {
			m.recordJournalFailure(st.op.ID, journalErr)
			return
		}
		m.fail(st.op.ID, Failed, "policy_changed", "policy changed before registration: "+err.Error()+". "+note)
		return
	}
	man := m.manifest(st, rep)
	mb, _ := contract.Encode(man)
	rtb, _ := json.Marshal(st.rt)
	var privateEndpoint resources.Resource
	err := m.S.DB.Tx(func(tx *sqlite.Tx) error {
		r, err := tx.QueryRow("SELECT state, approved_digest FROM operation WHERE id=?", st.op.ID)
		if err != nil || r.Str("state") != Verifying || r.Str("approved_digest") != st.digest {
			return errApprovalInvalid
		}
		if err := m.Reg.Commit(tx, st.op.ID, st.op.AppID, st.rt.ContainerID); err != nil {
			return err
		}
		a, _ := tx.QueryRow("SELECT manifest_json, runtime_json FROM app WHERE id=?", st.op.AppID)
		if _, _, err := tx.Exec(`UPDATE app SET management_kind='managed', interface_kind=?, state='ready', manifest_json=?, manifest_operation=?,
observed_version=?, prior_manifest_json=?, runtime_json=?, prior_runtime_json=?, private=?, updated_at=?, version=version+1 WHERE id=?`,
			man.InterfaceKind, string(mb), st.op.ID, deref(man.ObservedVersion), nullable(a.Str("manifest_json")), string(rtb),
			nullable(a.Str("runtime_json")), st.rt.Private, store.Now(), st.op.AppID); err != nil {
			return err
		}
		// Promote the reinstall record only now, after verification.
		if err := putRecordTx(tx, recordFromExecution(st, man, man.Name)); err != nil {
			return err
		}
		if launch := st.p.Launch; launch.Interface == "api" && launch.PortName != nil {
			for _, p := range st.rt.Ports {
				if p.Name == *launch.PortName {
					resource, becamePrivate, err := m.Reg.RegisterEndpointTx(tx, st.op.AppID, st.rt.ServiceID, p.Name, p.ContainerPort, st.rt.Private)
					if err != nil {
						return err
					}
					if becamePrivate {
						privateEndpoint = resource
					}
					break
				}
			}
		}
		return setStateTx(tx, st.op.ID, Succeeded, map[string]any{"current_step": nil})
	})
	if err != nil {
		m.recordJournalFailure(st.op.ID, fmt.Errorf("%w: commit verified runtime: %v", errJournalUnavailable, err))
		return
	}
	if privateEndpoint.ID != "" {
		m.reconcileEndpointConsumers(privateEndpoint)
	}
	if st.prior != nil {
		m.relinkConsumers(ctx, st.op.AppID)
	}
	// Remove the replaced runtime only after the new one is committed.
	if st.prior != nil && st.prior.ContainerID != "" && st.prior.ContainerID != st.rt.ContainerID {
		cctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		item := Item{Kind: "container", Name: st.prior.ContainerName, Identity: st.prior.ContainerID}
		if err := m.journaledRemoveStopped(cctx, st.op.ID, item); err != nil {
			m.S.Audit("supervisor", "runtime.retirement_incomplete", st.op.ID, map[string]string{"error": redact.String(err.Error())})
		}
	}
	m.S.Audit("supervisor", "operation.succeeded", st.op.ID, map[string]any{"app": st.op.AppID})
}

func deref(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

func (m *Manager) manifest(st *execState, rep *contract.Report) *contract.Manifest {
	name := st.op.AppID
	if a, err := m.S.DB.QueryRow("SELECT name FROM app WHERE id=?", st.op.AppID); err == nil {
		name = a.Str("name")
	}
	opID := st.op.ID
	// The manifest records the declared launch target that verification exercised.
	l := st.p.Launch
	iface := l.Interface
	svc := l.ServiceID
	launch := contract.Launch{Kind: "service", ServiceID: &svc, PortName: l.PortName, Target: l.Path, Argv: []string{}}
	if iface == "cli" {
		launch = contract.Launch{Kind: "argv", ServiceID: &svc, Argv: l.Argv}
	}
	var gs []contract.Grant
	for _, g := range st.p.Grants {
		if g.Scope == "runtime" && g.Subject == st.op.AppID {
			gs = append(gs, g)
		}
	}
	var routeID *string
	observed := "none"
	if st.op.Request.AppRoutePolicy.RouteID != nil {
		routeID = st.op.Request.AppRoutePolicy.RouteID
	}
	for _, o := range rep.Observations {
		if o.Property == "provider_route" {
			observed = o.Observed
		}
	}
	ver := st.rt.ImageRef
	if v := m.imageVersion(st.rt.ImageRef); v != "" {
		ver = v
	}
	manifest := &contract.Manifest{SchemaVersion: contract.ManifestV1, AppID: st.op.AppID, OperationID: &opID, Revision: st.rev, Name: name,
		ObservedVersion: &ver, ManagementKind: "managed", InterfaceKind: iface, RuntimeIDs: []string{st.rt.ContainerID}, Launch: launch,
		Resources: gs, ProviderRoute: contract.ProviderRoute{RouteID: routeID, Observed: observed},
		LifecycleActions: []string{"start", "stop", "remove_keep_data"}, HealthChecks: st.p.Checks, PersistentData: st.p.Retention.PersistentData}
	if st.p.SchemaVersion == contract.ProposalV2 {
		manifest.SchemaVersion = contract.ManifestV2
		manifest.Recipe = st.op.Request.Recipe
		manifest.ArtifactRef = st.rt.ImageRef
		manifest.ImageConfigDigest = st.p.ImageConfigDigest
		manifest.ArchiveDigest = st.p.ArchiveDigest
	}
	return manifest
}

func (m *Manager) imageVersion(ref string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, _, err := m.E.R.Run(ctx, nil, "image", "inspect", "--format", `{{index .Config.Labels "org.opencontainers.image.version"}}`, ref)
	if err != nil {
		return ""
	}
	v := strings.TrimSpace(string(out))
	if v == "<no value>" {
		return ""
	}
	return v
}

// ObserveBody is an owner observation of an interactive check.
type ObserveBody struct {
	CheckID string `json:"check_id"`
	Outcome string `json:"outcome"` // pass or fail
	Note    string `json:"note"`
}

// Observe records the owner's observation of an interactive check and
// completes verification when nothing else is pending.
func (m *Manager) Observe(opID string, b ObserveBody) (*Op, error) {
	op, err := m.Get(opID)
	if err != nil {
		return nil, err
	}
	if op.State != Verifying || op.CurrentStep != "awaiting_owner_observation" {
		return nil, errf(409, "state_conflict", false, "no owner observation is pending")
	}
	if b.Outcome != "pass" && b.Outcome != "fail" {
		return nil, errf(400, "malformed", false, "outcome must be pass or fail")
	}
	r, err := m.S.DB.QueryRow("SELECT body FROM verification_report WHERE operation_id=? AND revision=?", opID, op.ApprovedRevision)
	if err != nil {
		return nil, err
	}
	raw, _ := r["body"].([]byte)
	rep, err := contract.DecodeReport(raw)
	if err != nil {
		return nil, err
	}
	found := false
	for i, c := range rep.Checks {
		if c.CheckID == b.CheckID && c.Outcome == "untested" {
			obs := "owner observation: " + redact.String(b.Note)
			ev := "manual"
			rep.Checks[i].Outcome, rep.Checks[i].Observed, rep.Checks[i].EvidenceRef, rep.Checks[i].At = b.Outcome, &obs, &ev, time.Now().UTC().Format(time.RFC3339)
			found = true
		}
	}
	if !found {
		return nil, errf(404, "not_found", false, "check %s is not awaiting observation", b.CheckID)
	}
	rawP, digest, _, _ := m.Proposal(opID, op.ApprovedRevision)
	p, _ := contract.DecodeProposal(rawP)
	st := &execState{op: op, p: p, rev: op.ApprovedRevision, digest: digest, rt: m.opRuntime(opID, op.ApprovedRevision), prior: m.runtimeOf(op.AppID)}
	m.spawn(opID, func(ctx context.Context) { m.finishVerification(ctx, st, rep) })
	m.wgWaitFor(opID)
	return m.Get(opID)
}

// opRuntime reloads the runtime created by an operation's create step.
func (m *Manager) opRuntime(opID string, rev int) *Runtime {
	r, err := m.S.DB.QueryRow("SELECT observation_json FROM operation_step WHERE operation_id=? AND revision=? AND action='create_service' AND state='done'", opID, rev)
	if err != nil {
		return nil
	}
	var obs struct {
		Runtime *Runtime `json:"runtime"`
	}
	_ = json.Unmarshal([]byte(r.Str("observation_json")), &obs)
	return obs.Runtime
}

// Report returns the latest verification report of an operation.
func (m *Manager) Report(opID string) (json.RawMessage, error) {
	r, err := m.S.DB.QueryRow("SELECT body FROM verification_report WHERE operation_id=? ORDER BY revision DESC LIMIT 1", opID)
	if err != nil {
		return nil, errf(404, "not_found", false, "no verification report")
	}
	b, _ := r["body"].([]byte)
	return b, nil
}

// versionSnapshot records the versions of every route and resource that
// approval depends on.
func (m *Manager) versionSnapshot(op *Op, p *contract.Proposal) map[string]int64 {
	snap := map[string]int64{}
	add := func(table, id string) {
		r, err := m.S.DB.QueryRow("SELECT version FROM "+table+" WHERE id=?", id)
		if err == nil {
			snap[table+"/"+id] = r.Int("version")
		} else {
			snap[table+"/"+id] = -1
		}
	}
	if op.InstallerRouteID != "" {
		add("route", op.InstallerRouteID)
	}
	if rid := op.Request.AppRoutePolicy.RouteID; rid != nil {
		add("route", *rid)
	}
	for _, g := range p.Grants {
		if !strings.HasPrefix(g.ResourceID, contract.NewVolumePrefix) {
			add("resource", g.ResourceID)
		}
	}
	return snap
}

// policyCheckTx rechecks current resource and route versions and grant
// states inside the approval transaction.
func (m *Manager) policyCheckTx(tx *sqlite.Tx, op *Op, p *contract.Proposal, snap map[string]int64) error {
	for k, v := range snap {
		table, id, _ := strings.Cut(k, "/")
		r, err := tx.QueryRow("SELECT version FROM "+table+" WHERE id=?", id)
		if err != nil || v < 0 || r.Int("version") != v {
			return errf(409, "stale_policy", true, "%s %s changed during approval; review again", table, id)
		}
	}
	for _, g := range p.Grants {
		row, err := tx.QueryRow("SELECT state FROM grant_ WHERE id=?", resources.GrantID(op.ID, p.Revision, g.ID))
		if err != nil || row.Str("state") != "proposed" {
			return errf(409, "stale_grant", false, "grant %s was revoked or changed; a revised plan is required", g.ID)
		}
	}
	return nil
}

// policyRecheck applies route and privacy policy (approval, before each
// effect and before registering ready).
func (m *Manager) policyRecheck(op *Op, p *contract.Proposal) error {
	if rid := op.Request.AppRoutePolicy.RouteID; rid != nil {
		pf := m.Routes.Check(*rid, op.AppID, op.Request.AppRoutePolicy.RequireKnownBilling, false)
		if !pf.OK {
			return errf(403, "app_route_blocked", false, "app route: %s", strings.Join(pf.Reasons, "; "))
		}
	}
	for _, g := range p.Grants {
		res, err := m.Reg.Get(g.ResourceID)
		if err != nil {
			continue
		}
		if res.Kind == "credential" {
			routeID := strings.TrimPrefix(res.ID, "res_cred_")
			if op.Request.AppRoutePolicy.RouteID == nil || *op.Request.AppRoutePolicy.RouteID != routeID {
				return errf(403, "credential_not_authorised", false, "credential %s is not the app's authorised route", res.ID)
			}
		}
	}
	if err := m.privacyFor(op.AppID, p); err != nil {
		return errf(403, "privacy", false, "%v", err)
	}
	if err := m.spendBound(context.Background(), op.Request, false); err != nil {
		return err
	}
	if p.Estimates.AppCostMicros != nil && *p.Estimates.AppCostMicros > op.Request.Limits.SpendMaxMicros {
		return errf(403, "spend", false, "estimated app spend exceeds the authorised allowance (%d µ%s)", op.Request.Limits.SpendMaxMicros, op.Request.Limits.Currency)
	}
	_ = resources.Egress
	return nil
}

// cleanupOperation reconciles an operation's engine effects after
// cancellation or bounded cleanup. It removes only an exact, recorded
// candidate after observing its stop. Labels find potential leftovers but
// do not authorize their removal. The prior runtime is preserved.
func (m *Manager) cleanupOperation(ctx context.Context, op *Op) (note string, complete bool) {
	if handled, err := m.recoverSourceBuild(ctx, op); handled && err != nil {
		return "interrupted build cleanup could not be verified: " + err.Error(), false
	}
	sel := map[string]string{engine.LabelManaged: "true", engine.LabelOperation: op.ID, engine.LabelApp: op.AppID, engine.LabelRole: "app"}
	ids, err := m.E.ListContainers(ctx, sel)
	if err != nil {
		return "the engine could not be inspected, so the operation's effects are not yet reconciled (" + err.Error() + ")", false
	}
	if len(ids) > 0 {
		rt := m.opRuntime(op.ID, op.ApprovedRevision)
		if rt == nil || len(ids) != 1 || ids[0] != rt.ContainerID {
			return "the attempt has resources without a matching recorded runtime; preserved for inspection", false
		}
		if _, err := m.stopRecordedRuntime(ctx, op, rt); err != nil && !errors.Is(err, engine.ErrNotFound) {
			return "the recorded candidate could not be stopped: " + err.Error(), false
		}
		target := Item{Kind: "container", Name: rt.ContainerName, Identity: rt.ContainerID}
		if err := m.journaledRemoveStopped(ctx, op.ID, target); err != nil {
			return "the recorded candidate could not be removed: " + err.Error(), false
		}
	}
	left, err := m.E.ListContainers(ctx, sel)
	if err != nil {
		return "removal could not be observed (" + err.Error() + ")", false
	}
	if len(left) > 0 {
		return fmt.Sprintf("%d candidate container(s) remain unresolved", len(left)), false
	}
	note = fmt.Sprintf("%d operation-owned container(s) removed and none observed remaining; data volumes kept.", len(ids))
	return note, true
}
