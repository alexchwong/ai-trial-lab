//go:build windows

// Command ailab-win is the Windows launcher ("Start AI Lab.exe"). It stays
// on Windows: it checks prerequisites, prepares the dedicated "ailab" WSL
// distro with a checkpointed, resumable bootstrap, keeps a WSL session open
// for the supervisor's lifetime, tests Windows→WSL loopback, and opens the
// management page. It never runs elevated except for the one prerequisite
// action that needs it (installing WSL), and only after the user agrees.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/alexchwong/ai-trial-lab/internal/release"
	"github.com/alexchwong/ai-trial-lab/internal/wsldocker"
)

//go:embed bootstrap.sh
var bootstrapScript []byte

// Version and SourceSHA are set at build time.
var (
	Version           = "1.0.0-dev"
	SourceSHA         = "unknown"
	SafetyDisposition = "safety_test_only"
	BuildKind         = "dev"
)

const distro = "ailab"

// labDistro is where the supervisor runs: the dedicated distro, or an
// existing distro whose working engine the user chose to reuse.
var labDistro = distro

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")
	ntdll    = syscall.NewLazyDLL("ntdll.dll")

	pMessageBox    = user32.NewProc("MessageBoxW")
	pCreateMutex   = kernel32.NewProc("CreateMutexW")
	pGetDiskFree   = kernel32.NewProc("GetDiskFreeSpaceExW")
	pShellExecute  = shell32.NewProc("ShellExecuteW")
	pRtlGetVersion = ntdll.NewProc("RtlGetVersion")
)

const (
	mbOK           = 0x0
	mbYesNo        = 0x4
	mbIconInfo     = 0x40
	mbIconWarn     = 0x30
	mbIconError    = 0x10
	idYes          = 6
	createNoWindow = 0x08000000
)

var (
	appDir  string
	logFile *launcherLog
)

func main() {
	opt, err := parseSetup(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	var report *setupReport
	if opt.unattended {
		report, err = newSetupReport(opt.resultFile)
		if err != nil {
			os.Exit(reportSetupFailure(nil, err))
		}
	}
	if err := runLauncher(opt, report); err != nil {
		if opt.unattended {
			os.Exit(reportSetupFailure(report, err))
		}
		msg(err.Error(), mbIconError)
		os.Exit(1)
	}
}

func runLauncher(opt setupOptions, report *setupReport) error {
	local := os.Getenv("LOCALAPPDATA")
	if !filepath.IsAbs(local) {
		return errors.New("AI Trial Lab could not locate the Windows application data directory")
	}
	appDir = filepath.Join(local, "AILab")
	exe, err := os.Executable()
	if err == nil {
		packageBuild, err = release.VerifyWindows(exe, release.Identity{Version: Version, Commit: SourceSHA,
			Target: "windows-" + runtime.GOARCH, Disposition: SafetyDisposition, Kind: BuildKind})
	}
	if err != nil {
		return fmt.Errorf("package_integrity_failed: %w. Extract the complete ATL package into a new folder", err)
	}
	if report != nil {
		report.result.Commit = packageBuild.Commit
		report.result.Manifest = packageBuild.ManifestDigest
		report.result.Stage = "selection"
	}
	if opt.unattended && !opt.prepare && packageBuild.Disposition != "safety_rollout_candidate" {
		return errors.New("metadata_unsupported: this package cannot establish a current-schema installation")
	}

	// The mutex still covers the full supervised lifetime of a started child.
	name, _ := syscall.UTF16PtrFromString("Local\\AILabLauncher")
	h, _, err := pCreateMutex.Call(0, 0, uintptr(unsafe.Pointer(name)))
	if h == 0 {
		return errors.New("AI Trial Lab could not check whether it is already running")
	}
	defer syscall.CloseHandle(syscall.Handle(h))
	if errors.Is(err, syscall.ERROR_ALREADY_EXISTS) {
		st, err := loadState()
		if err != nil {
			return err
		}
		if err := validateSelection(st, opt); err != nil {
			return err
		}
		selectDistro(&st)
		if opt.unattended {
			return reconnectUnattended(&st, opt, report)
		}
		reopenRunning()
		return nil
	}
	if err := os.MkdirAll(appDir, 0o700); err != nil {
		return err
	}
	logFile, err = openLauncherLog(appDir)
	if err != nil {
		return err
	}
	defer logFile.Close()
	logf("launcher %s starting", Version)
	err = run(opt, report)
	if err != nil {
		logf("error: %v", err)
	}
	return err
}

const closingMessage = "AI Trial Lab is closing. Please wait a moment, then open it again."

func reopenRunning() {
	id, err := wslOut(labDistro, "", generationExecutable(), "running-identity")
	if err == nil && strings.TrimSpace(id) != packageIdentity() {
		msg("A different AI Trial Lab build is already running. Open the older lab and choose Quit AI Trial Lab before starting this one.", mbIconInfo)
		return
	}
	launch, urlErr := readWindowsLaunch()
	if urlErr != nil && strings.Contains(urlErr.Error(), closingMessage) {
		msg(closingMessage, mbIconInfo)
		return
	}
	if urlErr == nil {
		if err != nil {
			msg("An older AI Trial Lab build is already running. Close it before starting this one.", mbIconInfo)
			return
		}
		u, err := verifiedSignIn(launch, packageIdentity())
		if err != nil {
			msg(err.Error(), mbIconError)
			return
		}
		_ = verifySharedWeb(launch, packageIdentity())
		openURL(u)
		return
	}
	msg("AI Trial Lab is still starting. Please wait a moment and try again.", mbIconInfo)
}

func validateSelection(st state, opt setupOptions) error {
	if opt.unattended && st.Engine != "" && opt.selection() != "" && opt.selection() != st.Engine {
		return errors.New("installation_selection_conflict: explicitly requested route differs from saved setup")
	}
	if opt.unattended && st.Engine == "" && opt.selection() == "" {
		return errors.New("installation_selection_required: select a dedicated or existing WSL environment")
	}
	return nil
}

func selectDistro(st *state) {
	labDistro = distro
	if st.EngineDistro != "" {
		labDistro = st.EngineDistro
	}
}

func setSetupRoute(report *setupReport, st *state) {
	if report == nil {
		return
	}
	report.result.Route = st.Engine
	if st.EngineDistro != "" {
		report.result.Route = "existing"
	}
	report.result.Distro = labDistro
}

func reconnectUnattended(st *state, opt setupOptions, report *setupReport) error {
	if opt.prepare {
		return errors.New("update_blocked_running: another launcher owns the installation")
	}
	setSetupRoute(report, st)
	launch, _, err := observedLaunch()
	if err != nil {
		return fmt.Errorf("update_blocked_running: %w", err)
	}
	if packageBuild.Disposition != "safety_rollout_candidate" || launch.Admission != "established" {
		if launch.Admission == "retired_lab" {
			return errors.New("retired_lab: use the management page to inspect this retired lab")
		}
		return errors.New("lab_engine_conflict: the running supervisor has no verified current claim")
	}
	report.result.Stage = "authenticated_readiness"
	report.result.SupervisorIdentity = launch.Identity
	report.result.Disposition = "reconnected"
	return report.publish("ready", "ready")
}

func run(opt setupOptions, report *setupReport) error {
	st, err := loadState()
	if errors.Is(err, errBootstrapCorrupt) && !opt.unattended {
		st, err = recoverBootstrap()
	}
	if err != nil {
		return err
	}
	if err := validateSelection(st, opt); err != nil {
		return err
	}
	if err := preflight(&st, opt.unattended); err != nil {
		return err
	}
	if st.Engine == "" {
		choice := opt.selection()
		if choice == "" {
			distros, err := listDistros()
			if err != nil {
				return err
			}
			choice = chooseEngine(distros)
		}
		if choice == "" {
			return errors.New("setup cancelled")
		}
		if err := checkNewSelection(choice); err != nil {
			return err
		}
		st.Engine = choice
		st.EngineDistro = strings.TrimPrefix(choice, "existing:")
		if st.EngineDistro == choice {
			st.EngineDistro = ""
		}
		st.SetupPending = packageBuild.Disposition == "safety_rollout_candidate"
		if err := saveState(&st); err != nil {
			return err
		}
	}
	selectDistro(&st)
	setSetupRoute(report, &st)
	if report != nil {
		report.result.Stage = "prepare_environment"
	}
	if err := ensureDistro(&st); err != nil {
		return err
	}
	if err := bindSetupEnvironment(&st, report, opt.prepare); err != nil {
		return err
	}
	if opt.prepare {
		return report.publish("prepared", "prepared")
	}
	if report != nil {
		report.result.Stage = "activate_generation"
	}
	if running, err := wslOut(labDistro, "", generationExecutable(), "running-identity"); err == nil {
		if strings.TrimSpace(running) != packageIdentity() {
			return errors.New("another_build_started: Quit the running AI Trial Lab build before activating this package")
		}
		launch, u, err := observedLaunch()
		if err != nil {
			return err
		}
		g, err := observeGeneration(&st)
		if err != nil {
			return err
		}
		return completeLaunch(&st, g, launch, u, "reconnected", report, openURL)
	}
	g, err := activateGeneration(&st)
	if err != nil {
		return err
	}
	if report != nil {
		report.result.Stage = "start_supervisor"
	}
	return launchAndObserve(&st, g, report, openURL)
}

func observedLaunch() (release.WindowsLaunch, string, error) {
	launch, err := readWindowsLaunch()
	if err != nil {
		return launch, "", err
	}
	u, err := verifiedSignIn(launch, packageIdentity())
	return launch, u, err
}

func completeLaunch(st *state, g generation, launch release.WindowsLaunch, u, disposition string, report *setupReport, openBrowser func(string)) error {
	_ = verifySharedWeb(launch, packageIdentity())
	if report == nil && packageBuild.Disposition == "safety_rollout_candidate" && launch.Admission != "established" {
		// Existing management recovery remains reachable. No installation
		// readiness is recorded for restricted management.
		openBrowser(u)
		return nil
	}
	if err := report.ready(st, g, launch, disposition); err != nil {
		return err
	}
	if report == nil {
		openBrowser(u)
	}
	return nil
}

func launchGeneration(st *state, g generation, openBrowser func(string)) error {
	return launchAndObserve(st, g, nil, openBrowser)
}

func supervisorArgs(st *state, env ...string) []string {
	args := []string{"-d", labDistro, "--cd", "~", "--exec", "/usr/bin/env"}
	args = append(args, env...)
	if st.EngineDistro != "" {
		args = append(args, wsldocker.ExistingEnv+"=1")
	}
	return append(args, generationExecutable(), "supervise")
}

func launchAndObserve(st *state, g generation, report *setupReport, openBrowser func(string)) error {
	// Distinguish the child started here from a same-generation lock winner.
	startID := rand.Text()
	sup := exec.Command("wsl.exe", supervisorArgs(st, "AILAB_WINDOWS_START_ID="+startID)...)
	sup.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	sup.Stdout = logFile
	var diagnostic startupDiagnostic
	sup.Stderr = io.MultiWriter(logFile, &diagnostic)
	if err := sup.Start(); err != nil {
		return fmt.Errorf("could not start the lab supervisor: %w", err)
	}
	finished := make(chan error, 1)
	go func() { finished <- sup.Wait() }()
	deadline := time.Now().Add(60 * time.Second)
	var startErr error
	for time.Now().Before(deadline) {
		if launch, err := readWindowsLaunch(); err == nil {
			u, err := verifiedSignIn(launch, packageIdentity())
			if err != nil {
				return err
			}
			disposition := "reconnected"
			if launch.StartID == startID {
				disposition = "started"
			}
			if err := completeLaunch(st, g, launch, u, disposition, report, openBrowser); err != nil {
				return err
			}
			if disposition == "reconnected" {
				return finishReadyLaunch(finished)
			}
			if report != nil && finished != nil {
				return waitWithSharedWeb(finished)
			}
			return finishReadyLaunch(finished)
		}
		if running, err := wslOut(labDistro, "", generationExecutable(), "running-identity"); err == nil && strings.TrimSpace(running) != packageIdentity() {
			return errors.New("another_build_started: a different supervisor won the launch window")
		}
		select {
		case err := <-finished:
			startErr = diagnostic.failure(err)
			finished = nil
		case <-time.After(500 * time.Millisecond):
		}
		if finished == nil {
			// Another process can hold the lifetime lock before its control
			// socket is ready. Keep checking its identity while it owns the lock.
			lock := g.MetadataRoot + "/run/supervisor.lock"
			if _, err := wslOut(labDistro, "", "/usr/bin/flock", "-n", lock, "/usr/bin/true"); err == nil {
				return startErr
			}
		}
	}
	return errors.New("the lab supervisor did not respond; review launcher.log and reopen this same package")
}

// Readiness can belong to a same-generation supervisor which won the lock.
// Keep our WSL session open while it runs and record late child failures in
// diagnostics. Once we connected, the child exit does not decide startup.
func finishReadyLaunch(finished <-chan error) error {
	if finished != nil {
		if err := waitWithSharedWeb(finished); err != nil {
			logf("WSL supervisor child exited after readiness observation: %v", err)
		}
	}
	return nil
}

func waitWithSharedWeb(finished <-chan error) error {
	return waitForSupervisor(finished, 5*time.Second, func(ctx context.Context) {
		if launch, err := readWindowsLaunchContext(ctx); err == nil {
			_ = verifySharedWebContext(ctx, launch, packageIdentity())
		}
	})
}

func preflight(st *state, unattended bool) error {
	return preflightWithWSL(st, unattended, func() bool {
		_, err := exec.LookPath("wsl.exe")
		return err == nil && wslReady()
	})
}

func preflightWithWSL(st *state, unattended bool, available func() bool) error {
	if b := windowsBuild(); b != 0 && b < 22000 {
		return fmt.Errorf("prerequisite_required: Windows build 22000 or newer is required (this is build %d)", b)
	}
	if free := diskFreeGB(os.Getenv("LOCALAPPDATA")); free > 0 && free < 10 {
		if unattended {
			return errors.New("prerequisite_required: at least 10 GB of free disk space is required for unattended setup")
		}
		if !ask(fmt.Sprintf("Only %d GB is free on this drive. The lab needs about 10 GB for its first setup. Continue anyway?", free)) {
			return errors.New("setup cancelled: not enough free space")
		}
	}
	if !available() {
		if unattended {
			return errors.New("prerequisite_required: enable WSL2 and complete any pending restart before retrying")
		}
		if st.Stage == "wsl_install_requested" {
			return errors.New("WSL was installed but Windows has not restarted yet. Restart Windows, then double-click Start AI Lab again; setup will continue where it stopped")
		}
		if !virtualizationOK() {
			return errors.New("hardware virtualisation is turned off. It must be enabled in the computer's firmware settings (often called VT-x, AMD-V or SVM). If this is a managed computer, ask IT; the lab will not work around policy")
		}
		if !ask("The lab needs Windows Subsystem for Linux (WSL). Install it now? Windows will ask for administrator permission once, and a restart will be needed.") {
			return errors.New("setup cancelled: WSL is required")
		}
		st.Stage = "wsl_install_requested"
		if err := saveState(st); err != nil {
			return err
		}
		if err := shellRunAs("wsl.exe", "--install --no-distribution"); err != nil {
			return fmt.Errorf("WSL could not be installed (%v). If your organisation blocks it, ask IT; the lab will not work around policy", err)
		}
		msg("WSL is being installed. When it finishes, restart Windows and double-click Start AI Lab again.", mbIconInfo)
		os.Exit(0)
	}
	return nil
}

// ensureDistro selects an engine without installing a second one.
func ensureDistro(st *state) error {
	distros, err := listDistros()
	if err != nil {
		return err
	}
	if st.EngineDistro != "" {
		// Reusing the user's distro: do not rewrite its configuration or users.
		if !contains(distros, st.EngineDistro) {
			return fmt.Errorf("engine_unavailable: The previously selected Linux environment %q is missing. Restore it or use the lab engine recovery process", st.EngineDistro)
		}
		if err := verifyExistingDockerUser(st.EngineDistro, ""); err != nil {
			return fmt.Errorf("engine_unavailable: %w", err)
		}
		return nil
	}
	if !contains(distros, distro) {
		if st.DistroCreation || len(st.Notes) != 0 || st.Stage == "ready" {
			return errors.New("distro_ownership_unverified: The recorded WSL environment is missing. Review its installation before retrying.")
		}
		st.DistroCreation = true
		if err := saveState(st); err != nil {
			return err
		}
		logf("creating distro %s (engine choice %s)", distro, st.Engine)
		if _, err := runOut("wsl.exe", "--install", "Ubuntu-24.04", "--name", distro, "--no-launch"); err != nil {
			return fmt.Errorf("could not create the lab's Linux environment: %w. WSL 2.4.4 or later is required; run Windows Update", err)
		}
		if _, err := wslScript("record-installation", st.InstallationID); err != nil {
			return fmt.Errorf("distro_ownership_unverified: Could not record the new environment: %w", err)
		}
	}
	if !st.DistroCreation || !validInstallationID(st.InstallationID) {
		return errors.New("distro_ownership_unverified: Select the distro as an existing working environment before using it.")
	}
	if _, err := wslScript("check-installation", st.InstallationID); err != nil {
		return fmt.Errorf("distro_ownership_unverified: The WSL installation marker could not be verified: %w", err)
	}
	if err := ensureDedicatedUser(st, dedicatedUserReady, func() error {
		logf("bootstrap stage user")
		_, err := wslScript("user", st.InstallationID)
		return err
	}, func() error {
		_, err := runOut("wsl.exe", "--terminate", distro) // Apply wsl.conf.
		return err
	}); err != nil {
		return err
	}
	if st.Engine == "dedicated" || st.Engine == "" {
		logf("bootstrap stage engine")
		if _, err := wslScript("engine", st.InstallationID); err != nil {
			return fmt.Errorf("setup step %q failed: %w", "engine", err)
		}
		if !hasNote(st, "done:engine") {
			st.Notes = append(st.Notes, "done:engine")
			if err := saveState(st); err != nil {
				return err
			}
		}
	}
	if st.Engine == "docker-desktop" {
		if err := verifyDockerUser(distro, ""); err != nil {
			return errors.New("Docker Desktop is selected but is not connected to the lab. In Docker Desktop, open Settings → Resources → WSL integration, turn on \"ailab\", then double-click Start AI Lab again")
		}
	}
	if st.Engine == "dedicated" {
		return verifyDockerUser(distro, "")
	}
	return nil
}

func dedicatedUserReady() bool {
	user, err := wslOut(distro, "", "/usr/bin/id", "-un")
	if err != nil || strings.TrimSpace(user) != "ailab" {
		return false
	}
	init, err := wslOut(distro, "", "/usr/bin/cat", "/proc/1/comm")
	return err == nil && strings.TrimSpace(init) == "systemd"
}

// The caller has already verified both dedicated-distro ownership records.
func ensureDedicatedUser(st *state, ready func() bool, configure, restart func() error) error {
	const checkpoint = "done:user"
	if (st.Stage == checkpoint || hasNote(st, checkpoint)) && ready() {
		return nil
	}
	if err := configure(); err != nil {
		return fmt.Errorf("setup step user failed: %w", err)
	}
	if err := restart(); err != nil {
		return err
	}
	if !ready() {
		return errors.New("The dedicated WSL environment did not start as the recorded supervisor user with systemd.")
	}
	if !hasNote(st, checkpoint) {
		st.Notes = append(st.Notes, checkpoint)
	}
	return saveState(st)
}

func checkNewSelection(choice string) error {
	distros, err := listDistros()
	if err != nil {
		return err
	}
	if name, existing := strings.CutPrefix(choice, "existing:"); existing {
		if !contains(distros, name) {
			return errors.New("engine_unavailable: the selected working WSL distribution is missing")
		}
		if err := verifyExistingDockerUser(name, ""); err != nil {
			return fmt.Errorf("engine_unavailable: %w", err)
		}
	} else if contains(distros, distro) {
		return errors.New("distro_ownership_unverified: An existing ailab distribution is unowned. Reopen setup and explicitly choose it as a working environment")
	}
	return nil
}

func chooseEngine(distros []string) string {
	return chooseEnvironment(distros, ask, dockerDesktopRunning, verifyExistingDockerUser)
}

func chooseEnvironment(distros []string, confirm func(string) bool, desktopRunning func() bool, verify func(string, string) error) string {
	if confirm("Create a dedicated ATL environment — recommended?\n\nATL will create its own WSL distribution and install Docker there. Existing distributions stay separate. Setup writes ATL program files, initializes fresh lab metadata and records a claim on the selected engine. Choose No to see existing environments.") {
		return "dedicated"
	}
	var options []string
	if contains(distros, "docker-desktop") && desktopRunning() {
		options = append(options, "docker-desktop")
	}
	for _, d := range distros {
		if d == "docker-desktop" || d == "docker-desktop-data" {
			continue
		}
		if verify(d, "") == nil {
			options = append(options, "existing:"+d)
		}
	}
	for _, o := range options {
		switch {
		case o == "docker-desktop":
			if confirm("Docker Desktop is already installed. Use its engine for the lab? ATL will install its program files and initialize metadata and a fresh claim only if the selected engine is unclaimed.") {
				return o
			}
		default:
			d := strings.TrimPrefix(o, "existing:")
			if confirm(fmt.Sprintf("A working Docker engine was found in your \"%s\" Linux environment. Use it for ATL? ATL will install scoped program files and, on an unclaimed engine, initialize lab metadata and record a fresh claim. The lab will keep its private configuration inside the selected environment.", d)) {
				return o
			}
		}
	}
	return ""
}

func readWindowsLaunch() (release.WindowsLaunch, error) {
	return readWindowsLaunchContext(context.Background())
}

func readWindowsLaunchContext(ctx context.Context) (release.WindowsLaunch, error) {
	var launch release.WindowsLaunch
	probe, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	raw, err := wslOutContext(probe, labDistro, "", generationExecutable(), "windows-launch")
	if err != nil {
		return launch, err
	}
	if err := json.Unmarshal([]byte(raw), &launch); err != nil {
		return launch, errors.New("the supervisor returned invalid launch data")
	}
	return launch, nil
}

// ---- helpers ----

func wslScript(stage, arg string) (string, error) {
	args := []string{"-d", labDistro, "-u", "root", "--cd", "~", "--exec", "/bin/bash", "-s", "--", stage}
	if arg != "" {
		args = append(args, arg)
	}
	cmd := exec.Command("wsl.exe", args...)
	cmd.Stdin = bytes.NewReader(bytes.ReplaceAll(bootstrapScript, []byte("\r\n"), []byte("\n")))
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	logf("stage %s output: %s", stage, out.String())
	if err != nil {
		return out.String(), fmt.Errorf("%v: %s", err, lastLine(out.String()))
	}
	return out.String(), nil
}

func wslOut(d, user string, args ...string) (string, error) {
	return wslOutContext(context.Background(), d, user, args...)
}

func wslOutContext(ctx context.Context, d, user string, args ...string) (string, error) {
	a := []string{"-d", d}
	if user != "" {
		a = append(a, "-u", user)
	}
	a = append(a, "--cd", "~", "--exec")
	return runOutContext(ctx, "wsl.exe", append(a, args...)...)
}

func runOut(name string, args ...string) (string, error) {
	return runOutContext(context.Background(), name, args...)
}

func runOutContext(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if ctx.Done() != nil {
		cmd.WaitDelay = time.Second
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	s := decodeMaybeUTF16(out.Bytes())
	if err != nil {
		return s, fmt.Errorf("%s %s: %v %s", name, strings.Join(args, " "), err, decodeMaybeUTF16(errb.Bytes()))
	}
	return s, nil
}

func wslReady() bool {
	_, err := runOut("wsl.exe", "--status")
	return err == nil
}

func wslDockerOut(d, user string, existing bool, args ...string) (string, error) {
	binary := "docker"
	if existing {
		binary, args = wsldocker.Command(binary, args)
	}
	return wslOut(d, user, append([]string{binary}, args...)...)
}

func verifyExistingDockerUser(d, user string) error {
	return verifyDockerRoute(d, user, true)
}

func verifyDockerUser(d, user string) error {
	return verifyDockerRoute(d, user, false)
}

func verifyDockerRoute(d, user string, existing bool) error {
	if user == "" {
		raw, err := wslOut(d, "", "/usr/bin/id", "-u")
		uid, parseErr := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil || parseErr != nil || uid <= 0 {
			return errors.New("configure a non-root default supervisor user in the selected WSL environment")
		}
		kernel, err := wslOut(d, "", "/usr/bin/uname", "-r")
		if err != nil || !strings.Contains(strings.ToLower(kernel), "wsl2") {
			return errors.New("the selected Linux environment must be running on WSL2")
		}
		endpoint, err := wslOut(d, "", "/usr/bin/sh", "-c", `printf '%s' "${DOCKER_HOST-}"`)
		endpoint = strings.TrimSpace(endpoint)
		if err != nil || (endpoint != "" && !strings.HasPrefix(endpoint, "unix://")) {
			return errors.New("the selected WSL environment must use a local Docker socket")
		}
		host, err := wslDockerOut(d, "", existing, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
		if err != nil {
			return fmt.Errorf("select a working local Docker context in the selected WSL environment: %w", err)
		}
		if !strings.HasPrefix(strings.TrimSpace(host), "unix://") {
			return errors.New("select a local Docker context in the selected WSL environment")
		}
	}
	for _, args := range [][]string{{"info", "--format", "{{.ID}}"}, {"compose", "version", "--short"}} {
		out, err := wslDockerOut(d, user, existing, args...)
		if err != nil {
			return fmt.Errorf("Docker and Compose must be available to the supervisor user in %q: %w", d, err)
		}
		if strings.TrimSpace(out) == "" {
			return fmt.Errorf("Docker and Compose must be available to the supervisor user in %q", d)
		}
	}
	return nil
}

func listDistros() ([]string, error) {
	out, err := runOut("wsl.exe", "--list", "--quiet")
	if err != nil {
		return nil, err
	}
	var ds []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(strings.Trim(l, "\x00\r")); l != "" {
			ds = append(ds, l)
		}
	}
	return ds, nil
}

func dockerDesktopRunning() bool {
	_, err := runOut("docker.exe", "info", "--format", "{{.ServerVersion}}")
	return err == nil
}

func virtualizationOK() bool {
	out, err := runOut("powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
		"$c=Get-CimInstance Win32_ComputerSystem; $p=Get-CimInstance Win32_Processor | Select-Object -First 1; if ($c.HypervisorPresent -or $p.VirtualizationFirmwareEnabled) {'yes'} else {'no'}")
	return err != nil || strings.Contains(out, "yes") // unknown → let WSL report it
}

// decodeMaybeUTF16 handles wsl.exe's UTF-16LE output.
func decodeMaybeUTF16(b []byte) string {
	if len(b) >= 2 && len(b)%2 == 0 && (b[1] == 0 || (b[0] == 0xFF && b[1] == 0xFE)) {
		u := make([]uint16, 0, len(b)/2)
		for i := 0; i+1 < len(b); i += 2 {
			u = append(u, uint16(b[i])|uint16(b[i+1])<<8)
		}
		if len(u) > 0 && u[0] == 0xFEFF {
			u = u[1:]
		}
		return string(utf16.Decode(u))
	}
	return string(b)
}

func windowsBuild() uint32 {
	type osvi struct {
		size, major, minor, build, platform uint32
		csd                                 [128]uint16
	}
	v := osvi{}
	v.size = uint32(unsafe.Sizeof(v))
	if r, _, _ := pRtlGetVersion.Call(uintptr(unsafe.Pointer(&v))); r != 0 {
		return 0
	}
	return v.build
}

func diskFreeGB(path string) uint64 {
	p, _ := syscall.UTF16PtrFromString(path)
	var free uint64
	if r, _, _ := pGetDiskFree.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&free)), 0, 0); r == 0 {
		return 0
	}
	return free >> 30
}

func shellRunAs(file, params string) error {
	verb, _ := syscall.UTF16PtrFromString("runas")
	f, _ := syscall.UTF16PtrFromString(file)
	p, _ := syscall.UTF16PtrFromString(params)
	r, _, _ := pShellExecute.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(f)), uintptr(unsafe.Pointer(p)), 0, 1)
	if r <= 32 {
		return fmt.Errorf("elevation was cancelled or failed (code %d)", r)
	}
	return nil
}

func openURL(u string) {
	if !strings.HasPrefix(u, "http://") {
		return
	}
	verb, _ := syscall.UTF16PtrFromString("open")
	f, _ := syscall.UTF16PtrFromString(u)
	pShellExecute.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(f)), 0, 0, 1)
}

func msg(text string, icon uintptr) {
	t, _ := syscall.UTF16PtrFromString(text)
	c, _ := syscall.UTF16PtrFromString("AI Trial Lab")
	pMessageBox.Call(0, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(c)), mbOK|icon)
}

func ask(text string) bool {
	t, _ := syscall.UTF16PtrFromString(text)
	c, _ := syscall.UTF16PtrFromString("AI Trial Lab")
	r, _, _ := pMessageBox.Call(0, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(c)), mbYesNo|mbIconWarn)
	return r == idYes
}

func hasNote(s *state, n string) bool { return contains(s.Notes, n) }

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		return s[i+1:]
	}
	return s
}

func logf(f string, a ...any) {
	if logFile != nil {
		fmt.Fprintf(logFile, time.Now().Format(time.RFC3339)+" "+f+"\n", a...)
	}
}
