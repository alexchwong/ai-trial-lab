//go:build integration

package integration

import (
	"bytes"
	"context"
	"errors"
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

func TestDisposableEngineAdmissionRefusesForeignClaim(t *testing.T) {
	requireDisposableEngine(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	e := engine.Engine{R: engine.CLI{}}
	const claim = engine.LabOwnerVolume
	if _, err := e.InspectVolume(ctx, claim); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("claim was not observed absent: %v", err)
	}
	run := os.Getenv("ATL_TEST_RUN_ID")
	if _, _, err := e.R.Run(ctx, nil, "volume", "create", "--label", "atl.test-run="+run, claim); err != nil {
		t.Fatal(err)
	}
	owned, err := e.InspectVolume(ctx, claim)
	if err != nil || owned.Labels["atl.test-run"] != run {
		t.Fatalf("could not verify controlled sentinel: %v", err)
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		current, err := e.InspectVolume(cleanup, claim)
		if err != nil || current.Identity() != owned.Identity() || current.Labels["atl.test-run"] != run {
			t.Errorf("sentinel identity changed; preserved: %v", err)
			return
		}
		if _, _, err := e.R.Run(cleanup, nil, "volume", "rm", claim); err != nil {
			t.Error(err)
		}
	})
	t.Run("foreign claim in initial inventory", func(t *testing.T) {
		root, err := os.MkdirTemp("", "atl-admission-negative-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Remove(root) })
		t.Setenv("ATL_TEST_ROOT", root)
		err = testutil.CheckDisposableEngine("begin")
		if err == nil || !strings.Contains(err.Error(), "pre-existing") {
			t.Fatalf("foreign claim did not refuse admission: %v", err)
		}
	})
	if err := testutil.CheckDisposableEngine("resume"); err == nil || !strings.Contains(err.Error(), "inventory changed") {
		t.Fatalf("continuation admitted the unrecorded claim: %v", err)
	}
	if current, err := e.InspectVolume(ctx, claim); err != nil || current.Identity() != owned.Identity() || current.Labels["atl.test-run"] != run {
		t.Fatalf("preflight affected the sentinel: %+v, %v", current, err)
	}
}

// The host gate reserved one disposable daemon. Two independent metadata
// stores then compete for its actual, fixed production claim name.
func TestFreshLabClaimRaceOnDisposableEngine(t *testing.T) {
	requireDisposableEngine(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	e := engine.Engine{R: engine.CLI{}}
	type outcome struct {
		store *store.Store
		claim ownership.Claim
		err   error
	}
	ready := make(chan struct{})
	results := make(chan outcome, 2)
	for i := 0; i < 2; i++ {
		root, err := os.MkdirTemp(os.Getenv("ATL_TEST_ROOT"), "claim-root-")
		if err != nil {
			t.Fatal(err)
		}
		s, err := store.Open(filepath.Join(root, "atl.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		go func() {
			<-ready
			claim, err := ownership.AcquireFresh(ctx, e, s)
			results <- outcome{s, claim, err}
		}()
	}
	close(ready)
	a, b := <-results, <-results
	if a.err != nil {
		a, b = b, a
	}
	if a.err != nil || b.err == nil || !strings.Contains(b.err.Error(), "lab_engine_conflict") {
		t.Fatalf("expected one engine claim winner, got %v and %v", a.err, b.err)
	}
	if winner, err := ownership.AcquireFresh(ctx, e, a.store); err != nil || winner != a.claim {
		t.Fatalf("winner lost its observed claim: %+v, %v", winner, err)
	}
	if _, err := ownership.AcquireFresh(ctx, e, b.store); err == nil {
		t.Fatal("claim loser gained ownership")
	}
	cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	// Verified against the winning root and its secret by AcquireFresh.
	if _, _, err := e.R.Run(cleanup, nil, "volume", "rm", engine.LabOwnerVolume); err != nil {
		t.Fatal(err)
	}
}

func TestClaimedContainerCrashGapOnDisposableEngine(t *testing.T) {
	requireDisposableEngine(t)
	root, err := os.MkdirTemp(os.Getenv("ATL_TEST_ROOT"), "creation-gap-")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "atl.db")
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	raw := engine.Engine{R: engine.CLI{}}
	claim, err := ownership.AcquireFresh(ctx, raw, s)
	if err != nil {
		t.Fatal(err)
	}
	// All cleanup uses a separate live context, exact fixture IDs and verified claim.
	defer func() {
		clean, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		if winner, err := ownership.VerifyEstablished(clean, raw, s); err != nil || winner != claim {
			t.Errorf("fixture claim changed; kept marker: %v", err)
			return
		}
		if _, _, err := raw.R.Run(clean, nil, "volume", "rm", engine.LabOwnerVolume); err != nil {
			t.Error(err)
		}
	}()
	const ref = "atl/helper:creation-gap"
	if _, _, err := raw.R.Run(ctx, fixtureImageArchive(t), "import", "--change", `ENTRYPOINT ["/atl-helper"]`, "--change", "USER 65534:65534", "-", ref); err != nil {
		t.Fatal(err)
	}
	imageID, _, err := raw.ImageInfo(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		clean, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if actual, _, err := raw.ImageInfo(clean, ref); err == nil && actual == imageID {
			if err := raw.RemoveImageRef(clean, ref); err != nil {
				t.Error(err)
			}
		}
	}()
	if err := testutil.CheckDisposableEngine("checkpoint"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	worker, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(root, "created-id")
	child := exec.CommandContext(ctx, worker, "-test.run=^TestDisposableCreateReceiptWorker$")
	child.Env = append(os.Environ(), "ATL_TEST_CREATE_RECEIPT_ROOT="+root, "AILAB_HOME="+root)
	var diagnostics bytes.Buffer
	child.Stdout, child.Stderr = &diagnostics, &diagnostics
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if child.ProcessState == nil {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	}()
	var id string
	deadline := time.Now().Add(40 * time.Second)
	for ctx.Err() == nil && time.Now().Before(deadline) {
		data, err := os.ReadFile(ready)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if len(strings.TrimSpace(string(data))) == 64 {
			id = strings.TrimSpace(string(data))
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if id == "" {
		_ = child.Process.Kill()
		_ = child.Wait()
		t.Fatalf("worker never reached the Docker create receipt boundary: %s", diagnostics.String())
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err == nil {
		t.Fatal("fixture worker unexpectedly completed before termination")
	}
	name := "atl_creation_gap_fixture"
	defer func() {
		clean, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if observed, err := raw.ContainerState(clean, id); err == nil && observed.ID == id && observed.Name == name && observed.Labels[engine.LabelLab] == claim.LabID {
			if err := raw.RemoveStopped(clean, id); err != nil {
				t.Error(err)
			}
		}
	}()
	opened, err := store.OpenExistingSafety(path)
	if err != nil {
		t.Fatal(err)
	}
	s = opened
	objects, err := s.OwnedObjects(claim.LabID)
	if err != nil || len(objects) != 2 {
		t.Fatalf("the creation intent and image reference did not survive: %+v %v", objects, err)
	}
	ledger := ownership.Ledger{Engine: raw, Store: s}
	if recovered, preserved, err := ledger.ReconcilePending(ctx); err != nil || recovered != 1 || preserved != 0 {
		t.Fatalf("exact stopped candidate was not reconciled: recovered %d, preserved %d, error %v", recovered, preserved, err)
	}
	if err := ledger.CanStart(ctx, id); err != nil {
		t.Fatal(err)
	}
	if observed, err := raw.ContainerState(ctx, name); err != nil || observed.ID != id || observed.Running {
		t.Fatalf("reconciliation replayed or started the workload: %v", err)
	}
	t.Log("PASS A04/A27 killed the isolated worker after Docker create and recovered the same ID before any Start")
}

type holdCreateReceipt struct {
	engine.Runner
	ready string
}

func (r holdCreateReceipt) Run(ctx context.Context, stdin []byte, args ...string) ([]byte, []byte, error) {
	out, stderr, err := r.Runner.Run(ctx, stdin, args...)
	if err == nil && args[0] == "create" {
		if err := os.WriteFile(r.ready, out, 0o600); err != nil {
			return nil, nil, err
		}
		<-ctx.Done()
		return nil, nil, ctx.Err()
	}
	return out, stderr, err
}

func TestDisposableCreateReceiptWorker(t *testing.T) {
	root := os.Getenv("ATL_TEST_CREATE_RECEIPT_ROOT")
	if root == "" {
		t.Skip("runs as a child of the guarded creation interruption fixture")
	}
	if root != os.Getenv("AILAB_HOME") {
		t.Fatal("creation worker root did not match the fixture binding")
	}
	if err := testutil.CheckDisposableEngine("resume"); err != nil {
		t.Fatal(err)
	}
	s, err := store.OpenExistingSafety(filepath.Join(root, "atl.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	raw := engine.Engine{R: engine.CLI{}}
	guard := ownership.ClaimedRunner{Underlying: raw.R, Store: s}
	e := engine.Engine{R: holdCreateReceipt{Runner: guard, ready: filepath.Join(root, "created-id")},
		Ownership: ownership.Ledger{Engine: raw, Store: s}}
	_, err = e.Create(ctx, &engine.Spec{Name: "atl_creation_gap_fixture", Image: "atl/helper:creation-gap", Network: "none",
		Argv: []string{"fake-app"}, Labels: map[string]string{engine.LabelManaged: "true", engine.LabelApp: "app_fixture", engine.LabelRole: "app"}}, "")
	t.Fatalf("creation receipt worker returned instead of being stopped: %v", err)
}
