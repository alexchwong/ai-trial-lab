package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/release"
)

func TestPackagedWSLFreshCandidate(t *testing.T) {
	checkPackagedWSLFresh(t, false)
}

func TestPackagedWSLRailpackDiagnostic(t *testing.T) {
	checkPackagedWSLFresh(t, true)
}

func checkPackagedWSLFresh(t *testing.T, diagnostic bool) {
	t.Helper()
	if os.Getenv("ATL_WINDOWS_TEST_FRESH") != "1" {
		t.Skip("requires a disposable hosted Windows job and exact candidate")
	}
	if os.Getenv("ATL_WINDOWS_TEST_DETERMINISTIC") != "1" {
		t.Fatal("fresh qualification requires the deterministic package")
	}
	if os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" || os.Getenv("RUNNER_OS") != "Windows" {
		t.Fatal("fresh provisioning requires a disposable GitHub-hosted Windows runner")
	}
	if diagnostic != (os.Getenv("ATL_WINDOWS_RAILPACK_DIAGNOSTIC") == "1") {
		t.Fatal("fresh lifecycle and Railpack diagnostic require separate test entry points")
	}
	exe := os.Getenv("ATL_WINDOWS_ROLLOUT_CANDIDATE")
	candidate, err := release.VerifyWindows(exe, release.Identity{
		Version: os.Getenv("ATL_WINDOWS_TEST_VERSION"), Commit: os.Getenv("GITHUB_SHA"),
		Target: "windows-amd64", Kind: "candidate", Disposition: "safety_rollout_candidate",
	})
	if err != nil {
		t.Fatal(err)
	}
	packageBuild, labDistro = candidate, distro
	distros, err := listDistros()
	if err != nil || contains(distros, distro) {
		t.Fatalf("fresh test requires the ATL distro to be absent: %v", err)
	}
	sentinel := os.Getenv("ATL_WINDOWS_TEST_SENTINEL")
	if !strings.HasPrefix(sentinel, "ATL-CI-") || !contains(distros, sentinel) {
		t.Fatal("fresh test requires the separate provisioned WSL sentinel")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 110*time.Minute)
	defer cancel()
	unrelated := exec.CommandContext(ctx, "wsl.exe", "-d", sentinel, "--exec", "/usr/bin/sleep", "8100")
	if err := unrelated.Start(); err != nil {
		t.Fatal(err)
	}
	unrelatedDone := make(chan error, 1)
	go func() { unrelatedDone <- unrelated.Wait() }()

	profile, err := os.MkdirTemp(t.TempDir(), "fresh ATL profile ")
	if err != nil {
		t.Fatal(err)
	}
	appDir = filepath.Join(profile, "AILab")
	defer saveWSLEvidence(t)
	if !diagnostic {
		checkFreshTestOnlyRefusal(t, ctx, candidate, profile)
	}
	command := func(path string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, exe, append([]string{"--unattended", "--result-file", path}, args...)...)
		cmd.Env = append(os.Environ(), "LOCALAPPDATA="+profile)
		return cmd
	}
	prepared := filepath.Join(profile, "prepared.json")
	if err := command(prepared, "--engine", "dedicated", "--prepare-only").Run(); err != nil {
		t.Fatalf("shipped launcher failed fresh prepare: %v", err)
	}
	p := readSetupReceipt(t, prepared)
	if p.Status != "prepared" || p.Commit != candidate.Commit || p.Manifest != candidate.ManifestDigest ||
		p.Route != "dedicated" || p.Distro != distro || p.User != "ailab" {
		t.Fatal("launcher preparation receipt differs from the expected dedicated setup")
	}
	state, err := loadState()
	if err != nil || state.SetupPaths != nil || state.Readiness != nil || !state.SetupPending {
		t.Fatalf("prepare activated or bound a metadata root: %v", err)
	}
	if _, err := wslOut(distro, "", "/usr/bin/sh", "-c",
		`test ! -e /opt/ailab && test ! -e /var/lib/ailab-bootstrap/update.json && test ! -e "$HOME/.config/ailab-0.1"`); err != nil {
		t.Fatal("prepare crossed the generation or metadata boundary")
	}
	id, err := wslOut(distro, "", "docker", "info", "--format", "{{.ID}}")
	if err != nil || strings.TrimSpace(id) != state.SetupEngine {
		t.Fatal("prepare did not bind the actual Docker engine")
	}
	verifier := bindDisposableWSLEngine(t, strings.TrimSpace(id))

	if !diagnostic {
		conflict := filepath.Join(profile, "conflict.json")
		err = command(conflict, "--engine", "existing", "--distro", sentinel, "--prepare-only").Run()
		if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 2 || readSetupReceipt(t, conflict).Code != "installation_selection_conflict" {
			t.Fatal("explicit conflicting selection did not receive a preserved refusal")
		}
	}
	run := func(path string) <-chan error {
		cmd := command(path)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		deadline := time.After(105 * time.Second)
		for {
			if _, err := os.Lstat(path); err == nil {
				break
			}
			select {
			case err := <-done:
				if _, statErr := os.Lstat(path); statErr == nil {
					result := readSetupReceipt(t, path)
					t.Fatalf("Windows launcher exited before readiness (%s/%s): %v", result.Stage, result.Code, err)
				}
				t.Fatalf("Windows launcher exited before publishing readiness: %v", err)
			case <-deadline:
				t.Fatal("timed out waiting for exact Windows readiness")
			case <-time.After(time.Second):
			}
		}
		r := readSetupReceipt(t, path)
		if r.Status != "ready" || r.Manifest != candidate.ManifestDigest || r.SupervisorIdentity != packageIdentity() ||
			r.Disposition != "started" || r.Attempt == p.Attempt {
			t.Fatalf("reported setup %s/%s before exact owned readiness", r.Status, r.Code)
		}
		return done
	}
	observe := func(afterClose func()) string {
		launch, bootstrap, err := observedLaunch()
		if err != nil || launch.Admission != "established" {
			t.Fatal("exact authenticated Windows control endpoint is unavailable")
		}
		withBrowserTab(t, bootstrap, afterClose)
		return bootstrap
	}
	quit := func(done <-chan error) {
		_, bootstrap, err := observedLaunch()
		if err != nil {
			t.Fatal("could not obtain a fresh Quit session")
		}
		if err := quitPackagedWSL(bootstrap, true); err != nil {
			t.Fatalf("Windows authenticated Quit failed: %v", err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("the launcher did not exit cleanly after Quit: %v", err)
			}
		case <-time.After(65 * time.Second):
			t.Fatal("the launcher did not exit after Quit")
		}
	}
	done := run(filepath.Join(profile, "activated.json"))
	first := observe(nil)
	verifyFreshInventory(t, verifier, strings.TrimSpace(id))
	if diagnostic {
		writeWSLTarget(t, strings.TrimSpace(id))
		stopped := false
		defer func() {
			if !stopped {
				if _, bootstrap, err := observedLaunch(); err == nil {
					if err := quitPackagedWSL(bootstrap, true); err != nil {
						t.Errorf("could not quit the Railpack diagnostic supervisor: %v", err)
					}
				}
			}
		}()
		checkWSLDeterministic(t, ctx, candidate.Commit, false)
		quit(done)
		stopped = true
		verifyRailpackProxyObservation(t)
		for _, args := range [][]string{
			{"docker", "ps", "-aq", "--filter", "label=atl.role=rootless-build-worker"},
			{"docker", "volume", "ls", "-q", "--filter", "label=atl.role=rootless-build-worker"},
		} {
			if output, err := wslOut(labDistro, "", args...); err != nil || strings.TrimSpace(output) != "" {
				t.Fatal("the diagnostic did not reclaim the operation-owned worker and its state")
			}
		}
		return
	}
	passWSLCheck(t, "W04")
	passWSLCheck(t, "W05")
	checkWSLDeterministic(t, ctx, candidate.Commit, false)
	passWSLCheck(t, "D01")
	quit(done)
	checkpointWSLInventory(t)
	done = run(filepath.Join(profile, "reopened.json"))
	checkWSLDeterministic(t, ctx, candidate.Commit, true)
	passWSLCheck(t, "D02")
	if observe(func() { quit(done) }) == first {
		t.Fatal("reopen reused a consumed Windows sign-in URL")
	}
	running, err := wslOut(distro, "", "docker", "ps", "--filter", "label=atl.managed=true", "--format", "{{.Names}}")
	if err != nil || strings.TrimSpace(running) != "" {
		t.Fatalf("owned runtimes remained after exact-package Quit: %v", err)
	}

	select {
	case err := <-unrelatedDone:
		t.Fatalf("the unrelated WSL session was stopped: %v", err)
	default:
	}
	writeWSLTarget(t, strings.TrimSpace(id))
	passWSLCheck(t, "W10")
}

func verifyRailpackProxyObservation(t *testing.T) {
	t.Helper()
	phases, err := os.ReadFile(filepath.Join(os.Getenv("ATL_WINDOWS_TEST_EVIDENCE"), "railpack-phases.jsonl"))
	if err != nil {
		t.Fatal("missing Railpack diagnostic phases")
	}
	var operation string
	for _, line := range bytes.Split(phases, []byte{'\n'}) {
		var phase struct {
			Event     string `json:"event"`
			Operation string `json:"operation"`
		}
		if json.Unmarshal(line, &phase) == nil && phase.Event == "build_approval" {
			operation = phase.Operation
		}
	}
	if !strings.HasPrefix(operation, "op_") {
		t.Fatal("missing Railpack build approval")
	}
	snapshotter := os.Getenv("ATL_WINDOWS_EXPECTED_SNAPSHOTTER")
	var proxy, profile bool
	for _, name := range []string{launcherLogName, launcherLogName + ".1", launcherLogName + ".2"} {
		body, err := os.ReadFile(filepath.Join(appDir, name))
		if err == nil {
			proxy = proxy || strings.Contains(string(body), "ATL_RAILPACK_NPM_PROXY operation="+operation+" result=observed")
			profile = profile || strings.Contains(string(body), "ATL_BUILD_WORKER operation="+operation+" snapshotter="+snapshotter+" executor=oci sandbox=enabled")
		}
	}
	if !proxy || !profile {
		t.Fatalf("missing build evidence: approved npm proxy=%t, exact %s worker=%t", proxy, snapshotter, profile)
	}
	t.Log("Observed the exact sandboxed worker and the approved npm registry connection.")
}

func checkFreshTestOnlyRefusal(t *testing.T, ctx context.Context, candidate release.Identity, profile string) {
	t.Helper()
	testOnly := os.Getenv("ATL_WINDOWS_TEST_ONLY_PACKAGE")
	if _, err := release.VerifyWindows(testOnly, release.Identity{
		Version: candidate.Version, Commit: candidate.Commit, Target: candidate.Target,
		Kind: "dev", Disposition: "safety_test_only",
	}); err != nil {
		t.Fatal("missing independently verified test-only refusal package")
	}
	testOnlyResult := filepath.Join(profile, "test-only.json")
	refused := exec.CommandContext(ctx, testOnly, "--unattended", "--engine", "dedicated", "--result-file", testOnlyResult)
	refused.Env = append(os.Environ(), "LOCALAPPDATA="+profile)
	if ee, ok := refused.Run().(*exec.ExitError); !ok || ee.ExitCode() != 2 ||
		readSetupReceipt(t, testOnlyResult).Code != "metadata_unsupported" {
		t.Fatal("the setup option bypassed the test-only package disposition")
	}
	distros, err := listDistros()
	if _, profileErr := os.Lstat(appDir); !os.IsNotExist(profileErr) || err != nil || contains(distros, distro) {
		t.Fatal("the test-only refusal performed installation effects")
	}
}

// Relay only the fixed-format timing records. Launcher logs also contain
// diagnostics that must go through the end-of-job redaction step.
var liveRailpackRecord = regexp.MustCompile(
	`^(ATL_RAILPACK_BUILDKIT [0-9T:.Z-]+ operation=op_[a-f0-9]+ vertex=[0-9]+ phase=[a-z_]+ event=[a-z_]+ duration_seconds=[0-9.-]+|ATL_RAILPACK_NPM_PROXY operation=op_[a-f0-9]+ result=(observed|not_observed|unavailable)|ATL_BUILD_WORKER operation=op_[a-f0-9]+ snapshotter=(native|overlayfs) executor=oci sandbox=enabled)$`,
)

func relayRailpackTiming(ctx context.Context, dir string) {
	type logVersion struct {
		size     int64
		modified time.Time
	}
	files := make(map[string]logVersion)
	printed := make(map[string]bool)
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	read := func() {
		for _, name := range []string{launcherLogName + ".2", launcherLogName + ".1", launcherLogName} {
			path := filepath.Join(dir, name)
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() || info.Size() > launcherLogLimit {
				continue
			}
			version := logVersion{info.Size(), info.ModTime()}
			if files[name] == version {
				continue
			}
			body, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			files[name] = version
			for _, raw := range bytes.Split(body, []byte{'\n'}) {
				line := string(bytes.TrimSuffix(raw, []byte{'\r'}))
				if liveRailpackRecord.MatchString(line) && !printed[line] {
					printed[line] = true
					fmt.Println(line)
				}
			}
		}
	}
	for {
		read()
		select {
		case <-ctx.Done():
			read()
			return
		case <-ticker.C:
		}
	}
}

func checkWSLDeterministic(t *testing.T, ctx context.Context, commit string, resumed bool) {
	t.Helper()
	deadline := time.NewTimer(35 * time.Second)
	defer deadline.Stop()
	var bootstrap string
	for {
		var err error
		_, bootstrap, err = observedLaunch()
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-deadline.C:
			t.Fatalf("could not obtain an authenticated Windows host session: %v", err)
		case <-time.After(time.Second):
		}
	}
	path := filepath.Join(os.Getenv("GITHUB_WORKSPACE"), "scripts", "check-deterministic-installation.py")
	args := []string{"-B", path, "--windows-bootstrap-stdin", "--source-commit", commit}
	if os.Getenv("ATL_WINDOWS_RAILPACK_DIAGNOSTIC") == "1" {
		args = append(args, "--windows-railpack-diagnostic", os.Getenv("ATL_WINDOWS_TEST_EVIDENCE"))
		if os.Getenv("ATL_WINDOWS_OVERLAYFS_DIAGNOSTIC") == "1" {
			args = append(args, "--overlayfs-feasibility")
		}
	}
	if resumed {
		args = append(args, "--resume", "--shared-only")
	}
	cmd := exec.CommandContext(ctx, "python", args...)
	cmd.Env = append(os.Environ(), "ATL_WINDOWS_DIAGNOSTIC_DISTRO="+labDistro)
	cmd.Stdin = strings.NewReader(bootstrap + "\n")
	var diagnostics bytes.Buffer
	output := io.MultiWriter(os.Stdout, &diagnostics)
	cmd.Stdout, cmd.Stderr = output, output
	stream, stopStreaming := context.WithCancel(ctx)
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		relayRailpackTiming(stream, appDir)
	}()
	err := cmd.Run()
	stopStreaming()
	<-drained
	if err != nil {
		t.Fatalf("deterministic acquisition and endpoint checks on Windows Server: %v\n%s", err, tailDiagnostic(diagnostics.Bytes()))
	}
	names, err := wslOut(labDistro, "", "docker", "ps", "--all", "--filter", "name=^/atl_installer_openclaw$", "--quiet")
	if err != nil || strings.TrimSpace(names) != "" {
		t.Fatalf("could not confirm the deterministic package ran without an OpenClaw installer: %v", err)
	}
}

func passWSLCheck(t *testing.T, id string) {
	t.Helper()
	t.Log("ATL_WINDOWS_CHECK " + id)
}

func readSetupReceipt(t *testing.T, path string) setupResult {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var r setupResult
	if err := json.Unmarshal(body, &r); err != nil || r.Schema != "atl.windows.setup/1" || r.Attempt == "" {
		t.Fatal("invalid launcher result receipt")
	}
	return r
}

func verifyFreshInventory(t *testing.T, verifier, engineID string) {
	t.Helper()
	check := `
import json, os, pathlib, sqlite3
from atl_test_engine import describe_engine, preflight
root = pathlib.Path(os.environ["AILAB_HOME"]) / "config"
with sqlite3.connect((root / "atl.db").as_uri() + "?mode=ro", uri=True) as db:
    assert db.execute("PRAGMA user_version").fetchone()[0] == 4
    claim = json.loads(db.execute("SELECT value FROM settings WHERE key='lifecycle.lab_binding'").fetchone()[0])
    assert claim["state"] == "established"
assert not list(root.glob("*.snapshot")) and not list(root.glob("lifecycle-migration*"))
assert (root / "lab-identity.json").stat().st_mode & 0o777 == 0o600
expected = describe_engine(os.environ)
assert expected["engine"] == os.environ["ATL_TEST_ENGINE_ID"]
i = expected["inventory"]
assert not i["containers"] and [entry[0] for entry in i["volumes"]] == ["atl_lab_owner"]
assert {n["Name"] for n in i["networks"]} == {"bridge", "host", "none"}
assert len(i["images"]) == 1 and all("atl/helper:" in image for image in i["images"])
preflight(os.environ, "checkpoint")
`
	if _, err := wslOut(labDistro, "", "/usr/bin/python3", "-c",
		"import sys; sys.path.insert(0, sys.argv[1]);\n"+check, strings.TrimSuffix(verifier, "/atl_test_engine.py")); err != nil {
		t.Fatalf("new lab inventory did not match the approved setup effects (engine %x): %v", sha256.Sum256([]byte(engineID)), err)
	}
}

func writeWSLTarget(t *testing.T, engineID string) {
	t.Helper()
	values := make(map[string]string)
	for _, check := range []struct {
		name string
		args []string
	}{
		{"kernel", []string{"uname", "-r"}},
		{"distro", []string{"/usr/bin/python3", "-c", `import platform; print(platform.freedesktop_os_release()["PRETTY_NAME"])`}},
		{"docker", []string{"docker", "version", "--format", "{{.Server.Version}}"}},
		{"compose", []string{"docker", "compose", "version", "--short"}},
	} {
		value, err := wslOut(labDistro, "", check.args...)
		if err != nil || strings.TrimSpace(value) == "" {
			t.Fatalf("missing observed %s version: %v", check.name, err)
		}
		values[check.name] = strings.TrimSpace(value)
	}
	values["engine_sha256"] = fmt.Sprintf("%x", sha256.Sum256([]byte(engineID)))
	body, err := json.Marshal(values)
	if err != nil || os.WriteFile(filepath.Join(os.Getenv("ATL_WINDOWS_TEST_EVIDENCE"), "target.json"), body, 0600) != nil {
		t.Fatal("could not publish observed WSL target")
	}
}
