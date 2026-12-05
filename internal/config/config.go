// Package config resolves the lab's directories. Online (cloud) and private
// session/data roots are kept separate (spec §9). Secrets, auth state and
// supervisor metadata live under the config root and are never shareable.
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"syscall"
	"os"
	"path/filepath"
	"runtime"
)

// Paths holds every root the supervisor owns.
type Paths struct {
	Config    string // supervisor metadata, secrets, auth (never shareable)
	Data      string // managed app data and user folders
	DB        string
	Secrets   string // secrets.env
	Auth      string // per-app provider auth directories
	Run       string // sockets
	Cloud     string // online workspace root
	Private   string // private workspace root
	Models    string
	Exchange  string
	Projects  string // generated compose projects
	Staging   string
	Logs      string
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
			cfg = filepath.Join(home, "Library", "Application Support", "AILab", "config")
			data = filepath.Join(home, "Library", "Application Support", "AILab", "data")
		default: // linux, including the WSL distro on Windows
			cfg = envOr("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
			cfg = filepath.Join(cfg, "ailab")
			data = envOr("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
			data = filepath.Join(data, "ailab")
		}
	}
	p := Paths{
		Config:   cfg,
		Data:     data,
		DB:       filepath.Join(cfg, "lab.db"),
		Secrets:  filepath.Join(cfg, "secrets.env"),
		Auth:     filepath.Join(cfg, "auth"),
		Run:      filepath.Join(cfg, "run"),
		Cloud:    filepath.Join(data, "cloud"),
		Private:  filepath.Join(data, "private"),
		Models:   filepath.Join(data, "models"),
		Exchange: filepath.Join(data, "exchange"),
		Projects: filepath.Join(cfg, "projects"),
		Staging:  filepath.Join(data, ".staging"),
		Logs:     filepath.Join(cfg, "logs"),
	}
	return p, nil
}

// Ensure creates all directories. Config-side directories are owner-only.
func (p Paths) Ensure() error {
	for _, d := range []string{p.Config, p.Auth, p.Run, p.Projects, p.Logs} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
		if err := os.Chmod(d, 0o700); err != nil {
			return err
		}
	}
	for _, d := range []string{p.Data, p.Cloud, p.Private, p.Models, p.Exchange, p.Staging} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	// The private root is owner-only so other local accounts cannot browse it.
	return os.Chmod(p.Private, 0o700)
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
