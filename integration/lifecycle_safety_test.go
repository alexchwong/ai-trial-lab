//go:build integration

package integration

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
)

func TestGuardedGracefulStopOnDocker(t *testing.T) {
	requireDisposableEngine(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	e := engine.Engine{R: engine.CLI{}}
	run := os.Getenv("ATL_TEST_RUN_ID")
	ref := "atl/stop-writer:test-" + run
	bin := filepath.Join(t.TempDir(), "writer")
	build := exec.CommandContext(ctx, "go", "build", "-o", bin, "./testdata/stop_writer")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if log, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build delayed-flush fixture: %s: %v", log, err)
	}
	data, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	var image bytes.Buffer
	tw := tar.NewWriter(&image)
	for _, item := range []struct {
		header tar.Header
		bytes  []byte
	}{
		{tar.Header{Name: "tmp/", Typeflag: tar.TypeDir, Mode: 0o1777}, nil},
		{tar.Header{Name: "writer", Mode: 0o755, Size: int64(len(data))}, data},
	} {
		if err := tw.WriteHeader(&item.header); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(item.bytes); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	imported, _, err := e.R.Run(ctx, image.Bytes(), "import", "--change", `ENTRYPOINT ["/writer"]`, "-", ref)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, done := context.WithTimeout(context.Background(), 20*time.Second)
		defer done()
		got, _, err := e.ImageInfo(cleanup, ref)
		if err != nil || got != strings.TrimSpace(string(imported)) {
			t.Errorf("writer fixture image identity changed; preserved: %v", err)
			return
		}
		if _, _, err := e.R.Run(cleanup, nil, "image", "rm", ref); err != nil {
			t.Error(err)
		}
	})
	for _, tc := range []struct {
		name, configured, expectedSignal, expectedFile string
		ignore                                         bool
	}{
		{"flush", "SIGUSR1", "SIGUSR1", "user defined signal 1", false},
		{"fallback", "SIGKILL", "SIGTERM", "terminated", false},
		{"unresponsive", "SIGTERM", "SIGTERM", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "atl_stop_" + run + "_" + tc.name
			volume := name + "_data"
			labels := map[string]string{engine.LabelManaged: "true", engine.LabelApp: run, engine.LabelRole: "stop-fixture", engine.LabelCreated: name}
			if _, err := e.InspectVolume(ctx, volume); !errors.Is(err, engine.ErrNotFound) {
				t.Fatalf("fixture volume not observed absent: %v", err)
			}
			if err := e.EnsureVolume(ctx, volume, labels); err != nil {
				t.Fatal(err)
			}
			owned, err := e.InspectVolume(ctx, volume)
			if err != nil || owned.Labels[engine.LabelCreated] != name {
				t.Fatalf("fixture volume ownership not observed: %v", err)
			}
			t.Cleanup(func() {
				cleanup, done := context.WithTimeout(context.Background(), 20*time.Second)
				defer done()
				current, err := e.InspectVolume(cleanup, volume)
				if err != nil || current.Identity() != owned.Identity() {
					t.Errorf("fixture volume identity changed; preserved: %v", err)
					return
				}
				if err := e.RemoveVolume(cleanup, volume); err != nil {
					t.Error(err)
				}
			})
			spec := &engine.Spec{Name: name, Image: ref, Network: "none", Labels: labels,
				Volumes: []engine.VolumeMount{{Name: volume, Target: "/data"}}}
			if tc.ignore {
				spec.Argv = []string{"ignore"}
			}
			args, err := engine.CreateArgs(spec, "")
			if err != nil {
				t.Fatal(err)
			}
			// Exercise Docker's installed Config.StopSignal by setting this
			// fixture-only override before its immutable create.
			args = append([]string{"create", "--stop-signal", tc.configured}, args[1:]...)
			out, _, err := e.R.Run(ctx, nil, args...)
			if err != nil {
				t.Fatal(err)
			}
			id := strings.TrimSpace(string(out))
			t.Cleanup(func() {
				cleanup, done := context.WithTimeout(context.Background(), 20*time.Second)
				defer done()
				c, err := e.ContainerState(cleanup, id)
				if errors.Is(err, engine.ErrNotFound) {
					return
				}
				if err != nil || c.ID != id || c.Labels[engine.LabelCreated] != name {
					t.Errorf("test container identity changed; preserved: %v", err)
					return
				}
				// Fixture-only cleanup, after assertions that production
				// ordinary Stop never sent a forced termination.
				if _, _, err := e.R.Run(cleanup, nil, "rm", "--force", id); err != nil {
					t.Error(err)
				}
			})
			if err := e.Start(ctx, id); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				logs, err := e.Logs(ctx, id, 10)
				if err == nil && strings.Contains(string(logs), "writer-ready") {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("writer did not become ready: %s, %v", logs, err)
				}
				time.Sleep(50 * time.Millisecond)
			}
			result, err := e.StopAndObserve(ctx, id)
			if result.Signal != tc.expectedSignal {
				t.Fatalf("unexpected requested signal: %+v, %v", result, err)
			}
			if tc.ignore {
				if !errors.Is(err, engine.ErrStopIncomplete) {
					t.Fatalf("unresponsive writer did not produce an incomplete stop: %+v %v", result, err)
				}
				time.Sleep(time.Second)
				live, err := e.ContainerState(ctx, id)
				if err != nil || !live.Running {
					t.Fatalf("unresponsive writer did not survive ordinary Stop: %+v %v", live, err)
				}
				return
			}
			if err != nil || result.Outcome != "stopped" {
				t.Fatalf("graceful stop not observed: %+v, %v", result, err)
			}
			data, _, err := e.R.Run(ctx, nil, "cp", id+":/data/flush.txt", "-")
			if err != nil {
				t.Fatal(err)
			}
			files := tar.NewReader(bytes.NewReader(data))
			if _, err := files.Next(); err != nil {
				t.Fatal(err)
			}
			flush, err := io.ReadAll(files)
			if err != nil || strings.TrimSpace(string(flush)) != tc.expectedFile {
				t.Fatalf("unexpected persisted flush: %q %v", flush, err)
			}
			if err := e.RemoveStopped(ctx, id); err != nil {
				t.Fatal(err)
			}
		})
	}
}
