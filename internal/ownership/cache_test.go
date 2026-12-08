package ownership

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

type cacheTestEngine struct {
	*testDaemon
	images  map[string]string
	users   map[string]string
	removed []string
}

func (e *cacheTestEngine) Run(ctx context.Context, stdin []byte, args ...string) ([]byte, []byte, error) {
	if args[0] == "image" && args[1] == "inspect" {
		ref := args[len(args)-1]
		if id := e.images[ref]; id != "" {
			return []byte(id + "|100"), nil, nil
		}
		return nil, nil, fmt.Errorf("no such image: %s", ref)
	}
	if args[0] == "image" && args[1] == "rm" {
		if len(args) != 4 || args[2] != "--no-prune" || e.images[args[3]] == "" {
			return nil, nil, fmt.Errorf("unexpected image removal arguments: %v", args)
		}
		delete(e.images, args[3])
		e.removed = append(e.removed, args[3])
		return nil, nil, nil
	}
	if args[0] == "ps" {
		if id, ok := strings.CutPrefix(args[len(args)-1], "ancestor="); ok {
			if !slices.Contains(args, "-aq") {
				return nil, nil, fmt.Errorf("stopped containers were omitted")
			}
			return []byte(e.users[id]), nil, nil
		}
	}
	return e.testDaemon.Run(ctx, stdin, args...)
}

func TestCleanupRemovesExactUnusedDigestAndPreservesStoppedUser(t *testing.T) {
	ctx := t.Context()
	s := claimStore(t)
	r := &cacheTestEngine{testDaemon: &testDaemon{id: "test-engine"}, images: map[string]string{}, users: map[string]string{}}
	e := engine.Engine{R: r}
	claim, err := AcquireFresh(ctx, e, s)
	if err != nil {
		t.Fatal(err)
	}
	setup, err := s.BeginBootstrapMaintenance("setup-key", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	ref := store.ObjectReference{OwnerType: "maintenance", OwnerID: setup.ID, Role: "attempt"}
	locator := func(short string) string { return "example.org/app@sha256:" + strings.Repeat(short, 64) }
	for i, char := range []string{"a", "b"} {
		name, imageID := locator(char), "sha256:"+strings.Repeat(char, 64)
		object, err := s.BeginObjectAcquisition(setup.ID, i, store.OwnedObject{LabID: claim.LabID, EngineID: claim.EngineID,
			Kind: "image_ref", Locator: name, Provenance: "created", Scope: "bootstrap", OwnerID: setup.ID, ConfigDigest: "approved"}, ref)
		if err != nil {
			t.Fatal(err)
		}
		r.images[name] = imageID
		if char == "b" {
			r.users[imageID] = strings.Repeat("e", 64)
		}
		if err := s.ObserveObjectAcquisition(setup.ID, i, imageID, false); err != nil {
			t.Fatal(err)
		}
		if err := s.UpdateObjectReference(object.ID, object.Revision+1, ref, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.FinishMaintenance(setup.ID, store.MaintenanceSucceeded, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	preview, err := s.CreateCacheCleanupPreview(claim.LabID)
	if err != nil {
		t.Fatal(err)
	}
	admission, err := s.ConfirmMaintenance(preview.ID, preview.Digest, "cleanup", 0)
	if err != nil {
		t.Fatal(err)
	}
	results, err := CleanupUnusedImages(ctx, e, s, admission)
	if err != nil || len(results) != 2 || results[0].Outcome != "absent" || results[1].Outcome != "preserved" {
		t.Fatalf("unexpected removal results: %+v %v", results, err)
	}
	if !slices.Equal(r.removed, []string{locator("a")}) || r.images[locator("b")] == "" {
		t.Fatalf("unsafe image removal: %v", r.removed)
	}
}
