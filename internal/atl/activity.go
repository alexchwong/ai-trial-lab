package atl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/redact"
	"github.com/alexchwong/ai-trial-lab/internal/research"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// Activity is the read-only, UI-only summary of work in progress and recent
// outcomes (progress spec v1.0 §4.2). It never carries authority: durable
// operations and bootstrap state remain canonical, and request-bound
// actions keep their own request/response. Summaries carry no payloads,
// auth instructions, provider output, secrets or private content.
type Activity struct {
	ID             string  `json:"id"`
	Kind           string  `json:"kind"`
	SubjectID      *string `json:"subject_id"`
	Label          string  `json:"label"`
	State          string  `json:"state"` // queued, running, waiting, succeeded, failed, blocked, cancelled, interrupted, unknown
	Stage          string  `json:"stage"`
	StartedAt      string  `json:"started_at"`
	UpdatedAt      string  `json:"updated_at"`
	FinishedAt     *string `json:"finished_at"`
	CompletedUnits *int    `json:"completed_units"`
	TotalUnits     *int    `json:"total_units"`
	Unit           string  `json:"unit,omitempty"`
	OperationID    string  `json:"operation_id,omitempty"`
	// OpState and OpAction carry a durable operation's original state and
	// action for display; they confer nothing.
	OpState  string `json:"op_state,omitempty"`
	OpAction string `json:"op_action,omitempty"`
	Reason   string `json:"reason,omitempty"`
	// Page names the existing ATL page that shows this work in full.
	Page string `json:"page"`
}

const (
	maxActiveTransient = 32               // per supervisor; excess is refused before work
	maxDoneTransient   = 20               // completed summaries kept per session
	doneTTL            = 10 * time.Minute // how long completed summaries stay listed
)

// tracked is one transient summary of an explicitly initiated long
// request-bound action. Its conflict key is held until the worker settles,
// even if the initiating session ends first.
type tracked struct {
	mu       sync.Mutex
	a        Activity
	session  string
	key      string
	settled  bool
	finished time.Time
	hidden   bool // the initiating session ended: no longer visible to anyone
	safe     bool // the failure reason may be summarised
	units    func() (done, total *int)
	// override, when set, replaces the outcome derived from the handler's
	// error (for example a completed command with a nonzero exit).
	override, overrideStage string
	store                   *activityStore
}

type activityStore struct {
	mu     sync.Mutex
	active map[string]*tracked // by ID
	keys   map[string]*tracked // conflict key → active tracker
	done   []*tracked
}

func (l *Lab) acts() *activityStore {
	l.actInit.Do(func() { l.actStore = &activityStore{active: map[string]*tracked{}, keys: map[string]*tracked{}} })
	return l.actStore
}

// actSpec names a long request-bound action.
type actSpec struct {
	Kind    string
	Subject string // optional subject identity (route, app, preview)
	Label   string // safe action name
	Stage   string // initial stage
	Page    string
	// Key, when set, makes overlapping actions with the same key conflict
	// (rejected before any work). Leave empty where an existing backend lock
	// or single-use consumption already serialises the action.
	Key string
	// SafeReason allows a redacted failure reason in the summary.
	SafeReason bool
}

type trackerKey struct{}

// tracker updates one transient summary from inside the existing worker.
type tracker struct{ t *tracked }

// stage records a real phase boundary of the tracked action in ctx (no-op
// when the action is not tracked).
func stage(ctx context.Context, s string) {
	if tr, ok := ctx.Value(trackerKey{}).(*tracker); ok && tr != nil {
		tr.t.mu.Lock()
		tr.t.a.Stage, tr.t.a.UpdatedAt = s, nowRFC()
		tr.t.mu.Unlock()
	}
}

// units records observed counts (total may be nil when not knowable).
func units(ctx context.Context, done int, total *int, unit string) {
	if tr, ok := ctx.Value(trackerKey{}).(*tracker); ok && tr != nil {
		tr.t.mu.Lock()
		d := done
		tr.t.a.CompletedUnits, tr.t.a.TotalUnits, tr.t.a.Unit, tr.t.a.UpdatedAt = &d, total, unit, nowRFC()
		tr.t.mu.Unlock()
	}
}

// settleAs overrides the settled presentation state of a tracked action
// whose handler returns normally (state is failed or waiting).
func settleAs(ctx context.Context, state, stage string) {
	if tr, ok := ctx.Value(trackerKey{}).(*tracker); ok && tr != nil {
		tr.t.mu.Lock()
		if state == "waiting" {
			tr.t.a.State, tr.t.a.Stage, tr.t.a.UpdatedAt = "waiting", stage, nowRFC()
		} else {
			tr.t.override, tr.t.overrideStage = state, stage
		}
		tr.t.mu.Unlock()
	}
}

// resume marks a waiting tracked action as running again.
func resume(ctx context.Context, stage string) {
	if tr, ok := ctx.Value(trackerKey{}).(*tracker); ok && tr != nil {
		tr.t.mu.Lock()
		tr.t.a.State, tr.t.a.Stage, tr.t.a.UpdatedAt = "running", stage, nowRFC()
		tr.t.mu.Unlock()
	}
}

func nowRFC() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// track runs fn as the existing handler/worker of a long request-bound
// action, with a transient summary registered before fn starts and settled
// when fn actually exits (including errors, panics and cancellation).
func (l *Lab) track(r *http.Request, sp actSpec, fn func(ctx context.Context) (any, error)) (out any, err error) {
	done, err := l.beginEffect()
	if err != nil {
		return nil, err
	}
	defer done()
	sid, _ := l.sessionID(r)
	t, cerr := l.acts().admit(sid, sp)
	if cerr != nil {
		return nil, cerr
	}
	ctx := context.WithValue(r.Context(), trackerKey{}, &tracker{t: t})
	defer func() {
		if p := recover(); p != nil {
			t.settle(fmt.Errorf("internal error"), false)
			panic(p)
		}
		t.settle(err, r.Context().Err() != nil)
	}()
	return fn(ctx)
}

// trackUnits attaches a units reader evaluated at view time from existing
// state (for example broker request states).
func (l *Lab) trackUnits(ctx context.Context, f func() (done, total *int), unit string) {
	if tr, ok := ctx.Value(trackerKey{}).(*tracker); ok && tr != nil {
		tr.t.mu.Lock()
		tr.t.units, tr.t.a.Unit = f, unit
		tr.t.mu.Unlock()
	}
}

func (s *activityStore) admit(session string, sp actSpec) (*tracked, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sp.Key != "" {
		if cur := s.keys[sp.Key]; cur != nil {
			e := &apiError{Code: "activity_conflict", Reason: "this is already in progress; its progress is shown", Retryable: true, HTTP: 409}
			if cur.session == session && !cur.hidden {
				e.ActivityID = cur.a.ID
			}
			return nil, e
		}
	}
	if len(s.active) >= maxActiveTransient {
		return nil, &apiError{Code: "busy", Reason: "too many actions are in progress; wait for one to finish", Retryable: true, HTTP: 429}
	}
	now := nowRFC()
	t := &tracked{session: session, key: sp.Key, safe: sp.SafeReason, store: s, a: Activity{ID: store.NewID("act"), Kind: sp.Kind, Label: sp.Label,
		State: "running", Stage: sp.Stage, StartedAt: now, UpdatedAt: now, Page: sp.Page}}
	if sp.Subject != "" {
		sub := sp.Subject
		t.a.SubjectID = &sub
	}
	s.active[t.a.ID] = t
	if sp.Key != "" {
		s.keys[sp.Key] = t
	}
	return t, nil
}

// settle records the actual outcome; it releases the conflict key only now,
// when the worker has exited.
func (t *tracked) settle(err error, disconnected bool) {
	t.mu.Lock()
	now := nowRFC()
	switch {
	case err == nil && t.override != "":
		t.a.State, t.a.Stage = t.override, t.overrideStage
	case err == nil:
		t.a.State, t.a.Stage = "succeeded", "completed"
	case disconnected:
		// The request ended before ATL observed a clean outcome: effects
		// may have happened. The subject must be re-read, never assumed.
		t.a.State, t.a.Stage = "unknown", "outcome not observed"
		t.a.Reason = "the request ended before ATL observed the outcome; check the current state before trying again"
	default:
		t.a.State = "failed"
		var ae *apiError
		if errors.As(err, &ae) && (ae.Code == "activity_conflict" || ae.Code == "busy") {
			t.a.State = "blocked"
		}
		if t.safe {
			t.a.Reason = clip(redact.String(err.Error()), 200)
		}
	}
	t.a.UpdatedAt, t.a.FinishedAt = now, &now
	t.settled, t.finished = true, time.Now()
	t.units = nil // completed counts are frozen as last observed
	hidden := t.hidden
	t.mu.Unlock()

	s := t.store
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.active, t.a.ID)
	if t.key != "" && s.keys[t.key] == t {
		delete(s.keys, t.key)
	}
	if hidden {
		return
	}
	s.done = append(s.done, t)
	s.pruneLocked()
}

// pruneLocked drops expired summaries and keeps at most maxDoneTransient
// completed summaries per session.
func (s *activityStore) pruneLocked() {
	cut := time.Now().Add(-doneTTL)
	per := map[string]int{}
	var keep []*tracked
	for i := len(s.done) - 1; i >= 0; i-- {
		d := s.done[i]
		if d.finished.Before(cut) || d.hidden {
			continue
		}
		if per[d.session] >= maxDoneTransient {
			continue
		}
		per[d.session]++
		keep = append(keep, d)
	}
	for i, j := 0, len(keep)-1; i < j; i, j = i+1, j-1 {
		keep[i], keep[j] = keep[j], keep[i]
	}
	s.done = keep
}

// endSession revokes visibility of the session's summaries immediately.
// Running workers keep their conflict keys until they actually settle.
func (s *activityStore) endSession(session string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.active {
		if t.session == session {
			t.mu.Lock()
			t.hidden = true
			t.mu.Unlock()
		}
	}
	var keep []*tracked
	for _, d := range s.done {
		if d.session != session {
			keep = append(keep, d)
		}
	}
	s.done = keep
}

// shutdown drops all completed summaries (active workers settle as their
// contexts end).
func (s *activityStore) shutdown() {
	s.mu.Lock()
	s.done = nil
	s.mu.Unlock()
}

func (s *activityStore) view(session string) []Activity {
	s.mu.Lock()
	s.pruneLocked()
	list := make([]*tracked, 0, len(s.active)+len(s.done))
	for _, t := range s.active {
		list = append(list, t)
	}
	list = append(list, s.done...)
	s.mu.Unlock()
	var out []Activity
	for _, t := range list {
		t.mu.Lock()
		if t.session == session && !t.hidden {
			a := t.a
			if t.units != nil {
				a.CompletedUnits, a.TotalUnits = t.units()
			}
			out = append(out, a)
		}
		t.mu.Unlock()
	}
	return out
}

// opPresentation maps a durable operation's state and step to the shared
// presentation states. The original state and step stay in the detailed view.
func opPresentation(state, step string) string {
	switch state {
	case "researching":
		if step == "awaiting_owner" {
			return "waiting"
		}
		return "running"
	case "awaiting_approval":
		return "waiting"
	case "applying":
		switch step {
		case "queued":
			return "queued"
		case "paused_for_revision":
			return "waiting"
		}
		return "running"
	case "verifying":
		if step == "awaiting_owner_observation" {
			return "waiting"
		}
		return "running"
	case "succeeded", "failed", "blocked", "cancelled", "interrupted":
		return state
	}
	return "unknown"
}

var opLabels = map[string]string{"install": "Install", "configure": "Configure", "repair": "Repair", "update": "Update", "start": "Start", "stop": "Stop",
	"remove_keep_data": "Uninstall (keep data)", "uninstall": "Uninstall", "reinstall": "Reinstall", "delete_retained_data": "Delete retained data",
	"make_private": "Make private endpoint", "retry_cleanup": "Retry cleanup"}

// opActivities lists every active durable operation (never truncated by
// terminal history) plus operations settled in the last doneTTL.
func (l *Lab) opActivities() ([]Activity, error) {
	since := time.Now().Add(-doneTTL).UTC().Format(time.RFC3339Nano)
	rows, err := l.S.DB.Query(`SELECT o.id, o.app_id, o.action, o.state, o.current_step, o.error_json, o.created_at, o.updated_at, a.name, a.private
FROM operation o JOIN app a ON a.id = o.app_id
WHERE o.state IN ('researching','awaiting_approval','applying','verifying','interrupted') OR o.updated_at >= ?
ORDER BY o.created_at DESC`, since)
	if err != nil {
		return nil, err
	}
	var out []Activity
	settledShown := 0
	for _, r := range rows {
		st := r.Str("state")
		pres := opPresentation(st, r.Str("current_step"))
		terminal := pres == "succeeded" || pres == "failed" || pres == "blocked" || pres == "cancelled"
		if terminal {
			if settledShown >= maxDoneTransient {
				continue
			}
			settledShown++
		}
		label := opLabels[r.Str("action")]
		if label == "" {
			label = r.Str("action")
		}
		app := r.Str("app_id")
		a := Activity{ID: r.Str("id"), Kind: "operation", SubjectID: &app, Label: label + " " + r.Str("name"), State: pres,
			Stage: r.Str("current_step"), StartedAt: r.Str("created_at"), UpdatedAt: r.Str("updated_at"), OperationID: r.Str("id"), Page: "apps",
			OpState: st, OpAction: r.Str("action")}
		if a.Stage == "" {
			a.Stage = st
		}
		if terminal || pres == "interrupted" {
			u := r.Str("updated_at")
			a.FinishedAt = &u
			var e struct {
				Reason string `json:"reason"`
			}
			// A private app's error stays at its operation panel only.
			if ej := r.Str("error_json"); ej != "" && r.Int("private") == 0 && json.Unmarshal([]byte(ej), &e) == nil {
				a.Reason = clip(redact.String(e.Reason), 200)
			}
		}
		out = append(out, a)
	}
	return out, nil
}

// bootActivity summarises bootstrap while it runs or with a recent outcome.
func (l *Lab) bootActivity() *Activity {
	l.mu.RLock()
	b := l.boot
	l.mu.RUnlock()
	if b.StartedAt == "" {
		return nil
	}
	a := &Activity{ID: "bootstrap", Kind: "bootstrap", Label: "Set up the installation assistant", Stage: b.Stage, StartedAt: b.StartedAt,
		UpdatedAt: b.StartedAt, Page: "setup"}
	switch b.State {
	case "running":
		a.State = "running"
	case "ready":
		a.State = "succeeded"
	case "failed":
		a.State, a.Reason = "failed", clip(b.Error, 200)
	default:
		return nil
	}
	if b.FinishedAt != "" {
		f := b.FinishedAt
		a.FinishedAt, a.UpdatedAt = &f, f
		if t, err := time.Parse(time.RFC3339Nano, f); err == nil && time.Since(t) > doneTTL {
			return nil
		}
	}
	return a
}

// activityView is GET /api/v1/activity for the requesting session.
func (l *Lab) activityView(r *http.Request) (any, error) {
	sid, _ := l.sessionID(r)
	items, err := l.opActivities()
	if err != nil {
		return nil, err
	}
	if b := l.bootActivity(); b != nil {
		items = append(items, *b)
	}
	items = append(items, l.acts().view(sid)...)
	pending, running := 0, 0
	if l.Research != nil {
		for _, q := range l.Research.List(sid) {
			switch q.State {
			case research.Pending:
				pending++
			case research.Dispatched:
				running++
			}
		}
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].StartedAt > items[j].StartedAt })
	return map[string]any{"items": items, "research_pending": pending, "research_running": running, "server_time": nowRFC()}, nil
}

// activeOpFor reports the active durable operation of an app, if any.
func (l *Lab) activeOpFor(appID string) string {
	r, err := l.S.DB.QueryRow("SELECT id FROM operation WHERE app_id=? AND state IN ('researching','awaiting_approval','applying','verifying','interrupted')", appID)
	if err != nil {
		return ""
	}
	return r.Str("id")
}

// conflictFree filters app actions while an operation is active: only
// actions that do not start a conflicting mutation stay executable. Stop is
// kept because it cancels and reconciles the active operation under the
// existing contract; Open is not a mutation.
func conflictFree(actions []string) []string {
	out := []string{}
	for _, a := range actions {
		if a == "launch" || a == "stop" || a == "inspect" {
			out = append(out, a)
		}
	}
	return out
}
