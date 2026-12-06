// Package routes manages model routes (spec v1.3 §3): ChatGPT subscription,
// Claude subscription (experimental), local model and OpenRouter, each a
// distinct route. No paid route starts enabled, nothing ever falls back to
// another route, and every use is preceded by a policy preflight.
package routes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// Kinds.
const (
	ChatGPT    = "chatgpt_subscription"
	Claude     = "claude_subscription"
	Local      = "local"
	OpenRouter = "openrouter"
)

// Connection states.
const (
	NotChecked  = "not_checked"
	Verified    = "verified"
	Failed      = "failed"
	NeedsSignIn = "needs_sign_in"
)

// Quota reading states. A known zero is distinct from stale and unknown.
const (
	QuotaKnown   = "known"
	QuotaStale   = "stale"
	QuotaUnknown = "unknown"
	StaleAfter   = 30 * time.Minute
)

// Cap is a provider-reported spending cap, in integer millionths of USD.
type Cap struct {
	Verified        bool   `json:"verified"`
	LimitMicros     int64  `json:"limit_micros"`
	RemainingMicros *int64 `json:"remaining_micros"`
	UsageMicros     int64  `json:"usage_micros"`
	Currency        string `json:"currency"`
	Reset           string `json:"reset"`
	CheckedAt       string `json:"checked_at"`
}

// Evidence is one recorded observation about a route.
type Evidence struct {
	At     string `json:"at"`
	Kind   string `json:"kind"` // config, policy, functional_call, sign_in, cap, revocation
	Result string `json:"result"`
	Detail string `json:"detail"`
}

// Route is one configured route.
type Route struct {
	ID           string     `json:"id"`
	Kind         string     `json:"kind"`
	Label        string     `json:"label"`
	Model        string     `json:"model"`
	Endpoint     string     `json:"endpoint,omitempty"`
	BillingBasis string     `json:"billing_basis"`
	Enabled      bool       `json:"enabled"`
	Experimental bool       `json:"experimental"`
	Connection   string     `json:"connection"`
	Cap          *Cap       `json:"cap,omitempty"`
	QuotaState   string     `json:"quota_state"`
	Evidence     []Evidence `json:"evidence"`
	Consumers    []string   `json:"consumers"`
	SecretName   string     `json:"secret_name,omitempty"`
	CheckedAt    string     `json:"checked_at,omitempty"`
	Version      int64      `json:"version"`
}

// BillingFor returns the billing basis shown before any model call.
func BillingFor(kind string) string {
	switch kind {
	case ChatGPT:
		return "ChatGPT subscription (plan usage limits; no per-token charge expected)"
	case Claude:
		return "Claude subscription — experimental: billing basis unknown"
	case Local:
		return "Local model on this computer (no provider charge)"
	case OpenRouter:
		return "OpenRouter pay-per-use, limited by the key's provider-enforced cap"
	}
	return "unknown"
}

// KnownBilling reports whether the billing basis is determinate. Claude
// subscription billing is unknown; it is never accepted under a policy that
// requires known billing.
func KnownBilling(r Route) bool { return r.Kind != Claude }

// Manager stores routes.
type Manager struct {
	S              *store.Store
	HTTP           *http.Client
	OpenRouterBase string
	Now            func() time.Time
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// Errors.
var (
	ErrNotFound  = errors.New("route not found")
	ErrBlocked   = errors.New("route blocked")
	ErrUncapped  = errors.New("this OpenRouter key has no provider-enforced spending cap; set a limit on the key at OpenRouter, then check again")
	ErrExhausted = errors.New("quota exhausted")
)

// Create adds a disabled route.
func (m *Manager) Create(kind, label, model, endpoint string) (Route, error) {
	switch kind {
	case ChatGPT, Claude, OpenRouter:
	case Local:
		u, err := url.Parse(endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
			return Route{}, errors.New("a local route needs the explicit endpoint URL of the selected local server")
		}
	default:
		return Route{}, fmt.Errorf("unsupported route kind %q", kind)
	}
	if strings.TrimSpace(model) == "" {
		return Route{}, errors.New("choose a model")
	}
	r := Route{ID: store.NewID("route"), Kind: kind, Label: label, Model: model, Endpoint: endpoint,
		BillingBasis: BillingFor(kind), Experimental: kind == Claude, Connection: NotChecked}
	if kind == OpenRouter {
		r.SecretName = "OPENROUTER_" + strings.ToUpper(strings.TrimPrefix(r.ID, "route_"))
	}
	now := store.Now()
	_, _, err := m.S.DB.Exec(`INSERT INTO route(id,kind,label,model,endpoint,billing_basis,enabled,experimental,connection,secret_name,updated_at)
VALUES(?,?,?,?,?,?,0,?,?,?,?)`, r.ID, kind, label, model, nullable(endpoint), r.BillingBasis, r.Experimental, NotChecked, nullable(r.SecretName), now)
	if err != nil {
		return Route{}, err
	}
	return m.Get(r.ID)
}

// Get returns a route.
func (m *Manager) Get(id string) (Route, error) {
	row, err := m.S.DB.QueryRow("SELECT * FROM route WHERE id=?", id)
	if errors.Is(err, sqlite.ErrNoRows) {
		return Route{}, ErrNotFound
	}
	if err != nil {
		return Route{}, err
	}
	return m.fromRow(row), nil
}

// List returns all routes.
func (m *Manager) List() ([]Route, error) {
	rows, err := m.S.DB.Query("SELECT * FROM route ORDER BY kind, label")
	if err != nil {
		return nil, err
	}
	out := []Route{}
	for _, r := range rows {
		out = append(out, m.fromRow(r))
	}
	return out, nil
}

func (m *Manager) fromRow(row sqlite.Row) Route {
	r := Route{ID: row.Str("id"), Kind: row.Str("kind"), Label: row.Str("label"), Model: row.Str("model"), Endpoint: row.Str("endpoint"),
		BillingBasis: row.Str("billing_basis"), Enabled: row.Int("enabled") == 1, Experimental: row.Int("experimental") == 1,
		Connection: row.Str("connection"), SecretName: row.Str("secret_name"), CheckedAt: row.Str("checked_at"), Version: row.Int("version")}
	if c := row.Str("cap_json"); c != "" {
		r.Cap = &Cap{}
		_ = json.Unmarshal([]byte(c), r.Cap)
	}
	_ = json.Unmarshal([]byte(row.Str("evidence_json")), &r.Evidence)
	_ = json.Unmarshal([]byte(row.Str("consumers_json")), &r.Consumers)
	if r.Evidence == nil {
		r.Evidence = []Evidence{}
	}
	if r.Consumers == nil {
		r.Consumers = []string{}
	}
	r.QuotaState = QuotaStateOf(r.Cap, m.now())
	return r
}

// QuotaStateOf classifies a cap reading.
func QuotaStateOf(c *Cap, now time.Time) string {
	if c == nil || c.RemainingMicros == nil {
		return QuotaUnknown
	}
	t, err := time.Parse(time.RFC3339Nano, c.CheckedAt)
	if err != nil || now.Sub(t) > StaleAfter {
		return QuotaStale
	}
	return QuotaKnown
}

func (m *Manager) update(id string, fn func(r *Route) error) (Route, error) {
	var out Route
	err := m.S.DB.Tx(func(tx *sqlite.Tx) error {
		row, err := tx.QueryRow("SELECT * FROM route WHERE id=?", id)
		if err != nil {
			return ErrNotFound
		}
		r := m.fromRow(row)
		if err := fn(&r); err != nil {
			return err
		}
		capJ := ""
		if r.Cap != nil {
			b, _ := json.Marshal(r.Cap)
			capJ = string(b)
		}
		if len(r.Evidence) > 50 {
			r.Evidence = r.Evidence[len(r.Evidence)-50:]
		}
		ev, _ := json.Marshal(r.Evidence)
		cons, _ := json.Marshal(r.Consumers)
		_, _, err = tx.Exec(`UPDATE route SET enabled=?, connection=?, cap_json=?, evidence_json=?, consumers_json=?, checked_at=?,
updated_at=?, version=version+1 WHERE id=?`, r.Enabled, r.Connection, nullable(capJ), string(ev), string(cons), nullable(r.CheckedAt), store.Now(), id)
		out = r
		return err
	})
	if err != nil {
		return Route{}, err
	}
	return m.Get(out.ID)
}

// Record appends evidence and sets the connection state.
func (m *Manager) Record(id, kind, result, detail, connection string) (Route, error) {
	return m.update(id, func(r *Route) error {
		r.Evidence = append(r.Evidence, Evidence{At: store.Now(), Kind: kind, Result: result, Detail: detail})
		if connection != "" {
			r.Connection = connection
			r.CheckedAt = store.Now()
		}
		return nil
	})
}

// SetCap stores a cap reading.
func (m *Manager) SetCap(id string, c *Cap) (Route, error) {
	return m.update(id, func(r *Route) error {
		r.Cap = c
		r.Evidence = append(r.Evidence, Evidence{At: store.Now(), Kind: "cap", Result: fmt.Sprint(c.Verified), Detail: fmt.Sprintf("limit %d µ%s", c.LimitMicros, c.Currency)})
		return nil
	})
}

// Enable enables a route after its preflight has verified it. Enabling an
// OpenRouter route requires a verified provider-reported cap.
func (m *Manager) Enable(id string, on bool) (Route, error) {
	return m.update(id, func(r *Route) error {
		if on {
			if r.Connection != Verified {
				return fmt.Errorf("%w: run Check connection first", ErrBlocked)
			}
			if r.Kind == OpenRouter && (r.Cap == nil || !r.Cap.Verified) {
				return ErrUncapped
			}
		}
		r.Enabled = on
		r.Evidence = append(r.Evidence, Evidence{At: store.Now(), Kind: "policy", Result: map[bool]string{true: "enabled", false: "disabled"}[on]})
		return nil
	})
}

// Approve records explicit approval of a consumer ("installer" or an app ID).
func (m *Manager) Approve(id, consumer string, on bool) (Route, error) {
	return m.update(id, func(r *Route) error {
		var keep []string
		for _, c := range r.Consumers {
			if c != consumer {
				keep = append(keep, c)
			}
		}
		if on {
			keep = append(keep, consumer)
		}
		r.Consumers = keep
		return nil
	})
}

// Preflight is the policy check before any model call. It never selects a
// substitute route.
type Preflight struct {
	OK      bool     `json:"ok"`
	Route   Route    `json:"route"`
	Reasons []string `json:"reasons"`
}

// Check runs the policy preflight for consumer. requireKnownBilling applies
// the subscription-only policy (indeterminate billing stops the work).
func (m *Manager) Check(id, consumer string, requireKnownBilling bool, functional bool) Preflight {
	r, err := m.Get(id)
	if err != nil {
		return Preflight{Reasons: []string{"route not found"}}
	}
	p := Preflight{Route: r}
	if !functional && !r.Enabled {
		p.Reasons = append(p.Reasons, "route is disabled")
	}
	if !functional && r.Connection != Verified {
		p.Reasons = append(p.Reasons, "connection not verified ("+r.Connection+")")
	}
	if !contains(r.Consumers, consumer) {
		p.Reasons = append(p.Reasons, "route is not approved for "+consumer)
	}
	if requireKnownBilling && !KnownBilling(r) {
		p.Reasons = append(p.Reasons, "billing basis is indeterminate under a known-billing policy")
	}
	if r.Kind == OpenRouter {
		switch {
		case r.Cap == nil || !r.Cap.Verified:
			p.Reasons = append(p.Reasons, "no verified provider-reported spending cap")
		case r.Cap.RemainingMicros != nil && *r.Cap.RemainingMicros <= 0:
			p.Reasons = append(p.Reasons, "quota exhausted (provider reports zero remaining)")
		case QuotaStateOf(r.Cap, m.now()) != QuotaKnown:
			p.Reasons = append(p.Reasons, "quota reading is "+QuotaStateOf(r.Cap, m.now())+"; refresh the cap")
		}
	}
	p.OK = len(p.Reasons) == 0
	return p
}

// CheckOpenRouterKey reads the key's own cap with the key itself.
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
	c := &Cap{UsageMicros: micros(body.Data.Usage), CheckedAt: store.Now(), Currency: "USD"}
	if body.Data.Limit != nil && *body.Data.Limit > 0 {
		c.Verified = true
		c.LimitMicros = micros(*body.Data.Limit)
		if body.Data.LimitRemaining != nil {
			v := micros(*body.Data.LimitRemaining)
			c.RemainingMicros = &v
		}
		c.Reset = "none"
		if body.Data.LimitReset != nil {
			c.Reset = *body.Data.LimitReset
		}
	}
	return c, nil
}

func micros(usd float64) int64 { return int64(usd*1e6 + 0.5) }

// RecordCharge records a charge attribution; amount nil means unknown.
func (m *Manager) RecordCharge(routeID, consumer, opID string, amount *int64, currency, basis string) {
	var a any
	if amount != nil {
		a = *amount
	}
	_, _, _ = m.S.DB.Exec("INSERT INTO route_charge(route_id,consumer,operation_id,amount_micros,currency,basis,at) VALUES(?,?,?,?,?,?,?)",
		routeID, consumer, nullable(opID), a, nullable(currency), basis, store.Now())
}

// Charge is one recorded charge.
type Charge struct {
	RouteID     string `json:"route_id"`
	Consumer    string `json:"consumer"`
	OperationID string `json:"operation_id"`
	Amount      *int64 `json:"amount_micros"`
	Currency    string `json:"currency"`
	Basis       string `json:"basis"`
	At          string `json:"at"`
}

// Charges lists charges for an operation or route.
func (m *Manager) Charges(opID string) ([]Charge, error) {
	rows, err := m.S.DB.Query("SELECT * FROM route_charge WHERE operation_id=? ORDER BY id", opID)
	if err != nil {
		return nil, err
	}
	out := []Charge{}
	for _, r := range rows {
		c := Charge{RouteID: r.Str("route_id"), Consumer: r.Str("consumer"), OperationID: r.Str("operation_id"), Currency: r.Str("currency"), Basis: r.Str("basis"), At: r.Str("at")}
		if v, ok := r["amount_micros"].(int64); ok {
			c.Amount = &v
		}
		out = append(out, c)
	}
	return out, nil
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
