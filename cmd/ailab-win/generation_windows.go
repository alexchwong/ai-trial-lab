package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/release"
)

//go:embed activate.py
var activationScript []byte

var packageBuild release.Identity
var launcherExecutable = os.Executable
var hexDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

type generation struct {
	Digest       string `json:"digest"`
	Attempt      string `json:"attempt"`
	MetadataRoot string `json:"metadata_root"`
}

type readiness struct {
	generation
	Installation string    `json:"installation"`
	Identity     string    `json:"identity"`
	Observed     time.Time `json:"observed"`
}

func packageIdentity() string {
	return packageBuild.Version + " " + packageBuild.Commit + " " + packageBuild.ManifestDigest
}

func generationExecutable() string {
	return "/opt/ailab/generations/" + packageBuild.ManifestDigest + "/linux/ailab"
}

// Resolve the existing configuration rules in the selected supervisor user's
// namespace before the installer is permitted to touch the lab.
const resolveWSLPaths = `
import json, os, pathlib
home = os.environ["HOME"]
keys = ("AILAB_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME")
overrides = {key: os.environ[key] for key in keys if os.environ.get(key)}
base = overrides.get("AILAB_HOME")
config = pathlib.Path(base, "config") if base else pathlib.Path(overrides.get("XDG_CONFIG_HOME", home+"/.config"), "ailab-0.1")
data = pathlib.Path(base, "data") if base else pathlib.Path(overrides.get("XDG_DATA_HOME", home+"/.local/share"), "ailab-0.1")
print(json.dumps(dict(home=home, overrides=overrides, metadata_root=str(config.resolve()), data_root=str(data.resolve()),
                      instance_lock=str((config/"run"/"supervisor.lock").resolve()))))
`

type setupPaths struct {
	MetadataRoot string `json:"metadata_root"`
	DataRoot     string `json:"data_root"`
	InstanceLock string `json:"instance_lock"`
}

func resolveSetupPaths() (string, setupPaths, error) {
	var paths setupPaths
	raw, err := wslOut(labDistro, "", "/usr/bin/python3", "-c", resolveWSLPaths)
	if err != nil {
		return "", paths, err
	}
	if err := json.Unmarshal([]byte(raw), &paths); err != nil {
		return "", paths, err
	}
	return raw, paths, nil
}

var dockerEngineID = regexp.MustCompile(`^[a-zA-Z0-9_:-]+$`)

func bindSetupEnvironment(st *state, report *setupReport, prepare bool) error {
	if !st.SetupPending && !prepare && st.SetupPaths == nil && report == nil {
		return nil
	}
	user, err := wslOut(labDistro, "", "/usr/bin/id", "-un")
	if err != nil || strings.TrimSpace(user) == "" {
		return errors.New("engine_unavailable: the supervisor user could not be observed")
	}
	user = strings.TrimSpace(user)
	if report != nil {
		report.result.User = user
	}
	if st.SetupPending || prepare {
		engine, err := wslDockerOut(labDistro, "", st.EngineDistro != "", "info", "--format", "{{.ID}}")
		engine = strings.TrimSpace(engine)
		if err != nil {
			return fmt.Errorf("engine_unavailable: the Docker identity could not be observed as the supervisor user: %w", err)
		}
		if !dockerEngineID.MatchString(engine) {
			return errors.New("engine_unavailable: the Docker identity could not be observed as the supervisor user")
		}
		if st.SetupPending && st.SetupEngine != "" && (st.SetupEngine != engine || st.SetupUser != user) {
			return errors.New("installation_selection_conflict: the prepared Docker engine or supervisor user changed")
		}
		if st.SetupPending {
			st.SetupEngine, st.SetupUser = engine, user
		}
	}
	if !prepare && (st.SetupPending || st.SetupPaths != nil) {
		_, paths, err := resolveSetupPaths()
		if err != nil {
			return err
		}
		if st.SetupPaths != nil && *st.SetupPaths != paths {
			return errors.New("installation_selection_conflict: the canonical lab root differs from saved setup")
		}
		st.SetupPaths = &paths
	}
	if st.SetupPending {
		return saveState(st)
	}
	return nil
}

func activateGeneration(st *state) (generation, error) {
	var g generation
	exe, err := launcherExecutable()
	if err != nil {
		return g, err
	}
	source, err := wslOut(labDistro, "", "wslpath", "-a", filepath.Dir(exe))
	if err != nil {
		return g, err
	}
	rawUID, err := wslOut(labDistro, "", "/usr/bin/id", "-u")
	if err != nil {
		return g, err
	}
	uid, err := strconv.Atoi(strings.TrimSpace(rawUID))
	if err != nil || uid <= 0 {
		return g, fmt.Errorf("WSL requires a normal supervisor user")
	}
	paths, observed, err := resolveSetupPaths()
	if err != nil {
		return g, err
	}
	if st.SetupPaths != nil && *st.SetupPaths != observed {
		return g, errors.New("installation_selection_conflict: the lab root changed before activation")
	}
	if st.SetupPending {
		var request map[string]any
		if err := json.Unmarshal([]byte(paths), &request); err != nil {
			return g, err
		}
		request["setup_engine"] = st.SetupEngine
		encoded, err := json.Marshal(request)
		if err != nil {
			return g, err
		}
		paths = string(encoded)
	}
	receipt, err := json.Marshal(st.Readiness)
	if err != nil {
		return g, err
	}
	cmd := exec.Command("wsl.exe", "-d", labDistro, "-u", "root", "--cd", "~", "--exec",
		"/usr/bin/python3", "-I", "-", strings.TrimSpace(source), packageBuild.ManifestDigest, st.InstallationID,
		strconv.Itoa(uid), strings.TrimSpace(paths), string(receipt))
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	cmd.Stdin = bytes.NewReader(activationScript)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return g, fmt.Errorf("could not activate the WSL package: %w: %s", err, strings.TrimSpace(string(output)))
	}
	if err := json.Unmarshal(output, &g); err != nil || !hexDigest.MatchString(g.Digest) ||
		g.Digest != packageBuild.ManifestDigest || !validInstallationID(g.Attempt) {
		return g, fmt.Errorf("invalid WSL activation receipt")
	}
	return g, nil
}

func observeGeneration(st *state) (generation, error) {
	var journal struct {
		Schema       int        `json:"schema"`
		Installation string     `json:"installation"`
		Active       generation `json:"active"`
	}
	body, err := wslOut(labDistro, "", "/usr/bin/cat", "/var/lib/ailab-bootstrap/update.json")
	if err != nil {
		return generation{}, err
	}
	if err := json.Unmarshal([]byte(body), &journal); err != nil || journal.Schema != 1 ||
		journal.Installation != st.InstallationID || journal.Active.Digest != packageBuild.ManifestDigest ||
		!validInstallationID(journal.Active.Attempt) {
		return generation{}, fmt.Errorf("update_recovery_required: the running generation does not match the activation journal")
	}
	return journal.Active, nil
}

func saveGenerationReady(st *state, g generation) error {
	if st.Readiness != nil && st.Readiness.generation == g && st.Readiness.Installation == st.InstallationID &&
		st.Readiness.Identity == packageIdentity() {
		return nil
	}
	st.SetupPending = false
	st.Readiness = &readiness{generation: g, Installation: st.InstallationID, Identity: packageIdentity(), Observed: time.Now().UTC()}
	st.Stage = "ready"
	return saveState(st)
}
