package ownership

import (
	"context"
	"errors"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

type retirementFixture struct {
	*testDaemon
	hold     bool
	removals int
}

func (d *retirementFixture) Run(ctx context.Context, body []byte, args ...string) ([]byte, []byte, error) {
	if len(args) == 3 && args[0] == "volume" && args[1] == "rm" && args[2] == engine.LabOwnerVolume {
		if d.hold {
			return nil, nil, errors.New("fixture paused before marker removal")
		}
		d.removals++
		d.marker = nil
		return []byte(engine.LabOwnerVolume), nil, nil
	}
	return d.testDaemon.Run(ctx, body, args...)
}

func TestRetirementRetryRequiresNewApprovalOfExactMarker(t *testing.T) {
	ctx := t.Context()
	s := claimStore(t)
	d := &retirementFixture{testDaemon: &testDaemon{id: "retirement-fixture"}, hold: true}
	e := engine.Engine{R: d}
	if _, err := AcquireFresh(ctx, e, s); err != nil {
		t.Fatal(err)
	}
	parent, err := s.CreateMaintenancePreview("remove_lab", "", 0, []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConfirmMaintenance(parent.ID, parent.Digest, "retire", 0); err != nil {
		t.Fatal(err)
	}
	if err := RetireLab(ctx, e, s, parent.ID, 0, []byte(`{"retired":true}`)); err == nil {
		t.Fatal("fixture failed to pause before marker removal")
	}
	d.hold = false
	if status, err := ObserveLabRetirement(ctx, e, s); err != nil || status != "pending" || d.removals != 0 {
		t.Fatalf("observation reissued marker removal: %q %v %d", status, err, d.removals)
	}
	if err := s.FinishMaintenance(parent.ID, store.MaintenanceAttention, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	preview, err := PreviewRetirementRetry(ctx, e, s, parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	child, err := s.ConfirmMaintenance(preview.ID, preview.Digest, "stale-marker", 0)
	if err != nil || !child.Acquired {
		t.Fatalf("could not bind marker approval: %+v %v", child, err)
	}
	d.marker["CreatedAt"] = "replacement"
	if err := RunRetirementRetry(ctx, e, s, child); !errors.Is(err, ErrReconnectEvidence) || d.removals != 0 {
		t.Fatalf("stale confirmation had an engine effect: %v %d", err, d.removals)
	}
	d.marker["CreatedAt"] = "initial"
	preview, err = PreviewRetirementRetry(ctx, e, s, parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	child, err = s.ConfirmMaintenance(preview.ID, preview.Digest, "exact-marker", 0)
	if err != nil || !child.Acquired {
		t.Fatalf("could not authorize exact marker retry: %+v %v", child, err)
	}
	if err := RunRetirementRetry(ctx, e, s, child); err != nil || d.removals != 1 || d.marker != nil {
		t.Fatalf("confirmed retry did not retire the exact marker: %v %d", err, d.removals)
	}
	for _, id := range []string{parent.ID, child.ID} {
		m, err := s.Maintenance(id)
		if err != nil || m.State != store.MaintenanceSucceeded {
			t.Fatalf("retirement receipt did not close: %+v %v", m, err)
		}
	}
}

func TestFreshLabRecoversMarkerAfterReceiptFailure(t *testing.T) {
	ctx := t.Context()
	s := claimStore(t)
	d := &retirementFixture{testDaemon: &testDaemon{id: "fresh-fixture"}}
	e := engine.Engine{R: d}
	old, err := AcquireFresh(ctx, e, s)
	if err != nil {
		t.Fatal(err)
	}
	retire, err := s.CreateMaintenancePreview("remove_lab", "", 0, []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConfirmMaintenance(retire.ID, retire.Digest, "retire", 0); err != nil {
		t.Fatal(err)
	}
	if err := RetireLab(ctx, e, s, retire.ID, 0, []byte(`{"retired":true}`)); err != nil {
		t.Fatal(err)
	}
	fresh, _, err := PreviewFreshLab(ctx, e, s)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DB.Script(`CREATE TRIGGER interrupt_start AFTER UPDATE ON maintenance
WHEN NEW.action='start_new_lab' AND NEW.state='succeeded'
BEGIN SELECT RAISE(ABORT, 'simulated interruption'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := ConfirmFreshLab(ctx, e, s, fresh.ID, fresh.Digest, "fresh"); err == nil || d.marker == nil {
		t.Fatal("fixture did not interrupt the receipt after marker creation")
	}
	if err := s.DB.Script("DROP TRIGGER interrupt_start"); err != nil {
		t.Fatal(err)
	}
	attempt, err := s.ActiveMaintenance()
	if err != nil || attempt.ID != fresh.ID {
		t.Fatalf("lost interrupted attempt: %+v %v", attempt, err)
	}
	marker := d.marker
	d.marker = nil
	creates := d.creates
	if err := ObserveInterruptedFreshLab(ctx, e, s, attempt); err == nil || d.creates != creates {
		t.Fatal("recovery replayed an absent marker")
	}
	d.marker = marker
	if err := ObserveInterruptedFreshLab(ctx, e, s, attempt); err != nil {
		t.Fatal(err)
	}
	claim, err := VerifyEstablished(ctx, e, s)
	if err != nil || claim.LabID == old.LabID || d.creates != creates {
		t.Fatalf("expected new established claim without replay: %+v %v", claim, err)
	}
}
