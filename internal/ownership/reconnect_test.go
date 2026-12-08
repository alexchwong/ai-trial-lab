package ownership

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

func TestReconnectPreservesLabIdentityAcrossEngineRebindAndReset(t *testing.T) {
	ctx := t.Context()
	s := claimStore(t)
	d := &testDaemon{id: "engine-original"}
	e := engine.Engine{R: d}
	original, err := AcquireFresh(ctx, e, s)
	if err != nil {
		t.Fatal(err)
	}
	d.id = "engine-rebound"
	m, preview, err := PreviewReconnect(ctx, e, s)
	if err != nil || preview.Action != "rebind_matching_claim" || preview.LabID != original.LabID || d.creates != 1 {
		t.Fatalf("preview rebind: %+v %v", preview, err)
	}
	if strings.Contains(string(m.Preview), d.marker["Labels"].(map[string]string)["atl.claim"]) {
		t.Fatal("reconnect preview exposed the claim token")
	}
	completed, err := ConfirmReconnect(ctx, e, s, m.ID, m.Digest, "rebind", false)
	if err != nil || completed.State != store.MaintenanceSucceeded || d.creates != 1 {
		t.Fatalf("matching marker was replaced or reconnect failed: %+v %v", completed, err)
	}
	if current, err := VerifyEstablished(ctx, e, s); err != nil || current.LabID != original.LabID || current.EngineID != d.id {
		t.Fatalf("engine was not rebound to the same lab: %+v %v", current, err)
	}
	if replay, err := ConfirmReconnect(ctx, e, s, m.ID, m.Digest, "rebind", false); err != nil || replay.State != store.MaintenanceSucceeded || d.creates != 1 {
		t.Fatalf("replay ran a new effect: %+v %v", replay, err)
	}
	d.id, d.marker = "engine-fresh", nil
	m, preview, err = PreviewReconnect(ctx, e, s)
	if err != nil || preview.Action != "acknowledge_engine_reset" || d.creates != 1 {
		t.Fatalf("preview reset: %+v %v", preview, err)
	}
	if _, err := ConfirmReconnect(ctx, e, s, m.ID, m.Digest, "reset", false); !errors.Is(err, store.ErrMaintenancePreview) {
		t.Fatalf("reset acknowledgement was bypassed: %v", err)
	}
	if _, err := ConfirmReconnect(ctx, e, s, m.ID, m.Digest, "reset", true); err != nil || d.creates != 2 {
		t.Fatalf("acknowledged reset did not recreate the same claim: %v", err)
	}
	if current, err := VerifyEstablished(ctx, e, s); err != nil || current.LabID != original.LabID || current.EngineID != d.id {
		t.Fatalf("reset minted a different lab binding: %+v %v", current, err)
	}
}

type reconnectTestDaemon struct {
	*testDaemon
	foreign     bool
	containerID string
}

func (d *reconnectTestDaemon) Run(ctx context.Context, input []byte, args ...string) ([]byte, []byte, error) {
	if d.foreign && args[0] == "network" && args[1] == "ls" {
		return []byte(strings.Repeat("a", 64) + "|atl_foreign\n"), nil, nil
	}
	if d.containerID != "" {
		switch args[0] {
		case "container":
			if args[len(args)-1] == d.containerID {
				return []byte(fmt.Sprintf(`[{"Id":%q,"Name":"/atl_runtime","Config":{"Labels":{"atl.managed":"true","atl.operation":"historical-operation"}},"State":{"Status":"exited"}}]`, d.containerID)), nil, nil
			}
		case "ps":
			if strings.Contains(args[len(args)-1], ".Names") {
				return []byte(d.containerID + "|atl_runtime|true\n"), nil, nil
			}
		}
	}
	return d.testDaemon.Run(ctx, input, args...)
}

func TestMissingMarkerCanBeRecreatedWithExactRecordedContainer(t *testing.T) {
	ctx := t.Context()
	s := claimStore(t)
	d := &reconnectTestDaemon{testDaemon: &testDaemon{id: "engine"}}
	e := engine.Engine{R: d}
	claim, err := AcquireFresh(ctx, e, s)
	if err != nil {
		t.Fatal(err)
	}
	setup, err := s.BeginBootstrapMaintenance("setup", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	d.containerID = strings.Repeat("a", 64)
	_, err = s.BeginObjectAcquisition(setup.ID, 0, store.OwnedObject{LabID: claim.LabID, EngineID: claim.EngineID,
		Kind: "container", Locator: "atl_runtime", Scope: "app", OwnerID: "app", Provenance: "created",
		Creation: "historical-operation", ConfigDigest: "locked"}, store.ObjectReference{OwnerType: "app", OwnerID: "app", Role: "runtime"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ObserveObjectAcquisition(setup.ID, 0, d.containerID, false); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishMaintenance(setup.ID, store.MaintenanceSucceeded, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	d.marker = nil
	m, p, err := PreviewReconnect(ctx, e, s)
	if err != nil || p.Action != "recreate_proven_claim" || len(p.Objects) != 1 {
		t.Fatalf("preserved runtime failed to corroborate reconnect: %+v %v", p, err)
	}
	if _, err := ConfirmReconnect(ctx, e, s, m.ID, m.Digest, "recover-marker", false); err != nil || d.creates != 2 {
		t.Fatalf("recorded marker recreation failed: %v", err)
	}
}

func TestReconnectRefusesChangedInventoryBeforeAnyEngineEffect(t *testing.T) {
	ctx := t.Context()
	s := claimStore(t)
	d := &reconnectTestDaemon{testDaemon: &testDaemon{id: "original"}}
	e := engine.Engine{R: d}
	if _, err := AcquireFresh(ctx, e, s); err != nil {
		t.Fatal(err)
	}
	d.id, d.marker = "new", nil
	m, _, err := PreviewReconnect(ctx, e, s)
	if err != nil {
		t.Fatal(err)
	}
	d.foreign = true
	if _, err := ConfirmReconnect(ctx, e, s, m.ID, m.Digest, "reset", true); !errors.Is(err, ErrReconnectEvidence) {
		t.Fatalf("foreign inventory did not invalidate the preview: %v", err)
	}
	if d.creates != 1 || d.marker != nil {
		t.Fatal("changed inventory caused a daemon mutation")
	}
	if _, _, err := PreviewReconnect(ctx, e, s); !errors.Is(err, ErrReconnectEvidence) {
		t.Fatalf("foreign ATL resource did not block a new preview: %v", err)
	}
}

func TestReconnectAfterMarkerCreationObservesWithoutReplaying(t *testing.T) {
	ctx := t.Context()
	s := claimStore(t)
	d := &reconnectTestDaemon{testDaemon: &testDaemon{id: "original"}}
	e := engine.Engine{R: d}
	claim, err := AcquireFresh(ctx, e, s)
	if err != nil {
		t.Fatal(err)
	}
	d.id, d.marker = "reset", nil
	m, _, err := PreviewReconnect(ctx, e, s)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.DB.Exec(`CREATE TRIGGER cut_reconnect_receipt BEFORE UPDATE ON maintenance
WHEN NEW.action='reconnect_lab' AND NEW.state='succeeded' BEGIN SELECT RAISE(ABORT,'lost receipt'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := ConfirmReconnect(ctx, e, s, m.ID, m.Digest, "reset", true); err == nil || d.creates != 2 {
		t.Fatalf("wanted an interrupted observed marker creation: %v, creates=%d", err, d.creates)
	}
	if _, _, err := s.DB.Exec(`DROP TRIGGER cut_reconnect_receipt`); err != nil {
		t.Fatal(err)
	}
	m, err = s.Maintenance(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	d.foreign = true
	if err := ObserveInterruptedReconnect(ctx, e, s, m); !errors.Is(err, ErrReconnectEvidence) || d.creates != 2 {
		t.Fatalf("interruption accepted unexplained objects: %v", err)
	}
	d.foreign = false
	if err := ObserveInterruptedReconnect(ctx, e, s, m); err != nil || d.creates != 2 {
		t.Fatalf("observation failed or recreated the claim: %v, creates=%d", err, d.creates)
	}
	if current, err := VerifyEstablished(ctx, e, s); err != nil || current.LabID != claim.LabID || current.EngineID != d.id {
		t.Fatalf("expected original lab on verified selected engine: %+v %v", current, err)
	}
}
