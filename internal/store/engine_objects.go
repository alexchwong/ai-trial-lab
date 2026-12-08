package store

import (
	"errors"

	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
)

// BeginClaimedObject extends the existing creation intent with a planned
// ownership record and an active reference before the daemon receives it.
func (s *Store) BeginClaimedObject(object OwnedObject, operation, step string, refs ObjectReference, related []OwnedObject) (string, error) {
	if object.LabID == "" || object.EngineID == "" || object.Locator == "" || object.Creation == "" ||
		object.ConfigDigest == "" || object.Scope == "" || object.OwnerID == "" ||
		(object.Provenance != "created" && object.Provenance != "borrowed") {
		return "", ErrOwnershipChanged
	}
	id := NewID("obj")
	err := s.DB.Tx(func(tx *sqlite.Tx) error {
		existing, err := tx.QueryRow(`SELECT id,provenance,observed_identity,state FROM owned_object
WHERE lab_id=? AND engine_id=? AND kind=? AND locator=? AND state<>'absent'`, object.LabID, object.EngineID, object.Kind, object.Locator)
		if err == nil {
			if object.Provenance == "borrowed" && object.Identity != "" && existing.Str("observed_identity") == object.Identity && existing.Str("state") == "present" {
				id = existing.Str("id")
				if _, _, err := tx.Exec("UPDATE owned_object SET revision=revision+1, updated_at=? WHERE id=?", Now(), id); err != nil {
					return err
				}
				return setObjectReference(tx, id, refs, "active")
			}
			return ErrOwnershipChanged
		}
		if !errors.Is(err, sqlite.ErrNoRows) {
			return err
		}
		var op any
		if operation != "" {
			row, err := tx.QueryRow("SELECT id FROM operation WHERE id=? AND app_id=?", operation, object.OwnerID)
			if err == nil {
				op = row.Str("id")
			} else if !errors.Is(err, sqlite.ErrNoRows) {
				return err
			}
		}
		now, state := Now(), "planned"
		if object.Provenance == "borrowed" && object.Identity != "" {
			state = "present"
		}
		if _, _, err := tx.Exec(`INSERT INTO owned_object(id,lab_id,engine_id,kind,locator,creation_token,observed_identity,
provenance,state,owner_scope,owner_id,source_operation_id,expected_config_digest,created_at,updated_at)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, object.LabID, object.EngineID, object.Kind, object.Locator, object.Creation,
			object.Identity, object.Provenance, state, object.Scope, object.OwnerID, op, object.ConfigDigest, now, now); err != nil {
			return err
		}
		if err := setObjectReference(tx, id, refs, "active"); err != nil {
			return err
		}
		if object.Kind == "container" && op != nil && step != "" {
			if _, _, err := tx.Exec(`UPDATE operation_step SET owned_object_id=? WHERE operation_id=? AND step_id=?
AND state='intent' AND owned_object_id IS NULL`, id, op, step); err != nil {
				return err
			}
		}
		for _, dependency := range related {
			known, err := tx.QueryRow(`SELECT id,state,observed_identity FROM owned_object WHERE lab_id=? AND engine_id=? AND kind=? AND locator=? AND state<>'absent'`,
				object.LabID, object.EngineID, dependency.Kind, dependency.Locator)
			var key string
			if errors.Is(err, sqlite.ErrNoRows) && dependency.Kind == "image_ref" && dependency.Identity != "" {
				key = NewID("obj")
				if _, _, err := tx.Exec(`INSERT INTO owned_object(id,lab_id,engine_id,kind,locator,observed_identity,
provenance,state,owner_scope,owner_id,created_at,updated_at) VALUES(?,?,?,?,?,?,'borrowed','present',?,?,?,?)`,
					key, object.LabID, object.EngineID, dependency.Kind, dependency.Locator, dependency.Identity, object.Scope, object.OwnerID, now, now); err != nil {
					return err
				}
			} else if err != nil {
				return err
			} else {
				if known.Str("state") != "present" || (dependency.Identity != "" && known.Str("observed_identity") != dependency.Identity) {
					return ErrOwnershipChanged
				}
				key = known.Str("id")
			}
			if err := setObjectReference(tx, key, ObjectReference{OwnerType: "container", OwnerID: id, Role: "runtime"}, "active"); err != nil {
				return err
			}
			if _, _, err := tx.Exec("UPDATE owned_object SET revision=revision+1,updated_at=? WHERE id=?", now, key); err != nil {
				return err
			}
		}
		return nil
	})
	return id, err
}

func (s *Store) ObserveClaimedObject(id, lab, engine, identity string) error {
	if identity == "" {
		return ErrOwnershipChanged
	}
	_, n, err := s.DB.Exec(`UPDATE owned_object SET observed_identity=?,state='present',revision=revision+1,updated_at=?
WHERE id=? AND lab_id=? AND engine_id=? AND state='planned'`, identity, Now(), id, lab, engine)
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrOwnershipChanged
	}
	return nil
}

// ObserveClaimedRemoval discharges references after the exact object is
// observed absent. Whole-lab maintenance owns its separately reserved rows.
func (s *Store) ObserveClaimedRemoval(lab, engine, kind, name, identity string) error {
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		r, err := tx.QueryRow(`SELECT id,state FROM owned_object WHERE lab_id=? AND engine_id=? AND kind=? AND locator=? AND observed_identity=? AND state<>'absent'`,
			lab, engine, kind, name, identity)
		if errors.Is(err, sqlite.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		switch r.Str("state") {
		case "removing":
			return nil
		case "present":
		default:
			return ErrOwnershipChanged
		}
		id, now := r.Str("id"), Now()
		if _, _, err := tx.Exec(`UPDATE owned_object SET revision=revision+1,updated_at=? WHERE id IN (
SELECT object_id FROM owned_object_reference WHERE owner_type='container' AND owner_id=? AND state='active')`, now, id); err != nil {
			return err
		}
		if _, _, err := tx.Exec(`UPDATE owned_object_reference SET state='retired',updated_at=? WHERE state='active'
AND (object_id=? OR (owner_type='container' AND owner_id=?))`, now, id, id); err != nil {
			return err
		}
		_, _, err = tx.Exec("UPDATE owned_object SET state='absent',revision=revision+1,updated_at=? WHERE id=?", now, id)
		return err
	})
}

func (s *Store) ClaimedContainerObjects(lab, engine, identity, name string) ([]OwnedObject, error) {
	container, err := s.DB.QueryRow(`SELECT id FROM owned_object WHERE lab_id=? AND engine_id=? AND kind='container'
AND observed_identity=? AND locator=? AND state='present' AND provenance IN ('created','legacy_verified')`, lab, engine, identity, name)
	if errors.Is(err, sqlite.ErrNoRows) {
		return nil, ErrOwnershipChanged
	}
	if err != nil {
		return nil, err
	}
	return s.ContainerLedgerObjects(container.Str("id"))
}

func (s *Store) ContainerLedgerObjects(objectID string) ([]OwnedObject, error) {
	rows, err := s.DB.Query(`SELECT o.* FROM owned_object o WHERE o.id=? OR o.id IN (
SELECT object_id FROM owned_object_reference WHERE owner_type='container' AND owner_id=? AND state='active')
ORDER BY o.kind, o.locator`, objectID, objectID)
	if err != nil {
		return nil, err
	}
	return ownershipRows(rows), nil
}

// CommitAttemptReferences releases an observed acquisition reservation only
// when the app operation and its verified runtime commit successfully.
func CommitAttemptReferences(tx *sqlite.Tx, operation string) error {
	schema, err := tx.QueryRow("PRAGMA user_version")
	if err != nil || schema.Int("user_version") != SchemaVersion {
		return err
	}
	now := Now()
	if _, _, err := tx.Exec(`UPDATE owned_object SET revision=revision+1,updated_at=? WHERE id IN (
SELECT object_id FROM owned_object_reference WHERE owner_id=? AND role='attempt' AND state='active')`, now, operation); err != nil {
		return err
	}
	_, _, err = tx.Exec(`UPDATE owned_object_reference SET state='retired',updated_at=? WHERE owner_id=? AND role='attempt' AND state='active'`,
		now, operation)
	return err
}

func (s *Store) CheckClaimedEffect(lab, engine, kind, locator, identity string) error {
	_, err := s.DB.QueryRow(`SELECT 1 FROM owned_object WHERE lab_id=? AND engine_id=? AND kind=? AND locator=?
AND observed_identity=? AND state IN ('present','removing') AND provenance IN ('created','legacy_verified')`,
		lab, engine, kind, locator, identity)
	if errors.Is(err, sqlite.ErrNoRows) {
		return ErrOwnershipChanged
	}
	return err
}

// ActivateHelperReference makes one observed helper current. Previous helpers
// keep every runtime or recovery reference until the owning effects retire it.
func (s *Store) ActivateHelperReference(lab, engine, locator, image string) error {
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		current, err := tx.QueryRow(`SELECT id FROM owned_object WHERE lab_id=? AND engine_id=? AND kind='image_ref'
AND locator=? AND observed_identity=? AND state='present'`, lab, engine, locator, image)
		if err != nil {
			return err
		}
		key, now := current.Str("id"), Now()
		if err := setObjectReference(tx, key, ObjectReference{OwnerType: "infrastructure", OwnerID: "infrastructure", Role: "infrastructure"}, "active"); err != nil {
			return err
		}
		if _, _, err := tx.Exec(`UPDATE owned_object SET revision=revision+1,updated_at=? WHERE id=? OR id IN (
SELECT o.id FROM owned_object o JOIN owned_object_reference r ON r.object_id=o.id
WHERE o.lab_id=? AND o.engine_id=? AND o.kind='image_ref' AND substr(o.locator,1,11)='atl/helper:'
AND r.state='active' AND r.owner_type='infrastructure' AND r.owner_id='infrastructure' AND r.role='infrastructure')`, now, key, lab, engine); err != nil {
			return err
		}
		_, _, err = tx.Exec(`UPDATE owned_object_reference SET state='retired',updated_at=? WHERE state='active'
AND owner_type='infrastructure' AND owner_id='infrastructure' AND role='infrastructure' AND object_id IN (
SELECT id FROM owned_object WHERE lab_id=? AND engine_id=? AND kind='image_ref' AND substr(locator,1,11)='atl/helper:' AND id<>?)`,
			now, lab, engine, key)
		return err
	})
}
