// Package research is ATL's controlled Web Research broker (amendment §5).
// One broker serves all private apps. Every outward request is created as a
// pending request, shown in full to the owner in ATL's own UI and sent only
// after the owner approves that exact canonical value and recipient set.
// Approvals are single-use and bound to app, owner session, tool, value and
// recipients; they are invalidated by an edit, cancellation, session end,
// recipient change or supervisor restart (state is in memory only).
//
// The broker alone has public retrieval authority. Workloads reach it only
// through their app-scoped MCP gateway or the owner's Web Research panel,
// and neither can approve or dispatch. Raw queries, URLs with parameters,
// page content and results are never written to logs, diagnostics or the
// database: the audit trail records only the tool, outcome, timestamps and
// non-content identifiers.
package research

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/fetch"
)

// Tools.
const (
	ToolSearch   = "web_search"
	ToolFetch    = "web_fetch"
	ToolHeadings = "web_headings"
)

// Request states.
const (
	Pending    = "pending"
	Rejected   = "rejected"
	Cancelled  = "cancelled"
	Expired    = "expired"
	Dispatched = "dispatched"
	Done       = "done"
	Failed     = "failed"
	Redirected = "redirected" // stopped at a redirect; Next awaits review
)

// Notice is the 0.1.0 privacy notice shown with every approval.
const Notice = "ATL 0.1.0 is not fully private. Approving sends exactly the text or URL shown to the recipients listed. It may reveal confidential information even when names have been removed, and it cannot be recalled. Reject anything confidential or doubtful."

// MaxQuery bounds a search query.
const MaxQuery = 400

// Result is a bounded, inert text result.
type Result struct {
	Source    string   `json:"source"`
	Text      string   `json:"text,omitempty"`
	Headings  []string `json:"headings,omitempty"`
	Truncated bool     `json:"truncated"`
	Error     string   `json:"error,omitempty"`
}

// Request is one proposed outward request.
type Request struct {
	ID         string   `json:"id"`
	AppID      string   `json:"app_id"`
	Session    string   `json:"-"`
	Origin     string   `json:"origin"` // mcp or panel
	Tool       string   `json:"tool"`
	Value      string   `json:"value"`   // the exact canonical value dispatched
	Decoded    string   `json:"decoded"` // encoding resolved for review
	Recipients []string `json:"recipients"`
	Digest     string   `json:"digest"`
	State      string   `json:"state"`
	Next       string   `json:"next,omitempty"` // follow-up request after a redirect
	Result     *Result  `json:"result,omitempty"`
	Notice     string   `json:"notice"`
	CreatedAt  string   `json:"created_at"`
	done       chan struct{}
	closed     bool
}

// Broker holds pending requests, approvals and results in memory.
type Broker struct {
	Fetch  *fetch.Fetcher
	Search *SearchProfile // nil: search disabled
	// SearchReason explains why search is disabled.
	SearchReason string
	// Audit records non-content events (tool, outcome, identifiers).
	Audit func(action, subject string, detail map[string]any)
	// Now is overridable for tests.
	Now func() time.Time

	mu    sync.Mutex
	reqs  map[string]*Request
	caps  map[string]*Capability // token → capability
	order []string
}

// Capability is an app's research capability for its MCP gateway: issued
// when the supervisor provisions the link and bound to the owner session
// that enabled research for the app. It can submit requests only.
type Capability struct {
	Token   string `json:"-"`
	AppID   string `json:"app_id"`
	Session string `json:"-"`
	Issued  string `json:"issued"`
	Revoked bool   `json:"revoked"`
}

func newID(prefix string) string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}

func (b *Broker) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

func (b *Broker) init() {
	if b.reqs == nil {
		b.reqs = map[string]*Request{}
		b.caps = map[string]*Capability{}
	}
}

func (b *Broker) audit(action, subject string, d map[string]any) {
	if b.Audit != nil {
		b.Audit(action, subject, d)
	}
}

// Errors.
var (
	ErrInvalid  = errors.New("invalid research request")
	ErrDisabled = errors.New("search is disabled")
	ErrNotFound = errors.New("research request not found")
	ErrState    = errors.New("the request is not awaiting approval")
	ErrDigest   = errors.New("the approval does not match the reviewed request")
	ErrCap      = errors.New("unknown, expired or revoked research capability")
)

// misleading lists invisible or direction-changing characters that would let
// displayed text differ from what is sent.
func misleading(s string) bool {
	for _, r := range s {
		switch {
		case r == '\u200b' || r == '\u200c' || r == '\u200d' || r == '\u2060' || r == '\ufeff':
			return true
		case r >= '\u202a' && r <= '\u202e', r >= '\u2066' && r <= '\u2069':
			return true
		case unicode.IsControl(r):
			return true
		}
	}
	return false
}

// Canonical validates and canonicalises a tool input. It returns the exact
// value to dispatch, the decoded form for review and the recipients.
func (b *Broker) Canonical(tool, raw string) (value, decoded string, recipients []string, err error) {
	switch tool {
	case ToolSearch:
		q := strings.TrimSpace(raw)
		if q == "" || !utf8.ValidString(q) || utf8.RuneCountInString(q) > MaxQuery || misleading(q) {
			return "", "", nil, fmt.Errorf("%w: a search query must be 1–%d visible characters", ErrInvalid, MaxQuery)
		}
		if b.Search == nil {
			reason := b.SearchReason
			if reason == "" {
				reason = "no ATL-managed search provider is configured"
			}
			return "", "", nil, fmt.Errorf("%w: %s. web_fetch and web_headings remain available.", ErrDisabled, reason)
		}
		if err := b.Search.Check(); err != nil {
			return "", "", nil, fmt.Errorf("%w: %v", ErrDisabled, err)
		}
		return q, q, b.Search.Recipients(), nil
	case ToolFetch, ToolHeadings:
		s := strings.TrimSpace(raw)
		if !utf8.ValidString(s) || misleading(s) || strings.ContainsAny(s, " \t\r\n") {
			return "", "", nil, fmt.Errorf("%w: the URL contains hidden or misleading characters", ErrInvalid)
		}
		u, err := url.Parse(s)
		if err != nil {
			return "", "", nil, fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		if u.Fragment != "" || strings.Contains(s, "#") {
			return "", "", nil, fmt.Errorf("%w: URL fragments are refused", ErrInvalid)
		}
		if u.User != nil {
			return "", "", nil, fmt.Errorf("%w: URLs with credentials are refused", ErrInvalid)
		}
		for _, r := range u.Hostname() {
			if r > unicode.MaxASCII {
				return "", "", nil, fmt.Errorf("%w: internationalised host names are refused because they can imitate other names; use the ASCII (xn--) form", ErrInvalid)
			}
		}
		if _, err := fetch.CheckURL(u.String()); err != nil {
			return "", "", nil, fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		u.Host = strings.ToLower(u.Host)
		canon := u.String()
		dec, err := url.PathUnescape(canon)
		if err != nil || misleading(dec) {
			return "", "", nil, fmt.Errorf("%w: the URL's encoding hides control or direction characters", ErrInvalid)
		}
		return canon, dec, []string{u.Scheme + "://" + u.Host}, nil
	}
	return "", "", nil, fmt.Errorf("%w: unknown tool %q", ErrInvalid, tool)
}

func digestOf(r *Request) string {
	b, _ := json.Marshal([]any{r.ID, r.AppID, r.Session, r.Tool, r.Value, r.Recipients})
	return contract.Digest(b)
}

// Submit creates a pending request. Nothing is sent.
func (b *Broker) Submit(appID, session, origin, tool, raw string) (*Request, error) {
	v, dec, rec, err := b.Canonical(tool, raw)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	r := &Request{ID: newID("rr"), AppID: appID, Session: session, Origin: origin, Tool: tool, Value: v, Decoded: dec, Recipients: rec,
		State: Pending, Notice: Notice, CreatedAt: b.now().UTC().Format(time.RFC3339), done: make(chan struct{})}
	r.Digest = digestOf(r)
	b.reqs[r.ID] = r
	b.order = append(b.order, r.ID)
	b.audit("research.pending", r.ID, map[string]any{"tool": tool, "app": appID, "origin": origin})
	return r, nil
}

func (b *Broker) finish(r *Request, state string) {
	r.State = state
	if !r.closed {
		r.closed = true
		close(r.done)
	}
}

// View returns a caller-safe copy.
func (r *Request) View() Request { return view(r) }

// view copies a request for callers.
func view(r *Request) Request {
	c := *r
	c.done = nil
	c.Recipients = append([]string{}, r.Recipients...)
	return c
}

// Get returns a request visible to the session.
func (b *Broker) Get(id, session string) (Request, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	r, ok := b.reqs[id]
	if !ok || r.Session != session {
		return Request{}, ErrNotFound
	}
	return view(r), nil
}

// List returns the session's requests, newest first.
func (b *Broker) List(session string) []Request {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	out := []Request{}
	for i := len(b.order) - 1; i >= 0; i-- {
		if r := b.reqs[b.order[i]]; r != nil && r.Session == session {
			out = append(out, view(r))
		}
	}
	return out
}

// Reject cancels a pending request; nothing is sent.
func (b *Broker) Reject(id, session string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	r, ok := b.reqs[id]
	if !ok || r.Session != session {
		return ErrNotFound
	}
	if r.State != Pending {
		return ErrState
	}
	b.finish(r, Rejected)
	b.audit("research.rejected", r.ID, map[string]any{"tool": r.Tool, "app": r.AppID})
	return nil
}

// Edit replaces a pending request's value; any approval of the old value is
// invalid and the owner must review the new one.
func (b *Broker) Edit(id, session, raw string) (Request, error) {
	b.mu.Lock()
	r, ok := b.reqs[id]
	if !ok || r.Session != session {
		b.mu.Unlock()
		return Request{}, ErrNotFound
	}
	if r.State != Pending {
		b.mu.Unlock()
		return Request{}, ErrState
	}
	tool := r.Tool
	b.mu.Unlock()
	v, dec, rec, err := b.Canonical(tool, raw)
	if err != nil {
		return Request{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if r.State != Pending {
		return Request{}, ErrState
	}
	r.Value, r.Decoded, r.Recipients = v, dec, rec
	r.Digest = digestOf(r)
	b.audit("research.edited", r.ID, map[string]any{"tool": r.Tool, "app": r.AppID})
	return view(r), nil
}

// Approval binds one selected item to its reviewed digest.
type Approval struct {
	ID     string `json:"id"`
	Digest string `json:"digest"`
}

// Approve consumes single-use approvals for exactly the selected items and
// dispatches them. Unselected items stay pending.
func (b *Broker) Approve(ctx context.Context, session string, items []Approval) ([]Request, error) {
	if len(items) == 0 {
		return nil, fmt.Errorf("%w: select at least one request", ErrInvalid)
	}
	var run []*Request
	b.mu.Lock()
	b.init()
	for _, it := range items {
		r, ok := b.reqs[it.ID]
		if !ok || r.Session != session {
			b.mu.Unlock()
			return nil, ErrNotFound
		}
		if r.State != Pending {
			b.mu.Unlock()
			return nil, ErrState
		}
		if it.Digest != r.Digest || digestOf(r) != r.Digest {
			b.mu.Unlock()
			return nil, ErrDigest
		}
	}
	for _, it := range items {
		r := b.reqs[it.ID]
		r.State = Dispatched // consumed: a retry needs a fresh request and approval
		run = append(run, r)
		b.audit("research.approved", r.ID, map[string]any{"tool": r.Tool, "app": r.AppID})
	}
	b.mu.Unlock()
	var out []Request
	for _, r := range run {
		b.dispatch(ctx, r)
		b.mu.Lock()
		out = append(out, view(r))
		b.mu.Unlock()
	}
	return out, nil
}

// dispatch sends exactly the approved value to the reviewed recipients.
func (b *Broker) dispatch(ctx context.Context, r *Request) {
	res := &Result{Source: r.Value}
	var next *Request
	switch r.Tool {
	case ToolFetch, ToolHeadings:
		page, redir, err := b.Fetch.FetchOnce(ctx, r.Value)
		switch {
		case redir != nil:
			// Pause: the new destination needs its own review.
			nr, nerr := b.Submit(r.AppID, r.Session, r.Origin, r.Tool, redir.To)
			if nerr != nil {
				res.Error = "redirected to a refused destination: " + nerr.Error()
			} else {
				next = nr
				res.Error = fmt.Sprintf("HTTP %d redirect to %s: approve the new destination to continue", redir.Status, nr.Value)
			}
		case err != nil:
			res.Error = err.Error()
		case r.Tool == ToolHeadings:
			hs := fetch.Headings(page.Text, 200)
			res.Headings = hs
		default:
			text := page.Text
			if strings.Contains(page.ContentType, "html") {
				text = fetch.HTMLText(text)
			}
			if len(text) > fetch.MaxText {
				text, res.Truncated = text[:fetch.MaxText], true
			}
			res.Text = text
		}
	case ToolSearch:
		if b.Search == nil {
			res.Error = "search is disabled"
		} else if text, err := b.Search.Query(ctx, r.Value); err != nil {
			res.Error = err.Error()
		} else {
			res.Text = text
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	r.Result = res
	outcome := Done
	switch {
	case next != nil:
		r.Next = next.ID
		outcome = Redirected
	case res.Error != "":
		outcome = Failed
	}
	b.finish(r, outcome)
	b.audit("research."+outcome, r.ID, map[string]any{"tool": r.Tool, "app": r.AppID})
}

// Wait blocks until the request (following redirects that the owner
// approves) reaches a terminal state, or until the deadline. A request still
// pending at the deadline is cancelled and never resumed.
func (b *Broker) Wait(ctx context.Context, id string, max time.Duration) Request {
	deadline := time.NewTimer(max)
	defer deadline.Stop()
	for {
		b.mu.Lock()
		r := b.reqs[id]
		if r == nil {
			b.mu.Unlock()
			return Request{ID: id, State: Cancelled}
		}
		done := r.done
		b.mu.Unlock()
		select {
		case <-done:
			b.mu.Lock()
			v := view(r)
			b.mu.Unlock()
			if v.State == Redirected && v.Next != "" {
				id = v.Next
				continue
			}
			return v
		case <-deadline.C:
			b.expire(id)
			b.mu.Lock()
			v := view(b.reqs[id])
			b.mu.Unlock()
			return v
		case <-ctx.Done():
			b.expire(id)
			b.mu.Lock()
			v := view(b.reqs[id])
			b.mu.Unlock()
			v.State = Cancelled
			return v
		}
	}
}

// expire cancels a request that is still pending.
func (b *Broker) expire(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if r := b.reqs[id]; r != nil && r.State == Pending {
		b.finish(r, Expired)
		b.audit("research.expired", r.ID, map[string]any{"tool": r.Tool, "app": r.AppID})
	}
}

// EndSession cancels everything bound to an owner session.
func (b *Broker) EndSession(session string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	for _, r := range b.reqs {
		if r.Session == session && r.State == Pending {
			b.finish(r, Cancelled)
		}
	}
	for _, c := range b.caps {
		if c.Session == session {
			c.Revoked = true
		}
	}
}

// RevokeApp revokes an app's capability and cancels its pending requests.
func (b *Broker) RevokeApp(appID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	for _, c := range b.caps {
		if c.AppID == appID {
			c.Revoked = true
		}
	}
	for _, r := range b.reqs {
		if r.AppID == appID && r.State == Pending {
			b.finish(r, Cancelled)
		}
	}
}

// Issue creates a capability for an app bound to the enabling session.
func (b *Broker) Issue(appID, session string) *Capability {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	for _, c := range b.caps {
		if c.AppID == appID {
			c.Revoked = true
		}
	}
	tok := make([]byte, 24)
	_, _ = rand.Read(tok)
	c := &Capability{Token: hex.EncodeToString(tok), AppID: appID, Session: session, Issued: b.now().UTC().Format(time.RFC3339)}
	b.caps[c.Token] = c
	b.audit("research.enabled", appID, nil)
	return c
}

// Resolve maps a presented capability to its app and session.
func (b *Broker) Resolve(token, appID string) (*Capability, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	c, ok := b.caps[token]
	if !ok || c.Revoked || c.AppID != appID {
		return nil, ErrCap
	}
	cp := *c
	return &cp, nil
}

// Enabled lists apps with an active capability.
func (b *Broker) Enabled() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	var out []string
	for _, c := range b.caps {
		if !c.Revoked {
			out = append(out, c.AppID)
		}
	}
	sort.Strings(out)
	return out
}
