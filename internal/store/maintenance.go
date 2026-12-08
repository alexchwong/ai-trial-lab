package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
)

const (
	MaintenancePreview         = "preview"
	MaintenanceRunning         = "running"
	MaintenanceAttention       = "attention_required"
	MaintenanceInterrupted     = "interrupted"
	MaintenanceSucceeded       = "succeeded"
	MaintenanceCancelled       = "cancelled"
	maintenancePreviewLifetime = 15 * time.Minute
)

var (
	ErrMaintenanceBusy         = errors.New("maintenance gate is already reserved")
	ErrMaintenancePreview      = errors.New("maintenance preview changed, expired or was already consumed")
	ErrMaintenanceIdempotency  = errors.New("maintenance idempotency key was used with different content")
	ErrMaintenanceUnreconciled = errors.New("maintenance has unreconciled effects")
)

type Maintenance struct {
	ID                string
	Action            string
	State             string
	ParentID          string
	Preview           []byte
	Digest            string
	ExpiresAt         string
	InventoryRevision int64
	Result            string
}

// MaintenanceAdmission tells a worker whether this request acquired the gate.
// An idempotent replay supplies the durable state with Acquired false.
type MaintenanceAdmission struct {
	Maintenance
	Acquired bool
}

type MaintenanceEffect struct {
	Kind, Name, Identity, Action string
	ObjectID                     string
}

func (s *Store) Maintenance(id string) (Maintenance, error) {
	row, err := s.DB.QueryRow("SELECT * FROM maintenance WHERE id=?", id)
	return maintenanceRow(row), err
}

// ActiveMaintenance returns the durable gate owner after a restart.
func (s *Store) ActiveMaintenance() (Maintenance, error) {
	row, err := s.DB.QueryRow(`SELECT m.* FROM maintenance m
WHERE m.state IN ('running','attention_required','interrupted') AND NOT EXISTS (
SELECT 1 FROM maintenance parent WHERE parent.id=m.parent_maintenance_id AND parent.state IN ('running','attention_required','interrupted'))
ORDER BY m.created_at,m.id LIMIT 1`)
	return maintenanceRow(row), err
}

func maintenanceRow(row sqlite.Row) Maintenance {
	body, _ := row["preview_body"].([]byte)
	return Maintenance{ID: row.Str("id"), Action: row.Str("action"), State: row.Str("state"),
		ParentID: row.Str("parent_maintenance_id"), Preview: body, Digest: row.Str("preview_digest"),
		ExpiresAt: row.Str("preview_expires_at"), InventoryRevision: row.Int("inventory_revision"), Result: row.Str("result_json")}
}

func (s *Store) CreateMaintenancePreview(action, parent string, inventoryRevision int64, inventory []byte) (Maintenance, error) {
	switch action {
	case "cleanup_unused", "cleanup_legacy_cache", "reconnect_lab", "start_new_lab", "remove_lab", "retry_retirement", "force_stop":
	default:
		return Maintenance{}, ErrMaintenancePreview
	}
	if !json.Valid(inventory) || inventoryRevision < 0 || (action == "force_stop" || action == "retry_retirement") && parent == "" {
		return Maintenance{}, ErrMaintenancePreview
	}
	evidence, err := json.Marshal(struct {
		Action, Parent string
		Revision       int64
		Inventory      []byte
	}{action, parent, inventoryRevision, inventory})
	if err != nil {
		return Maintenance{}, err
	}
	m := Maintenance{ID: NewID("mt"), Action: action, State: MaintenancePreview, ParentID: parent,
		Preview: inventory, Digest: maintenanceDigest(evidence), ExpiresAt: time.Now().UTC().Add(maintenancePreviewLifetime).Format(time.RFC3339Nano),
		InventoryRevision: inventoryRevision}
	var parentID any
	if parent != "" {
		parentID = parent
	}
	now := Now()
	_, _, err = s.DB.Exec(`INSERT INTO maintenance(id,action,state,request_sha256,preview_body,preview_digest,preview_expires_at,
inventory_revision,parent_maintenance_id,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		m.ID, m.Action, m.State, m.Digest, m.Preview, m.Digest, m.ExpiresAt, m.InventoryRevision, parentID, now, now)
	return m, err
}

// ConfirmMaintenance consumes a matching preview under the same transaction
// that reserves the maintenance gate. Replayed idempotency keys read the
// durable result even after expiration or completion.
func (s *Store) ConfirmMaintenance(id, digest, key string, observedRevision int64) (MaintenanceAdmission, error) {
	if strings.TrimSpace(key) == "" {
		return MaintenanceAdmission{}, ErrMaintenanceIdempotency
	}
	var result MaintenanceAdmission
	err := s.DB.Tx(func(tx *sqlite.Tx) error {
		known, err := tx.QueryRow("SELECT * FROM maintenance WHERE idempotency_key=?", key)
		if err == nil {
			if known.Str("id") != id || known.Str("preview_digest") != digest {
				return ErrMaintenanceIdempotency
			}
			result.Maintenance = maintenanceRow(known)
			return nil
		}
		if !errors.Is(err, sqlite.ErrNoRows) {
			return err
		}
		row, err := tx.QueryRow("SELECT * FROM maintenance WHERE id=?", id)
		if errors.Is(err, sqlite.ErrNoRows) {
			return ErrMaintenancePreview
		}
		if err != nil {
			return err
		}
		m := maintenanceRow(row)
		expiry, err := time.Parse(time.RFC3339Nano, m.ExpiresAt)
		if err != nil || !time.Now().Before(expiry) || m.State != MaintenancePreview ||
			m.Digest != digest || m.InventoryRevision != observedRevision {
			return ErrMaintenancePreview
		}
		if err := reserveMaintenance(tx, m); err != nil {
			return err
		}
		if m.ParentID != "" && (m.Action == "remove_lab" || m.Action == "cleanup_unused") {
			// Transfer the existing gate only after every old effect settled.
			// The confirmed preview still identifies the parent and its scope.
			if _, err := tx.QueryRow(`SELECT 1 FROM lifecycle_effect WHERE maintenance_id=?
AND state IN ('intent','failed','unresolved') LIMIT 1`, m.ParentID); !errors.Is(err, sqlite.ErrNoRows) {
				if err != nil {
					return err
				}
				return ErrMaintenanceUnreconciled
			}
			if _, _, err := tx.Exec(`UPDATE maintenance SET state='cancelled',updated_at=? WHERE id=?`, Now(), m.ParentID); err != nil {
				return err
			}
		}
		_, _, err = tx.Exec("UPDATE maintenance SET state='running', idempotency_key=?, updated_at=? WHERE id=?",
			key, Now(), m.ID)
		if err == nil {
			m.State = MaintenanceRunning
			result = MaintenanceAdmission{Maintenance: m, Acquired: true}
		}
		return err
	})
	if err != nil {
		return MaintenanceAdmission{}, err
	}
	return result, nil
}

// BeginStopAll reserves the same gate for a direct, non-destructive attempt.
func (s *Store) BeginStopAll(key string, body []byte) (MaintenanceAdmission, error) {
	return s.beginDirectMaintenance("stop_all", key, body)
}

// BeginBootstrapMaintenance reserves provisioning for an already approved
// bootstrap request. Stored setup plans do not reserve the gate.
func (s *Store) BeginBootstrapMaintenance(key string, body []byte) (MaintenanceAdmission, error) {
	return s.beginDirectMaintenance("bootstrap", key, body)
}

// BeginLegacyReconciliation reserves read-only engine reconciliation and the
// publication of independently verified historical identities.
func (s *Store) BeginLegacyReconciliation(key string, body []byte) (MaintenanceAdmission, error) {
	return s.beginDirectMaintenance("legacy_reconcile", key, body)
}

func (s *Store) beginDirectMaintenance(action, key string, body []byte) (MaintenanceAdmission, error) {
	if strings.TrimSpace(key) == "" || !json.Valid(body) {
		return MaintenanceAdmission{}, ErrMaintenanceIdempotency
	}
	digest := maintenanceDigest(body)
	var result MaintenanceAdmission
	err := s.DB.Tx(func(tx *sqlite.Tx) error {
		known, err := tx.QueryRow("SELECT * FROM maintenance WHERE idempotency_key=?", key)
		if err == nil {
			if known.Str("action") != action || known.Str("request_sha256") != digest {
				return ErrMaintenanceIdempotency
			}
			result.Maintenance = maintenanceRow(known)
			return nil
		}
		if !errors.Is(err, sqlite.ErrNoRows) {
			return err
		}
		m := Maintenance{ID: NewID("mt"), Action: action, State: MaintenanceRunning}
		if err := reserveMaintenance(tx, m); err != nil {
			return err
		}
		now := Now()
		_, _, err = tx.Exec(`INSERT INTO maintenance(id,action,state,idempotency_key,request_sha256,created_at,updated_at)
VALUES(?,?,?,?,?,?,?)`, m.ID, m.Action, m.State, key, digest, now, now)
		if err == nil {
			result = MaintenanceAdmission{Maintenance: m, Acquired: true}
		}
		return err
	})
	if err != nil {
		return MaintenanceAdmission{}, err
	}
	return result, nil
}

func reserveMaintenance(tx *sqlite.Tx, m Maintenance) error {
	const active = "('running','attention_required','interrupted')"
	rows, err := tx.Query("SELECT id, action, state, parent_maintenance_id FROM maintenance WHERE state IN " + active)
	if err != nil {
		return err
	}
	if m.ParentID == "" {
		if len(rows) != 0 {
			return ErrMaintenanceBusy
		}
		return nil
	}
	if len(rows) != 1 || rows[0].Str("id") != m.ParentID ||
		rows[0].Str("state") != MaintenanceAttention {
		return ErrMaintenanceBusy
	}
	parentAction := m.Action
	switch m.Action {
	case "force_stop":
		parentAction = "stop_all"
	case "retry_retirement":
		parentAction = "remove_lab"
	}
	if parentAction != rows[0].Str("action") {
		return ErrMaintenancePreview
	}
	return nil
}

func (s *Store) BeginMaintenanceEffect(id string, seq int, effect MaintenanceEffect) error {
	if effect.Kind == "" || effect.Name == "" || effect.Identity == "" || effect.Action == "" {
		return ErrMaintenancePreview
	}
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		row, err := tx.QueryRow("SELECT state FROM maintenance WHERE id=?", id)
		if err != nil {
			return err
		}
		if row.Str("state") != MaintenanceRunning {
			return ErrMaintenanceBusy
		}
		var objectID any
		if effect.ObjectID != "" {
			objectID = effect.ObjectID
		}
		_, _, err = tx.Exec(`INSERT INTO lifecycle_effect(maintenance_id,seq,owned_object_id,kind,name,identity,effect,state,at)
VALUES(?,?,?,?,?,?,?,'intent',?)`, id, seq, objectID, effect.Kind, effect.Name, effect.Identity, effect.Action, Now())
		return err
	})
}

func (s *Store) ObserveMaintenanceEffect(id string, seq int, state, detail string) error {
	switch state {
	case "done", "failed", "unresolved", "preserved":
	default:
		return ErrMaintenancePreview
	}
	_, n, err := s.DB.Exec(`UPDATE lifecycle_effect SET state=?,detail=?,at=? WHERE maintenance_id=? AND seq=?
AND state IN ('intent','unresolved','failed')`, state, detail, Now(), id, seq)
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrMaintenanceUnreconciled
	}
	return nil
}

// FinishMaintenance only releases the gate after every recorded effect is
// settled. Cancellation of a stopped worker does not prove daemon outcomes.
func (s *Store) FinishMaintenance(id, state string, result []byte) error {
	switch state {
	case MaintenanceAttention, MaintenanceInterrupted, MaintenanceSucceeded, MaintenanceCancelled:
	default:
		return ErrMaintenancePreview
	}
	if !json.Valid(result) {
		return ErrMaintenancePreview
	}
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		if state == MaintenanceSucceeded || state == MaintenanceCancelled {
			// A parent cannot release an active continuation or any unresolved
			// receipt in its own journal.
			r, err := tx.QueryRow(`SELECT 1 FROM lifecycle_effect WHERE maintenance_id=?
AND state IN ('intent','failed','unresolved')
UNION ALL SELECT 1 FROM maintenance WHERE parent_maintenance_id=? AND state IN ('running','interrupted','attention_required') LIMIT 1`, id, id)
			if err == nil && r != nil {
				return ErrMaintenanceUnreconciled
			}
			if err != nil && !errors.Is(err, sqlite.ErrNoRows) {
				return err
			}
		}
		_, n, err := tx.Exec(`UPDATE maintenance SET state=?, result_json=?, updated_at=? WHERE id=?
AND state IN ('running','attention_required','interrupted')`, state, string(result), Now(), id)
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrMaintenanceBusy
		}
		return nil
	})
}

func maintenanceDigest(body []byte) string {
	digest := sha256.Sum256(body)
	return hex.EncodeToString(digest[:])
}
