package store

import (
	"encoding/json"
	"errors"

	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
)

type LegacyObjectEvidence struct {
	Object         OwnedObject
	Reference      ObjectReference
	RuntimeLocator string
}

// RecordLegacyEvidence publishes only corroborated legacy identities. A caller
// can add a compatible reference to the same record, but cannot replace a
// differing or unresolved generation by locator.
func (s *Store) RecordLegacyEvidence(maintenanceID string, evidence []LegacyObjectEvidence) error {
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		if _, err := tx.QueryRow("SELECT id FROM maintenance WHERE id=? AND action='legacy_reconcile' AND state='running'", maintenanceID); err != nil {
			return err
		}
		return recordLegacyObjects(tx, maintenanceID, evidence)
	})
}

// RecordMigrationAdoption saves ownership and the preservation report before
// any claim marker creation. A restart can re-observe the same exact rows.
func (s *Store) RecordMigrationAdoption(lab, snapshot string, evidence []LegacyObjectEvidence, report []byte) error {
	if lab == "" || snapshot == "" || !json.Valid(report) {
		return ErrOwnershipChanged
	}
	id, now := "legacy_migration_"+lab, Now()
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		if _, _, err := tx.Exec(`INSERT INTO maintenance(id,action,state,request_sha256,result_json,created_at,updated_at)
VALUES(?,'legacy_reconcile','succeeded',?,?,?,?) ON CONFLICT(id) DO NOTHING`, id, snapshot, string(report), now, now); err != nil {
			return err
		}
		stored, err := tx.QueryRow(`SELECT request_sha256,result_json FROM maintenance WHERE id=? AND action='legacy_reconcile'`, id)
		if err != nil || stored.Str("request_sha256") != snapshot || stored.Str("result_json") != string(report) {
			return ErrOwnershipChanged
		}
		return recordLegacyObjects(tx, id, evidence)
	})
}

func recordLegacyObjects(tx *sqlite.Tx, maintenance string, evidence []LegacyObjectEvidence) error {
	for _, observed := range evidence {
		if err := recordLegacyObject(tx, maintenance, observed); err != nil {
			return err
		}
	}
	for _, observed := range evidence {
		if observed.RuntimeLocator == "" {
			continue
		}
		o := observed.Object
		linked, err := tx.QueryRow(`SELECT o.id AS object_id,c.id AS runtime_id FROM owned_object o JOIN owned_object c ON c.lab_id=o.lab_id AND c.engine_id=o.engine_id
WHERE o.lab_id=? AND o.engine_id=? AND o.kind=? AND o.locator=? AND o.state='present'
AND c.kind='container' AND c.locator=? AND c.state='present'`, o.LabID, o.EngineID, o.Kind, o.Locator, observed.RuntimeLocator)
		if err != nil {
			return err
		}
		if err := setObjectReference(tx, linked.Str("object_id"), ObjectReference{OwnerType: "container", OwnerID: linked.Str("runtime_id"), Role: "runtime"}, "active"); err != nil {
			return err
		}
	}
	return nil
}

func recordLegacyObject(tx *sqlite.Tx, maintenanceID string, observed LegacyObjectEvidence) error {
	o := observed.Object
	if o.LabID == "" || o.EngineID == "" || o.Locator == "" || o.Identity == "" || o.ConfigDigest == "" ||
		o.Scope == "" || o.OwnerID == "" {
		return ErrOwnershipChanged
	}
	switch o.Kind {
	case "container", "volume", "network":
		if o.Creation == "" || o.Provenance != "legacy_verified" {
			return ErrOwnershipChanged
		}
	case "image_ref":
		if o.Provenance != "borrowed" {
			return ErrOwnershipChanged
		}
	default:
		return ErrOwnershipChanged
	}
	now := Now()
	p, err := tx.QueryRow(`SELECT * FROM owned_object WHERE lab_id=? AND engine_id=? AND kind=? AND locator=? AND state<>'absent'`,
		o.LabID, o.EngineID, o.Kind, o.Locator)
	if err == nil {
		if p.Str("state") != "present" || p.Str("observed_identity") != o.Identity || p.Str("creation_token") != o.Creation ||
			p.Str("expected_config_digest") != o.ConfigDigest || p.Str("provenance") != o.Provenance {
			return ErrOwnershipChanged
		}
		o.ID = p.Str("id")
		if _, _, err := tx.Exec("UPDATE owned_object SET revision=revision+1,updated_at=? WHERE id=?", now, o.ID); err != nil {
			return err
		}
	} else if !errors.Is(err, sqlite.ErrNoRows) {
		return err
	} else {
		o.ID = NewID("obj")
		if _, _, err := tx.Exec(`INSERT INTO owned_object(id,lab_id,engine_id,kind,locator,creation_token,observed_identity,
provenance,state,owner_scope,owner_id,source_maintenance_id,expected_config_digest,created_at,updated_at)
VALUES(?,?,?,?,?,?,?,?, 'present',?,?,?,?,?,?)`, o.ID, o.LabID, o.EngineID, o.Kind, o.Locator, o.Creation, o.Identity, o.Provenance,
			o.Scope, o.OwnerID, maintenanceID, o.ConfigDigest, now, now); err != nil {
			return err
		}
	}
	if observed.Reference.OwnerID == "" && observed.RuntimeLocator != "" {
		return nil
	}
	return setObjectReference(tx, o.ID, observed.Reference, "active")
}
