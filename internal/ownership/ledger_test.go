package ownership

import (
	"errors"
	"strings"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/testutil"
)

func TestLedgerCommitsObservedEngineObjectsAndGuardsStart(t *testing.T) {
	ctx := t.Context()
	s := claimStore(t)
	fake := testutil.NewFakeEngine()
	raw := engine.Engine{R: fake}
	claim, err := AcquireFresh(ctx, raw, s)
	if err != nil {
		t.Fatal(err)
	}
	e := engine.Engine{R: ClaimedRunner{Underlying: fake, Store: s}, Ownership: Ledger{Engine: raw, Store: s}}
	const application, volume, network = "app_fixture", "atl_fixture_data", "atl_app_fixture"
	labels := map[string]string{engine.LabelManaged: "true", engine.LabelApp: application, engine.LabelRole: "app"}
	if err := e.EnsureNetwork(ctx, network, true, labels); err != nil {
		t.Fatal(err)
	}
	if err := e.EnsureVolume(ctx, volume, labels); err != nil {
		t.Fatal(err)
	}
	ref := "fixture/image@sha256:" + strings.Repeat("a", 64)
	if err := e.Pull(engine.WithAcquisitionOwner(ctx, application, "approved-operation", "pull"), ref); err != nil {
		t.Fatal(err)
	}
	spec := &engine.Spec{Name: "atl_fixture_runtime", Network: network, Image: ref, Labels: labels,
		Volumes: []engine.VolumeMount{{Name: volume, Target: "/data"}}}
	id, err := e.Create(ctx, spec, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	objects, err := s.OwnedObjects(claim.LabID)
	if err != nil || len(objects) != 4 {
		t.Fatalf("expected a ledger entry for runtime, volume, network and image: %+v %v", objects, err)
	}
	for _, object := range objects {
		if object.State != "present" || object.Identity == "" || object.Creation == "" || object.EngineID != claim.EngineID {
			t.Fatalf("incomplete identity: %+v", object)
		}
		if object.Kind == "volume" {
			refs, err := s.ActiveObjectReferences(object.ID)
			if err != nil || len(refs) != 2 {
				t.Fatalf("volume lacks the active data or runtime reference: %+v %v", refs, err)
			}
		}
	}
	if _, err := e.StopAndObserve(ctx, id); err != nil {
		t.Fatal(err)
	}
	oldNetwork := fake.NetIDs[network]
	fake.NetIDs[network] = strings.Repeat("f", 64)
	startsBeforeReplacement := fake.CallsWith("start")
	if err := e.Start(ctx, id); err == nil || fake.CallsWith("start") != startsBeforeReplacement {
		t.Fatal("a replacement network with the old name and labels admitted a container start")
	}
	fake.NetIDs[network] = oldNetwork
	if err := e.RemoveStopped(ctx, id); err != nil {
		t.Fatal(err)
	}
	objects, err = s.OwnedObjects(claim.LabID)
	if err != nil {
		t.Fatal(err)
	}
	for _, object := range objects {
		if object.Kind == "container" && object.State != "absent" {
			t.Fatalf("runtime removal was not recorded: %+v", object)
		}
		if object.Kind == "volume" {
			refs, err := s.ActiveObjectReferences(object.ID)
			if err != nil || len(refs) != 1 || refs[0].Role != "data" {
				t.Fatalf("removal did not keep only the retained data reference: %+v %v", refs, err)
			}
		}
	}
	if err := s.DB.Script(`CREATE TRIGGER fail_container_ownership AFTER UPDATE ON owned_object
WHEN NEW.kind='container' AND NEW.state='present' BEGIN SELECT RAISE(ABORT, 'storage unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	spec.Name = "atl_fixture_uncommitted"
	spec.Argv = []string{"approved", "argument"}
	candidate, err := e.Create(ctx, spec, "")
	if !errors.Is(err, engine.ErrOwnershipJournal) || candidate == "" {
		t.Fatalf("post-create commit failure did not preserve uncertainty: %q %v", candidate, err)
	}
	starts := fake.CallsWith("start")
	if err := e.Start(ctx, candidate); err == nil || fake.CallsWith("start") != starts {
		t.Fatal("a candidate with uncommitted ownership was started")
	}
	if err := s.DB.Script(`DROP TRIGGER fail_container_ownership`); err != nil {
		t.Fatal(err)
	}
	ledger := Ledger{Engine: raw, Store: s}
	container := fake.Containers[candidate]
	if container == nil {
		t.Fatal("engine fixture lost the candidate")
	}
	mounts := container.Mounts
	container.Mounts = nil
	if recovered, preserved, err := ledger.ReconcilePending(ctx); err != nil || recovered != 0 || preserved != 1 {
		t.Fatalf("mismatched candidate was adopted: recovered %d, preserved %d, error %v", recovered, preserved, err)
	}
	container.Mounts = mounts
	container.Cmd = []string{"replacement", "argument"}
	if recovered, preserved, err := ledger.ReconcilePending(ctx); err != nil || recovered != 0 || preserved != 1 {
		t.Fatalf("candidate with different command was adopted: %d %d %v", recovered, preserved, err)
	}
	container.Cmd = spec.Argv
	entrypoint := container.Entrypoint
	container.Entrypoint = []string{"/fixture/replacement"}
	if recovered, preserved, err := ledger.ReconcilePending(ctx); err != nil || recovered != 0 || preserved != 1 {
		t.Fatalf("candidate with different entrypoint was adopted: %d %d %v", recovered, preserved, err)
	}
	container.Entrypoint = entrypoint
	creates := fake.CallsWith("create")
	if recovered, preserved, err := ledger.ReconcilePending(ctx); err != nil || recovered != 1 || preserved != 0 {
		t.Fatalf("matching candidate was not adopted: recovered %d, preserved %d, error %v", recovered, preserved, err)
	}
	if fake.CallsWith("create") != creates || fake.CallsWith("start") != starts {
		t.Fatal("crash-gap recovery replayed a daemon mutation")
	}
}
