package store

import (
	"encoding/json"
	"errors"

	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
)

type ShutdownTarget struct {
	ObjectID      string   `json:"object_id"`
	Identity      string   `json:"identity"`
	Name          string   `json:"name"`
	InterruptedOp string   `json:"interrupted_op,omitempty"`
	Providers     []string `json:"providers,omitempty"`
}

type ShutdownPlan struct {
	Engine  string           `json:"engine"`
	Lab     string           `json:"lab"`
	Quit    bool             `json:"quit"`
	Targets []ShutdownTarget `json:"targets"`
}

type ShutdownObservation struct {
	Outcome         string `json:"outcome"`
	Signal          string `json:"signal,omitempty"`
	Reason          string `json:"reason,omitempty"`
	DataConsistency string `json:"data_consistency,omitempty"`
}

// RecordShutdownPlan binds a complete inventory to the newly acquired gate
// before the first signal. Later observations keep this exact inventory.
func (s *Store) RecordShutdownPlan(id string, plan ShutdownPlan) error {
	if plan.Engine == "" || plan.Lab == "" {
		return ErrMaintenancePreview
	}
	seen := map[string]string{}
	identities := map[string]bool{}
	for _, t := range plan.Targets {
		if t.ObjectID == "" || t.Identity == "" || t.Name == "" || seen[t.ObjectID] != "" || identities[t.Identity] {
			return ErrMaintenancePreview
		}
		seen[t.ObjectID] = t.Identity
		identities[t.Identity] = true
	}
	for _, t := range plan.Targets {
		for _, provider := range t.Providers {
			if seen[provider] == "" {
				return ErrMaintenancePreview
			}
		}
	}
	body, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		rows, err := tx.Query(`SELECT id,observed_identity FROM owned_object
WHERE lab_id=? AND engine_id=? AND kind='container' AND state<>'absent' AND provenance<>'borrowed'`, plan.Lab, plan.Engine)
		if err != nil {
			return err
		}
		if len(rows) != len(plan.Targets) {
			return ErrOwnershipChanged
		}
		for _, row := range rows {
			if identity := seen[row.Str("id")]; identity == "" || identity != row.Str("observed_identity") {
				return ErrOwnershipChanged
			}
		}
		_, n, err := tx.Exec(`UPDATE maintenance SET shutdown_continuation=?,updated_at=?
WHERE id=? AND action='stop_all' AND state='running' AND shutdown_continuation IS NULL`, string(body), Now(), id)
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrMaintenanceBusy
		}
		return nil
	})
}

// BeginShutdownSignal inserts a signal intent only for the exact durable
// target and an owned container record that still corroborates its identity.
func (s *Store) BeginShutdownSignal(id string, seq int, target ShutdownTarget, expected ShutdownPlan) error {
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		row, err := tx.QueryRow("SELECT shutdown_continuation FROM maintenance WHERE id=? AND action='stop_all' AND state='running'", id)
		if err != nil {
			return err
		}
		var plan ShutdownPlan
		if err := json.Unmarshal([]byte(row.Str("shutdown_continuation")), &plan); err != nil || seq < 0 || seq >= len(plan.Targets) ||
			plan.Lab != expected.Lab || plan.Engine != expected.Engine {
			return ErrMaintenancePreview
		}
		current := plan.Targets[seq]
		if current.ObjectID != target.ObjectID || current.Identity != target.Identity || current.Name != target.Name {
			return ErrMaintenancePreview
		}
		_, n, err := tx.Exec(`INSERT INTO lifecycle_effect(maintenance_id,seq,owned_object_id,kind,name,identity,effect,state,at)
SELECT ?,?,o.id,'container',o.locator,o.observed_identity,'stop','intent',? FROM owned_object o
WHERE o.id=? AND o.lab_id=? AND o.engine_id=? AND o.kind='container' AND o.locator=? AND o.observed_identity=?
AND o.state='present' AND o.provenance IN ('created','legacy_verified')`,
			id, seq, Now(), current.ObjectID, plan.Lab, plan.Engine, current.Name, current.Identity)
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrOwnershipChanged
		}
		return nil
	})
}

func (s *Store) ShutdownPlan(id string) (ShutdownPlan, error) {
	row, err := s.DB.QueryRow("SELECT shutdown_continuation FROM maintenance WHERE id=? AND action='stop_all'", id)
	if err != nil {
		return ShutdownPlan{}, err
	}
	var plan ShutdownPlan
	if row.Str("shutdown_continuation") == "" {
		return plan, ErrMaintenancePreview
	}
	if err := json.Unmarshal([]byte(row.Str("shutdown_continuation")), &plan); err != nil {
		return ShutdownPlan{}, err
	}
	return plan, nil
}

// BeginShutdownWait reopens the exact parent for observation. A concurrent
// Wait or a force continuation cannot acquire the same parent.
func (s *Store) BeginShutdownWait(id string) error {
	_, n, err := s.DB.Exec(`UPDATE maintenance SET state='running',updated_at=? WHERE id=? AND action='stop_all'
AND shutdown_continuation IS NOT NULL AND state='attention_required' AND NOT EXISTS (
  SELECT 1 FROM maintenance c WHERE c.parent_maintenance_id=? AND c.state IN ('running','attention_required','interrupted'))`, Now(), id, id)
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrMaintenanceBusy
	}
	return nil
}

// ShutdownEffect returns the saved observation and whether there is already
// a signal intent. An intent without an observation must never be repeated.
func (s *Store) ShutdownEffect(id string, seq int) (ShutdownObservation, bool, error) {
	row, err := s.DB.QueryRow(`SELECT detail FROM lifecycle_effect WHERE maintenance_id=? AND seq=? AND effect='stop'`, id, seq)
	if errors.Is(err, sqlite.ErrNoRows) {
		return ShutdownObservation{}, false, nil
	}
	if err != nil {
		return ShutdownObservation{}, false, err
	}
	var observed ShutdownObservation
	if raw := row.Str("detail"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &observed); err != nil {
			return ShutdownObservation{}, true, err
		}
	}
	return observed, true, nil
}

// ObserveShutdownEffect records the exact observation and links it to any
// interrupted application operation without resolving that operation.
func (s *Store) ObserveShutdownEffect(id string, seq int, observed ShutdownObservation) error {
	effect := "unresolved"
	switch observed.Outcome {
	case "stopped", "already_stopped", "stopped_externally":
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
		row, err := tx.QueryRow("SELECT shutdown_continuation FROM maintenance WHERE id=? AND action='stop_all' AND state='running'", id)
		if err != nil {
			return err
		}
		var plan ShutdownPlan
		if err := json.Unmarshal([]byte(row.Str("shutdown_continuation")), &plan); err != nil || seq < 0 || seq >= len(plan.Targets) {
			return ErrMaintenancePreview
		}
		target := plan.Targets[seq]
		_, n, err := tx.Exec(`UPDATE lifecycle_effect SET state=?,detail=?,at=? WHERE maintenance_id=? AND seq=?
AND identity=? AND owned_object_id=? AND effect='stop' AND state IN ('intent','unresolved')`, effect, string(body), Now(), id, seq, target.Identity, target.ObjectID)
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrMaintenanceUnreconciled
		}
		if target.InterruptedOp == "" {
			return nil
		}
		row, err = tx.QueryRow("SELECT recovery_json FROM operation WHERE id=? AND state='interrupted'", target.InterruptedOp)
		if err != nil {
			return err
		}
		recovery := map[string]json.RawMessage{}
		if previous := row.Str("recovery_json"); previous != "" {
			if err := json.Unmarshal([]byte(previous), &recovery); err != nil {
				return err
			}
			if recovery == nil {
				recovery = map[string]json.RawMessage{}
			}
		}
		receipt, err := json.Marshal(struct {
			Attempt  string              `json:"maintenance_id"`
			Identity string              `json:"container_id"`
			Stop     ShutdownObservation `json:"observation"`
		}{id, target.Identity, observed})
		if err != nil {
			return err
		}
		passes := map[string]json.RawMessage{}
		if previous := recovery["maintenance_stop"]; len(previous) != 0 {
			if err := json.Unmarshal(previous, &passes); err != nil {
				return err
			}
			if passes == nil {
				passes = map[string]json.RawMessage{}
			}
		}
		passes[target.Identity] = receipt
		recovery["maintenance_stop"], err = json.Marshal(passes)
		if err != nil {
			return err
		}
		updated, err := json.Marshal(recovery)
		if err != nil {
			return err
		}
		_, _, err = tx.Exec("UPDATE operation SET recovery_json=?,updated_at=? WHERE id=?", string(updated), Now(), target.InterruptedOp)
		return err
	})
}

// CancelObservedShutdown releases a non-destructive gate only when all
// dispatched signals have a determinate observation. It starts no runtime.
func (s *Store) CancelObservedShutdown(id string) error {
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		m, err := tx.QueryRow("SELECT result_json FROM maintenance WHERE id=? AND action='stop_all' AND state='attention_required'", id)
		if err != nil {
			return err
		}
		if _, err := tx.QueryRow(`SELECT 1 FROM maintenance WHERE parent_maintenance_id=? AND state IN ('running','attention_required','interrupted') LIMIT 1`, id); err == nil {
			return ErrMaintenanceBusy
		} else if !errors.Is(err, sqlite.ErrNoRows) {
			return err
		}
		effects, err := tx.Query("SELECT seq,state,detail FROM lifecycle_effect WHERE maintenance_id=?", id)
		if err != nil {
			return err
		}
		for _, row := range effects {
			if row.Str("state") == "done" || row.Str("state") == "preserved" {
				continue
			}
			var observed ShutdownObservation
			if row.Str("state") != "unresolved" || json.Unmarshal([]byte(row.Str("detail")), &observed) != nil || observed.Outcome != "stop_incomplete" {
				return ErrMaintenanceUnreconciled
			}
			if _, _, err := tx.Exec("UPDATE lifecycle_effect SET state='preserved',at=? WHERE maintenance_id=? AND seq=?", Now(), id, row.Int("seq")); err != nil {
				return err
			}
		}
		receipt := map[string]json.RawMessage{"state": json.RawMessage(`"cancelled"`), "observed": json.RawMessage(m.Str("result_json"))}
		body, err := json.Marshal(receipt)
		if err != nil {
			return err
		}
		_, _, err = tx.Exec("UPDATE maintenance SET state='cancelled',result_json=?,updated_at=? WHERE id=?", string(body), Now(), id)
		return err
	})
}

// RecordShutdownLeave persists the owner's review of the exact shutdown
// result before the supervisor closes. Recovery keeps any unfinished effects.
func (s *Store) RecordShutdownLeave(id, reviewDigest string) error {
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		row, err := tx.QueryRow("SELECT result_json FROM maintenance WHERE id=? AND action='stop_all' AND state='attention_required'", id)
		if err != nil {
			return err
		}
		raw := row.Str("result_json")
		if !json.Valid([]byte(raw)) || maintenanceDigest([]byte(raw)) != reviewDigest {
			return ErrMaintenancePreview
		}
		receipt, err := json.Marshal(struct {
			Mode       string          `json:"mode"`
			State      string          `json:"state"`
			Attempt    string          `json:"maintenance_id"`
			StoppedAll bool            `json:"stopped_all"`
			Reviewed   json.RawMessage `json:"reviewed"`
		}{"leave_running", "accepted", id, false, json.RawMessage(raw)})
		if err != nil {
			return err
		}
		if _, _, err := tx.Exec(`INSERT INTO settings(key,value,version) VALUES('shutdown.receipt',?,1)
ON CONFLICT(key) DO UPDATE SET value=excluded.value,version=settings.version+1`, string(receipt)); err != nil {
			return err
		}
		_, _, err = tx.Exec("UPDATE maintenance SET state='interrupted',updated_at=? WHERE id=?", Now(), id)
		return err
	})
}

func (s *Store) ActiveShutdown() (Maintenance, error) {
	row, err := s.DB.QueryRow("SELECT * FROM maintenance WHERE action='stop_all' AND state IN ('running','attention_required','interrupted')")
	return maintenanceRow(row), err
}

// RecoverShutdownReceipt closes an interrupted non-destructive attempt after
// observation. Unknown exact container identities stay excluded from use.
func (s *Store) RecoverShutdownReceipt(id string, observations []ShutdownObservation, receipt []byte) error {
	if !json.Valid(receipt) {
		return ErrMaintenancePreview
	}
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		row, err := tx.QueryRow(`SELECT shutdown_continuation FROM maintenance WHERE id=? AND action='stop_all'
AND state IN ('running','attention_required','interrupted')`, id)
		if err != nil {
			return err
		}
		if _, err := tx.QueryRow(`SELECT id FROM maintenance WHERE parent_maintenance_id=? AND state IN ('running','attention_required','interrupted') LIMIT 1`, id); err == nil {
			return ErrMaintenanceBusy
		} else if !errors.Is(err, sqlite.ErrNoRows) {
			return err
		}
		var plan ShutdownPlan
		if raw := row.Str("shutdown_continuation"); raw != "" && json.Unmarshal([]byte(raw), &plan) != nil {
			return ErrMaintenancePreview
		}
		if len(plan.Targets) != len(observations) {
			return ErrMaintenancePreview
		}
		now := Now()
		for i, observed := range observations {
			target := plan.Targets[i]
			effect := "preserved"
			switch observed.Outcome {
			case "stopped", "stopped_externally":
				effect = "done"
			case "still_running":
			case "stop_outcome_unknown":
				effect = "unresolved"
				if _, _, err := tx.Exec(`UPDATE owned_object SET state='unresolved',revision=revision+1,updated_at=?
WHERE id=? AND observed_identity=? AND state='present'`, now, target.ObjectID, target.Identity); err != nil {
					return err
				}
			default:
				return ErrMaintenancePreview
			}
			body, err := json.Marshal(observed)
			if err != nil {
				return err
			}
			if _, _, err := tx.Exec(`UPDATE lifecycle_effect SET state=?, detail=?, at=? WHERE maintenance_id=? AND seq=?
AND identity=? AND effect='stop' AND state IN ('intent','unresolved')`, effect, string(body), now, id, i, target.Identity); err != nil {
				return err
			}
		}
		if _, _, err := tx.Exec(`INSERT INTO settings(key,value,version) VALUES('shutdown.receipt',?,1)
ON CONFLICT(key) DO UPDATE SET value=excluded.value,version=settings.version+1`, string(receipt)); err != nil {
			return err
		}
		_, _, err = tx.Exec("UPDATE maintenance SET state='cancelled',result_json=?,updated_at=? WHERE id=?", string(receipt), now, id)
		return err
	})
}
