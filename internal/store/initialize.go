package store

import (
	"errors"
	"os"
	"path/filepath"
)

// InitializeCurrent constructs the current schema in a private sibling file
// and publishes it without replacing an existing database. The caller records
// the initialization intent first. An interrupted unpublished stage remains
// evidence and is never mistaken for a current database.
func InitializeCurrent(path, key, attempt string) error {
	stage, err := os.CreateTemp(filepath.Dir(path), ".initializing-db-")
	if err != nil {
		return err
	}
	name := stage.Name()
	if err := stage.Close(); err != nil {
		return err
	}
	// openAtSchema refuses empty pre-existing files. Initialize the reserved
	// inode through the same SQLite settings and SQL construction steps.
	s, err := openFreshStage(name)
	if err != nil {
		return err
	}
	if err := s.SetSetting(key, attempt, 0); err != nil {
		return errors.Join(err, s.Close())
	}
	// Leaving WAL mode checkpoints all writes into the staged inode before
	// another filename can become visible.
	row, err := s.DB.QueryRow("PRAGMA journal_mode=DELETE")
	if err == nil && row.Str("journal_mode") != "delete" {
		err = errors.New("could not checkpoint the new database")
	}
	if err := errors.Join(err, s.Close()); err != nil {
		return err
	}
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := PublishTemporary(name, path); err != nil {
		return err
	}
	if err := os.Remove(name); err != nil {
		return err
	}
	return syncParent(path)
}
