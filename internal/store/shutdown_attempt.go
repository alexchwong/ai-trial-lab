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
	Outcome string `json:"outcome"`
	Signal  string `json:"signal,omitempty"`
	Reason  string `json:"reason,omitempty"`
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
