package store

import (
	"encoding/json"

	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
)

type ShutdownForceTarget struct {
	Position int      `json:"position"`
	ObjectID string   `json:"object_id"`
	Identity string   `json:"identity"`
	Name     string   `json:"name"`
	Revision int64    `json:"revision"`
	Storage  []string `json:"storage"`
}

type ShutdownForcePreview struct {
	Parent  string                `json:"parent"`
	Targets []ShutdownForceTarget `json:"targets"`
	Warning string                `json:"warning"`
}

func (s *Store) BeginShutdownForceSignal(id string, seq int, target ShutdownForceTarget) error {
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		child, err := tx.QueryRow("SELECT * FROM maintenance WHERE id=? AND action='force_stop' AND state='running'", id)
		if err != nil {
			return err
		}
		m := maintenanceRow(child)
		var preview ShutdownForcePreview
		if json.Unmarshal(m.Preview, &preview) != nil || preview.Parent != m.ParentID || seq < 0 || seq >= len(preview.Targets) {
			return ErrMaintenancePreview
		}
		signed := preview.Targets[seq]
		if signed.ObjectID != target.ObjectID || signed.Identity != target.Identity || signed.Revision != target.Revision ||
			signed.Position != target.Position || signed.Name != target.Name {
			return ErrMaintenancePreview
		}
		row, err := tx.QueryRow(`SELECT e.detail FROM lifecycle_effect e JOIN maintenance p ON p.id=e.maintenance_id
WHERE p.id=? AND p.action='stop_all' AND p.state='attention_required' AND e.seq=? AND e.identity=? AND e.owned_object_id=?
AND e.effect='stop' AND e.state='unresolved'`, m.ParentID, target.Position, target.Identity, target.ObjectID)
		if err != nil {
			return err
		}
		var prior ShutdownObservation
		if json.Unmarshal([]byte(row.Str("detail")), &prior) != nil || prior.Outcome != "stop_incomplete" {
			return ErrMaintenanceUnreconciled
		}
		_, n, err := tx.Exec(`INSERT INTO lifecycle_effect(maintenance_id,seq,owned_object_id,kind,name,identity,effect,state,at)
SELECT ?,?,o.id,'container',o.locator,o.observed_identity,'force_stop','intent',? FROM owned_object o
WHERE o.id=? AND o.kind='container' AND o.observed_identity=? AND o.revision=? AND o.state='present' AND o.provenance IN ('created','legacy_verified')`,
			id, seq, Now(), target.ObjectID, target.Identity, target.Revision)
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrOwnershipChanged
		}
		return nil
	})
}

func (s *Store) ObserveShutdownForce(id string, seq int, target ShutdownForceTarget, observed ShutdownObservation) error {
	effect := "unresolved"
	switch observed.Outcome {
	case "forced":
		observed.DataConsistency, effect = "unverified", "done"
	case "already_stopped":
		effect = "done"
	case "stop_incomplete", "stop_outcome_unknown":
	default:
		return ErrMaintenancePreview
	}
	body, err := json.Marshal(observed)
	if err != nil {
		return err
	}
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		row, err := tx.QueryRow("SELECT parent_maintenance_id FROM maintenance WHERE id=? AND action='force_stop' AND state='running'", id)
		if err != nil {
			return err
		}
		now := Now()
		_, n, err := tx.Exec(`UPDATE lifecycle_effect SET state=?, detail=?, at=? WHERE maintenance_id=? AND seq=? AND identity=?
AND owned_object_id=? AND effect='force_stop' AND state='intent'`, effect, string(body), now, id, seq, target.Identity, target.ObjectID)
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrMaintenanceUnreconciled
		}
		if effect != "done" {
			return nil
		}
		_, n, err = tx.Exec(`UPDATE lifecycle_effect SET state='done', detail=?, at=? WHERE maintenance_id=? AND seq=? AND identity=?
AND owned_object_id=? AND effect='stop' AND state='unresolved'`, string(body), now, row.Str("parent_maintenance_id"), target.Position, target.Identity, target.ObjectID)
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrMaintenanceUnreconciled
		}
		parent := row.Str("parent_maintenance_id")
		record, err := tx.QueryRow("SELECT result_json FROM maintenance WHERE id=? AND state='attention_required'", parent)
		if err != nil {
			return err
		}
		var summary map[string]json.RawMessage
		if err := json.Unmarshal([]byte(record.Str("result_json")), &summary); err != nil {
			return err
		}
		var targets []map[string]json.RawMessage
		if err := json.Unmarshal(summary["targets"], &targets); err != nil || target.Position < 0 || target.Position >= len(targets) {
			return ErrMaintenanceUnreconciled
		}
		var previousID string
		if err := json.Unmarshal(targets[target.Position]["identity"], &previousID); err != nil || previousID != target.Identity {
			return ErrMaintenanceUnreconciled
		}
		targets[target.Position]["observed"] = body
		summary["targets"], err = json.Marshal(targets)
		if err != nil {
			return err
		}
		updated, err := json.Marshal(summary)
		if err != nil {
			return err
		}
		if _, _, err := tx.Exec("UPDATE maintenance SET result_json=?,updated_at=? WHERE id=?", string(updated), now, parent); err != nil {
			return err
		}
		if observed.Outcome == "forced" {
			_, _, err = tx.Exec(`INSERT INTO settings(key,value,version) VALUES(?,?,1)
ON CONFLICT(key) DO UPDATE SET value=excluded.value,version=settings.version+1`, "last_stop_outcome:"+target.ObjectID, string(body))
		}
		return err
	})
}
