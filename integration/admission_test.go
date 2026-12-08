//go:build integration

package integration

import (
	"context"
	"errors"
	"os"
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
	e := engine.Engine{R: ownership.ClaimedRunner{Underlying: raw.R, Store: s}, Ownership: ownership.Ledger{Engine: raw, Store: s}}
	if err := s.DB.Script(`CREATE TRIGGER crash_gap BEFORE UPDATE ON owned_object
WHEN NEW.kind='container' AND NEW.state='present' BEGIN SELECT RAISE(ABORT, 'simulated supervisor loss'); END`); err != nil {
		t.Fatal(err)
	}
	name := "atl_creation_gap_fixture"
	id, err := e.Create(ctx, &engine.Spec{Name: name, Image: ref, Network: "none", Argv: []string{"fake-app"},
		Labels: map[string]string{engine.LabelManaged: "true", engine.LabelApp: "app_fixture", engine.LabelRole: "app"}}, "")
	if id != "" {
		defer func() {
			clean, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			if observed, err := raw.ContainerState(clean, id); err == nil && observed.ID == id && observed.Name == name && observed.Labels[engine.LabelLab] == claim.LabID {
				if err := raw.RemoveStopped(clean, id); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	if id == "" || !errors.Is(err, engine.ErrOwnershipJournal) {
		t.Fatalf("fixture did not stop at its uncommitted creation receipt: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	opened, err := store.OpenExistingSafety(path)
	if err != nil {
		t.Fatal(err)
	}
	s = opened
	if err := s.DB.Script(`DROP TRIGGER crash_gap`); err != nil {
		t.Fatal(err)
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
}
