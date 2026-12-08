package atl

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

const shutdownPath = "/api/v1/maintenance/shutdown"

func maintenanceBusy() *apiError {
	return &apiError{Code: "maintenance_busy", Reason: "A lifecycle maintenance attempt is active. You can read its status while it runs.", HTTP: http.StatusConflict, Retryable: true}
}

func (l *Lab) shutdownControlPath(path string) bool {
	if !l.safetyStore {
		return false
	}
	if path == shutdownPath {
		return true
	}
	if suffix, ok := strings.CutPrefix(path, shutdownPath+"/"); ok {
		id, action, ok := strings.Cut(suffix, "/")
		if !ok || !strings.HasPrefix(id, "mt_") {
			return false
		}
		switch action {
		case "wait", "cancel", "force-preview", "leave":
			return true
		}
		preview, confirm := strings.CutPrefix(action, "force/")
		return confirm && strings.HasPrefix(preview, "mt_") && !strings.Contains(preview, "/")
	}
	return false
}

func (l *Lab) shutdownRoutes(mux *http.ServeMux) {
	l.shutdownForceRoutes(mux)
	mux.HandleFunc("GET "+shutdownPath, func(w http.ResponseWriter, r *http.Request) {
		l.shutdown.mu.Lock()
		id := l.shutdown.maintenance
		l.shutdown.mu.Unlock()
		if id == "" {
			writeJSON(w, map[string]string{"state": "idle"})
			return
		}
		l.writeShutdownStatus(w, id, http.StatusOK)
	})
	mux.HandleFunc("POST "+shutdownPath, func(w http.ResponseWriter, r *http.Request) {
		if err := decode(r, &struct{}{}); err != nil {
			fail(w, err)
			return
		}
		l.requestShutdown(w, r, false)
	})
	mux.HandleFunc("GET "+shutdownPath+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		l.writeShutdownStatus(w, r.PathValue("id"), http.StatusOK)
	})
	mux.HandleFunc("POST "+shutdownPath+"/{id}/wait", func(w http.ResponseWriter, r *http.Request) {
		l.continueShutdown(w, r, false)
	})
	mux.HandleFunc("POST "+shutdownPath+"/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		l.continueShutdown(w, r, true)
	})
	mux.HandleFunc("POST "+shutdownPath+"/{id}/leave", l.leaveShutdown)
}

func (l *Lab) leaveShutdown(w http.ResponseWriter, r *http.Request) {
	var review struct {
		Digest string `json:"digest"`
	}
	if err := decode(r, &review); err != nil {
		fail(w, err)
		return
	}
	id := r.PathValue("id")
	s := &l.shutdown
	s.mu.Lock()
	if s.closing || s.stopping || s.maintenance != id {
		s.mu.Unlock()
		fail(w, maintenanceBusy())
		return
	}
	if err := l.S.RecordShutdownLeave(id, review.Digest); err != nil {
		s.mu.Unlock()
		fail(w, shutdownAPIError(err))
		return
	}
	s.closing, s.leaveRunning = true, true
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, map[string]string{"state": "shutting_down"})
	close(s.quit)
}

func (l *Lab) requestShutdown(w http.ResponseWriter, r *http.Request, quit bool) {
	key := r.Header.Get("Idempotency-Key")
	if strings.TrimSpace(key) == "" || len(key) > 128 {
		fail(w, &apiError{Code: "malformed", Reason: "Supply an idempotency key for the shutdown request.", HTTP: http.StatusBadRequest})
		return
	}
	body, _ := json.Marshal(map[string]bool{"quit": quit})
	s := &l.shutdown
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		fail(w, shuttingDown())
		return
	}
	if s.maintenance == "" && l.quitBusy() {
		s.mu.Unlock()
		fail(w, &apiError{Code: "quit_busy", HTTP: http.StatusConflict, Retryable: true,
			Reason: "AI Trial Lab is still working. Finish or cancel the current task before stopping managed apps."})
		return
	}
	admitted, err := l.S.BeginStopAll(key, body)
	if err != nil {
		s.mu.Unlock()
		fail(w, shutdownAPIError(err))
		return
	}
	if admitted.Acquired {
		s.maintenance = admitted.ID
		l.startShutdownWorkerLocked(admitted.ID, quit, true)
	}
	s.mu.Unlock()
	l.writeShutdownStatus(w, admitted.ID, http.StatusAccepted)
}

func (l *Lab) continueShutdown(w http.ResponseWriter, r *http.Request, cancel bool) {
	if err := decode(r, &struct{}{}); err != nil {
		fail(w, err)
		return
	}
	id := r.PathValue("id")
	s := &l.shutdown
	s.mu.Lock()
	if s.closing || s.maintenance != id || s.stopping {
		s.mu.Unlock()
		fail(w, maintenanceBusy())
		return
	}
	var err error
	if cancel {
		err = l.S.CancelObservedShutdown(id)
		if err == nil {
			s.maintenance = ""
		}
	} else {
		err = l.S.BeginShutdownWait(id)
		if err == nil {
			l.startShutdownWorkerLocked(id, false, false)
		}
	}
	s.mu.Unlock()
	if err != nil {
		fail(w, shutdownAPIError(err))
		return
	}
	l.writeShutdownStatus(w, id, http.StatusAccepted)
}

func shutdownAPIError(err error) error {
	switch {
	case errors.Is(err, store.ErrMaintenanceBusy), errors.Is(err, store.ErrMaintenanceUnreconciled):
		return maintenanceBusy()
	case errors.Is(err, store.ErrMaintenancePreview), errors.Is(err, store.ErrOwnershipChanged):
		return &apiError{Code: "preview_changed", Reason: "The recorded targets could not be verified. Review a fresh preview.", HTTP: http.StatusConflict}
	case errors.Is(err, store.ErrMaintenanceIdempotency):
		return &apiError{Code: "idempotency_conflict", Reason: "The idempotency key belongs to another shutdown request.", HTTP: http.StatusConflict}
	default:
		return err
	}
}

func (l *Lab) writeShutdownStatus(w http.ResponseWriter, id string, status int) {
	m, err := l.S.Maintenance(id)
	if err != nil || m.ID == "" || m.Action != "stop_all" && m.Action != "force_stop" {
		fail(w, &apiError{Code: "not_found", Reason: "Shutdown attempt was not found.", HTTP: http.StatusNotFound})
		return
	}
	body := struct {
		ID           string          `json:"id"`
		State        string          `json:"state"`
		Result       json.RawMessage `json:"result,omitempty"`
		ReviewDigest string          `json:"review_digest,omitempty"`
	}{ID: m.ID, State: m.State}
	if json.Valid([]byte(m.Result)) {
		body.Result = json.RawMessage(m.Result)
	}
	if m.Action == "stop_all" && m.State == store.MaintenanceAttention {
		body.ReviewDigest = contract.Digest([]byte(m.Result))
		var result stopAttemptResult
		if json.Unmarshal(body.Result, &result) == nil {
			for i := range result.Targets {
				observed, _, err := l.S.ShutdownEffect(id, i)
				if err == nil && observed.Outcome == "forced" {
					result.Targets[i].Observed = observed
				}
			}
			if refreshed, err := json.Marshal(result); err == nil {
				body.Result = refreshed
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	writeJSON(w, body)
}

func (l *Lab) startShutdownWorkerLocked(id string, quit, first bool) {
	s := &l.shutdown
	s.stopping = true
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		result, err := l.executeShutdown(l.ctx, id, quit, first)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.stopping = false
		if err != nil {
			l.S.Audit("supervisor", "shutdown.maintenance_interrupted", id, nil)
			if l.ctx.Err() == nil {
				_ = l.finishShutdownAttempt(id, stopAttemptResult{State: store.MaintenanceAttention, Quit: quit,
					Reason: "The shutdown attempt could not be verified. Observe the recorded targets before continuing."})
			}
			return
		}
		if result.State != store.MaintenanceSucceeded {
			return
		}
		s.maintenance = ""
		if result.Quit && !s.closing {
			s.closing = true
			s.infrastructureSettled = true
			close(s.quit)
		}
	}()
}

func (l *Lab) executeShutdown(ctx context.Context, id string, quit, first bool) (stopAttemptResult, error) {
	if first {
		plan, err := l.planShutdown(ctx, quit)
		if err != nil {
			result := stopAttemptResult{State: store.MaintenanceAttention, Quit: quit, Reason: "The complete shutdown inventory could not be verified."}
			return result, l.finishShutdownAttempt(id, result)
		}
		if err := l.S.RecordShutdownPlan(id, plan); err != nil {
			return stopAttemptResult{}, err
		}
		l.freezeShutdownSessions()
	}
	return l.runShutdownAttempt(ctx, id)
}

func (l *Lab) freezeShutdownSessions() {
	l.dmu().Lock()
	for _, display := range l.disp.byID {
		display.ticket = ""
		for ws, cancel := range display.conns {
			cancel()
			ws.abort()
		}
	}
	l.dmu().Unlock()
	l.sessions.mu.Lock()
	for id := range l.sessions.sessions {
		l.Research.EndSession(id)
	}
	l.sessions.mu.Unlock()
}
