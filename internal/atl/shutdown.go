package atl

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"
)

const ClosingMessage = "AI Trial Lab is closing. Please wait a moment, then open it again."

type shutdownState struct {
	mu           sync.Mutex
	closing      bool
	leaveRunning bool
	effects      int
	quit         chan struct{}
	workers      sync.WaitGroup
	drain        sync.Once
	attempt      sync.Mutex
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
	if s.closing {
		return false
	}
	s.workers.Add(1)
	return true
}

func (l *Lab) quit(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Mode string `json:"mode,omitempty"`
	}
	if err := decode(r, &body); err != nil {
		fail(w, err)
		return
	}
	if body.Mode != "" && body.Mode != "leave_running" {
		fail(w, &apiError{Code: "malformed", Reason: "unknown Quit mode", HTTP: http.StatusBadRequest})
		return
	}

	s := &l.shutdown
	s.mu.Lock()
	first := !s.closing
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

// quitBusy is called with admission locked. These counts represent work in
// memory, so a saved draft or interrupted operation does not block Quit.
func (l *Lab) quitBusy() bool {
	a := l.acts()
	a.mu.Lock()
	active := len(a.active)
	a.mu.Unlock()
	l.mu.RLock()
	booting := l.boot.State == "running"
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
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	l.sessions.mu.Lock()
	for id := range l.sessions.sessions {
		l.Research.EndSession(id)
	}
	clear(l.sessions.sessions)
	clear(l.sessions.bootstrap)
	l.sessions.mu.Unlock()

	displayErr := l.closeDisplays(ctx, func(*display) bool { return true })
	researchErr := l.closeGateways(ctx)
	l.shutdown.workers.Wait()
	// Consumers before providers: the installer and its relay stop before
	// the search service (spec v1.1 §3.5).
	l.shutdown.mu.Lock()
	leave := l.shutdown.leaveRunning
	l.shutdown.mu.Unlock()
	if !leave {
		_ = l.stopInfrastructure()
	}
	if displayErr != nil || researchErr != nil {
		l.S.Audit("supervisor", "shutdown.temporary_cleanup_unknown", "", nil)
		fmt.Fprintln(os.Stderr, "AI Trial Lab closed. Temporary engine sessions could not be verified or cleaned up.")
	}
	if leave {
		receipt := `{"mode":"leave_running","state":"closed","stopped_all":false}`
		if displayErr != nil || researchErr != nil {
			receipt = `{"mode":"leave_running","state":"temporary_cleanup_unknown","stopped_all":false}`
		}
		if err := l.S.SetSetting("shutdown.receipt", receipt, -1); err != nil {
			fmt.Fprintln(os.Stderr, "AI Trial Lab could not record the leave-running outcome.")
		}
	}
}
