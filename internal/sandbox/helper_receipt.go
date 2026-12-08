package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
)

const helperRecordPrefix = "sandbox.helper:"

type helperRecord struct {
	Engine, Container, Image, App, Role, Provider, Operation, Step string
	StopIntent                                                     bool
	Containment                                                    bool
}

func (s *Sandbox) readHelper(name string) (helperRecord, error) {
	if s.Store == nil {
		return s.helpers[name], nil
	}
	value, _, err := s.Store.GetSetting(helperRecordPrefix + name)
	if err != nil || value == "" {
		return helperRecord{}, err
	}
	var record helperRecord
	err = json.Unmarshal([]byte(value), &record)
	return record, err
}

func (s *Sandbox) saveHelper(name string, record helperRecord) error {
	if s.Store == nil {
		if s.helpers == nil {
			s.helpers = map[string]helperRecord{}
		}
		s.helpers[name] = record
		return nil
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return s.Store.SetSetting(helperRecordPrefix+name, string(data), -1)
}

func (s *Sandbox) createRecordedHelper(ctx context.Context, spec *engine.Spec) (string, error) {
	selected, err := s.E.ID(ctx)
	if err != nil {
		return "", err
	}
	image, _, err := s.E.ImageInfo(ctx, spec.Image)
	if err != nil {
		return "", err
	}
	spec.Labels[engine.LabelStep] = "helper_" + rand.Text()
	record := helperRecord{Engine: selected, Image: image, App: spec.Labels[engine.LabelApp],
		Role: spec.Labels[engine.LabelRole], Provider: spec.Labels[engine.LabelProvider],
		Operation: spec.Labels[engine.LabelOperation], Step: spec.Labels[engine.LabelStep]}
	if err := s.saveHelper(spec.Name, record); err != nil {
		return "", err
	}
	id, err := s.E.Create(ctx, spec, "")
	if err != nil {
		return "", err
	}
	record.Container = id
	observed, err := s.E.ContainerState(ctx, id)
	if err != nil || !record.matches(observed) || observed.Name != spec.Name {
		return "", errors.New("helper creation identity could not be observed")
	}
	if err := s.saveHelper(spec.Name, record); err != nil {
		return "", err
	}
	return id, nil
}

func (r helperRecord) matches(c *engine.Container) bool {
	return c != nil && r.Container != "" && c.ID == r.Container && r.Image != "" && c.ImageID == r.Image &&
		c.Labels[engine.LabelManaged] == "true" && c.Labels[engine.LabelApp] == r.App && c.Labels[engine.LabelRole] == r.Role &&
		c.Labels[engine.LabelProvider] == r.Provider && c.Labels[engine.LabelOperation] == r.Operation &&
		r.Step != "" && c.Labels[engine.LabelStep] == r.Step
}

// VerifyRecordedHelper checks a previously observed helper without changing
// it. Shutdown inventory uses it in addition to runtime boundary checks.
func (s *Sandbox) VerifyRecordedHelper(ctx context.Context, c *engine.Container) error {
	s.helperMu.Lock()
	defer s.helperMu.Unlock()
	_, err := s.verifyHelper(ctx, c)
	return err
}

func (s *Sandbox) verifyHelper(ctx context.Context, c *engine.Container) (helperRecord, error) {
	record, err := s.readHelper(c.Name)
	if err != nil {
		return helperRecord{}, err
	}
	if !record.matches(c) {
		return helperRecord{}, fmt.Errorf("helper %s has no matching creation receipt; preserved", c.Name)
	}
	selected, err := s.E.ID(ctx)
	if err != nil || selected != record.Engine {
		return helperRecord{}, errors.New("helper engine differs from its creation receipt")
	}
	return record, nil
}

// removeRecordedHelper checks the full recorded identity before acting. The
// only force-capable path is an explicit revocation of existing helper access.
func (s *Sandbox) removeRecordedHelper(ctx context.Context, c *engine.Container, containment bool) error {
	record, err := s.verifyHelper(ctx, c)
	if err != nil {
		return err
	}
	if !record.StopIntent || containment && !record.Containment {
		record.StopIntent = true
		record.Containment = containment
		if err := s.saveHelper(c.Name, record); err != nil {
			return err
		}
		if containment {
			result, err := s.E.ContainRuntime(ctx, record.Container)
			if s.Store != nil {
				s.Store.Audit("supervisor", "helper.access_containment", c.Name, map[string]string{"outcome": result.Outcome, "signal": result.Signal, "data_consistency": "unverified"})
			}
			if err != nil {
				return err
			}
		} else if _, err := s.E.StopAndObserve(ctx, record.Container); err != nil {
			return err
		}
	}
	if err := s.E.RemoveStopped(ctx, record.Container); err != nil {
		return err
	}
	return s.saveHelper(c.Name, helperRecord{})
}
