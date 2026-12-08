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
	"github.com/alexchwong/ai-trial-lab/internal/testutil"
)

func TestBrowserCandidatePreflight(t *testing.T) {
	if runtime.GOOS != "linux" || os.Getenv("ATL_BROWSER_PREFLIGHT") != runtime.GOARCH || os.Getenv("GITHUB_ACTIONS") != "true" {
		t.Fatal("requires the disposable native Linux GitHub Actions runner")
	}
	if err := testutil.CheckDisposableEngine("begin"); err != nil {
		t.Fatal(err)
	}
	lock, err := loadBrowserLock()
	if err != nil {
		t.Fatal(err)
	}
	t.Run("selenium-firefox-components", func(t *testing.T) {
		ref := lock.pinnedRef(runtime.GOARCH)
		if ref == "" {
			t.Fatal("no candidate digest for this platform")
		}
		spec := lock.containerSpec("browserprobe", ref, "atl_browserprobe_profile", "about:blank")
		probeBrowser(t, spec, lock.ReadyArgv, lock.BridgeArgv)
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
	defer e.R.Run(context.Background(), nil, "rm", "--force", id)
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
		expect := engine.Expect{Networks: []string{spec.Network}, Volumes: spec.Volumes}
		if differences := engine.Verify(*state, expect); !state.Running || len(differences) != 0 {
			t.Fatalf("candidate stopped or production isolation did not match (running=%t): %v", state.Running, differences)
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
