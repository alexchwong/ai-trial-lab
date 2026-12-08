package store

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func openMaintenanceStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "atlas.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestMaintenanceConfirmConsumesOnlyMatchingPreview(t *testing.T) {
	s := openMaintenanceStore(t)
	p, err := s.CreateMaintenancePreview("remove_lab", "", 3, []byte(`{"targets":["observed"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConfirmMaintenance(p.ID, p.Digest, "one", 4); !errors.Is(err, ErrMaintenancePreview) {
		t.Fatalf("stale inventory accepted: %v", err)
	}
	if _, err := s.ConfirmMaintenance(p.ID, "wrong", "one", 3); !errors.Is(err, ErrMaintenancePreview) {
		t.Fatalf("wrong digest accepted: %v", err)
	}
	accepted, err := s.ConfirmMaintenance(p.ID, p.Digest, "one", 3)
	if err != nil || !accepted.Acquired || accepted.ID != p.ID || accepted.State != MaintenanceRunning {
		t.Fatalf("matching confirmation: %+v, %v", accepted, err)
	}
	if _, err := s.ConfirmMaintenance(p.ID, p.Digest, "two", 3); !errors.Is(err, ErrMaintenancePreview) {
		t.Fatalf("consumed preview accepted: %v", err)
	}
	if _, err := s.ConfirmMaintenance(p.ID, "different", "one", 3); !errors.Is(err, ErrMaintenanceIdempotency) {
		t.Fatalf("changed idempotent request accepted: %v", err)
	}
	if err := s.FinishMaintenance(p.ID, MaintenanceSucceeded, []byte(`{"complete":true}`)); err != nil {
		t.Fatal(err)
	}
	result, err := s.ConfirmMaintenance(p.ID, p.Digest, "one", 4)
	if err != nil || result.Acquired || result.State != MaintenanceSucceeded || result.Result != `{"complete":true}` {
		t.Fatalf("replay did not return durable result: %+v, %v", result, err)
	}
	p, err = s.CreateMaintenancePreview("cleanup_unused", "", 4, []byte(`[]`))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.DB.Exec("UPDATE maintenance SET preview_expires_at=? WHERE id=?", time.Now().Add(-time.Second).Format(time.RFC3339), p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConfirmMaintenance(p.ID, p.Digest, "two", 4); !errors.Is(err, ErrMaintenancePreview) {
		t.Fatalf("expired preview accepted: %v", err)
	}
}

func TestMaintenanceContinuationDoesNotReleaseParentGate(t *testing.T) {
	s := openMaintenanceStore(t)
	parent, err := s.BeginStopAll("stop", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	effect := MaintenanceEffect{Kind: "container", Name: "observed", Identity: "id-1", Action: "stop"}
	if err := s.BeginMaintenanceEffect(parent.ID, 0, effect); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishMaintenance(parent.ID, MaintenanceCancelled, []byte(`{}`)); !errors.Is(err, ErrMaintenanceUnreconciled) {
		t.Fatalf("cancel released unresolved gate: %v", err)
	}
	if err := s.FinishMaintenance(parent.ID, MaintenanceAttention, []byte(`{"stop":"unknown"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginStopAll("different", []byte(`{}`)); !errors.Is(err, ErrMaintenanceBusy) {
		t.Fatalf("concurrent lab operation admitted: %v", err)
	}
	preview, err := s.CreateMaintenancePreview("force_stop", parent.ID, 1, []byte(`{"targets":["id-1"]}`))
	if err != nil {
		t.Fatal(err)
	}
	force, err := s.ConfirmMaintenance(preview.ID, preview.Digest, "force", 1)
	if err != nil || force.ParentID != parent.ID {
		t.Fatalf("continuation refused: %+v, %v", force, err)
	}
	if err := s.ObserveMaintenanceEffect(parent.ID, 0, "done", "observed stopped"); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishMaintenance(parent.ID, MaintenanceSucceeded, []byte(`{}`)); !errors.Is(err, ErrMaintenanceUnreconciled) {
		t.Fatalf("parent released before child had a durable result: %v", err)
	}
	if err := s.FinishMaintenance(force.ID, MaintenanceSucceeded, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginStopAll("another", []byte(`{}`)); !errors.Is(err, ErrMaintenanceBusy) {
		t.Fatalf("child released its parent gate: %v", err)
	}
	if err := s.FinishMaintenance(parent.ID, MaintenanceSucceeded, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginStopAll("next", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
}

func TestMaintenanceReservationSerializesCompetingWorkers(t *testing.T) {
	s := openMaintenanceStore(t)
	start := make(chan struct{})
	res := make(chan error, 2)
	var done sync.WaitGroup
	for _, key := range []string{"left", "right"} {
		done.Add(1)
		go func() {
			defer done.Done()
			<-start
			_, err := s.BeginStopAll(key, []byte(`{}`))
			res <- err
		}()
	}
	close(start)
	done.Wait()
	close(res)
	winners := 0
	for err := range res {
		if err == nil {
			winners++
		} else if !errors.Is(err, ErrMaintenanceBusy) {
			t.Fatal(err)
		}
	}
	if winners != 1 {
		t.Fatalf("expected one live worker admission, got %d", winners)
	}
}

func TestRemainingCleanupCannotSupersedeAnUnresolvedEffect(t *testing.T) {
	s := openMaintenanceStore(t)
	parent, err := s.CreateMaintenancePreview("cleanup_unused", "", 0, []byte(`[]`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConfirmMaintenance(parent.ID, parent.Digest, "cleanup", 0); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginMaintenanceEffect(parent.ID, 0, MaintenanceEffect{Kind: "image_ref", Name: "old", Identity: "observed", Action: "remove"}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishMaintenance(parent.ID, MaintenanceAttention, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	retry, err := s.CreateMaintenancePreview("cleanup_unused", parent.ID, 0, []byte(`[]`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConfirmMaintenance(retry.ID, retry.Digest, "retry", 0); !errors.Is(err, ErrMaintenanceUnreconciled) {
		t.Fatalf("retry admitted while an issued effect was still uncertain: %v", err)
	}
	if m, err := s.ActiveMaintenance(); err != nil || m.ID != parent.ID {
		t.Fatalf("refused retry disturbed the parent gate: %+v %v", m, err)
	}
	if err := s.ObserveMaintenanceEffect(parent.ID, 0, "done", "observed absent"); err != nil {
		t.Fatal(err)
	}
	if admitted, err := s.ConfirmMaintenance(retry.ID, retry.Digest, "retry", 0); err != nil || !admitted.Acquired {
		t.Fatalf("settled attempt could not hand off its gate: %+v %v", admitted, err)
	}
	if m, err := s.ActiveMaintenance(); err != nil || m.ID != retry.ID || m.ParentID != parent.ID {
		t.Fatalf("gate or parent evidence was lost after confirmation: %+v %v", m, err)
	}
}
