package ops

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/ownership"
)

// installApp runs a full install through the normal operation path.
func (h *harness) installApp(key string) string {
	h.t.Helper()
	op := h.create(key, nil)
	op = h.waitState(op.ID, AwaitingApproval)
	h.approve(op)
	op = h.waitState(op.ID, Succeeded, Failed)
	if op.State != Succeeded {
		h.t.Fatalf("install failed: %+v", op.Error)
	}
	return op.AppID
}

func (h *harness) appState(app string) string {
	r, _ := h.m.S.DB.QueryRow("SELECT state FROM app WHERE id=?", app)
	return r.Str("state")
}

func (h *harness) lifecycle(app, action, key string) *Op {
	h.t.Helper()
	op, err := h.m.Lifecycle(app, action, key)
	if err != nil {
		h.t.Fatal(err)
	}
	return h.waitState(op.ID, Succeeded, Failed, Blocked)
}

func (h *harness) confirm(app, action, key string) *Op {
	h.t.Helper()
	p, err := h.m.PreviewLifecycle(context.Background(), app, action)
	if err != nil {
		h.t.Fatal(err)
	}
	op, err := h.m.ConfirmLifecycle(context.Background(), p.ID, p.Digest, key)
	if err != nil {
		h.t.Fatal(err)
	}
	return h.waitState(op.ID, Succeeded, Failed, Blocked)
}

// A1: uninstall keeping data, restart, reinstall the same digest with the
// same data under the same app ID; a sibling sharing the image keeps working.
func TestUninstallKeepDataThenReinstallExactly(t *testing.T) {
	h := newHarness(t)
	app := h.installApp("a1")
	sibling := h.installApp("a2")
	rec := h.m.ReinstallRecordOf(app)
	if rec == nil || !strings.Contains(rec.ImageRef, "@sha256:") || len(rec.Volumes) != 1 || rec.Volumes[0].Identity == "" {
		t.Fatalf("reinstall record not promoted at verification: %+v", rec)
	}
	vol := rec.Volumes[0].Name
	identity := h.fe.VolumeAt[vol]
	sibRT := h.m.runtimeOf(sibling)

	// All inference routes disabled: deterministic lifecycle still works.
	if _, err := h.m.Routes.Enable(h.route.ID, false); err != nil {
		t.Fatal(err)
	}
	op := h.lifecycle(app, ActRemoveKeep, "u1")
	if op.State != Succeeded || h.appState(app) != AppRetained {
		t.Fatalf("uninstall keep data: %s %+v app=%s", op.State, op.Error, h.appState(app))
	}
	if _, ok := h.fe.Volumes[vol]; !ok || h.fe.VolumeAt[vol] != identity {
		t.Fatal("retained data volume was removed or replaced")
	}
	if _, ok := h.fe.Images[rec.ImageRef]; !ok {
		t.Fatal("an image shared with a sibling app was removed")
	}
	if h.fe.Containers[sibRT.ContainerID] == nil || !h.fe.Containers[sibRT.ContainerID].Running {
		t.Fatal("sibling app was affected")
	}
	if h.fe.Networks["atl_app_"+app] {
		t.Fatal("app network was not removed")
	}
	if gs, _ := h.m.Reg.Grants(app, "", "committed", "provisional"); len(gs) != 0 {
		t.Fatal("grants survived uninstall")
	}
	res := op.Recovery
	if res == nil || res["measurement_source"] == nil {
		t.Fatalf("no reclaim result reported: %+v", op.Recovery)
	}

	// Restart ATL (a fresh manager over the same store and engine).
	m2 := h.restart()
	if st := h.appState(app); st != AppRetained {
		t.Fatalf("after restart: %s", st)
	}
	p, err := m2.PreviewLifecycle(context.Background(), app, ActReinstall)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Reinstall.Blocked) != 0 || p.Reinstall.DownloadRequired || p.Reinstall.ImageRef != rec.ImageRef {
		t.Fatalf("plan %+v", p.Reinstall)
	}
	rop, err := m2.ConfirmLifecycle(context.Background(), p.ID, p.Digest, "r1")
	if err != nil {
		t.Fatal(err)
	}
	m2.Wait()
	rop, _ = m2.Get(rop.ID)
	if rop.State != Succeeded || h.appState(app) != "ready" {
		t.Fatalf("reinstall: %s %+v app=%s", rop.State, rop.Error, h.appState(app))
	}
	rt := m2.runtimeOf(app)
	c := h.fe.Containers[rt.ContainerID]
	if c == nil || !c.Running || rt.ImageID != rec.ImageID || len(rt.Volumes) != 1 || rt.Volumes[0].Name != vol || h.fe.VolumeAt[vol] != identity {
		t.Fatalf("reinstalled runtime does not use the same digest and data: %+v", rt)
	}
	gs, _ := m2.Reg.Grants(app, "", "committed")
	for _, g := range gs {
		if g.RuntimeIdentity != rt.ContainerID {
			t.Fatal("fresh grants are not bound to the new runtime ID")
		}
	}
	if len(gs) != len(rec.Grants) {
		t.Fatalf("grants widened or narrowed: %d vs %d", len(gs), len(rec.Grants))
	}
}

// A1: a missing data volume or digest blocks reinstall; nothing is substituted.
func TestReinstallBlockedWithoutRecordedData(t *testing.T) {
	h := newHarness(t)
	app := h.installApp("a1")
	h.lifecycle(app, ActRemoveKeep, "u1")
	rec := h.m.ReinstallRecordOf(app)
	delete(h.fe.Volumes, rec.Volumes[0].Name)
	p, err := h.m.PreviewLifecycle(context.Background(), app, ActReinstall)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Reinstall.Blocked) == 0 || !strings.Contains(strings.Join(p.Reinstall.Blocked, ";"), "missing") {
		t.Fatalf("missing volume not blocking: %+v", p.Reinstall)
	}
	if _, err := h.m.ConfirmLifecycle(context.Background(), p.ID, p.Digest, "r1"); err == nil || !strings.Contains(err.Error(), "reinstall_blocked") {
		t.Fatalf("blocked reinstall admitted: %v", err)
	}
	if _, ok := h.fe.Volumes[rec.Volumes[0].Name]; ok {
		t.Fatal("an empty replacement store was created")
	}
	// A replacement volume with the old name is a different generation.
	h.fe.Volumes[rec.Volumes[0].Name] = map[string]string{engine.LabelManaged: "true", engine.LabelApp: app, engine.LabelCreated: "other"}
	h.fe.VolumeAt[rec.Volumes[0].Name] = "2030-01-01T00:00:00Z"
	p, _ = h.m.PreviewLifecycle(context.Background(), app, ActReinstall)
	if !strings.Contains(strings.Join(p.Reinstall.Blocked, ";"), "not the recorded generation") {
		t.Fatalf("replacement volume accepted: %+v", p.Reinstall)
	}
}

// A1/A3: an image that is no longer local is pulled only by its recorded
// digest; a failed pull leaves the app retained with its data.
func TestReinstallPullsOnlyRecordedDigest(t *testing.T) {
	h := newHarness(t)
	app := h.installApp("a1")
	h.lifecycle(app, ActRemoveKeep, "u1")
	rec := h.m.ReinstallRecordOf(app)
	if _, ok := h.fe.Images[rec.ImageRef]; ok {
		t.Fatal("an exclusively owned image was not removed by uninstall")
	}
	h.fe.FailPull = true
	op := h.confirm(app, ActReinstall, "r1")
	if op.State != Failed || h.appState(app) != AppRetained {
		t.Fatalf("failed reinstall: %s app=%s", op.State, h.appState(app))
	}
	if _, ok := h.fe.Volumes[rec.Volumes[0].Name]; !ok {
		t.Fatal("retained data lost by a failed reinstall")
	}
	h.fe.FailPull = false
	n := h.fe.CallsWith("pull")
	op = h.confirm(app, ActReinstall, "r2")
	if op.State != Succeeded || h.fe.CallsWith("pull") != n+1 {
		t.Fatalf("reinstall after pull: %s %+v", op.State, op.Error)
	}
	if pulls := h.fe.CallsWith("pull", "--quiet", rec.ImageRef); pulls != n+1 {
		t.Fatalf("only %d of %d pulls used the recorded digest", pulls, n+1)
	}
}

func TestKeepDataUninstallDoesNotDeleteBorrowedImage(t *testing.T) {
	h := newHarness(t)
	ref := "ghcr.io/example/whoami@" + imgDigest
	h.fe.Images[ref] = "sha256:before-acquisition"
	app := h.installApp("borrowed")
	h.lifecycle(app, ActRemoveKeep, "keep-data")
	if got := h.fe.Images[ref]; got != "sha256:before-acquisition" || h.fe.CallsWith("image", "rm") != 0 {
		t.Fatalf("borrowed image was removed or replaced: %s", got)
	}
}

// A2: preview, cancel, stale approval, fresh confirmation, external and
// shared resources survive, duplicate submission has one effect.
func TestUninstallPreviewBindingAndExclusiveTargets(t *testing.T) {
	h := newHarness(t)
	app := h.installApp("a1")
	sibling := h.installApp("a2")
	rec := h.m.ReinstallRecordOf(app)
	vol := rec.Volumes[0].Name
	ctx := context.Background()

	p, err := h.m.PreviewLifecycle(ctx, app, ActUninstall)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	for _, it := range p.Inventory.Remove {
		kinds[it.Kind] = true
	}
	if !kinds["volume"] || !kinds["container"] || kinds["image"] || !kinds["network"] {
		t.Fatalf("remove set %+v", p.Inventory.Remove)
	}
	var sawBind, sawShared bool
	for _, it := range p.Inventory.Preserve {
		sawBind = sawBind || (it.Kind == "bind" && it.Name == h.inbox.Location)
		sawShared = sawShared || (it.Kind == "image" && strings.Contains(it.Reason, sibling))
	}
	if !sawBind || !sawShared || len(p.Inventory.Irreversible) == 0 {
		t.Fatalf("preserved %+v irreversible %v", p.Inventory.Preserve, p.Inventory.Irreversible)
	}
	// Cancel: zero deletion and the preview is unusable.
	if err := h.m.CancelPreview(p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.m.ConfirmLifecycle(ctx, p.ID, p.Digest, "c1"); err == nil {
		t.Fatal("cancelled preview confirmed")
	}
	// Changed target after preview: stale approval refused, zero deletion.
	p, _ = h.m.PreviewLifecycle(ctx, app, ActUninstall)
	h.fe.Volumes["atl_"+app+"_extra"] = map[string]string{engine.LabelManaged: "true", engine.LabelApp: app}
	if _, err := h.m.ConfirmLifecycle(ctx, p.ID, p.Digest, "c2"); err == nil || !strings.Contains(err.Error(), "preview_changed") {
		t.Fatalf("stale approval accepted: %v", err)
	}
	if _, ok := h.fe.Volumes[vol]; !ok || h.appState(app) != "ready" {
		t.Fatal("a stale approval deleted something")
	}
	// Fresh preview: the unrecorded volume is reported, never a target.
	p, _ = h.m.PreviewLifecycle(ctx, app, ActUninstall)
	unresolved := false
	for _, it := range p.Inventory.Unresolved {
		unresolved = unresolved || it.Name == "atl_"+app+"_extra"
	}
	if !unresolved {
		t.Fatalf("labelled-only volume not reported: %+v", p.Inventory.Unresolved)
	}
	op1, err := h.m.ConfirmLifecycle(ctx, p.ID, p.Digest, "c3")
	if err != nil {
		t.Fatal(err)
	}
	op2, err := h.m.ConfirmLifecycle(ctx, p.ID, p.Digest, "c3")
	if err != nil || op2.ID != op1.ID {
		t.Fatalf("duplicate submission: %v %v", op2, err)
	}
	if _, err := h.m.ConfirmLifecycle(ctx, p.ID, p.Digest, "c4"); err == nil {
		t.Fatal("consumed preview confirmed twice")
	}
	op := h.waitState(op1.ID, Succeeded, Failed)
	if op.State != Succeeded {
		t.Fatalf("%+v", op.Error)
	}
	if _, ok := h.fe.Volumes[vol]; ok {
		t.Fatal("exclusive data volume not deleted")
	}
	if _, ok := h.fe.Volumes["atl_"+app+"_extra"]; !ok {
		t.Fatal("unrecorded volume deleted on labels alone")
	}
	if _, ok := h.fe.Images[rec.ImageRef]; !ok || !h.fe.Containers[h.m.runtimeOf(sibling).ContainerID].Running {
		t.Fatal("shared image or sibling affected")
	}
	// Unresolved data remains, so the retained record stays for inspection.
	if st := h.appState(app); st != AppRetained {
		t.Fatalf("app %s", st)
	}
}

// A3: a denied removal leaves Cleanup incomplete with an accurate remainder;
// start is blocked; Retry cleanup reconciles and needs a fresh preview for
// the remaining permanent deletion; a replacement volume carrying the old
// name is preserved.
func TestCleanupIncompleteAndRetry(t *testing.T) {
	h := newHarness(t)
	app := h.installApp("a1")
	vol := h.m.ReinstallRecordOf(app).Volumes[0].Name
	h.fe.Fail = func(args []string) error {
		if len(args) > 2 && args[0] == "volume" && args[1] == "rm" {
			return errors.New("permission denied")
		}
		return nil
	}
	op := h.confirm(app, ActUninstall, "c1")
	if op.State != Failed || op.Error.Code != "cleanup_incomplete" || h.appState(app) != AppCleanupIncomplete {
		t.Fatalf("partial purge reported as %s/%v app=%s", op.State, op.Error, h.appState(app))
	}
	cs := h.m.CleanupState(app)
	if cs == nil {
		t.Fatal("no remaining inventory shown")
	}
	if _, err := h.m.Lifecycle(app, "start", "s1"); err == nil || !strings.Contains(err.Error(), "cleanup_incomplete") {
		t.Fatalf("start allowed during incomplete cleanup: %v", err)
	}
	if _, err := h.m.PreviewLifecycle(context.Background(), app, ActReinstall); err == nil {
		t.Fatal("reinstall allowed during incomplete cleanup")
	}
	h.fe.Fail = nil
	rop, pv, err := h.m.RetryCleanup(context.Background(), app, "rc1")
	if err != nil || rop != nil || pv == nil {
		t.Fatalf("retry with remaining data must need a fresh preview: %v %v %v", rop, pv, err)
	}
	// Replace the volume with a different generation under the old name.
	h.fe.Volumes[vol] = map[string]string{engine.LabelManaged: "true", engine.LabelApp: app, engine.LabelCreated: "new"}
	h.fe.VolumeAt[vol] = "2031-01-01T00:00:00Z"
	if _, err := h.m.ConfirmLifecycle(context.Background(), pv.ID, pv.Digest, "rc2"); err == nil {
		t.Fatal("stale retry preview accepted after the volume changed")
	}
	_, pv, err = h.m.RetryCleanup(context.Background(), app, "rc3")
	if err != nil {
		t.Fatal(err)
	}
	if pv != nil {
		t.Fatalf("replacement volume became a deletion target: %+v", pv.Inventory)
	}
	h.m.Wait()
	if _, ok := h.fe.Volumes[vol]; !ok {
		t.Fatal("replacement volume deleted")
	}
	if st := h.appState(app); st != AppRetained {
		t.Fatalf("after retry: %s", st)
	}
}

// A3: an interruption between removals is reconciled on restart: completed
// effects are recorded, uncertain ones reported, nothing replayed, and the
// app is never shown as installed or uninstalled.
func TestInterruptedRemovalReconciledWithoutReplay(t *testing.T) {
	h := newHarness(t)
	app := h.installApp("a1")
	rt := h.m.runtimeOf(app)
	vol := rt.Volumes[0].Name
	p, err := h.m.PreviewLifecycle(context.Background(), app, ActUninstall)
	if err != nil {
		t.Fatal(err)
	}
	// State at the crash: the operation was admitted, the runtime container
	// was removed (journalled done) and the volume removal was journalled as
	// intent but its outcome is unknown.
	now := "2026-12-06T00:00:00Z"
	if _, _, err := h.m.S.DB.Exec(`INSERT INTO operation(id,app_id,action,state,request_sha256,request_json,created_at,updated_at) VALUES('op_crash',?,?,'applying','x','{}',?,?)`,
		app, ActUninstall, now, now); err != nil {
		t.Fatal(err)
	}
	_, _, _ = h.m.S.DB.Exec("UPDATE lifecycle_preview SET state='consumed', operation_id='op_crash' WHERE id=?", p.ID)
	h.fe.Containers[rt.ContainerID].Running = false
	delete(h.fe.Containers, rt.ContainerID)
	if err := h.m.journalEffect("op_crash", 0, Item{Kind: "container", Name: rt.ContainerName, Identity: rt.ContainerID}, "remove", effIntent, ""); err != nil {
		t.Fatal(err)
	}
	if err := h.m.journalEffect("op_crash", 1, Item{Kind: "volume", Name: vol, Identity: h.fe.VolumeAt[vol]}, "remove", effIntent, ""); err != nil {
		t.Fatal(err)
	}
	removes := h.fe.CallsWith("volume", "rm")
	m := h.restart()
	if h.fe.CallsWith("volume", "rm") != removes {
		t.Fatal("an uncertain delete was replayed on restart")
	}
	o, _ := m.Get("op_crash")
	if o.State != Failed || h.appState(app) != AppCleanupIncomplete {
		t.Fatalf("after restart: op %s app %s", o.State, h.appState(app))
	}
	effs, _ := m.Effects("op_crash")
	if effs[0]["state"] != effDone || effs[1]["state"] != effUnresolved {
		t.Fatalf("journal after reconcile: %+v", effs)
	}
	if _, ok := h.fe.Volumes[vol]; !ok {
		t.Fatal("volume removed")
	}
}

func TestRemovalStopsOnUnavailableJournal(t *testing.T) {
	for _, tc := range []struct {
		name, fault string
		wantRemove  int
	}{
		{"before intent", "BEFORE INSERT ON lifecycle_effect", 0},
		{"after effect", "BEFORE UPDATE ON lifecycle_effect WHEN NEW.kind='container' AND NEW.effect='remove'", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			app := h.installApp("install")
			preview, err := h.m.PreviewLifecycle(context.Background(), app, ActUninstall)
			if err != nil {
				t.Fatal(err)
			}
			if err := h.m.S.DB.Script("CREATE TRIGGER fail_journal " + tc.fault + " BEGIN SELECT RAISE(ABORT, 'journal unavailable'); END"); err != nil {
				t.Fatal(err)
			}
			runtime := h.m.runtimeOf(app)
			rms, volumes, networks := h.fe.CallsWith("rm"), h.fe.CallsWith("volume", "rm"), h.fe.CallsWith("network", "rm")
			targetRemoves := h.fe.CallsWith("rm", runtime.ContainerID)
			images := h.fe.CallsWith("image", "rm")
			op, err := h.m.ConfirmLifecycle(context.Background(), preview.ID, preview.Digest, "remove")
			if err != nil {
				t.Fatal(err)
			}
			h.m.Wait()
			op, err = h.m.Get(op.ID)
			if err != nil || op.State != Applying || op.Error == nil || op.Error.Code != "journal_unavailable" {
				t.Fatalf("expected a blocked active removal, got %+v, %v", op, err)
			}
			if _, err := h.m.Cancel(op.ID); err == nil {
				t.Fatal("cancellation admitted cleanup while a journal failure awaits reconciliation")
			}
			if h.fe.CallsWith("rm", runtime.ContainerID) != targetRemoves+tc.wantRemove ||
				h.fe.CallsWith("volume", "rm") != volumes || h.fe.CallsWith("network", "rm") != networks ||
				h.fe.CallsWith("image", "rm") != images || tc.wantRemove == 0 && h.fe.CallsWith("rm") != rms {
				t.Fatal("unexpected effects around the journal failure")
			}
			effects, err := h.m.Effects(op.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantRemove == 0 && len(effects) != 0 {
				t.Fatalf("intent unexpectedly written: %+v", effects)
			}
			if tc.wantRemove == 1 {
				if len(effects) == 0 {
					t.Fatal("missing container intent")
				}
				var intent bool
				for _, effect := range effects {
					if effect["kind"] == "container" && effect["effect"] == "remove" && effect["state"] == effIntent {
						intent = true
					}
				}
				if !intent {
					t.Fatalf("journal does not preserve the original container intent: %+v", effects)
				}
			}
		})
	}
}

func TestInterruptedReinstallKeepsAppReservedWithoutRollback(t *testing.T) {
	h := newHarness(t)
	app := h.installApp("install")
	if op := h.lifecycle(app, ActRemoveKeep, "remove"); op.State != Succeeded {
		t.Fatalf("remove failed: %+v", op.Error)
	}
	now := "2026-12-06T00:00:00Z"
	const id = "op_interrupted_reinstall"
	if _, _, err := h.m.S.DB.Exec(`INSERT INTO operation(id,app_id,action,state,request_sha256,request_json,created_at,updated_at)
VALUES(?,?,'reinstall','applying','x','{}',?,?)`, id, app, now, now); err != nil {
		t.Fatal(err)
	}
	if err := h.m.journalEffect(id, 1, Item{Kind: "container", Name: "runtime"}, "create", effIntent, ""); err != nil {
		t.Fatal(err)
	}
	listed, removed := h.fe.CallsWith("ps"), h.fe.CallsWith("rm")
	h.m.Reconcile(context.Background())
	op, err := h.m.Get(id)
	if err != nil || op.State != Interrupted || h.m.allowed(op, "cleanup") || h.m.allowed(op, "resume") {
		t.Fatalf("expected reserved recovery, got %+v, %v", op, err)
	}
	if _, err := h.m.Cancel(id); err == nil {
		t.Fatal("cancel started cleanup without a reconciled runtime")
	}
	if h.fe.CallsWith("ps") != listed || h.fe.CallsWith("rm") != removed {
		t.Fatal("interrupted reinstall used legacy label-based rollback")
	}
}

func TestUninstallPreservesRuntimeWhenGracefulStopIsUnconfirmed(t *testing.T) {
	h := newHarness(t)
	app := h.installApp("install")
	rt := h.m.runtimeOf(app)
	h.fe.Fail = func(args []string) error {
		if args[0] == "kill" && args[len(args)-1] == rt.ContainerID {
			return errors.New("signal outcome unavailable")
		}
		return nil
	}
	volumes := h.fe.CallsWith("volume", "rm")
	op := h.confirm(app, ActUninstall, "remove")
	if op.State != Failed || h.appState(app) != AppCleanupIncomplete || h.fe.Containers[rt.ContainerID] == nil || !h.fe.Containers[rt.ContainerID].Running {
		t.Fatalf("unconfirmed runtime was not preserved: %+v", op)
	}
	if h.fe.CallsWith("rm", rt.ContainerID) != 0 || h.fe.CallsWith("rm", "--force", rt.ContainerID) != 0 || h.fe.CallsWith("volume", "rm") != volumes {
		t.Fatal("a later removal ran after an unconfirmed stop")
	}
	effects, err := h.m.Effects(op.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, effect := range effects {
		if effect["effect"] == "stop" && effect["identity"] == rt.ContainerID && effect["state"] == effUnresolved {
			return
		}
	}
	t.Fatalf("missing unresolved stop receipt: %+v", effects)
}

func TestFailedInstallCleanupKeepsDataUntilExplicitDiscard(t *testing.T) {
	h := newHarness(t)
	h.httpRes = func([]string) (string, int) { return `{"status":500,"body":"fixture failure"}`, 0 }
	op := h.waitState(h.create("failed-install", nil).ID, AwaitingApproval)
	h.approve(op)
	op = h.waitState(op.ID, Failed)
	h.m.wg.Wait()
	candidate := h.m.opRuntime(op.ID, op.ApprovedRevision)
	if candidate == nil || len(candidate.Volumes) != 1 || candidate.Volumes[0].Identity == "" {
		t.Fatal("failed installation lost its recorded runtime or data inventory")
	}
	keep := h.confirm(op.AppID, ActCleanupFailed, "failed-install-keep")
	if keep.State != Succeeded {
		t.Fatalf("keep-data cleanup: %s %+v", keep.State, keep.Error)
	}
	if _, err := h.m.E.ContainerState(t.Context(), candidate.ContainerID); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("exact failed runtime remained after cleanup: %v", err)
	}
	if v, err := h.m.E.InspectVolume(t.Context(), candidate.Volumes[0].Name); err != nil || v.Identity() != candidate.Volumes[0].Identity {
		t.Fatalf("keep-data cleanup lost the known volume: %v", err)
	}
	if row, err := h.m.S.DB.QueryRow("SELECT state, management_kind FROM app WHERE id=?", op.AppID); err != nil || row.Str("state") != "install_incomplete" || row.Str("management_kind") != "pending" {
		t.Fatalf("partial installation was presented as a verified install: %v %v", row, err)
	}
	if h.m.ReinstallRecordOf(op.AppID) != nil {
		t.Fatal("partial install obtained a verified reinstall record")
	}
	h.m.wg.Wait()
	discard := h.confirm(op.AppID, ActDiscardFailed, "failed-install-discard")
	if discard.State != Succeeded {
		t.Fatalf("discard failed: %s %+v", discard.State, discard.Error)
	}
	if _, err := h.m.E.InspectVolume(t.Context(), candidate.Volumes[0].Name); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("confirmed failed-install data removal was not observed: %v", err)
	}
}

func TestFailedFirstInstallInventoryBeforeRuntimeCreation(t *testing.T) {
	for _, stage := range []struct {
		name, command string
		remove        []string
		keepsVolume   bool
	}{
		{"network", "network", []string{"image"}, false},
		{"volume", "volume", []string{"image", "network"}, false},
		{"runtime", "create", []string{"image", "network"}, true},
	} {
		t.Run(stage.name, func(t *testing.T) {
			h := newHarness(t)
			op := h.waitState(h.create("first-install-"+stage.name, nil).ID, AwaitingApproval)
			h.m.wg.Wait()
			h.fe.Fail = func(args []string) error {
				if args[0] != stage.command || !strings.Contains(strings.Join(args, " "), op.AppID) {
					return nil
				}
				if args[0] == "create" || len(args) > 1 && args[1] == "create" {
					return errors.New("fixture refused first-install effect before the daemon received it")
				}
				return nil
			}
			h.approve(op)
			h.waitState(op.ID, Failed)
			h.m.wg.Wait()
			h.fe.Fail = nil
			inv, err := h.m.Inventory(t.Context(), op.AppID, ActCleanupFailed)
			if err != nil {
				t.Fatal(err)
			}
			kinds := map[string]bool{}
			for _, item := range inv.Remove {
				kinds[item.Kind] = true
			}
			for _, want := range stage.remove {
				if !kinds[want] {
					t.Fatalf("recorded %s missing from the cleanup preview: %+v", want, inv)
				}
			}
			retained := false
			for _, item := range inv.Preserve {
				retained = retained || item.Kind == "volume" && item.Identity != ""
			}
			if retained != stage.keepsVolume || kinds["container"] || h.m.ReinstallRecordOf(op.AppID) != nil {
				t.Fatalf("partial attempt inventory misrepresented available resources: %+v", inv)
			}
		})
	}
}

func TestFailedFirstInstallInventoryUsesImageReceiptAfterStepInterruption(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	raw := h.m.E
	images := h.fe.Images
	h.fe.Images = map[string]string{}
	if _, err := ownership.AcquireFresh(ctx, raw, h.m.S); err != nil {
		t.Fatal(err)
	}
	h.fe.Images = images
	op := h.waitState(h.create("typed-image-receipt", nil).ID, AwaitingApproval)
	h.m.wg.Wait()
	if _, _, err := h.m.S.DB.Exec("UPDATE operation SET state='interrupted' WHERE id=?", op.ID); err != nil {
		t.Fatal(err)
	}
	h.m.E.Ownership = ownership.Ledger{Engine: raw, Store: h.m.S}
	for _, image := range []struct{ char, step string }{{"a", "committed"}, {"b", "unobserved"}} {
		ref := "example.com/app@sha256:" + strings.Repeat(image.char, 64)
		id := "sha256:" + strings.Repeat(image.char, 64)
		receipt, err := h.m.E.Ownership.Begin(ctx, engine.PlannedObject{Kind: "image_ref", Name: ref, Owner: op.AppID,
			Operation: op.ID, Step: image.step, Creation: ref, ConfigDigest: "test-approved-digest"})
		if err != nil {
			t.Fatal(err)
		}
		h.fe.Images[ref] = id
		if image.step == "committed" {
			if err := h.m.E.Ownership.Observe(ctx, receipt, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	inv, err := h.m.Inventory(ctx, op.AppID, ActCleanupFailed)
	if err != nil {
		t.Fatal(err)
	}
	var removable []Item
	for _, item := range inv.Remove {
		if item.Kind == "image" {
			removable = append(removable, item)
		}
	}
	if len(removable) != 1 || !strings.HasSuffix(removable[0].Name, strings.Repeat("a", 64)) ||
		len(inv.Unresolved) != 1 || !strings.HasSuffix(inv.Unresolved[0].Name, strings.Repeat("b", 64)) {
		t.Fatalf("typed pull receipt or uncertainty was lost: %+v", inv)
	}
}
