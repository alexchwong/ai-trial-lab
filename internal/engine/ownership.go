package engine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

const LabelLab = "atl.lab"

var ErrOwnershipJournal = errors.New("engine ownership journal could not be committed")

type PlannedObject struct {
	Kind, Name, Owner, Role, Operation, Step, Creation, ConfigDigest string
	Image, Network                                                   string
	ImageIdentity                                                    string
	Volumes                                                          []string
	ExtraNetworks                                                    []string
	Existing                                                         string
}

type acquisitionOwnerKey struct{}

// WithAcquisitionOwner links a pull to the already-admitted app step.
func WithAcquisitionOwner(ctx context.Context, app, operation, step string) context.Context {
	return context.WithValue(ctx, acquisitionOwnerKey{}, [3]string{app, operation, step})
}

type ObjectPlanReceipt struct{ ID, LabID string }

// ObjectRecorder extends existing lifecycle intents with stable resource
// identities. Engine forms are typed and never pass credentials to it.
type ObjectRecorder interface {
	Begin(context.Context, PlannedObject) (ObjectPlanReceipt, error)
	Observe(context.Context, ObjectPlanReceipt, string) error
	Removed(context.Context, string, string, string) error
	CanStart(context.Context, string) error
	CanChange(context.Context, string, string, string) error
}

func (e Engine) canChangeOwned(ctx context.Context, kind, locator, identity string) error {
	if e.Ownership == nil {
		return nil
	}
	return e.Ownership.CanChange(ctx, kind, locator, identity)
}

func (e Engine) recordImageUse(ctx context.Context, ref, existing string) (ObjectPlanReceipt, error) {
	owner, _ := ctx.Value(acquisitionOwnerKey{}).([3]string)
	if owner[0] == "" {
		owner[0] = "infrastructure"
	}
	digest := sha256.Sum256([]byte(ref))
	return e.Ownership.Begin(ctx, PlannedObject{Kind: "image_ref", Name: ref, Owner: owner[0], Operation: owner[1],
		Step: owner[2], Creation: ref, Existing: existing, ConfigDigest: hex.EncodeToString(digest[:])})
}

// RecordExistingImage protects an independently observed cached reference
// without claiming ATL created it.
func (e Engine) RecordExistingImage(ctx context.Context, ref, identity string) error {
	if e.Ownership == nil {
		return nil
	}
	if identity == "" {
		return ErrOwnershipJournal
	}
	if _, err := e.recordImageUse(ctx, ref, identity); err != nil {
		return fmt.Errorf("%w: %v", ErrOwnershipJournal, err)
	}
	return nil
}

func (e Engine) planObject(ctx context.Context, kind, name string, labels map[string]string, expected any) (ObjectPlanReceipt, map[string]string, error) {
	if e.Ownership == nil {
		return ObjectPlanReceipt{}, labels, nil
	}
	owner := labels[LabelApp]
	if owner == "" || labels[LabelManaged] != "true" {
		return ObjectPlanReceipt{}, nil, errors.New("engine resource creation requires a recorded ATL scope")
	}
	result := maps.Clone(labels)
	claim := result[LabelCreated]
	if kind == "container" {
		claim = result[LabelStep]
		if claim == "" {
			claim = "engine_" + rand.Text()
			result[LabelStep] = claim
		}
	} else if claim == "" {
		claim = rand.Text()
		result[LabelCreated] = claim
	}
	digest, err := objectConfigDigest(expected)
	if err != nil {
		return ObjectPlanReceipt{}, nil, err
	}
	object := PlannedObject{Kind: kind, Name: name, Owner: owner, Role: result[LabelRole],
		Operation: result[LabelOperation], Step: result[LabelStep], Creation: claim, ConfigDigest: digest}
	if spec, ok := expected.(containerOwnershipSpec); ok {
		object.Image, object.ImageIdentity, object.Network = spec.Image, spec.ImageID, spec.Network
		object.ExtraNetworks = spec.ExtraNetworks
		for _, v := range spec.Volumes {
			object.Volumes = append(object.Volumes, v.Name)
		}
	}
	receipt, err := e.Ownership.Begin(ctx, object)
	if err != nil {
		return ObjectPlanReceipt{}, nil, fmt.Errorf("%w: %v", ErrOwnershipJournal, err)
	}
	result[LabelLab] = receipt.LabID
	return receipt, result, nil
}

func (e Engine) observeOwned(ctx context.Context, receipt ObjectPlanReceipt, identity string) error {
	if e.Ownership == nil {
		return nil
	}
	if err := e.Ownership.Observe(ctx, receipt, identity); err != nil {
		return fmt.Errorf("%w: %v", ErrOwnershipJournal, err)
	}
	return nil
}

func (e Engine) observedRemoved(ctx context.Context, kind, locator, identity string) error {
	if e.Ownership == nil {
		return nil
	}
	if err := e.Ownership.Removed(ctx, kind, locator, identity); err != nil {
		return fmt.Errorf("%w: %v", ErrOwnershipJournal, err)
	}
	return nil
}

type containerOwnershipSpec struct {
	Image, ImageID, Network string
	Volumes                 []VolumeMount
	Binds                   []Bind
	ExtraNetworks           []string
	Devices, Ports          []string
	Command                 []string `json:",omitempty"`
	CommandBound            bool     `json:",omitempty"`
	Entrypoint              []string `json:",omitempty"`
	EntrypointBound         bool     `json:",omitempty"`
	WritableRoot            bool
	Worker                  *workerOwnership `json:",omitempty"`
}

type workerOwnership struct {
	AppArmor                         bool
	MemoryBytes, NanoCPUs, PidsLimit int64
}

func objectConfigDigest(expected any) (string, error) {
	body, err := json.Marshal(expected)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(body)
	return hex.EncodeToString(h[:]), nil
}

func (s *containerOwnershipSpec) normalise() {
	for i := range s.Volumes {
		s.Volumes[i].Identity = "" // verified separately against the volume generation receipt
	}
	slices.SortFunc(s.Volumes, func(a, b VolumeMount) int { return strings.Compare(a.Target, b.Target) })
	slices.SortFunc(s.Binds, func(a, b Bind) int { return strings.Compare(a.Target, b.Target) })
	slices.Sort(s.ExtraNetworks)
	slices.Sort(s.Devices)
	slices.Sort(s.Ports)
}

func (e Engine) expectedContainerOwnership(ctx context.Context, s *Spec) (containerOwnershipSpec, error) {
	id, _, err := e.ImageInfo(ctx, s.Image)
	if err != nil || id == "" {
		return containerOwnershipSpec{}, errors.New("container image identity could not be verified")
	}
	var defaults struct {
		Cmd, Entrypoint []string
	}
	out, _, err := e.R.Run(ctx, nil, "image", "inspect", "--format", `{"Cmd":{{json .Config.Cmd}},"Entrypoint":{{json .Config.Entrypoint}}}`, id)
	if err != nil || json.Unmarshal(out, &defaults) != nil {
		return containerOwnershipSpec{}, errors.New("image default command and entrypoint could not be verified")
	}
	command := s.Argv
	if len(command) == 0 {
		command = defaults.Cmd
	}
	shape := containerOwnershipSpec{CommandBound: true, Command: append([]string(nil), command...),
		EntrypointBound: true, Entrypoint: append([]string(nil), defaults.Entrypoint...),
		Image: s.Image, ImageID: id, Network: s.Network, WritableRoot: s.WritableRoot,
		Binds: append([]Bind(nil), s.Binds...), Volumes: append([]VolumeMount(nil), s.Volumes...), ExtraNetworks: append([]string(nil), s.ExtraNetworks...)}
	if s.BuildWorker {
		shape.Worker = &workerOwnership{s.WorkerAppArmor, s.MemoryBytes, s.CPUMillis * 1000000, s.PidsLimit}
	}
	for _, d := range s.Devices {
		shape.Devices = append(shape.Devices, d.Path)
	}
	for _, p := range s.Publish {
		shape.Ports = append(shape.Ports, fmt.Sprintf("127.0.0.1:%d->%d/tcp", p.HostPort, p.ContainerPort))
	}
	shape.normalise()
	return shape, nil
}

// ObservedContainerOwnership verifies the safety policy and computes the
// same identity digest as the recorded create specification.
func ObservedContainerOwnership(c Container) (string, error) {
	return observedContainerOwnership(c, true, true)
}

func observedContainerOwnership(c Container, bindCommand, bindEntrypoint bool) (string, error) {
	shape := containerOwnershipSpec{CommandBound: bindCommand, EntrypointBound: bindEntrypoint, Image: c.ImageRef, ImageID: c.ImageID, Network: c.NetworkMode, WritableRoot: !c.ReadonlyRootfs,
		Devices: append([]string(nil), c.Devices...), Ports: append([]string(nil), c.Ports...)}
	if bindCommand {
		shape.Command = append([]string(nil), c.Command...)
	}
	if bindEntrypoint {
		shape.Entrypoint = append([]string(nil), c.Entrypoint...)
	}
	for _, network := range c.Networks {
		if network != c.NetworkMode {
			shape.ExtraNetworks = append(shape.ExtraNetworks, network)
		}
	}
	for _, m := range c.Mounts {
		switch m.Type {
		case "bind":
			shape.Binds = append(shape.Binds, Bind{Source: m.Source, Target: m.Destination, ReadOnly: !m.RW})
		case "volume":
			shape.Volumes = append(shape.Volumes, VolumeMount{Name: m.Name, Target: m.Destination, ReadOnly: !m.RW})
		}
	}
	expect := Expect{Binds: shape.Binds, Volumes: shape.Volumes, Devices: shape.Devices, Ports: shape.Ports, WritableRoot: shape.WritableRoot}
	if c.Labels[LabelRole] == BuildWorkerRole {
		appArmor, err := verifyWorkerShape(c)
		if err != nil {
			return "", err
		}
		shape.Worker = &workerOwnership{appArmor, c.MemoryBytes, c.NanoCPUs, c.PidsLimit}
	} else if !c.HasBoundedLogs() || len(Verify(c, expect)) != 0 {
		return "", errors.New("container create policy could not be verified")
	}
	shape.normalise()
	return objectConfigDigest(shape)
}

// MatchEstablishedContainerOwnership also accepts earlier shapes for a
// container whose full ID was already committed. Pending creates must use
// ObservedContainerOwnership and prove the command and entrypoint before adopting any ID.
func MatchEstablishedContainerOwnership(c Container, digest string) bool {
	actual, err := ObservedContainerOwnership(c)
	if err != nil || actual == digest {
		return err == nil
	}
	commandOnly, err := observedContainerOwnership(c, true, false)
	if err != nil || commandOnly == digest {
		return err == nil
	}
	legacy, err := observedContainerOwnership(c, false, false)
	return err == nil && legacy == digest
}

func ObservedNetworkOwnership(n NetworkInfo) (string, error) {
	if n.Driver != "bridge" || n.Scope != "local" {
		return "", errors.New("network create policy could not be verified")
	}
	return objectConfigDigest(map[string]any{"internal": n.Internal, "driver": n.Driver})
}

func ObservedVolumeOwnership(v VolumeInfo) (string, error) {
	if v.Driver != "local" || v.Scope != "local" || len(v.Options) != 0 || v.CreatedAt == "" {
		return "", errors.New("volume create policy could not be verified")
	}
	return objectConfigDigest("default-local-volume")
}
