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
	"github.com/alexchwong/ai-trial-lab/internal/resources"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// Lifecycle actions need no model route or call.
var lifecycleActions = map[string]bool{"start": true, "stop": true, "remove_keep_data": true}

// Lifecycle queues and journals a deterministic owner action on an app's
// current supervisor-observed runtime. Stop preempts an active mutation by
// revoking its grants first; start and remove follow the conflict rules.
func (m *Manager) Lifecycle(appID, action, idemKey string) (*Op, error) {
	if !lifecycleActions[action] {
		return nil, errf(400, "malformed", false, "action must be start, stop or remove_keep_data")
	}
	if strings.TrimSpace(idemKey) == "" {
		return nil, errf(400, "idempotency_key_required", false, "an Idempotency-Key header is required")
	}
	hash := bodyHash([]byte(appID + "|" + action))
	if r, err := m.S.DB.QueryRow("SELECT * FROM operation WHERE idempotency_key=?", idemKey); err == nil {
		if r.Str("request_sha256") != hash {
			return nil, &Error{Code: "idempotency_conflict", Reason: "this Idempotency-Key was used with different content", OperationID: r.Str("id"), HTTP: 409}
		}
		return rowOp(r), nil
	}
	a, err := m.S.DB.QueryRow("SELECT * FROM app WHERE id=?", appID)
	if err != nil {
		return nil, errf(404, "not_found", false, "app %s not found", appID)
	}
	switch st := a.Str("state"); {
	case st == "removed" || st == AppPurged:
		return nil, errf(409, "state_conflict", false, "the app was removed")
	case st == AppCleanupIncomplete:
		return nil, errf(409, "cleanup_incomplete", false, "cleanup is incomplete; use Retry cleanup before %s", action)
	case a.Str("management_kind") == "managed" && !installed(st):
		return nil, errf(409, "state_conflict", false, "the app is %s, not installed", st)
	}
	if action == "stop" {
		if act, err := m.S.DB.QueryRow("SELECT id FROM operation WHERE app_id=? AND state IN ('researching','awaiting_approval','applying','verifying','interrupted')", appID); err == nil {
			if _, err := m.Cancel(act.Str("id")); err != nil {
				return nil, err
			}
		}
	}
	opID := store.NewID("op")
	now := store.Now()
	err = m.S.DB.Tx(func(tx *sqlite.Tx) error {
		if act, err := tx.QueryRow("SELECT id FROM operation WHERE app_id=? AND state IN ('researching','awaiting_approval','applying','verifying','interrupted')", appID); err == nil {
			return &Error{Code: "conflict", Reason: "another operation is active for this app", OperationID: act.Str("id"), Retryable: true, HTTP: 409}
		}
		_, _, err := tx.Exec(`INSERT INTO operation(id,app_id,action,state,idempotency_key,request_sha256,request_json,current_step,created_at,updated_at)
VALUES(?,?,?,?,?,?,'{}','queued',?,?)`, opID, appID, action, Applying, idemKey, hash, now, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	m.S.Audit("owner", "lifecycle."+action, appID, map[string]any{"operation": opID})
	m.spawn(opID, func(ctx context.Context) { m.runLifecycle(ctx, opID) })
	return m.Get(opID)
}

func (m *Manager) runLifecycle(ctx context.Context, opID string) {
	op, err := m.Get(opID)
	if err != nil || op.State != Applying {
		return
	}
	if op.Action == ActRemoveKeep {
		if a, err := m.S.DB.QueryRow("SELECT management_kind FROM app WHERE id=?", op.AppID); err == nil && a.Str("management_kind") == "managed" {
			// Uninstall (keep data): exclusively app-owned runtime software,
			// helpers, network and eligible image; data and record retained.
			m.captureLegacyRecord(ctx, op.AppID)
			inv, err := m.Inventory(ctx, op.AppID, ActRemoveKeep)
			if err != nil {
				m.fail(opID, Failed, "inventory_failed", err.Error())
				return
			}
			m.removeInventory(ctx, op, inv)
			return
		}
	}
	m.step(opID, op.Action)
	if _, _, err := m.S.DB.Exec(`INSERT INTO operation_step(operation_id,revision,step_id,seq,action,ownership_label,state,started_at)
VALUES(?,0,?,0,?,?,'intent',?)`, opID, op.Action, op.Action, engine.LabelApp+"="+op.AppID, store.Now()); err != nil {
		m.recordJournalFailure(opID, fmt.Errorf("%w: write lifecycle step intent: %v", errJournalUnavailable, err))
		return
	}
	note, err := m.doLifecycle(ctx, op)
	if errors.Is(err, errJournalUnavailable) {
		m.recordJournalFailure(opID, err)
		return
	}
	state := "done"
	if err != nil {
		state = "failed"
	}
	_, changed, journalErr := m.S.DB.Exec("UPDATE operation_step SET state=?, output=?, finished_at=? WHERE operation_id=? AND revision=0 AND step_id=? AND state='intent'",
		state, note, store.Now(), opID, op.Action)
	if journalErr != nil || changed != 1 {
		m.recordJournalFailure(opID, fmt.Errorf("%w: write lifecycle step receipt (updated %d): %v", errJournalUnavailable, changed, journalErr))
		return
	}
	if err != nil {
		var e *Error
		code := stopErrorCode(err)
		if errors.As(err, &e) {
			code = e.Code
		}
		m.fail(opID, Failed, code, err.Error())
		return
	}
	_ = m.setState(opID, []string{Applying}, Succeeded, map[string]any{"current_step": nil})
}

func (m *Manager) doLifecycle(ctx context.Context, op *Op) (string, error) {
	a, err := m.S.DB.QueryRow("SELECT * FROM app WHERE id=?", op.AppID)
	if err != nil {
		return "", err
	}
	kind := a.Str("management_kind")
	if kind == "external" || kind == "shortcut" {
		if op.Action != "remove_keep_data" {
			return "", errf(422, "unsupported", false, "%s apps are not managed by ATL; start and stop them yourself", kind)
		}
		_, _, err := m.S.DB.Exec("UPDATE app SET state='removed', updated_at=? WHERE id=?", store.Now(), op.AppID)
		return "registration removed; ATL made no change to the external app or its credentials", err
	}
	rt := m.runtimeOf(op.AppID)
	switch op.Action {
	case "start":
		if rt == nil {
			return "", errf(409, "state_conflict", false, "the app has no installed runtime")
		}
		if bad := m.revalidate(ctx, op.AppID, rt); len(bad) > 0 {
			m.suspend(op.AppID, bad)
			return "", errf(409, "boundary_unverified", false, "start suspended: %s. Repair through a new plan.", strings.Join(bad, "; "))
		}
		if err := m.startRuntime(ctx, rt, op); err != nil {
			return "", err
		}
		_, _, err := m.S.DB.Exec("UPDATE app SET state='ready', updated_at=? WHERE id=?", store.Now(), op.AppID)
		return "started", err
	case "stop":
		if m.OnRevoke != nil {
			m.OnRevoke(op.AppID)
		}
		if rt != nil && rt.ContainerID != "" {
			if _, err := m.stopRecordedRuntime(ctx, op, rt); err != nil && !errors.Is(err, engine.ErrNotFound) {
				return "", err
			}
		}
		if err := m.SB.RemoveAuxiliary(ctx, op.AppID); err != nil {
			return "", err
		}
		// Consumers' links to this app's endpoint end with it.
		if err := m.SB.RemoveLinksTo(ctx, op.AppID); err != nil {
			return "", err
		}
		_, _, err := m.S.DB.Exec("UPDATE app SET state='stopped', updated_at=? WHERE id=?", store.Now(), op.AppID)
		return "stopped; egress, publication and private links removed", err
	}
	return "", errf(400, "malformed", false, "unknown action")
}

// revalidate checks committed grants and the observed boundary before a
// restart. An empty result means the runtime may start.
func (m *Manager) revalidate(ctx context.Context, appID string, rt *Runtime) []string {
	bad, interrupted := m.observeBoundary(ctx, appID, rt)
	if interrupted {
		bad = append(bad, "runtime observation was interrupted")
	}
	return bad
}

// observeBoundary keeps completed findings even when a later Docker call is interrupted.
func (m *Manager) observeBoundary(ctx context.Context, appID string, rt *Runtime) (bad []string, interrupted bool) {
	gs, err := m.Reg.Grants(appID, "", "committed")
	if err != nil {
		return []string{"grant store unavailable"}, false
	}
	committed := map[string]bool{}
	for _, g := range gs {
		if g.RuntimeIdentity != rt.ContainerID {
			bad = append(bad, "grant "+g.ID+" is bound to a different runtime")
		}
		if !strings.HasPrefix(g.ResourceID, contract.NewVolumePrefix) {
			if _, err := m.Reg.Get(g.ResourceID); err != nil {
				bad = append(bad, "granted resource "+g.ResourceID+" no longer exists")
			}
		}
		committed[g.ResourceID] = true
	}
	man := m.manifestOf(appID)
	if man != nil {
		for _, g := range man.Resources {
			if !committed[g.ResourceID] {
				bad = append(bad, "grant for "+g.ResourceID+" was revoked")
			}
		}
	}
	cs, err := m.E.Inspect(ctx, rt.ContainerID)
	if ctx.Err() == context.Canceled && errors.Is(err, context.Canceled) {
		return bad, true
	}
	if err != nil || len(cs) != 1 {
		return append(bad, "runtime cannot be observed"), false
	}
	bad = append(bad, engine.Verify(cs[0], rt.Expect())...)
	if rt.Private {
		pubs, err := m.E.ListContainers(ctx, map[string]string{engine.LabelManaged: "true", engine.LabelApp: appID, engine.LabelRole: "publish"})
		interrupted = ctx.Err() == context.Canceled && errors.Is(err, context.Canceled)
		if !interrupted && (err != nil || len(pubs) > 0) {
			bad = append(bad, "a private runtime has a host publication")
		}
		for _, p := range rt.Ports {
			if p.HostPort > 0 {
				bad = append(bad, "a private runtime records a host port")
			}
		}
		if err := m.privateEngine(); err != nil {
			bad = append(bad, err.Error())
		}
		for _, l := range rt.Links {
			if err := m.linkShallow(l); err != nil {
				bad = append(bad, "private link to "+l.ProviderAlias+": "+err.Error())
			}
		}
	}
	sort.Strings(bad)
	return bad, interrupted
}

// linkShallow checks a link's provider from the records only: a managed,
// ready, private app whose declared endpoint is still registered as private
// and whose own runtime has no egress (its downstream stays private).
func (m *Manager) linkShallow(l Link) error {
	res, err := m.Reg.Get(l.ResourceID)
	if err != nil || res.Kind != "endpoint" || res.Sensitivity != "private" {
		return errors.New("the provider endpoint is no longer a registered private endpoint")
	}
	if owner, _ := res.Detail["app_id"].(string); owner != l.Provider || res.Location != fmt.Sprintf("%s:%d", l.ProviderAlias, l.Port) {
		return errors.New("the provider's declared endpoint changed")
	}
	a, err := m.S.DB.QueryRow("SELECT state, private, management_kind FROM app WHERE id=?", l.Provider)
	if err != nil || a.Int("private") != 1 || a.Str("management_kind") != "managed" {
		return errors.New("the provider is not a managed private app")
	}
	prt := m.runtimeOf(l.Provider)
	if prt == nil || !prt.Private || len(prt.Allow) > 0 {
		return errors.New("the provider's runtime is not private")
	}
	for _, d := range prt.Links {
		if r2, err := m.Reg.Get(d.ResourceID); err != nil || r2.Sensitivity != "private" {
			return errors.New("the provider links to a service outside the private boundary")
		}
	}
	return nil
}

// relinkConsumers re-creates the relays of running private consumers after a
// provider's runtime was replaced (update, reinstall, reconfiguration), so
// each relay dials the provider's current container. A consumer whose link
// can no longer be made is stopped (fail closed).
func (m *Manager) relinkConsumers(ctx context.Context, provider string) {
	_ = m.SB.RemoveLinksTo(ctx, provider)
	rows, err := m.S.DB.Query("SELECT id FROM app WHERE management_kind='managed' AND state='ready' AND private=1 AND id<>?", provider)
	if err != nil {
		return
	}
	prt := m.runtimeOf(provider)
	for _, r := range rows {
		rt := m.runtimeOf(r.Str("id"))
		if rt == nil {
			continue
		}
		for _, l := range rt.Links {
			if l.Provider != provider {
				continue
			}
			err := m.linkEligible(ctx, l)
			if err == nil && prt != nil {
				err = m.SB.EnsureLink(ctx, r.Str("id"), resources.UniqueAlias(r.Str("id"), rt.ServiceID), provider, l.ProviderAlias, prt.ContainerName, l.Port, "relink")
			}
			if err != nil {
				_, _ = m.Lifecycle(r.Str("id"), "stop", "relink-"+provider+"-"+r.Str("id")+"-"+fmt.Sprint(time.Now().UnixNano()))
			}
		}
	}
}

// linkEligible is linkShallow plus the provider's observed eligibility.
func (m *Manager) linkEligible(ctx context.Context, l Link) error {
	if err := m.linkShallow(l); err != nil {
		return err
	}
	_, err := m.PrivateEligible(ctx, l.Provider)
	return err
}

func (m *Manager) manifestOf(appID string) *contract.Manifest {
	r, err := m.S.DB.QueryRow("SELECT manifest_json FROM app WHERE id=?", appID)
	if err != nil || r.Str("manifest_json") == "" {
		return nil
	}
	man, err := contract.DecodeManifest([]byte(r.Str("manifest_json")))
	if err != nil {
		return nil
	}
	return man
}

func (m *Manager) suspend(appID string, bad []string) {
	b, _ := json.Marshal(bad)
	_, _, _ = m.S.DB.Exec("UPDATE app SET state='suspended', updated_at=? WHERE id=?", store.Now(), appID)
	_ = m.S.SetSetting("drift:"+appID, string(b), -1)
	m.S.Audit("supervisor", "app.suspended", appID, map[string]any{"mismatch": bad})
}

// CheckDrift observes every running managed app; a violated or unknown
// boundary stops the workload and shows the mismatch.
func (m *Manager) CheckDrift(ctx context.Context) {
	rows, err := m.S.DB.Query("SELECT id FROM app WHERE management_kind='managed' AND state='ready'")
	if err != nil {
		return
	}
	for _, r := range rows {
		if ctx.Err() != nil {
			return
		}
		app := r.Str("id")
		if act, err := m.S.DB.QueryRow("SELECT id FROM operation WHERE app_id=? AND state IN ('applying','verifying')", app); err == nil && act.Str("id") != "" {
			continue
		}
		rt := m.runtimeOf(app)
		if rt == nil {
			continue
		}
		// PrivateEligible observes the boundary again before admitting private
		// work, including on reopen after an interrupted periodic check.
		bad, _ := m.observeBoundary(ctx, app, rt)
		if len(bad) == 0 {
			continue
		}
		if m.OnRevoke != nil {
			m.OnRevoke(app)
		}
		// Shutdown drains the checker. Give a completed finding its own
		// observation window so shutdown cannot cancel its containment.
		contain, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*engine.StopObservationWindow+5*time.Second)
		if err := m.containDriftedRuntime(contain, app, rt, bad); err != nil {
			bad = append(bad, "runtime access containment was not confirmed")
			m.S.Audit("supervisor", "containment.incomplete", app, nil)
		}
		if err := m.SB.RemoveAuxiliary(contain, app); err != nil {
			bad = append(bad, "auxiliary access removal was not confirmed")
		}
		cancel()
		m.suspend(app, bad)
	}
}

func (m *Manager) containDriftedRuntime(ctx context.Context, app string, rt *Runtime, reason []string) error {
	c, err := m.E.ContainerState(ctx, rt.ContainerID)
	if errors.Is(err, engine.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !matchesRuntime(c, app, rt) {
		return errors.New("cannot verify drifted runtime identity")
	}
	receipt := struct {
		Identity        string            `json:"identity"`
		Reason          []string          `json:"reason"`
		State           string            `json:"state"`
		Result          engine.StopResult `json:"result"`
		DataConsistency string            `json:"data_consistency,omitempty"`
	}{Identity: c.ID, Reason: reason, State: "intent"}
	key := "containment:" + app
	body, _ := json.Marshal(receipt)
	if err := m.S.SetSetting(key, string(body), -1); err != nil {
		return err
	}
	receipt.Result, err = m.E.StopAndObserve(ctx, c.ID)
	if errors.Is(err, engine.ErrStopIncomplete) {
		current, inspectErr := m.E.ContainerState(ctx, c.ID)
		if inspectErr == nil && matchesRuntime(current, app, rt) {
			receipt.State = "force_intent"
			body, _ = json.Marshal(receipt)
			if err := m.S.SetSetting(key, string(body), -1); err != nil {
				return err
			}
			receipt.Result, err = m.E.ContainRuntime(ctx, c.ID)
			if receipt.Result.Signal == "SIGKILL" {
				receipt.DataConsistency = "unverified"
			}
		}
	}
	receipt.State = "observed"
	if err != nil {
		receipt.State = "unresolved"
	}
	body, _ = json.Marshal(receipt)
	return errors.Join(err, m.S.SetSetting(key, string(body), -1))
}

// RegisterBody registers an existing external app or HTTPS shortcut.
type RegisterBody struct {
	Kind     string `json:"kind"` // external or shortcut
	Name     string `json:"name"`
	URL      string `json:"url"`      // shortcut or external endpoint
	Launcher string `json:"launcher"` // external: owner-selected existing launcher path
}

// Register records an external app or shortcut with its actual management
// level: no managed isolation, uninstall or provider-revocation claims.
func (m *Manager) Register(b RegisterBody) (string, error) {
	if strings.TrimSpace(b.Name) == "" {
		return "", errf(400, "malformed", false, "name is required")
	}
	var launch contract.Launch
	iface := "web"
	switch b.Kind {
	case "shortcut":
		if err := contract.CheckHTTPSURL(b.URL); err != nil {
			return "", errf(400, "malformed", false, "shortcut: %v", err)
		}
		u := b.URL
		launch = contract.Launch{Kind: "url", Target: &u, Argv: []string{}}
	case "external":
		switch {
		case b.Launcher != "":
			if !strings.HasPrefix(b.Launcher, "/") {
				return "", errf(400, "malformed", false, "launcher must be an absolute path")
			}
			l := b.Launcher
			iface = "desktop"
			launch = contract.Launch{Kind: "launcher", Target: &l, Argv: []string{}}
		case b.URL != "":
			if !strings.HasPrefix(b.URL, "http://127.0.0.1:") && !strings.HasPrefix(b.URL, "http://localhost:") && contract.CheckHTTPSURL(b.URL) != nil {
				return "", errf(400, "malformed", false, "endpoint must be https or a loopback http URL")
			}
			u := b.URL
			launch = contract.Launch{Kind: "url", Target: &u, Argv: []string{}}
		default:
			return "", errf(400, "malformed", false, "choose an existing launcher or endpoint")
		}
	default:
		return "", errf(400, "malformed", false, "kind must be external or shortcut")
	}
	id := store.NewID("app")
	man := &contract.Manifest{SchemaVersion: contract.ManifestV1, AppID: id, Name: b.Name, ManagementKind: b.Kind, InterfaceKind: iface,
		Launch: launch, ProviderRoute: contract.ProviderRoute{Observed: "not managed by ATL"}, LifecycleActions: []string{"remove_keep_data"}}
	mb, _ := contract.Encode(man)
	tj, _ := json.Marshal(map[string]any{"name": b.Name, "official_url": nil, "app_id": nil})
	now := store.Now()
	_, _, err := m.S.DB.Exec(`INSERT INTO app(id,name,target_json,management_kind,interface_kind,state,manifest_json,created_at,updated_at)
VALUES(?,?,?,?,?,'registered',?,?,?)`, id, b.Name, string(tj), b.Kind, iface, string(mb), now, now)
	m.S.Audit("owner", "app.register", id, map[string]any{"kind": b.Kind})
	return id, err
}

// PrivateEligible observes, immediately before private content is sent,
// that an app is a ready managed private runtime that is not cloud-capable:
// the private flag is set, no committed grant gives egress or credentials,
// no egress proxy exists for it, and its observed boundary matches the
// approval. Any unknown makes it ineligible.
func (m *Manager) PrivateEligible(ctx context.Context, appID string) (*Runtime, error) {
	a, err := m.S.DB.QueryRow("SELECT state, management_kind, private FROM app WHERE id=?", appID)
	if err != nil {
		return nil, errf(404, "not_found", false, "app not found")
	}
	if a.Str("management_kind") != "managed" || a.Str("state") != "ready" {
		return nil, errf(409, "not_private", false, "only ready managed apps can receive private work; external apps are unverified for private use")
	}
	if a.Int("private") != 1 {
		return nil, errf(403, "not_private", false, "this app was not installed as a private workload")
	}
	rt := m.runtimeOf(appID)
	if rt == nil || !rt.Private || len(rt.Allow) > 0 {
		return nil, errf(403, "not_private", false, "the app's runtime record is not private or has egress")
	}
	gs, err := m.Reg.Grants(appID, "", "committed", "provisional")
	if err != nil {
		return nil, errf(503, "unknown_boundary", true, "grants could not be read")
	}
	for _, g := range gs {
		if g.ResourceID == resources.SharedSearch {
			return nil, errf(403, "cloud_capable", false, "the app holds a shared search grant and is cloud-capable")
		}
		if res, err := m.Reg.Get(g.ResourceID); err == nil && (res.Kind == "destination" || res.Kind == "credential") {
			return nil, errf(403, "cloud_capable", false, "the app holds a %s grant and is cloud-capable", res.Kind)
		}
	}
	proxies, err := m.E.ListContainers(ctx, map[string]string{engine.LabelManaged: "true", engine.LabelApp: appID, engine.LabelRole: "egress"})
	if err != nil {
		return nil, errf(503, "unknown_boundary", true, "the engine could not be inspected")
	}
	if len(proxies) > 0 {
		return nil, errf(403, "cloud_capable", false, "an egress proxy is attached to the app")
	}
	if bad := m.revalidate(ctx, appID, rt); len(bad) > 0 {
		return nil, errf(403, "unknown_boundary", false, "the observed boundary differs from the approval: %s", strings.Join(bad, "; "))
	}
	cs, err := m.E.Inspect(ctx, rt.ContainerID)
	if err != nil || len(cs) != 1 || !cs[0].Running {
		return nil, errf(409, "not_running", true, "the app is not running")
	}
	for _, n := range cs[0].Networks {
		if n != rt.Network {
			return nil, errf(403, "cloud_capable", false, "the app is attached to network %s", n)
		}
	}
	return rt, nil
}

// Capability is an allowlisted private operation an app has demonstrated.
type Capability struct {
	Operation string `json:"operation"` // openai_chat
	PortName  string `json:"port_name"`
	Path      string `json:"path"`
	Model     string `json:"model,omitempty"`
	CheckID   string `json:"check_id"`
}

// PrivateCapabilities derives typed private operations from the app's
// committed verification: a mandatory or optional HTTP check that passed
// against the chat-completions endpoint proves the openai_chat operation on
// that port. Nothing is offered on assumption.
func (m *Manager) PrivateCapabilities(appID string) ([]Capability, error) {
	a, err := m.S.DB.QueryRow("SELECT manifest_operation FROM app WHERE id=?", appID)
	if err != nil {
		return nil, errf(404, "not_found", false, "app not found")
	}
	man := m.manifestOf(appID)
	out := []Capability{}
	if man == nil || a.Str("manifest_operation") == "" {
		return out, nil
	}
	raw, err := m.Report(a.Str("manifest_operation"))
	if err != nil {
		return out, nil
	}
	rep, err := contract.DecodeReport(raw)
	if err != nil || rep.Result != "pass" {
		return out, nil
	}
	passed := map[string]bool{}
	for _, c := range rep.Checks {
		if c.Outcome == "pass" {
			passed[c.CheckID] = true
		}
	}
	for _, ch := range man.HealthChecks {
		h := ch.HTTP
		if !passed[ch.ID] || ch.Kind != "http" || h == nil || h.Method != "POST" || !strings.HasSuffix(h.Path, "/chat/completions") {
			continue
		}
		c := Capability{Operation: "openai_chat", PortName: h.PortName, Path: h.Path, CheckID: ch.ID}
		if h.Body != nil {
			var body struct {
				Model string `json:"model"`
			}
			if json.Unmarshal([]byte(*h.Body), &body) == nil {
				c.Model = body.Model
			}
		}
		out = append(out, c)
	}
	return out, nil
}

// reconcileEndpointConsumers revokes grants to an endpoint that became
// private when the consumer is cloud-capable, and stops that consumer.
func (m *Manager) reconcileEndpointConsumers(res resources.Resource) {
	gs, err := m.Reg.Grants("", "", "committed", "provisional", "proposed")
	if err != nil {
		return
	}
	for _, g := range gs {
		if g.ResourceID != res.ID || g.Subject == res.Owner {
			continue
		}
		if m.consumerCloudCapable(g.Subject) {
			_, _ = m.Reg.RevokeGrant(g.ID)
			if g.State == "committed" {
				_, _ = m.Lifecycle(g.Subject, "stop", "endpoint-private-"+g.ID+"-"+fmt.Sprint(time.Now().UnixNano()))
			}
			m.S.Audit("supervisor", "grant.revoked_endpoint_private", g.ID, map[string]any{"endpoint": res.ID, "consumer": g.Subject})
		}
	}
}

// consumerCloudCapable reports whether an app holds egress or credentials.
func (m *Manager) consumerCloudCapable(appID string) bool {
	gs, _ := m.Reg.Grants(appID, "", "committed", "provisional", "proposed")
	for _, g := range gs {
		if res, err := m.Reg.Get(g.ResourceID); err == nil && (res.Kind == "destination" || res.Kind == "credential") {
			return true
		}
	}
	return false
}

// LaunchOutputMax bounds the output a CLI launch returns to the owner.
const LaunchOutputMax = 64 << 10

// RunLaunch runs a ready CLI app's verified launch argv (exactly the argv
// recorded in its manifest at verification) in its running runtime, with a
// bounded time and output (audit 6a39fbb L3). It never runs other argv.
func (m *Manager) RunLaunch(ctx context.Context, appID string) (out string, exit int, truncated bool, err error) {
	a, err := m.S.DB.QueryRow("SELECT state FROM app WHERE id=?", appID)
	if err != nil {
		return "", 0, false, errf(404, "not_found", false, "app not found")
	}
	man := m.manifestOf(appID)
	if man == nil || man.Launch.Kind != "argv" || len(man.Launch.Argv) == 0 {
		return "", 0, false, errf(422, "unsupported", false, "this app has no verified command to run")
	}
	rt := m.runtimeOf(appID)
	if rt == nil || rt.ContainerID == "" || a.Str("state") != "ready" {
		return "", 0, false, errf(409, "state_conflict", false, "start the app first; its command runs in the running runtime")
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	b, code, err := m.E.Exec(cctx, rt.ContainerID, man.Launch.Argv, nil)
	if err != nil {
		return "", 0, false, errf(502, "exec_failed", true, "could not run the command: %v", err)
	}
	if len(b) > LaunchOutputMax {
		b, truncated = b[:LaunchOutputMax], true
	}
	m.S.Audit("owner", "app.launch_cli", appID, map[string]any{"argv": man.Launch.Argv, "exit": code})
	return string(b), code, truncated, nil
}
