// Command ailab is the AI Trial Lab (ATL) launcher and supervisor for macOS
// and Linux, and the supervisor inside the lab's WSL distro on Windows.
//
// Double-clicking runs "start": it opens the management page, starting the
// supervisor first if needed. A second launch never starts duplicate
// services; it asks the running supervisor for a fresh sign-in link.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/atl"
	"github.com/alexchwong/ai-trial-lab/internal/config"
	"github.com/alexchwong/ai-trial-lab/internal/hostact"
	"github.com/alexchwong/ai-trial-lab/internal/redact"
)

func main() {
	cmd := "start"
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-psn_") { // macOS passes -psn_ when opened from Finder
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "start":
		err = start()
	case "supervise":
		err = supervise(os.Stderr)
	case "supervise-detached":
		err = superviseDetached()
	case "running-identity":
		var id string
		id, err = controlGet("/identity")
		if err == nil {
			fmt.Println(id)
		}
	case "url":
		var u string
		u, err = matchingControlURL()
		if err == nil {
			fmt.Println(u)
		}
	case "windows-launch":
		var launch string
		launch, err = controlGet("/windows-launch")
		if err == nil {
			fmt.Println(launch)
		}
	case "install-desktop-entry":
		err = installDesktopEntry()
	case "preflight":
		err = preflight()
	case "lifecycle-migration":
		err = lifecycleMigration(os.Args[2:])
	case "version":
		fmt.Println(atl.Version, runtime.GOOS+"/"+runtime.GOARCH, atl.SourceSHA)
	default:
		err = fmt.Errorf("unknown command %q (start, supervise, url, version, preflight, install-desktop-entry)", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "AI Trial Lab:", err)
		if cmd == "start" {
			notify(err.Error())
		}
		os.Exit(1)
	}
}

func lifecycleMigration(args []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if len(args) == 1 && args[0] == "preview" {
		report, err := atl.MigrationApproval(ctx, "")
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(report)
	}
	if len(args) == 2 && args[0] == "approve" && strings.TrimSpace(args[1]) != "" {
		_, err := atl.MigrationApproval(ctx, args[1])
		if err == nil {
			fmt.Println("Lifecycle migration approval recorded. Start AI Trial Lab with this same package to apply it.")
		}
		return err
	}
	return errors.New("use lifecycle-migration preview or lifecycle-migration approve with the reviewed challenge")
}

func controlClient() (*http.Client, error) {
	p, err := config.Resolve()
	if err != nil {
		return nil, err
	}
	sock, err := p.SocketPath("control.sock")
	if err != nil {
		return nil, err
	}
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}}}, nil
}

var errClosing = errors.New(atl.ClosingMessage)

func controlURL() (string, error) { return controlGet("/url") }

func controlGet(path string) (string, error) {
	c, err := controlClient()
	if err != nil {
		return "", err
	}
	resp, err := c.Get("http://control" + path)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return "", errClosing
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("supervisor control returned HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return strings.TrimSpace(string(b)), err
}

// runningMatches compares the exact identity reported on the lifetime
// control socket. A native package cannot reconnect to an older build.
func runningMatches(expected string) (bool, string) {
	id, err := controlGet("/identity")
	if err != nil {
		return false, ""
	}
	return id == expected, id
}

func matchingControlURL() (string, error) {
	if strings.HasPrefix(atl.PackageTarget, "linux-") || strings.HasPrefix(atl.PackageTarget, "windows-") {
		build, err := atl.LocalBuildIdentity()
		if err != nil {
			return "", err
		}
		if ok, other := runningMatches(atl.ControlIdentity(build.ManifestDigest)); !ok {
			return "", fmt.Errorf("another_build_started: supervisor identity differs (%s)", other)
		}
	}
	return controlURL()
}

func start() error {
	build, err := atl.LocalBuildIdentity()
	if err != nil {
		return err
	}
	expected := atl.ControlIdentity(build.ManifestDigest)
	if _, err := controlGet("/health"); err == nil {
		if ok, other := runningMatches(expected); !ok {
			return fmt.Errorf("another_build_started: a different AI Trial Lab build is already running (%s). Open that lab and choose Quit before starting this one", other)
		}
		u, err := controlURL()
		if err != nil {
			return err
		}
		return hostact.New().OpenURL(u)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	p, err := config.Resolve()
	if err != nil {
		return err
	}
	if err := p.Ensure(); err != nil {
		return err
	}
	cmd := exec.Command(exe, "supervise-detached")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = cmd.Process.Release()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if ok, other := runningMatches(expected); ok {
			if u, err := controlURL(); err == nil {
				return hostact.New().OpenURL(u)
			} else if errors.Is(err, errClosing) {
				return err
			}
		} else if other != "" {
			return fmt.Errorf("another_build_started: supervisor identity differs (%s)", other)
		}
		time.Sleep(300 * time.Millisecond)
	}
	return errors.New("the supervisor did not start; see " + filepath.Join(p.Logs, supervisorLogName))
}

func superviseDetached() error {
	p, err := config.Resolve()
	if err != nil {
		return err
	}
	log, err := openSupervisorLog(p.Logs, redact.Redactor{Paths: map[string]string{p.Config: "<config>", p.Data: "<data>"}})
	if err != nil {
		return err
	}
	defer log.Close()
	if err := supervise(log); err != nil {
		fmt.Fprintln(log, "AI Trial Lab:", err)
		return err
	}
	return nil
}

func supervise(diagnostics io.Writer) (err error) {
	l, err := atl.New(atl.Options{Diagnostics: diagnostics})
	if errors.Is(err, atl.ErrAlreadyRunning) {
		return err
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, l.Close()) }()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ln, err := l.Listen()
	if err != nil {
		return err
	}
	for _, n := range l.Startup(ctx) {
		fmt.Fprintln(diagnostics, "startup:", n)
	}
	fmt.Fprintf(diagnostics, "AI Trial Lab %s supervising at %s\n", atl.Version, l.Origin())
	return l.Serve(ctx, ln)
}

// installDesktopEntry writes a per-user Linux launcher entry. GNOME Files
// will not run a bare binary on double-click, so the release folder ships
// "Start AI Lab.desktop" and this command adds it to the app menu too.
func installDesktopEntry() error {
	if runtime.GOOS != "linux" {
		return errors.New("desktop entries are for Linux")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".local", "share", "applications")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if strings.ContainsAny(exe, "\n\r") {
		return errors.New("the executable path contains a line break and cannot be written to a desktop entry")
	}
	return os.WriteFile(filepath.Join(dir, "ai-trial-lab-0.1.desktop"), []byte(desktopEntry(exe)), 0o755)
}

// desktopEntry is the app-menu entry running exe with the argument start.
// The program is sh with a fixed script and exe is passed as a quoted data
// argument: desktop environments (GLib) check the program before expanding
// %%, so an executable path containing % would otherwise be rejected.
func desktopEntry(exe string) string {
	return "[Desktop Entry]\nType=Application\nName=AI Trial Lab\nComment=Try AI applications safely\nExec=sh -c " +
		desktopExecArg(`exec "$1" start`) + " atl-launch " + desktopExecArg(exe) + "\nTerminal=false\nCategories=Utility;\n"
}

// desktopExecArg quotes one Exec argument by the Desktop Entry
// Specification (not shell or Go quoting): inside double quotes, ", `, $ and
// \ are backslash-escaped; the string-value escape rule then doubles every
// backslash (readers apply it first); a literal % is written %%.
func desktopExecArg(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "`", "\\`", `$`, `\$`)
	s = r.Replace(s)
	s = strings.NewReplacer(`\`, `\\`, `%`, `%%`).Replace(s)
	return `"` + s + `"`
}

func notify(msg string) {
	switch runtime.GOOS {
	case "darwin":
		_ = exec.Command("/usr/bin/osascript", "-e", "display dialog "+appleQuote("AI Trial Lab: "+msg)+" buttons {\"OK\"} with icon caution").Run()
	case "linux":
		if config.IsWSL() {
			return // the Windows launcher shows errors
		}
		_ = exec.Command("notify-send", "AI Trial Lab", msg).Run()
	}
}

func appleQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}
