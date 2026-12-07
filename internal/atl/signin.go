package atl

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/redact"
	"github.com/alexchwong/ai-trial-lab/internal/routes"
)

// Live sign-in instructions (progress spec v1.0 §4.5). The pinned login
// command may wait for the owner, so its sanitised instructions are offered
// while it runs, only to the session that started it, through a dedicated
// status view (never the general activity feed). Instructions live in
// memory only, are cleared when the attempt ends or the session ends, and
// are never persisted, logged or exported.

// signInHosts are the provider sign-in destinations that may be shown as
// links; every other URL is redacted and shown as text. Unqualified: Gate A
// must confirm them against the pinned OpenClaw login flow.
var signInHosts = map[string][]string{
	routes.ChatGPT: {"auth.openai.com", "chatgpt.com"},
	routes.Claude:  {"claude.ai", "console.anthropic.com"},
}

// SignInLine is one sanitised instruction line.
type SignInLine struct {
	Text string `json:"text"`
	URL  string `json:"url,omitempty"` // a verified provider sign-in destination
}

type signInAttempt struct {
	mu           sync.Mutex
	session      string
	routeID      string
	kind         string
	State        string       `json:"state"` // starting, waiting, succeeded, failed, unsupported
	Stage        string       `json:"stage"`
	Instructions []SignInLine `json:"instructions"`
	StartedAt    string       `json:"started_at"`
	FinishedAt   string       `json:"finished_at,omitempty"`
	Exit         *int         `json:"exit,omitempty"`
	Reason       string       `json:"reason,omitempty"`
	shown        bool
}

type signIns struct {
	mu sync.Mutex
	m  map[string]*signInAttempt // by route ID
}

func (l *Lab) sis() *signIns {
	l.siInit.Do(func() { l.siStore = &signIns{m: map[string]*signInAttempt{}} })
	return l.siStore
}

// endSignIns forgets every sign-in attempt of an ended session.
func (l *Lab) endSignIns(session string) {
	s := l.sis()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, a := range s.m {
		if a.session == session {
			delete(s.m, k)
		}
	}
}

var (
	ansiRe  = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07]*\x07`)
	urlRe   = regexp.MustCompile(`https?://[^\s"'<>` + "`" + `]+`)
	instrRe = regexp.MustCompile(`(?i)https?://|\bcode\b|\bvisit\b|\bopen\b|browser|sign[ -]?in|log ?in|\benter\b|authori[sz]|device|waiting`)
)

// sanitizeSignInLine keeps only instruction-like lines, strips terminal
// control sequences, keeps exact URLs only for verified provider sign-in
// hosts over https and redacts everything else with the standard redactor.
func sanitizeSignInLine(kind, raw string) (SignInLine, bool) {
	s := ansiRe.ReplaceAllString(raw, "")
	s = strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\t' || r == 0x7f {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if s == "" || !instrRe.MatchString(s) {
		return SignInLine{}, false
	}
	var b strings.Builder
	var link string
	last := 0
	for _, m := range urlRe.FindAllStringIndex(s, -1) {
		b.WriteString(redact.String(s[last:m[0]]))
		u := strings.TrimRight(s[m[0]:m[1]], ".,;:)")
		tail := s[m[0]+len(u) : m[1]]
		if allowedSignIn(kind, u) {
			b.WriteString(u)
			if link == "" {
				link = u
			}
		} else {
			b.WriteString(redact.String(u))
		}
		b.WriteString(tail)
		last = m[1]
	}
	b.WriteString(redact.String(s[last:]))
	return SignInLine{Text: clip(b.String(), 300), URL: link}, true
}

func allowedSignIn(kind, raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return false
	}
	for _, h := range signInHosts[kind] {
		if strings.EqualFold(u.Hostname(), h) {
			return true
		}
	}
	return false
}

// begin registers a new sign-in attempt for the route, replacing a finished
// one; a running attempt is refused before any work.
func (s *signIns) begin(session, routeID, kind string) (*signInAttempt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur := s.m[routeID]; cur != nil {
		cur.mu.Lock()
		running := cur.FinishedAt == ""
		cur.mu.Unlock()
		if running {
			return nil, &apiError{Code: "activity_conflict", Reason: "sign-in is already in progress for this provider", Retryable: true, HTTP: 409}
		}
	}
	a := &signInAttempt{session: session, routeID: routeID, kind: kind, State: "starting", Stage: "waiting for the shared installation assistant",
		Instructions: []SignInLine{}, StartedAt: nowRFC()}
	s.m[routeID] = a
	return a, nil
}

func (a *signInAttempt) line(raw string) bool {
	sl, ok := sanitizeSignInLine(a.kind, raw)
	if !ok {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.FinishedAt != "" || len(a.Instructions) >= 20 {
		return false
	}
	a.Instructions = append(a.Instructions, sl)
	a.State, a.Stage, a.shown = "waiting", "waiting for you to complete sign-in with the provider", true
	return true
}

// finish records the actual exit result and clears the instructions: they
// expire with the attempt.
func (a *signInAttempt) finish(code int, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.FinishedAt = nowRFC()
	c := code
	a.Exit = &c
	a.Instructions = []SignInLine{}
	switch {
	case err == nil && code == 0:
		a.State, a.Stage = "succeeded", "sign-in command completed; check the connection to verify the provider"
	case !a.shown:
		a.State, a.Stage = "unsupported", "no sign-in instructions were offered"
		a.Reason = "The pinned OpenClaw sign-in ended without instructions ATL can show (" + exitText(code, err) +
			"). Sign-in for this provider is not qualified in this build (Gate A)."
	default:
		a.State, a.Stage = "failed", "sign-in did not complete"
		a.Reason = "Sign-in ended without success (" + exitText(code, err) + ")."
	}
}

func exitText(code int, err error) string {
	if code >= 0 && err == nil {
		return fmt.Sprintf("exit %d", code)
	}
	if err != nil && strings.Contains(err.Error(), "deadline") {
		return "timed out after 10 minutes"
	}
	return "the command could not be completed"
}

// signInStatus is GET /routes/{id}/sign-in/status: only the initiating
// session sees the attempt.
func (l *Lab) signInStatus(r *http.Request, routeID string) (any, error) {
	sid, _ := l.sessionID(r)
	s := l.sis()
	s.mu.Lock()
	a := s.m[routeID]
	s.mu.Unlock()
	if a == nil || a.session != sid {
		return nil, &apiError{Code: "not_found", Reason: "no sign-in attempt for this provider in this session", HTTP: 404}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.FinishedAt != "" {
		if t, err := time.Parse(time.RFC3339Nano, a.FinishedAt); err == nil && time.Since(t) > doneTTL {
			return nil, &apiError{Code: "not_found", Reason: "the sign-in attempt has expired", HTTP: 404}
		}
	}
	return map[string]any{"state": a.State, "stage": a.Stage, "instructions": a.Instructions, "started_at": a.StartedAt,
		"finished_at": a.FinishedAt, "exit": a.Exit, "reason": a.Reason}, nil
}

// signInLive runs the route's supported login with live instructions. It
// keeps installer serialisation for the whole interaction and records the
// actual exit result as evidence (success is not a verified route).
func (l *Lab) signInLive(ctx context.Context, sid, id string) (string, error) {
	r, err := l.Routes.Get(id)
	if err != nil {
		return "", err
	}
	if l.OC.Image == "" {
		return "", &apiError{Code: "not_bootstrapped", Reason: "set up OpenClaw first", HTTP: 409}
	}
	argv := l.OC.Lock.LoginArgv[r.Kind]
	if len(argv) == 0 {
		return "", &apiError{Code: "unsupported", Reason: "this provider has no supported sign-in command in the pinned OpenClaw lock", HTTP: 422}
	}
	a, err := l.sis().begin(sid, id, r.Kind)
	if err != nil {
		return "", err
	}
	var text string
	var code int
	stage(ctx, "waiting for the shared installation assistant")
	if werr := l.Ops.WithInstaller(ctx, r, "sign-in", func() error {
		stage(ctx, "starting sign-in")
		a.mu.Lock()
		a.Stage = "starting sign-in"
		a.mu.Unlock()
		text, code, err = l.OC.InteractiveStream(ctx, installer.InstanceFor(installer.Installer), argv, func(line string) {
			if a.line(line) {
				settleAs(ctx, "waiting", "waiting for you to complete sign-in with the provider")
			}
		})
		return nil
	}); werr != nil {
		a.finish(-1, werr)
		return "", werr
	}
	resume(ctx, "reading the result")
	a.finish(code, err)
	result := "pass"
	if err != nil || code != 0 {
		result = "fail"
	}
	l.Routes.Record(id, "sign_in", result, fmt.Sprintf("exit %d", code), "")
	if err != nil {
		return text, err
	}
	if code != 0 {
		settleAs(ctx, "failed", fmt.Sprintf("sign-in exited with status %d", code))
	}
	return text, nil
}
