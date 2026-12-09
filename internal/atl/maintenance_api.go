package atl

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/ownership"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

const maintenancePath = "/api/v1/maintenance/lab"
const maintenancePreviewPath = "/api/v1/maintenance/preview"

func knownLabMaintenance(action string) bool {
	switch action {
	case "cleanup_unused", ownership.LegacyCacheAction, "remove_lab", ownership.RetirementRetryAction, "reconnect_lab", "start_new_lab":
		return true
	}
	return false
}

func (l *Lab) labControlPath(path string) bool {
	if !l.safetyStore {
		return false
	}
	if path == maintenancePreviewPath {
		return true
	}
	route, ok := strings.CutPrefix(path, maintenancePath+"/")
	if !ok {
		return false
	}
	action, operation, ok := strings.Cut(route, "/")
	if action == "status" {
		id, control, found := strings.Cut(operation, "/")
		return found && id != "" && (control == "wait" || control == "cancel")
	}
	return ok && knownLabMaintenance(action) && (operation == "preview" || operation == "confirm")
}

func (l *Lab) labMaintenanceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+maintenancePath+"/active", func(w http.ResponseWriter, r *http.Request) {
		m, err := l.S.ActiveMaintenance()
		if err != nil || !knownLabMaintenance(m.Action) {
			writeJSON(w, map[string]string{"state": "idle"})
			return
		}
		l.writeMaintenanceStatus(w, m.ID, http.StatusOK)
	})
	mux.HandleFunc("GET "+maintenancePath+"/legacy-cache", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		images, err := ownership.LegacyCacheInventory(ctx, l.claimEngine(), l.S, l.legacyCacheLocks())
		if err != nil {
			fail(w, &apiError{Code: "maintenance_unverified", Reason: "Legacy image references could not be verified.", HTTP: http.StatusConflict})
			return
		}
		writeJSON(w, images)
	})
	mux.HandleFunc("POST "+maintenancePreviewPath, l.previewMaintenance)
	mux.HandleFunc("POST "+maintenancePath+"/{action}/preview", l.previewMaintenance)
	mux.HandleFunc("POST "+maintenancePath+"/{action}/confirm", l.confirmMaintenance)
	mux.HandleFunc("GET "+maintenancePath+"/status/{id}", func(w http.ResponseWriter, r *http.Request) {
		l.writeMaintenanceStatus(w, r.PathValue("id"), http.StatusOK)
	})
	mux.HandleFunc("POST "+maintenancePath+"/status/{id}/wait", func(w http.ResponseWriter, r *http.Request) {
		l.observeMaintenance(w, r, false)
	})
	mux.HandleFunc("POST "+maintenancePath+"/status/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		l.observeMaintenance(w, r, true)
	})
}

func (l *Lab) observeMaintenance(w http.ResponseWriter, r *http.Request, cancelRemaining bool) {
	if err := decode(r, &struct{}{}); err != nil {
		fail(w, err)
		return
	}
	s := &l.shutdown
	s.mu.Lock()
	defer s.mu.Unlock()
	id := r.PathValue("id")
	if !l.safetyStore || s.closing || s.labWorker || s.maintenance != id {
		fail(w, maintenanceBusy())
		return
	}
	m, err := l.S.Maintenance(id)
	if err != nil {
		fail(w, shutdownAPIError(err))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	switch m.Action {
	case "cleanup_unused":
		err = ownership.ObserveInterruptedCache(ctx, l.claimEngine(), l.S, m)
	case ownership.LegacyCacheAction:
		err = ownership.RunLegacyCache(ctx, l.claimEngine(), l.S, m, true)
	case "remove_lab":
		err = l.observeInterruptedLabCleanup(ctx, m)
	case ownership.RetirementRetryAction:
		var status string
		status, err = ownership.ObserveLabRetirement(ctx, l.claimEngine(), l.S)
		if err == nil && status != "retired" {
			err = store.ErrMaintenanceUnreconciled
		}
	case "start_new_lab":
		err = ownership.ObserveInterruptedFreshLab(ctx, l.claimEngine(), l.S, m)
	case "reconnect_lab":
		err = ownership.ObserveInterruptedReconnect(ctx, l.claimEngine(), l.S, m)
	default:
		err = store.ErrMaintenanceUnreconciled
	}
	if err != nil {
		fail(w, &apiError{Code: "maintenance_unverified", Reason: "The recorded effects still require exact observation. Resources were preserved.", HTTP: http.StatusConflict})
		return
	}
	m, err = l.S.Maintenance(id)
	if err == nil && cancelRemaining && m.State == store.MaintenanceAttention {
		// Keep the observed per-target receipt. The store rejects cancellation
		// while any previously issued daemon effect is still uncertain.
		err = l.S.FinishMaintenance(id, store.MaintenanceCancelled, []byte(m.Result))
		if err == nil {
			m.State = store.MaintenanceCancelled
		}
	}
	if err != nil {
		fail(w, shutdownAPIError(err))
		return
	}
	if m.State == store.MaintenanceSucceeded || m.State == store.MaintenanceCancelled {
		s.maintenance = ""
	}
	l.writeMaintenanceStatus(w, id, http.StatusOK)
}

func (l *Lab) previewMaintenance(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	var request struct {
		Action            string   `json:"action,omitempty"`
		DeleteData        *bool    `json:"delete_data,omitempty"`
		DeleteManagedData *bool    `json:"delete_managed_data,omitempty"`
		LegacyRefs        []string `json:"legacy_image_references,omitempty"`
		Parent            string   `json:"parent,omitempty"`
		StopAttemptID     string   `json:"stop_attempt_id,omitempty"`
		ItemIDs           []string `json:"item_ids,omitempty"`
	}
	if err := decode(r, &request); err != nil {
		fail(w, err)
		return
	}
	if action == "" {
		action = request.Action
	} else if request.Action != "" && request.Action != action {
		fail(w, shutdownAPIError(store.ErrMaintenancePreview))
		return
	}
	if r.URL.Path == maintenancePreviewPath && action == "force_stop" {
		l.writeForcePreview(w, r, request.StopAttemptID, request.ItemIDs)
		return
	}
	if !knownLabMaintenance(action) {
		http.NotFound(w, r)
		return
	}
	if request.DeleteData != nil && request.DeleteManagedData != nil && *request.DeleteData != *request.DeleteManagedData ||
		r.URL.Path == maintenancePreviewPath && action == "remove_lab" && request.DeleteManagedData == nil {
		fail(w, &apiError{Code: "malformed", Reason: "Supply an explicit, consistent delete_managed_data value.", HTTP: http.StatusBadRequest})
		return
	}
	deleteData := request.DeleteManagedData
	if deleteData == nil {
		deleteData = request.DeleteData
	}
	if action == "cleanup_unused" && len(request.LegacyRefs) > 0 {
		action = ownership.LegacyCacheAction
	}
	s := &l.shutdown
	s.mu.Lock()
	defer s.mu.Unlock()
	continuation := request.Parent != "" && s.maintenance == request.Parent &&
		(action == ownership.RetirementRetryAction || action == "remove_lab" || action == "cleanup_unused")
	if s.closing || s.labWorker || (s.maintenance != "" || request.Parent != "") && !continuation {
		fail(w, maintenanceBusy())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	var m store.Maintenance
	var err error
	switch action {
	case "cleanup_unused":
		var claim ownership.Claim
		claim, err = ownership.VerifyEstablished(ctx, l.Eng, l.S)
		if err == nil {
			if continuation {
				m, err = l.S.CreateCacheCleanupRetry(claim.LabID, request.Parent)
			} else {
				m, err = l.S.CreateCacheCleanupPreview(claim.LabID)
			}
		}
	case ownership.LegacyCacheAction:
		m, err = ownership.PreviewLegacyCache(ctx, l.claimEngine(), l.S, request.LegacyRefs, l.legacyCacheLocks())
	case "remove_lab":
		if continuation {
			var p store.LabCleanupPreview
			p, err = l.observeLabCleanupRetry(ctx, request.Parent, deleteData)
			if err == nil {
				var body []byte
				body, err = json.Marshal(p)
				if err == nil {
					m, err = l.S.CreateMaintenancePreview(action, request.Parent, 0, body)
				}
			}
		} else {
			m, _, err = l.previewLabCleanup(ctx, deleteData != nil && *deleteData)
		}
	case ownership.RetirementRetryAction:
		m, err = ownership.PreviewRetirementRetry(ctx, l.claimEngine(), l.S, request.Parent)
	case "reconnect_lab":
		m, _, err = ownership.PreviewReconnect(ctx, l.claimEngine(), l.S)
	case "start_new_lab":
		m, _, err = ownership.PreviewFreshLab(ctx, l.claimEngine(), l.S)
	}
	if err != nil {
		fail(w, &apiError{Code: "maintenance_unverified", Reason: err.Error(), HTTP: http.StatusConflict})
		return
	}
	writeJSON(w, map[string]any{"id": m.ID, "action": m.Action, "digest": m.Digest, "expires_at": m.ExpiresAt, "preview": json.RawMessage(m.Preview)})
}

func (l *Lab) confirmMaintenance(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	if !knownLabMaintenance(action) {
		http.NotFound(w, r)
		return
	}
	var request struct {
		ID                string   `json:"id"`
		Digest            string   `json:"digest"`
		AcknowledgedReset bool     `json:"acknowledged_reset,omitempty"`
		AcknowledgedLoss  []string `json:"acknowledged_loss,omitempty"`
	}
	if err := decode(r, &request); err != nil {
		fail(w, err)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if strings.TrimSpace(key) == "" || len(key) > 128 {
		fail(w, &apiError{Code: "malformed", Reason: "Supply an idempotency key for maintenance confirmation.", HTTP: http.StatusBadRequest})
		return
	}
	m, err := l.S.Maintenance(request.ID)
	if err != nil || (m.Action != action && !(action == "cleanup_unused" && m.Action == ownership.LegacyCacheAction)) || m.Digest != request.Digest {
		fail(w, shutdownAPIError(store.ErrMaintenancePreview))
		return
	}
	action = m.Action
	if action == ownership.LegacyCacheAction {
		if err := ownership.CheckLegacyCacheAcknowledgements(m, request.AcknowledgedLoss); err != nil {
			fail(w, &apiError{Code: "acknowledgement_required", Reason: "Confirm possible permanent loss for each selected image with no remaining alias.", HTTP: http.StatusConflict})
			return
		}
	}
	if m.State != store.MaintenancePreview {
		if _, err := l.S.ConfirmMaintenance(m.ID, request.Digest, key, 0); err != nil {
			fail(w, shutdownAPIError(err))
			return
		}
		l.writeMaintenanceStatus(w, m.ID, http.StatusAccepted)
		return
	}
	s := &l.shutdown
	s.mu.Lock()
	if s.closing || s.maintenance != "" && s.maintenance != m.ID && s.maintenance != m.ParentID || s.maintenance == "" && l.quitBusy() {
		s.mu.Unlock()
		fail(w, maintenanceBusy())
		return
	}
	if action == "reconnect_lab" || action == "start_new_lab" {
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		if action == "reconnect_lab" {
			_, err = ownership.ConfirmReconnect(ctx, l.claimEngine(), l.S, m.ID, request.Digest, key, request.AcknowledgedReset)
		} else {
			_, err = ownership.ConfirmFreshLab(ctx, l.claimEngine(), l.S, m.ID, request.Digest, key)
		}
		cancel()
		if current, readErr := l.S.Maintenance(m.ID); readErr == nil {
			s.maintenance = ""
			if current.State == store.MaintenanceRunning || current.State == store.MaintenanceInterrupted || current.State == store.MaintenanceAttention {
				s.maintenance = current.ID
			}
		}
	} else {
		var admitted store.MaintenanceAdmission
		admitted, err = l.S.ConfirmMaintenance(m.ID, request.Digest, key, 0)
		if err == nil && admitted.Acquired {
			s.maintenance = m.ID
			l.startLabMaintenanceLocked(admitted)
		}
	}
	s.mu.Unlock()
	if err != nil {
		fail(w, shutdownAPIError(err))
		return
	}
	l.writeMaintenanceStatus(w, m.ID, http.StatusAccepted)
}

func (l *Lab) startLabMaintenanceLocked(admitted store.MaintenanceAdmission) {
	s := &l.shutdown
	s.labWorker = true
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		var err error
		switch admitted.Action {
		case "cleanup_unused":
			_, err = ownership.CleanupUnusedImages(l.ctx, l.Eng, l.S, admitted)
		case ownership.LegacyCacheAction:
			err = ownership.RunLegacyCache(l.ctx, l.claimEngine(), l.S, admitted.Maintenance, false)
		case "remove_lab":
			_, err = l.runLabCleanup(l.ctx, admitted)
		case ownership.RetirementRetryAction:
			err = ownership.RunRetirementRetry(l.ctx, l.claimEngine(), l.S, admitted)
		}
		if err != nil {
			l.S.Audit("supervisor", "maintenance.interrupted", admitted.ID, nil)
		}
		current, readErr := l.S.Maintenance(admitted.ID)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.labWorker = false
		if readErr == nil && (current.State == store.MaintenanceSucceeded || current.State == store.MaintenanceCancelled) {
			if s.maintenance == admitted.ID {
				s.maintenance = ""
				if current.State == store.MaintenanceCancelled && admitted.Action == ownership.RetirementRetryAction {
					s.maintenance = admitted.ParentID
				}
			}
		}
	}()
}

func (l *Lab) legacyCacheLocks() []string {
	var refs []string
	for _, digest := range l.OC.Lock.Image.Digests {
		if digest != nil {
			refs = append(refs, l.OC.Lock.Image.Repository+"@"+*digest)
		}
	}
	for _, digest := range l.OC.Search.Infra.SearXNG.Digests {
		refs = append(refs, l.OC.Search.Infra.SearXNG.Repository+"@"+digest)
	}
	return refs
}

func (l *Lab) writeMaintenanceStatus(w http.ResponseWriter, id string, status int) {
	m, err := l.S.Maintenance(id)
	if err != nil || !knownLabMaintenance(m.Action) {
		fail(w, &apiError{Code: "not_found", Reason: "Maintenance attempt was not found.", HTTP: http.StatusNotFound})
		return
	}
	result := map[string]any{"id": m.ID, "action": m.Action, "state": m.State}
	if m.ParentID != "" {
		result["parent"] = m.ParentID
	}
	if json.Valid([]byte(m.Result)) {
		result["result"] = json.RawMessage(m.Result)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	writeJSON(w, result)
}
