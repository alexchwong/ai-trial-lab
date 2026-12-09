package ownership

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

type FreshLabPreview struct {
	PreviousLab string `json:"previous_lab"`
	Engine      string `json:"engine"`
	Root        string `json:"root"`
	Warning     string `json:"warning"`
}

func PreviewFreshLab(ctx context.Context, e engine.Engine, s *store.Store) (store.Maintenance, FreshLabPreview, error) {
	preview, _, _, _, err := observeFreshLab(ctx, e, s)
	if err != nil {
		return store.Maintenance{}, preview, err
	}
	body, err := json.Marshal(preview)
	if err != nil {
		return store.Maintenance{}, preview, err
	}
	m, err := s.CreateMaintenancePreview("start_new_lab", "", 0, body)
	return m, preview, err
}

func observeFreshLab(ctx context.Context, e engine.Engine, s *store.Store) (FreshLabPreview, sidecar, binding, int64, error) {
	var preview FreshLabPreview
	var saved binding
	root, err := canonicalRoot(s.DB.Path())
	if err != nil {
		return preview, sidecar{}, saved, 0, err
	}
	old, err := readIdentity(root, s.DB.Path(), "")
	if err != nil {
		return preview, old, saved, 0, err
	}
	raw, rev, err := s.GetSetting(bindingKey)
	if err != nil {
		return preview, old, saved, rev, err
	}
	if json.Unmarshal([]byte(raw), &saved) != nil || saved.State != "retired" || saved.IdentityDigest != identityDigest(old) {
		return preview, old, saved, rev, errors.New("previous lab retirement could not be verified")
	}
	retirement, err := s.Maintenance(saved.MaintenanceID)
	if err != nil || retirement.Action != "remove_lab" || retirement.State != store.MaintenanceSucceeded {
		return preview, old, saved, rev, errors.New("previous marker retirement could not be verified")
	}
	objects, err := s.OwnedObjects(old.LabID)
	if err != nil {
		return preview, old, saved, rev, err
	}
	for _, o := range objects {
		if o.State != "absent" && o.Provenance != "borrowed" {
			return preview, old, saved, rev, store.ErrMaintenanceUnreconciled
		}
	}
	id, err := e.ID(ctx)
	if err != nil {
		return preview, old, saved, rev, err
	}
	if err := e.RequireUnclaimedEngine(ctx); err != nil {
		return preview, old, saved, rev, err
	}
	preview = FreshLabPreview{PreviousLab: old.LabID, Engine: id, Root: root,
		Warning: "This creates a new lab identity. It keeps prior metadata and credentials, and it creates no replacement application data."}
	return preview, old, saved, rev, nil
}

func ConfirmFreshLab(ctx context.Context, e engine.Engine, s *store.Store, id, digest, key string) (store.Maintenance, error) {
	known, err := s.Maintenance(id)
	if err != nil || known.Action != "start_new_lab" {
		return store.Maintenance{}, store.ErrMaintenancePreview
	}
	m, err := s.ConfirmMaintenance(id, digest, key, 0)
	if err != nil || !m.Acquired {
		return m.Maintenance, err
	}
	preview, old, saved, rev, err := observeFreshLab(ctx, e, s)
	body, encodeErr := json.Marshal(preview)
	if err != nil || encodeErr != nil || string(body) != string(m.Preview) {
		return store.Maintenance{}, errors.Join(err, encodeErr, store.ErrMaintenancePreview,
			s.FinishMaintenance(id, store.MaintenanceCancelled, []byte(`{"reason":"fresh lab evidence changed"}`)))
	}
	archiveName := "lab-identity-retired-" + old.LabID + ".json"
	var prior sidecar
	if err := readMigrationRecord(filepath.Join(preview.Root, archiveName), &prior); err == nil {
		if identityDigest(prior) != identityDigest(old) {
			return store.Maintenance{}, errors.New("archived lab identity does not match retirement")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return store.Maintenance{}, err
	} else if err := publishPrivateRecord(preview.Root, archiveName, old, false); err != nil {
		return store.Maintenance{}, err
	}
	newRecord, err := newIdentity(preview.Root, s.DB.Path(), preview.Engine)
	if err != nil {
		return store.Maintenance{}, err
	}
	if err := s.BeginMaintenanceEffect(id, 0, store.MaintenanceEffect{Kind: "volume", Name: engine.LabOwnerVolume,
		Identity: identityDigest(newRecord), Action: "start_new_lab"}); err != nil {
		return store.Maintenance{}, err
	}
	saved.State, saved.PendingIdentityDigest, saved.MaintenanceID = "fresh_lab_intent", identityDigest(newRecord), id
	if err := writeBinding(s, rev, saved); err != nil {
		return store.Maintenance{}, err
	}
	if err := e.RequireUnclaimedEngine(ctx); err != nil {
		return store.Maintenance{}, err
	}
	if err := publishPrivateRecord(preview.Root, identityFile, newRecord, true); err != nil {
		return store.Maintenance{}, err
	}
	marker, err := e.CreateLabClaim(ctx, newRecord.EngineID, newRecord.LabID, newRecord.Token, newRecord.RootDigest)
	if err != nil {
		return store.Maintenance{}, err
	}
	if err := completeFreshLab(s, id, rev+1, newRecord, marker); err != nil {
		return store.Maintenance{}, err
	}
	return s.Maintenance(id)
}

// ObserveInterruptedFreshLab settles only the exact marker created by an
// approved attempt. An absent or foreign marker never authorizes another create.
func ObserveInterruptedFreshLab(ctx context.Context, e engine.Engine, s *store.Store, m store.Maintenance) error {
	var preview FreshLabPreview
	if m.Action != "start_new_lab" || json.Unmarshal(m.Preview, &preview) != nil {
		return store.ErrMaintenancePreview
	}
	root, err := canonicalRoot(s.DB.Path())
	if err != nil || root != preview.Root || !labUUID.MatchString(preview.PreviousLab) {
		return store.ErrOwnershipChanged
	}
	raw, rev, err := s.GetSetting(bindingKey)
	var pending binding
	if err != nil || json.Unmarshal([]byte(raw), &pending) != nil ||
		pending.State != "fresh_lab_intent" || pending.MaintenanceID != m.ID {
		return store.ErrMaintenanceUnreconciled
	}
	var retired sidecar
	if err := readMigrationRecord(filepath.Join(root, "lab-identity-retired-"+preview.PreviousLab+".json"), &retired); err != nil ||
		retired.LabID != preview.PreviousLab || identityDigest(retired) != pending.IdentityDigest {
		return store.ErrOwnershipChanged
	}
	record, err := readIdentity(root, s.DB.Path(), preview.Engine)
	if err != nil || record.EngineID != preview.Engine || record.LabID == retired.LabID ||
		identityDigest(record) != pending.PendingIdentityDigest {
		return store.ErrOwnershipChanged
	}
	effect, err := s.DB.QueryRow(`SELECT identity FROM lifecycle_effect WHERE maintenance_id=? AND seq=0
AND kind='volume' AND name=? AND effect='start_new_lab' AND state='intent'`, m.ID, engine.LabOwnerVolume)
	if err != nil || effect.Str("identity") != pending.PendingIdentityDigest {
		return store.ErrMaintenanceUnreconciled
	}
	if id, err := e.ID(ctx); err != nil || id != preview.Engine {
		return store.ErrOwnershipChanged
	}
	marker, err := e.VerifyLabClaim(ctx, record.LabID, record.Token, record.RootDigest)
	if err != nil {
		return err
	}
	if id, err := e.ID(ctx); err != nil || id != preview.Engine {
		return store.ErrOwnershipChanged
	}
	return completeFreshLab(s, m.ID, rev, record, marker)
}

func completeFreshLab(s *store.Store, id string, rev int64, record sidecar, marker engine.VolumeInfo) error {
	body, err := json.Marshal(claimResult(record, marker))
	if err != nil {
		return err
	}
	live, err := json.Marshal(binding{State: "established", IdentityDigest: identityDigest(record), CreatedAt: marker.CreatedAt})
	if err != nil {
		return err
	}
	return s.CompleteFreshLab(id, string(live), rev, body)
}
