//go:build browserpreflight

package atl

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/redact"
)

// Stock Selenium starts a network-facing automation server. This candidate
// uses its packaged Firefox and X tools without starting the Selenium stack.
// Keep the command constant and pass the synthetic launch URL separately.
const seleniumBrowserCommand = `
set -eu
export DISPLAY=:99 XDG_RUNTIME_DIR=/tmp/atl-runtime
mkdir -m 700 "$XDG_RUNTIME_DIR"
Xvfb "$DISPLAY" -screen 0 1024x768x24 -nolisten tcp &
for i in $(seq 1 30); do
    if xdpyinfo >/dev/null 2>&1; then
        break
    fi
    sleep 1
done
xdpyinfo >/dev/null
mkdir -p "$HOME/atl-profile"
firefox --no-remote --profile "$HOME/atl-profile" "$ATL_BROWSER_URL" &
echo "$!" > /tmp/atl-firefox.pid
exec x11vnc -display "$DISPLAY" -rfbport 5900 -rfbportv6 0 -listen 127.0.0.1 -noipv6 -forever -nopw -nosel -noremote
`

const seleniumRelay = `
import os, selectors, socket, sys
with socket.create_connection(("127.0.0.1", 5900), timeout=5) as conn:
    conn.settimeout(None)
    with selectors.DefaultSelector() as ready:
        ready.register(conn, selectors.EVENT_READ)
        ready.register(sys.stdin, selectors.EVENT_READ)
        while True:
            for key, _ in ready.select():
                if key.fileobj is conn:
                    data = conn.recv(65536)
                    if not data:
                        sys.exit(0)
                    sys.stdout.buffer.write(data)
                    sys.stdout.buffer.flush()
                else:
                    data = os.read(sys.stdin.fileno(), 65536)
                    if data:
                        conn.sendall(data)
                    else:
                        ready.unregister(sys.stdin)
                        conn.shutdown(socket.SHUT_WR)
`

func TestBrowserCandidatePreflight(t *testing.T) {
	if runtime.GOOS != "linux" || os.Getenv("ATL_BROWSER_PREFLIGHT") != runtime.GOARCH || os.Getenv("GITHUB_ACTIONS") != "true" {
		t.Fatal("requires the disposable native Linux GitHub Actions runner")
	}
	lock, err := loadBrowserLock()
	if err != nil {
		t.Fatal(err)
	}
	t.Run("jlesage-documented-startup", func(t *testing.T) {
		digest := map[string]string{
			"amd64": "sha256:3f0f66bbc3b771e150ae4454d75f31dd1b5a5156c53309aa22ab39e18cb657c4",
			"arm64": "sha256:57fc2332d8c1641916e854eafaf6877d151ad0fc9d8fff62fc8bf446a93ea8d4",
		}[runtime.GOARCH]
		lock.Env["VNC_LOCALHOST_ONLY"] = "1"
		spec := lock.containerSpec("browserprobe", lock.Image.Repository+"@"+digest, "atl_browserprobe_profile", "about:blank")
		probeBrowser(t, spec, lock.ReadyArgv, lock.BridgeArgv)
	})
	t.Run("selenium-firefox-components", func(t *testing.T) {
		digest := map[string]string{
			"amd64": "sha256:530acc9708d80cd2066ea3fc8db595e7fae33d202925af037c7c4fa66acdad05",
			"arm64": "sha256:01b2918872cf225a49d180b01d944133b17913da8dd9a9f91531b3d2cbc02c3b",
		}[runtime.GOARCH]
		ref := "docker.io/selenium/standalone-firefox@" + digest
		spec := lock.containerSpec("browserprobe", ref, "atl_browserprobe_profile", "about:blank")
		spec.User = "1200:1201"
		spec.Volumes[0].Target = "/home/seluser"
		spec.Env = map[string]string{"HOME": "/home/seluser", "ATL_BROWSER_URL": "about:blank"}
		spec.Argv = []string{"/bin/sh", "-c", seleniumBrowserCommand}
		ready := []string{"/bin/sh", "-c", `kill -0 "$(cat /tmp/atl-firefox.pid)" && /usr/bin/python3 -c 'import socket; socket.create_connection(("127.0.0.1", 5900), timeout=2).close()'`}
		probeBrowser(t, spec, ready, []string{"/usr/bin/python3", "-u", "-c", seleniumRelay})
	})
}

func probeBrowser(t *testing.T, spec *engine.Spec, ready, bridge []string) {
	t.Helper()
	e := engine.Engine{R: engine.CLI{}}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	t.Logf("candidate platform=linux/%s artifact=%s", runtime.GOARCH, spec.Image)
	if err := e.Pull(ctx, spec.Image); err != nil {
		t.Fatal(err)
	}
	if err := e.EnsureNetwork(ctx, spec.Network, true, spec.Labels); err != nil {
		t.Fatal(err)
	}
	defer e.RemoveNetwork(context.Background(), spec.Network)
	volume := spec.Volumes[0].Name
	if err := e.EnsureVolume(ctx, volume, spec.Labels); err != nil {
		t.Fatal(err)
	}
	defer e.RemoveVolume(context.Background(), volume)
	id, err := e.Create(ctx, spec, filepath.Join(t.TempDir(), "browser.env"))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Remove(context.Background(), id)
	defer func() {
		if t.Failed() {
			logCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			logs, err := e.Logs(logCtx, id, 40)
			t.Logf("startup: %q (logs error: %v)", redact.String(logs), err)
		}
	}()
	if err := e.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	for range 45 {
		state, err := e.ContainerState(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if !state.Running || !state.ReadonlyRootfs || len(state.Ports) != 0 || state.Privileged || len(state.CapAdd) != 0 || len(state.Networks) != 1 || state.Networks[0] != spec.Network {
			t.Fatalf("candidate stopped or production isolation did not match (running=%t)", state.Running)
		}
		if _, code, err := e.Exec(ctx, id, ready, nil); code == 0 && err == nil {
			verifyBrowserListeners(t, ctx, e, id)
			verifyBrowserGreeting(t, e, id, bridge)
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatal("VNC readiness timed out")
}

func verifyBrowserGreeting(t *testing.T, e engine.Engine, id string, bridge []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	in, out, wait, err := e.ExecStream(ctx, id, bridge)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	defer func() {
		cancel()
		_ = in.Close()
		_ = out.Close()
		_ = wait()
	}()
	var greeting [12]byte
	if _, err := io.ReadFull(out, greeting[:]); err != nil || !strings.HasPrefix(string(greeting[:]), "RFB 003.") || greeting[11] != '\n' {
		t.Fatalf("invalid RFB greeting %q: %v", greeting, err)
	}
	t.Logf("RFB greeting: %q", greeting)
}

func verifyBrowserListeners(t *testing.T, ctx context.Context, e engine.Engine, id string) {
	t.Helper()
	var vnc bool
	for _, table := range []string{"tcp", "tcp6", "udp", "udp6"} {
		out, code, err := e.Exec(ctx, id, []string{"cat", "/proc/net/" + table}, nil)
		if code != 0 || err != nil {
			t.Fatalf("cannot inspect %s listeners: exit=%d error=%v output=%q", table, code, err, out)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n")[1:] {
			fields := strings.Fields(line)
			if len(fields) < 4 {
				t.Fatalf("malformed %s socket row", table)
			}
			// Docker's embedded DNS is engine-owned and bound to 127.0.0.11.
			if strings.HasPrefix(fields[1], "0B00007F:") {
				continue
			}
			if strings.HasPrefix(table, "tcp") && fields[3] != "0A" {
				continue
			}
			t.Logf("%s listener %s", table, fields[1])
			if table != "tcp" || fields[1] != "0100007F:170C" {
				t.Fatalf("unexpected %s listener %s", table, fields[1])
			}
			vnc = true
		}
	}
	if !vnc {
		t.Fatal("expected one IPv4 loopback VNC listener")
	}
}
