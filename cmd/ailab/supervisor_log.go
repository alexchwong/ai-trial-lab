package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/alexchwong/ai-trial-lab/internal/redact"
)

const (
	supervisorLogName      = "supervisor.log"
	supervisorLogLimit     = 5 * 1024 * 1024
	supervisorMessageLimit = 64 * 1024
)

// Supervisor diagnostics are best effort. Their files never serve as a
// lifecycle receipt, and damage to this directory cannot authorise a change.
type supervisorLog struct {
	mu       sync.Mutex
	dir      *os.Root
	lock     *os.File
	redactor redact.Redactor
}

func openSupervisorLog(path string, redactor redact.Redactor) (*supervisorLog, error) {
	dir, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	selected, err := dir.Stat(".")
	if err != nil {
		dir.Close()
		return nil, err
	}
	actual, err := os.Lstat(path)
	if err != nil || !actual.IsDir() || !os.SameFile(actual, selected) ||
		selected.Mode().Perm() != 0o700 || int(selected.Sys().(*syscall.Stat_t).Uid) != os.Getuid() {
		dir.Close()
		return nil, errors.New("supervisor logs require the verified owner-only log directory")
	}
	lock, err := openOwnLog(dir, ".supervisor-log.lock", os.O_CREATE|os.O_RDWR)
	if err != nil {
		dir.Close()
		return nil, err
	}
	return &supervisorLog{dir: dir, lock: lock, redactor: redactor}, nil
}

func openOwnLog(dir *os.Root, name string, mode int) (*os.File, error) {
	f, err := dir.OpenFile(name, mode|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	stat := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || int(stat.Uid) != os.Getuid() || stat.Nlink != 1 {
		f.Close()
		return nil, errors.New("refusing an unverified supervisor log file")
	}
	return f, nil
}

func (l *supervisorLog) Close() error { return errors.Join(l.lock.Close(), l.dir.Close()) }

func (l *supervisorLog) Write(p []byte) (int, error) {
	original := len(p)
	if original == 0 {
		return 0, nil
	}
	message := "[oversized diagnostic omitted]\n"
	if original <= supervisorMessageLimit {
		message = l.redactor.String(string(p))
	}
	if len(message) > supervisorMessageLimit {
		message = "[oversized diagnostic omitted]\n"
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := syscall.Flock(int(l.lock.Fd()), syscall.LOCK_EX); err != nil {
		return 0, err
	}
	defer syscall.Flock(int(l.lock.Fd()), syscall.LOCK_UN)
	if err := l.append(message); err != nil {
		return 0, err
	}
	return original, nil
}

func (l *supervisorLog) append(message string) error {
	const first = supervisorLogName + ".1"
	const second = supervisorLogName + ".2"
	for _, name := range []string{first, second} {
		file, err := openOwnLog(l.dir, name, os.O_WRONLY)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		_, err = trimOversizedLog(file)
		if err := errors.Join(err, file.Close()); err != nil {
			return err
		}
	}
	active, err := openOwnLog(l.dir, supervisorLogName, os.O_CREATE|os.O_APPEND|os.O_WRONLY)
	if err != nil {
		return err
	}
	size, err := trimOversizedLog(active)
	if err != nil {
		return errors.Join(err, active.Close())
	}
	if size+int64(len(message)) > supervisorLogLimit {
		if err := active.Close(); err != nil {
			return err
		}
		if err := l.rename(first, second); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := l.rename(supervisorLogName, first); err != nil {
			return err
		}
		active, err = openOwnLog(l.dir, supervisorLogName, os.O_CREATE|os.O_EXCL|os.O_APPEND|os.O_WRONLY)
		if err != nil {
			return err
		}
	}
	_, err = io.WriteString(active, message)
	return errors.Join(err, active.Close())
}

func (l *supervisorLog) rename(from, to string) error {
	selected, err := l.dir.Stat(".")
	if err != nil {
		return err
	}
	path := l.dir.Name()
	current, err := os.Lstat(path)
	if err != nil || !current.IsDir() || !os.SameFile(current, selected) || current.Mode().Perm() != 0o700 {
		return errors.New("the supervisor log directory changed")
	}
	return os.Rename(filepath.Join(path, from), filepath.Join(path, to))
}

func trimOversizedLog(file *os.File) (int64, error) {
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	if info.Size() <= supervisorLogLimit {
		return info.Size(), nil
	}
	return supervisorLogLimit, file.Truncate(supervisorLogLimit)
}
