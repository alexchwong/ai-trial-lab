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

var errBootstrapCorrupt = errors.New("bootstrap_state_corrupt")

type state struct {
	Schema         int         `json:"schema"`
	InstallationID string      `json:"installation_id"`
	Stage          string      `json:"stage"`
	Engine         string      `json:"engine"`
	EngineDistro   string      `json:"engine_distro"`
	Updated        time.Time   `json:"updated"`
	Notes          []string    `json:"notes"`
	DistroCreation bool        `json:"distro_creation,omitempty"`
	Readiness      *readiness  `json:"readiness,omitempty"`
	SetupPending   bool        `json:"setup_pending,omitempty"`
	SetupEngine    string      `json:"setup_engine,omitempty"`
	SetupUser      string      `json:"setup_user,omitempty"`
	SetupPaths     *setupPaths `json:"setup_paths,omitempty"`
}

func loadState() (state, error) {
	s, err := readState("bootstrap.json")
	if errors.Is(err, os.ErrNotExist) {
		if _, prior := os.Lstat(filepath.Join(appDir, "bootstrap.previous.json")); !errors.Is(prior, os.ErrNotExist) {
			return state{}, fmt.Errorf("%w: The current checkpoint is missing. Preserve its previous record for diagnosis.", errBootstrapCorrupt)
		}
		return state{}, nil
	}
	return s, err
}

func readState(name string) (state, error) {
	var s state
	path := filepath.Join(appDir, name)
	file, err := os.Open(path)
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
		(s.Schema == 0 && (s.InstallationID != "" || s.DistroCreation || s.Updated.IsZero() || s.SetupPending)) ||
		!validSavedSelection(s) {
		return state{}, fmt.Errorf("%w: Preserve %s for diagnosis.", errBootstrapCorrupt, path)
	}
	return s, nil
}

func validSavedSelection(s state) bool {
	switch s.Engine {
	case "":
		return s.EngineDistro == "" && !s.DistroCreation && !s.SetupPending && s.Readiness == nil
	case "dedicated", "docker-desktop":
		return s.EngineDistro == ""
	default:
		return s.EngineDistro != "" && s.Engine == "existing:"+s.EngineDistro && !s.DistroCreation
	}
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
	if previous, err := readState("bootstrap.json"); err == nil {
		prior, err := json.MarshalIndent(previous, "", "  ")
		if err != nil {
			return err
		}
		if err := writeBootstrapFile("bootstrap.previous.json", prior); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return writeBootstrapFile("bootstrap.json", b)
}

func writeBootstrapFile(name string, b []byte) error {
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
	return replaceState(tmp.Name(), filepath.Join(appDir, name))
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

func recoverBootstrap() (state, error) {
	return recoverBootstrapCheckpoint(ask)
}

func recoverBootstrapCheckpoint(confirm func(string) bool) (state, error) {
	s, err := readState("bootstrap.previous.json")
	if err != nil || s.Schema != bootstrapSchema || !validInstallationID(s.InstallationID) {
		return state{}, errors.New("bootstrap_state_corrupt: A verified previous checkpoint is unavailable.")
	}
	if s.EngineDistro != "" {
		raw, err := wslOut(s.EngineDistro, "", "/usr/bin/cat", "/var/lib/ailab-bootstrap/update.json")
		var binding struct {
			Schema       int    `json:"schema"`
			Installation string `json:"installation"`
		}
		if err != nil || json.Unmarshal([]byte(raw), &binding) != nil || binding.Schema != 1 || binding.Installation != s.InstallationID {
			return state{}, errors.New("bootstrap_state_corrupt: The previous working distro installation could not be verified.")
		}
	} else {
		if !s.DistroCreation {
			return state{}, errors.New("bootstrap_state_corrupt: The previous dedicated installation lacks ownership evidence.")
		}
		if _, err := wslScript("check-installation", s.InstallationID); err != nil {
			return state{}, fmt.Errorf("bootstrap_state_corrupt: Could not verify the previous dedicated checkpoint: %w", err)
		}
	}
	if !confirm("AI Trial Lab found a damaged Windows setup checkpoint. Restore the previous verified checkpoint for the same WSL installation? The damaged record will be preserved.") {
		return state{}, errors.New("bootstrap_state_corrupt: Checkpoint recovery declined.")
	}
	original, err := os.Open(filepath.Join(appDir, "bootstrap.json"))
	if err != nil {
		return state{}, err
	}
	recovery, err := os.CreateTemp(appDir, ".bootstrap-corrupt-*.json")
	if err != nil {
		original.Close()
		return state{}, err
	}
	_, copyErr := io.Copy(recovery, original)
	if err := errors.Join(copyErr, recovery.Sync(), recovery.Close(), original.Close()); err != nil {
		return state{}, err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return state{}, err
	}
	if err := writeBootstrapFile("bootstrap.json", b); err != nil {
		return state{}, err
	}
	return s, nil
}
