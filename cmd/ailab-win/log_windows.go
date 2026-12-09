package main

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/alexchwong/ai-trial-lab/internal/redact"
)

const launcherLogName = "launcher.log"
const launcherLogLimit = 5 * 1024 * 1024
const launcherLineLimit = 64 * 1024

type launcherLog struct {
	mu       sync.Mutex
	dir      *os.Root
	line     []byte
	overflow bool
}

func openLauncherLog(path string) (*launcherLog, error) {
	dir, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	selected, err := dir.Stat(".")
	actual, checkErr := os.Lstat(path)
	if err != nil || checkErr != nil || !actual.IsDir() || reparse(actual) || !os.SameFile(actual, selected) {
		dir.Close()
		return nil, errors.New("launcher log directory could not be verified")
	}
	return &launcherLog{dir: dir}, nil
}

func reparse(info fs.FileInfo) bool {
	data, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return ok && data.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

func (l *launcherLog) open(name string) (*os.File, error) {
	info, err := l.dir.Lstat(name)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if info != nil && (!info.Mode().IsRegular() || reparse(info)) {
		return nil, errors.New("launcher log is not a verified regular file")
	}
	openMode := os.O_RDWR | os.O_APPEND
	if info == nil {
		openMode |= os.O_CREATE | os.O_EXCL
	}
	f, err := l.dir.OpenFile(name, openMode, 0600)
	if err != nil {
		return nil, err
	}
	var details syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &details); err != nil ||
		details.NumberOfLinks != 1 || details.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		f.Close()
		return nil, errors.New("launcher log file identity is ambiguous")
	}
	if info != nil {
		opened, err := f.Stat()
		if err != nil || !os.SameFile(info, opened) {
			f.Close()
			return nil, errors.New("launcher log changed during open")
		}
	}
	return f, nil
}

func (l *launcherLog) Write(body []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	total := len(body)
	for len(body) != 0 {
		newline := bytes.IndexByte(body, '\n')
		chunk := body
		if newline >= 0 {
			chunk = body[:newline+1]
		}
		if !l.overflow && len(l.line)+len(chunk) <= launcherLineLimit {
			l.line = append(l.line, chunk...)
		} else {
			l.overflow = true
		}
		if newline >= 0 {
			if err := l.flush(); err != nil {
				return 0, err
			}
		}
		body = body[len(chunk):]
	}
	return total, nil
}

func (l *launcherLog) flush() error {
	if len(l.line) == 0 && !l.overflow {
		return nil
	}
	message := "[oversized diagnostic omitted]\n"
	if !l.overflow {
		message = redact.String(string(l.line))
	}
	l.line, l.overflow = l.line[:0], false
	const active = launcherLogName
	const first = launcherLogName + ".1"
	const second = launcherLogName + ".2"
	for _, name := range []string{active, first, second} {
		if _, err := l.dir.Lstat(name); errors.Is(err, os.ErrNotExist) {
			continue
		}
		f, err := l.open(name)
		if err != nil {
			return err
		}
		info, err := f.Stat()
		if err == nil && info.Size() > launcherLogLimit {
			err = f.Truncate(launcherLogLimit)
		}
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	f, err := l.open(active)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	if info.Size()+int64(len(message)) > launcherLogLimit {
		if err := f.Close(); err != nil {
			return err
		}
		root := l.dir.Name()
		if _, err := l.dir.Lstat(first); err == nil {
			if err := replaceState(filepath.Join(root, first), filepath.Join(root, second)); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := replaceState(filepath.Join(root, active), filepath.Join(root, first)); err != nil {
			return err
		}
		f, err = l.open(active)
		if err != nil {
			return err
		}
	}
	_, err = f.WriteString(message)
	return errors.Join(err, f.Close())
}

func (l *launcherLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return errors.Join(l.flush(), l.dir.Close())
}
