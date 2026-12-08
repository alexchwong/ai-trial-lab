package ownership

import (
	"context"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
)

type effectRecorder struct {
	*testDaemon
	starts int
}

func (r *effectRecorder) Run(ctx context.Context, input []byte, args ...string) ([]byte, []byte, error) {
	if args[0] == "start" {
		r.starts++
		return nil, nil, nil
	}
	return r.testDaemon.Run(ctx, input, args...)
}

func TestClaimedRunnerRechecksClaimBeforeEveryMutation(t *testing.T) {
	ctx := t.Context()
	s := claimStore(t)
	r := &effectRecorder{testDaemon: &testDaemon{id: "original-engine"}}
	if _, err := AcquireFresh(ctx, engine.Engine{R: r}, s); err != nil {
		t.Fatal(err)
	}
	guarded := ClaimedRunner{Underlying: r, Store: s}
	if _, _, err := guarded.Run(ctx, nil, "start", "exact-container"); err != nil || r.starts != 1 {
		t.Fatalf("verified claim did not admit the test effect: %v", err)
	}
	r.id = "different-engine"
	if _, _, err := guarded.Run(ctx, nil, "start", "exact-container"); err == nil || r.starts != 1 {
		t.Fatalf("engine switch allowed a new effect: %v", err)
	}
	if output, _, err := guarded.Run(ctx, nil, "info", "--format", "{{.ID}}"); err != nil || string(output) != r.id {
		t.Fatalf("owner observation was blocked by the engine conflict: %q %v", output, err)
	}
}
