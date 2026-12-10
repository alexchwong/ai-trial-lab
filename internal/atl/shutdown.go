package atl

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/ownership"
)

const ClosingMessage = "AI Trial Lab is closing. Please wait a moment, then open it again."

type shutdownState struct {
	mu                    sync.Mutex
	closing               bool
	leaveRunning          bool
	preparingLeave        bool
	leaveChecked          bool
	leaveReview           leaveReview
	osShutdown            bool
	infrastructureSettled bool
	effects               int
	quit                  chan struct{}
	workers               sync.WaitGroup
	drain                 sync.Once
	attempt               sync.Mutex
	maintenance           string
	stopping              bool
	labWorker             bool
}

func shuttingDown() *apiError {
	return &apiError{Code: "shutting_down", Reason: ClosingMessage, HTTP: http.StatusConflict}
}

// beginEffect covers request work and the interval before it hands off to a
// tracked worker. The same lock serializes admission with Quit.
func (l *Lab) beginEffect() (func(), error) {
	s := &l.shutdown
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return nil, shuttingDown()
	}
	if s.maintenance != "" || s.preparingLeave {
		return nil, maintenanceBusy()
	}
	if l.buildIdentity.Disposition == "safety_rollout_candidate" {
		ctx, cancel := context.WithTimeout(l.ctx, 5*time.Second)
		_, err := ownership.VerifyEstablished(ctx, l.claimEngine(), l.S)
		cancel()
		if err != nil {
			return nil, &apiError{Code: "lab_engine_conflict", Reason: "The recorded engine connection must be reconciled before changing the lab.", HTTP: http.StatusConflict}
		}
	}
	s.effects++
	return func() {
		s.mu.Lock()
		s.effects--
		s.mu.Unlock()
	}, nil
}

// startSessionWorker registers a transient stream before shutdown can wait.
// A passive stream can be closed during Quit and does not make ATL busy.
func (l *Lab) startSessionWorker() bool {
	s := &l.shutdown
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.maintenance != "" || s.preparingLeave {
		return false
	}
	s.workers.Add(1)
	return true
}

func (l *Lab) quit(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Mode   string `json:"mode,omitempty"`
		Review string `json:"review,omitempty"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, err)
		return
	}
	if body.Mode != "" && body.Mode != "stop_all" && body.Mode != "leave_running" || body.Review != "" && body.Mode != "leave_running" {
		fail(w, &apiError{Code: "malformed", Reason: "unknown Quit mode", HTTP: http.StatusBadRequest})
		return
	}
	if l.safetyStore && body.Mode != "leave_running" {
		l.requestShutdown(w, r, true)
		return
	}
	if l.safetyStore {
		l.quitLeavingApps(w, r, body.Review)
		return
	}

	s := &l.shutdown
	s.mu.Lock()
	first := !s.closing
	if s.maintenance != "" {
		s.mu.Unlock()
		fail(w, maintenanceBusy())
		return
	}
	if first && l.quitBusy() {
		s.mu.Unlock()
		fail(w, &apiError{Code: "quit_busy", HTTP: http.StatusConflict, Retryable: true,
			Reason: "AI Trial Lab is still working. Finish or cancel the current task before quitting."})
		return
	}
	leave := body.Mode == "leave_running"
	if !first && leave != s.leaveRunning {
		s.mu.Unlock()
		fail(w, shuttingDown())
		return
	}
	if first && leave {
		if err := l.S.SetSetting("shutdown.receipt", `{"mode":"leave_running","state":"accepted","stopped_all":false}`, -1); err != nil {
			s.mu.Unlock()
			fail(w, err)
			return
		}
	}
	s.leaveRunning = leave
	s.closing = true
	s.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, map[string]string{"state": "shutting_down"})
	if first {
		close(s.quit)
	}
}

// observeLeaveSurvivors reports the exact inventory after session cleanup.
func (l *Lab) observeLeaveSurvivors(ctx context.Context) (string, []map[string]string) {
	observe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	plan, err := l.planShutdown(observe, false)
	if err != nil {
		return "unverified", nil
	}
	status := "observed"
	survivors := make([]map[string]string, 0, len(plan.Targets))
	for _, target := range plan.Targets {
		c, err := l.Eng.ContainerState(observe, target.Identity)
		if errors.Is(err, engine.ErrNotFound) {
			continue
		}
		if err != nil || c.ID != target.Identity || c.Name != target.Name {
			status = "partial"
			continue
		}
		if c.Running {
			survivors = append(survivors, map[string]string{"identity": c.ID, "name": c.Name})
		}
	}
	return status, survivors
}

// quitBusy is called with admission locked. These counts represent work in
// memory, so a saved draft or interrupted operation does not block Quit.
func (l *Lab) quitBusy() bool {
	a := l.acts()
	a.mu.Lock()
	active := len(a.active)
	a.mu.Unlock()
	l.mu.RLock()
	booting := l.boot.State == "running" || l.sharedBusy
	l.mu.RUnlock()
	return l.shutdown.effects != 0 || active != 0 || booting || l.Ops.Busy()
}

func (l *Lab) stopAdmissions() {
	l.shutdown.mu.Lock()
	l.shutdown.closing = true
	l.shutdown.mu.Unlock()
	l.cancel()
}

func (l *Lab) drainWork() {
	l.shutdown.drain.Do(func() {
		l.Ops.Close()
		l.drainSessions()
		l.acts().shutdown()
	})
}

func (l *Lab) drainSessions() {
	// The signal gets its normal observation window plus a bounded final
	// readback. A parent deadline equal to the grace window cuts that short.
	ctx, cancel := context.WithTimeout(context.Background(), engine.StopObservationWindow+5*time.Second)
	defer cancel()
	l.sessions.mu.Lock()
	for id := range l.sessions.sessions {
		l.Research.EndSession(id)
	}
	clear(l.sessions.sessions)
	clear(l.sessions.bootstrap)
	l.sessions.mu.Unlock()

	l.shutdown.mu.Lock()
	leave, settled, active := l.shutdown.leaveRunning, l.shutdown.infrastructureSettled, l.shutdown.maintenance
	checked, osShutdown := l.shutdown.leaveChecked, l.shutdown.osShutdown
	l.shutdown.mu.Unlock()
	var displayErr, researchErr error
	var unresolved []temporarySession
	if l.safetyStore && (active != "" || checked) {
		l.freezeShutdownSessions()
		unresolved = l.temporarySessions()
		if len(unresolved) != 0 {
			displayErr = errors.New("session runtime observations remain with the shutdown attempt")
		}
	} else if l.safetyStore {
		unresolved = l.closeTemporarySessions(ctx)
		if len(unresolved) != 0 {
			displayErr = errors.New("temporary session cleanup could not be verified")
		}
	} else {
		displayErr = l.closeDisplays(ctx, func(*display) bool { return true })
		researchErr = l.closeGateways(ctx)
	}
	l.shutdown.workers.Wait()
	// Consumers before providers: the installer and its relay stop before
	// the search service (spec v1.1 §3.5).
	if !leave && !settled && !l.safetyStore {
		_ = l.stopInfrastructure()
	}
	if displayErr != nil || researchErr != nil {
		l.S.Audit("supervisor", "shutdown.temporary_cleanup_unknown", "", nil)
		l.writeDiagnostic("AI Trial Lab closed. Temporary engine sessions could not be verified or cleaned up.")
	}
	if leave || l.safetyStore && osShutdown && active == "" && !settled {
		var receipt map[string]json.RawMessage
		raw, _, _ := l.S.GetSetting("shutdown.receipt")
		_ = json.Unmarshal([]byte(raw), &receipt)
		if receipt == nil {
			receipt = map[string]json.RawMessage{}
		}
		receipt["mode"] = json.RawMessage(`"leave_running"`)
		if !leave {
			receipt = map[string]json.RawMessage{"mode": json.RawMessage(`"os_signal"`)}
		}
		receipt["stopped_all"] = json.RawMessage(`false`)
		receipt["state"] = json.RawMessage(`"closed"`)
		if l.safetyStore {
			var shared sharedWebLeavePlan
			if raw := receipt["shared_web"]; leave && len(raw) != 0 {
				if err := json.Unmarshal(raw, &shared); err == nil && shared.Action == "stop" {
					if err := l.stopSharedWebOnLeave(ctx, shared); err != nil {
						receipt["shared_web_outcome"], _ = json.Marshal("stop_unverified")
						l.writeDiagnostic("AI Trial Lab could not verify the shared service stopped after Quit.")
					} else {
						receipt["shared_web_outcome"], _ = json.Marshal("stopped")
					}
				}
			}
			observation, survivors := l.observeLeaveSurvivors(ctx)
			receipt["engine_observation"], _ = json.Marshal(observation)
			receipt["survivors"], _ = json.Marshal(survivors)
			if len(unresolved) != 0 {
				receipt["temporary_sessions"], _ = json.Marshal(unresolved)
			}
		}
		if displayErr != nil || researchErr != nil {
			receipt["state"] = json.RawMessage(`"temporary_cleanup_unknown"`)
		}
		data, _ := json.Marshal(receipt)
		if err := l.S.SetSetting("shutdown.receipt", string(data), -1); err != nil {
			l.writeDiagnostic("AI Trial Lab could not record the leave-running outcome.")
		}
	}
}
