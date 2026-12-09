package store

import (
	"encoding/json"
	"errors"

	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
)

type LabCleanupTarget struct {
	Object      OwnedObject `json:"object"`
	Disposition string      `json:"disposition"`
	Reason      string      `json:"reason,omitempty"`
}

type LabCleanupPreview struct {
	Lab        string             `json:"lab"`
	Engine     string             `json:"engine"`
	DeleteData bool               `json:"delete_data"`
	Plan       ShutdownPlan       `json:"plan"`
	Targets    []LabCleanupTarget `json:"targets"`
	RetryOf    string             `json:"retry_of,omitempty"`
}

func (s *Store) ActiveObjectReferences(id string) ([]ObjectReference, error) {
	rows, err := s.DB.Query(`SELECT owner_type,owner_id,role FROM owned_object_reference WHERE object_id=? AND state='active'
ORDER BY owner_type,owner_id,role`, id)
	if err != nil {
		return nil, err
	}
	refs := make([]ObjectReference, 0, len(rows))
	for _, row := range rows {
		refs = append(refs, ObjectReference{OwnerType: row.Str("owner_type"), OwnerID: row.Str("owner_id"), Role: row.Str("role")})
	}
	return refs, nil
}

// ReserveLabCleanupTarget records only one exact authorised removal. Existing
// active references remain until the removal is observed and committed.
func (s *Store) ReserveLabCleanupTarget(id string, seq int, selected OwnedObject) error {
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		row, err := tx.QueryRow("SELECT * FROM maintenance WHERE id=? AND action='remove_lab' AND state='running'", id)
		if err != nil {
			return err
		}
		var preview LabCleanupPreview
		if json.Unmarshal(maintenanceRow(row).Preview, &preview) != nil {
			return ErrMaintenancePreview
		}
		allowed := false
		for _, candidate := range preview.Targets {
			if candidate.Object == selected && candidate.Disposition == "remove" {
				allowed = true
				break
			}
		}
		if !allowed || selected.LabID != preview.Lab || selected.EngineID != preview.Engine ||
			selected.Kind == "volume" && (!preview.DeleteData || selected.Locator == "atl_lab_owner") {
			return ErrMaintenancePreview
		}
		now := Now()
		// An earlier removal in this exact preview may have retired this
		// object's runtime reference. Any other revision change is stale.
		r, err := tx.QueryRow(`SELECT COUNT(DISTINCT r.owner_id) AS removed_runtimes
FROM owned_object_reference r JOIN lifecycle_effect e ON e.owned_object_id=r.owner_id
WHERE r.object_id=? AND r.owner_type='container' AND r.role='runtime' AND r.state='retired'
AND e.maintenance_id=? AND e.kind='container' AND e.effect='remove' AND e.state='done'`, selected.ID, id)
		if err != nil {
			return err
		}
		expectedRevision := selected.Revision + r.Int("removed_runtimes")
		_, n, err := tx.Exec(`UPDATE owned_object SET state='removing',revision=revision+1,updated_at=?
WHERE id=? AND lab_id=? AND engine_id=? AND kind=? AND locator=? AND observed_identity=? AND revision=? AND state='present'
AND provenance IN ('created','legacy_verified') AND NOT EXISTS (
  SELECT 1 FROM owned_object_reference r WHERE r.object_id=owned_object.id AND r.state='active'
  AND (r.role IN ('attempt','recovery') OR r.owner_type='container' OR (owned_object.kind='volume' AND (r.owner_id<>owned_object.owner_id OR r.role<>'data'))))`,
			now, selected.ID, selected.LabID, selected.EngineID, selected.Kind,
			selected.Locator, selected.Identity, expectedRevision)
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrOwnershipChanged
		}
		_, _, err = tx.Exec(`INSERT INTO lifecycle_effect(maintenance_id,seq,owned_object_id,kind,name,identity,effect,state,at)
VALUES(?,?,?,?,?,?,'remove','intent',?)`, id, seq, selected.ID, selected.Kind, selected.Locator, selected.Identity, now)
		return err
	})
}

func (s *Store) ObserveLabCleanupTarget(id string, seq int, observation, detail string) error {
	state, effect := "removing", "unresolved"
	switch observation {
	case "absent":
		state, effect = "absent", "done"
	case "preserved":
		state, effect = "present", "preserved"
	case "unresolved":
	default:
		return ErrMaintenancePreview
	}
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		r, err := tx.QueryRow(`SELECT e.owned_object_id,e.identity FROM lifecycle_effect e JOIN maintenance m ON m.id=e.maintenance_id
WHERE m.id=? AND m.action='remove_lab' AND e.seq=? AND e.effect='remove' AND e.state IN ('intent','unresolved')`, id, seq)
		if errors.Is(err, sqlite.ErrNoRows) {
			return ErrMaintenanceUnreconciled
		}
		if err != nil {
			return err
		}
		object := r.Str("owned_object_id")
		now := Now()
		_, n, err := tx.Exec(`UPDATE owned_object SET state=?,revision=revision+1,updated_at=?
WHERE id=? AND observed_identity=? AND state='removing'`, state, now, object, r.Str("identity"))
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrOwnershipChanged
		}
		if observation == "absent" {
			if _, _, err := tx.Exec(`UPDATE owned_object SET revision=revision+1,updated_at=? WHERE id IN (
SELECT object_id FROM owned_object_reference WHERE owner_type='container' AND owner_id=? AND role='runtime' AND state='active')`, now, object); err != nil {
				return err
			}
			if _, _, err := tx.Exec(`UPDATE owned_object_reference SET state='retired',updated_at=? WHERE state='active'
AND (object_id=? OR (owner_type='container' AND owner_id=? AND role='runtime'))`, now, object, object); err != nil {
				return err
			}
		}
		_, _, err = tx.Exec("UPDATE lifecycle_effect SET state=?, detail=?, at=? WHERE maintenance_id=? AND seq=?", effect, detail, now, id, seq)
		return err
	})
}

// BeginLabRetirement atomically retires the metadata before an engine-side
// marker removal. An interrupted retirement never admits fresh setup.
func (s *Store) BeginLabRetirement(id, lab, oldBinding, pendingBinding string, seq int, revision int64, marker string, receipt []byte) error {
	if !json.Valid(receipt) {
		return ErrMaintenancePreview
	}
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		if _, err := tx.QueryRow("SELECT id FROM maintenance WHERE id=? AND action='remove_lab' AND state='running'", id); err != nil {
			return err
		}
		if _, err := tx.QueryRow("SELECT id FROM owned_object WHERE lab_id=? AND state<>'absent' AND provenance<>'borrowed' LIMIT 1", lab); err == nil {
			return ErrOwnershipChanged
		} else if !errors.Is(err, sqlite.ErrNoRows) {
			return err
		}
		if _, err := tx.QueryRow("SELECT 1 FROM lifecycle_effect WHERE maintenance_id=? AND state IN ('intent','unresolved','failed') LIMIT 1", id); err == nil {
			return ErrMaintenanceUnreconciled
		} else if !errors.Is(err, sqlite.ErrNoRows) {
			return err
		}
		now := Now()
		_, n, err := tx.Exec(`UPDATE settings SET value=?,version=version+1 WHERE key='lifecycle.lab_binding' AND value=? AND version=?`,
			pendingBinding, oldBinding, revision)
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrStale
		}
		_, _, err = tx.Exec(`INSERT INTO lifecycle_effect(maintenance_id,seq,kind,name,identity,effect,state,detail,at)
VALUES(?,?,'volume','atl_lab_owner',?,'retire_marker','intent',?,?)`, id, seq, marker, string(receipt), now)
		return err
	})
}

func (s *Store) CompleteLabRetirement(id, retired string, seq int, bindingRevision int64, receipt []byte) error {
	if !json.Valid(receipt) {
		return ErrMaintenancePreview
	}
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		now := Now()
		_, n, err := tx.Exec(`UPDATE lifecycle_effect SET state='done',detail='marker observed absent',at=?
WHERE maintenance_id=? AND seq=? AND effect='retire_marker' AND state IN ('intent','unresolved')`, now, id, seq)
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrMaintenanceUnreconciled
		}
		_, n, err = tx.Exec("UPDATE settings SET value=?,version=version+1 WHERE key='lifecycle.lab_binding' AND version=?", retired, bindingRevision)
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrStale
		}
		_, n, err = tx.Exec(`UPDATE maintenance SET state='succeeded',result_json=?,updated_at=?
WHERE id=? AND action='remove_lab' AND state IN ('running','interrupted','attention_required')`, string(receipt), now, id)
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrMaintenanceBusy
		}
		// A confirmed retry is a child of the original removal. The same
		// absence observation closes both receipts atomically.
		if _, _, err := tx.Exec(`UPDATE lifecycle_effect SET state='done',detail='marker observed absent',at=?
WHERE effect='retry_retirement' AND state IN ('intent','unresolved') AND identity=(
SELECT identity FROM lifecycle_effect WHERE maintenance_id=? AND seq=? AND effect='retire_marker')
AND maintenance_id IN (SELECT id FROM maintenance WHERE action='retry_retirement' AND parent_maintenance_id=?)`, now, id, seq, id); err != nil {
			return err
		}
		_, _, err = tx.Exec(`UPDATE maintenance SET state='succeeded',result_json=?,updated_at=?
WHERE action='retry_retirement' AND parent_maintenance_id=? AND state IN ('running','interrupted','attention_required')`,
			string(receipt), now, id)
		if err != nil {
			return err
		}
		return nil
	})
}

// CompleteFreshLab publishes the new identity and leaves prior app, provider
// and audit metadata available. Fresh infrastructure is a separate action.
func (s *Store) CompleteFreshLab(id, liveBinding string, bindingRevision int64, receipt []byte) error {
	if !json.Valid(receipt) {
		return ErrMaintenancePreview
	}
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		if _, err := tx.QueryRow("SELECT id FROM maintenance WHERE id=? AND action='start_new_lab' AND state IN ('running','interrupted','attention_required')", id); err != nil {
			return err
		}
		now := Now()
		_, n, err := tx.Exec(`UPDATE lifecycle_effect SET state='done',detail='new marker observed',at=?
WHERE maintenance_id=? AND seq=0 AND effect='start_new_lab' AND state='intent'`, now, id)
		if err != nil || n != 1 {
			return errors.Join(err, ErrMaintenanceUnreconciled)
		}
		_, n, err = tx.Exec("UPDATE settings SET value=?,version=version+1 WHERE key='lifecycle.lab_binding' AND version=?", liveBinding, bindingRevision)
		if err != nil || n != 1 {
			return errors.Join(err, ErrStale)
		}
		if _, _, err := tx.Exec(`UPDATE app SET state='purged',updated_at=? WHERE management_kind='managed' AND state<>'removed'`, now); err != nil {
			return err
		}
		// Retired runtime receipts remain inspectable but no longer describe
		// the new identity. Provider routes and credential storage stay in place.
		const retiredRuntimeKeys = `key IN ('bootstrap','bootstrap.attempt','instance.installer.route','instance.privinstaller.route',
'instance.personal.route','instance.personal.created') OR key LIKE 'openclaw.runtime:%' OR key LIKE 'sandbox.network:%'
OR key LIKE 'sandbox.helper:%' OR key LIKE 'display.writer:%' OR key LIKE 'image.ownership:%'`
		if _, _, err := tx.Exec(`INSERT INTO settings(key,value,version) SELECT ? || key,value,version FROM settings WHERE `+retiredRuntimeKeys,
			"history.fresh:"+id+":"); err != nil {
			return err
		}
		if _, _, err := tx.Exec("DELETE FROM settings WHERE " + retiredRuntimeKeys); err != nil {
			return err
		}
		_, _, err = tx.Exec("UPDATE maintenance SET state='succeeded',result_json=?,updated_at=? WHERE id=?", string(receipt), now, id)
		return err
	})
}
