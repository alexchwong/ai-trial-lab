package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
)

const bootstrapSchema = 1

type state struct {
	Schema         int        `json:"schema"`
	InstallationID string     `json:"installation_id"`
	Stage          string     `json:"stage"`
	Engine         string     `json:"engine"`
	EngineDistro   string     `json:"engine_distro"`
	Updated        time.Time  `json:"updated"`
	Notes          []string   `json:"notes"`
	DistroCreation bool       `json:"distro_creation,omitempty"`
	Readiness      *readiness `json:"readiness,omitempty"`
}

func loadState() (state, error) {
	var s state
	name := filepath.Join(appDir, "bootstrap.json")
	file, err := os.Open(name)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	defer file.Close()
	const limit = 64 << 10
	body, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return s, err
	}
	if len(body) > limit || contract.DecodeJSON(body, &s) != nil || (s.Schema != 0 && s.Schema != bootstrapSchema) ||
		(s.Schema == bootstrapSchema && !validInstallationID(s.InstallationID)) ||
		(s.Schema == 0 && (s.InstallationID != "" || s.DistroCreation || s.Updated.IsZero())) {
		return state{}, fmt.Errorf("bootstrap_state_corrupt: Preserve %s for diagnosis.", name)
	}
	return s, nil
}

func validInstallationID(value string) bool {
	_, err := hex.DecodeString(value)
	return len(value) == 32 && err == nil
}

func saveState(s *state) error {
	if s.InstallationID == "" {
		var id [16]byte
		if _, err := rand.Read(id[:]); err != nil {
			return err
		}
		s.InstallationID = hex.EncodeToString(id[:])
	}
	s.Schema = bootstrapSchema
	s.Updated = time.Now().UTC()
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(appDir, ".bootstrap-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(b)
	err = errors.Join(writeErr, tmp.Sync(), tmp.Close())
	if err != nil {
		return err
	}
	return replaceState(tmp.Name(), filepath.Join(appDir, "bootstrap.json"))
}

var pMoveFileEx = kernel32.NewProc("MoveFileExW")

func replaceState(source, destination string) error {
	from, err := syscall.UTF16PtrFromString(source)
	if err != nil {
		return err
	}
	to, err := syscall.UTF16PtrFromString(destination)
	if err != nil {
		return err
	}
	const replaceExisting = 1
	const writeThrough = 8
	ok, _, callErr := pMoveFileEx.Call(uintptr(unsafe.Pointer(from)), uintptr(unsafe.Pointer(to)), replaceExisting|writeThrough)
	if ok == 0 {
		return fmt.Errorf("could not commit the Windows bootstrap checkpoint: %w", callErr)
	}
	return nil
}
