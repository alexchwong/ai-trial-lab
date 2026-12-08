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
)

const LabelLab = "atl.lab"

var ErrOwnershipJournal = errors.New("engine ownership journal could not be committed")

type PlannedObject struct {
	Kind, Name, Owner, Role, Operation, Step, Creation, ConfigDigest string
	Image, Network                                                   string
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
	body, err := json.Marshal(expected)
	if err != nil {
		return ObjectPlanReceipt{}, nil, err
	}
	h := sha256.Sum256(body)
	object := PlannedObject{Kind: kind, Name: name, Owner: owner, Role: result[LabelRole],
		Operation: result[LabelOperation], Step: result[LabelStep], Creation: claim, ConfigDigest: hex.EncodeToString(h[:])}
	if spec, ok := expected.(containerOwnershipSpec); ok {
		object.Image, object.Network = spec.Image, spec.Network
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
	Image, Network string
	Volumes        []VolumeMount
	Binds          []Bind
	ExtraNetworks  []string
}
