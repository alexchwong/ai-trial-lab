package atl

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"
)

type temporarySession struct {
	Kind     string `json:"kind"`
	App      string `json:"app"`
	Identity string `json:"identity"`
}

type leaveReview struct {
	Token    string
	Sessions []temporarySession
	Shared   string
}

func (l *Lab) quitLeavingApps(w http.ResponseWriter, r *http.Request, review string) {
	s := &l.shutdown
	s.mu.Lock()
	switch {
	case s.closing && s.leaveRunning:
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		writeJSON(w, map[string]string{"state": "shutting_down"})
		return
	case s.closing:
		s.mu.Unlock()
		fail(w, shuttingDown())
		return
	case s.maintenance != "" || s.preparingLeave:
		s.mu.Unlock()
		fail(w, maintenanceBusy())
		return
	case l.quitBusy():
		s.mu.Unlock()
		fail(w, &apiError{Code: "quit_busy", HTTP: http.StatusConflict, Retryable: true,
			Reason: "AI Trial Lab is still working. Finish or cancel the current task before quitting."})
		return
	}
	s.preparingLeave = true
	s.effects++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.preparingLeave = false
		s.effects--
		s.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(l.ctx, 30*time.Second)
	unresolved := l.closeTemporarySessions(ctx)
	shared := l.previewSharedWebLeave(ctx)
	cancel()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || r.Context().Err() != nil {
		fail(w, shuttingDown())
		return
	}
	needsReview := len(unresolved) != 0 || shared.Action != ""
	if needsReview && (review == "" || s.leaveReview.Token != review || !slices.Equal(s.leaveReview.Sessions, unresolved) || s.leaveReview.Shared != shared.digest()) {
		s.leaveReview = leaveReview{Token: randomHex(24), Sessions: unresolved, Shared: shared.digest()}
		writeJSON(w, map[string]any{"state": "attention_required", "review": s.leaveReview.Token, "temporary_sessions": unresolved, "shared_web": shared})
		return
	}
	if !needsReview && review != "" && s.leaveReview.Token != review {
		fail(w, &apiError{Code: "conflict", Reason: "Review the current session cleanup before closing.", HTTP: http.StatusConflict, Retryable: true})
		return
	}
	receipt, err := json.Marshal(map[string]any{"mode": "leave_running", "state": "accepted", "stopped_all": false, "temporary_sessions": unresolved, "shared_web": shared})
	if err == nil {
		err = l.S.SetSetting("shutdown.receipt", string(receipt), -1)
	}
	if err != nil {
		fail(w, err)
		return
	}
	s.leaveReview = leaveReview{}
	s.leaveRunning, s.leaveChecked, s.closing = true, true, true
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, map[string]string{"state": "shutting_down"})
	close(s.quit)
}

func (l *Lab) closeTemporarySessions(ctx context.Context) []temporarySession {
	l.freezeShutdownSessions()
	l.dmu().Lock()
	pending := make([]*display, 0, len(l.disp.pending))
	for _, d := range l.disp.pending {
		pending = append(pending, d)
	}
	l.dmu().Unlock()
	_ = l.closeDisplays(ctx, func(*display) bool { return true })
	for _, d := range pending {
		// A writer with no durable stop intent can still be stopped. An
		// existing intent is observed without replay by cleanupDisplay.
		_ = l.cleanupDisplay(ctx, d, d.claim != "")
	}
	_ = l.closeGateways(ctx)
	return l.temporarySessions()
}

func (l *Lab) temporarySessions() []temporarySession {
	var remaining []temporarySession
	l.dmu().Lock()
	for _, displays := range []map[string]*display{l.disp.byID, l.disp.pending} {
		for _, d := range displays {
			remaining = append(remaining, temporarySession{"browser", d.AppID, d.Container})
		}
	}
	l.dmu().Unlock()
	gws := l.gw()
	gws.mu.Lock()
	for app, g := range gws.byID {
		remaining = append(remaining, temporarySession{"research", app, g.id})
	}
	gws.mu.Unlock()
	slices.SortFunc(remaining, func(a, b temporarySession) int {
		if order := strings.Compare(a.Kind, b.Kind); order != 0 {
			return order
		}
		if order := strings.Compare(a.App, b.App); order != 0 {
			return order
		}
		return strings.Compare(a.Identity, b.Identity)
	})
	return remaining
}
