package atl

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

const shutdownForceWarning = "Force stop can lose unsaved changes or damage application data. ATL cannot verify that the app has finished saving."

func (l *Lab) shutdownForceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST "+shutdownPath+"/{id}/force-preview", l.previewShutdownForce)
	mux.HandleFunc("POST "+shutdownPath+"/{id}/force/{preview}", l.confirmShutdownForce)
}

func (l *Lab) previewShutdownForce(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Targets []string `json:"targets"`
	}
	if err := decode(r, &request); err != nil {
		fail(w, err)
		return
	}
	l.writeForcePreview(w, r, r.PathValue("id"), request.Targets)
}

func (l *Lab) writeForcePreview(w http.ResponseWriter, r *http.Request, id string, targets []string) {
	s := &l.shutdown
	s.mu.Lock()
	if s.closing || s.stopping || s.maintenance != id {
		s.mu.Unlock()
		fail(w, maintenanceBusy())
		return
	}
	defer s.mu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	preview, err := l.observeForceTargets(ctx, id, targets)
	if err != nil {
		fail(w, shutdownAPIError(err))
		return
	}
	body, err := json.Marshal(preview)
	if err != nil {
		fail(w, err)
		return
	}
	m, err := l.S.CreateMaintenancePreview("force_stop", id, 0, body)
	if err != nil {
		fail(w, shutdownAPIError(err))
		return
	}
	writeJSON(w, map[string]any{"id": m.ID, "digest": m.Digest, "expires_at": m.ExpiresAt, "preview": preview})
}

func (l *Lab) confirmShutdownForce(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Digest string `json:"digest"`
	}
	if err := decode(r, &request); err != nil {
		fail(w, err)
		return
	}
	id, previewID := r.PathValue("id"), r.PathValue("preview")
	key := r.Header.Get("Idempotency-Key")
	if strings.TrimSpace(key) == "" || len(key) > 128 {
		fail(w, &apiError{Code: "malformed", Reason: "Supply an idempotency key for Force stop.", HTTP: http.StatusBadRequest})
		return
	}
	m, err := l.S.Maintenance(previewID)
	if err != nil || m.ParentID != id || m.Action != "force_stop" {
		fail(w, shutdownAPIError(store.ErrMaintenancePreview))
		return
	}
	s := &l.shutdown
	s.mu.Lock()
	if s.closing || s.maintenance != id {
		s.mu.Unlock()
		fail(w, maintenanceBusy())
		return
	}
	admitted, err := l.S.ConfirmMaintenance(previewID, request.Digest, key, 0)
	if err == nil && admitted.Acquired {
		s.stopping = true
		s.workers.Add(1)
		go func() {
			defer s.workers.Done()
			err := l.runShutdownForce(l.ctx, admitted.Maintenance)
			s.mu.Lock()
			defer s.mu.Unlock()
			s.stopping = false
			if err != nil {
				l.S.Audit("supervisor", "shutdown.force_interrupted", previewID, nil)
			}
		}()
	}
	s.mu.Unlock()
	if err != nil {
		fail(w, shutdownAPIError(err))
		return
	}
	l.writeShutdownStatus(w, previewID, http.StatusAccepted)
}

func (l *Lab) observeForceTargets(ctx context.Context, id string, identities []string) (store.ShutdownForcePreview, error) {
	preview := store.ShutdownForcePreview{Parent: id, Warning: shutdownForceWarning, Targets: []store.ShutdownForceTarget{}}
	if len(identities) == 0 {
		return preview, store.ErrMaintenancePreview
	}
	plan, err := l.S.ShutdownPlan(id)
	if err != nil {
		return preview, err
	}
	m, err := l.S.Maintenance(id)
	if err != nil || m.State != store.MaintenanceAttention {
		return preview, store.ErrMaintenanceBusy
	}
	if err := l.verifyShutdownInventory(ctx, plan, false); err != nil {
		return preview, store.ErrOwnershipChanged
	}
	objects, err := l.S.OwnedObjects(plan.Lab)
	if err != nil {
		return preview, err
	}
	byID := make(map[string]store.OwnedObject, len(objects))
	for _, object := range objects {
		byID[object.ID] = object
	}
	for i, t := range plan.Targets {
		if !slices.Contains(identities, t.Identity) {
			continue
		}
		object := byID[t.ObjectID]
		prior, ok, err := l.S.ShutdownEffect(id, i)
		if err != nil || !ok || prior.Outcome != "stop_incomplete" || object.Identity != t.Identity || object.EngineID != plan.Engine ||
			object.State != "present" || object.Provenance != "created" && object.Provenance != "legacy_verified" {
			return preview, store.ErrMaintenancePreview
		}
		c, err := l.Eng.ContainerState(ctx, t.Identity)
		if err != nil || c.ID != t.Identity || c.Name != t.Name || !c.Running || c.Labels[engine.LabelManaged] != "true" {
			return preview, store.ErrOwnershipChanged
		}
		storage := []string{}
		for _, mount := range c.Mounts {
			if mount.RW && (mount.Type == "bind" || mount.Type == "volume") {
				name := mount.Source
				if mount.Type == "volume" {
					name = mount.Name
				}
				storage = append(storage, name)
			}
		}
		slices.Sort(storage)
		preview.Targets = append(preview.Targets, store.ShutdownForceTarget{Position: i, ObjectID: object.ID, Identity: t.Identity,
			Name: t.Name, Revision: object.Revision, Storage: storage})
	}
	if len(preview.Targets) != len(identities) {
		return preview, store.ErrMaintenancePreview
	}
	return preview, nil
}

func (l *Lab) runShutdownForce(ctx context.Context, m store.Maintenance) error {
	var signed store.ShutdownForcePreview
	if err := json.Unmarshal(m.Preview, &signed); err != nil || signed.Parent != m.ParentID || len(signed.Targets) == 0 {
		return store.ErrMaintenancePreview
	}
	ids := make([]string, 0, len(signed.Targets))
	for _, target := range signed.Targets {
		ids = append(ids, target.Identity)
	}
	current, err := l.observeForceTargets(ctx, m.ParentID, ids)
	body, encodeErr := json.Marshal(current)
	if err != nil || encodeErr != nil || string(body) != string(m.Preview) {
		journalErr := l.S.FinishMaintenance(m.ID, store.MaintenanceCancelled, []byte(`{"reason":"Force stop target changed; review a new preview."}`))
		return errors.Join(store.ErrMaintenancePreview, err, encodeErr, journalErr)
	}
	result := stopAttemptResult{State: store.MaintenanceSucceeded}
	for n, target := range signed.Targets {
		check, err := l.observeForceTargets(ctx, m.ParentID, []string{target.Identity})
		if err != nil || len(check.Targets) != 1 || check.Targets[0].Revision != target.Revision ||
			!slices.Equal(check.Targets[0].Storage, target.Storage) {
			result.State, result.Reason = store.MaintenanceCancelled, "A Force stop target changed; review a new preview."
			return l.finishShutdownAttempt(m.ID, result)
		}
		if err := l.S.BeginShutdownForceSignal(m.ID, n, target); err != nil {
			return err
		}
		stop, err := l.Eng.ForceStop(ctx, target.Identity)
		observed := store.ShutdownObservation{Outcome: stop.Outcome, Signal: stop.Signal}
		if stop.Signal == "SIGKILL" {
			observed.DataConsistency = "unverified"
		}
		if journalErr := l.S.ObserveShutdownForce(m.ID, n, target, observed); journalErr != nil {
			return journalErr
		}
		result.Targets = append(result.Targets, stopAttemptTarget{Identity: target.Identity, Name: target.Name, Observed: observed})
		if err != nil {
			result.State = store.MaintenanceAttention
			break
		}
	}
	return l.finishShutdownAttempt(m.ID, result)
}
