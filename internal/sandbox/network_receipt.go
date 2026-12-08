package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
)

var ErrUnverifiedNetwork = errors.New("network has no matching creation receipt; preserved")

const networkRecordPrefix = "sandbox.network:"

type appNetworkRecord struct{ Engine, ID, Claim string }

func (s *Sandbox) readNetworkRecord(name string) (appNetworkRecord, error) {
	if s.Store == nil {
		return s.networks[name], nil
	}
	raw, _, err := s.Store.GetSetting(networkRecordPrefix + name)
	if err != nil || raw == "" {
		return appNetworkRecord{}, err
	}
	var record appNetworkRecord
	err = json.Unmarshal([]byte(raw), &record)
	return record, err
}

func (s *Sandbox) saveNetworkRecord(name string, record appNetworkRecord) error {
	if s.Store == nil {
		if s.networks == nil {
			s.networks = map[string]appNetworkRecord{}
		}
		s.networks[name] = record
		return nil
	}
	body, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return s.Store.SetSetting(networkRecordPrefix+name, string(body), -1)
}

func (s *Sandbox) ensureRecordedAppNetwork(ctx context.Context, app string) error {
	name := AppNetwork(app)
	record, err := s.readNetworkRecord(name)
	if err != nil {
		return err
	}
	current, err := s.E.InspectNetwork(ctx, name)
	if err != nil && !errors.Is(err, engine.ErrNotFound) {
		return err
	}
	labels := map[string]string{engine.LabelManaged: "true", engine.LabelApp: app}
	if err == nil && record.Claim == "" {
		// Existing installations can use their compatible legacy network.
		// This does not confer deletion authority.
		return s.E.EnsureNetwork(ctx, name, true, labels)
	}
	selected, engineErr := s.E.ID(ctx)
	if engineErr != nil {
		return engineErr
	}
	if record.Claim != "" {
		if err != nil || selected != record.Engine || !record.matches(current, app) {
			return ErrUnverifiedNetwork
		}
		if record.ID != "" {
			return nil
		}
		record.ID = current.ID
		return s.saveNetworkRecord(name, record)
	}
	record = appNetworkRecord{Engine: selected, Claim: rand.Text()}
	if err := s.saveNetworkRecord(name, record); err != nil {
		return err
	}
	labels[engine.LabelCreated] = record.Claim
	if err := s.E.EnsureNetwork(ctx, name, true, labels); err != nil {
		return err
	}
	current, err = s.E.InspectNetwork(ctx, name)
	if err != nil || !record.matches(current, app) {
		return ErrUnverifiedNetwork
	}
	record.ID = current.ID
	return s.saveNetworkRecord(name, record)
}

func (r appNetworkRecord) matches(n engine.NetworkInfo, app string) bool {
	return r.Claim != "" && (r.ID == "" || r.ID == n.ID) && n.Name == AppNetwork(app) &&
		n.Driver == "bridge" && n.Scope == "local" && n.Internal && n.Labels[engine.LabelCreated] == r.Claim &&
		n.Labels[engine.LabelApp] == app && n.Labels[engine.LabelManaged] == "true"
}

func (s *Sandbox) AppNetworkIdentity(ctx context.Context, app string) (string, error) {
	s.networkMu.Lock()
	defer s.networkMu.Unlock()
	return s.appNetworkIdentity(ctx, app)
}

func (s *Sandbox) appNetworkIdentity(ctx context.Context, app string) (string, error) {
	name := AppNetwork(app)
	net, err := s.E.InspectNetwork(ctx, name)
	if err != nil {
		return "", err
	}
	record, err := s.readNetworkRecord(name)
	if err != nil {
		return "", err
	}
	if record.ID == "" || !record.matches(net, app) {
		return "", ErrUnverifiedNetwork
	}
	selected, err := s.E.ID(ctx)
	if err != nil {
		return "", err
	}
	if record.Engine != selected {
		return "", ErrUnverifiedNetwork
	}
	return record.ID, nil
}

// RemoveAppNetwork requires the previewed ID and the durable creation receipt.
func (s *Sandbox) RemoveAppNetwork(ctx context.Context, app, expected string) error {
	s.networkMu.Lock()
	defer s.networkMu.Unlock()
	current, err := s.appNetworkIdentity(ctx, app)
	if err != nil && !errors.Is(err, engine.ErrNotFound) {
		return err
	}
	if err == nil && current != expected {
		return ErrUnverifiedNetwork
	}
	name := AppNetwork(app)
	record, err := s.readNetworkRecord(name)
	if err != nil {
		return err
	}
	if record.ID == "" || record.ID != expected {
		return ErrUnverifiedNetwork
	}
	if current != "" {
		removeErr := s.E.RemoveNetworkID(ctx, current)
		_, observeErr := s.E.InspectNetwork(ctx, current)
		if !errors.Is(observeErr, engine.ErrNotFound) {
			return errors.Join(removeErr, observeErr, errors.New("network removal could not be verified"))
		}
	}
	return s.saveNetworkRecord(name, appNetworkRecord{})
}
