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
	_ "embed"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/alexchwong/ai-trial-lab/internal/release"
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
	local := os.Getenv("LOCALAPPDATA")
	if !filepath.IsAbs(local) {
		msg("AI Trial Lab could not locate the Windows application data directory.", mbIconError)
		return
	}
	appDir = filepath.Join(local, "AILab")
	if err := os.MkdirAll(appDir, 0o700); err != nil {
		msg(err.Error(), mbIconError)
		return
	}
	exe, err := os.Executable()
	if err == nil {
		packageBuild, err = release.VerifyWindows(exe, release.Identity{Version: Version, Commit: SourceSHA,
			Target: "windows-" + runtime.GOARCH, Disposition: SafetyDisposition, Kind: BuildKind})
	}
	if err != nil {
		msg("package_integrity_failed: "+err.Error()+" Extract the complete ATL package into a new folder.", mbIconError)
		return
	}

	// Single instance: a second double-click only opens the page.
	name, _ := syscall.UTF16PtrFromString("Local\\AILabLauncher")
	h, _, err := pCreateMutex.Call(0, 0, uintptr(unsafe.Pointer(name)))
	if h == 0 {
		msg("AI Trial Lab could not check whether it is already running.", mbIconError)
		os.Exit(1)
	}
	defer syscall.CloseHandle(syscall.Handle(h))
	if errors.Is(err, syscall.ERROR_ALREADY_EXISTS) {
		st, err := loadState()
		if err != nil {
			msg(err.Error(), mbIconError)
			return
		}
		if st.EngineDistro != "" {
			labDistro = st.EngineDistro
		}
		reopenRunning()
		return
	}
	logFile, err = openLauncherLog(appDir)
	if err != nil {
		msg(err.Error(), mbIconError)
		return
	}
	defer logFile.Close()
	logf("launcher %s starting", Version)
	if err := run(); err != nil {
		logf("error: %v", err)
		msg(err.Error(), mbIconError)
		os.Exit(1)
	}
}

const closingMessage = "AI Trial Lab is closing. Please wait a moment, then open it again."

func reopenRunning() {
	id, err := wslOut(labDistro, "", generationExecutable(), "running-identity")
	if err == nil && strings.TrimSpace(id) != packageIdentity() {
		msg("A different AI Trial Lab build is already running. Open the older lab and choose Quit AI Trial Lab before starting this one.", mbIconInfo)
		return
	}
	u, urlErr := wslOut(labDistro, "", generationExecutable(), "url")
	if urlErr != nil && strings.Contains(urlErr.Error(), closingMessage) {
		msg(closingMessage, mbIconInfo)
		return
	}
	if urlErr == nil && strings.HasPrefix(strings.TrimSpace(u), "http://lab.localhost:") {
		if err != nil {
			msg("An older AI Trial Lab build is already running. Close it before starting this one.", mbIconInfo)
			return
		}
		openURL(strings.TrimSpace(u))
		return
	}
	msg("AI Trial Lab is still starting. Please wait a moment and try again.", mbIconInfo)
}

func run() error {
	st, err := loadState()
	if errors.Is(err, errBootstrapCorrupt) {
		st, err = recoverBootstrap()
	}
	if err != nil {
		return err
	}
	if err := preflight(&st); err != nil {
		return err
	}
	if err := ensureDistro(&st); err != nil {
		return err
	}
	if st.EngineDistro != "" {
		labDistro = st.EngineDistro
	}
	if running, err := wslOut(labDistro, "", generationExecutable(), "running-identity"); err == nil {
		if strings.TrimSpace(running) != packageIdentity() {
			return errors.New("another_build_started: Quit the running AI Trial Lab build before activating this package")
		}
		u, err := wslOut(labDistro, "", generationExecutable(), "url")
		if err != nil {
			return err
		}
		u = strings.TrimSpace(u)
		if err := loopbackTest(u); err != nil {
			return err
		}
		g, err := observeGeneration(&st)
		if err != nil {
			return err
		}
		if err := saveGenerationReady(&st, g); err != nil {
			return err
		}
		openURL(u)
		return nil
	}
	g, err := activateGeneration(&st)
	if err != nil {
		return err
	}
	return launchGeneration(&st, g)
}

func launchGeneration(st *state, g generation) error {
	// Keep the exact generation's WSL session open for the supervisor lifetime.
	sup := exec.Command("wsl.exe", "-d", labDistro, "--cd", "~", "--exec", generationExecutable(), "supervise")
	sup.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	sup.Stdout, sup.Stderr = logFile, logFile
	if err := sup.Start(); err != nil {
		return fmt.Errorf("could not start the lab supervisor: %w", err)
	}
	finished := make(chan error, 1)
	go func() { finished <- sup.Wait() }()
	deadline := time.Now().Add(60 * time.Second)
	var startErr error
	for time.Now().Before(deadline) {
		if u, err := wslOut(labDistro, "", generationExecutable(), "url"); err == nil {
			u = strings.TrimSpace(u)
			if err := loopbackTest(u); err != nil {
				return err
			}
			if err := saveGenerationReady(st, g); err != nil {
				return err
			}
			openURL(u)
			if finished != nil {
				return <-finished
			}
			return nil
		}
		if running, err := wslOut(labDistro, "", generationExecutable(), "running-identity"); err == nil && strings.TrimSpace(running) != packageIdentity() {
			return errors.New("another_build_started: a different supervisor won the launch window")
		}
		select {
		case err := <-finished:
			startErr = fmt.Errorf("the lab supervisor exited during startup: %v", err)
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

func preflight(st *state) error {
	if b := windowsBuild(); b != 0 && b < 22000 {
		return fmt.Errorf("Windows 11 is required (this is build %d)", b)
	}
	if free := diskFreeGB(os.Getenv("LOCALAPPDATA")); free > 0 && free < 10 {
		if !ask(fmt.Sprintf("Only %d GB is free on this drive. The lab needs about 10 GB for its first setup. Continue anyway?", free)) {
			return errors.New("setup cancelled: not enough free space")
		}
	}
	if _, err := exec.LookPath("wsl.exe"); err != nil || !wslReady() {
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
	if st.Engine == "" {
		st.Engine = chooseEngine(distros)
		if strings.HasPrefix(st.Engine, "existing:") {
			st.EngineDistro = strings.TrimPrefix(st.Engine, "existing:")
		}
		if err := saveState(st); err != nil {
			return err
		}
	}
	if st.EngineDistro != "" {
		// Reusing the user's distro: do not rewrite its configuration or users.
		if !contains(distros, st.EngineDistro) {
			return fmt.Errorf("the previously selected Linux environment %q is missing. Restore it or use the lab engine recovery process", st.EngineDistro)
		}
		return verifyDockerUser(st.EngineDistro, "")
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

func chooseEngine(distros []string) string {
	var options []string
	if contains(distros, "docker-desktop") && dockerDesktopRunning() {
		options = append(options, "docker-desktop")
	}
	for _, d := range distros {
		if d == "docker-desktop" || d == "docker-desktop-data" {
			continue
		}
		if verifyDockerUser(d, "") == nil {
			options = append(options, "existing:"+d)
		}
	}
	for _, o := range options {
		switch {
		case o == "docker-desktop":
			if ask("Docker Desktop is already installed. Use its engine for the lab (recommended, so your existing images are reused)? No second engine will be installed.") {
				return o
			}
		default:
			d := strings.TrimPrefix(o, "existing:")
			if ask(fmt.Sprintf("A working Docker engine was found in your \"%s\" Linux environment. Use it, so your existing images are reused and no second engine is installed?\n\nNote: the lab would then run inside that environment and keep its keys and private workspace alongside your other tools there. Choose No to create a separate lab environment instead.", d)) {
				return o
			}
		}
	}
	return "dedicated"
}

func loopbackTest(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Hostname() != "lab.localhost" || u.User != nil ||
		u.Port() == "" || u.Path != "/bootstrap" || u.Query().Get("t") == "" {
		return errors.New("the supervisor returned an invalid sign-in URL")
	}
	req, err := http.NewRequest("GET", "http://127.0.0.1:"+u.Port()+"/", nil)
	if err != nil {
		return err
	}
	req.Host = u.Host
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	if err := resp.Body.Close(); err != nil {
		return err
	}
	// The lab's management page challenges unauthenticated clients here.
	// Keep the single-use bootstrap URL available for the owner's browser.
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("Cache-Control") != "no-store" {
		return fmt.Errorf("the Windows loopback endpoint did not return the lab sign-in response (HTTP %d)", resp.StatusCode)
	}
	return nil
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
	a := []string{"-d", d}
	if user != "" {
		a = append(a, "-u", user)
	}
	a = append(a, "--cd", "~", "--exec")
	return runOut("wsl.exe", append(a, args...)...)
}

func runOut(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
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

func verifyDockerUser(d, user string) error {
	for _, args := range [][]string{{"docker", "info", "--format", "{{.ID}}"}, {"docker", "compose", "version", "--short"}} {
		if out, err := wslOut(d, user, args...); err != nil || strings.TrimSpace(out) == "" {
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
