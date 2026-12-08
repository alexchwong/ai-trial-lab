package atl

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestBrowserWrapperWaitsForFirefoxBeforeStoppingX(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("Bash is unavailable")
	}
	help, err := exec.Command(bash, "-c", "help wait").Output()
	if err != nil || !strings.Contains(string(help), "-n") {
		t.Skip("the host Bash does not support wait -n")
	}
	dir := t.TempDir()
	for name, body := range map[string]string{
		"xdpyinfo": "exit 0\n",
		"firefox": `
trap 'sleep 0.1; printf "firefox flushed\n" >> "$TRACE"; exit 0' TERM
touch "$HOME/firefox-ready"
for i in {1..50}; do sleep 0.1; done
`,
		"Xvfb": `
trap 'printf "x stopped\n" >> "$TRACE"; exit 0' TERM
touch "$HOME/x-ready"
for i in {1..50}; do sleep 0.1; done
`,
		"x11vnc": `
trap 'printf "vnc stopped\n" >> "$TRACE"; exit 0' TERM
touch "$HOME/vnc-ready"
for i in {1..50}; do sleep 0.1; done
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/bash\n"+body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	script := strings.NewReplacer(
		"/tmp/atl-runtime", filepath.Join(dir, "runtime"),
		"/tmp/atl-firefox.pid", filepath.Join(dir, "firefox.pid"),
	).Replace(seleniumBrowserCommand)
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bash, "-x", "-c", script)
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	trace := filepath.Join(dir, "trace")
	cmd.Env = append(os.Environ(), "HOME="+dir, "TRACE="+trace, "PATH="+dir+":"+os.Getenv("PATH"),
		"ATL_BROWSER_URL=about:blank")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { cancel() })
	for _, file := range []string{"firefox-ready", "x-ready", "vnc-ready"} {
		for {
			if _, err := os.Stat(filepath.Join(dir, file)); err == nil {
				break
			}
			select {
			case err := <-done:
				t.Fatalf("launch shell exited before %s: %v", file, err)
			case <-ctx.Done():
				t.Fatalf("startup timed out before %s", file)
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		exit, ok := err.(*exec.ExitError)
		if !ok || exit.ExitCode() != 143 {
			t.Fatalf("expected TERM exit, got %v", err)
		}
	case <-ctx.Done():
		t.Fatal("wrapper did not drain its children")
	}
	events, err := os.ReadFile(trace)
	if err != nil || string(events) != "firefox flushed\nvnc stopped\nx stopped\n" {
		t.Fatalf("unexpected flush and exit order: %q, %v\n%s", events, err, diagnostics.String())
	}
}
