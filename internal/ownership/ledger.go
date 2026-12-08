package ownership

import (
	"context"
	"errors"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// Ledger connects typed engine creation to the schema-3 ownership and
// reference records while the underlying app or setup operation remains the
// authority for the lifecycle intent.
type Ledger struct {
	Engine engine.Engine
	Store  *store.Store
}

func (l Ledger) Begin(ctx context.Context, p engine.PlannedObject) (engine.ObjectPlanReceipt, error) {
	claim, err := VerifyEstablished(ctx, l.Engine, l.Store)
	if err != nil {
		return engine.ObjectPlanReceipt{}, err
	}
	scope, role := "infrastructure", "infrastructure"
	if strings.HasPrefix(p.Owner, "app_") || p.Role == "app" || p.Role == "display" || p.Role == "research" {
		scope, role = "app", "runtime"
	}
	if p.Kind == "volume" {
		role = "data"
	}
	refOwner := p.Owner
	if p.Kind == "image_ref" && p.Operation != "" {
		role, refOwner = "attempt", p.Operation
	}
	object := store.OwnedObject{LabID: claim.LabID, EngineID: claim.EngineID, Kind: p.Kind, Locator: p.Name,
		Creation: p.Creation, ConfigDigest: p.ConfigDigest, Provenance: "created", Scope: scope, OwnerID: p.Owner}
	if p.Existing != "" {
		object.Provenance, object.Identity = "borrowed", p.Existing
	}
	var dependencies []store.OwnedObject
	if p.Kind == "container" {
		for _, name := range p.Volumes {
			dependencies = append(dependencies, store.OwnedObject{Kind: "volume", Locator: name})
		}
		if p.Image != "" {
			dependencies = append(dependencies, store.OwnedObject{Kind: "image_ref", Locator: p.Image, Identity: p.ImageIdentity})
		}
		if p.Network != "" && p.Network != "none" {
			dependencies = append(dependencies, store.OwnedObject{Kind: "network", Locator: p.Network})
		}
		for _, network := range p.ExtraNetworks {
			dependencies = append(dependencies, store.OwnedObject{Kind: "network", Locator: network})
		}
	}
	id, err := l.Store.BeginClaimedObject(object, p.Operation, p.Step, store.ObjectReference{OwnerType: scope, OwnerID: refOwner, Role: role}, dependencies)
	return engine.ObjectPlanReceipt{ID: id, LabID: claim.LabID}, err
}

func (l Ledger) CanStart(ctx context.Context, id string) error {
	claim, err := VerifyEstablished(ctx, l.Engine, l.Store)
	if err != nil {
		return err
	}
	observed, err := l.Engine.ContainerState(ctx, id)
	if err != nil || observed.ID != id {
		return errors.New("the exact container could not be verified before start")
	}
	objects, err := l.Store.ClaimedContainerObjects(claim.LabID, claim.EngineID, observed.ID, observed.Name)
	if err != nil {
		return err
	}
	for _, object := range objects {
		if object.State != "present" || object.LabID != claim.LabID || object.EngineID != claim.EngineID {
			return store.ErrOwnershipChanged
		}
		state, err := observeEngineObject(ctx, l.Engine, object)
		if err != nil || state != "present" {
			return store.ErrOwnershipChanged
		}
		if object.Kind == "container" && object.Provenance == "created" {
			actual, err := engine.ObservedContainerOwnership(*observed)
			if err != nil || actual != object.ConfigDigest || observed.Labels[engine.LabelLab] != claim.LabID {
				return store.ErrOwnershipChanged
			}
		}
	}
	return nil
}

// ReconcilePending observes crash gaps without replaying them. Images have no
// creation claim on the daemon, so an interrupted pull remains unresolved.
func (l Ledger) ReconcilePending(ctx context.Context) (recovered, preserved int, err error) {
	claim, err := VerifyEstablished(ctx, l.Engine, l.Store)
	if err != nil {
		return 0, 0, err
	}
	objects, err := l.Store.OwnedObjects(claim.LabID)
	if err != nil {
		return 0, 0, err
	}
	for _, object := range objects {
		if object.State != "planned" {
			continue
		}
		if object.EngineID != claim.EngineID || object.Provenance != "created" {
			preserved++
			continue
		}
		identity, err := l.observePending(ctx, object)
		if err != nil || identity == "" {
			preserved++
			continue
		}
		if again, err := VerifyEstablished(ctx, l.Engine, l.Store); err != nil || again != claim {
			return recovered, preserved, store.ErrOwnershipChanged
		}
		if err := l.Store.ObserveClaimedObject(object.ID, claim.LabID, claim.EngineID, identity); err != nil {
			return recovered, preserved, err
		}
		recovered++
	}
	return recovered, preserved, nil
}

func (l Ledger) observePending(ctx context.Context, object store.OwnedObject) (identity string, err error) {
	var labels map[string]string
	var config string
	claimLabel := engine.LabelCreated
	switch object.Kind {
	case "container":
		c, err := l.Engine.ContainerState(ctx, object.Locator)
		if err != nil {
			return "", err
		}
		// No managed start may precede the creation receipt. A running
		// container with a copied claim may have been started elsewhere.
		if c.Name != object.Locator || c.Running || c.State != "created" {
			return "", store.ErrOwnershipChanged
		}
		dependencies, err := l.Store.ContainerLedgerObjects(object.ID)
		if err != nil {
			return "", err
		}
		for _, dependency := range dependencies {
			if dependency.ID == object.ID {
				continue
			}
			state, err := observeEngineObject(ctx, l.Engine, dependency)
			if err != nil || state != "present" || dependency.State != "present" {
				return "", store.ErrOwnershipChanged
			}
		}
		identity, labels, claimLabel = c.ID, c.Labels, engine.LabelStep
		config, err = engine.ObservedContainerOwnership(*c)
		if err != nil {
			return "", err
		}
	case "network":
		n, err := l.Engine.InspectNetwork(ctx, object.Locator)
		if err != nil || n.Name != object.Locator {
			return "", store.ErrOwnershipChanged
		}
		identity, labels = n.ID, n.Labels
		config, err = engine.ObservedNetworkOwnership(n)
		if err != nil {
			return "", err
		}
	case "volume":
		v, err := l.Engine.InspectVolume(ctx, object.Locator)
		if err != nil || v.Name != object.Locator {
			return "", store.ErrOwnershipChanged
		}
		identity, labels = v.Identity(), v.Labels
		config, err = engine.ObservedVolumeOwnership(v)
		if err != nil {
			return "", err
		}
	default:
		return "", store.ErrOwnershipChanged
	}
	if labels[engine.LabelLab] != object.LabID || labels[engine.LabelApp] != object.OwnerID || labels[engine.LabelManaged] != "true" ||
		labels[claimLabel] != object.Creation || config != object.ConfigDigest {
		return "", store.ErrOwnershipChanged
	}
	return identity, nil
}

func (l Ledger) CanChange(ctx context.Context, kind, locator, identity string) error {
	claim, err := VerifyEstablished(ctx, l.Engine, l.Store)
	if err != nil {
		return err
	}
	return l.Store.CheckClaimedEffect(claim.LabID, claim.EngineID, kind, locator, identity)
}

func (l Ledger) Observe(ctx context.Context, recorded engine.ObjectPlanReceipt, identity string) error {
	claim, err := VerifyEstablished(ctx, l.Engine, l.Store)
	if err != nil {
		return err
	}
	if claim.LabID != recorded.LabID {
		return errors.New("the lab claim changed before the creation result was recorded")
	}
	return l.Store.ObserveClaimedObject(recorded.ID, claim.LabID, claim.EngineID, identity)
}

func (l Ledger) Removed(ctx context.Context, kind, locator, identity string) error {
	claim, err := VerifyEstablished(ctx, l.Engine, l.Store)
	if err != nil {
		return err
	}
	return l.Store.ObserveClaimedRemoval(claim.LabID, claim.EngineID, kind, locator, identity)
}
