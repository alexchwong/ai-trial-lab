//go:build integration

package ops

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/ownership"
	"github.com/alexchwong/ai-trial-lab/internal/store"
	"github.com/alexchwong/ai-trial-lab/internal/testutil"
)

func TestNativeUpdateWriterExclusion(t *testing.T) {
	admission := "begin"
	if os.Getenv("ATL_TEST_RESUME") == "1" {
		admission = "resume"
	}
	if err := testutil.CheckDisposableEngine(admission); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := testutil.CheckDisposableEngine("checkpoint"); err != nil {
			t.Error(err)
		}
	})
	root, err := os.MkdirTemp(os.Getenv("ATL_TEST_ROOT"), "writer-")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AILAB_HOME", root)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	metadata := filepath.Join(root, "config", "atl.db")
	s, err := store.Open(metadata)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	raw := engine.Engine{R: engine.CLI{}}
	if _, err := ownership.AcquireFresh(ctx, raw, s); err != nil {
		t.Fatal(err)
	}
	e := engine.Engine{R: raw.R, Ownership: ownership.Ledger{Engine: raw, Store: s}}
	image := importNativeWriterHelper(t, ctx, e, root)
	imageID, _, err := e.ImageInfo(ctx, image)
	if err != nil {
		t.Fatal(err)
	}

	for _, kind := range []string{"volume", "bind"} {
		t.Run(kind, func(t *testing.T) {
			m := &Manager{S: s, E: e}
			app, original, update := store.NewID("app"), store.NewID("op"), store.NewID("op")
			prior := &Runtime{OperationID: original, ContainerName: "atl_native_old_" + kind, ImageRef: image, ImageID: imageID, Network: "none"}
			candidate := &Runtime{OperationID: update, ContainerName: "atl_native_next_" + kind, ImageRef: image, ImageID: imageID, Network: "none"}
			volume := "atl_native_writer_" + kind
			if kind == "volume" {
				if err := e.EnsureVolume(ctx, volume, map[string]string{engine.LabelManaged: "true", engine.LabelApp: app, engine.LabelCreated: original}); err != nil {
					t.Fatal(err)
				}
				prior.Volumes = []engine.VolumeMount{{Name: volume, Target: "/data"}}
				candidate.Volumes = prior.Volumes
			} else {
				folder := filepath.Join(root, "shared")
				if err := os.Mkdir(folder, 0o777); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(folder, 0o777); err != nil {
					t.Fatal(err)
				}
				prior.Binds = []engine.Bind{{Source: folder, Target: "/data"}}
				candidate.Binds = prior.Binds
			}
			if _, _, err := s.DB.Exec(`INSERT INTO app(id,name,target_json,management_kind,state,created_at,updated_at)
VALUES(?,?,'{}','managed','ready',?,?)`, app, "Native writer "+kind, store.Now(), store.Now()); err != nil {
				t.Fatal(err)
			}
			for _, row := range [][3]string{{original, "install", "succeeded"}, {update, "update", "applying"}} {
				if _, _, err := s.DB.Exec(`INSERT INTO operation(id,app_id,action,state,request_sha256,request_json,created_at,updated_at)
VALUES(?,?,?,?,?,'{}',?,?)`, row[0], app, row[1], row[2], "native-fixture", store.Now(), store.Now()); err != nil {
					t.Fatal(err)
				}
			}

			createNativeWriter(t, ctx, e, app, prior)
			if err := m.checkWriterConflicts(ctx, app, candidate); err == nil {
				t.Fatal("same-app candidate was admitted while the prior writer was running")
			}
			op := &Op{ID: update, AppID: app, Action: "update"}
			if _, err := m.stopRecordedRuntime(ctx, op, prior); err != nil {
				t.Fatal(err)
			}
			if err := m.checkWriterConflicts(ctx, app, candidate); err != nil {
				t.Fatal(err)
			}
			if err := m.recordWriteExposure(op, prior, candidate); err != nil {
				t.Fatal(err)
			}
			createNativeWriter(t, ctx, e, app, candidate)
			marker := "real shared-data write by the candidate"
			_, status, err := e.Exec(ctx, candidate.ContainerID, []string{"/atl-helper", "write-file", "/data/writer", marker}, nil)
			if err != nil || status != 0 {
				t.Fatalf("candidate did not write shared data: %d %v", status, err)
			}
			copied, _, err := e.R.Run(ctx, nil, "cp", candidate.ContainerID+":/data/writer", "-")
			if err != nil {
				t.Fatal(err)
			}
			files := tar.NewReader(bytes.NewReader(copied))
			if _, err := files.Next(); err != nil {
				t.Fatal(err)
			}
			if data, err := io.ReadAll(files); err != nil || string(data) != marker+"\n" {
				t.Fatalf("actual candidate file could not be verified: %v", err)
			}

			// Lose the supervisor after the shared write and before any candidate
			// success receipt. Only the pre-effect exposure decision is durable.
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := store.OpenExistingSafety(metadata)
			if err != nil {
				t.Fatal(err)
			}
			s = reopened
			e.Ownership = ownership.Ledger{Engine: raw, Store: s}
			m.S, m.E = s, e
			row, err := s.DB.QueryRow("SELECT detail FROM lifecycle_effect WHERE operation_id=? AND effect=? AND identity=?",
				update, candidateWriteExposure, prior.ContainerID)
			var exposure writeExposureEvidence
			if err != nil || json.Unmarshal([]byte(row.Str("detail")), &exposure) != nil || !exposure.Possible ||
				exposure.Candidate != candidate.ContainerName {
				t.Fatalf("write exposure evidence did not survive reopen: %+v %v", exposure, err)
			}
			if err := m.startRuntime(ctx, prior, &Op{AppID: app, ID: "unsafe-recovery"}); err == nil || !strings.Contains(err.Error(), "requires recovery review") {
				t.Fatalf("prior runtime was admitted after an actual shared write: %v", err)
			}
			if _, err := m.preserveFailedUpdate(ctx, &execState{op: op, rt: candidate, prior: prior}); err != nil {
				t.Fatal(err)
			}
			if err := m.startRuntime(ctx, prior, &Op{AppID: app, ID: "unsafe-recovery-after-stop"}); err == nil || !strings.Contains(err.Error(), "requires recovery review") {
				t.Fatalf("candidate stop authorized an unsafe previous version: %v", err)
			}
			for _, rt := range []*Runtime{prior, candidate} {
				state, err := e.ContainerState(ctx, rt.ContainerID)
				if err != nil || state.Running {
					t.Fatalf("expected exact writer stopped: %+v %v", state, err)
				}
				if err := e.RemoveStopped(ctx, rt.ContainerID); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "bind" {
				if got, err := os.ReadFile(filepath.Join(prior.Binds[0].Source, "writer")); err != nil || string(got) != marker+"\n" {
					t.Fatalf("the original writable bind did not retain the actual write: %v", err)
				}
			} else {
				found, err := e.InspectVolume(ctx, volume)
				if err != nil || found.Labels[engine.LabelCreated] != original {
					t.Fatalf("the original volume generation was lost: %+v %v", found, err)
				}
			}
			t.Logf("PASS A07/A12/A27 same-app writer barrier and durable recovery exclusion after real write to shared %s", kind)
		})
	}
}

func createNativeWriter(t *testing.T, ctx context.Context, e engine.Engine, app string, rt *Runtime) {
	t.Helper()
	labels := map[string]string{engine.LabelManaged: "true", engine.LabelApp: app, engine.LabelOperation: rt.OperationID,
		engine.LabelRole: "app", engine.LabelStep: rt.OperationID + "-writer"}
	id, err := e.Create(ctx, &engine.Spec{Name: rt.ContainerName, Image: rt.ImageRef, Network: rt.Network,
		Labels: labels, Binds: rt.Binds, Volumes: rt.Volumes, Argv: []string{"fake-app"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	rt.ContainerID = id
	if err := e.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
}

func importNativeWriterHelper(t *testing.T, ctx context.Context, e engine.Engine, root string) string {
	t.Helper()
	helper := filepath.Join(root, "atl-helper")
	build := exec.CommandContext(ctx, "go", "build", "-o", helper, "../../cmd/ailab-helper")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build helper fixture: %v %s", err, output)
	}
	body, err := os.ReadFile(helper)
	if err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(body))
	var image bytes.Buffer
	tw := tar.NewWriter(&image)
	if err := tw.WriteHeader(&tar.Header{Name: "data/", Typeflag: tar.TypeDir, Mode: 0o777}); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: "atl-helper", Mode: 0o755, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	_, writeErr := tw.Write(body)
	if err := errors.Join(writeErr, tw.Close()); err != nil {
		t.Fatal(err)
	}
	ref := "atl/helper:writer-" + digest[:16]
	if err := e.ImportHelper(ctx, image.Bytes(), ref, digest); err != nil {
		t.Fatal(err)
	}
	return ref
}
