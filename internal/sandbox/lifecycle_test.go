package sandbox_test

import (
	"context"
	"strings"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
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
