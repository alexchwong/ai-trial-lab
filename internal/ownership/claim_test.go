package ownership

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

type testDaemon struct {
	mu       sync.Mutex
	id       string
	endpoint string
	marker   map[string]any
	creates  int
	race     chan struct{}
}

func (d *testDaemon) Run(ctx context.Context, _ []byte, args ...string) ([]byte, []byte, error) {
	d.mu.Lock()
	if args[0] == "volume" && args[1] == "create" {
		d.creates++
		if d.race != nil {
			if d.creates == 2 {
				close(d.race)
			}
			d.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-d.race:
			}
			d.mu.Lock()
		}
		defer d.mu.Unlock()
		if d.marker == nil {
			labels := map[string]string{}
			for i, arg := range args {
				if arg == "--label" {
					key, val, _ := strings.Cut(args[i+1], "=")
					labels[key] = val
				}
			}
			d.marker = map[string]any{"Name": engine.LabOwnerVolume, "CreatedAt": "initial", "Labels": labels, "Driver": "local", "Scope": "local"}
		}
		return []byte(engine.LabOwnerVolume), nil, nil
	}
	defer d.mu.Unlock()
	switch args[0] {
	case "info":
		return []byte(d.id), nil, nil
	case "version":
		return []byte(`{"Server":{"Version":"28.0.0","Os":"linux","Arch":"amd64"}}`), nil, nil
	case "context":
		endpoint := d.endpoint
		if endpoint == "" {
			endpoint = "unix:///var/run/docker.sock"
		}
		return []byte("default|" + endpoint), nil, nil
	case "ps", "network", "image":
		return nil, nil, nil
	case "volume":
		switch args[1] {
		case "ls":
			if d.marker != nil {
				return []byte(engine.LabOwnerVolume), nil, nil
			}
			return nil, nil, nil
		case "inspect":
			if d.marker == nil {
				return nil, nil, fmt.Errorf("no such volume")
			}
			out, err := json.Marshal(d.marker)
			return out, nil, err
		}
	}
	return nil, nil, fmt.Errorf("unexpected Docker command")
}

func claimStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "config", "atl.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestFreshClaimRaceKeepsOneVerifiedWinner(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	daemon := &testDaemon{id: "engine-1", race: make(chan struct{})}
	e := engine.Engine{R: daemon}
	type outcome struct {
		s     *store.Store
		claim Claim
		err   error
	}
	results := make(chan outcome, 2)
	for i := 0; i < 2; i++ {
		s := claimStore(t)
		go func() {
			claim, err := AcquireFresh(ctx, e, s)
			results <- outcome{s, claim, err}
		}()
	}
	first, second := <-results, <-results
	if first.err != nil {
		first, second = second, first
	}
	if first.err != nil || first.claim.LabID == "" || second.err == nil || !strings.Contains(second.err.Error(), "lab_engine_conflict") {
		t.Fatalf("expected one winner: first %v, second %v", first.err, second.err)
	}
	again, err := AcquireFresh(ctx, e, first.s)
	if err != nil || again != first.claim {
		t.Fatalf("winner could not observe its claim: %+v, %v", again, err)
	}
	if _, err := AcquireFresh(ctx, e, second.s); err == nil || daemon.creates != 2 {
		t.Fatalf("loser acquired a claim or retried the contested create: %d, %v", daemon.creates, err)
	}
}

func TestEstablishedClaimRefusesReplacementEngineOrMissingProof(t *testing.T) {
	ctx := context.Background()
	daemon := &testDaemon{id: "engine-1"}
	e := engine.Engine{R: daemon}
	s := claimStore(t)
	first, err := AcquireFresh(ctx, e, s)
	if err != nil {
		t.Fatal(err)
	}
	daemon.marker["CreatedAt"] = "restored"
	if _, err := VerifyEstablished(ctx, e, s); err == nil || !strings.Contains(err.Error(), "timestamp changed") {
		t.Fatalf("changed marker diagnostics bypassed the reconnect preview: %v", err)
	}
	daemon.marker["CreatedAt"] = first.CreatedAt
	labels := daemon.marker["Labels"].(map[string]string)
	token := labels["atl.claim"]
	saved, _, err := s.GetSetting(bindingKey)
	if err != nil || strings.Contains(saved, token) {
		t.Fatal("claim token leaked into the database setting")
	}
	labels["atl.claim"] = "forged"
	if _, err := AcquireFresh(ctx, e, s); err == nil {
		t.Fatal("swapped token verified")
	}
	labels["atl.claim"] = token
	daemon.id = "engine-2"
	if _, err := AcquireFresh(ctx, e, s); err == nil {
		t.Fatal("silent engine rebind")
	}
	daemon.id = "engine-1"
	daemon.marker = nil
	if _, err := AcquireFresh(ctx, e, s); err == nil || daemon.creates != 1 {
		t.Fatal("missing established claim was recreated")
	}
	if err := os.Remove(filepath.Join(filepath.Dir(s.DB.Path()), identityFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireFresh(ctx, e, s); err == nil || daemon.creates != 1 {
		t.Fatal("missing sidecar was silently replaced")
	}
}

func TestClaimWithSidecarRequiresMatchingRootAndDatabase(t *testing.T) {
	ctx := context.Background()
	daemon := &testDaemon{id: "engine-1"}
	e := engine.Engine{R: daemon}
	s := claimStore(t)
	claim, err := AcquireFresh(ctx, e, s)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(s.DB.Path())
	alias := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	aliasStore, err := store.Open(filepath.Join(alias, "atl.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer aliasStore.Close()
	if got, err := AcquireFresh(ctx, e, aliasStore); err != nil || got != claim {
		t.Fatalf("same root through a symlink refused: %+v %v", got, err)
	}
	newRoot := claimStore(t)
	record, err := os.ReadFile(filepath.Join(root, identityFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(newRoot.DB.Path()), identityFile), record, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireFresh(ctx, e, newRoot); err == nil || daemon.creates != 1 {
		t.Fatal("a different root took over the claim")
	}
}
