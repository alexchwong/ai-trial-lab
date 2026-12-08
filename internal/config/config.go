// Package config resolves ATL's directories. 0.1.0 uses its own data
// directory ("ailab-0.1") so a fresh install leaves legacy (1.x) state intact
// (spec v1.3 §5). Secrets, auth state and supervisor metadata live under the
// config root and are never shareable.
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
)

// Paths holds every root the supervisor owns.
type Paths struct {
	Config  string // supervisor metadata, secrets, auth (never shareable)
	Data    string // named folders, model files and staging
	DB      string
	Secrets string // secrets.env: the supervisor-owned protected environment file
	Run     string // sockets and per-start tokens
	Logs    string
	Models  string // imported model files (granted read-only)
	Folders string // named folders (inputs, outputs, shares)
	Staging string // private staging for transfers
}

// Resolve returns paths for the current OS user. AILAB_HOME overrides the
// base for tests and portable setups.
func Resolve() (Paths, error) {
	base := os.Getenv("AILAB_HOME")
	var cfg, data string
	if base != "" {
		cfg, data = filepath.Join(base, "config"), filepath.Join(base, "data")
	} else {
		home, err := os.UserHomeDir()
		if err != nil {
			return Paths{}, err
		}
		switch runtime.GOOS {
		case "darwin":
			cfg = filepath.Join(home, "Library", "Application Support", "AILab-0.1", "config")
			data = filepath.Join(home, "Library", "Application Support", "AILab-0.1", "data")
		default: // linux, including the WSL distro on Windows
			cfg = filepath.Join(envOr("XDG_CONFIG_HOME", filepath.Join(home, ".config")), "ailab-0.1")
			data = filepath.Join(envOr("XDG_DATA_HOME", filepath.Join(home, ".local", "share")), "ailab-0.1")
		}
	}
	return Paths{
		Config:  cfg,
		Data:    data,
		DB:      filepath.Join(cfg, "atl.db"),
		Secrets: filepath.Join(cfg, "secrets.env"),
		Run:     filepath.Join(cfg, "run"),
		Logs:    filepath.Join(cfg, "logs"),
		Models:  filepath.Join(data, "models"),
		Folders: filepath.Join(data, "folders"),
		Staging: filepath.Join(data, ".staging"),
	}, nil
}

// InstanceLockPath is the stable lifetime supervisor lock for the metadata root.
func (p Paths) InstanceLockPath() string {
	return filepath.Join(p.Run, "supervisor.lock")
}

// Ensure creates all directories. Config-side directories and staging are owner-only.
func (p Paths) Ensure() error {
	for _, d := range []string{p.Config, p.Run, p.Staging} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
		if err := os.Chmod(d, 0o700); err != nil {
			return err
		}
	}
	if err := os.Mkdir(p.Logs, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	logs, err := os.Lstat(p.Logs)
	if err != nil {
		return err
	}
	if !logs.IsDir() || logs.Mode().Perm() != 0o700 || int(logs.Sys().(*syscall.Stat_t).Uid) != os.Getuid() {
		return errors.New("supervisor logs require an owner-only log directory")
	}
	for _, d := range []string{p.Data, p.Models, p.Folders} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	return nil
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// IsWSL reports whether the process runs inside a WSL distro.
func IsWSL() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	if os.Getenv("WSL_DISTRO_NAME") != "" {
		return true
	}
	b, err := os.ReadFile("/proc/sys/kernel/osrelease")
	return err == nil && (contains(string(b), "microsoft") || contains(string(b), "WSL"))
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// maxSocketPath is the portable limit for a Unix socket path (macOS sun_path
// is 104 bytes including the terminator; Linux is 108).
const maxSocketPath = 100

// SocketPath returns where the named socket lives. Normally that is the
// owner-only run directory; when that path is too long for a Unix socket
// (deep home or temp directories on macOS), it uses a short per-user
// directory under /tmp, keyed by the run directory, which must be a real
// directory owned by this user with mode 0700.
func (p Paths) SocketPath(name string) (string, error) {
	full := filepath.Join(p.Run, name)
	if len(full) <= maxSocketPath {
		return full, nil
	}
	sum := sha256.Sum256([]byte(p.Run))
	dir := filepath.Join("/tmp", fmt.Sprintf("ailab-%d-%s", os.Getuid(), hex.EncodeToString(sum[:4])))
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return "", err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok || int(st.Uid) != os.Getuid() || fi.Mode().Perm() != 0o700 {
		return "", fmt.Errorf("refusing socket directory %s: not an owner-only directory of this user", dir)
	}
	return filepath.Join(dir, name), nil
}

// ErrUnsupported marks an operation unavailable on this platform.
var ErrUnsupported = errors.New("not supported on this platform")
