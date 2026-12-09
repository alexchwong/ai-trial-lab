package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/release"
)

func TestPackagedWSLActivation(t *testing.T) {
	raw := os.Getenv("ATL_WINDOWS_TEST_PACKAGE")
	if raw == "" {
		t.Skip("requires a disposable GitHub-hosted WSL2 job and a verified package")
	}
	name := os.Getenv("ATL_WINDOWS_TEST_DISTRO")
	route := os.Getenv("ATL_WINDOWS_TEST_ROUTE")
	existingAILab := route == "existing" && name == distro
	hosted := os.Getenv("RUNNER_ENVIRONMENT") == "github-hosted" && os.Getenv("RUNNER_OS") == "Windows" &&
		(existingAILab || regexp.MustCompile(`^ATL-CI-[0-9]+-[0-9]+$`).MatchString(name))
	guest := os.Getenv("ATL_WINDOWS_TEST_GUEST_ID")
	if !hosted && (!regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(guest) || (!existingAILab && name != "ATL-VM-"+guest)) {
		t.Fatal("invalid disposable WSL binding")
	}
	if !hosted {
		// Recheck the host here for direct go test invocations as well.
		err := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
			`$s=Get-CimInstance Win32_ComputerSystem; $o=Get-CimInstance Win32_OperatingSystem;
if ($s.Manufacturer -ne 'Microsoft Corporation' -or $s.Model -ne 'Virtual Machine' -or
    $o.ProductType -ne 1 -or [int]$o.BuildNumber -lt 22000) { exit 1 }`).Run()
		if err != nil {
			t.Fatal("the WSL fixture requires a Windows 11 Hyper-V guest or a disposable hosted CI runner")
		}
	}
	labDistro = name
	// The real launcher opens the guest's default browser. Its temporary
	// profile belongs to the disposable VM and can stay open after ATL quits.
	profile, err := os.MkdirTemp("", "atl-wsl-launcher-")
	if err != nil {
		t.Fatal(err)
	}
	appDir = filepath.Join(profile, "AILab")
	if err := os.Mkdir(appDir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(appDir); err != nil {
			t.Errorf("could not remove the test launcher state: %v", err)
		}
	})
	defer saveWSLEvidence(t)
	kernel, err := wslOut(name, "root", "uname", "-r")
	if err != nil || !strings.Contains(strings.ToLower(kernel), "wsl2") {
		t.Fatalf("expected real WSL2: %q %v", kernel, err)
	}
	if _, err := wslOut(name, "root", "test", "!", "-e", "/opt/ailab"); err != nil {
		t.Fatal("the disposable WSL environment already contains ATL")
	}
	sentinel := os.Getenv("ATL_WINDOWS_TEST_SENTINEL")
	if !regexp.MustCompile(`^ATL-(CI-[0-9]+-[0-9]+|VM-[0-9a-f]{32})(-sentinel)?$`).MatchString(sentinel) ||
		(route == "existing" && sentinel == name) {
		t.Fatal("expected a separate disposable WSL sentinel distro")
	}
	sentinelProcess := exec.Command("wsl.exe", "-d", sentinel, "-u", "root", "--exec", "/usr/bin/sleep", "1800")
	if err := sentinelProcess.Start(); err != nil {
		t.Fatalf("could not start the unrelated WSL sentinel process: %v", err)
	}
	defer sentinelProcess.Process.Kill()
	sentinelDone := make(chan error, 1)
	go func() { sentinelDone <- sentinelProcess.Wait() }()
	executables := filepath.SplitList(raw)
	if len(executables) != 3 {
		t.Fatal("the fixture must supply three distinct complete packages")
	}
	previousResolve := launcherExecutable
	t.Cleanup(func() { launcherExecutable = previousResolve })
	builds := make([]release.Identity, len(executables))
	digests := make(map[string]bool)
	for i, exe := range executables {
		if !filepath.IsAbs(exe) {
			t.Fatal("expected an absolute packaged launcher path")
		}
		build, err := release.VerifyWindows(exe, release.Identity{
			Version: os.Getenv("ATL_WINDOWS_TEST_VERSION"), Commit: os.Getenv("GITHUB_SHA"),
			Target: "windows-amd64", Disposition: "safety_test_only",
		})
		if err != nil || digests[build.ManifestDigest] {
			t.Fatalf("expected another complete package: %+v %v", build, err)
		}
		builds[i], digests[build.ManifestDigest] = build, true
	}
	t.Logf("Verified three package manifests on kernel %s.", strings.TrimSpace(kernel))
	st := state{Engine: "existing:" + name, EngineDistro: name}
	if route == "dedicated" {
		distros, err := listDistros()
		if err != nil || contains(distros, distro) {
			t.Fatalf("dedicated qualification expects the ATL distro to be absent: %v", err)
		}
		st.Engine, st.EngineDistro, labDistro = "dedicated", "", distro
	} else if route != "existing" {
		t.Fatal("the disposable runner must select a dedicated or existing Docker route")
	} else if existingAILab {
		unowned := state{Engine: "dedicated"}
		if err := ensureDistro(&unowned); err == nil || !strings.Contains(err.Error(), "distro_ownership_unverified") {
			t.Fatalf("the unowned ailab distro was accepted as dedicated: %v", err)
		}
		if _, err := wslOut(name, "root", "/usr/bin/test", "!", "-e", "/var/lib/ailab-bootstrap"); err != nil {
			t.Fatal("the unowned ailab distro was modified during the refusal")
		}
		t.Log("Unowned ailab was refused as dedicated before selecting its existing Docker route.")
	}
	if err := saveState(&st); err != nil {
		t.Fatal(err)
	}
	if route == "dedicated" {
		checkInterruptedPackageManager(t, &st)
	}
	if err := ensureDistro(&st); err != nil {
		t.Fatal(err)
	}
	if route == "dedicated" {
		if _, err := wslOut(labDistro, "root", "/usr/bin/gpasswd", "-d", "ailab", "docker"); err != nil {
			t.Fatalf("could not construct disposable root-only Docker access: %v", err)
		}
		if _, err := runOut("wsl.exe", "--terminate", labDistro); err != nil {
			t.Fatal(err)
		}
		if err := verifyDockerUser(labDistro, "root"); err != nil {
			t.Fatalf("the dedicated fixture lost root Docker access: %v", err)
		}
		if err := verifyDockerUser(labDistro, ""); err == nil {
			t.Fatal("the root-only Docker fixture still has normal-user access")
		}
		if err := ensureDistro(&st); err != nil {
			t.Fatalf("the verified owned distro did not repair actual-user Docker access: %v", err)
		}
		t.Log("Verified owned dedicated bootstrap repaired root-only Docker access.")
	}
	if _, err := wslOut(labDistro, "", "docker", "compose", "version", "--short"); err != nil {
		t.Fatalf("the actual supervisor user lacks Docker Compose access: %v", err)
	}
	engineBefore, err := wslOut(labDistro, "", "docker", "info", "--format", "{{.ID}}")
	if err != nil || strings.TrimSpace(engineBefore) == "" {
		t.Fatalf("could not bind the selected disposable engine: %v", err)
	}
	t.Logf("Verified normal-user Docker access on the %s route.", route)
	verifier := bindDisposableWSLEngine(t, strings.TrimSpace(engineBefore))
	version, err := wslOut(labDistro, "", "docker", "version", "--format", "{{.Server.Version}}")
	if err != nil {
		t.Fatal(err)
	}
	engineHash := sha256.Sum256([]byte(strings.TrimSpace(engineBefore)))
	t.Logf("Docker server %s, engine ID SHA-256 %x.", strings.TrimSpace(version), engineHash)

	t.Cleanup(func() {
		// Both environments were created for this job and are discarded by CI.
		_, _ = runOut("wsl.exe", "--terminate", labDistro)
	})
	interruptions := map[int][]string{
		1: {"staging", "generation-rename"},
		2: {"verified", "current-link"},
		3: {"activated"},
		4: {"executable-copy"},
		5: {"helper-copy"},
		6: {"metadata-copy"},
	}
	for cycle := 0; cycle <= 10; cycle++ {
		variant := cycle % len(builds)
		exe := executables[variant]
		launcherExecutable = func() (string, error) { return exe, nil }
		packageBuild = builds[variant]
		for _, phase := range interruptions[cycle] {
			interruptActivation(t, &st, phase)
			if _, err := wslOut(labDistro, "", "/usr/bin/python3", "-I", verifier, "resume"); err != nil {
				t.Fatalf("activation interruption changed Docker inventory: %v", err)
			}
		}
		if cycle == 0 {
			checkLegacyLaunchWindow(t, &st, verifier)
		}
		runWSLCycle(t, &st, cycle, nil)
		if _, err := wslOut(labDistro, "", "/usr/bin/python3", "-I", verifier, "checkpoint"); err != nil {
			t.Fatalf("the disposable engine could not record the observed lifecycle effects: %v", err)
		}
		generations, err := wslOut(labDistro, "", "/usr/bin/ls", "-1", "/opt/ailab/generations")
		if err != nil || len(strings.Fields(generations)) > 3 {
			t.Fatalf("generation retention exceeded the transient bound: %s %v", generations, err)
		}
		t.Logf("Cycle %d manifest %s, installed generations %d", cycle, packageBuild.ManifestDigest, len(strings.Fields(generations)))
	}
	// An unchanged package is also an exclusive activation. After its ready
	// receipt is consumed, it must complete pending retention without an update.
	g, err := activateGeneration(&st)
	if err != nil || g.Digest != packageBuild.ManifestDigest {
		t.Fatalf("same-package activation after cycle ten: %+v %v", g, err)
	}
	generations, err := wslOut(labDistro, "", "/usr/bin/ls", "-1", "/opt/ailab/generations")
	if err != nil || len(strings.Fields(generations)) != 2 {
		t.Fatalf("same-package reopen did not retain exactly current and previous: %s %v", generations, err)
	}
	t.Log("Same-package reopen retained exactly current and previous.")
	checkCorruptWSLBootstrap(t, &st)
	fixture := strings.TrimSuffix(verifier, "/atl_test_engine.py") + "/check-wsl-migration-fixture.py"
	if _, err := wslOut(labDistro, "", "/usr/bin/python3", "-I", fixture, "seed", generationExecutable()); err != nil {
		t.Fatalf("could not establish the populated schema-2 test fixture: %v", err)
	}

	qualifyWindowsMigration(t, &st, fixture)
	if _, err := wslOut(labDistro, "", "/usr/bin/python3", "-I", fixture, "verify", generationExecutable()); err != nil {
		t.Fatalf("migrated volume evidence changed: %v", err)
	}
	checkWSLCacheCycles(t, &st, fixture)
	if _, err := wslOut(labDistro, "", "/usr/bin/python3", "-I", fixture, "session-recovery", generationExecutable()); err != nil {
		t.Fatalf("packaged WSL session recovery: %v", err)
	}
	t.Log("The packaged WSL supervisor expired its private display ticket, drained SIGTERM, and preserved ordinary and stopped app identities.")
	// Query the Windows list without making a command inside either distro.
	// WSL controls idle lifetime independently of a successful ATL Quit.
	time.Sleep(10 * time.Second)
	active, err := runOut("wsl.exe", "--list", "--running", "--quiet")
	if err != nil {
		t.Fatalf("could not observe WSL idle lifetime after Quit: %v", err)
	}
	runningNames := strings.Fields(active)
	if !contains(runningNames, sentinel) {
		t.Fatal("the unrelated WSL sentinel distro stopped after ATL Quit")
	}
	t.Logf("Ten seconds after ATL Quit, lab distro running=%t, unrelated distro running=true.", contains(runningNames, labDistro))
	engineAfter, err := wslOut(labDistro, "", "docker", "info", "--format", "{{.ID}}")
	if err != nil || strings.TrimSpace(engineAfter) != strings.TrimSpace(engineBefore) {
		t.Fatalf("selected Docker engine changed during the lifecycle test: %v", err)
	}
	select {
	case err := <-sentinelDone:
		t.Fatalf("the original unrelated WSL sentinel process stopped during qualification: %v", err)
	default:
		t.Log("The unrelated WSL distro session stayed active through ATL Quit and reopen.")
	}
}

func checkInterruptedPackageManager(t *testing.T, st *state) {
	t.Helper()
	original := bootstrapScript
	defer func() { bootstrapScript = original }()
	entry := []byte("engine)\n  check_installation \"${2:?installation ID}\"")
	const seed = `
  fixture=$(mktemp -d)
  mkdir -p "$fixture/pkg/DEBIAN"
  printf '%s\n' 'Package: atl-qualification-checkpoint' 'Version: 1' 'Architecture: all' 'Maintainer: ATL fixture' 'Description: Disposable package manager checkpoint' > "$fixture/pkg/DEBIAN/control"
  dpkg-deb --build "$fixture/pkg" "$fixture/checkpoint.deb" >/dev/null
  dpkg --unpack "$fixture/checkpoint.deb" >/dev/null
`
	// These bytes run only in the dedicated distro just created for this test.
	bootstrapScript = bytes.ReplaceAll(bootstrapScript, []byte("\r\n"), []byte("\n"))
	if !bytes.Contains(bootstrapScript, entry) {
		t.Fatal("the owned engine bootstrap boundary moved")
	}
	bootstrapScript = bytes.Replace(bootstrapScript, entry, append(bytes.Clone(entry), seed...), 1)
	if err := ensureDistro(st); err == nil || !strings.Contains(err.Error(), "package manager has an interrupted operation") {
		t.Fatalf("bootstrap did not stop at the observed dpkg interruption: %v", err)
	}
	if hasNote(st, "done:engine") {
		t.Fatal("bootstrap checkpoint advanced across incomplete package configuration")
	}
	if _, err := wslOut(labDistro, "root", "/usr/bin/dpkg", "--configure", "atl-qualification-checkpoint"); err != nil {
		t.Fatal("could not complete the single disposable fixture package")
	}
	t.Log("Interrupted dpkg state was preserved and the engine checkpoint stayed pending.")
}

func checkCorruptWSLBootstrap(t *testing.T, st *state) {
	t.Helper()
	// Ensure the previous checkpoint records the last verified exact
	// readiness receipt before simulating a torn current record.
	if err := saveState(st); err != nil {
		t.Fatal(err)
	}
	const damaged = "{"
	path := filepath.Join(appDir, "bootstrap.json")
	if err := os.WriteFile(path, []byte(damaged), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadState(); !errors.Is(err, errBootstrapCorrupt) {
		t.Fatal("launcher did not diagnose a damaged bootstrap state")
	}
	declined := false
	if _, err := recoverBootstrapCheckpoint(func(string) bool { declined = true; return false }); err == nil || !declined ||
		!strings.Contains(err.Error(), "Checkpoint recovery declined") {
		t.Fatal("launcher did not respect declined checkpoint recovery")
	}
	if body, _ := os.ReadFile(path); string(body) != damaged {
		t.Fatal("declined recovery changed the damaged checkpoint")
	}
	recovered, err := recoverBootstrapCheckpoint(func(string) bool { return true })
	if err != nil || recovered.InstallationID != st.InstallationID || recovered.Engine != st.Engine ||
		recovered.Readiness == nil || *recovered.Readiness != *st.Readiness {
		t.Fatalf("failed to restore the checked bootstrap state: %v", err)
	}
	files, err := filepath.Glob(filepath.Join(appDir, ".bootstrap-corrupt-*.json"))
	if err != nil || len(files) != 1 {
		t.Fatal("checkpoint recovery did not retain the damaged record")
	}
	if body, _ := os.ReadFile(files[0]); string(body) != damaged {
		t.Fatal("preserved bootstrap corruption evidence differs")
	}
	*st = recovered
	t.Log("Corrupt bootstrap checkpoint refused by default and restored only after confirming matching installation evidence.")
}

func saveWSLEvidence(t *testing.T) {
	output := os.Getenv("ATL_WINDOWS_TEST_EVIDENCE")
	if output == "" {
		return
	}
	for _, name := range []string{launcherLogName, launcherLogName + ".1", launcherLogName + ".2"} {
		body, err := os.ReadFile(filepath.Join(appDir, name))
		if err == nil {
			if err := os.WriteFile(filepath.Join(output, name+".raw"), body, 0600); err != nil {
				t.Error("could not save bounded launcher diagnostics")
			}
		}
	}
	// Export the transaction state, excluding local paths, user IDs and raw receipts.
	raw, err := wslOut(labDistro, "", "/usr/bin/python3", "-I", "-c", `
import json, pathlib
p = pathlib.Path("/var/lib/ailab-bootstrap/update.json")
if p.exists():
    data = json.loads(p.read_text())
    def fields(record):
        return {key: record[key] for key in ("digest", "attempt", "phase") if key in record} if record else None
    print(json.dumps({**{key: fields(data.get(key)) for key in ("active", "pending", "previous")},
                      **{key: [fields(r) for r in data.get(key, [])] for key in ("retired", "damaged")}}))
`)
	if err == nil && json.Valid([]byte(raw)) {
		if err := os.WriteFile(filepath.Join(output, "activation.json"), []byte(raw), 0600); err != nil {
			t.Error("could not save activation diagnostics")
		}
	}
	if checkpoint, err := loadState(); err == nil {
		summary, err := json.Marshal(map[string]any{
			"schema": checkpoint.Schema, "stage": checkpoint.Stage, "notes": checkpoint.Notes,
			"owned": checkpoint.DistroCreation, "readiness_recorded": checkpoint.Readiness != nil,
		})
		if err != nil || os.WriteFile(filepath.Join(output, "bootstrap-summary.json"), summary, 0600) != nil {
			t.Error("could not save bootstrap diagnostics")
		}
	}
}

const preGenerationSHA = "ec03c4062ce30251dc34afd93704233dc5fcd102"

func checkLegacyLaunchWindow(t *testing.T, st *state, verifier string) {
	t.Helper()
	exe := os.Getenv("ATL_WINDOWS_LEGACY_PACKAGE")
	identity, err := release.VerifyWindows(exe, release.Identity{Version: packageBuild.Version, Commit: preGenerationSHA,
		Target: "windows-amd64", Disposition: "safety_test_only", Kind: "dev"})
	if err != nil {
		t.Fatalf("invalid pinned pre-Part-B package: %v", err)
	}
	source, err := wslOut(labDistro, "", "wslpath", "-a", filepath.Dir(exe))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wslOut(labDistro, "", "/usr/bin/python3", "-I", verifier, "resume"); err != nil {
		t.Fatal("legacy race requires the bound disposable engine")
	}
	const install = `
import os, pathlib, shutil, sys
source = pathlib.Path(sys.argv[1])
base = pathlib.Path("/opt/ailab")
base.mkdir()
for src in [source / "MANIFEST.json", *sorted((source / "linux").iterdir())]:
    target = base / src.name
    shutil.copyfile(src, target)
    target.chmod(0o644 if src.suffix == ".json" else 0o755)
(base / "unrecognised").write_text("preserve me")
`
	if _, err := wslOut(labDistro, "root", "/usr/bin/python3", "-I", "-c", install, strings.TrimSpace(source)); err != nil {
		t.Fatal(err)
	}
	interruptActivation(t, st, "legacy-backup")
	g, err := activateGeneration(st)
	if err != nil {
		t.Fatalf("flat conversion did not recover after backing up the legacy inode: %v", err)
	}
	const inspect = `
import hashlib, json, pathlib
base = pathlib.Path("/opt/ailab")
record = json.loads(pathlib.Path("/var/lib/ailab-bootstrap/update.json").read_text())["legacy"]
assert set(record["files"]) == {"ailab", "ailab-helper-linux-amd64", "MANIFEST.json"}
assert not record["missing"]
for name, evidence in record["files"].items():
    path = base / (name if name != "ailab" else "legacy-ailab-" + evidence["digest"])
    info = path.stat()
    assert evidence["identity"] == [info.st_dev, info.st_ino]
    assert evidence["digest"] == hashlib.sha256(path.read_bytes()).hexdigest()
assert (base / "unrecognised").read_text() == "preserve me"
assert (base / "ailab").readlink().as_posix() == "current/linux/ailab"
print(base / ("legacy-ailab-" + record["files"]["ailab"]["digest"]))
`
	old, err := wslOut(labDistro, "", "/usr/bin/python3", "-I", "-c", inspect)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Second)
	defer cancel()
	old = strings.TrimSpace(old)
	child := exec.CommandContext(ctx, "wsl.exe", "-d", labDistro, "--cd", "~", "--exec", old, "supervise")
	log, err := openLauncherLog(appDir)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	logFile = log
	defer func() { logFile = nil }()
	child.Stdout, child.Stderr = log, log
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	expected := identity.Version + " " + identity.Commit
	deadline := time.Now().Add(35 * time.Second)
	for {
		if raw, err := wslOut(labDistro, "", old, "running-identity"); err == nil && strings.TrimSpace(raw) == expected {
			break
		}
		select {
		case err := <-done:
			body, _ := os.ReadFile(filepath.Join(appDir, launcherLogName))
			t.Fatalf("the old supervisor did not win its admission window: %v\n%s", err, tailDiagnostic(body))
		case <-time.After(500 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("the pinned old supervisor never reported its live build identity")
		}
	}
	// Tests call the same post-activation launcher path while the real
	// pre-Part-B process owns the lifetime lock.
	if err := launchGeneration(st, g, func(string) { t.Error("the losing launcher opened a browser") }); err == nil ||
		!strings.Contains(err.Error(), "another_build_started") {
		t.Fatalf("launcher did not report the old build won: %v", err)
	}
	if st.Readiness != nil {
		t.Fatal("the losing launcher recorded readiness")
	}
	if current, err := observeGeneration(st); err != nil || current != g {
		t.Fatalf("the losing launcher changed the active generation: %v", err)
	}
	if raw, err := wslOut(labDistro, "", old, "running-identity"); err != nil || strings.TrimSpace(raw) != expected {
		t.Fatal("the old supervisor was displaced")
	}
	url, err := wslOut(labDistro, "", old, "url")
	if err != nil {
		t.Fatal("the old supervisor lost its control endpoint")
	}
	if err := quitPackagedWSL(strings.TrimSpace(url), false); err != nil {
		t.Fatalf("could not close the old supervisor through its UI: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("the old supervisor did not exit after Quit")
	}
	if _, err := wslOut(labDistro, "", "/usr/bin/python3", "-I", verifier, "checkpoint"); err != nil {
		t.Fatal(err)
	}
	t.Logf("Flat conversion retained exact legacy inodes. Pre-Part-B manifest %s won the launch window without being displaced.", identity.ManifestDigest)
}

func interruptActivation(t *testing.T, st *state, phase string) {
	t.Helper()
	original := activationScript
	defer func() { activationScript = original }()
	const entry = "if __name__ == \"__main__\":"
	hook := fmt.Sprintf(`
_cut = %q
def stop():
    print("CI activation interruption after", _cut, flush=True)
    os._exit(71)

_persist = persist
def persist(state):
    _persist(state)
    pending = state.get("pending")
    if pending and pending["phase"] == _cut and (_cut != "staging" or pending.get("stage_identity")):
        stop()

_copy = shutil.copyfileobj
def copy(inp, out, *args):
    name = pathlib.Path(out.name).name
    if ((_cut == "executable-copy" and name == "ailab") or
        (_cut == "helper-copy" and name.startswith("ailab-helper-linux-")) or
        (_cut == "metadata-copy" and name == "Owner_Guide.md.txt")):
        out.write(inp.read(4096))
        out.flush()
        os.fsync(out.fileno())
        stop()
    _copy(inp, out, *args)
shutil.copyfileobj = copy

_rename = os.rename
def rename(source, target, *args):
    _rename(source, target, *args)
    if _cut == "generation-rename" and source.name.startswith(".staging-") and target.parent == GENERATIONS:
        stop()
os.rename = rename

_link = os.link
def link(source, target, *args, **kwargs):
    _link(source, target, *args, **kwargs)
    if _cut == "legacy-backup":
        stop()
os.link = link

_select = select_generation
def select_generation(record):
    _select(record)
    if _cut == "current-link":
        stop()
`, phase)
	activationScript = []byte(strings.Replace(string(original), entry, hook+"\n"+entry, 1))
	if _, err := activateGeneration(st); err == nil || !strings.Contains(err.Error(), "CI activation interruption after "+phase) {
		t.Fatalf("expected durable %s interruption: %v", phase, err)
	}
	if phase == "activated" || phase == "current-link" {
		if _, err := wslOut(labDistro, "", "/usr/bin/timeout", "10", generationExecutable(), "supervise"); err == nil ||
			!strings.Contains(err.Error(), "generation_superseded") {
			t.Fatalf("candidate became runnable before its launch admission was journalled: %v", err)
		}
	}
	t.Logf("Interrupted real WSL activation at %s and verified its admission boundary.", phase)
}

func bindDisposableWSLEngine(t *testing.T, engineID string) string {
	t.Helper()
	root, err := wslOut(labDistro, "", "/usr/bin/mktemp", "-d")
	if err != nil {
		t.Fatal(err)
	}
	root = strings.TrimSpace(root)
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	clientRoot, err := wslOut(labDistro, "", "wslpath", "-a", os.Getenv("GITHUB_WORKSPACE"))
	if err != nil {
		t.Fatal(err)
	}
	verifier := strings.TrimSpace(clientRoot) + "/scripts/atl_test_engine.py"
	entries := map[string]string{
		"ATL_TEST_ENGINE": "disposable", "ATL_TEST_ENGINE_ID": engineID,
		"ATL_TEST_RUN_ID": hex.EncodeToString(random[:]), "ATL_TEST_ROOT": root,
		"AILAB_HOME": root + "/lab", "DOCKER_HOST": "unix:///var/run/docker.sock",
	}
	bridged := strings.Split(os.Getenv("WSLENV"), ":")
	for key, value := range entries {
		t.Setenv(key, value)
		bridged = append(bridged, key+"/u")
	}
	t.Setenv("WSLENV", strings.Join(bridged, ":"))
	for _, negative := range [][]string{
		{"-u", "ATL_TEST_ENGINE"},
		{"ATL_TEST_ENGINE_ID=wrong-test-engine"},
		{"AILAB_HOME=" + root + "/../incorrect-lab-root"},
	} {
		args := append([]string{"/usr/bin/env"}, negative...)
		args = append(args, "/usr/bin/python3", "-I", verifier, "begin")
		if _, err := wslOut(labDistro, "", args...); err == nil {
			t.Fatal("unsafe disposable engine binding was accepted")
		}
	}
	if _, err := wslOut(labDistro, "", "/usr/bin/python3", "-I", verifier, "begin"); err != nil {
		t.Fatalf("disposable-engine preflight: %v", err)
	}
	label := "atl.fixture.run=" + entries["ATL_TEST_RUN_ID"]
	if _, err := wslOut(labDistro, "", "docker", "volume", "create", "--label", label, "atl_lab_owner"); err != nil {
		t.Fatal("could not create the isolated foreign marker fixture")
	}
	before, err := wslOut(labDistro, "", "docker", "volume", "inspect", "atl_lab_owner")
	if err != nil {
		t.Fatal("could not inspect the isolated foreign marker fixture")
	}
	other, err := wslOut(labDistro, "", "/usr/bin/mktemp", "-d")
	if err != nil {
		t.Fatal("could not establish the separate test root for negative preflight")
	}
	other = strings.TrimSpace(other)
	if _, err := wslOut(labDistro, "", "/usr/bin/env", "ATL_TEST_ROOT="+other, "AILAB_HOME="+other+"/lab",
		"/usr/bin/python3", "-I", verifier, "begin"); err == nil || !strings.Contains(err.Error(), "pre-existing container, claim or volume") {
		t.Fatalf("preflight did not refuse the exact foreign marker: %v", err)
	}
	after, err := wslOut(labDistro, "", "docker", "volume", "inspect", "atl_lab_owner")
	if err != nil || before != after || !strings.Contains(after, entries["ATL_TEST_RUN_ID"]) {
		t.Fatal("the foreign marker was not preserved exactly")
	}
	if _, err := wslOut(labDistro, "", "docker", "volume", "rm", "atl_lab_owner"); err != nil {
		t.Fatal("could not remove the recorded test-only marker")
	}
	if _, err := wslOut(labDistro, "", "/usr/bin/python3", "-I", verifier, "resume"); err != nil {
		t.Fatalf("negative bootstrap preflight changed the leased engine inventory: %v", err)
	}
	t.Log("Missing binding, wrong engine, mismatched root, and a foreign production marker were refused.")
	return verifier
}

func qualifyWindowsMigration(t *testing.T, st *state, fixture string) {
	t.Helper()
	exe := os.Getenv("ATL_WINDOWS_MIGRATION_CANDIDATE")
	if !filepath.IsAbs(exe) {
		t.Fatal("the fixture must supply the exact rollout-candidate archive")
	}
	previousBuild, previousExecutable := packageBuild, launcherExecutable
	launcherExecutable = func() (string, error) { return exe, nil }
	candidate, err := release.VerifyWindows(exe, release.Identity{
		Version: os.Getenv("ATL_WINDOWS_TEST_VERSION"), Commit: os.Getenv("GITHUB_SHA"),
		Target: "windows-amd64", Kind: "candidate", Disposition: "safety_rollout_candidate",
	})
	if err != nil {
		t.Fatal(err)
	}
	packageBuild = candidate
	g, err := activateGeneration(st)
	if err != nil {
		t.Fatal(err)
	}
	target := generationExecutable()
	output, err := wslOut(labDistro, "", target, "lifecycle-migration", "preview")
	if err != nil {
		t.Fatalf("migration preview: %v", err)
	}
	var preview struct {
		Challenge    string           `json:"challenge"`
		Build        release.Identity `json:"build"`
		Engine       string           `json:"engine_id"`
		MetadataRoot string           `json:"metadata_root"`
		IdentityPath string           `json:"identity_path"`
		Warning      string           `json:"warning"`
		Snapshot     struct {
			Schema int    `json:"schema"`
			Digest string `json:"sha256"`
			Path   string `json:"path"`
		} `json:"snapshot"`
	}
	if err := json.Unmarshal([]byte(output), &preview); err != nil || preview.Challenge == "" ||
		preview.Build.ManifestDigest != candidate.ManifestDigest || preview.Engine != os.Getenv("ATL_TEST_ENGINE_ID") ||
		preview.MetadataRoot != g.MetadataRoot || !strings.Contains(preview.Warning, "older ATL builds") ||
		!strings.HasPrefix(preview.Snapshot.Path, g.MetadataRoot+"/") ||
		!strings.HasPrefix(preview.IdentityPath, g.MetadataRoot+"/") ||
		preview.Snapshot.Schema != 2 || !hexDigest.MatchString(preview.Snapshot.Digest) {
		t.Fatal("migration preview did not bind a schema-2 snapshot to the candidate and disposable engine")
	}
	if _, err := wslOut(labDistro, "", "/usr/bin/timeout", "10", target, "supervise"); err == nil ||
		(!strings.Contains(err.Error(), "lifecycle-migration-approval.json") && !strings.Contains(err.Error(), "owner approval")) {
		t.Fatalf("unapproved candidate did not refuse startup: %v", err)
	}
	packageBuild, launcherExecutable = previousBuild, previousExecutable
	_, blocked := activateGeneration(st)
	if blocked == nil || !strings.Contains(blocked.Error(), "reopen the current verified package") {
		t.Fatalf("an unresolved post-launch generation permitted switching: %v", blocked)
	}
	packageBuild = candidate
	launcherExecutable = func() (string, error) { return exe, nil }
	if _, err := wslOut(labDistro, "", target, "lifecycle-migration", "approve", "invalid-CI-challenge"); err == nil {
		t.Fatal("stale migration challenge was accepted")
	}
	if _, err := wslOut(labDistro, "", target, "lifecycle-migration", "approve", preview.Challenge); err != nil {
		t.Fatal("the exact migration challenge was rejected")
	}
	body, err := wslOut(labDistro, "", "/usr/bin/python3", "-I", fixture, "interrupt-after-migration", target)
	if err != nil {
		t.Fatalf("could not interrupt the exact candidate after real migration: %v", err)
	}
	t.Log(strings.TrimSpace(body))
	packageBuild, launcherExecutable = previousBuild, previousExecutable
	if _, err := activateGeneration(st); err == nil || !strings.Contains(err.Error(), "reopen the current verified package") {
		t.Fatalf("the interrupted migrated generation permitted switching: %v", err)
	}
	packageBuild = candidate
	launcherExecutable = func() (string, error) { return exe, nil }
	if current, err := activateGeneration(st); err != nil || current != g {
		t.Fatalf("same-manifest recovery lost the original launch attempt: %+v %v", current, err)
	}
	checkPackagedWindowsLauncher(t, exe)
	*st, err = loadState()
	if err != nil {
		t.Fatalf("could not reload the packaged launcher's readiness checkpoint: %v", err)
	}
	schema, err := wslOut(labDistro, "", "/usr/bin/python3", "-I", "-c",
		"import sqlite3,sys; print(sqlite3.connect('file:'+sys.argv[1]+'?mode=ro', uri=True).execute('PRAGMA user_version').fetchone()[0])",
		g.MetadataRoot+"/atl.db")
	if err != nil || strings.TrimSpace(schema) != "3" {
		t.Fatalf("expected exact candidate to complete schema 3: %q %v", schema, err)
	}
	snapshot, err := wslOut(labDistro, "", "/usr/bin/python3", "-I", "-c", `
import hashlib, pathlib, sqlite3, stat, sys
root, snapshot, sidecar = (pathlib.Path(arg).resolve(strict=True) for arg in sys.argv[1:])
assert snapshot.is_relative_to(root) and sidecar.is_relative_to(root)
assert stat.S_IMODE(sidecar.stat().st_mode) == 0o600
with sqlite3.connect(snapshot.as_uri() + "?mode=ro", uri=True) as connection:
    assert connection.execute("PRAGMA user_version").fetchone()[0] == 2
print(hashlib.sha256(snapshot.read_bytes()).hexdigest())
`, g.MetadataRoot, preview.Snapshot.Path, preview.IdentityPath)
	if err != nil || strings.TrimSpace(snapshot) != preview.Snapshot.Digest {
		t.Fatalf("migration changed the exact v2 snapshot or lost its private identity sidecar: %v", err)
	}
	t.Logf("Retained v2 snapshot SHA-256 %s with its private identity sidecar.", preview.Snapshot.Digest)
	t.Logf("Migrated schema 2 to 3 after exact disposable approval of manifest %s.", candidate.ManifestDigest)
}

func checkWSLCacheCycles(t *testing.T, st *state, fixture string) {
	t.Helper()
	packages := filepath.SplitList(os.Getenv("ATL_WINDOWS_CACHE_QUALIFICATION_PACKAGES"))
	if len(packages) != 3 {
		t.Fatal("managed cache qualification requires three complete disposable schema-3 packages")
	}
	builds := make([]release.Identity, len(packages))
	for i, exe := range packages {
		build, err := release.VerifyWindows(exe, release.Identity{
			Version: os.Getenv("ATL_WINDOWS_TEST_VERSION"), Commit: os.Getenv("GITHUB_SHA"),
			Target: "windows-amd64", Kind: "dev", Disposition: "safety_rollout_candidate",
		})
		if err != nil {
			t.Fatalf("cache qualification package failed verification: %v", err)
		}
		builds[i] = build
	}
	if _, err := wslOut(labDistro, "", "/usr/bin/python3", "-I", fixture, "init-cache", generationExecutable()); err != nil {
		t.Fatalf("could not seed disposable managed cache and foreign sentinel: %v", err)
	}
	for cycle := 1; cycle <= 10; cycle++ {
		i := (cycle - 1) % len(packages)
		packageBuild = builds[i]
		launcherExecutable = func() (string, error) { return packages[i], nil }
		if cycle == 2 {
			if _, err := activateGeneration(st); err != nil {
				t.Fatal(err)
			}
			body, err := wslOut(labDistro, "", "/usr/bin/python3", "-I", fixture,
				"interrupt-cache", generationExecutable())
			if err != nil {
				t.Fatalf("could not interrupt the approved cache removal: %v", err)
			}
			t.Log(strings.TrimSpace(body))
		}
		runWSLCycle(t, st, cycle, func() {
			body, err := wslOut(labDistro, "", "/usr/bin/python3", "-I", fixture,
				"cycle-cache", generationExecutable(), fmt.Sprint(cycle))
			if err != nil {
				t.Fatalf("managed cache qualification cycle %d: %v", cycle, err)
			}
			t.Log(strings.TrimSpace(body))
		})
		items, err := wslOut(labDistro, "", "/usr/bin/ls", "-1", "/opt/ailab/generations")
		if err != nil || len(strings.Fields(items)) > 3 {
			t.Fatalf("schema-3 cycle %d exceeded the generation bound: %v", cycle, err)
		}
		t.Logf("Schema-3 cycle %d manifest %s, installed generations %d.", cycle, packageBuild.ManifestDigest, len(strings.Fields(items)))
	}
}

func checkPackagedWindowsLauncher(t *testing.T, exe string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	command := func() *exec.Cmd {
		cmd := exec.CommandContext(ctx, exe)
		cmd.Env = append(os.Environ(), "LOCALAPPDATA="+filepath.Dir(appDir))
		return cmd
	}
	first := command()
	if err := first.Start(); err != nil {
		t.Fatal("could not start the exact packaged Windows launcher")
	}
	done := make(chan error, 1)
	go func() { done <- first.Wait() }()
	deadline := time.Now().Add(60 * time.Second)
	var bootstrap string
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("packaged Windows launcher exited before Quit: %v", err)
		default:
		}
		if launch, err := readWindowsLaunch(); err == nil {
			bootstrap, err = verifiedSignIn(launch, packageIdentity())
			if err == nil {
				break
			}
		}
		bootstrap = ""
		time.Sleep(time.Second)
	}
	if bootstrap == "" {
		body, _ := os.ReadFile(filepath.Join(appDir, launcherLogName))
		t.Fatalf("packaged Windows launcher did not reach the exact authenticated control endpoint:\n%s", tailDiagnostic(body))
	}
	closeBrowserTab(t, strings.TrimSpace(bootstrap))
	t.Log("Verified the exact supervisor through Windows loopback and signed in with the separate browser URL.")
	second := command()
	if err := second.Run(); err != nil {
		t.Fatalf("the second packaged launch did not complete through the launcher mutex: %v", err)
	}
	select {
	case err := <-done:
		t.Fatalf("the second launch displaced the original Windows launcher: %v", err)
	default:
	}
	bootstrap, err := wslOut(labDistro, "", generationExecutable(), "url")
	if err != nil {
		t.Fatal("the original generation is unavailable after the second launch")
	}
	if err := quitPackagedWSL(strings.TrimSpace(bootstrap), true); err != nil {
		t.Fatalf("authenticated Quit of the packaged Windows launcher: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("packaged Windows launcher did not exit cleanly: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("packaged Windows launcher remained after Quit")
	}
	checkpoint, err := loadState()
	if err != nil || checkpoint.Readiness == nil || checkpoint.Readiness.Digest != packageBuild.ManifestDigest {
		t.Fatal("the packaged Windows launcher did not retain the exact readiness checkpoint")
	}
	t.Log("Exact packaged Windows launcher started, reopened through its mutex, and exited after authenticated Quit.")
}

func runWSLCycle(t *testing.T, st *state, cycle int, during func()) {
	t.Helper()

	g, err := activateGeneration(st)
	if err != nil {
		t.Fatal(err)
	}
	again, err := activateGeneration(st)
	if err != nil || again != g {
		t.Fatalf("repeated activation lost the exact attempt: %+v %v", again, err)
	}
	cmd := exec.Command("wsl.exe", "-d", labDistro, "--cd", "~", "--exec", generationExecutable(), "supervise")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	log, err := openLauncherLog(appDir)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	deadline := time.Now().Add(30 * time.Second)
	var running string
	for time.Now().Before(deadline) {
		running, err = wslOut(labDistro, "", generationExecutable(), "running-identity")
		if err == nil {
			break
		}
		select {
		case err := <-done:
			body, _ := os.ReadFile(filepath.Join(appDir, launcherLogName))
			t.Fatalf("supervisor exited before admission: %v\n%s", err, body)
		case <-time.After(time.Second):
		}
	}
	if strings.TrimSpace(running) != packageIdentity() {
		body, _ := os.ReadFile(filepath.Join(appDir, launcherLogName))
		t.Fatalf("wrong live identity: %s %v\n%s", running, err, body)
	}
	if _, err := activateGeneration(st); err == nil || !strings.Contains(err.Error(), "update_blocked_running") {
		t.Fatalf("live supervisor did not block activation: %v", err)
	}
	if cycle == 0 {
		priorLog := logFile
		logFile = log
		defer func() { logFile = priorLog }()
		var reconnected bool
		if err := launchGeneration(st, g, func(string) { reconnected = true }); err != nil || !reconnected {
			t.Fatalf("same-generation supervisor won the lock but the launcher did not reconnect: %v", err)
		}
		select {
		case err := <-done:
			t.Fatalf("reconnect displaced the winning supervisor: %v", err)
		default:
		}
		t.Log("The winning same-generation WSL supervisor stayed active after the competing launcher reconnected.")
	}
	if during != nil {
		during()
	}
	bootstrap, err := wslOut(labDistro, "", generationExecutable(), "url")
	if err != nil {
		t.Fatal(err)
	}
	if err := quitPackagedWSL(strings.TrimSpace(bootstrap), packageBuild.Disposition == "safety_rollout_candidate"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("supervisor quit: %v", err)
		}
	case <-time.After(45 * time.Second):
		body, _ := os.ReadFile(filepath.Join(appDir, launcherLogName))
		receipt, _ := wslOut(labDistro, "", "/usr/bin/python3", "-I", "-c",
			"import json,sqlite3,sys; db=sqlite3.connect('file:'+sys.argv[1]+'?mode=ro', uri=True); print(json.dumps(db.execute(\"select action,state,result_json from maintenance order by updated_at desc limit 3\").fetchall()))",
			g.MetadataRoot+"/atl.db")
		t.Fatalf("supervisor stayed active after signed-in Quit: %s\n%s", strings.TrimSpace(receipt), tailDiagnostic(body))
	}
	if err := saveGenerationReady(st, g); err != nil {
		t.Fatal(err)
	}
	if cycle == 0 {
		// Corrupt a known payload in this disposable generation. A repair must
		// preserve the exact attempt and the damaged directory as evidence.
		guide := strings.TrimSuffix(generationExecutable(), "linux/ailab") + "Owner_Guide.md.txt"
		if _, err := wslOut(labDistro, "root", "/usr/bin/truncate", "-s", "0", guide); err != nil {
			t.Fatal(err)
		}
		if _, err := wslOut(labDistro, "", generationExecutable(), "preflight"); err == nil {
			t.Fatal("corrupt generation passed package verification")
		}
		repaired, err := activateGeneration(st)
		if err != nil || repaired != g {
			t.Fatalf("repair changed the original generation attempt: %+v %v", repaired, err)
		}
		if _, err := wslOut(labDistro, "", generationExecutable(), "preflight"); err != nil {
			t.Fatalf("repaired generation failed complete verification: %v", err)
		}
		raw, err := wslOut(labDistro, "root", "/usr/bin/python3", "-I", "-c", `
import json, pathlib
j = json.loads(pathlib.Path("/var/lib/ailab-bootstrap/update.json").read_text())
assert j["pending"] is None and len(j["damaged"]) == 1
record, = j["damaged"]
path = pathlib.Path("/opt/ailab/.damaged-" + record["attempt"])
info = path.lstat()
assert record["identity"] == [info.st_dev, info.st_ino]
assert (path / "Owner_Guide.md.txt").stat().st_size == 0
print(record["digest"])
`)
		if err != nil || strings.TrimSpace(raw) != g.Digest {
			t.Fatalf("repair lost the damaged recovery set: %q %v", raw, err)
		}
		t.Log("Exact-manifest repair retained the damaged directory and its on-disk identity.")
	}
}

func quitPackagedWSL(raw string, migrated bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() != "lab.localhost" {
		return errors.New("invalid WSL bootstrap URL")
	}
	origin := "http://" + u.Host
	client := &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, "127.0.0.1:"+u.Port())
		}},
	}
	bootstrap, err := client.Get(raw)
	if err != nil {
		return err
	}
	bootstrap.Body.Close()
	if bootstrap.StatusCode != http.StatusSeeOther || len(bootstrap.Cookies()) == 0 {
		return fmt.Errorf("bootstrap returned HTTP %d", bootstrap.StatusCode)
	}
	sessionReq, err := http.NewRequest(http.MethodGet, origin+"/api/v1/session", nil)
	if err != nil {
		return err
	}
	cookie := bootstrap.Cookies()[0]
	sessionReq.AddCookie(cookie)
	session, err := client.Do(sessionReq)
	if err != nil {
		return err
	}
	var token struct {
		CSRF string `json:"csrf"`
	}
	decodeErr := json.NewDecoder(session.Body).Decode(&token)
	session.Body.Close()
	if session.StatusCode != http.StatusOK || decodeErr != nil || token.CSRF == "" {
		return fmt.Errorf("session read returned HTTP %d", session.StatusCode)
	}
	quitBody := `{"mode":"leave_running"}`
	if migrated {
		quitBody = `{"mode":"stop_all"}`
	}
	req, err := http.NewRequest(http.MethodPost, origin+"/api/v1/quit", strings.NewReader(quitBody))
	if err != nil {
		return err
	}
	req.AddCookie(cookie)
	req.Header.Set("Origin", origin)
	req.Header.Set("X-CSRF-Token", token.CSRF)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "wsl-ci-quit-"+rand.Text())
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("Quit admission returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func tailDiagnostic(body []byte) []byte {
	const limit = 8192
	if len(body) > limit {
		return body[len(body)-limit:]
	}
	return body
}
