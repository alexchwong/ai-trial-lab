package sandbox_test

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/store"
	"github.com/alexchwong/ai-trial-lab/internal/testutil"
)

func TestIsolationProbePreservesForeignTargetWithLegacyName(t *testing.T) {
	fake := testutil.NewFakeEngine()
	id := strings.Repeat("a", 64)
	fake.Containers[id] = &testutil.FakeContainer{ID: id, Name: "atl_atl_isolation_target", Running: true, Networks: []string{sandbox.EdgeNetwork}}
	fake.RunOnce = func(network string, _ []string) (string, int) {
		if network == sandbox.EdgeNetwork {
			return "reachable", 0
		}
		return "blocked", 1
	}
	sb := &sandbox.Sandbox{E: engine.Engine{R: fake}, HelperImage: "atl/helper:test"}
	out := sb.IsolationProbe(context.Background(), "subject")
	if out.Outcome != "pass" || len(fake.Containers) != 1 || fake.Containers[id] == nil || !fake.Containers[id].Running {
		t.Fatalf("probe %+v, containers %+v", out, fake.Containers)
	}
	if fake.CallsWith("kill", "--signal", "SIGTERM") != 1 || fake.CallsWith("rm") != 1 || fake.CallsWith("rm", "--force") != 0 {
		t.Fatal("unexpected probe cleanup commands")
	}
}

func TestHelperRemovalPreservesReplacementWithCopiedLabels(t *testing.T) {
	s, err := store.OpenLegacy(filepath.Join(t.TempDir(), "metadata.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	fake := testutil.NewFakeEngine()
	const image = "atl/helper:test"
	fake.Images[image] = "sha256:helper"
	e := engine.Engine{R: fake}
	sb := &sandbox.Sandbox{E: e, HelperImage: image, Store: s}
	ctx := t.Context()
	if err := sb.EnsureAppNetwork(ctx, "subject"); err != nil {
		t.Fatal(err)
	}
	if err := sb.EnsureEgress(ctx, "subject", "op", []sandbox.Allow{{Dest: "example.com:443"}}); err != nil {
		t.Fatal(err)
	}
	name := sandbox.ContainerName("subject", "egress")
	original, err := e.ContainerState(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	restart := &sandbox.Sandbox{E: e, HelperImage: image, Store: s}
	if err := restart.VerifyRecordedHelper(ctx, original); err != nil {
		t.Fatalf("restarted supervisor lost helper identity: %v", err)
	}
	delete(fake.Containers, original.ID)
	id := strings.Repeat("e", 64)
	fake.Containers[id] = &testutil.FakeContainer{ID: id, Name: name, Image: image, Running: true,
		Networks: slices.Clone(original.Networks), Labels: maps.Clone(original.Labels)}
	if err := restart.RemoveAuxiliaryRole(ctx, "subject", "egress"); err == nil {
		t.Fatal("a copied label set authorised ordinary removal")
	}
	if err := restart.RevokeAuxiliaryRole(ctx, "subject", "egress"); err == nil {
		t.Fatal("a copied label set authorised forced containment")
	}
	if !fake.Containers[id].Running || fake.CallsWith("kill") != 0 || fake.CallsWith("rm") != 0 {
		t.Fatal("the replacement was changed")
	}
}

func TestAppNetworkRemovalPreservesReplacementWithCopiedLabels(t *testing.T) {
	s, err := store.OpenLegacy(filepath.Join(t.TempDir(), "metadata.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	fake := testutil.NewFakeEngine()
	e := engine.Engine{R: fake}
	sb := &sandbox.Sandbox{E: e, Store: s}
	if err := sb.EnsureAppNetwork(t.Context(), "subject"); err != nil {
		t.Fatal(err)
	}
	id, err := sb.AppNetworkIdentity(t.Context(), "subject")
	if err != nil {
		t.Fatal(err)
	}
	name := sandbox.AppNetwork("subject")
	fake.NetIDs[name] = strings.Repeat("e", 64)
	restarted := &sandbox.Sandbox{E: e, Store: s}
	if err := restarted.RemoveAppNetwork(t.Context(), "subject", id); err == nil {
		t.Fatal("a different network ID was accepted")
	}
	if !fake.Networks[name] || fake.CallsWith("network", "rm") != 0 {
		t.Fatal("the copied-label replacement was touched")
	}
}
