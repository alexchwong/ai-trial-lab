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

func knownLabMaintenance(action string) bool {
	switch action {
	case "cleanup_unused", "remove_lab", "reconnect_lab", "start_new_lab":
		return true
	}
	return false
}

func (l *Lab) labControlPath(path string) bool {
	if !l.safetyStore {
		return false
	}
	route, ok := strings.CutPrefix(path, maintenancePath+"/")
	if !ok {
		return false
	}
	action, operation, ok := strings.Cut(route, "/")
	return ok && knownLabMaintenance(action) && (operation == "preview" || operation == "confirm")
}

func (l *Lab) labMaintenanceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST "+maintenancePath+"/{action}/preview", l.previewMaintenance)
	mux.HandleFunc("POST "+maintenancePath+"/{action}/confirm", l.confirmMaintenance)
	mux.HandleFunc("GET "+maintenancePath+"/status/{id}", func(w http.ResponseWriter, r *http.Request) {
		l.writeMaintenanceStatus(w, r.PathValue("id"), http.StatusOK)
	})
}

func (l *Lab) previewMaintenance(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	if !knownLabMaintenance(action) {
		http.NotFound(w, r)
		return
	}
	var request struct {
		DeleteData bool `json:"delete_data,omitempty"`
	}
	if err := decode(r, &request); err != nil {
		fail(w, err)
		return
	}
	s := &l.shutdown
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.maintenance != "" {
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
			m, err = l.S.CreateCacheCleanupPreview(claim.LabID)
		}
	case "remove_lab":
		m, _, err = l.previewLabCleanup(ctx, request.DeleteData)
	case "reconnect_lab":
		m, _, err = ownership.PreviewReconnect(ctx, l.claimEngine(), l.S)
	case "start_new_lab":
		m, _, err = ownership.PreviewFreshLab(ctx, l.claimEngine(), l.S)
	}
	if err != nil {
		fail(w, &apiError{Code: "maintenance_unverified", Reason: err.Error(), HTTP: http.StatusConflict})
		return
	}
	writeJSON(w, map[string]any{"id": m.ID, "digest": m.Digest, "expires_at": m.ExpiresAt, "preview": json.RawMessage(m.Preview)})
}

func (l *Lab) confirmMaintenance(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	if !knownLabMaintenance(action) {
		http.NotFound(w, r)
		return
	}
	var request struct {
		ID                string `json:"id"`
		Digest            string `json:"digest"`
		AcknowledgedReset bool   `json:"acknowledged_reset,omitempty"`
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
	if err != nil || m.Action != action || m.Digest != request.Digest {
		fail(w, shutdownAPIError(store.ErrMaintenancePreview))
		return
	}
	s := &l.shutdown
	s.mu.Lock()
	if s.closing || s.maintenance != "" && s.maintenance != m.ID || s.maintenance == "" && l.quitBusy() {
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
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		var err error
		switch admitted.Action {
		case "cleanup_unused":
			_, err = ownership.CleanupUnusedImages(l.ctx, l.Eng, l.S, admitted)
		case "remove_lab":
			_, err = l.runLabCleanup(l.ctx, admitted)
		}
		if err != nil {
			l.S.Audit("supervisor", "maintenance.interrupted", admitted.ID, nil)
		}
		current, readErr := l.S.Maintenance(admitted.ID)
		if readErr == nil && (current.State == store.MaintenanceSucceeded || current.State == store.MaintenanceCancelled) {
			s.mu.Lock()
			if s.maintenance == admitted.ID {
				s.maintenance = ""
			}
			s.mu.Unlock()
		}
	}()
}

func (l *Lab) writeMaintenanceStatus(w http.ResponseWriter, id string, status int) {
	m, err := l.S.Maintenance(id)
	if err != nil || !knownLabMaintenance(m.Action) {
		fail(w, &apiError{Code: "not_found", Reason: "Maintenance attempt was not found.", HTTP: http.StatusNotFound})
		return
	}
	result := map[string]any{"id": m.ID, "action": m.Action, "state": m.State}
	if json.Valid([]byte(m.Result)) {
		result["result"] = json.RawMessage(m.Result)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	writeJSON(w, result)
}
