// Package store owns the lab's SQLite metadata: entities from spec §9,
// the operation journal and audit events. Files and model weights stay on
// the filesystem; only references live here.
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
var SchemaVersion = 2

var migrations = map[int]string{
	1: `
CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL, version INTEGER NOT NULL DEFAULT 1);
CREATE TABLE app (
  id TEXT PRIMARY KEY, profile TEXT NOT NULL DEFAULT 'cloud', name TEXT NOT NULL,
  recipe_id TEXT NOT NULL, recipe_digest TEXT NOT NULL, install_kind TEXT NOT NULL,
  state TEXT NOT NULL, installed_version TEXT, ui_url TEXT, compose_project TEXT,
  prior_config TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL, version INTEGER NOT NULL DEFAULT 1);
CREATE TABLE release (
  id INTEGER PRIMARY KEY, app_id TEXT NOT NULL, version_label TEXT NOT NULL, digest TEXT,
  source_url TEXT, retrieved_at TEXT, UNIQUE(app_id, version_label));
CREATE TABLE feature (
  id INTEGER PRIMARY KEY, recipe_id TEXT NOT NULL, feature_id TEXT NOT NULL, state TEXT NOT NULL,
  reason TEXT, evidence_json TEXT, assessed_at TEXT NOT NULL, UNIQUE(recipe_id, feature_id));
CREATE TABLE provider_route (
  id TEXT PRIMARY KEY, app_id TEXT, provider TEXT NOT NULL, kind TEXT NOT NULL,
  state TEXT NOT NULL, experimental INTEGER NOT NULL DEFAULT 0, enabled INTEGER NOT NULL DEFAULT 0,
  secret_ref TEXT, cap_json TEXT, auth_dir TEXT, updated_at TEXT NOT NULL, version INTEGER NOT NULL DEFAULT 1);
CREATE TABLE workspace (
  id TEXT PRIMARY KEY, zone TEXT NOT NULL CHECK(zone IN ('cloud','private')), root TEXT NOT NULL,
  created_at TEXT NOT NULL);
CREATE TABLE folder (
  id TEXT PRIMARY KEY, label TEXT NOT NULL, zone TEXT NOT NULL, path TEXT NOT NULL UNIQUE,
  shareable INTEGER NOT NULL DEFAULT 1, app_id TEXT, kind TEXT NOT NULL, version INTEGER NOT NULL DEFAULT 1);
CREATE TABLE grant_ (
  id INTEGER PRIMARY KEY, folder_id TEXT NOT NULL REFERENCES folder(id), app_id TEXT NOT NULL,
  access TEXT NOT NULL CHECK(access IN ('none','read','read_write')), target TEXT NOT NULL,
  state TEXT NOT NULL CHECK(state IN ('pending','applied','revoked')), updated_at TEXT NOT NULL,
  version INTEGER NOT NULL DEFAULT 1, UNIQUE(folder_id, app_id));
CREATE TABLE artifact (
  digest TEXT PRIMARY KEY, kind TEXT NOT NULL, path TEXT, size_bytes INTEGER, format TEXT,
  architecture TEXT, quantisation TEXT, provenance TEXT, external INTEGER NOT NULL DEFAULT 0,
  verification TEXT, created_at TEXT NOT NULL);
CREATE TABLE artifact_reference (
  digest TEXT NOT NULL REFERENCES artifact(digest), app_id TEXT NOT NULL, role TEXT NOT NULL,
  PRIMARY KEY(digest, app_id, role));
CREATE TABLE install_plan (
  id TEXT PRIMARY KEY, app_id TEXT NOT NULL, kind TEXT NOT NULL, body_json TEXT NOT NULL,
  binding_digest TEXT NOT NULL, status TEXT NOT NULL CHECK(status IN ('proposed','approved','cancelled','superseded','applied')),
  requested_by TEXT NOT NULL, approved_at TEXT, created_at TEXT NOT NULL, version INTEGER NOT NULL DEFAULT 1);
CREATE TABLE operation (
  id TEXT PRIMARY KEY, plan_id TEXT, app_id TEXT NOT NULL, profile TEXT NOT NULL, kind TEXT NOT NULL,
  state TEXT NOT NULL, idempotency_key TEXT UNIQUE, error TEXT, created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL, version INTEGER NOT NULL DEFAULT 1);
CREATE TABLE operation_step (
  id INTEGER PRIMARY KEY, operation_id TEXT NOT NULL REFERENCES operation(id), seq INTEGER NOT NULL,
  name TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('intent','done','failed','skipped')),
  detail TEXT, side_effects TEXT, started_at TEXT NOT NULL, finished_at TEXT, UNIQUE(operation_id, seq));
CREATE TABLE transfer (
  id TEXT PRIMARY KEY, source_folder TEXT NOT NULL, dest_folder TEXT NOT NULL, source_app TEXT,
  dest_app TEXT, classification TEXT NOT NULL, files_json TEXT NOT NULL, state TEXT NOT NULL,
  approved_by_human INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL);
CREATE TABLE quota_sample (
  id INTEGER PRIMARY KEY, route_id TEXT NOT NULL, sampled_at TEXT NOT NULL, body_json TEXT NOT NULL);
CREATE TABLE verification (
  id INTEGER PRIMARY KEY, app_id TEXT NOT NULL, app_version TEXT, platform TEXT NOT NULL,
  route TEXT NOT NULL, feature TEXT NOT NULL, result TEXT NOT NULL, detail TEXT, verified_at TEXT NOT NULL);
CREATE TABLE audit_event (
  id INTEGER PRIMARY KEY, at TEXT NOT NULL, actor TEXT NOT NULL, action TEXT NOT NULL,
  subject TEXT, detail TEXT);
CREATE INDEX op_app ON operation(app_id, state);
CREATE INDEX step_op ON operation_step(operation_id);
`,
	// 2: UI simplification v1.1. Bound private-to-cloud transfers with
	// per-file intent and outcome, operation recovery metadata and
	// verification rows scoped to the operation that produced them.
	// Existing transfers and history are preserved; legacy operations have
	// no recovery metadata and are treated as unknown.
	2: `
CREATE TABLE transfer_preview (
  id TEXT PRIMARY KEY, binding_json TEXT NOT NULL, binding_digest TEXT NOT NULL,
  created_at TEXT NOT NULL, expires_at TEXT NOT NULL);
ALTER TABLE transfer ADD COLUMN preview_ref TEXT;
ALTER TABLE transfer ADD COLUMN updated_at TEXT;
CREATE UNIQUE INDEX transfer_by_preview ON transfer(preview_ref) WHERE preview_ref IS NOT NULL;
CREATE TABLE transfer_item (
  transfer_id TEXT NOT NULL REFERENCES transfer(id), seq INTEGER NOT NULL, source TEXT NOT NULL,
  dest TEXT NOT NULL, dir INTEGER NOT NULL DEFAULT 0, bytes INTEGER NOT NULL, preview_sha256 TEXT,
  staging TEXT, state TEXT NOT NULL CHECK(state IN ('pending','staged','complete','failed','needs_review','unresolved')),
  sha256 TEXT, error TEXT, updated_at TEXT NOT NULL, PRIMARY KEY(transfer_id, seq));
ALTER TABLE operation ADD COLUMN recovery TEXT;
ALTER TABLE verification ADD COLUMN operation_id TEXT;
`,
}

// Store wraps the database.
type Store struct {
	DB   *sqlite.DB
	path string
}

// ErrStale is returned when an optimistic version check fails.
var ErrStale = errors.New("stale version: the resource changed since it was read")

// Open opens the store and applies migrations. Before a schema upgrade it
// checkpoints and keeps one previous snapshot next to the database.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	db, err := sqlite.Open(path)
	if err != nil {
		return nil, err
	}
	s := &Store{DB: db, path: path}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.DB.Close() }

func (s *Store) migrate() error {
	r, err := s.DB.QueryRow("PRAGMA user_version")
	if err != nil {
		return err
	}
	cur := int(r.Int("user_version"))
	if cur > SchemaVersion {
		return fmt.Errorf("database schema %d is newer than this lab (%d); restore the matching release", cur, SchemaVersion)
	}
	if cur == SchemaVersion {
		return nil
	}
	if cur > 0 {
		snap := s.path + fmt.Sprintf(".v%d.snapshot", cur)
		_ = os.Remove(snap)
		if _, err := s.DB.Query("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			return err
		}
		if _, _, err := s.DB.Exec("VACUUM INTO ?", snap); err != nil {
			return fmt.Errorf("snapshot before migration: %w", err)
		}
	}
	for v := cur + 1; v <= SchemaVersion; v++ {
		sql := migrations[v]
		if err := s.DB.Tx(func(tx *sqlite.Tx) error {
			if err := runScript(tx, sql); err != nil {
				return err
			}
			_, _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", v))
			return err
		}); err != nil {
			return fmt.Errorf("migration %d: %w", v, err)
		}
	}
	return nil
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
