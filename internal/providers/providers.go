// Package providers tracks model/billing routes, their connection states
// and quota readings (spec §3). It never infers a cap from local token
// estimates and never falls back from one route to another.
package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// Connection states shown distinctly in the UI.
const (
	Eligible  = "eligible"
	Connected = "connected"
	Expired   = "expired"
	Blocked   = "blocked_by_policy"
	Unknown   = "unknown"
)

// Route kinds.
const (
	ChatGPTPlan = "chatgpt_plan"
	ClaudePlan  = "claude_plan" // experimental, billing unknown (spec v1.1 §3)
	OpenRouter  = "openrouter"
	Local       = "local"
)

// Route is one configured route.
type Route struct {
	ID           string          `json:"id"`
	AppID        string          `json:"app_id"`
	Provider     string          `json:"provider"`
	Kind         string          `json:"kind"`
	State        string          `json:"state"`
	Experimental bool            `json:"experimental"`
	Enabled      bool            `json:"enabled"`
	SecretRef    string          `json:"secret_ref,omitempty"`
	Cap          *Cap            `json:"cap,omitempty"`
	BillingNote  string          `json:"billing_note"`
	Version      int64           `json:"version"`
}

// Cap is a provider-enforced spending limit read back from the provider.
type Cap struct {
	Verified bool    `json:"verified"`
	LimitUSD float64 `json:"limit_usd"`
	// RemainingUSD is nil when the provider did not report a balance. A
	// reported zero is a known zero.
	RemainingUSD *float64 `json:"remaining_usd"`
	// BalanceReported marks readings taken since the balance became
	// nullable. Older stored readings lack it, and their zero is ambiguous.
	BalanceReported bool    `json:"balance_reported"`
	UsageUSD        float64 `json:"usage_usd"`
	Reset           string  `json:"reset"`
	CheckedAt       string  `json:"checked_at"`
}

// Normalize treats a legacy reading without the balance marker as
// unavailable until it is refreshed.
func (c *Cap) Normalize() {
	if c != nil && !c.BalanceReported {
		c.RemainingUSD = nil
	}
}

// Quota reading states shown to the owner. A known zero is distinct from
// stale and unavailable readings.
const (
	QuotaKnown       = "known"
	QuotaStale       = "stale"
	QuotaUnavailable = "unavailable"
)

// StaleAfter is how old a reading can be before it is shown as stale.
const StaleAfter = 30 * time.Minute

// QuotaState classifies a reading taken at checkedAt.
func QuotaState(c *Cap, checkedAt string, now time.Time) string {
	if c == nil || c.RemainingUSD == nil {
		return QuotaUnavailable
	}
	t, err := time.Parse(time.RFC3339Nano, checkedAt)
	if err != nil || now.Sub(t) > StaleAfter {
		return QuotaStale
	}
	return QuotaKnown
}

// Scope returns whether a route kind is lab-wide or configured per app.
func Scope(kind string) string {
	if kind == OpenRouter {
		return "app"
	}
	return "lab"
}

// SignInNotObserved is the label for app-managed subscription sign-in.
const SignInNotObserved = "Sign-in not observed by ATL"

// ChangeEffect explains what enabling or disabling a route changes, based
// on how the lab enforces it: route enablement is checked when an install
// or update plan is prepared; an installed app keeps the route, sign-in or
// key copy it was deployed with until it is updated or removed.
func ChangeEffect(r Route, enable bool) string {
	switch {
	case r.Kind == OpenRouter && enable:
		return "Applies to " + r.AppID + " only: its new install or update plans can use this capped key. An installed copy picks it up only after an update."
	case r.Kind == OpenRouter:
		return "Stops new plans for " + r.AppID + " using OpenRouter. If " + r.AppID + " already runs with this key, it keeps its copy until its containers are recreated by an update or removal. Revoke the key at OpenRouter to stop it immediately."
	case r.Kind == Local:
		if enable {
			return "Lab-wide: apps that offer a local model route can use it in new plans. No provider requests."
		}
		return "Lab-wide: new plans can no longer choose the local route. Installed apps keep their approved route until updated."
	case enable:
		return "Lab-wide: makes this route available to every app that offers it, in new install and update plans. Sign-in happens inside each app; ATL does not observe it."
	}
	return "Lab-wide: new install and update plans can no longer choose this route. Apps already installed with it keep their own sign-in and keep working until they are updated or removed; sign out in the app or at the provider to stop them now."
}

// Manager stores routes.
type Manager struct {
	S    *store.Store
	HTTP *http.Client
	// OpenRouterBase defaults to https://openrouter.ai; tests override it.
	OpenRouterBase string
}

// BillingNote returns plain-language billing text for a route kind.
func BillingNote(kind string) string {
	switch kind {
	case ChatGPTPlan:
		return "Uses your ChatGPT plan allowance through the app's own sign-in. No automatic paid fallback."
	case ClaudePlan:
		return "EXPERIMENTAL. Billing is unverified: Anthropic's treatment of plan usage through third-party agents has changed during 2026 and may be billed as extra usage. Not covered by release testing."
	case OpenRouter:
		return "Pay-as-you-go through a dedicated OpenRouter key with a provider-enforced cap. Disabled until you enable it for this app."
	case Local:
		return "Runs on this computer. No cloud entitlement or provider requests."
	}
	return "Unknown billing."
}

// Upsert creates or updates a route; experimental routes start disabled.
func (m *Manager) Upsert(r Route, expectVersion int64) error {
	if r.Kind == ClaudePlan {
		r.Experimental = true
	}
	capJSON := ""
	if r.Cap != nil {
		b, _ := json.Marshal(r.Cap)
		capJSON = string(b)
	}
	return m.S.DB.Tx(func(tx *sqlite.Tx) error {
		row, err := tx.QueryRow("SELECT version FROM provider_route WHERE id=?", r.ID)
		if errors.Is(err, sqlite.ErrNoRows) {
			_, _, err = tx.Exec(`INSERT INTO provider_route(id,app_id,provider,kind,state,experimental,enabled,secret_ref,cap_json,updated_at)
				VALUES(?,?,?,?,?,?,?,?,?,?)`, r.ID, nullable(r.AppID), r.Provider, r.Kind, r.State, r.Experimental, r.Enabled,
				nullable(r.SecretRef), nullable(capJSON), store.Now())
			return err
		}
		if err != nil {
			return err
		}
		if expectVersion >= 0 && row.Int("version") != expectVersion {
			return store.ErrStale
		}
		_, _, err = tx.Exec(`UPDATE provider_route SET state=?, enabled=?, secret_ref=?, cap_json=?, updated_at=?, version=version+1 WHERE id=?`,
			r.State, r.Enabled, nullable(r.SecretRef), nullable(capJSON), store.Now(), r.ID)
		return err
	})
}

// List returns all routes.
func (m *Manager) List() ([]Route, error) {
	rows, err := m.S.DB.Query("SELECT * FROM provider_route ORDER BY id")
	if err != nil {
		return nil, err
	}
	var out []Route
	for _, r := range rows {
		rt := Route{ID: r.Str("id"), AppID: r.Str("app_id"), Provider: r.Str("provider"), Kind: r.Str("kind"), State: r.Str("state"),
			Experimental: r.Int("experimental") == 1, Enabled: r.Int("enabled") == 1, SecretRef: r.Str("secret_ref"), Version: r.Int("version")}
		if c := r.Str("cap_json"); c != "" {
			rt.Cap = &Cap{}
			_ = json.Unmarshal([]byte(c), rt.Cap)
			rt.Cap.Normalize()
		}
		rt.BillingNote = BillingNote(rt.Kind)
		out = append(out, rt)
	}
	return out, nil
}

// Get returns one route.
func (m *Manager) Get(id string) (Route, error) {
	rs, err := m.List()
	if err != nil {
		return Route{}, err
	}
	for _, r := range rs {
		if r.ID == id {
			return r, nil
		}
	}
	return Route{}, fmt.Errorf("route %s not found", id)
}

// CheckOpenRouterKey reads the key's own limit with the key itself
// (GET /api/v1/key). A management key is never requested. A route is
// labelled capped only when the provider reports a positive limit.
func (m *Manager) CheckOpenRouterKey(ctx context.Context, key string) (*Cap, error) {
	base := m.OpenRouterBase
	if base == "" {
		base = "https://openrouter.ai"
	}
	hc := m.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second}
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/key", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not reach OpenRouter: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, errors.New("OpenRouter rejected the key")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OpenRouter returned %s", resp.Status)
	}
	var body struct {
		Data struct {
			Limit          *float64 `json:"limit"`
			LimitRemaining *float64 `json:"limit_remaining"`
			LimitReset     *string  `json:"limit_reset"`
			Usage          float64  `json:"usage"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	c := &Cap{UsageUSD: body.Data.Usage, CheckedAt: store.Now(), BalanceReported: true}
	if body.Data.Limit != nil && *body.Data.Limit > 0 {
		c.Verified = true
		c.LimitUSD = *body.Data.Limit
		if body.Data.LimitRemaining != nil {
			v := *body.Data.LimitRemaining
			c.RemainingUSD = &v
		}
		if body.Data.LimitReset != nil {
			c.Reset = *body.Data.LimitReset
		} else {
			c.Reset = "none"
		}
	}
	return c, nil
}

// ErrUncapped means the key has no provider-enforced limit.
var ErrUncapped = errors.New("this key has no spending limit set at OpenRouter; set a limit on the key's settings page, then check again")

// Poller limits quota polling to active, authorised cloud routes, at most
// once per minute per route, with exponential backoff on failure. Private
// sessions make no provider requests.
type Poller struct {
	mu      sync.Mutex
	next    map[string]time.Time
	backoff map[string]time.Duration
	Now     func() time.Time
}

// Allow reports whether a poll for route may run now. manual bypasses the
// interval but not backoff after errors.
func (p *Poller) Allow(routeID string, private, manual bool) bool {
	if private {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	if p.next == nil {
		p.next, p.backoff = map[string]time.Time{}, map[string]time.Duration{}
	}
	if n, ok := p.next[routeID]; ok && now.Before(n) {
		if !(manual && p.backoff[routeID] == 0) {
			return false
		}
	}
	p.next[routeID] = now.Add(time.Minute)
	return true
}

// Result records success or failure for backoff.
func (p *Poller) Result(routeID string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.next == nil {
		p.next, p.backoff = map[string]time.Time{}, map[string]time.Duration{}
	}
	if err == nil {
		p.backoff[routeID] = 0
		return
	}
	b := p.backoff[routeID]
	if b == 0 {
		b = 2 * time.Minute
	} else if b < time.Hour {
		b *= 2
	}
	p.backoff[routeID] = b
	p.next[routeID] = p.now().Add(b)
}

func (p *Poller) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// RecordSample stores a quota reading with its timestamp.
func (m *Manager) RecordSample(routeID string, body any) error {
	b, _ := json.Marshal(body)
	_, _, err := m.S.DB.Exec("INSERT INTO quota_sample(route_id,sampled_at,body_json) VALUES(?,?,?)", routeID, store.Now(), string(b))
	return err
}

// LatestSample returns the newest reading or nil ("unavailable").
func (m *Manager) LatestSample(routeID string) (map[string]any, error) {
	r, err := m.S.DB.QueryRow("SELECT sampled_at, body_json FROM quota_sample WHERE route_id=? ORDER BY id DESC LIMIT 1", routeID)
	if errors.Is(err, sqlite.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]any{"last_updated": r.Str("sampled_at")}
	var c Cap
	if err := json.Unmarshal([]byte(r.Str("body_json")), &c); err != nil {
		return out, nil
	}
	c.Normalize()
	out["reading"] = &c
	return out, nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
