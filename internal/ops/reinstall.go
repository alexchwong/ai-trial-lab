package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// ReinstallRecord is everything needed to recreate an app exactly: the last
// verified image reference and digest, the approved service definition, the
// app-owned volumes with their observed identities and the runtime grant
// requirements. It is promoted only after a successful verification.
type ReinstallRecord struct {
	AppID             string                 `json:"app_id"`
	Name              string                 `json:"name"`
	ImageRef          string                 `json:"image_ref"` // repo@sha256:…
	ImageID           string                 `json:"image_id"`
	ArchiveDigest     string                 `json:"archive_digest,omitempty"`
	ObservedVersion   *string                `json:"observed_version"`
	Service           contract.CreateService `json:"service"`
	Grants            []contract.Grant       `json:"grants"`
	Limits            contract.Limits        `json:"limits"`
	Volumes           []engine.VolumeMount   `json:"volumes"`
	Private           bool                   `json:"private"`
	Manifest          json.RawMessage        `json:"manifest"`
	VerifiedOperation string                 `json:"verified_operation"`
}

func (r *ReinstallRecord) configImageID() string {
	var manifest contract.Manifest
	if json.Unmarshal(r.Manifest, &manifest) == nil && manifest.ImageConfigDigest != "" {
		return manifest.ImageConfigDigest
	}
	return r.ImageID
}

func (m *Manager) reinstallRecord(appID string) *ReinstallRecord {
	r, err := m.S.DB.QueryRow("SELECT body FROM reinstall_record WHERE app_id=? AND state='current'", appID)
	if err != nil {
		return nil
	}
	b, _ := r["body"].([]byte)
	var rec ReinstallRecord
	if json.Unmarshal(b, &rec) != nil {
		return nil
	}
	return &rec
}

// ReinstallRecordOf returns the app's current reinstall record (UI and tests).
func (m *Manager) ReinstallRecordOf(appID string) *ReinstallRecord { return m.reinstallRecord(appID) }

// putRecordTx promotes a reinstall record inside the commit transaction.
func putRecordTx(tx *sqlite.Tx, rec *ReinstallRecord) error {
	b, _ := json.Marshal(rec)
	now := store.Now()
	_, _, err := tx.Exec(`INSERT INTO reinstall_record(app_id,body,sha256,verified_operation,state,created_at,updated_at) VALUES(?,?,?,?, 'current',?,?)
ON CONFLICT(app_id) DO UPDATE SET body=excluded.body, sha256=excluded.sha256, verified_operation=excluded.verified_operation, state='current', updated_at=excluded.updated_at`,
		rec.AppID, b, contract.Digest(b), rec.VerifiedOperation, now, now)
	return err
}

// recordFromExecution builds the record for a verified install or update.
func recordFromExecution(st *execState, man *contract.Manifest, name string) *ReinstallRecord {
	rec := &ReinstallRecord{AppID: st.op.AppID, Name: name, ImageRef: st.rt.ImageRef, ImageID: st.rt.ImageID, ObservedVersion: man.ObservedVersion,
		Limits: st.p.Limits, Volumes: st.rt.Volumes, Private: st.rt.Private, VerifiedOperation: st.op.ID}
	rec.ArchiveDigest = man.ArchiveDigest
	for _, s := range st.p.Steps {
		if s.Action == "create_service" {
			var cs contract.CreateService
			if json.Unmarshal(s.Params, &cs) == nil && cs.ServiceID == st.rt.ServiceID {
				rec.Service = cs
			}
		}
	}
	for _, g := range st.p.Grants {
		if g.Scope == "runtime" && g.Subject == st.op.AppID {
			rec.Grants = append(rec.Grants, g)
		}
	}
	rec.Manifest, _ = contract.Encode(man)
	return rec
}

// captureLegacyRecord records a reinstall record for an app installed before
// the amendment, at the moment it is uninstalled keeping data: the volumes'
// identities are observed on the verified runtime they are attached to.
func (m *Manager) captureLegacyRecord(ctx context.Context, appID string) {
	if m.reinstallRecord(appID) != nil {
		return
	}
	rt := m.runtimeOf(appID)
	a, err := m.S.DB.QueryRow("SELECT name, manifest_json, manifest_operation, observed_version FROM app WHERE id=?", appID)
	if rt == nil || err != nil || a.Str("manifest_operation") == "" || !strings.Contains(rt.ImageRef, "@sha256:") {
		return
	}
	raw, _, _, err := m.Proposal(a.Str("manifest_operation"), m.approvedRevision(a.Str("manifest_operation")))
	if err != nil {
		return
	}
	p, err := contract.DecodeProposal(raw)
	if err != nil {
		return
	}
	c, err := m.E.ContainerState(ctx, rt.ContainerID)
	if err != nil {
		return
	}
	attached := map[string]bool{}
	for _, mt := range c.Mounts {
		if mt.Type == "volume" {
			attached[mt.Name] = true
		}
	}
	vols := append([]engine.VolumeMount{}, rt.Volumes...)
	for i, v := range vols {
		if v.Identity != "" {
			continue
		}
		obs, err := m.E.InspectVolume(ctx, v.Name)
		if err != nil || !attached[v.Name] || obs.Labels[engine.LabelApp] != appID {
			return // ownership cannot be proven: no record
		}
		vols[i].Identity = obs.Identity()
	}
	rt.Volumes = vols
	man, _ := contract.DecodeManifest([]byte(a.Str("manifest_json")))
	st := &execState{op: &Op{ID: a.Str("manifest_operation"), AppID: appID}, p: p, rt: rt}
	if man == nil {
		return
	}
	rec := recordFromExecution(st, man, a.Str("name"))
	_ = m.S.DB.Tx(func(tx *sqlite.Tx) error { return putRecordTx(tx, rec) })
}

func (m *Manager) approvedRevision(opID string) int {
	r, err := m.S.DB.QueryRow("SELECT approved_revision FROM operation WHERE id=?", opID)
	if err != nil {
		return 0
	}
	return int(r.Int("approved_revision"))
}

// ReinstallPlan is what the owner reviews before reinstalling.
type ReinstallPlan struct {
	AppID            string           `json:"app_id"`
	Name             string           `json:"name"`
	Version          *string          `json:"version"`
	ImageRef         string           `json:"image_ref"`
	ImageID          string           `json:"image_id"`
	DownloadRequired bool             `json:"download_required"`
	RestoreArchive   bool             `json:"restore_archive"`
	ArchiveBytes     int64            `json:"archive_bytes,omitempty"`
	ArchiveDigest    string           `json:"archive_digest,omitempty"`
	Volumes          []map[string]any `json:"volumes"`
	Grants           []map[string]any `json:"grants"`
	Private          bool             `json:"private"`
	Blocked          []string         `json:"blocked"`
}

// Digest binds a reinstall confirmation to the reviewed plan.
func (p *ReinstallPlan) Digest() string {
	b, _ := json.Marshal(p)
	return contract.Digest(b)
}

// planReinstall rechecks the record against present policy, eligibility,
// resources and owner permissions. A missing digest, data volume or grant
// yields a blocked result naming what to do; nothing is substituted.
func (m *Manager) planReinstall(ctx context.Context, appID string) (*ReinstallPlan, error) {
	a, err := m.S.DB.QueryRow("SELECT state, management_kind, name FROM app WHERE id=?", appID)
	if err != nil {
		return nil, errf(404, "not_found", false, "app not found")
	}
	if a.Str("state") != AppRetained {
		return nil, errf(409, "state_conflict", false, "only an uninstalled app with retained data can be reinstalled (the app is %s)", a.Str("state"))
	}
	rec := m.reinstallRecord(appID)
	if rec == nil {
		return nil, errf(409, "reinstall_blocked", false, "no verified reinstall record exists for this app; inspect it instead")
	}
	p := &ReinstallPlan{AppID: appID, Name: a.Str("name"), Version: rec.ObservedVersion, ImageRef: rec.ImageRef, ImageID: rec.ImageID, Private: rec.Private,
		Volumes: []map[string]any{}, Grants: []map[string]any{}, Blocked: []string{}}
	if rec.ArchiveDigest != "" && rec.ImageRef == rec.ImageID {
		f, err := os.Open(m.builtImagePath(rec.ArchiveDigest))
		if err != nil {
			p.Blocked = append(p.Blocked, "the retained source-built image archive is unavailable")
		} else {
			fi, statErr := f.Stat()
			identity, inspectErr := engine.ImageArchive(f, "linux/"+m.Arch)
			closeErr := f.Close()
			if errors.Join(statErr, inspectErr, closeErr) != nil || "sha256:"+identity.SHA256 != rec.ArchiveDigest || identity.ConfigID != rec.configImageID() || (rec.ImageID != identity.ConfigID && rec.ImageID != identity.ManifestID) {
				p.Blocked = append(p.Blocked, "the retained source-built image archive no longer matches its receipt")
			} else {
				p.ArchiveDigest, p.ArchiveBytes = rec.ArchiveDigest, fi.Size()
			}
		}
		if id, _, err := m.E.ImageInfo(ctx, rec.ImageID); errors.Is(err, engine.ErrNotFound) {
			p.RestoreArchive = true
		} else if err != nil || id != rec.ImageID {
			p.Blocked = append(p.Blocked, "the source-built image could not be verified on the selected engine")
		}
	} else if !strings.Contains(rec.ImageRef, "@sha256:") || rec.ImageID == "" {
		p.Blocked = append(p.Blocked, "the recorded image has no pinned digest; install the app again through a reviewed plan")
	} else if id, _, err := m.E.ImageInfo(ctx, rec.ImageRef); err != nil {
		if !errors.Is(err, engine.ErrNotFound) {
			return nil, errf(503, "engine_unavailable", true, "the engine could not be inspected: %v", err)
		}
		p.DownloadRequired = true
	} else if id != rec.ImageID {
		p.Blocked = append(p.Blocked, "the local image for "+rec.ImageRef+" differs from the verified one")
	}
	for _, v := range rec.Volumes {
		entry := map[string]any{"name": v.Name, "target": v.Target, "identity": v.Identity}
		obs, err := m.E.InspectVolume(ctx, v.Name)
		switch {
		case errors.Is(err, engine.ErrNotFound):
			entry["status"] = "missing"
			p.Blocked = append(p.Blocked, "data volume "+v.Name+" is missing; ATL will not create an empty replacement. Restore it from a backup or install afresh.")
		case err != nil:
			return nil, errf(503, "engine_unavailable", true, "volume %s could not be inspected: %v", v.Name, err)
		case v.Identity == "" || obs.Identity() != v.Identity || obs.Labels[engine.LabelApp] != appID:
			entry["status"] = "mismatch"
			p.Blocked = append(p.Blocked, "data volume "+v.Name+" is not the recorded generation; it is preserved and not attached")
		default:
			entry["status"] = "matches"
		}
		p.Volumes = append(p.Volumes, entry)
	}
	var gs []contract.Grant
	for _, g := range rec.Grants {
		entry := map[string]any{"resource_id": g.ResourceID, "mode": g.Mode, "destination": g.Destination}
		if strings.HasPrefix(g.ResourceID, contract.NewVolumePrefix) {
			entry["status"] = "app-owned volume"
		} else if res, err := m.Reg.Get(g.ResourceID); err != nil {
			entry["status"] = "missing"
			p.Blocked = append(p.Blocked, "granted resource "+g.ResourceID+" no longer exists; register it again or install afresh")
		} else {
			entry["label"], entry["status"] = res.Label, "available"
			if res.Kind == "credential" {
				if _, ok, _ := m.Secrets.Get(res.Location); !ok {
					p.Blocked = append(p.Blocked, "the credential for "+res.Label+" is not stored")
				}
			}
		}
		p.Grants = append(p.Grants, entry)
		gs = append(gs, g)
	}
	if err := m.Reg.CheckPrivacy(gs, rec.Private); err != nil {
		p.Blocked = append(p.Blocked, "present policy refuses the recorded grants: "+err.Error())
	}
	if rec.Private {
		if err := m.privateEngine(); err != nil {
			p.Blocked = append(p.Blocked, err.Error())
		}
	}
	return p, nil
}

// runReinstall recreates the app under the same ID from the exact record,
// attaches the original data and verifies launch before marking installed.
// A failed attempt removes only the runtime objects it created.
func (m *Manager) runReinstall(ctx context.Context, op *Op) {
	rec := m.reinstallRecord(op.AppID)
	plan, err := m.planReinstall(ctx, op.AppID)
	if err != nil || rec == nil {
		m.fail(op.ID, Failed, "reinstall_blocked", fmt.Sprint(err))
		return
	}
	if len(plan.Blocked) > 0 {
		m.fail(op.ID, Blocked, "reinstall_blocked", strings.Join(plan.Blocked, "; "))
		return
	}
	netExisted, err := m.E.NetworkPresent(ctx, sandbox.AppNetwork(op.AppID))
	if err != nil {
		m.fail(op.ID, Failed, "reinstall_blocked", "could not inspect the app network: "+err.Error())
		return
	}
	if err := m.S.SetSetting("reinstall_net:"+op.ID, fmt.Sprint(netExisted), -1); err != nil {
		m.recordJournalFailure(op.ID, err)
		return
	}
	if _, _, err := m.S.DB.Exec("UPDATE app SET state='installing', updated_at=? WHERE id=?", store.Now(), op.AppID); err != nil {
		m.recordJournalFailure(op.ID, err)
		return
	}
	fail := func(code string, err error) {
		cleanupErr := m.reinstallRollback(context.Background(), op)
		if errors.Is(cleanupErr, errJournalUnavailable) {
			m.recordJournalFailure(op.ID, cleanupErr)
			return
		}
		if cleanupErr != nil {
			m.fail(op.ID, Failed, "cleanup_incomplete", err.Error()+"; some runtime effects could not be confirmed. The data volumes were retained; use Retry cleanup.")
			return
		}
		m.fail(op.ID, Failed, code, err.Error()+"; the attempt's runtime objects were removed and the data volumes were retained")
	}
	// Grants are bound afresh to this operation and, after verification, to
	// the new runtime ID. Nothing beyond the recorded set is granted.
	if err := m.S.DB.Tx(func(tx *sqlite.Tx) error {
		if err := m.Reg.RecordProposed(tx, op.ID, 0, rec.Grants); err != nil {
			return err
		}
		return m.Reg.Activate(tx, op.ID, op.AppID)
	}); err != nil {
		fail("grant_activation", err)
		return
	}
	imageItem := Item{Kind: "image", Name: rec.ImageRef, Identity: rec.ImageID}
	if plan.RestoreArchive {
		m.step(op.ID, "restore_image")
		if err := m.journalEffect(op.ID, 0, imageItem, "restore_image", effIntent, ""); err != nil {
			m.recordJournalFailure(op.ID, err)
			return
		}
		id, err := m.importBuilt(ctx, op.AppID, op.ID, rec.ArchiveDigest, rec.configImageID(), "linux/"+m.Arch)
		if err != nil {
			m.recordJournalFailure(op.ID, err)
			return
		}
		if id != rec.ImageID {
			m.recordJournalFailure(op.ID, errors.New("the restored image does not match the recorded engine identity"))
			return
		}
		if err := m.journalEffect(op.ID, 0, imageItem, "restore_image", effDone, "observed exact local image"); err != nil {
			m.recordJournalFailure(op.ID, err)
			return
		}
	} else if plan.DownloadRequired {
		m.step(op.ID, "pull")
		if err := m.journalEffect(op.ID, 0, imageItem, "pull", effIntent, ""); err != nil {
			m.recordJournalFailure(op.ID, err)
			return
		}
		if _, _, err := m.acquireOperationImage(engine.WithAcquisitionOwner(ctx, op.AppID, op.ID, "pull"), op.ID, rec.ImageRef); err != nil {
			if errors.Is(err, errJournalUnavailable) || errors.Is(err, engine.ErrOwnershipJournal) {
				m.recordJournalFailure(op.ID, err)
				return
			}
			if journalErr := m.journalEffect(op.ID, 0, imageItem, "pull", effFailed, err.Error()); journalErr != nil {
				m.recordJournalFailure(op.ID, journalErr)
				return
			}
			fail("pull_failed", err)
			return
		}
	}
	id, _, err := m.E.ImageInfo(ctx, rec.ImageRef)
	if err != nil || id != rec.ImageID {
		err := fmt.Errorf("the image at %s is not the verified image (%s); nothing substituted", rec.ImageRef, id)
		if plan.DownloadRequired {
			if journalErr := m.journalEffect(op.ID, 0, imageItem, "pull", effUnresolved, err.Error()); journalErr != nil {
				m.recordJournalFailure(op.ID, journalErr)
				return
			}
		}
		fail("artifact_mismatch", err)
		return
	}
	if plan.DownloadRequired {
		if err := m.journalEffect(op.ID, 0, imageItem, "pull", effDone, "observed verified image"); err != nil {
			m.recordJournalFailure(op.ID, err)
			return
		}
	}
	rt, man, results, err := m.recreateAndVerify(ctx, op, rec, true)
	if err != nil {
		if errors.Is(err, errJournalUnavailable) {
			m.recordJournalFailure(op.ID, err)
			return
		}
		fail("verification_failed", err)
		return
	}
	cs, _ := m.E.Inspect(ctx, rt.ContainerID)
	observed := ""
	if len(cs) == 1 {
		observed = cs[0].ImageID
	}
	rtb, _ := json.Marshal(rt)
	ids := []string{rt.ContainerID}
	man.RuntimeIDs = ids
	opID := op.ID
	man.OperationID = &opID
	mb, _ := contract.Encode(man)
	rep := &contract.Report{SchemaVersion: contract.VerificationV1, OperationID: op.ID, Revision: 0, Checks: results, Deviations: []string{}, Result: "pass",
		Unresolved: []string{}, Observations: []contract.Observation{{Subject: rt.ContainerID, Property: "image", Expected: rec.ImageID, Observed: observed, At: store.Now()}}}
	repb, _ := contract.Encode(rep)
	err = m.S.DB.Tx(func(tx *sqlite.Tx) error {
		if err := m.Reg.Commit(tx, op.ID, op.AppID, rt.ContainerID); err != nil {
			return err
		}
		if _, _, err := tx.Exec("INSERT INTO verification_report(operation_id,revision,body,result,at) VALUES(?,?,?,?,?)", op.ID, 0, repb, "pass", store.Now()); err != nil {
			return err
		}
		if _, _, err := tx.Exec(`UPDATE app SET state='ready', manifest_json=?, manifest_operation=?, runtime_json=?, prior_runtime_json=NULL, private=?, updated_at=?, version=version+1 WHERE id=?`,
			string(mb), op.ID, string(rtb), rt.Private, store.Now(), op.AppID); err != nil {
			return err
		}
		return setStateTx(tx, op.ID, Succeeded, map[string]any{"current_step": nil})
	})
	if err != nil {
		m.recordJournalFailure(op.ID, fmt.Errorf("%w: commit reinstalled runtime: %v", errJournalUnavailable, err))
		return
	}
	if l := man.Launch; l.Kind == "service" && man.InterfaceKind == "api" && l.PortName != nil {
		for _, pm := range rt.Ports {
			if pm.Name == *l.PortName {
				_, _, _ = m.Reg.RegisterEndpoint(op.AppID, rt.ServiceID, pm.Name, pm.ContainerPort, rt.Private)
			}
		}
	}
	m.relinkConsumers(ctx, op.AppID)
	m.S.Audit("supervisor", "lifecycle.reinstalled", op.AppID, map[string]any{"operation": op.ID, "runtime": rt.ContainerID, "image": rec.ImageID})
}

// recreateAndVerify creates the app's single runtime from a record under
// the operation's fresh grants, starts it and verifies the observed boundary
// and the recorded functional checks. attachExisting selects the
// existing-volume path (reinstall); otherwise named volumes are ensured.
func (m *Manager) recreateAndVerify(ctx context.Context, op *Op, rec *ReinstallRecord, attachExisting bool) (*Runtime, *contract.Manifest, []contract.CheckResult, error) {
	st := &execState{op: op, p: &contract.Proposal{Grants: rec.Grants, Limits: rec.Limits}, rev: 0, stepID: "lifecycle_create",
		images: map[string]string{rec.Service.ImageID: rec.ImageRef}, imageIDs: map[string]string{rec.Service.ImageID: rec.ImageID},
		grants: map[string]contract.Grant{}, checks: map[string]contract.CheckResult{}}
	if attachExisting {
		st.reinstall = rec
	}
	for _, g := range rec.Grants {
		st.grants[g.ID] = g
	}
	m.step(op.ID, "create")
	target := Item{Kind: "container", Name: "runtime"}
	seq, err := m.nextEffectSeq(op.ID)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := m.journalEffect(op.ID, seq, target, "create", effIntent, ""); err != nil {
		return nil, nil, nil, err
	}
	if m.E.Ownership != nil {
		if _, _, err := m.S.DB.Exec(`INSERT INTO operation_step(operation_id,revision,step_id,seq,action,ownership_label,state,started_at)
VALUES(?,0,?,?,'create_service',?,'intent',?)`, op.ID, st.stepID, seq, label(st, st.stepID), store.Now()); err != nil {
			return nil, nil, nil, fmt.Errorf("%w: record lifecycle runtime intent: %v", errJournalUnavailable, err)
		}
	}
	svc := rec.Service
	rt, err := m.createService(ctx, st, &svc)
	if err != nil {
		if errors.Is(err, engine.ErrOwnershipJournal) || errors.Is(err, errJournalUnavailable) {
			return nil, nil, nil, fmt.Errorf("%w: %v", errJournalUnavailable, err)
		}
		if journalErr := m.journalEffect(op.ID, seq, target, "create", effFailed, err.Error()); journalErr != nil {
			return nil, nil, nil, journalErr
		}
		return nil, nil, nil, err
	}
	if err := m.journalEffect(op.ID, seq, Item{Kind: "container", Name: rt.ContainerName, Identity: rt.ContainerID}, "create", effDone, "created"); err != nil {
		return rt, nil, nil, err
	}
	if m.E.Ownership != nil {
		body, err := json.Marshal(map[string]any{"runtime": rt})
		if err != nil {
			return rt, nil, nil, fmt.Errorf("%w: encode recreated runtime: %v", errJournalUnavailable, err)
		}
		_, changed, err := m.S.DB.Exec(`UPDATE operation_step SET observation_json=?,state='done',finished_at=?
WHERE operation_id=? AND revision=0 AND step_id=? AND state='intent'`, string(body), store.Now(), op.ID, st.stepID)
		if err != nil || changed != 1 {
			return rt, nil, nil, fmt.Errorf("%w: record recreated runtime: %v", errJournalUnavailable, err)
		}
	}
	m.step(op.ID, "start")
	if err := m.startRuntime(ctx, rt, op); err != nil {
		return rt, nil, nil, err
	}
	m.step(op.ID, "verifying")
	cs, err := m.E.Inspect(ctx, rt.ContainerID)
	if err != nil || len(cs) != 1 {
		return rt, nil, nil, errors.New("the new runtime could not be observed")
	}
	if bad := engine.Verify(cs[0], rt.Expect()); len(bad) > 0 {
		return rt, nil, nil, fmt.Errorf("observed boundary differs: %s", strings.Join(bad, "; "))
	}
	man, err := contract.DecodeManifest(rec.Manifest)
	if err != nil {
		return rt, nil, nil, err
	}
	var results []contract.CheckResult
	passed := 0
	for _, ch := range man.HealthChecks {
		if ch.Kind == "interactive" {
			continue
		}
		cr, _ := m.runCheck(ctx, rt, ch)
		results = append(results, cr)
		if cr.Outcome == "pass" {
			passed++
		} else if ch.Mandatory {
			return rt, nil, nil, fmt.Errorf("check %s did not pass: %s", ch.ID, deref2(cr.Observed))
		}
	}
	if passed == 0 {
		return rt, nil, nil, errors.New("no recorded functional check could be exercised; the launch is unverified")
	}
	return rt, man, results, nil
}

func deref2(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// reinstallRollback removes only the runtime objects a reinstall attempt
// created and preserves retained data. Complete rollback returns the app to
// retained; otherwise it enters Cleanup incomplete for those objects only.
func (m *Manager) reinstallRollback(ctx context.Context, op *Op) error {
	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := m.S.DB.Tx(func(tx *sqlite.Tx) error { return m.Reg.RevokeOperation(tx, op.ID) }); err != nil {
		return fmt.Errorf("%w: revoke reinstall grants: %v", errJournalUnavailable, err)
	}
	var outstanding []Item
	recorded, err := m.S.DB.QueryRow(`SELECT name, identity FROM lifecycle_effect
WHERE operation_id=? AND kind='container' AND effect='create' AND state='done' ORDER BY seq DESC LIMIT 1`, op.ID)
	if err != nil && !errors.Is(err, sqlite.ErrNoRows) {
		return fmt.Errorf("%w: read reinstall creation receipt: %v", errJournalUnavailable, err)
	}
	ids, err := m.E.ListContainers(cctx, map[string]string{engine.LabelManaged: "true", engine.LabelOperation: op.ID})
	if err != nil {
		outstanding = append(outstanding, Item{Kind: "container", Name: "containers of " + op.ID, Reason: "engine could not be inspected"})
	}
	for _, id := range ids {
		target := Item{Kind: "container", Name: recorded.Str("name"), Identity: id}
		c, err := m.E.ContainerState(cctx, id)
		if errors.Is(err, engine.ErrNotFound) {
			continue
		}
		if err != nil || recorded.Str("identity") != id || !matchesInventoryContainer(c, op.AppID, target) ||
			c.Labels[engine.LabelApp] != op.AppID || c.Labels[engine.LabelOperation] != op.ID || c.Labels[engine.LabelRole] != "app" {
			outstanding = append(outstanding, Item{Kind: "container", Name: id, Identity: id, Reason: "container creation identity was not confirmed; preserved"})
			continue
		}
		_, err = m.journaledStop(cctx, op.ID, target)
		if err == nil {
			err = m.journaledRemoveStopped(cctx, op.ID, target)
		}
		if errors.Is(err, errJournalUnavailable) {
			return err
		}
		if err != nil {
			target.Reason = err.Error()
			outstanding = append(outstanding, target)
		}
	}
	if len(outstanding) == 0 {
		if err := m.SB.RemoveAuxiliary(cctx, op.AppID); err != nil {
			outstanding = append(outstanding, Item{Kind: "helper", Name: "helpers of " + op.AppID, Reason: err.Error()})
		}
	}
	if len(outstanding) == 0 {
		if v, _, err := m.S.GetSetting("reinstall_net:" + op.ID); err != nil {
			return fmt.Errorf("%w: read reinstall network inventory: %v", errJournalUnavailable, err)
		} else if v == "false" {
			name := sandbox.AppNetwork(op.AppID)
			present, err := m.E.NetworkPresent(cctx, name)
			if err != nil || present {
				outstanding = append(outstanding, Item{Kind: "network", Name: name, Reason: "new network has no durable creation identity; preserved"})
			}
		}
	}
	if len(outstanding) == 0 {
		if _, _, err := m.S.DB.Exec("UPDATE app SET state=?, updated_at=? WHERE id=?", AppRetained, store.Now(), op.AppID); err != nil {
			return fmt.Errorf("%w: record retained app: %v", errJournalUnavailable, err)
		}
		return nil
	}
	res := &Result{Outstanding: outstanding, Unit: "bytes", MeasurementSource: "not measured"}
	cj, _ := json.Marshal(map[string]any{"operation": op.ID, "action": ActRemoveKeep, "result": res})
	if err := m.S.SetSetting("cleanup:"+op.AppID, string(cj), -1); err != nil {
		return fmt.Errorf("%w: record reinstall cleanup: %v", errJournalUnavailable, err)
	}
	if _, _, err := m.S.DB.Exec("UPDATE app SET state=?, updated_at=? WHERE id=?", AppCleanupIncomplete, store.Now(), op.AppID); err != nil {
		return fmt.Errorf("%w: record incomplete reinstall: %v", errJournalUnavailable, err)
	}
	return errors.New("reinstall cleanup is incomplete")
}
