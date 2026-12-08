package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
)

// Schema 3 preserves the existing operation and lifecycle effect journals.
// A lifecycle effect belongs to either a real app operation or a maintenance
// action. Historical rows deliberately acquire no ownership authority.
const lifecycleSafetySchema = `
CREATE TABLE maintenance (
  id TEXT NOT NULL PRIMARY KEY,
  action TEXT NOT NULL,
  state TEXT NOT NULL CHECK(state IN ('preview','running','attention_required','interrupted','succeeded','cancelled')),
  idempotency_key TEXT UNIQUE, request_sha256 TEXT NOT NULL,
  preview_body BLOB, preview_digest TEXT, preview_expires_at TEXT,
  inventory_revision INTEGER, result_json TEXT, shutdown_continuation TEXT,
  parent_maintenance_id TEXT REFERENCES maintenance(id) CHECK(parent_maintenance_id <> id),
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
  CHECK((preview_body IS NULL AND preview_digest IS NULL AND preview_expires_at IS NULL)
     OR (preview_body IS NOT NULL AND preview_digest IS NOT NULL AND preview_expires_at IS NOT NULL))
);
CREATE TABLE owned_object (
  id TEXT NOT NULL PRIMARY KEY,
  lab_id TEXT NOT NULL, engine_id TEXT,
  kind TEXT NOT NULL CHECK(kind IN ('container','network','volume','image_ref','local_path')),
  locator TEXT NOT NULL, creation_token TEXT, observed_identity TEXT,
  provenance TEXT NOT NULL CHECK(provenance IN ('created','borrowed','legacy_verified','unresolved')),
  state TEXT NOT NULL CHECK(state IN ('planned','present','removing','absent','unresolved')),
  owner_scope TEXT NOT NULL, owner_id TEXT NOT NULL,
  source_operation_id TEXT REFERENCES operation(id), source_maintenance_id TEXT REFERENCES maintenance(id),
  expected_config_digest TEXT,
  revision INTEGER NOT NULL DEFAULT 1, created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
  CHECK(source_operation_id IS NULL OR source_maintenance_id IS NULL),
  CHECK((kind = 'local_path' AND engine_id IS NULL)
     OR (kind <> 'local_path' AND engine_id IS NOT NULL AND engine_id <> ''))
);
CREATE INDEX owned_object_locator ON owned_object(lab_id, kind, locator);
CREATE TABLE local_temporary (
  id TEXT NOT NULL PRIMARY KEY, owner_kind TEXT NOT NULL, owner_id TEXT NOT NULL,
  parent TEXT NOT NULL, parent_identity TEXT NOT NULL, name TEXT NOT NULL,
  identity TEXT, state TEXT NOT NULL CHECK(state IN ('planned','present','removing','absent','unresolved')),
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE TABLE owned_object_reference (
  object_id TEXT NOT NULL REFERENCES owned_object(id),
  owner_type TEXT NOT NULL, owner_id TEXT NOT NULL,
  role TEXT NOT NULL CHECK(role IN ('attempt','runtime','data','recovery','infrastructure')),
  state TEXT NOT NULL CHECK(state IN ('active','retired')),
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
  PRIMARY KEY(object_id, owner_type, owner_id, role)
);
ALTER TABLE operation_step ADD COLUMN owned_object_id TEXT REFERENCES owned_object(id);
ALTER TABLE lifecycle_effect RENAME TO lifecycle_effect_v2;
CREATE TABLE lifecycle_effect (
  operation_id TEXT REFERENCES operation(id), maintenance_id TEXT REFERENCES maintenance(id),
  seq INTEGER NOT NULL, owned_object_id TEXT REFERENCES owned_object(id),
  kind TEXT NOT NULL, name TEXT NOT NULL, identity TEXT NOT NULL, effect TEXT NOT NULL,
  state TEXT NOT NULL CHECK(state IN ('intent','done','failed','unresolved','preserved')),
  detail TEXT, at TEXT NOT NULL,
  CHECK((operation_id IS NULL) <> (maintenance_id IS NULL)),
  UNIQUE(operation_id, seq), UNIQUE(maintenance_id, seq)
);
INSERT INTO lifecycle_effect(operation_id,seq,kind,name,identity,effect,state,detail,at)
  SELECT operation_id,seq,kind,name,identity,effect,state,detail,at FROM lifecycle_effect_v2;
DROP TABLE lifecycle_effect_v2;
`

func migrateV3(tx *sqlite.Tx) error {
	row, err := tx.QueryRow("SELECT value FROM settings WHERE key='bootstrap.attempt'")
	if errors.Is(err, sqlite.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if raw := row.Str("value"); raw != "" {
		digest := sha256.Sum256([]byte(raw))
		sha := hex.EncodeToString(digest[:])
		// Retain the exact legacy value, even if malformed. It is diagnostic
		// evidence only and does not establish any resource ownership.
		result, err := json.Marshal(map[string]string{"legacy_bootstrap_attempt": raw})
		if err != nil {
			return err
		}
		now := Now()
		if _, _, err := tx.Exec(`INSERT INTO maintenance(id,action,state,request_sha256,result_json,created_at,updated_at)
VALUES(?,'legacy_bootstrap','interrupted',?,?,?,?)`, "bootstrap_legacy_"+sha, sha, string(result), now, now); err != nil {
			return err
		}
	}
	_, _, err = tx.Exec("DELETE FROM settings WHERE key='bootstrap.attempt'")
	return err
}
