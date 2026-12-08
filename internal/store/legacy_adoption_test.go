package store

import (
	"errors"
	"testing"
)

func TestLegacyEvidenceKeepsBorrowedImageAndRefusesReplacementByName(t *testing.T) {
	s := openMaintenanceStore(t)
	m, err := s.BeginLegacyReconciliation("adopt", []byte(`{}`))
	if err != nil || !m.Acquired {
		t.Fatalf("admission: %+v %v", m, err)
	}
	ref := ObjectReference{OwnerType: "app", OwnerID: "app", Role: "runtime"}
	container := OwnedObject{LabID: "lab", EngineID: "daemon", Kind: "container", Locator: "atl_app", Identity: "container-id",
		Creation: "operation", ConfigDigest: "configuration", OwnerID: "app", Scope: "app", Provenance: "legacy_verified"}
	image := OwnedObject{LabID: "lab", EngineID: "daemon", Kind: "image_ref", Locator: "app@sha256:original", Identity: "image-id",
		ConfigDigest: "image", OwnerID: "app", Scope: "app", Provenance: "borrowed"}
	if err := s.RecordLegacyEvidence(m.ID, []LegacyObjectEvidence{{Object: container, Reference: ref}, {Object: image, Reference: ref}}); err != nil {
		t.Fatal(err)
	}
	container.Identity = "foreign-replacement"
	if err := s.RecordLegacyEvidence(m.ID, []LegacyObjectEvidence{{Object: container, Reference: ref}}); !errors.Is(err, ErrOwnershipChanged) {
		t.Fatalf("replaced legacy identity was adopted: %v", err)
	}
	objects, err := s.OwnedObjects("lab")
	if err != nil || len(objects) != 2 || objects[0].Identity != "container-id" || objects[1].Provenance != "borrowed" {
		t.Fatalf("incorrect adopted inventory: %+v %v", objects, err)
	}
	if err := s.UpdateObjectReference(objects[1].ID, objects[1].Revision, ref, false); err != nil {
		t.Fatal(err)
	}
	if cache, err := s.UnusedCacheObjects("lab"); err != nil || len(cache) != 0 {
		t.Fatalf("borrowed legacy image became eligible for cleanup: %+v %v", cache, err)
	}
}
