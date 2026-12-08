package ownership

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

type ReconnectPreview struct {
	LabID, PreviousEngine, ObservedEngine, MarkerCreated string
	Action                                               string
	Objects                                              []ReconnectObservation
}

type ReconnectObservation struct {
	ID, Kind, Locator, Identity, State string
	Revision                           int64
}

var ErrReconnectEvidence = errors.New("lab engine reconnect evidence is incomplete or contradictory")

// PreviewReconnect inspects the selected daemon without mutating it. The
// preview contains only reported identities. The secret remains in the sidecar.
func PreviewReconnect(ctx context.Context, e engine.Engine, s *store.Store) (store.Maintenance, ReconnectPreview, error) {
	preview, err := observeReconnect(ctx, e, s)
	if err != nil {
		return store.Maintenance{}, preview, err
	}
	body, err := json.Marshal(preview)
	if err != nil {
		return store.Maintenance{}, preview, err
	}
	m, err := s.CreateMaintenancePreview("reconnect_lab", "", 0, body)
	return m, preview, err
}

func observeReconnect(ctx context.Context, e engine.Engine, s *store.Store) (ReconnectPreview, error) {
	root, err := canonicalRoot(s.DB.Path())
	if err != nil {
		return ReconnectPreview{}, err
	}
	identity, err := readIdentity(root, s.DB.Path(), "")
	if err != nil {
		return ReconnectPreview{}, err
	}
	raw, _, err := s.GetSetting(bindingKey)
	if err != nil {
		return ReconnectPreview{}, err
	}
	var saved binding
	if json.Unmarshal([]byte(raw), &saved) != nil || saved.State != "established" || saved.IdentityDigest != identityDigest(identity) {
		return ReconnectPreview{}, ErrReconnectEvidence
	}
	selected, err := e.ID(ctx)
	if err != nil {
		return ReconnectPreview{}, err
	}
	p := ReconnectPreview{LabID: identity.LabID, PreviousEngine: identity.EngineID, ObservedEngine: selected}
	marker, err := e.VerifyLabClaim(ctx, identity.LabID, identity.Token, identity.RootDigest)
	missingMarker := errors.Is(err, engine.ErrNotFound)
	if err != nil && !missingMarker {
		return p, ErrReconnectEvidence
	}
	if !missingMarker {
		p.MarkerCreated = marker.CreatedAt
	}
	present, absent, corroborates, err := observeReconnectObjects(ctx, e, s, &p)
	if err != nil {
		return p, err
	}
	if latest, err := e.ID(ctx); err != nil || latest != selected {
		return p, ErrReconnectEvidence
	}
	switch {
	case !missingMarker:
		if present != 0 && absent != 0 {
			return p, ErrReconnectEvidence
		}
		if selected == identity.EngineID && marker.CreatedAt == saved.CreatedAt {
			return p, errors.New("the matching recorded engine is already connected")
		}
		p.Action = "rebind_matching_claim"
	case present == 0:
		p.Action = "acknowledge_engine_reset"
	case absent == 0 && corroborates:
		p.Action = "recreate_proven_claim"
	default:
		return p, ErrReconnectEvidence
	}
	return p, nil
}

func observeReconnectObjects(ctx context.Context, e engine.Engine, s *store.Store, p *ReconnectPreview) (present, absent int, corroborates bool, err error) {
	objects, err := s.OwnedObjects(p.LabID)
	if err != nil {
		return 0, 0, false, err
	}
	known := map[string]map[string]bool{"container": {}, "network": {}, "volume": {}, "image_ref": {}}
	for _, object := range objects {
		// Historical generations have no ownership over a reused locator.
		if object.Kind == "local_path" || object.State == "absent" {
			continue
		}
		if object.EngineID != p.PreviousEngine || object.State == "planned" || object.State == "removing" || object.State == "unresolved" || object.Identity == "" {
			return 0, 0, false, fmt.Errorf("%w: recorded %s %s requires reconciliation", ErrReconnectEvidence, object.Kind, object.Locator)
		}
		state, err := observeEngineObject(ctx, e, object)
		p.Objects = append(p.Objects, ReconnectObservation{ID: object.ID, Kind: object.Kind, Locator: object.Locator,
			Identity: object.Identity, State: state, Revision: object.Revision})
		if err != nil {
			return 0, 0, false, fmt.Errorf("%w: recorded %s %s could not be verified", ErrReconnectEvidence, object.Kind, object.Locator)
		}
		if state == "absent" {
			absent++
			continue
		}
		present++
		key := object.Locator
		if object.Kind == "container" || object.Kind == "network" {
			key = object.Identity
			if object.Creation != "" && (object.Provenance == "created" || object.Provenance == "legacy_verified") {
				corroborates = true
			}
		}
		known[object.Kind][key] = true
	}
	return present, absent, corroborates, detectUnknownObjects(ctx, e, known)
}

func observeEngineObject(ctx context.Context, e engine.Engine, o store.OwnedObject) (string, error) {
	var matches bool
	var err error
	switch o.Kind {
	case "container":
		var c *engine.Container
		c, err = e.ContainerState(ctx, o.Identity)
		matches = c != nil && c.ID == o.Identity && c.Name == o.Locator && c.Labels[engine.LabelManaged] == "true" &&
			(o.Creation == c.Labels[engine.LabelStep] || o.Creation == c.Labels[engine.LabelOperation] || o.Creation == c.Labels[engine.LabelCreated])
	case "network":
		var n engine.NetworkInfo
		n, err = e.InspectNetwork(ctx, o.Identity)
		matches = n.ID == o.Identity && n.Name == o.Locator && n.Labels[engine.LabelManaged] == "true" && n.Labels[engine.LabelCreated] == o.Creation
	case "volume":
		var v engine.VolumeInfo
		v, err = e.InspectVolume(ctx, o.Locator)
		matches = v.Name == o.Locator && v.Identity() == o.Identity && v.Labels[engine.LabelCreated] == o.Creation
	case "image_ref":
		var id string
		id, _, err = e.ImageInfo(ctx, o.Locator)
		matches = id == o.Identity
	default:
		return "unknown", ErrReconnectEvidence
	}
	if errors.Is(err, engine.ErrNotFound) {
		return "absent", nil
	}
	if err != nil || !matches {
		return "unverified_preserved", ErrReconnectEvidence
	}
	return "present", nil
}

func detectUnknownObjects(ctx context.Context, e engine.Engine, known map[string]map[string]bool) error {
	unknown, err := unknownEngineObjects(ctx, e, known)
	if err != nil {
		return err
	}
	if len(unknown) != 0 {
		return fmt.Errorf("%w: an unrecorded ATL-pattern object is preserved", ErrReconnectEvidence)
	}
	return nil
}

func unknownEngineObjects(ctx context.Context, e engine.Engine, known map[string]map[string]bool) ([]string, error) {
	queries := []struct {
		kind string
		args []string
	}{
		{"container", []string{"ps", "-a", "--no-trunc", "--format", `{{.ID}}|{{.Names}}|{{.Label "atl.managed"}}`}},
		{"network", []string{"network", "ls", "--no-trunc", "--format", `{{.ID}}|{{.Name}}`}},
		{"volume", []string{"volume", "ls", "--format", `{{.Name}}`}},
		{"image_ref", []string{"image", "ls", "--all", "--digests", "--format", `{{.Repository}}|{{.Tag}}|{{.Digest}}`}},
	}
	var unknown []string
	for _, query := range queries {
		out, _, err := e.R.Run(ctx, nil, query.args...)
		if err != nil {
			return nil, ErrReconnectEvidence
		}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if line == "" {
				continue
			}
			fields := strings.Split(line, "|")
			if !knownInventoryRow(query.kind, fields, known[query.kind]) {
				name := fields[0]
				if len(fields) >= 2 {
					switch query.kind {
					case "container", "network":
						name = fields[1]
					case "image_ref":
						name += ":" + fields[1]
					}
				}
				unknown = append(unknown, query.kind+" "+name)
			}
		}
	}
	slices.Sort(unknown)
	return unknown, nil
}

func knownInventoryRow(kind string, fields []string, known map[string]bool) bool {
	switch kind {
	case "container":
		return len(fields) == 3 && (known[fields[0]] || !strings.HasPrefix(fields[1], "atl_") && fields[2] != "true")
	case "network":
		return len(fields) == 2 && (known[fields[0]] || !strings.HasPrefix(fields[1], "atl_"))
	case "volume":
		return len(fields) == 1 && (!strings.HasPrefix(fields[0], "atl_") || fields[0] == engine.LabOwnerVolume || known[fields[0]])
	case "image_ref":
		return len(fields) == 3 && (!strings.HasPrefix(fields[0], "atl/") || known[fields[0]+":"+fields[1]] || known[fields[0]+"@"+fields[2]])
	}
	return false
}

// ConfirmReconnect consumes the exact preview and re-observes its inventory.
// Reset explicitly acknowledges missing records. No path touches the old engine.
func ConfirmReconnect(ctx context.Context, e engine.Engine, s *store.Store, id, digest, key string, acknowledgeReset bool) (store.Maintenance, error) {
	m, err := s.Maintenance(id)
	if err != nil {
		return store.Maintenance{}, err
	}
	var approved ReconnectPreview
	if m.Action != "reconnect_lab" || json.Unmarshal(m.Preview, &approved) != nil ||
		approved.Action == "acknowledge_engine_reset" && !acknowledgeReset {
		return store.Maintenance{}, store.ErrMaintenancePreview
	}
	confirmed, err := s.ConfirmMaintenance(id, digest, key, 0)
	if err != nil || !confirmed.Acquired {
		return confirmed.Maintenance, err
	}
	observed, err := observeReconnect(ctx, e, s)
	body, encodeErr := json.Marshal(observed)
	if err != nil || encodeErr != nil || string(body) != string(m.Preview) {
		failure := s.FinishMaintenance(id, store.MaintenanceCancelled, []byte(`{"reason":"engine evidence changed before reconnect"}`))
		return store.Maintenance{}, errors.Join(ErrReconnectEvidence, err, encodeErr, failure)
	}
	root, err := canonicalRoot(s.DB.Path())
	if err != nil {
		return store.Maintenance{}, err
	}
	original, err := readIdentity(root, s.DB.Path(), observed.PreviousEngine)
	if err != nil {
		return store.Maintenance{}, err
	}
	raw, rev, err := s.GetSetting(bindingKey)
	if err != nil {
		return store.Maintenance{}, err
	}
	var saved binding
	if json.Unmarshal([]byte(raw), &saved) != nil || saved.State != "established" || saved.IdentityDigest != identityDigest(original) {
		return store.Maintenance{}, ErrReconnectEvidence
	}
	next := original
	next.EngineID = observed.ObservedEngine
	if err := s.BeginMaintenanceEffect(id, 0, store.MaintenanceEffect{Kind: "volume", Name: engine.LabOwnerVolume,
		Identity: identityDigest(original), Action: "reconnect"}); err != nil {
		return store.Maintenance{}, err
	}
	saved.State, saved.PendingIdentityDigest, saved.MaintenanceID = "rebind_intent", identityDigest(next), id
	if err := writeBinding(s, rev, saved); err != nil {
		return store.Maintenance{}, err
	}
	var marker engine.VolumeInfo
	if observed.Action == "rebind_matching_claim" {
		marker, err = verifyMarker(ctx, e, next)
		if err == nil && marker.CreatedAt != observed.MarkerCreated {
			err = ErrReconnectEvidence
		}
	} else {
		if _, inspectErr := e.InspectVolume(ctx, engine.LabOwnerVolume); !errors.Is(inspectErr, engine.ErrNotFound) {
			return store.Maintenance{}, ErrReconnectEvidence
		}
		marker, err = e.CreateLabClaim(ctx, next.EngineID, next.LabID, next.Token, next.RootDigest)
	}
	if err != nil {
		return store.Maintenance{}, err
	}
	return finishReconnect(s, id, root, next, observed, marker, rev+1, body)
}

// ObserveInterruptedReconnect can only complete a previously confirmed effect
// backed by an already-present marker. It never reissues marker creation.
func ObserveInterruptedReconnect(ctx context.Context, e engine.Engine, s *store.Store, m store.Maintenance) error {
	var approved ReconnectPreview
	if m.Action != "reconnect_lab" || m.State != store.MaintenanceRunning || json.Unmarshal(m.Preview, &approved) != nil {
		return ErrReconnectEvidence
	}
	root, err := canonicalRoot(s.DB.Path())
	if err != nil {
		return err
	}
	identity, err := readIdentity(root, s.DB.Path(), "")
	if err != nil || identity.LabID != approved.LabID {
		return ErrReconnectEvidence
	}
	previous, next := identity, identity
	previous.EngineID, next.EngineID = approved.PreviousEngine, approved.ObservedEngine
	if identity != previous && identity != next {
		return ErrReconnectEvidence
	}
	raw, rev, err := s.GetSetting(bindingKey)
	var saved binding
	if err != nil || json.Unmarshal([]byte(raw), &saved) != nil || saved.State != "rebind_intent" ||
		saved.MaintenanceID != m.ID || saved.IdentityDigest != identityDigest(previous) || saved.PendingIdentityDigest != identityDigest(next) {
		return ErrReconnectEvidence
	}
	effect, err := s.DB.QueryRow(`SELECT name,identity,state FROM lifecycle_effect WHERE maintenance_id=? AND seq=0 AND effect='reconnect'`, m.ID)
	if err != nil || effect.Str("name") != engine.LabOwnerVolume || effect.Str("identity") != saved.IdentityDigest || effect.Str("state") != "intent" {
		return ErrReconnectEvidence
	}
	observed := approved
	observed.Objects = nil
	if _, _, _, err := observeReconnectObjects(ctx, e, s, &observed); err != nil || !slices.Equal(approved.Objects, observed.Objects) {
		return errors.Join(ErrReconnectEvidence, err)
	}
	marker, err := verifyMarker(ctx, e, next)
	if err != nil || approved.Action == "rebind_matching_claim" && marker.CreatedAt != approved.MarkerCreated {
		return errors.Join(ErrReconnectEvidence, err)
	}
	_, err = finishReconnect(s, m.ID, root, next, approved, marker, rev, m.Preview)
	return err
}

func finishReconnect(s *store.Store, id, root string, next sidecar, observed ReconnectPreview, marker engine.VolumeInfo, bindingRevision int64, body []byte) (store.Maintenance, error) {
	if err := publishPrivateRecord(root, identityFile, next, true); err != nil {
		return store.Maintenance{}, err
	}
	verified, err := readIdentity(root, s.DB.Path(), next.EngineID)
	if err != nil || identityDigest(next) != identityDigest(verified) {
		return store.Maintenance{}, ErrReconnectEvidence
	}
	objects := make([]store.ReconnectObject, 0, len(observed.Objects))
	for _, o := range observed.Objects {
		objects = append(objects, store.ReconnectObject{ID: o.ID, Identity: o.Identity, State: o.State, Revision: o.Revision})
	}
	established, err := json.Marshal(binding{IdentityDigest: identityDigest(next), State: "established", CreatedAt: marker.CreatedAt})
	if err != nil {
		return store.Maintenance{}, err
	}
	if err := s.FinishEngineReconnect(id, next.LabID, observed.PreviousEngine, next.EngineID, string(established), bindingRevision, objects, body); err != nil {
		return store.Maintenance{}, err
	}
	return s.Maintenance(id)
}
