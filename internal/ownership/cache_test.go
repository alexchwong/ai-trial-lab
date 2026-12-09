package ownership

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

type cacheTestEngine struct {
	*testDaemon
	images      map[string]string
	users       map[string]string
	removed     []string
	failInspect bool
}

func (e *cacheTestEngine) Run(ctx context.Context, stdin []byte, args ...string) ([]byte, []byte, error) {
	if args[0] == "image" && args[1] == "inspect" {
		if e.failInspect {
			return nil, nil, fmt.Errorf("temporary image inspection failure")
		}
		ref := args[len(args)-1]
		if id := e.images[ref]; id != "" {
			if strings.Contains(args[3], "RepoTags") {
				var tags, digests []string
				for alias, identity := range e.images {
					if identity == id {
						if strings.Contains(alias, "@sha256:") {
							digests = append(digests, alias)
						} else {
							tags = append(tags, alias)
						}
					}
				}
				t, _ := json.Marshal(tags)
				d, _ := json.Marshal(digests)
				return []byte(string(t) + "|" + string(d) + "|" + id), nil, nil
			}
			return []byte(id + "|100"), nil, nil
		}
		return nil, nil, fmt.Errorf("no such image: %s", ref)
	}
	if args[0] == "image" && args[1] == "ls" && args[len(args)-1] == "atl/helper" {
		var refs []string
		for ref := range e.images {
			if strings.HasPrefix(ref, "atl/helper:") {
				refs = append(refs, ref)
			}
		}
		return []byte(strings.Join(refs, "\n")), nil, nil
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

func TestLegacyCacheNeedsExactSelectionLossConsentAndFreshEngineEvidence(t *testing.T) {
	ctx := t.Context()
	s := claimStore(t)
	shared, unique, busy := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64), "sha256:"+strings.Repeat("c", 64)
	r := &cacheTestEngine{testDaemon: &testDaemon{id: "legacy-cache"}, images: map[string]string{
		"atl/helper:old": shared, "foreign/helper:keep": shared, "atl/helper:unique": unique, "atl/helper:busy": busy},
		users: map[string]string{busy: strings.Repeat("d", 64)}}
	e := engine.Engine{R: r}
	if _, err := AcquireFresh(ctx, e, s); err != nil {
		t.Fatal(err)
	}
	if _, err := PreviewLegacyCache(ctx, e, s, []string{"atl/helper:busy"}, nil); err == nil {
		t.Fatal("legacy preview allowed removal of a stopped container's image")
	}
	if _, err := PreviewLegacyCache(ctx, e, s, []string{"foreign/helper:keep"}, nil); err == nil {
		t.Fatal("legacy preview allowed an arbitrary foreign alias")
	}
	m, err := PreviewLegacyCache(ctx, e, s, []string{"atl/helper:old", "atl/helper:unique"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if CheckLegacyCacheAcknowledgements(m, []string{"atl/helper:old"}) == nil {
		t.Fatal("consent for another image covered a unique local image")
	}
	if err := CheckLegacyCacheAcknowledgements(m, []string{"atl/helper:unique"}); err != nil {
		t.Fatal(err)
	}
	admitted, err := s.ConfirmMaintenance(m.ID, m.Digest, "legacy-refs", 0)
	if err != nil || !admitted.Acquired {
		t.Fatalf("confirm: %+v %v", admitted, err)
	}
	r.images["foreign/helper:new-alias"] = unique
	if err := RunLegacyCache(ctx, e, s, admitted.Maintenance, false); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.removed, []string{"atl/helper:old"}) || r.images["foreign/helper:keep"] != shared ||
		r.images["atl/helper:unique"] != unique || r.images["atl/helper:busy"] != busy {
		t.Fatalf("unexpected legacy removal: %v", r.removed)
	}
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

func TestCacheInspectionFailureBeforeDeleteCanReleaseGate(t *testing.T) {
	ctx := t.Context()
	s := claimStore(t)
	ref := "fixture/cache@sha256:" + strings.Repeat("a", 64)
	id := "sha256:" + strings.Repeat("b", 64)
	d := &cacheTestEngine{testDaemon: &testDaemon{id: "cache-fixture"}, images: map[string]string{ref: id}}
	e := engine.Engine{R: d}
	claim, err := AcquireFresh(ctx, e, s)
	if err != nil {
		t.Fatal(err)
	}
	setup, err := s.BeginBootstrapMaintenance("setup", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	reference := store.ObjectReference{OwnerType: "bootstrap", OwnerID: setup.ID, Role: "attempt"}
	object, err := s.BeginObjectAcquisition(setup.ID, 0, store.OwnedObject{LabID: claim.LabID, EngineID: claim.EngineID,
		Kind: "image_ref", Locator: ref, Provenance: "created", Scope: "setup", OwnerID: setup.ID, ConfigDigest: "fixture"}, reference)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ObserveObjectAcquisition(setup.ID, 0, id, false); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateObjectReference(object.ID, object.Revision+1, reference, false); err != nil {
		t.Fatal(err)
	}
	ineligible, err := s.BeginObjectAcquisition(setup.ID, 1, store.OwnedObject{
		LabID: claim.LabID, EngineID: claim.EngineID, Kind: "image_ref", Locator: "zzfixture:mutable",
		Provenance: "created", Scope: "setup", OwnerID: setup.ID, ConfigDigest: "fixture",
	}, reference)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ObserveObjectAcquisition(setup.ID, 1, id, false); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateObjectReference(ineligible.ID, ineligible.Revision+1, reference, false); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishMaintenance(setup.ID, store.MaintenanceSucceeded, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	preview, err := s.CreateCacheCleanupPreview(claim.LabID)
	if err != nil {
		t.Fatal(err)
	}
	admitted, err := s.ConfirmMaintenance(preview.ID, preview.Digest, "clean", 0)
	if err != nil {
		t.Fatal(err)
	}
	d.failInspect = true
	results, err := CleanupUnusedImages(ctx, e, s, admitted)
	if err != nil || len(results) != 1 || results[0].Outcome != "not_dispatched" {
		t.Fatalf("inspection failure lost the dispatch boundary: %+v %v", results, err)
	}
	d.failInspect = false
	attempt, err := s.ActiveMaintenance()
	if err != nil || attempt.ID != preview.ID {
		t.Fatalf("expected cleanup attention: %+v %v", attempt, err)
	}
	if err := ObserveInterruptedCache(ctx, e, s, attempt); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ActiveMaintenance(); err == nil || len(d.removed) != 0 || d.images[ref] != id {
		t.Fatal("Wait failed to release the gate without deleting the image")
	}
}
