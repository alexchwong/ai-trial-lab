package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

var ErrPublicationUnverified = errors.New("file publication could not be verified as durable")

// LocalTemporary is an exclusive file used by one operation. The journal
// records the file and its parent before the caller can write its payload.
type LocalTemporary struct {
	File                                 *os.File
	Path                                 string
	store                                *Store
	id, parent, parentID, name, identity string
}

func localFileIdentity(info os.FileInfo) string {
	s := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d:%d", s.Dev, s.Ino, s.Uid)
}

func openTemporaryParent(path, expected string) (*os.Root, string, error) {
	actual, err := os.Lstat(path)
	if err != nil {
		return nil, "", err
	}
	if !actual.IsDir() {
		return nil, "", errors.New("temporary parent is not a real directory")
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, "", err
	}
	info, err := root.Stat(".")
	if err != nil || !os.SameFile(actual, info) || (expected != "" && expected != localFileIdentity(info)) {
		root.Close()
		return nil, "", errors.New("temporary parent identity changed")
	}
	return root, localFileIdentity(info), nil
}

// CreateLocalTemporary reserves a unique name in the exact selected parent.
// The owning caller has already validated that this directory is in scope.
func (s *Store) CreateLocalTemporary(parent, prefix, kind, owner string) (*LocalTemporary, error) {
	if prefix == "" || filepath.Base(prefix) != prefix || kind == "" || owner == "" {
		return nil, errors.New("temporary file requires an owning operation and a local filename")
	}
	parent, err := filepath.Abs(parent)
	if err != nil {
		return nil, err
	}
	requested, err := os.Lstat(parent)
	if err != nil || !requested.IsDir() {
		return nil, errors.New("temporary parent is not a real directory")
	}
	parent, err = filepath.EvalSymlinks(parent)
	if err != nil {
		return nil, err
	}
	root, parentID, err := openTemporaryParent(parent, localFileIdentity(requested))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	id := NewID("tmp")
	name := prefix + id
	local := &LocalTemporary{id: id, parent: parent, parentID: parentID, name: name, Path: filepath.Join(parent, name)}
	if s != nil {
		schema, err := s.DB.QueryRow("PRAGMA user_version")
		if err != nil {
			return nil, err
		}
		if schema.Int("user_version") == SchemaVersion {
			local.store = s
			now := Now()
			if _, _, err := s.DB.Exec(`INSERT INTO local_temporary(id,owner_kind,owner_id,parent,parent_identity,name,state,created_at,updated_at)
VALUES(?,?,?,?,?,?,'planned',?,?)`, id, kind, owner, parent, parentID, name, now, now); err != nil {
				return nil, fmt.Errorf("record temporary file intent: %w", err)
			}
		}
	}
	local.File, err = root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := local.File.Stat()
	if err != nil {
		local.File.Close()
		return nil, err
	}
	local.identity = localFileIdentity(info)
	if local.store != nil {
		if err := local.setState("planned", "present"); err != nil {
			local.File.Close()
			return nil, err
		}
	}
	return local, nil
}

func (l *LocalTemporary) setState(before, after string) error {
	_, affected, err := l.store.DB.Exec(`UPDATE local_temporary SET state=?,identity=?,updated_at=? WHERE id=? AND state=?`,
		after, l.identity, Now(), l.id, before)
	if err != nil {
		return fmt.Errorf("record temporary file %s: %w", after, err)
	}
	if affected != 1 {
		return errors.New("temporary file journal entry changed")
	}
	return nil
}

// Remove retires the exact file name. A published hard link has independent
// lifetime and is left in place. The caller must first close all handles.
func (l *LocalTemporary) Remove() error {
	return l.remove("present")
}

// PublishTemporary creates a new destination without replacing an existing
// file. The source must already have been flushed and be on this filesystem.
func PublishTemporary(source, destination string) error {
	if err := os.Link(source, destination); err != nil {
		return err
	}
	if err := syncParent(destination); err != nil {
		return errors.Join(ErrPublicationUnverified, err)
	}
	return nil
}

// publishGenerated replaces an existing regular file only if it is still
// the generated file observed by the caller before staging.
func publishGenerated(stage *LocalTemporary, destination string, previous os.FileInfo) error {
	current, err := os.Lstat(destination)
	switch {
	case previous == nil && errors.Is(err, os.ErrNotExist):
		return PublishTemporary(stage.Path, destination)
	case err != nil || previous == nil || !current.Mode().IsRegular() || !os.SameFile(previous, current) ||
		previous.Size() != current.Size() || previous.ModTime() != current.ModTime():
		return errors.New("generated file changed during staging")
	}
	if err := os.Rename(stage.Path, destination); err != nil {
		return err
	}
	if err := syncParent(destination); err != nil {
		return errors.Join(ErrPublicationUnverified, err)
	}
	return nil
}

// WriteGeneratedFile records a generated settings or download stage before
// storing bytes, then publishes from a fully flushed sibling file.
func (s *Store) WriteGeneratedFile(destination, owner string, data []byte, mode os.FileMode) (err error) {
	previous, err := os.Lstat(destination)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if previous != nil && !previous.Mode().IsRegular() {
		return errors.New("generated file destination is not a regular file")
	}
	stage, err := s.CreateLocalTemporary(filepath.Dir(destination), ".generated-", "generated_config", owner)
	if err != nil {
		return err
	}
	defer func() {
		_ = stage.File.Close()
		err = errors.Join(err, stage.Remove())
	}()
	if _, err := stage.File.Write(data); err != nil {
		return err
	}
	if err := stage.File.Chmod(mode); err != nil {
		return err
	}
	if err := stage.File.Sync(); err != nil {
		return err
	}
	if err := stage.File.Close(); err != nil {
		return err
	}
	return publishGenerated(stage, destination, previous)
}

func syncParent(path string) error {
	parent, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(parent.Sync(), parent.Close())
}

func (l *LocalTemporary) remove(state string) error {
	root, _, err := openTemporaryParent(l.parent, l.parentID)
	if err != nil {
		return err
	}
	defer root.Close()
	if filepath.Base(l.name) != l.name || !strings.HasSuffix(l.name, l.id) {
		return errors.New("invalid temporary file name")
	}
	info, err := root.Lstat(l.name)
	if errors.Is(err, os.ErrNotExist) {
		if l.store != nil {
			return l.setState(state, "absent")
		}
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || localFileIdentity(info) != l.identity {
		return errors.New("temporary file identity changed")
	}
	if l.store != nil && state == "present" {
		if err := l.setState("present", "removing"); err != nil {
			return err
		}
		state = "removing"
	}
	if err := root.Remove(l.name); err != nil {
		return err
	}
	if l.store != nil {
		return l.setState(state, "absent")
	}
	return nil
}

// RecoverLocalTemporaries runs under the supervisor lifetime lock before any
// application work starts. Only in-process copy owners are proven abandoned
// then. Helper/CLI inputs may still be in use after a supervisor crash.
func (s *Store) RecoverLocalTemporaries() (removed, preserved int, err error) {
	rows, err := s.DB.Query(`SELECT * FROM local_temporary WHERE state<>'absent' ORDER BY created_at,id`)
	if err != nil {
		return 0, 0, err
	}
	for _, r := range rows {
		state, kind := r.Str("state"), r.Str("owner_kind")
		if (state != "present" && state != "removing") || (kind != "model_copy" && kind != "transfer_copy" && kind != "transfer_publish" && kind != "generated_config") {
			preserved++
			continue
		}
		entry := LocalTemporary{store: s, id: r.Str("id"), parent: r.Str("parent"), parentID: r.Str("parent_identity"), name: r.Str("name"), identity: r.Str("identity")}
		if err := entry.remove(state); err != nil {
			preserved++
			continue
		}
		removed++
	}
	return removed, preserved, nil
}
