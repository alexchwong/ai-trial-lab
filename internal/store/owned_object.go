package store

import (
	"encoding/json"
	"errors"

	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
)

var ErrOwnershipChanged = errors.New("owned object or its references changed")

type OwnedObject struct {
	ID, LabID, EngineID, Kind, Locator string
	Creation, Identity, ConfigDigest   string
	Provenance, State, Scope, OwnerID  string
	Revision                           int64
}

type ObjectReference struct {
	OwnerType, OwnerID, Role string
}

func (s *Store) OwnedObjects(labID string) ([]OwnedObject, error) {
	rows, err := s.DB.Query("SELECT * FROM owned_object WHERE lab_id=? ORDER BY kind, locator, id", labID)
	if err != nil {
		return nil, err
	}
	return ownershipRows(rows), nil
}

func ownershipRows(rows []sqlite.Row) []OwnedObject {
	objects := make([]OwnedObject, 0, len(rows))
	for _, row := range rows {
		objects = append(objects, OwnedObject{ID: row.Str("id"), LabID: row.Str("lab_id"), EngineID: row.Str("engine_id"),
			Kind: row.Str("kind"), Locator: row.Str("locator"), Creation: row.Str("creation_token"), Identity: row.Str("observed_identity"),
			ConfigDigest: row.Str("expected_config_digest"), Provenance: row.Str("provenance"), State: row.Str("state"),
			Scope: row.Str("owner_scope"), OwnerID: row.Str("owner_id"), Revision: row.Int("revision")})
	}
	return objects
}

// BeginObjectAcquisition records the claim and its first active reference in
// the same transaction as the acquiring maintenance effect. The caller has
// already checked preexistence and holds the maintenance gate.
func (s *Store) BeginObjectAcquisition(maintenanceID string, seq int, object OwnedObject, ref ObjectReference) (OwnedObject, error) {
	if object.LabID == "" || object.Locator == "" || object.Scope == "" || object.OwnerID == "" ||
		object.ConfigDigest == "" || object.Provenance != "created" && object.Provenance != "borrowed" && object.Provenance != "legacy_verified" ||
		object.Kind != "image_ref" && object.Provenance == "created" && object.Creation == "" {
		return OwnedObject{}, ErrOwnershipChanged
	}
	object.ID, object.State, object.Revision = NewID("obj"), "planned", 1
	err := s.DB.Tx(func(tx *sqlite.Tx) error {
		row, err := tx.QueryRow("SELECT state,action FROM maintenance WHERE id=?", maintenanceID)
		if err != nil {
			return err
		}
		if row.Str("state") != MaintenanceRunning {
			return ErrMaintenanceBusy
		}
		if row.Str("action") != "bootstrap" && row.Str("action") != "start_new_lab" {
			return ErrMaintenancePreview
		}
		if _, err := tx.QueryRow(`SELECT 1 FROM owned_object WHERE lab_id=? AND kind=? AND locator=?
AND COALESCE(engine_id,'')=? AND state<>'absent'`, object.LabID, object.Kind, object.Locator, object.EngineID); err == nil {
			return ErrOwnershipChanged
		} else if !errors.Is(err, sqlite.ErrNoRows) {
			return err
		}
		var selectedEngine any
		if object.EngineID != "" {
			selectedEngine = object.EngineID
		}
		now := Now()
		if _, _, err := tx.Exec(`INSERT INTO owned_object(id,lab_id,engine_id,kind,locator,creation_token,observed_identity,
provenance,state,owner_scope,owner_id,source_maintenance_id,expected_config_digest,created_at,updated_at)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, object.ID, object.LabID, selectedEngine, object.Kind, object.Locator, object.Creation, object.Identity,
			object.Provenance, object.State, object.Scope, object.OwnerID, maintenanceID, object.ConfigDigest, now, now); err != nil {
			return err
		}
		if err := setObjectReference(tx, object.ID, ref, "active"); err != nil {
			return err
		}
		expected := object.Creation
		if expected == "" {
			expected = object.Locator
		}
		_, _, err = tx.Exec(`INSERT INTO lifecycle_effect(maintenance_id,seq,owned_object_id,kind,name,identity,effect,state,at)
VALUES(?,?,?,?,?,?,'acquire','intent',?)`, maintenanceID, seq, object.ID, object.Kind, object.Locator, expected, now)
		return err
	})
	if err != nil {
		return OwnedObject{}, err
	}
	return object, nil
}

// ObserveObjectAcquisition records an observed identity or leaves protection
// in place for recovery. A successful receipt is immutable.
func (s *Store) ObserveObjectAcquisition(maintenanceID string, seq int, observedIdentity string, unresolved bool) error {
	if observedIdentity == "" && !unresolved {
		return ErrOwnershipChanged
	}
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		row, err := tx.QueryRow(`SELECT o.id, o.observed_identity, o.provenance FROM lifecycle_effect e JOIN owned_object o
ON o.id=e.owned_object_id WHERE e.maintenance_id=? AND e.seq=? AND e.effect='acquire'
AND e.state IN ('intent','unresolved') AND o.state IN ('planned','unresolved')`, maintenanceID, seq)
		if errors.Is(err, sqlite.ErrNoRows) {
			return ErrMaintenanceUnreconciled
		}
		if err != nil {
			return err
		}
		state, receipt := "present", "done"
		previous := row.Str("observed_identity")
		if unresolved || previous != "" && previous != observedIdentity {
			state, receipt = "unresolved", "unresolved"
			observedIdentity = previous
		}
		provenance := row.Str("provenance")
		if state == "unresolved" && previous == "" {
			provenance = "unresolved"
		}
		now := Now()
		if _, _, err := tx.Exec(`UPDATE owned_object SET state=?, observed_identity=?, provenance=?, revision=revision+1,
updated_at=? WHERE id=?`, state, observedIdentity, provenance, now, row.Str("id")); err != nil {
			return err
		}
		_, _, err = tx.Exec("UPDATE lifecycle_effect SET state=?,at=? WHERE maintenance_id=? AND seq=?", receipt, now, maintenanceID, seq)
		return err
	})
}

// UpdateObjectReference releases or acquires a reference only against the
// inspected object revision. Reference changes also advance that revision.
func (s *Store) UpdateObjectReference(objectID string, revision int64, ref ObjectReference, active bool) error {
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		state := "retired"
		eligible := "('present','absent')"
		if active {
			state, eligible = "active", "('planned','present')"
		}
		_, changed, err := tx.Exec("UPDATE owned_object SET revision=revision+1,updated_at=? WHERE id=? AND revision=? AND state IN "+eligible,
			Now(), objectID, revision)
		if err != nil {
			return err
		}
		if changed != 1 {
			return ErrOwnershipChanged
		}
		return setObjectReference(tx, objectID, ref, state)
	})
}

func setObjectReference(tx *sqlite.Tx, objectID string, ref ObjectReference, state string) error {
	if ref.OwnerType == "" || ref.OwnerID == "" {
		return ErrOwnershipChanged
	}
	now := Now()
	_, _, err := tx.Exec(`INSERT INTO owned_object_reference(object_id,owner_type,owner_id,role,state,created_at,updated_at)
VALUES(?,?,?,?,?,?,?) ON CONFLICT(object_id,owner_type,owner_id,role) DO UPDATE SET state=excluded.state,updated_at=excluded.updated_at`,
		objectID, ref.OwnerType, ref.OwnerID, ref.Role, state, now, now)
	return err
}

// UnusedCacheObjects is a preview. Deletion must use a reservation that
// compares the revision again and verifies actual engine/filesystem users.
func (s *Store) UnusedCacheObjects(labID string) ([]OwnedObject, error) {
	rows, err := s.DB.Query(`SELECT * FROM owned_object o WHERE lab_id=? AND o.state='present'
AND o.kind IN ('image_ref','local_path') AND o.provenance IN ('created','legacy_verified')
AND NOT EXISTS (SELECT 1 FROM owned_object_reference r WHERE r.object_id=o.id AND r.state='active')
ORDER BY kind, locator, id`, labID)
	if err != nil {
		return nil, err
	}
	return ownershipRows(rows), nil
}

// CreateCacheCleanupPreview binds exact eligible identities and per-object
// revisions to the standard maintenance confirmation.
func (s *Store) CreateCacheCleanupPreview(labID string) (Maintenance, error) {
	return s.createCacheCleanupPreview(labID, "")
}

func (s *Store) CreateCacheCleanupRetry(labID, parent string) (Maintenance, error) {
	return s.createCacheCleanupPreview(labID, parent)
}

func (s *Store) createCacheCleanupPreview(labID, parent string) (Maintenance, error) {
	objects, err := s.UnusedCacheObjects(labID)
	if err != nil {
		return Maintenance{}, err
	}
	if parent != "" {
		prior, err := s.Maintenance(parent)
		var priorObjects []OwnedObject
		if err != nil || prior.Action != "cleanup_unused" || prior.State != MaintenanceAttention || json.Unmarshal(prior.Preview, &priorObjects) != nil {
			return Maintenance{}, ErrMaintenancePreview
		}
		allowed := make(map[string]OwnedObject, len(priorObjects))
		for _, object := range priorObjects {
			allowed[object.ID] = object
		}
		remaining := make([]OwnedObject, 0, len(objects))
		for _, object := range objects {
			old, ok := allowed[object.ID]
			if ok && old.Locator == object.Locator && old.Identity == object.Identity {
				remaining = append(remaining, object)
			}
		}
		objects = remaining
	}
	body, err := json.Marshal(objects)
	if err != nil {
		return Maintenance{}, err
	}
	// Per-object revisions are embedded in the body and compared in the
	// effect transaction. There is no separate global inventory counter yet.
	return s.CreateMaintenancePreview("cleanup_unused", parent, 0, body)
}

// ReserveUnusedCacheObject makes one previewed object unavailable for new
// references and records its deletion intent. Resources outside the exact
// preview are ineligible even when their last reference has since retired.
func (s *Store) ReserveUnusedCacheObject(maintenanceID string, seq int, objectID string) (OwnedObject, error) {
	var target OwnedObject
	err := s.DB.Tx(func(tx *sqlite.Tx) error {
		row, err := tx.QueryRow("SELECT * FROM maintenance WHERE id=? AND action='cleanup_unused' AND state='running'", maintenanceID)
		if err != nil {
			return err
		}
		var preview []OwnedObject
		if err := json.Unmarshal(maintenanceRow(row).Preview, &preview); err != nil {
			return ErrMaintenancePreview
		}
		for _, object := range preview {
			if object.ID == objectID {
				target = object
				break
			}
		}
		if target.ID == "" || target.Identity == "" {
			return ErrMaintenancePreview
		}
		now := Now()
		_, changed, err := tx.Exec(`UPDATE owned_object AS o SET state='removing',revision=revision+1,updated_at=?
WHERE o.id=? AND o.revision=? AND o.observed_identity=? AND o.lab_id=? AND o.kind=? AND o.locator=?
AND COALESCE(o.engine_id,'')=? AND o.state='present'
AND o.kind IN ('image_ref','local_path') AND o.provenance IN ('created','legacy_verified')
AND NOT EXISTS (SELECT 1 FROM owned_object_reference r WHERE r.object_id=o.id AND r.state='active')`,
			now, target.ID, target.Revision, target.Identity, target.LabID, target.Kind, target.Locator, target.EngineID)
		if err != nil {
			return err
		}
		if changed != 1 {
			return ErrOwnershipChanged
		}
		_, _, err = tx.Exec(`INSERT INTO lifecycle_effect(maintenance_id,seq,owned_object_id,kind,name,identity,effect,state,detail,at)
VALUES(?,?,?,?,?,?,'remove','intent','pre_dispatch',?)`, maintenanceID, seq, target.ID, target.Kind, target.Locator, target.Identity, now)
		return err
	})
	if err != nil {
		return OwnedObject{}, err
	}
	target.State = "removing"
	target.Revision++
	return target, nil
}

// BeginCacheRemovalDispatch records that a Docker removal may follow.
func (s *Store) BeginCacheRemovalDispatch(maintenanceID string, seq int) error {
	_, changed, err := s.DB.Exec(`UPDATE lifecycle_effect SET detail='dispatch_intent',at=?
WHERE maintenance_id=? AND seq=? AND effect='remove' AND state='intent' AND detail='pre_dispatch'
AND EXISTS (SELECT 1 FROM maintenance WHERE id=? AND action='cleanup_unused' AND state='running')`,
		Now(), maintenanceID, seq, maintenanceID)
	if err != nil || changed != 1 {
		return errors.Join(err, ErrMaintenanceUnreconciled)
	}
	return nil
}

// ObserveCacheRemoval settles the exact receipt after an external observation.
// A still-unknown deletion remains excluded until recovery observes it.
func (s *Store) ObserveCacheRemoval(maintenanceID string, seq int, observation string) error {
	var state, effect string
	switch observation {
	case "absent":
		state, effect = "absent", "done"
	case "preserved", "not_dispatched":
		state, effect = "present", "preserved"
	case "unresolved":
		state, effect = "removing", "unresolved"
	default:
		return ErrOwnershipChanged
	}
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		row, err := tx.QueryRow(`SELECT e.owned_object_id FROM lifecycle_effect e JOIN maintenance m ON m.id=e.maintenance_id
WHERE m.id=? AND m.action='cleanup_unused' AND e.seq=? AND e.effect='remove' AND e.state IN ('intent','unresolved')`, maintenanceID, seq)
		if err != nil {
			return err
		}
		now := Now()
		_, changed, err := tx.Exec("UPDATE owned_object SET state=?,revision=revision+1,updated_at=? WHERE id=? AND state='removing'",
			state, now, row.Str("owned_object_id"))
		if err != nil {
			return err
		}
		if changed != 1 {
			return ErrOwnershipChanged
		}
		_, _, err = tx.Exec("UPDATE lifecycle_effect SET state=?,at=? WHERE maintenance_id=? AND seq=?", effect, now, maintenanceID, seq)
		return err
	})
}
