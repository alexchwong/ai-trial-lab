package atl

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/ownership"
	"github.com/alexchwong/ai-trial-lab/internal/store"
	"github.com/alexchwong/ai-trial-lab/internal/testutil"
)

func TestShutdownWaitObservesPreviousWriterAndKeepsInterruptedOperation(t *testing.T) {
	ctx := t.Context()
	s, err := store.Open(filepath.Join(t.TempDir(), "config", "atl.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	fake := testutil.NewFakeEngine()
	e := engine.Engine{R: fake}
	claim, err := ownership.AcquireFresh(ctx, e, s)
	if err != nil {
		t.Fatal(err)
	}
	lab := &Lab{S: s, Eng: e}
	setup, err := s.BeginBootstrapMaintenance("setup", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	now := store.Now()
	if _, _, err := s.DB.Exec(`INSERT INTO app(id,name,target_json,management_kind,state,created_at,updated_at)
VALUES('consumer','Consumer','{}','managed','installing',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.DB.Exec(`INSERT INTO operation(id,app_id,action,state,request_sha256,request_json,recovery_json,created_at,updated_at)
VALUES('installation','consumer','update','interrupted','request','{}','{"previous_result":"kept"}',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	fixture := func(seq int, name, id string) store.ShutdownTarget {
		t.Helper()
		o, err := s.BeginObjectAcquisition(setup.ID, seq, store.OwnedObject{Kind: "container", Locator: name, LabID: claim.LabID,
			EngineID: claim.EngineID, Scope: "app", OwnerID: name, Provenance: "created", Creation: "step", ConfigDigest: "approved"},
			store.ObjectReference{OwnerType: "app", OwnerID: name, Role: "runtime"})
		if err != nil {
			t.Fatal(err)
		}
		fake.Containers[id] = &testutil.FakeContainer{ID: id, Name: name, Running: true, Networks: []string{"none"},
			Labels: map[string]string{engine.LabelManaged: "true"}}
		if err := s.ObserveObjectAcquisition(setup.ID, seq, id, false); err != nil {
			t.Fatal(err)
		}
		return store.ShutdownTarget{ObjectID: o.ID, Identity: id, Name: name}
	}
	consumer := fixture(0, "atl_consumer", strings.Repeat("a", 64))
	provider := fixture(1, "atl_provider", strings.Repeat("b", 64))
	consumer.Providers = []string{provider.ObjectID}
	consumer.InterruptedOp = "installation"
	if err := s.FinishMaintenance(setup.ID, store.MaintenanceSucceeded, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	fake.Fail = func(args []string) error {
		if args[0] == "kill" && args[len(args)-1] == consumer.Identity {
			return errors.New("signal dispatch unconfirmed")
		}
		return nil
	}
	attempt, err := s.BeginStopAll("stop", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordShutdownPlan(attempt.ID, store.ShutdownPlan{Engine: claim.EngineID, Lab: claim.LabID, Quit: true,
		Targets: []store.ShutdownTarget{consumer, provider}}); err != nil {
		t.Fatal(err)
	}
	first, err := lab.runShutdownAttempt(ctx, attempt.ID)
	if err != nil || first.State != store.MaintenanceAttention || first.Targets[0].Observed.Outcome != "stop_outcome_unknown" ||
		first.Targets[1].Observed.Outcome != "not_yet_stopped" || !fake.Containers[provider.Identity].Running {
		t.Fatalf("unconfirmed consumer did not protect its provider: %+v %v", first, err)
	}
	fake.Containers[consumer.Identity].Running, fake.Containers[consumer.Identity].Exited = false, true
	if err := s.BeginShutdownWait(attempt.ID); err != nil {
		t.Fatal(err)
	}
	last, err := lab.runShutdownAttempt(ctx, attempt.ID)
	if err != nil || last.State != store.MaintenanceSucceeded || !last.Quit || fake.Containers[provider.Identity].Running {
		t.Fatalf("observed consumer exit did not advance to the provider: %+v %v", last, err)
	}
	if fake.CallsWith("kill", "--signal", "SIGTERM", consumer.Identity) != 1 {
		t.Fatal("Wait repeated the original signal")
	}
	row, err := s.DB.QueryRow("SELECT state,recovery_json FROM operation WHERE id='installation'")
	if err != nil || row.Str("state") != "interrupted" || !strings.Contains(row.Str("recovery_json"), "previous_result") ||
		!strings.Contains(row.Str("recovery_json"), consumer.Identity) {
		t.Fatalf("shutdown consumed or lost the interrupted operation: %v, %v", row, err)
	}
}
