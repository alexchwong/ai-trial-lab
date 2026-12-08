package atl

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/ops"
	"github.com/alexchwong/ai-trial-lab/internal/ownership"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// observeLegacyMigration only reads the verified metadata snapshot's
// surviving records and the selected daemon. Unknown targets stay outside
// the ownership journal even when other resources corroborate this engine.
func (l *Lab) observeLegacyMigration(ctx context.Context, claim ownership.Claim) ([]store.LegacyObjectEvidence, json.RawMessage, error) {
	appReports, objects, err := l.Ops.ObserveLegacyApps(ctx, claim)
	if err != nil {
		return nil, nil, err
	}
	var infrastructure []ops.LegacyReconciliation
	addRuntime := func(c *engine.Container, token, shape, scope string) {
		app := c.Labels[engine.LabelApp]
		object := legacyObject(claim, scope, app, "container", c.Name, c.ID, token, shape)
		objects = append(objects, object)
		instance := ops.LegacyReconciliation{AppID: app, Verified: []string{"container " + c.Name}}
		if id, _, err := l.Eng.ImageInfo(ctx, c.ImageRef); err == nil && id == c.ImageID {
			image := legacyObject(claim, scope, app, "image_ref", c.ImageRef, id, "", id)
			image.Object.Provenance, image.RuntimeLocator = "borrowed", c.Name
			objects = append(objects, image)
		}
		for _, n := range c.Networks {
			owner, ok := strings.CutPrefix(n, "atl_app_")
			if !ok {
				instance.Preserved = append(instance.Preserved, "network "+n+" has no recorded per-app identity")
				continue
			}
			netID, err := l.SB.AppNetworkIdentity(ctx, owner)
			if err != nil {
				instance.Preserved = append(instance.Preserved, "network "+n+" has no matching generation")
				continue
			}
			selected, err := l.Eng.InspectNetwork(ctx, netID)
			if err != nil || selected.Name != n || selected.Labels[engine.LabelCreated] == "" {
				continue
			}
			network := legacyObject(claim, scope, owner, "network", n, netID, selected.Labels[engine.LabelCreated], netID)
			network.RuntimeLocator = c.Name
			objects = append(objects, network)
		}
		infrastructure = append(infrastructure, instance)
	}
	if record := l.bootRecord(); record != nil && record.SearchService != nil {
		saved := record.SearchService
		c, err := l.OC.Search.ObserveHistorical(ctx, saved.Image, saved.ConfigHash)
		if err == nil && c.ID == saved.ContainerID && c.Labels[engine.LabelOperation] != "" {
			id, err := l.Eng.NetworkID(ctx, sandbox.AppNetwork(installer.SearchSubject))
			if err == nil && id == saved.NetworkID {
				addRuntime(c, c.Labels[engine.LabelOperation], saved.ConfigHash, "infrastructure")
			}
		}
	}
	for _, role := range []string{installer.Installer, installer.PrivateInstaller, installer.Personal} {
		inst := installer.InstanceFor(role)
		c, volume, err := l.OC.ObserveRecordedInstance(ctx, inst)
		if errors.Is(err, engine.ErrNotFound) {
			continue
		}
		if err != nil {
			infrastructure = append(infrastructure, ops.LegacyReconciliation{AppID: role, Preserved: []string{"OpenClaw container or state has no matching historical receipt"}})
			continue
		}
		addRuntime(c, c.Labels[engine.LabelOperation], c.ImageRef, "infrastructure")
		state := legacyObject(claim, "infrastructure", role, "volume", volume.Name, volume.Identity(), volume.Labels[engine.LabelCreated], volume.Identity())
		state.Reference = store.ObjectReference{OwnerType: "infrastructure", OwnerID: role, Role: "data"}
		state.RuntimeLocator = c.Name
		objects = append(objects, state)
	}
	ids, err := l.Eng.ListContainers(ctx, map[string]string{engine.LabelManaged: "true"})
	if err != nil {
		return nil, nil, err
	}
	for _, id := range ids {
		c, err := l.Eng.ContainerState(ctx, id)
		if err != nil {
			return nil, nil, err
		}
		switch c.Labels[engine.LabelRole] {
		case "egress", "link", sandbox.SearchLinkRole, "publish":
			if err := l.SB.VerifyRecordedHelper(ctx, c); err != nil {
				continue
			}
			if c.Labels[engine.LabelRole] != "publish" && len(c.Ports) != 0 {
				continue
			}
			if len(engine.Verify(*c, engine.Expect{Ports: c.Ports})) != 0 {
				continue
			}
			addRuntime(c, c.Labels[engine.LabelStep], c.ImageID, "infrastructure")
		case "display":
			appID := c.Labels[engine.LabelApp]
			writer, _, err := l.readDisplayWriter(appID)
			if err != nil || writer.EngineID != claim.EngineID || !writer.matches(c, appID) || !l.verifyDisplayProfile(ctx, writer) {
				continue
			}
			v, err := l.Eng.InspectVolume(ctx, writer.Boundary.Volumes[0].Name)
			if err != nil || v.Labels[engine.LabelCreated] == "" {
				continue
			}
			users, _, err := l.Eng.R.Run(ctx, nil, "ps", "-aq", "--no-trunc", "--filter", "volume="+v.Name)
			if err != nil || strings.TrimSpace(string(users)) != c.ID {
				continue
			}
			addRuntime(c, writer.Claim, writer.Boundary.ImageID, "app")
			profile := legacyObject(claim, "app", appID, "volume", v.Name, v.Identity(), v.Labels[engine.LabelCreated], v.Identity())
			profile.RuntimeLocator = c.Name
			profile.Reference = store.ObjectReference{OwnerType: "app", OwnerID: appID, Role: "data"}
			objects = append(objects, profile)
		}
	}
	body, err := json.Marshal(struct {
		Apps           []ops.LegacyReconciliation `json:"apps"`
		Infrastructure []ops.LegacyReconciliation `json:"infrastructure"`
	}{appReports, infrastructure})
	return objects, body, err
}

func legacyObject(claim ownership.Claim, scope, owner, kind, name, identity, token, config string) store.LegacyObjectEvidence {
	item := store.LegacyObjectEvidence{Object: store.OwnedObject{LabID: claim.LabID, EngineID: claim.EngineID, Kind: kind, Locator: name,
		Identity: identity, Creation: token, ConfigDigest: contract.Digest([]byte(config)), Provenance: "legacy_verified", Scope: scope, OwnerID: owner}}
	if kind == "container" {
		item.Reference = store.ObjectReference{OwnerType: scope, OwnerID: owner, Role: "runtime"}
	}
	return item
}
