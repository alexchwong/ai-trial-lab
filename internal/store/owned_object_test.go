package store

import (
	"errors"
	"testing"
)

func TestCacheMaintenanceProtectsLiveBorrowedAndChangedObjects(t *testing.T) {
	s := openMaintenanceStore(t)
	bootstrap, err := s.BeginBootstrapMaintenance("setup", []byte(`{"approved":true}`))
	if err != nil || !bootstrap.Acquired {
		t.Fatalf("admit setup: %+v %v", bootstrap, err)
	}
	ref := ObjectReference{OwnerType: "bootstrap", OwnerID: bootstrap.ID, Role: "attempt"}
	makeImage := func(seq int, name, origin string) OwnedObject {
		t.Helper()
		object, err := s.BeginObjectAcquisition(bootstrap.ID, seq, OwnedObject{LabID: "lab", EngineID: "engine", Kind: "image_ref",
			Locator: name, Provenance: origin, Scope: "setup", OwnerID: bootstrap.ID, ConfigDigest: "locked-configuration"}, ref)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.ObserveObjectAcquisition(bootstrap.ID, seq, "sha256:"+name, false); err != nil {
			t.Fatal(err)
		}
		object.Revision++
		return object
	}
	unused := makeImage(1, "unused", "created")
	live := makeImage(2, "live", "created")
	borrowed := makeImage(3, "borrowed", "borrowed")
	changed := makeImage(4, "changed", "created")
	if err := s.FinishMaintenance(bootstrap.ID, MaintenanceSucceeded, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	for _, obj := range []OwnedObject{unused, borrowed, changed} {
		if err := s.UpdateObjectReference(obj.ID, obj.Revision, ref, false); err != nil {
			t.Fatal(err)
		}
	}
	preview, err := s.CreateCacheCleanupPreview("lab")
	if err != nil {
		t.Fatal(err)
	}
	candidates, err := s.UnusedCacheObjects("lab")
	if err != nil || len(candidates) != 2 {
		t.Fatalf("unexpected cache preview: %+v %v", candidates, err)
	}
	if err := s.UpdateObjectReference(changed.ID, changed.Revision+1, ref, true); err != nil {
		t.Fatal(err)
	}
	admitted, err := s.ConfirmMaintenance(preview.ID, preview.Digest, "cleanup", 0)
	if err != nil || !admitted.Acquired {
		t.Fatalf("confirm preview: %+v %v", admitted, err)
	}
	for _, object := range []OwnedObject{borrowed, live} {
		if _, err := s.ReserveUnusedCacheObject(preview.ID, 0, object.ID); !errors.Is(err, ErrMaintenancePreview) {
			t.Fatalf("target outside preview accepted: %+v %v", object, err)
		}
	}
	if _, err := s.ReserveUnusedCacheObject(preview.ID, 0, changed.ID); !errors.Is(err, ErrOwnershipChanged) {
		t.Fatalf("changed target accepted: %v", err)
	}
	reserved, err := s.ReserveUnusedCacheObject(preview.ID, 0, unused.ID)
	if err != nil || reserved.State != "removing" {
		t.Fatalf("eligible target was not reserved: %+v %v", reserved, err)
	}
	if err := s.UpdateObjectReference(unused.ID, reserved.Revision, ref, true); !errors.Is(err, ErrOwnershipChanged) {
		t.Fatalf("target under removal acquired a live reference: %v", err)
	}
	if err := s.ObserveCacheRemoval(preview.ID, 0, "unresolved"); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishMaintenance(preview.ID, MaintenanceCancelled, []byte(`{}`)); !errors.Is(err, ErrMaintenanceUnreconciled) {
		t.Fatalf("unobserved effect released its gate: %v", err)
	}
	if err := s.ObserveCacheRemoval(preview.ID, 0, "absent"); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishMaintenance(preview.ID, MaintenanceSucceeded, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
}
