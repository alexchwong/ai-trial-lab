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
