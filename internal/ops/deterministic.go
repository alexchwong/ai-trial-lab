package ops

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/registry"
	"github.com/alexchwong/ai-trial-lab/internal/resources"
)

//go:embed recipes/*.json
var recipes embed.FS

// InstallRecipe loads the shipped, versioned recipe for a catalogue entry.
func InstallRecipe(id string) (*contract.Recipe, error) {
	body, err := recipes.ReadFile("recipes/" + id + ".json")
	if err != nil {
		return nil, errf(422, "needs_configuration", false, "choose an image, confirm its runtime and storage parameters, and provide an HTTP assertion")
	}
	recipe, err := contract.DecodeRecipe(body)
	if err != nil || recipe.ID != id {
		return nil, errors.New("invalid shipped installation recipe")
	}
	return recipe, nil
}

func (m *Manager) planDeterministic(ctx context.Context, op *Op) {
	var p *contract.Proposal
	var err error
	if op.Action == "configure" || op.Action == "repair" {
		m.step(op.ID, "preparing_saved_runtime")
		p, err = m.savedRuntimeProposal(ctx, op)
	} else if op.Request.Strategy == "dockerfile" || op.Request.Strategy == "railpack" || op.Request.Recipe.Image == "" && op.Request.Strategy == "auto" {
		m.step(op.ID, "preparing_source")
		p, err = m.buildProposal(ctx, op)
	} else {
		m.step(op.ID, "resolving_image")
		p, err = m.imageProposal(ctx, op)
		if errors.Is(err, registry.ErrManifestUnknown) && op.Request.Strategy == "auto" && op.Request.Recipe.Build != nil {
			m.step(op.ID, "preparing_source")
			p, err = m.buildProposal(ctx, op)
		}
	}
	if err == nil {
		var raw []byte
		raw, err = contract.Encode(p)
		if err == nil {
			err = m.storeProposal(op, raw)
		}
	}
	if err != nil && ctx.Err() == nil {
		cleanup, cancel := context.WithTimeout(ctx, cleanupBuildTimeout)
		defer cancel()
		if cleanupErr := m.closeRailpackEgress(cleanup, op.ID); cleanupErr != nil {
			m.pendingReconciliation(op.ID, "preparation_cleanup", errors.Join(err, cleanupErr).Error())
			return
		}
		m.fail(op.ID, Blocked, "preparation_failed", err.Error())
	}
}

func (m *Manager) savedRuntimeProposal(ctx context.Context, op *Op) (*contract.Proposal, error) {
	rec := m.reinstallRecord(op.AppID)
	if rec == nil {
		return nil, errors.New("no verified installation record is available")
	}
	var artifact contract.Artifact
	configID := rec.configImageID()
	if rec.ArchiveDigest != "" {
		artifact = contract.Artifact{ID: "image", Kind: "local_image", Source: configID, Digest: &configID}
	} else {
		ref, digest, ok := strings.Cut(rec.ImageRef, "@")
		if !ok {
			return nil, errors.New("the saved image has no registry manifest identity")
		}
		artifact = contract.Artifact{ID: "image", Kind: "image", Source: ref, Digest: &digest}
	}
	for _, volume := range rec.Volumes {
		state, err := m.E.InspectVolume(ctx, volume.Name)
		if err != nil || volume.Identity == "" || state.Identity() != volume.Identity {
			return nil, fmt.Errorf("the recorded data volume %s could not be verified", volume.Name)
		}
	}
	p, err := m.runtimeProposal(op, artifact, configID, rec.ArchiveDigest)
	if err != nil {
		return nil, err
	}
	if op.Action == "repair" {
		p.Grants = append([]contract.Grant{}, rec.Grants...)
		body, err := contract.Encode(rec.Service)
		if err != nil {
			return nil, err
		}
		for i := range p.Steps {
			if p.Steps[i].Action == "create_service" {
				p.Steps[i].Params = body
			}
		}
	}
	return p, nil
}

func (m *Manager) imageProposal(ctx context.Context, op *Op) (*contract.Proposal, error) {
	r := op.Request.Recipe
	ref, err := registry.Parse(r.Image)
	if err != nil {
		return nil, err
	}
	client, err := m.imageRegistry(ref)
	if err != nil {
		return nil, err
	}
	res, err := client.Resolve(ctx, ref, "linux", m.Arch)
	if err != nil {
		return nil, fmt.Errorf("could not verify the selected image: %w", err)
	}
	// Compare declared data paths before the owner can approve any engine effects.
	cfg, err := client.Config(ctx, ref, res.ConfigDigest)
	if err != nil {
		return nil, err
	}
	for _, target := range cfg.Volumes {
		if target != r.StoragePath {
			return nil, fmt.Errorf("the image declares additional storage at %s", target)
		}
	}
	return m.runtimeProposal(op, contract.Artifact{ID: "image", Kind: "image", Source: ref.Name(), Digest: &res.PlatformDigest, SizeBytes: &res.CompressedBytes}, res.ConfigDigest, "")
}

func (m *Manager) imageRegistry(ref registry.Ref) (registry.Client, error) {
	client := m.Registry
	if client.HTTP == nil {
		switch ref.Registry {
		case "registry-1.docker.io":
			client.HTTP = m.Fetch.PublicClient("https://registry-1.docker.io", "https://auth.docker.io",
				"https://production.cloudflare.docker.com", "https://production.cloudfront.docker.com",
				"https://docker-images-prod.s3.dualstack.us-east-1.amazonaws.com",
				"https://docker-images-prod.6aa30f8b08e16409b46e0173d6de2f56.r2.cloudflarestorage.com")
		case "ghcr.io":
			client.HTTP = m.Fetch.PublicClient("https://ghcr.io", "https://pkg-containers.githubusercontent.com")
		default:
			return client, errors.New("this preparation path supports public Docker Hub and GHCR images")
		}
	}
	return client, nil
}

func (m *Manager) runtimeProposal(op *Op, artifact contract.Artifact, configDigest, archiveDigest string) (*contract.Proposal, error) {
	r := op.Request.Recipe
	const serviceID = "app"
	service := contract.CreateService{
		ServiceID: serviceID, ImageID: "image", Env: []contract.EnvVar{}, Mounts: []contract.Mount{},
		Ports:           []contract.Port{},
		NetworkGrantIDs: []string{}, DeviceGrantIDs: []string{},
	}
	launch := contract.ProposalLaunch{Interface: "cli", ServiceID: serviceID}
	if r.Check.HTTP != nil {
		service.Ports = append(service.Ports, contract.Port{Name: "http", Protocol: "tcp", ContainerPort: r.Port})
		launch = contract.ProposalLaunch{Interface: "web", ServiceID: serviceID, PortName: &r.Check.HTTP.PortName, Path: &r.Check.HTTP.Path}
	} else {
		launch.Argv = r.Check.CLI.Argv
	}
	for _, setting := range r.Env {
		value := setting.Value
		service.Env = append(service.Env, contract.EnvVar{Name: setting.Name, Value: &value})
	}
	retention := contract.Retention{KeepDataOnRemove: true}
	var grants []contract.Grant
	if in(resources.SharedSearch, op.Request.ResourceIDs) {
		endpoint := "http://atl-search:8080"
		service.Env = append(service.Env, contract.EnvVar{Name: r.SharedSearchEnv, Value: &endpoint})
		service.NetworkGrantIDs = append(service.NetworkGrantIDs, "shared-search")
		grants = append(grants, contract.Grant{ID: "shared-search", ResourceID: resources.SharedSearch, Subject: op.AppID, Mode: "connect", Scope: "runtime"})
	}
	if r.StoragePath != "" {
		volume := contract.NewVolumePrefix + "data"
		retention.PersistentData = []contract.PersistentData{{Volume: "data", Target: r.StoragePath, Purpose: "application state"}}
		service.Mounts = append(service.Mounts, contract.Mount{ResourceID: volume, Target: r.StoragePath, Mode: "read_write"})
		grants = append(grants, contract.Grant{ID: "data", ResourceID: volume, Subject: op.AppID, Mode: "read_write", Scope: "runtime"})
	}
	if launch.Interface == "web" && !m.privateOperation(op) {
		port := "http"
		grants = append(grants, contract.Grant{ID: "publish", ResourceID: resources.Loopback, Subject: op.AppID, Mode: "publish", Destination: &port, Scope: "runtime"})
	}
	steps := []contract.Step{}
	for _, s := range []struct {
		id, action string
		params     any
	}{
		{"pull", "pull_image", contract.PullImage{ArtifactID: "image"}},
		{"create", "create_service", service},
		{"start", "start_service", contract.ServiceRef{ServiceID: serviceID}},
		{"inspect", "inspect_service", contract.ServiceRef{ServiceID: serviceID}},
		{"verify", "check_feature", contract.CheckFeature{CheckID: r.Check.ID, ServiceID: serviceID}},
	} {
		params, err := contract.Encode(s.params)
		if err != nil {
			return nil, err
		}
		step := contract.Step{ID: s.id, Action: s.action, Params: params}
		if len(steps) > 0 {
			step.DependsOn = []string{steps[len(steps)-1].ID}
		}
		steps = append(steps, step)
	}
	zero := int64(0)
	return &contract.Proposal{
		SchemaVersion: contract.ProposalV2, Phase: "runtime", ImageConfigDigest: configDigest, ArchiveDigest: archiveDigest,
		RequestID: op.Request.RequestID, Revision: 1,
		ResolvedArtifacts: []contract.Artifact{artifact},
		Steps:             steps, Grants: grants, Limits: op.Request.Limits, Checks: op.Request.Checks, Retention: retention,
		Estimates: contract.Estimates{DownloadBytes: artifact.SizeBytes, InstallerCostMicros: &zero, Currency: op.Request.Limits.Currency},
		Recovery:  contract.Recovery{Rollback: "remove_new"},
		Launch:    launch,
	}, nil
}
