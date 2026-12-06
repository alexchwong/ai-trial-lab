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
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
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
	if a.Str("state") == "removed" {
		return nil, errf(409, "state_conflict", false, "the app was removed")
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
	m.step(opID, op.Action)
	_, _, _ = m.S.DB.Exec(`INSERT INTO operation_step(operation_id,revision,step_id,seq,action,ownership_label,state,started_at)
VALUES(?,0,?,0,?,?,'intent',?) ON CONFLICT(operation_id,revision,step_id) DO UPDATE SET state='intent'`, opID, op.Action, op.Action,
		engine.LabelApp+"="+op.AppID, store.Now())
	note, err := m.doLifecycle(ctx, op)
	state := "done"
	if err != nil {
		state = "failed"
	}
	_, _, _ = m.S.DB.Exec("UPDATE operation_step SET state=?, output=?, finished_at=? WHERE operation_id=? AND revision=0 AND step_id=?", state, note, store.Now(), opID, op.Action)
	if err != nil {
		var e *Error
		code := "lifecycle_failed"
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
		if err := m.startRuntime(ctx, rt, op.ID); err != nil {
			return "", err
		}
		_, _, err := m.S.DB.Exec("UPDATE app SET state='ready', updated_at=? WHERE id=?", store.Now(), op.AppID)
		return "started", err
	case "stop":
		if rt != nil && rt.ContainerID != "" {
			if err := m.E.Stop(ctx, rt.ContainerID); err != nil && !strings.Contains(err.Error(), "No such container") {
				return "", err
			}
		}
		if err := m.SB.RemoveAuxiliary(ctx, op.AppID); err != nil {
			return "", err
		}
		_, _, err := m.S.DB.Exec("UPDATE app SET state='stopped', updated_at=? WHERE id=?", store.Now(), op.AppID)
		return "stopped; egress and publication removed", err
	case "remove_keep_data":
		ids, err := m.E.ListContainers(ctx, map[string]string{engine.LabelManaged: "true", engine.LabelApp: op.AppID})
		if err != nil {
			return "", err
		}
		for _, id := range ids {
			if err := m.E.Remove(ctx, id); err != nil {
				return "", err
			}
		}
		_ = m.E.RemoveNetwork(ctx, sandbox.AppNetwork(op.AppID))
		err = m.S.DB.Tx(func(tx *sqlite.Tx) error {
			if err := m.Reg.RevokeApp(tx, op.AppID); err != nil {
				return err
			}
			if _, _, err := tx.Exec("DELETE FROM resource WHERE kind='endpoint' AND owner=?", op.AppID); err != nil {
				return err
			}
			_, _, err := tx.Exec("UPDATE app SET state='removed', updated_at=? WHERE id=?", store.Now(), op.AppID)
			return err
		})
		return fmt.Sprintf("removed %d container(s); app data volumes and outputs kept; shared model files untouched", len(ids)), err
	}
	return "", errf(400, "malformed", false, "unknown action")
}

// revalidate checks committed grants and the observed boundary before a
// restart. An empty result means the runtime may start.
func (m *Manager) revalidate(ctx context.Context, appID string, rt *Runtime) []string {
	var bad []string
	gs, err := m.Reg.Grants(appID, "", "committed")
	if err != nil {
		return []string{"grant store unavailable"}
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
	if err != nil || len(cs) != 1 {
		return append(bad, "runtime cannot be observed")
	}
	bad = append(bad, engine.Verify(cs[0], rt.Expect())...)
	if rt.Private {
		pubs, err := m.E.ListContainers(ctx, map[string]string{engine.LabelManaged: "true", engine.LabelApp: appID, engine.LabelRole: "publish"})
		if err != nil || len(pubs) > 0 {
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
	}
	sort.Strings(bad)
	return bad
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
		app := r.Str("id")
		if act, err := m.S.DB.QueryRow("SELECT id FROM operation WHERE app_id=? AND state IN ('applying','verifying')", app); err == nil && act.Str("id") != "" {
			continue
		}
		rt := m.runtimeOf(app)
		if rt == nil {
			continue
		}
		bad := m.revalidate(ctx, app, rt)
		if len(bad) == 0 {
			continue
		}
		_ = m.E.Stop(ctx, rt.ContainerID)
		_ = m.SB.RemoveAuxiliary(ctx, app)
		m.suspend(app, bad)
	}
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

// DeletePreview lists exactly the supervisor-owned volumes that deleting an
// app's retained data would remove.
type DeletePreview struct {
	ID        string   `json:"id"`
	AppID     string   `json:"app_id"`
	Volumes   []string `json:"volumes"`
	Digest    string   `json:"digest"`
	ExpiresAt string   `json:"expires_at"`
	Note      string   `json:"note"`
}

func (m *Manager) appVolumes(ctx context.Context, appID string) ([]string, error) {
	out, _, err := m.E.R.Run(ctx, nil, "volume", "ls", "-q", "--filter", "label="+engine.LabelManaged+"=true", "--filter", "label="+engine.LabelApp+"="+appID)
	if err != nil {
		return nil, err
	}
	v := strings.Fields(string(out))
	sort.Strings(v)
	return v, nil
}

// PreviewDeleteData prepares a deterministic preview bound to app ID and
// the exact supervisor-owned volumes.
func (m *Manager) PreviewDeleteData(ctx context.Context, appID string) (*DeletePreview, error) {
	a, err := m.S.DB.QueryRow("SELECT state, management_kind FROM app WHERE id=?", appID)
	if err != nil {
		return nil, errf(404, "not_found", false, "app not found")
	}
	if a.Str("state") != "removed" || a.Str("management_kind") != "managed" {
		return nil, errf(409, "state_conflict", false, "remove the app (keeping data) before deleting its retained data")
	}
	vols, err := m.appVolumes(ctx, appID)
	if err != nil {
		return nil, err
	}
	p := &DeletePreview{ID: store.NewID("del"), AppID: appID, Volumes: vols, ExpiresAt: time.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339),
		Note: "Shared model files, named folders and other apps' data are not affected."}
	b, _ := json.Marshal(map[string]any{"app": appID, "volumes": vols})
	p.Digest = contract.Digest(b)
	pj, _ := json.Marshal(p)
	return p, m.S.SetSetting("delete_preview:"+p.ID, string(pj), 0)
}

// ConfirmDeleteData deletes exactly the previewed volumes if nothing changed.
func (m *Manager) ConfirmDeleteData(ctx context.Context, previewID, digest string) ([]string, error) {
	v, _, _ := m.S.GetSetting("delete_preview:" + previewID)
	if v == "" || v == "consumed" {
		return nil, errf(409, "preview_invalid", false, "the preview is missing or already used; prepare a new preview")
	}
	var p DeletePreview
	_ = json.Unmarshal([]byte(v), &p)
	if t, _ := time.Parse(time.RFC3339, p.ExpiresAt); time.Now().After(t) {
		return nil, errf(409, "preview_expired", false, "the preview expired; prepare a new preview")
	}
	if digest != p.Digest {
		return nil, errf(409, "digest_mismatch", false, "the confirmation does not match the preview")
	}
	cur, err := m.appVolumes(ctx, p.AppID)
	if err != nil {
		return nil, err
	}
	b, _ := json.Marshal(map[string]any{"app": p.AppID, "volumes": cur})
	if contract.Digest(b) != p.Digest {
		return nil, errf(409, "preview_changed", false, "the app's data changed since the preview; prepare a new preview")
	}
	if err := m.S.SetSetting("delete_preview:"+previewID, "consumed", -1); err != nil {
		return nil, err
	}
	var removed []string
	for _, vol := range p.Volumes {
		l, err := m.E.VolumeLabels(ctx, vol)
		if err != nil || l[engine.LabelApp] != p.AppID || l[engine.LabelManaged] != "true" {
			continue
		}
		if err := m.E.RemoveVolume(ctx, vol); err == nil {
			removed = append(removed, vol)
		}
	}
	m.S.Audit("owner", "app.delete_data", p.AppID, map[string]any{"volumes": removed})
	return removed, nil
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
