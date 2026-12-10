package store

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

type ProtectedFileIdentity struct {
	Parent   string `json:"parent"`
	File     string `json:"file"`
	Bytes    int64  `json:"bytes"`
	Modified int64  `json:"modified_ns"`
}

func ObserveProtectedFile(path string, original os.FileInfo) (ProtectedFileIdentity, error) {
	root, parent, err := openTemporaryParent(filepath.Dir(path), "")
	if err != nil {
		return ProtectedFileIdentity{}, err
	}
	defer root.Close()
	info, err := root.Lstat(filepath.Base(path))
	if err != nil {
		return ProtectedFileIdentity{}, err
	}
	if !info.Mode().IsRegular() || original != nil && !os.SameFile(original, info) {
		return ProtectedFileIdentity{}, errors.New("the archive differs from its recorded file")
	}
	return ProtectedFileIdentity{Parent: parent, File: localFileIdentity(info), Bytes: info.Size(), Modified: info.ModTime().UnixNano()}, nil
}

// RemoveProtectedFile checks the published archive identity and bytes before unlinking its scoped name.
func RemoveProtectedFile(path, digest string, identity ProtectedFileIdentity) error {
	root, _, err := openTemporaryParent(filepath.Dir(path), identity.Parent)
	if err != nil {
		return err
	}
	defer root.Close()
	name := filepath.Base(path)
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || localFileIdentity(info) != identity.File || info.Size() != identity.Bytes || info.ModTime().UnixNano() != identity.Modified {
		return errors.New("the archive identity changed")
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, identity.Bytes+1))
	if err != nil {
		return err
	}
	if n != identity.Bytes || fmt.Sprintf("sha256:%x", h.Sum(nil)) != digest {
		return errors.New("the archive digest changed")
	}
	infoAfter, err := root.Lstat(name)
	if err != nil || !os.SameFile(info, infoAfter) || infoAfter.Size() != n || infoAfter.ModTime() != info.ModTime() {
		return errors.New("the archive changed during verification")
	}
	if err := root.Remove(name); err != nil {
		return err
	}
	if _, err := root.Lstat(name); !errors.Is(err, os.ErrNotExist) {
		return errors.New("archive removal could not be observed")
	}
	parent, err := root.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(parent.Sync(), parent.Close())
}
