// Package store owns ATL's SQLite metadata (spec v1.3 §5): requests,
// immutable proposals, approvals, operations, per-step intent and results,
// manifests, verification reports, resources and grants, route references and
// transfer receipts. Credentials and OAuth state stay outside the database.
package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
)

// SchemaVersion is the current schema version stored in PRAGMA user_version.
const SchemaVersion = 4

// PriorSafetySchema is the sole schema supported by normal forward admission.
const PriorSafetySchema = 3

const legacySchemaVersion = 2

var migrations = map[int]string{
	1: `
CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL, version INTEGER NOT NULL DEFAULT 1);
CREATE TABLE app (
  id TEXT PRIMARY KEY, name TEXT NOT NULL, target_json TEXT NOT NULL,
  management_kind TEXT NOT NULL CHECK(management_kind IN ('managed','external','shortcut','pending')),
  interface_kind TEXT, state TEXT NOT NULL, private INTEGER NOT NULL DEFAULT 0,
  manifest_json TEXT, manifest_operation TEXT, observed_version TEXT, prior_manifest_json TEXT,
  runtime_json TEXT, prior_runtime_json TEXT,
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL, version INTEGER NOT NULL DEFAULT 1);
CREATE TABLE operation (
  id TEXT PRIMARY KEY, app_id TEXT NOT NULL REFERENCES app(id), action TEXT NOT NULL,
  state TEXT NOT NULL, attempt_of TEXT, idempotency_key TEXT UNIQUE, request_sha256 TEXT NOT NULL,
  request_json TEXT NOT NULL, installer_route_id TEXT, current_revision INTEGER NOT NULL DEFAULT 0,
  current_digest TEXT, approved_revision INTEGER, approved_digest TEXT, approval_consumed INTEGER NOT NULL DEFAULT 0,
  current_step TEXT, error_json TEXT, recovery_json TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
  version INTEGER NOT NULL DEFAULT 1);
CREATE UNIQUE INDEX one_active_mutation ON operation(app_id)
  WHERE state IN ('researching','awaiting_approval','applying','verifying','interrupted');
CREATE TABLE proposal (
  operation_id TEXT NOT NULL REFERENCES operation(id), revision INTEGER NOT NULL, body BLOB NOT NULL,
  sha256 TEXT NOT NULL, status TEXT NOT NULL CHECK(status IN ('current','superseded','approved','rejected')),
  created_at TEXT NOT NULL, PRIMARY KEY(operation_id, revision));
CREATE TABLE operation_message (
  id INTEGER PRIMARY KEY, operation_id TEXT NOT NULL REFERENCES operation(id), role TEXT NOT NULL,
  body TEXT NOT NULL, at TEXT NOT NULL);
CREATE TABLE operation_step (
  operation_id TEXT NOT NULL REFERENCES operation(id), revision INTEGER NOT NULL, step_id TEXT NOT NULL,
  seq INTEGER NOT NULL, action TEXT NOT NULL, ownership_label TEXT NOT NULL,
  state TEXT NOT NULL CHECK(state IN ('intent','done','failed','skipped')),
  observation_json TEXT, output TEXT, output_truncated INTEGER NOT NULL DEFAULT 0, exit_status INTEGER,
  error TEXT, started_at TEXT NOT NULL, finished_at TEXT, PRIMARY KEY(operation_id, revision, step_id));
CREATE TABLE verification_report (
  operation_id TEXT NOT NULL REFERENCES operation(id), revision INTEGER NOT NULL, body BLOB NOT NULL,
  result TEXT NOT NULL, at TEXT NOT NULL, PRIMARY KEY(operation_id, revision));
CREATE TABLE evidence_source (
  id TEXT PRIMARY KEY, operation_id TEXT, requested_url TEXT NOT NULL, canonical_url TEXT NOT NULL,
  status INTEGER NOT NULL, content_type TEXT, retrieved_at TEXT NOT NULL, bytes INTEGER NOT NULL,
  text_sha256 TEXT NOT NULL, text TEXT NOT NULL);
CREATE TABLE resource (
  id TEXT PRIMARY KEY, owner TEXT NOT NULL, kind TEXT NOT NULL
    CHECK(kind IN ('folder','model','volume','device','endpoint','destination','credential','port')),
  label TEXT NOT NULL, location TEXT NOT NULL,
  sensitivity TEXT NOT NULL CHECK(sensitivity IN ('public','normal','private','secret')),
  detail_json TEXT, created_at TEXT NOT NULL, version INTEGER NOT NULL DEFAULT 1, UNIQUE(kind, location, owner));
CREATE TABLE grant_ (
  id TEXT PRIMARY KEY, resource_id TEXT NOT NULL, subject TEXT NOT NULL,
  mode TEXT NOT NULL, destination TEXT, scope TEXT NOT NULL CHECK(scope IN ('operation','runtime')),
  operation_id TEXT, state TEXT NOT NULL CHECK(state IN ('proposed','provisional','committed','revoked')),
  runtime_identity TEXT, expires_at TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
  version INTEGER NOT NULL DEFAULT 1);
CREATE INDEX grant_subject ON grant_(subject, state);
CREATE TABLE route (
  id TEXT PRIMARY KEY, kind TEXT NOT NULL CHECK(kind IN ('chatgpt_subscription','claude_subscription','local','openrouter')),
  label TEXT NOT NULL, model TEXT NOT NULL, endpoint TEXT, billing_basis TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 0, experimental INTEGER NOT NULL DEFAULT 0,
  connection TEXT NOT NULL DEFAULT 'not_checked', cap_json TEXT, evidence_json TEXT, consumers_json TEXT NOT NULL DEFAULT '[]',
  secret_name TEXT, checked_at TEXT, updated_at TEXT NOT NULL, version INTEGER NOT NULL DEFAULT 1);
CREATE TABLE route_charge (
  id INTEGER PRIMARY KEY, route_id TEXT NOT NULL, consumer TEXT NOT NULL, operation_id TEXT,
  amount_micros INTEGER, currency TEXT, basis TEXT NOT NULL, at TEXT NOT NULL);
CREATE TABLE artifact (
  digest TEXT PRIMARY KEY, kind TEXT NOT NULL, path TEXT, size_bytes INTEGER, format TEXT,
  architecture TEXT, quantisation TEXT, provenance TEXT, external INTEGER NOT NULL DEFAULT 0,
  verification TEXT, created_at TEXT NOT NULL);
CREATE TABLE artifact_reference (
  digest TEXT NOT NULL REFERENCES artifact(digest), app_id TEXT NOT NULL, role TEXT NOT NULL,
  PRIMARY KEY(digest, app_id, role));
CREATE TABLE transfer_preview (
  id TEXT PRIMARY KEY, source_resource TEXT NOT NULL, dest_resource TEXT NOT NULL, body BLOB NOT NULL,
  sha256 TEXT NOT NULL, expires_at TEXT NOT NULL, consumed INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL);
CREATE TABLE transfer (
  id TEXT PRIMARY KEY, preview_id TEXT NOT NULL UNIQUE REFERENCES transfer_preview(id), state TEXT NOT NULL,
  receipt_json TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE transfer_item (
  transfer_id TEXT NOT NULL REFERENCES transfer(id), seq INTEGER NOT NULL, dest TEXT NOT NULL,
  sha256 TEXT NOT NULL, staging TEXT, state TEXT NOT NULL CHECK(state IN ('pending','staged','complete','failed','unresolved')),
  error TEXT, PRIMARY KEY(transfer_id, seq));
CREATE TABLE audit_event (
  id INTEGER PRIMARY KEY, at TEXT NOT NULL, actor TEXT NOT NULL, action TEXT NOT NULL,
  subject TEXT, detail TEXT);
CREATE INDEX op_app ON operation(app_id, created_at);
`,
	// v2 (lifecycle and private parity amendment, additive): single-use
	// lifecycle previews bound to an inventory digest, a per-resource
	// lifecycle effect journal and the reinstall record. Data mapping of
	// legacy records runs in post[2] inside the same transaction.
	2: `
CREATE TABLE lifecycle_preview (
  id TEXT PRIMARY KEY, app_id TEXT NOT NULL REFERENCES app(id), action TEXT NOT NULL,
  body BLOB NOT NULL, digest TEXT NOT NULL, expires_at TEXT NOT NULL,
  state TEXT NOT NULL CHECK(state IN ('open','consumed','cancelled')), operation_id TEXT,
  created_at TEXT NOT NULL);
CREATE TABLE lifecycle_effect (
  operation_id TEXT NOT NULL REFERENCES operation(id), seq INTEGER NOT NULL,
  kind TEXT NOT NULL, name TEXT NOT NULL, identity TEXT NOT NULL, effect TEXT NOT NULL,
  state TEXT NOT NULL CHECK(state IN ('intent','done','failed','unresolved','preserved')),
  detail TEXT, at TEXT NOT NULL, PRIMARY KEY(operation_id, seq));
CREATE TABLE reinstall_record (
  app_id TEXT PRIMARY KEY REFERENCES app(id), body BLOB NOT NULL, sha256 TEXT NOT NULL,
  verified_operation TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('current','retired')),
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
`,
	3: lifecycleSafetySchema,
}

// post holds data migrations that run in the same transaction as the
// schema step with the same number.
var post = map[int]func(tx *sqlite.Tx) error{2: migrateV2, 3: migrateV3, 4: revokeLegacyApprovals}

func revokeLegacyApprovals(tx *sqlite.Tx) error {
	const pending = `SELECT id FROM operation WHERE action IN ('install','configure','update','repair')
AND state IN ('researching','awaiting_approval') AND installer_route_id IS NOT NULL AND installer_route_id <> ''`
	for _, query := range []string{
		`UPDATE proposal SET status='rejected' WHERE status='current' AND operation_id IN (` + pending + `)`,
		`UPDATE grant_ SET state='revoked', version=version+1 WHERE state='proposed' AND operation_id IN (` + pending + `)`,
		`UPDATE operation SET state='cancelled', approved_revision=NULL, approved_digest=NULL, approval_consumed=0,
		current_step=NULL, error_json='{"code":"prepare_again","reason":"Prepare a new deterministic installation plan.","retryable":false}', version=version+1
		WHERE id IN (` + pending + `)`,
	} {
		if _, _, err := tx.Exec(query); err != nil {
			return err
		}
	}
	return nil
}

// AdvanceSafetyMetadata commits the forward-only format change. Its caller
// holds the lifetime locks and has verified the existing lab's engine claim.
func AdvanceSafetyMetadata(path string) error {
	db, err := sqlite.OpenExisting(path)
	if err != nil {
		return err
	}
	defer db.Close()
	return db.Tx(func(tx *sqlite.Tx) error {
		v, err := tx.QueryRow("PRAGMA user_version")
		if err != nil || v.Int("user_version") != PriorSafetySchema {
			return errors.New("metadata changed before the schema transition")
		}
		pending, err := tx.QueryRow(`SELECT
		(SELECT COUNT(*) FROM operation WHERE state IN ('applying','verifying','interrupted'))
		+ (SELECT COUNT(*) FROM maintenance WHERE state IN ('running','attention_required','interrupted'))
		+ (SELECT COUNT(*) FROM grant_ WHERE state='provisional') AS unresolved`)
		if err != nil || pending.Int("unresolved") != 0 {
			return errors.New("resolve interrupted lab effects with the previous package before advancing metadata")
		}
		if err := revokeLegacyApprovals(tx); err != nil {
			return err
		}
		_, _, err = tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", SchemaVersion))
		return err
	})
}

// migrateV2 maps legacy records without inventing authority:
//   - a managed app recorded as "removed" keeps its resources but is marked
//     inspection_required: its volumes were created without a creation
//     marker, so ownership and generation cannot be proven for reinstall;
//   - pending private disclosure approvals made under the superseded rules
//     are discarded (they confer no authority in the amended design).
func migrateV2(tx *sqlite.Tx) error {
	if _, _, err := tx.Exec(`UPDATE app SET state='inspection_required', updated_at=? WHERE management_kind='managed' AND state='removed'`, Now()); err != nil {
		return err
	}
	_, _, err := tx.Exec(`DELETE FROM settings WHERE key LIKE 'release.pending:%' OR key LIKE 'release.approved:%'`)
	return err
}

// Store wraps the database.
type Store struct {
	DB   *sqlite.DB
	path string
}

// ErrStale is returned when an optimistic version check fails.
var ErrStale = errors.New("stale version: the resource changed since it was read")

// Open opens the store and applies migrations. Before a schema upgrade it
// keeps one consistent previous snapshot next to the database.
func Open(path string) (*Store, error) {
	return openAtSchema(path, SchemaVersion)
}

// OpenLegacy keeps the unfinished safety build on schema 2. The supervisor
// must acquire the lifetime lock before opening this store. Schema 3 must
// only become reachable after the migration and engine admission checks.
func OpenLegacy(path string) (*Store, error) {
	return openAtSchema(path, legacySchemaVersion)
}

func openAtSchema(path string, target int) (*Store, error) {
	return openAtSchemaWithSnapshot(path, target, nil)
}

func openAtSchemaWithSnapshot(path string, target int, approved *MigrationSnapshot) (*Store, error) {
	if err := checkExistingSchema(path, target); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return openWithSchema(path, target, approved)
}

func openFreshStage(path string) (*Store, error) {
	return openWithSchema(path, SchemaVersion, nil)
}

func openWithSchema(path string, target int, approved *MigrationSnapshot) (*Store, error) {
	db, err := sqlite.Open(path)
	if err != nil {
		return nil, err
	}
	s := &Store{DB: db, path: path}
	if err := s.migrate(target, approved); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// checkExistingSchema refuses corrupt or unsupported metadata before the
// writable connection can change the journal mode. Supervisor access holds
// the lifetime lock. The migration rechecks user_version on its connection.
func checkExistingSchema(path string, target int) error {
	current, err := MetadataSchema(path)
	if err != nil {
		return err
	}
	return checkSchemaVersion(current, target)
}

// MetadataSchema inspects a database without opening a writable connection.
// A missing database reports schema zero.
func MetadataSchema(path string) (int, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return 0, fmt.Errorf("cannot open existing metadata: %s is not a nonempty regular file", path)
	}
	db, err := sqlite.OpenReadOnly(path)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	row, err := db.QueryRow("PRAGMA user_version")
	if err != nil {
		return 0, err
	}
	return int(row.Int("user_version")), nil
}

// OpenExistingSafety only opens a database already at the current schema.
func OpenExistingSafety(path string) (*Store, error) {
	version, err := MetadataSchema(path)
	if err != nil {
		return nil, err
	}
	if version != SchemaVersion {
		return nil, fmt.Errorf("existing schema %d is not the admitted safety schema", version)
	}
	db, err := sqlite.OpenExisting(path)
	if err != nil {
		return nil, err
	}
	row, err := db.QueryRow("PRAGMA user_version")
	if err != nil || row.Int("user_version") != SchemaVersion {
		return nil, errors.Join(errors.New("metadata schema changed before opening"), err, db.Close())
	}
	return &Store{DB: db, path: path}, nil
}

func checkSchemaVersion(current, target int) error {
	if current < 0 || current > target {
		return fmt.Errorf("database schema %d is unsupported by this build (admitted through %d)", current, target)
	}
	return nil
}

// Close closes the database.
func (s *Store) Close() error { return s.DB.Close() }

func (s *Store) migrate(target int, approved *MigrationSnapshot) error {
	r, err := s.DB.QueryRow("PRAGMA user_version")
	if err != nil {
		return err
	}
	cur := int(r.Int("user_version"))
	if err := checkSchemaVersion(cur, target); err != nil {
		return err
	}
	if approved != nil && approved.Schema != cur {
		return errors.New("metadata schema changed after migration approval")
	}
	if cur == target {
		return nil
	}
	if cur > 0 && approved == nil {
		snap := s.path + fmt.Sprintf(".v%d.snapshot", cur)
		if err := s.snapshot(snap); err != nil {
			return fmt.Errorf("snapshot before migration: %w", err)
		}
	}
	for v := cur + 1; v <= target; v++ {
		sql := migrations[v]
		if err := s.DB.Tx(func(tx *sqlite.Tx) error {
			if err := runScript(tx, sql); err != nil {
				return err
			}
			if fn := post[v]; fn != nil {
				if err := fn(tx); err != nil {
					return err
				}
			}
			_, _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", v))
			return err
		}); err != nil {
			return fmt.Errorf("migration %d: %w", v, err)
		}
	}
	return nil
}

// snapshot builds a consistent copy on the same filesystem and publishes it
// only after its contents are durable. A failed copy preserves a prior snapshot.
func (s *Store) snapshot(dest string) error {
	parent := filepath.Dir(dest)
	stage, err := os.MkdirTemp(parent, ".snapshot-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	path := filepath.Join(stage, "metadata.db")
	// VACUUM INTO reads a consistent database view, including committed WAL
	// pages. The private staging directory protects it until it is chmodded.
	if _, _, err := s.DB.Exec("VACUUM INTO ?", path); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := file.Chmod(0o600); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	dir, err := os.Open(parent)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := os.Rename(path, dest); err != nil {
		return err
	}
	return dir.Sync()
}

func runScript(tx *sqlite.Tx, script string) error {
	for _, stmt := range splitStatements(script) {
		if _, _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// splitStatements splits on semicolons outside quotes. Migration SQL is
// trusted, so this does not need to handle triggers.
func splitStatements(s string) []string {
	var out []string
	start, inQ := 0, false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'':
			inQ = !inQ
		case ';':
			if !inQ {
				if t := trim(s[start:i]); t != "" {
					out = append(out, t)
				}
				start = i + 1
			}
		}
	}
	if t := trim(s[start:]); t != "" {
		out = append(out, t)
	}
	return out
}

func trim(s string) string {
	i, j := 0, len(s)
	for i < j && (s[i] == ' ' || s[i] == '\n' || s[i] == '\t' || s[i] == '\r') {
		i++
	}
	for j > i && (s[j-1] == ' ' || s[j-1] == '\n' || s[j-1] == '\t' || s[j-1] == '\r') {
		j--
	}
	return s[i:j]
}

// Now returns an RFC 3339 UTC timestamp.
func Now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// NewID returns a random identifier with a prefix.
func NewID(prefix string) string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}

// Audit records an admin-level event. Detail must already be redacted.
func (s *Store) Audit(actor, action, subject string, detail any) {
	var d string
	if detail != nil {
		if b, err := json.Marshal(detail); err == nil {
			d = string(b)
		}
	}
	_, _, _ = s.DB.Exec("INSERT INTO audit_event(at,actor,action,subject,detail) VALUES(?,?,?,?,?)", Now(), actor, action, subject, d)
}

// GetSetting returns a setting value and its version.
func (s *Store) GetSetting(key string) (string, int64, error) {
	r, err := s.DB.QueryRow("SELECT value, version FROM settings WHERE key=?", key)
	if errors.Is(err, sqlite.ErrNoRows) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	return r.Str("value"), r.Int("version"), nil
}

// SetSetting writes a setting if expectVersion matches (0 = must not exist,
// -1 = unconditional).
func (s *Store) SetSetting(key, value string, expectVersion int64) error {
	return s.DB.Tx(func(tx *sqlite.Tx) error {
		r, err := tx.QueryRow("SELECT version FROM settings WHERE key=?", key)
		switch {
		case errors.Is(err, sqlite.ErrNoRows):
			if expectVersion > 0 {
				return ErrStale
			}
			_, _, err = tx.Exec("INSERT INTO settings(key,value,version) VALUES(?,?,1)", key, value)
			return err
		case err != nil:
			return err
		}
		if expectVersion >= 0 && r.Int("version") != expectVersion {
			return ErrStale
		}
		_, _, err = tx.Exec("UPDATE settings SET value=?, version=version+1 WHERE key=?", value, key)
		return err
	})
}
