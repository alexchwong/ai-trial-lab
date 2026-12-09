package atl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/ownership"
	"github.com/alexchwong/ai-trial-lab/internal/store"
	"github.com/alexchwong/ai-trial-lab/internal/testutil"
)

func TestSchemaThreeShutdownAdmissionAndAttentionAcrossOwnerTabs(t *testing.T) {
	t.Setenv("AILAB_HOME", t.TempDir())
	fake := testutil.NewFakeEngine()
	lab, err := newLab(Options{Engine: fake, NoHelperImage: true, Port: 4321}, store.Open)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lab.Close() })
	owner := signInTestOwner(t, lab)
	other := owner.second()
	claim, err := ownership.AcquireFresh(t.Context(), lab.Eng, lab.S)
	if err != nil {
		t.Fatal(err)
	}
	setup, err := lab.S.BeginBootstrapMaintenance("fixture-setup", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("c", 64)
	_, err = lab.S.BeginObjectAcquisition(setup.ID, 0, store.OwnedObject{LabID: claim.LabID, EngineID: claim.EngineID,
		Kind: "container", Locator: "atl_installer_fixture", Provenance: "created", Scope: "instance", OwnerID: "installer",
		Creation: "recorded-step", ConfigDigest: "approved"}, store.ObjectReference{OwnerType: "instance", OwnerID: "installer", Role: "runtime"})
	if err != nil {
		t.Fatal(err)
	}
	fake.Containers[id] = &testutil.FakeContainer{ID: id, Name: "atl_installer_fixture", Running: true, Networks: []string{"none"},
		Labels: map[string]string{engine.LabelManaged: "true", engine.LabelRole: "openclaw", engine.LabelApp: "installer", engine.LabelStep: "recorded-step"}}
	if err := lab.S.ObserveObjectAcquisition(setup.ID, 0, id, false); err != nil {
		t.Fatal(err)
	}
	if err := lab.S.FinishMaintenance(setup.ID, store.MaintenanceSucceeded, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	finish, err := lab.beginEffect()
	if err != nil {
		t.Fatal(err)
	}
	var response map[string]any
	header := map[string]string{"Idempotency-Key": "owner-stop"}
	if status := owner.do("POST", shutdownPath, struct{}{}, header, &response); status != 409 || response["code"] != "quit_busy" {
		t.Fatalf("active effect admitted Stop all: %d %v", status, response)
	}
	finish()
	fake.Fail = func(args []string) error {
		if args[0] == "kill" && args[len(args)-1] == id {
			return errors.New("signal dispatch outcome unavailable")
		}
		return nil
	}
	if status := owner.do("POST", shutdownPath, struct{}{}, header, &response); status != 202 {
		t.Fatalf("idle Stop all refused: %d %v", status, response)
	}
	attempt := response["id"].(string)
	statusPath := shutdownPath + "/" + attempt
	waitState := func(want string) {
		t.Helper()
		ctx, done := context.WithTimeout(t.Context(), 5*time.Second)
		defer done()
		for ctx.Err() == nil {
			if code := other.do("GET", statusPath, nil, nil, &response); code == 200 && response["state"] == want {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("did not reach %s: %v", want, response)
	}
	waitState(store.MaintenanceAttention)
	if status := other.do("POST", statusPath+"/wait", struct{}{}, map[string]string{"X-CSRF-Token": "wrong"}, &response); status != 403 {
		t.Fatalf("Wait bypassed CSRF: %d %v", status, response)
	}
	if status := other.do("POST", "/api/v1/settings", map[string]string{"search.enabled": "false"}, nil, &response); status != 409 || response["code"] != "maintenance_busy" {
		t.Fatalf("mutation was admitted during attention: %d %v", status, response)
	}
	if status := other.do("POST", statusPath+"/cancel", struct{}{}, nil, &response); status != 409 {
		t.Fatalf("unresolved signal released gate: %d %v", status, response)
	}
	if status := other.do("POST", shutdownPath, struct{}{}, header, &response); status != 202 || response["id"] != attempt {
		t.Fatalf("idempotent replay lost original attempt: %d %v", status, response)
	}
	fake.Containers[id].Running, fake.Containers[id].Exited = false, true
	if status := other.do("POST", statusPath+"/wait", struct{}{}, nil, &response); status != 202 {
		t.Fatalf("Wait refused the exact attempt: %d %v", status, response)
	}
	waitState(store.MaintenanceSucceeded)
	if fake.CallsWith("kill", "--signal", "SIGTERM", id) != 1 {
		t.Fatal("Wait repeated the signal")
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if done, err := lab.beginEffect(); err == nil {
			done()
			checkSchemaThreeForceStop(t, lab, fake, owner, other, id)
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("Stop all did not restore mutation admission")
}

func TestLeaveRunningObservesExactSurvivorsWithoutSendingSignals(t *testing.T) {
	t.Setenv("AILAB_HOME", t.TempDir())
	fake := testutil.NewFakeEngine()
	lab, err := newLab(Options{Engine: fake, NoHelperImage: true, Port: 4321}, store.Open)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lab.Close() })
	ctx := t.Context()
	claim, err := ownership.AcquireFresh(ctx, lab.Eng, lab.S)
	if err != nil {
		t.Fatal(err)
	}
	setup, err := lab.S.BeginBootstrapMaintenance("leave-fixture", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	const name = "atl_leave_fixture"
	id := strings.Repeat("d", 64)
	_, err = lab.S.BeginObjectAcquisition(setup.ID, 0, store.OwnedObject{LabID: claim.LabID, EngineID: claim.EngineID,
		Kind: "container", Locator: name, Provenance: "created", Scope: "app", OwnerID: "leave-fixture",
		Creation: "fixture-step", ConfigDigest: "approved"}, store.ObjectReference{OwnerType: "app", OwnerID: "leave-fixture", Role: "runtime"})
	if err != nil {
		t.Fatal(err)
	}
	if err := lab.S.ObserveObjectAcquisition(setup.ID, 0, id, false); err != nil {
		t.Fatal(err)
	}
	if err := lab.S.FinishMaintenance(setup.ID, store.MaintenanceSucceeded, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	fake.Containers[id] = &testutil.FakeContainer{ID: id, Name: name, Running: true, Networks: []string{"none"},
		Labels: map[string]string{engine.LabelManaged: "true", engine.LabelRole: "app", engine.LabelApp: "leave-fixture", engine.LabelStep: "fixture-step"}}
	if state, survivors := lab.observeLeaveSurvivors(ctx); state != "observed" || len(survivors) != 1 || survivors[0]["identity"] != id {
		t.Fatalf("expected the sole exact observed survivor: %s %+v", state, survivors)
	}
	if err := lab.S.SetSetting("shutdown.receipt", `{"mode":"leave_running","state":"accepted","stopped_all":false}`, -1); err != nil {
		t.Fatal(err)
	}
	if err := lab.recoverShutdown(ctx); err != nil {
		t.Fatal(err)
	}
	raw, _, err := lab.S.GetSetting("shutdown.receipt")
	var interrupted struct {
		State     string              `json:"state"`
		Survivors []map[string]string `json:"survivors"`
	}
	if err != nil || json.Unmarshal([]byte(raw), &interrupted) != nil || interrupted.State != "shutdown_interrupted" ||
		len(interrupted.Survivors) != 1 || interrupted.Survivors[0]["identity"] != id {
		t.Fatalf("interrupted Quit did not settle by observing its survivor: %q %v", raw, err)
	}
	fake.Down = true
	if state, survivors := lab.observeLeaveSurvivors(ctx); state != "unverified" || len(survivors) != 0 || fake.CallsWith("kill") != 0 {
		t.Fatalf("unavailable engine produced a stop effect or a verified receipt: %s %+v", state, survivors)
	}
}

func TestLeaveRunningRequiresReviewOfUnresolvedSessions(t *testing.T) {
	t.Setenv("AILAB_HOME", t.TempDir())
	fake := testutil.NewFakeEngine()
	lab, err := newLab(Options{Engine: fake, NoHelperImage: true, Port: 4321}, store.Open)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lab.Close() })
	owner := signInTestOwner(t, lab)
	const path = "/api/v1/quit"
	fake.Down = true
	browser := strings.Repeat("b", 64)
	lab.dmu().Lock()
	lab.disp.pending["private-app"] = &display{AppID: "private-app", Container: browser}
	lab.dmu().Unlock()
	var result struct {
		State     string             `json:"state"`
		Review    string             `json:"review"`
		Temporary []temporarySession `json:"temporary_sessions"`
	}
	leave := map[string]string{"mode": "leave_running"}
	if code := owner.do("POST", path, leave, nil, &result); code != 200 || result.State != "attention_required" || result.Review == "" ||
		len(result.Temporary) != 1 || result.Temporary[0].Identity != browser {
		t.Fatalf("unresolved browser was not shown before Quit: %d %+v", code, result)
	}
	select {
	case <-lab.shutdown.quit:
		t.Fatal("Quit closed before the owner confirmed the unresolved browser")
	default:
	}
	gws := lab.gw()
	gws.mu.Lock()
	gws.byID["private-app"] = &gateway{id: strings.Repeat("a", 64)}
	gws.mu.Unlock()
	leave["review"] = result.Review
	if code := owner.do("POST", path, leave, nil, &result); code != 200 || result.State != "attention_required" ||
		result.Review == leave["review"] || len(result.Temporary) != 2 {
		t.Fatalf("stale review accepted after the session set changed: %d %+v", code, result)
	}
	leave["review"] = result.Review
	if code := owner.do("POST", path, leave, nil, &result); code != 202 || result.State != "shutting_down" {
		t.Fatalf("current reviewed shutdown refused: %d %+v", code, result)
	}
	lab.stopAdmissions()
	lab.drainWork()
	raw, _, err := lab.S.GetSetting("shutdown.receipt")
	var saved struct {
		State      string             `json:"state"`
		StoppedAll bool               `json:"stopped_all"`
		Temporary  []temporarySession `json:"temporary_sessions"`
	}
	if err != nil || json.Unmarshal([]byte(raw), &saved) != nil || saved.State != "temporary_cleanup_unknown" ||
		saved.StoppedAll || len(saved.Temporary) != 2 || fake.CallsWith("kill") != 0 {
		t.Fatalf("incorrect incomplete-shutdown receipt: %q %v", raw, err)
	}
}

func checkSchemaThreeForceStop(t *testing.T, lab *Lab, fake *testutil.FakeEngine, owner, other *client, id string) {
	t.Helper()
	ctx := t.Context()
	fake.Fail = nil
	fake.Containers[id].Running, fake.Containers[id].Exited = true, false
	plan, err := lab.planShutdown(ctx, false)
	if err != nil || len(plan.Targets) != 1 {
		t.Fatalf("force test plan: %+v %v", plan, err)
	}
	attempt, err := lab.S.BeginStopAll("force-parent", []byte(`{"quit":false}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := lab.S.RecordShutdownPlan(attempt.ID, plan); err != nil {
		t.Fatal(err)
	}
	if err := lab.S.BeginShutdownSignal(attempt.ID, 0, plan.Targets[0], plan); err != nil {
		t.Fatal(err)
	}
	observed := store.ShutdownObservation{Outcome: "stop_incomplete", Signal: "SIGTERM"}
	if err := lab.S.ObserveShutdownEffect(attempt.ID, 0, observed); err != nil {
		t.Fatal(err)
	}
	if err := lab.finishShutdownAttempt(attempt.ID, stopAttemptResult{State: store.MaintenanceAttention,
		Targets: []stopAttemptTarget{{Identity: id, Name: plan.Targets[0].Name, Observed: observed}}}); err != nil {
		t.Fatal(err)
	}
	lab.shutdown.mu.Lock()
	lab.shutdown.maintenance = attempt.ID
	lab.shutdown.mu.Unlock()
	path := shutdownPath + "/" + attempt.ID
	var prepared struct {
		ID, Digest string
		Preview    store.ShutdownForcePreview
	}
	selection := map[string][]string{"targets": {id}}
	if code := owner.do("POST", path+"/force-preview", selection, nil, &prepared); code != 200 ||
		prepared.Preview.Warning != shutdownForceWarning || len(prepared.Preview.Targets) != 1 {
		t.Fatalf("force preview omitted the selected target or warning: %d %+v", code, prepared)
	}
	selectionBody := map[string]any{"action": "force_stop", "stop_attempt_id": attempt.ID, "item_ids": []string{id}}
	digest := prepared.Digest
	if code := owner.do("POST", maintenancePreviewPath, selectionBody, nil, &prepared); code != 200 ||
		prepared.Digest != digest || len(prepared.Preview.Targets) != 1 {
		t.Fatalf("documented Force preview did not bind the same selection: %d %+v", code, prepared)
	}
	confirm := path + "/force/" + prepared.ID
	header := map[string]string{"Idempotency-Key": "force"}
	if code := other.do("POST", confirm, map[string]string{"digest": "wrong"}, header, nil); code != 409 {
		t.Fatalf("changed Force approval returned %d", code)
	}
	if fake.CallsWith("kill", "--signal", "SIGKILL") != 0 {
		t.Fatal("preview or invalid approval caused a forced signal")
	}
	if code := other.do("POST", confirm, map[string]string{"digest": prepared.Digest}, header, nil); code != 202 {
		t.Fatalf("matching Force approval returned %d", code)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		m, err := lab.S.Maintenance(prepared.ID)
		if err == nil && m.State == store.MaintenanceSucceeded {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	receipt, ok, err := lab.S.ShutdownEffect(attempt.ID, 0)
	if err != nil || !ok || receipt.Outcome != "forced" || receipt.DataConsistency != "unverified" {
		t.Fatalf("force outcome not recorded: %+v %v", receipt, err)
	}
	if fake.CallsWith("kill", "--signal", "SIGKILL", id) != 1 || fake.CallsWith("rm", id) != 0 {
		t.Fatal("force requested a repeated signal or deletion")
	}
	m, err := lab.S.Maintenance(attempt.ID)
	if err != nil || m.State != store.MaintenanceAttention {
		t.Fatalf("Force automatically continued the parent shutdown: %+v %v", m, err)
	}
}

func TestDocumentedMaintenancePreviewAndExplicitStopAll(t *testing.T) {
	t.Setenv("AILAB_HOME", t.TempDir())
	fake := testutil.NewFakeEngine()
	lab, err := newLab(Options{Engine: fake, NoHelperImage: true, Port: 4321}, store.Open)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lab.Close() })
	if _, err := ownership.AcquireFresh(t.Context(), lab.Eng, lab.S); err != nil {
		t.Fatal(err)
	}
	owner := signInTestOwner(t, lab)
	var result map[string]any
	if code := owner.do("POST", "/api/v1/maintenance/preview", map[string]string{"action": "cleanup_unused"}, nil, &result); code != 200 || result["digest"] == nil {
		t.Fatalf("documented preview request failed: %d %v", code, result)
	}
	const legacyRef = "atl/helper:legacy-fixture"
	fake.Images[legacyRef] = "sha256:" + strings.Repeat("a", 64)
	legacy := map[string]any{"action": "cleanup_unused", "legacy_image_references": []string{legacyRef}}
	if code := owner.do("POST", maintenancePreviewPath, legacy, nil, &result); code != 200 ||
		result["action"] != ownership.LegacyCacheAction || !strings.Contains(fmt.Sprint(result["preview"]), legacyRef) {
		t.Fatalf("documented cleanup did not preview the legacy selection: %d %v", code, result)
	}
	approval := map[string]any{"id": result["id"], "digest": result["digest"]}
	if code := owner.do("POST", maintenancePath+"/cleanup_unused/confirm", approval, map[string]string{"Idempotency-Key": "legacy"}, &result); code != 409 || !strings.Contains(fmt.Sprint(result), "acknowledgement_required") || fake.CallsWith("image", "rm") != 0 {
		t.Fatalf("legacy preview bypassed loss acknowledgement: %d", code)
	}
	for _, invalid := range []map[string]any{
		{"action": "remove_lab"},
		{"action": "remove_lab", "delete_managed_data": false, "delete_data": true},
	} {
		if code := owner.do("POST", maintenancePreviewPath, invalid, nil, nil); code != 400 {
			t.Fatalf("invalid deletion consent returned %d", code)
		}
	}
	result = nil
	if code := owner.do("POST", "/api/v1/quit", map[string]string{"mode": "stop_all"}, map[string]string{"Idempotency-Key": "explicit-stop-all"}, &result); code != 202 || result["id"] == nil {
		t.Fatalf("explicit stop_all request failed: %d %v", code, result)
	}
}
