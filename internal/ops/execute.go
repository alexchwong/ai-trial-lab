package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/redact"
	"github.com/alexchwong/ai-trial-lab/internal/resources"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// MaxStepOutput caps captured diagnostic output per step.
const MaxStepOutput = 64 << 10

// PortMap is a service port and its loopback publication, if approved.
type PortMap struct {
	Name          string `json:"name"`
	ContainerPort int    `json:"container_port"`
	HostPort      int    `json:"host_port,omitempty"`
}

// Runtime is the supervisor's record of an app's single runtime container.
type Runtime struct {
	OperationID   string               `json:"operation_id"`
	Revision      int                  `json:"revision"`
	ServiceID     string               `json:"service_id"`
	ContainerName string               `json:"container_name"`
	ContainerID   string               `json:"container_id"`
	ImageRef      string               `json:"image_ref"`
	ImageID       string               `json:"image_id"`
	Network       string               `json:"network"`
	Binds         []engine.Bind        `json:"binds"`
	Volumes       []engine.VolumeMount `json:"volumes"`
	Devices       []string             `json:"devices"`
	Ports         []PortMap            `json:"ports"`
	Allow         []sandbox.Allow      `json:"allow"`
	Private       bool                 `json:"private"`
	EnvNames      []string             `json:"env_names"`
	// CredentialEnv maps an environment name to the credential resource
	// injected there (names and resource IDs only, never values).
	CredentialEnv map[string]string `json:"credential_env,omitempty"`
	// Links are a private runtime's explicit private local links to
	// eligible private services (amendment §3).
	Links []Link `json:"links,omitempty"`
}

// Link is one private local link from this runtime to a provider endpoint.
type Link struct {
	ResourceID    string `json:"resource_id"`
	Provider      string `json:"provider"`
	ProviderAlias string `json:"provider_alias"`
	Port          int    `json:"port"`
}

// Expect returns what verification compares against.
func (rt *Runtime) Expect() engine.Expect {
	x := engine.Expect{ImageID: rt.ImageID, Binds: rt.Binds, Volumes: rt.Volumes, Devices: rt.Devices, Networks: []string{rt.Network}, Ports: []string{}}
	if x.Devices == nil {
		x.Devices = []string{}
	}
	return x
}

type execState struct {
	op       *Op
	p        *contract.Proposal
	rev      int
	stepID   string
	digest   string
	images   map[string]string // artifact/build id → pulled reference
	imageIDs map[string]string
	grants   map[string]contract.Grant
	rt       *Runtime
	prior    *Runtime
	checks   map[string]contract.CheckResult
	// reinstall, when set, makes create_service attach the recorded
	// volumes through the existing-volume path (identity checked, never
	// created).
	reinstall *ReinstallRecord
}

var errApprovalInvalid = errors.New("the approval is no longer valid")

// execute applies an approved revision step by step with journalled intent.
func (m *Manager) execute(ctx context.Context, opID string) {
	op, err := m.Get(opID)
	if err != nil || op.State != Applying {
		return
	}
	raw, digest, _, err := m.Proposal(opID, op.ApprovedRevision)
	if err != nil || contract.Digest(raw) != digest {
		m.fail(opID, Failed, "approval_mismatch", "the stored approved revision does not match its digest")
		return
	}
	p, err := contract.DecodeProposal(raw)
	if err != nil {
		m.fail(opID, Failed, "proposal_invalid", err.Error())
		return
	}
	if d := p.Limits.DurationMaxSeconds; d != nil && *d > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(*d)*time.Second)
		defer cancel()
	}
	st := &execState{op: op, p: p, rev: op.ApprovedRevision, digest: digest, images: map[string]string{}, imageIDs: map[string]string{},
		grants: map[string]contract.Grant{}, checks: map[string]contract.CheckResult{}}
	if p.Phase == "build" {
		m.executeBuild(ctx, st)
		return
	}
	for _, g := range p.Grants {
		st.grants[g.ID] = g
	}
	st.prior = m.runtimeOf(op.AppID)
	if op.Request.SchemaVersion == contract.RequestV2 && (op.Action == "repair" || op.Action == "configure") {
		st.reinstall = m.reinstallRecord(op.AppID)
		if st.reinstall == nil {
			m.fail(opID, Blocked, "missing_runtime_record", "The installed runtime record changed after planning.")
			return
		}
	}
	if err := m.S.DB.Tx(func(tx *sqlite.Tx) error { return m.Reg.Activate(tx, opID, op.AppID) }); err != nil {
		m.fail(opID, Failed, "grant_activation", err.Error())
		return
	}
	if op.Action == "install" {
		_, _, _ = m.S.DB.Exec("UPDATE app SET state='installing', updated_at=? WHERE id=?", store.Now(), op.AppID)
	}
	ordered, _ := contract.Order(p.Steps)
	for _, s := range ordered {
		if err := m.runStep(ctx, st, s); err != nil {
			if errors.Is(err, errJournalUnavailable) {
				m.recordJournalFailure(st.op.ID, err)
				return
			}
			m.applyFailed(ctx, st, s.ID, err)
			return
		}
	}
	if err := m.setState(opID, []string{Applying}, Verifying, map[string]any{"current_step": "verifying"}); err != nil {
		return
	}
	m.verify(ctx, st)
}

// stillApproved rechecks approval, grants and policy before each effect.
func (m *Manager) stillApproved(st *execState) error {
	r, err := m.S.DB.QueryRow("SELECT state, approved_digest FROM operation WHERE id=?", st.op.ID)
	if err != nil {
		return err
	}
	if r.Str("approved_digest") != st.digest || (r.Str("state") != Applying && r.Str("state") != Verifying) {
		return errApprovalInvalid
	}
	gs, err := m.Reg.Grants("", st.op.ID, "provisional")
	if err != nil {
		return err
	}
	if len(gs) != len(st.p.Grants) {
		return fmt.Errorf("%w: a grant used by this plan was removed", errApprovalInvalid)
	}
	return m.policyRecheck(st.op, st.p)
}

func label(st *execState, stepID string) string {
	return fmt.Sprintf("%s=%s,%s=%s,%s=%s", engine.LabelApp, st.op.AppID, engine.LabelOperation, st.op.ID, engine.LabelStep, stepID)
}

func (m *Manager) runStep(ctx context.Context, st *execState, s contract.Step) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	previous, err := m.S.DB.QueryRow("SELECT state FROM operation_step WHERE operation_id=? AND revision=? AND step_id=?", st.op.ID, st.rev, s.ID)
	if err == nil {
		if previous.Str("state") == "done" {
			return m.replayDone(st, s)
		}
		return fmt.Errorf("%w: step %s already has an unresolved or failed receipt", errJournalUnavailable, s.ID)
	}
	if !errors.Is(err, sqlite.ErrNoRows) {
		return fmt.Errorf("%w: read step intent: %v", errJournalUnavailable, err)
	}
	if err := m.stillApproved(st); err != nil {
		return err
	}
	m.step(st.op.ID, s.ID)
	r, err := m.S.DB.QueryRow("SELECT COUNT(*) AS n FROM operation_step WHERE operation_id=? AND revision=?", st.op.ID, st.rev)
	if err != nil {
		return fmt.Errorf("%w: allocate step sequence: %v", errJournalUnavailable, err)
	}
	if _, _, err := m.S.DB.Exec(`INSERT INTO operation_step(operation_id,revision,step_id,seq,action,ownership_label,state,started_at)
VALUES(?,?,?,?,?,?,'intent',?)`, st.op.ID, st.rev, s.ID, r.Int("n"), s.Action, label(st, s.ID), store.Now()); err != nil {
		return fmt.Errorf("%w: write step intent: %v", errJournalUnavailable, err)
	}
	st.stepID = s.ID
	obs, out, exit, err := m.perform(ctx, st, s)
	if errors.Is(err, engine.ErrOwnershipJournal) {
		return fmt.Errorf("%w: %v", errJournalUnavailable, err)
	}
	if errors.Is(err, errJournalUnavailable) {
		return err
	}
	ob, marshalErr := json.Marshal(obs)
	if marshalErr != nil {
		return fmt.Errorf("%w: encode step observation: %v", errJournalUnavailable, marshalErr)
	}
	trunc := 0
	if len(out) > MaxStepOutput {
		out, trunc = out[:MaxStepOutput], 1
	}
	var ex any
	if exit != nil {
		ex = *exit
	}
	state, emsg := "done", ""
	if err != nil {
		state, emsg = "failed", redact.String(err.Error())
	}
	_, changed, journalErr := m.S.DB.Exec(`UPDATE operation_step SET state=?, observation_json=?, output=?, output_truncated=?, exit_status=?, error=?, finished_at=?
WHERE operation_id=? AND revision=? AND step_id=? AND state='intent'`, state, string(ob), redact.String(string(out)), trunc, ex, nullable(emsg), store.Now(), st.op.ID, st.rev, s.ID)
	if journalErr != nil {
		return fmt.Errorf("%w: write step result: %v", errJournalUnavailable, journalErr)
	}
	if changed != 1 {
		return fmt.Errorf("%w: step intent changed before its result was recorded", errJournalUnavailable)
	}
	return err
}

// replayDone restores in-memory state for a step completed before an
// interruption, from its recorded observation.
func (m *Manager) replayDone(st *execState, s contract.Step) error {
	r, err := m.S.DB.QueryRow("SELECT observation_json FROM operation_step WHERE operation_id=? AND revision=? AND step_id=?", st.op.ID, st.rev, s.ID)
	if err != nil {
		return err
	}
	var obs map[string]any
	_ = json.Unmarshal([]byte(r.Str("observation_json")), &obs)
	switch s.Action {
	case "pull_image":
		var x contract.PullImage
		_ = json.Unmarshal(s.Params, &x)
		st.images[x.ArtifactID], _ = obs["ref"].(string)
		st.imageIDs[x.ArtifactID], _ = obs["image_id"].(string)
	case "create_service":
		if rj, ok := obs["runtime"]; ok {
			b, _ := json.Marshal(rj)
			st.rt = &Runtime{}
			_ = json.Unmarshal(b, st.rt)
		}
	case "check_feature":
		if cj, ok := obs["result"]; ok {
			b, _ := json.Marshal(cj)
			var cr contract.CheckResult
			_ = json.Unmarshal(b, &cr)
			st.checks[cr.CheckID] = cr
		}
	}
	return nil
}

func (m *Manager) artifact(st *execState, id string) (contract.Artifact, bool) {
	for _, a := range st.p.ResolvedArtifacts {
		if a.ID == id {
			return a, true
		}
	}
	return contract.Artifact{}, false
}

func (m *Manager) perform(ctx context.Context, st *execState, s contract.Step) (map[string]any, []byte, *int, error) {
	v := contract.NewParams(s.Action)
	if err := contract.DecodeParams(s.Action, s.Params, v); err != nil {
		return nil, nil, nil, err
	}
	switch x := v.(type) {
	case *contract.PullImage:
		a, ok := m.artifact(st, x.ArtifactID)
		if !ok || a.Digest == nil {
			return nil, nil, nil, errors.New("artifact not declared")
		}
		if st.p.SchemaVersion == contract.ProposalV2 && a.Kind == "local_image" {
			digest, id := st.p.ArchiveDigest, st.p.ImageConfigDigest
			if st.reinstall != nil && st.reinstall.ArchiveDigest == digest && st.reinstall.configImageID() == id {
				observed, err := m.importBuilt(ctx, st.op.AppID, st.op.ID, digest, id, "linux/"+m.Arch)
				if err != nil || observed != st.reinstall.ImageID {
					return nil, nil, nil, errors.Join(err, errors.New("retained image identity differs from the runtime record"))
				}
				st.images[x.ArtifactID], st.imageIDs[x.ArtifactID] = observed, observed
				return map[string]any{"ref": observed, "image_id": observed}, nil, nil, nil
			}
			row, err := m.S.DB.QueryRow("SELECT observation_json FROM operation_step WHERE operation_id=? AND revision=? AND step_id='build' AND state='done'", st.op.ID, st.rev-1)
			if err != nil {
				return nil, nil, nil, errors.New("local image has no completed build receipt")
			}
			var receipt buildReceipt
			selected, err := m.E.ID(ctx)
			if err != nil || contract.DecodeJSON([]byte(row.Str("observation_json")), &receipt) != nil ||
				receipt.Schema != "atl.build/1" || receipt.App != st.op.AppID || receipt.Operation != st.op.ID ||
				receipt.Engine != selected || receipt.Image != id || receipt.Archive != digest || receipt.Platform != "linux/"+m.Arch {
				return nil, nil, nil, errors.New("local image does not match the approved build receipt")
			}
			observed, err := m.importBuilt(ctx, st.op.AppID, st.op.ID, digest, id, receipt.Platform)
			if err != nil || observed != receipt.EngineImage {
				return nil, nil, nil, errors.Join(err, errors.New("imported image identity differs from the successful build receipt"))
			}
			st.images[x.ArtifactID], st.imageIDs[x.ArtifactID] = observed, observed
			return map[string]any{"ref": observed, "image_id": observed, "size_bytes": receipt.Size}, nil, nil, nil
		}
		if lim := st.p.Limits.DownloadMaxBytes; lim != nil {
			// Re-resolve independently right before the pull.
			total, err := m.resolvedDownload(ctx, st.p)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("download ceiling cannot be enforced: %v", err)
			}
			if total > *lim {
				return nil, nil, nil, fmt.Errorf("the registry reports %d bytes to download, above the approved ceiling of %d bytes", total, *lim)
			}
		}
		ref := a.Source + "@" + *a.Digest
		id, size, err := m.acquireOperationImage(engine.WithAcquisitionOwner(ctx, st.op.AppID, st.op.ID, s.ID), st.op.ID, ref)
		if err != nil {
			return nil, nil, nil, err
		}
		if st.p.SchemaVersion == contract.ProposalV2 && id != st.p.ImageConfigDigest && id != *a.Digest {
			return nil, nil, nil, errors.New("observed image ID does not match the approved image configuration")
		}
		st.images[x.ArtifactID], st.imageIDs[x.ArtifactID] = ref, id
		return map[string]any{"ref": ref, "image_id": id, "size_bytes": size}, nil, nil, nil
	case *contract.CreateService:
		rt, err := m.createService(ctx, st, x)
		if err != nil {
			return nil, nil, nil, err
		}
		st.rt = rt
		return map[string]any{"runtime": rt}, nil, nil, nil
	case *contract.ServiceRef:
		if st.rt == nil || st.rt.ServiceID != x.ServiceID {
			return nil, nil, nil, errors.New("service not created by this operation")
		}
		switch s.Action {
		case "start_service":
			if err := m.startRuntime(ctx, st.rt, st.op); err != nil {
				return nil, nil, nil, err
			}
			return map[string]any{"started": st.rt.ContainerID}, nil, nil, nil
		case "stop_service":
			result, err := m.stopRecordedRuntime(ctx, st.op, st.rt)
			return map[string]any{"target": st.rt.ContainerID, "stop": result}, nil, nil, err
		default: // inspect_service
			cs, err := m.E.Inspect(ctx, st.rt.ContainerID)
			if err != nil || len(cs) != 1 {
				return nil, nil, nil, fmt.Errorf("inspection unavailable: %v", err)
			}
			bad := engine.Verify(cs[0], st.rt.Expect())
			obs := map[string]any{"state": cs[0].State, "image_id": cs[0].ImageID, "mismatches": bad}
			if len(bad) > 0 {
				return obs, nil, nil, fmt.Errorf("observed boundary differs from the approval: %s", strings.Join(bad, "; "))
			}
			return obs, nil, nil, nil
		}
	case *contract.RunArgv:
		if st.rt == nil || st.rt.ServiceID != x.ServiceID {
			return nil, nil, nil, errors.New("service not created by this operation")
		}
		cctx, cancel := context.WithTimeout(ctx, time.Duration(x.TimeoutSeconds)*time.Second)
		defer cancel()
		out, code, err := m.E.Exec(cctx, st.rt.ContainerID, x.Argv, nil)
		if err != nil {
			return nil, out, nil, err
		}
		if code != 0 {
			return map[string]any{"exit": code}, out, &code, fmt.Errorf("command exited with status %d", code)
		}
		return map[string]any{"exit": 0}, out, &code, nil
	case *contract.CheckFeature:
		if st.rt == nil || st.rt.ServiceID != x.ServiceID {
			return nil, nil, nil, errors.New("service not created by this operation")
		}
		ch, ok := findCheck(st.p.Checks, x.CheckID)
		if !ok {
			return nil, nil, nil, errors.New("check not declared")
		}
		cr, out := m.runCheck(ctx, st.rt, ch)
		st.checks[cr.CheckID] = cr
		return map[string]any{"result": cr}, []byte(out), nil, nil
	case *contract.RemoveRuntime:
		rt := st.prior
		if st.rt != nil && st.rt.ContainerID == x.RuntimeID {
			rt = st.rt
		}
		if rt == nil || rt.ContainerID != x.RuntimeID {
			return nil, nil, nil, errors.New("removal requires an exact recorded runtime")
		}
		if _, err := m.stopRecordedRuntime(ctx, st.op, rt); err != nil {
			return nil, nil, nil, err
		}
		return map[string]any{"removed": rt.ContainerID}, nil, nil, m.E.RemoveStopped(ctx, rt.ContainerID)
	case *contract.FetchSource, *contract.RunBuild:
		return nil, nil, nil, errors.New("source builds are not supported in this release")
	}
	return nil, nil, nil, fmt.Errorf("unsupported action %s", s.Action)
}

func findCheck(cs []contract.Check, id string) (contract.Check, bool) {
	for _, c := range cs {
		if c.ID == id {
			return c, true
		}
	}
	return contract.Check{}, false
}

// createService derives every binding from the registry and creates the
// single app container with the hardened spec.
func (m *Manager) createService(ctx context.Context, st *execState, x *contract.CreateService) (*Runtime, error) {
	app := st.op.AppID
	ref, ok := st.images[x.ImageID]
	if !ok {
		return nil, errors.New("image was not pulled by this operation")
	}
	rt := &Runtime{OperationID: st.op.ID, Revision: st.rev, ServiceID: x.ServiceID, ImageRef: ref, ImageID: st.imageIDs[x.ImageID],
		Network: sandbox.AppNetwork(app), ContainerName: fmt.Sprintf("atl_%s_%s_r%d_%s", app, x.ServiceID, st.rev, shortID(st.op.ID))}
	if st.prior != nil && st.prior.ContainerID != "" {
		if _, err := m.stopRecordedRuntime(ctx, st.op, st.prior); err != nil {
			return nil, fmt.Errorf("prior writer could not be stopped: %w", err)
		}
	}
	ids, err := m.E.ListContainers(ctx, map[string]string{engine.LabelOperation: st.op.ID, engine.LabelRole: "app"})
	if err != nil {
		return nil, fmt.Errorf("check for a competing attempt runtime: %w", err)
	}
	if len(ids) > 0 {
		return nil, errors.New("an existing attempt runtime requires reconciliation before replacement")
	}
	if err := m.SB.EnsureAppNetwork(ctx, app); err != nil {
		return nil, err
	}
	step := st.stepID
	if step == "" {
		step = "create_service"
	}
	lbl := map[string]string{engine.LabelManaged: "true", engine.LabelApp: app, engine.LabelOperation: st.op.ID, engine.LabelRole: "app",
		engine.LabelStep: step}
	grantFor := func(res, mode string) bool {
		for _, g := range st.p.Grants {
			if g.ResourceID == res && g.Subject == app && g.Scope == "runtime" && (g.Mode == mode || (g.Mode == "read_write" && mode == "read")) {
				return true
			}
		}
		return false
	}
	for _, mt := range x.Mounts {
		if !grantFor(mt.ResourceID, mt.Mode) {
			return nil, fmt.Errorf("mount of %s is not granted", mt.ResourceID)
		}
		ro := mt.Mode == "read"
		if strings.HasPrefix(mt.ResourceID, contract.NewVolumePrefix) {
			name := "atl_" + app + "_" + strings.TrimPrefix(mt.ResourceID, contract.NewVolumePrefix)
			if st.reinstall != nil {
				// Existing-volume path: attach only the recorded generation.
				var want *engine.VolumeMount
				for i := range st.reinstall.Volumes {
					if st.reinstall.Volumes[i].Name == name {
						want = &st.reinstall.Volumes[i]
					}
				}
				obs, err := m.E.InspectVolume(ctx, name)
				switch {
				case want == nil:
					return nil, fmt.Errorf("volume %s is not in the reinstall record", name)
				case errors.Is(err, engine.ErrNotFound):
					return nil, fmt.Errorf("data volume %s is missing; an empty replacement is never created", name)
				case err != nil:
					return nil, err
				case want.Identity == "" || obs.Identity() != want.Identity || obs.Labels[engine.LabelApp] != app:
					return nil, fmt.Errorf("data volume %s is not the recorded generation; refused", name)
				}
				rt.Volumes = append(rt.Volumes, engine.VolumeMount{Name: name, Target: mt.Target, ReadOnly: ro, Identity: want.Identity})
				continue
			}
			obs, err := m.ensureAttemptVolume(ctx, st, name)
			if err != nil {
				return nil, err
			}
			rt.Volumes = append(rt.Volumes, engine.VolumeMount{Name: name, Target: mt.Target, ReadOnly: ro, Identity: obs.Identity()})
			continue
		}
		res, err := m.Reg.Get(mt.ResourceID)
		if err != nil {
			return nil, err
		}
		switch res.Kind {
		case "folder", "model":
			if res.Kind == "model" {
				if real, err := filepath.EvalSymlinks(res.Location); err != nil || real != res.Location {
					return nil, fmt.Errorf("model file %s is missing or reached through a symbolic link", res.Label)
				}
			}
			if res.Kind == "folder" {
				real, err := m.Reg.CanonicalDir(res.Location)
				if err != nil {
					return nil, fmt.Errorf("folder %s rejected at execution: %v", res.Label, err)
				}
				if real != res.Location {
					return nil, fmt.Errorf("folder %s now resolves to a different location; re-register it", res.Label)
				}
			}
			rt.Binds = append(rt.Binds, engine.Bind{Source: res.Location, Target: mt.Target, ReadOnly: ro || res.Kind == "model"})
		case "volume":
			if res.Owner != app {
				return nil, errors.New("another app's private state cannot be mounted")
			}
			rt.Volumes = append(rt.Volumes, engine.VolumeMount{Name: res.Location, Target: mt.Target, ReadOnly: ro})
		default:
			return nil, fmt.Errorf("a %s resource cannot be mounted", res.Kind)
		}
	}
	runtimeGrant := func(gid string) error {
		if g, ok := st.grants[gid]; !ok || g.Scope != "runtime" || g.Subject != app {
			return fmt.Errorf("grant %s is not a runtime-scoped grant to the app", gid)
		}
		return nil
	}
	var devices []engine.Device
	for _, gid := range x.DeviceGrantIDs {
		if err := runtimeGrant(gid); err != nil {
			return nil, err
		}
		res, err := m.Reg.Get(st.grants[gid].ResourceID)
		if err != nil || res.Kind != "device" {
			return nil, errors.New("device grant does not resolve to a device")
		}
		devices = append(devices, engine.Device{Path: res.Location, GroupGID: res.GID()})
		rt.Devices = append(rt.Devices, res.Location)
	}
	a, _ := m.S.DB.QueryRow("SELECT private FROM app WHERE id=?", app)
	rt.Private = a.Int("private") == 1
	for _, b := range rt.Binds {
		for _, r := range m.privateFolders() {
			if resources.Overlaps(b.Source, r) {
				rt.Private = true
			}
		}
	}
	for _, g := range st.p.Grants {
		if res, err := m.Reg.Get(g.ResourceID); err == nil && res.Sensitivity == "private" && g.Subject == app {
			rt.Private = true
		}
	}
	for _, gid := range x.NetworkGrantIDs {
		if err := runtimeGrant(gid); err != nil {
			return nil, err
		}
		g := st.grants[gid]
		res, err := m.Reg.Get(g.ResourceID)
		if err != nil {
			return nil, err
		}
		switch res.Kind {
		case "destination":
			rt.Allow = append(rt.Allow, sandbox.Allow{Dest: *g.Destination})
		case "endpoint":
			if res.ID == resources.SharedSearch {
				if rt.Private {
					return nil, errors.New("private applications cannot access shared public search")
				}
				rt.Links = append(rt.Links, Link{ResourceID: res.ID, Provider: installer.SearchSubject, ProviderAlias: "atl-search", Port: 8080})
				continue
			}
			owner, _ := res.Detail["app_id"].(string)
			if rt.Private {
				// A private consumer reaches only an eligible private
				// service, over a fixed-target link, never through egress.
				if res.Sensitivity != "private" {
					return nil, fmt.Errorf("%s is not a verified private service; private apps link only to private endpoints", res.Label)
				}
				host, port := splitHostPort(res.Location)
				rt.Links = append(rt.Links, Link{ResourceID: res.ID, Provider: owner, ProviderAlias: host, Port: port})
				continue
			}
			rt.Allow = append(rt.Allow, sandbox.Allow{Dest: res.Location, Internal: true, Network: sandbox.AppNetwork(owner)})
		}
	}
	env := map[string]string{}
	for _, ev := range x.Env {
		if ev.Value != nil {
			env[ev.Name] = *ev.Value
		} else {
			if err := runtimeGrant(*ev.CredentialRef); err != nil {
				return nil, err
			}
			g := st.grants[*ev.CredentialRef]
			res, err := m.Reg.Get(g.ResourceID)
			if err != nil || res.Kind != "credential" {
				return nil, errors.New("credential reference does not match a credential grant")
			}
			val, ok, err := m.Secrets.Get(res.Location)
			if err != nil || !ok {
				return nil, errors.New("the granted credential is not stored")
			}
			env[ev.Name] = val
			if rt.CredentialEnv == nil {
				rt.CredentialEnv = map[string]string{}
			}
			rt.CredentialEnv[ev.Name] = res.ID
		}
		rt.EnvNames = append(rt.EnvNames, ev.Name)
	}
	if len(rt.Allow) > 0 {
		for k, v := range sandbox.ProxyEnv() {
			env[k] = v
		}
	}
	if rt.Private && len(rt.Allow) > 0 {
		return nil, errors.New("a private runtime cannot have internet egress")
	}
	if rt.Private {
		if err := m.privateEngine(); err != nil {
			return nil, err
		}
	}
	for _, pt := range x.Ports {
		pm := PortMap{Name: pt.Name, ContainerPort: pt.ContainerPort}
		for _, g := range st.p.Grants {
			if g.ResourceID == resources.Loopback && g.Subject == app && g.Scope == "runtime" && g.Destination != nil && *g.Destination == pt.Name {
				if rt.Private {
					return nil, errors.New("private workloads cannot be published on the host")
				}
				hp, err := m.hostPort(app, pt.Name)
				if err != nil {
					return nil, err
				}
				pm.HostPort = hp
			}
		}
		rt.Ports = append(rt.Ports, pm)
	}
	spec := &engine.Spec{Name: rt.ContainerName, Image: ref, Argv: x.Argv, Env: env, Network: rt.Network, Aliases: []string{x.ServiceID, resources.UniqueAlias(app, x.ServiceID)},
		Binds: rt.Binds, Volumes: rt.Volumes, Devices: devices, Labels: lbl}
	if x.Limits.MemoryMaxBytes != nil {
		spec.MemoryBytes = *x.Limits.MemoryMaxBytes
	} else if st.p.Limits.MemoryMaxBytes != nil {
		spec.MemoryBytes = *st.p.Limits.MemoryMaxBytes
	}
	if x.Limits.CPUMaxMillis != nil {
		spec.CPUMillis = *x.Limits.CPUMaxMillis
	} else if st.p.Limits.CPUMaxMillis != nil {
		spec.CPUMillis = *st.p.Limits.CPUMaxMillis
	}
	if x.Limits.PidsMax != nil {
		spec.PidsLimit = *x.Limits.PidsMax
	}
	if err := m.requireDeclaredImageVolumes(ctx, spec); err != nil {
		return nil, err
	}
	m.resMu.Lock()
	defer m.resMu.Unlock()
	if err := m.checkWriterConflicts(ctx, app, rt); err != nil {
		return nil, err
	}
	if err := m.recordWriteExposure(st.op, st.prior, rt); err != nil {
		return nil, err
	}
	if m.E.Ownership != nil {
		intent, err := json.Marshal(map[string]any{"runtime": rt})
		if err != nil {
			return nil, fmt.Errorf("%w: encode approved runtime intent: %v", errJournalUnavailable, err)
		}
		_, written, err := m.S.DB.Exec(`UPDATE operation_step SET observation_json=?
WHERE operation_id=? AND revision=? AND step_id=? AND state='intent'`, string(intent), st.op.ID, st.rev, st.stepID)
		if err != nil || written != 1 {
			return nil, fmt.Errorf("%w: record approved runtime intent: %v", errJournalUnavailable, err)
		}
	}
	id, err := m.E.Create(ctx, spec, filepath.Join(m.Paths.Run, "env-"+app))
	if err != nil {
		return nil, err
	}
	rt.ContainerID = id
	return rt, nil
}

func (m *Manager) privateFolders() []string {
	fs, _ := m.Reg.List("folder")
	var out []string
	for _, f := range fs {
		if f.Sensitivity == "private" {
			out = append(out, f.Location)
		}
	}
	return out
}

// startRuntime configures egress and publication, then starts the container.
func (m *Manager) startRuntime(ctx context.Context, rt *Runtime, op *Op) error {
	app := op.AppID
	if err := m.requireSafeRuntimeStart(app, rt.ContainerID); err != nil {
		return err
	}
	if err := m.verifyStartMounts(ctx, app, rt); err != nil {
		return err
	}
	if rt.Private {
		for _, p := range rt.Ports {
			if p.HostPort > 0 {
				return errors.New("a private runtime has a host publication; it is refused")
			}
		}
		if len(rt.Allow) > 0 {
			return errors.New("a private runtime has egress; it is refused")
		}
		if err := m.privateEngine(); err != nil {
			return err
		}
	}
	if err := m.SB.EnsureEgress(ctx, app, op.ID, rt.Allow); err != nil {
		return err
	}
	if err := m.SB.RemoveAuxiliaryRole(ctx, app, "link"); err != nil {
		return err
	}
	if err := m.SB.RemoveAuxiliaryRole(ctx, app, sandbox.SearchLinkRole); err != nil {
		return err
	}
	for _, l := range rt.Links {
		if l.ResourceID == resources.SharedSearch {
			if rt.Private || m.SharedSearchReady == nil {
				return errors.New("shared search is unavailable for this runtime")
			}
			if err := m.SharedSearchReady(ctx); err != nil {
				return err
			}
			if err := m.SB.EnsureLinkRole(ctx, sandbox.SearchLinkRole, app, resources.UniqueAlias(app, rt.ServiceID),
				installer.SearchSubject, l.ProviderAlias, installer.SearchContainer(), l.Port, op.ID); err != nil {
				return err
			}
			continue
		}
		// The provider's eligibility and declared endpoint are rechecked at
		// every start.
		if err := m.linkEligible(ctx, l); err != nil {
			return fmt.Errorf("private link to %s refused: %v", l.ProviderAlias, err)
		}
		prt := m.runtimeOf(l.Provider)
		if prt == nil || prt.ContainerName == "" {
			return fmt.Errorf("private link to %s refused: the provider's runtime is not recorded", l.ProviderAlias)
		}
		if err := m.SB.EnsureLink(ctx, app, resources.UniqueAlias(app, rt.ServiceID), l.Provider, l.ProviderAlias, prt.ContainerName, l.Port, op.ID); err != nil {
			return err
		}
	}
	m.resMu.Lock()
	err := m.checkWriterConflicts(ctx, app, rt)
	if err == nil {
		err = m.E.Start(ctx, rt.ContainerID)
	}
	m.resMu.Unlock()
	if err != nil {
		return err
	}
	for _, p := range rt.Ports {
		if p.HostPort > 0 {
			if err := m.SB.EnsurePublish(ctx, app, op.ID, p.Name, rt.ServiceID, p.ContainerPort, p.HostPort); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *Manager) requireDeclaredImageVolumes(ctx context.Context, spec *engine.Spec) error {
	volumes, err := m.E.ImageVolumes(ctx, spec.Image)
	if err != nil {
		return fmt.Errorf("observe image volume declarations: %w", err)
	}
	declared := make(map[string]bool, len(spec.Binds)+len(spec.Volumes))
	for _, bind := range spec.Binds {
		declared[bind.Target] = true
	}
	for _, volume := range spec.Volumes {
		declared[volume.Target] = true
	}
	for _, path := range volumes {
		if !declared[path] {
			return fmt.Errorf("image declares an unapproved mount at %s; review the plan before retrying", path)
		}
	}
	return nil
}

func (m *Manager) verifyStartMounts(ctx context.Context, appID string, rt *Runtime) error {
	c, err := m.E.ContainerState(ctx, rt.ContainerID)
	if err != nil {
		return fmt.Errorf("observe runtime before starting: %w", err)
	}
	if !matchesRuntime(c, appID, rt) {
		return errf(409, "ownership_unverified", false, "runtime identity changed before start")
	}
	if bad := engine.VerifyMounts(*c, rt.Binds, rt.Volumes); len(bad) != 0 {
		return fmt.Errorf("cannot start runtime: %s", strings.Join(bad, "; "))
	}
	return nil
}

// hostPort returns the persistent loopback port for an app's port name.
func (m *Manager) hostPort(app, name string) (int, error) {
	key := "port:" + app + ":" + name
	if v, _, _ := m.S.GetSetting(key); v != "" {
		return strconv.Atoi(v)
	}
	used := map[string]bool{}
	rows, _ := m.S.DB.Query("SELECT value FROM settings WHERE key LIKE 'port:%'")
	for _, r := range rows {
		used[r.Str("value")] = true
	}
	for p := m.PortBase; p < m.PortBase+2000; p++ {
		if !used[strconv.Itoa(p)] {
			if err := m.S.SetSetting(key, strconv.Itoa(p), 0); err != nil {
				return 0, err
			}
			return p, nil
		}
	}
	return 0, errors.New("no free loopback port")
}

// runCheck performs one functional check against the runtime.
func (m *Manager) runCheck(ctx context.Context, rt *Runtime, ch contract.Check) (contract.CheckResult, string) {
	cr := contract.CheckResult{CheckID: ch.ID, Mandatory: ch.Mandatory, Expected: ch.Expected, At: store.Now()}
	set := func(outcome, observed string) {
		cr.Outcome = outcome
		o := redact.String(observed)
		if len(o) > 2000 {
			o = o[:2000] + "…"
		}
		cr.Observed = &o
		cr.At = store.Now()
	}
	switch ch.Kind {
	case "interactive":
		cr.Outcome = "untested"
		return cr, "awaiting owner observation"
	case "http":
		h := ch.HTTP
		port := 0
		for _, p := range rt.Ports {
			if p.Name == h.PortName {
				port = p.ContainerPort
			}
		}
		if port == 0 {
			set("blocked", "port "+h.PortName+" is not declared")
			return cr, ""
		}
		url := fmt.Sprintf("http://%s:%d%s", rt.ServiceID, port, h.Path)
		// A listening port establishes readiness only.
		deadline := time.Now().Add(3 * time.Minute)
		for {
			_, err := m.SB.HTTPCall(ctx, strings.TrimPrefix(rt.Network, "atl_app_"), "GET", url, "", "", 10*time.Second)
			if err == nil || time.Now().After(deadline) || ctx.Err() != nil {
				break
			}
			if observed, err := m.E.ContainerState(ctx, rt.ContainerID); err == nil &&
				!observed.Running && (observed.State == "exited" || observed.State == "dead") {
				set("fail", fmt.Sprintf("application exited before HTTP readiness (exit %d)", observed.ExitCode))
				return cr, ""
			}
			time.Sleep(3 * time.Second)
		}
		ct, body := "", ""
		if h.ContentType != nil {
			ct = *h.ContentType
		}
		if h.Body != nil {
			body = *h.Body
		}
		res, err := m.SB.HTTPCall(ctx, strings.TrimPrefix(rt.Network, "atl_app_"), h.Method, url, ct, body, 120*time.Second)
		if err != nil {
			set("fail", "request failed: "+err.Error())
			return cr, ""
		}
		obs := fmt.Sprintf("HTTP %d; body: %s", res.Status, res.Body)
		if res.Status == h.ExpectStatus && (h.ExpectBodyContains == nil || strings.Contains(res.Body, *h.ExpectBodyContains)) {
			set("pass", obs)
		} else {
			set("fail", obs)
		}
		return cr, res.Body
	case "cli":
		c := ch.CLI
		cctx, cancel := context.WithTimeout(ctx, time.Duration(c.TimeoutSeconds)*time.Second)
		defer cancel()
		out, code, err := m.E.Exec(cctx, rt.ContainerID, c.Argv, nil)
		if err != nil {
			set("fail", "could not run: "+err.Error())
			return cr, string(out)
		}
		obs := fmt.Sprintf("exit %d; output: %s", code, string(out))
		if code == c.ExpectExit && (c.ExpectOutputContains == nil || strings.Contains(string(out), *c.ExpectOutputContains)) {
			set("pass", obs)
		} else {
			set("fail", obs)
		}
		return cr, string(out)
	}
	set("blocked", "unsupported check kind")
	return cr, ""
}

func (m *Manager) runtimeOf(app string) *Runtime {
	r, err := m.S.DB.QueryRow("SELECT runtime_json FROM app WHERE id=?", app)
	if err != nil || r.Str("runtime_json") == "" {
		return nil
	}
	var rt Runtime
	if json.Unmarshal([]byte(r.Str("runtime_json")), &rt) != nil {
		return nil
	}
	return &rt
}

// applyFailed handles a failed step: the partial installation and report
// are preserved, provisional access is removed, and an update is rolled
// back to the recorded prior runtime when data compatibility is known.
func (m *Manager) applyFailed(ctx context.Context, st *execState, stepID string, err error) {
	if errors.Is(err, context.Canceled) && m.ctx.Err() != nil {
		return // supervisor shutdown: reconciled as interrupted on restart
	}
	if errors.Is(err, errApprovalInvalid) {
		if op, _ := m.Get(st.op.ID); op != nil && op.CurrentStep == "paused_for_revision" {
			m.pauseForRevision(st.op.ID)
			return
		}
	}
	if errors.Is(err, context.Canceled) {
		return // owner cancellation reconciles
	}
	code := "step_failed"
	if errors.Is(err, context.DeadlineExceeded) {
		code = "duration_exceeded"
	}
	cctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	note := ""
	if errors.Is(err, engine.ErrStopIncomplete) || errors.Is(err, engine.ErrStopUnknown) {
		code = stopErrorCode(err)
		note = "The target was preserved after the incomplete stop. No prior runtime was automatically restarted."
	} else {
		var journalErr error
		note, journalErr = m.preserveFailedUpdate(cctx, st)
		if journalErr != nil {
			m.recordJournalFailure(st.op.ID, journalErr)
			return
		}
	}
	m.fail(st.op.ID, Failed, code, fmt.Sprintf("step %s failed: %v. %s", stepID, err, note))
}

// pauseForRevision returns an operation whose approval was invalidated by
// an owner message to research for a revised plan.
func (m *Manager) pauseForRevision(opID string) {
	_ = m.S.DB.Tx(func(tx *sqlite.Tx) error {
		if err := m.Reg.RevokeOperation(tx, opID); err != nil {
			return err
		}
		return setStateTx(tx, opID, Researching, map[string]any{"current_step": "revising"})
	})
	m.addMessage(opID, "system", "Execution paused before the next effect because the owner changed the approved terms. A revised plan is required.")
	m.spawn(opID, func(ctx context.Context) { m.research(ctx, opID) })
}

// preserveFailedUpdate stops an exact recorded candidate, keeps it for
// inspection, and leaves any prior runtime alone.
func (m *Manager) preserveFailedUpdate(ctx context.Context, st *execState) (string, error) {
	note := ""
	candidateStopped := true
	if st.rt != nil && st.rt.ContainerID != "" {
		_, err := m.stopRecordedRuntime(ctx, st.op, st.rt)
		switch {
		case errors.Is(err, errJournalUnavailable):
			return "", err
		case errors.Is(err, engine.ErrNotFound):
			note = "The candidate was observed absent."
		case err != nil:
			candidateStopped = false
			note = "Candidate stop could not be verified: " + err.Error() + ". Its runtime and data were preserved."
		default:
			note = "The candidate was observed stopped and kept for inspection."
		}
	}
	if st.prior != nil && st.op.Action != "install" {
		if candidateStopped {
			prior, err := m.E.ContainerState(ctx, st.prior.ContainerID)
			if err == nil && matchesRuntime(prior, st.op.AppID, st.prior) && !prior.Running && prior.State == "exited" {
				if _, _, err := m.S.DB.Exec("UPDATE app SET state='stopped', updated_at=? WHERE id=?", store.Now(), st.op.AppID); err != nil {
					return "", fmt.Errorf("%w: record observed stopped app: %v", errJournalUnavailable, err)
				}
			}
		}
		note += " The prior runtime was NOT restarted automatically."
	}
	return strings.TrimSpace(note), nil
}

func shortID(id string) string {
	id = strings.TrimPrefix(id, "op_")
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
