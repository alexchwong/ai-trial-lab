package store

import (
	"encoding/json"

	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
)

type ReconnectObject struct {
	ID, Identity, State string
	Revision            int64
}

// FinishEngineReconnect publishes the checked sidecar/marker result, updates
// observed engine object records and closes the same journal in one commit.
func (s *Store) FinishEngineReconnect(id, lab, previous, selected, established string, bindingRevision int64, objects []ReconnectObject, receipt []byte) error {
	if !json.Valid(receipt) || established == "" {
		return ErrMaintenancePreview
	}
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		if _, err := tx.QueryRow("SELECT id FROM maintenance WHERE id=? AND action='reconnect_lab' AND state='running'", id); err != nil {
			return err
		}
		now := Now()
		for _, object := range objects {
			if object.State != "present" && object.State != "absent" {
				return ErrOwnershipChanged
			}
			_, n, err := tx.Exec(`UPDATE owned_object SET engine_id=?,state=?,revision=revision+1,updated_at=?
WHERE id=? AND lab_id=? AND engine_id=? AND observed_identity=? AND revision=?`, selected, object.State,
				now, object.ID, lab, previous, object.Identity, object.Revision)
			if err != nil {
				return err
			}
			if n != 1 {
				return ErrOwnershipChanged
			}
		}
		_, n, err := tx.Exec(`UPDATE settings SET value=?,version=version+1 WHERE key='lifecycle.lab_binding' AND version=?`, established, bindingRevision)
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrStale
		}
		_, n, err = tx.Exec(`UPDATE lifecycle_effect SET state='done',detail=?,at=? WHERE maintenance_id=? AND seq=0 AND effect='reconnect' AND state='intent'`,
			"matching engine and claim observed", now, id)
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrMaintenanceUnreconciled
		}
		_, _, err = tx.Exec(`UPDATE maintenance SET state='succeeded',result_json=?,updated_at=? WHERE id=?`, string(receipt), now, id)
		return err
	})
}
