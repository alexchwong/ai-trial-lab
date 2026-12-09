package atl

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/alexchwong/ai-trial-lab/internal/config"
	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/release"
)

const wslStateDir = "/var/lib/ailab-bootstrap"
const wslPackageDir = "/opt/ailab"

type generationRecord struct {
	Digest         string   `json:"digest"`
	Attempt        string   `json:"attempt"`
	Phase          string   `json:"phase"`
	UID            int      `json:"uid"`
	MetadataRoot   string   `json:"metadata_root"`
	InstanceLock   string   `json:"instance_lock"`
	DataRoot       string   `json:"data_root"`
	Identity       []uint64 `json:"identity,omitempty"`
	StageIdentity  []uint64 `json:"stage_identity,omitempty"`
	RepairIdentity []uint64 `json:"repair_identity,omitempty"`
}

type generationJournal struct {
	Schema       int                `json:"schema"`
	Installation string             `json:"installation"`
	Active       *generationRecord  `json:"active"`
	Pending      *generationRecord  `json:"pending"`
	Previous     *generationRecord  `json:"previous"`
	Retired      []generationRecord `json:"retired"`
	SetupEngine  string             `json:"setup_engine,omitempty"`
	Damaged      []struct {
		Digest   string   `json:"digest"`
		Attempt  string   `json:"attempt"`
		Identity []uint64 `json:"identity"`
	} `json:"damaged,omitempty"`
	Legacy *struct {
		Files map[string]struct {
			Identity []uint64 `json:"identity"`
			Digest   string   `json:"digest"`
		} `json:"files"`
		Missing []string `json:"missing"`
	} `json:"legacy,omitempty"`
	Pruning *struct {
		Record   generationRecord `json:"record"`
		Identity []uint64         `json:"identity"`
	} `json:"pruning,omitempty"`
}

func acquireGenerationLock(build release.Identity) (*os.File, error) {
	if !strings.HasPrefix(build.Target, "windows-") {
		return nil, nil
	}
	f, err := openGenerationMetadata("update.lock")
	if err != nil {
		return nil, fmt.Errorf("update_recovery_required: open WSL installation lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("update_blocked_running: WSL package activation is in progress")
	}
	return f, nil
}

func openGenerationMetadata(name string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(wslStateDir, name), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 ||
		info.Sys().(*syscall.Stat_t).Uid != 0 || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		f.Close()
		return nil, errors.New("unverified WSL installation metadata")
	}
	return f, nil
}

// The caller holds the installation lock and the per-lab supervisor lock.
func checkGenerationAdmission(build release.Identity, p config.Paths) error {
	_, err := generationAdmission(build, p)
	return err
}

func generationAdmission(build release.Identity, p config.Paths) (string, error) {
	if !strings.HasPrefix(build.Target, "windows-") {
		return "", nil
	}
	f, err := openGenerationMetadata("update.json")
	if err != nil {
		return "", err
	}
	defer f.Close()
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	var state generationJournal
	if err != nil || len(data) > limit || contract.DecodeJSON(data, &state) != nil || state.Schema != 1 || state.Active == nil {
		return "", errors.New("update_recovery_required: unreadable activation journal")
	}
	record := state.Active
	if state.Pending != nil || record.Digest != build.ManifestDigest || (record.Phase != "launch_attempted" && record.Phase != "ready") {
		return "", errors.New("generation_superseded: launch the verified current generation through the Windows launcher")
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(exe)
	link, linkErr := os.Readlink(filepath.Join(wslPackageDir, "current"))
	if err != nil || linkErr != nil || resolved != filepath.Join(wslPackageDir, "generations", record.Digest, "linux", "ailab") ||
		link != "generations/"+record.Digest {
		return "", errors.New("generation_superseded: executing file is outside the active generation")
	}
	running, runErr := os.Stat("/proc/self/exe")
	activeFile, activeErr := os.Stat(resolved)
	if runErr != nil || activeErr != nil || !os.SameFile(running, activeFile) {
		return "", errors.New("generation_superseded: the active executable changed before supervisor admission")
	}

	if len(record.Identity) != 0 {
		info, err := os.Stat(filepath.Dir(filepath.Dir(resolved)))
		if err != nil || len(record.Identity) != 2 {
			return "", errors.New("generation_superseded: unreadable published generation identity")
		}
		dir := info.Sys().(*syscall.Stat_t)
		if record.Identity[0] != uint64(dir.Dev) || record.Identity[1] != dir.Ino {
			return "", errors.New("generation_superseded: published generation directory changed")
		}
	}

	metadata, cfgErr := filepath.EvalSymlinks(p.Config)
	dataRoot, dataErr := filepath.EvalSymlinks(p.Data)
	if errors.Is(dataErr, os.ErrNotExist) {
		// Migration preview can itself precede creation of the data root.
		dataRoot, dataErr = canonicalGenerationPath(p.Data)
	}
	instance, lockErr := filepath.EvalSymlinks(p.InstanceLockPath())
	if cfgErr != nil || dataErr != nil || lockErr != nil || record.UID != os.Getuid() || record.MetadataRoot != metadata ||
		record.DataRoot != dataRoot || record.InstanceLock != instance {
		return "", errors.New("update_recovery_required: WSL supervisor user or lab paths have changed")
	}
	if record.Phase == "launch_attempted" {
		return state.SetupEngine, nil
	}
	return "", nil
}

func canonicalGenerationPath(path string) (string, error) {
	value, err := filepath.EvalSymlinks(path)
	if !errors.Is(err, os.ErrNotExist) {
		return value, err
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return "", errors.New("unresolved WSL path")
	}
	parent, err := canonicalGenerationPath(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}
