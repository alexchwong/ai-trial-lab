package providers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/store"
)

func TestCheckOpenRouterKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/key" {
			t.Errorf("unexpected path %s (management endpoints must not be used)", r.URL.Path)
		}
		switch r.Header.Get("Authorization") {
		case "Bearer capped":
			w.Write([]byte(`{"data":{"limit":10,"limit_remaining":7.5,"limit_reset":"monthly","usage":2.5}}`))
		case "Bearer uncapped":
			w.Write([]byte(`{"data":{"limit":null,"limit_remaining":null,"usage":0}}`))
		default:
			w.WriteHeader(401)
		}
	}))
	defer srv.Close()
	s, _ := store.Open(filepath.Join(t.TempDir(), "db"))
	defer s.Close()
	m := &Manager{S: s, OpenRouterBase: srv.URL}
	c, err := m.CheckOpenRouterKey(context.Background(), "capped")
	if err != nil || !c.Verified || c.LimitUSD != 10 || c.RemainingUSD == nil || *c.RemainingUSD != 7.5 || c.Reset != "monthly" {
		t.Fatal(c, err)
	}
	c, err = m.CheckOpenRouterKey(context.Background(), "uncapped")
	if err != nil || c.Verified {
		t.Fatal("uncapped key labelled capped", c)
	}
	if _, err := m.CheckOpenRouterKey(context.Background(), "bad"); err == nil {
		t.Fatal("bad key accepted")
	}
}

func TestClaudePlanAlwaysExperimental(t *testing.T) {
	s, _ := store.Open(filepath.Join(t.TempDir(), "db"))
	defer s.Close()
	m := &Manager{S: s}
	_ = m.Upsert(Route{ID: "c", Provider: "anthropic", Kind: ClaudePlan, State: Unknown}, 0)
	r, _ := m.Get("c")
	if !r.Experimental || r.Enabled {
		t.Fatal(r)
	}
}

func TestPoller(t *testing.T) {
	now := time.Unix(0, 0)
	p := &Poller{Now: func() time.Time { return now }}
	if p.Allow("r", true, true) {
		t.Fatal("private session polled a provider")
	}
	if !p.Allow("r", false, false) || p.Allow("r", false, false) {
		t.Fatal("interval not enforced")
	}
	now = now.Add(61 * time.Second)
	if !p.Allow("r", false, false) {
		t.Fatal("poll after a minute refused")
	}
	p.Result("r", context.DeadlineExceeded)
	now = now.Add(90 * time.Second)
	if p.Allow("r", false, true) {
		t.Fatal("backoff ignored by manual refresh")
	}
	now = now.Add(time.Minute)
	if !p.Allow("r", false, false) {
		t.Fatal("poll after backoff refused")
	}
}

// A known zero balance, a balance the provider omitted, a legacy stored
// reading (ambiguous zero) and an old reading stay distinct.
func TestQuotaStates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer zero":
			w.Write([]byte(`{"data":{"limit":5,"limit_remaining":0,"usage":5}}`))
		case "Bearer omitted":
			w.Write([]byte(`{"data":{"limit":5,"usage":1}}`))
		}
	}))
	defer srv.Close()
	s, _ := store.Open(filepath.Join(t.TempDir(), "db"))
	defer s.Close()
	m := &Manager{S: s, OpenRouterBase: srv.URL}
	now := time.Now()
	zero, _ := m.CheckOpenRouterKey(context.Background(), "zero")
	if zero.RemainingUSD == nil || *zero.RemainingUSD != 0 || QuotaState(zero, zero.CheckedAt, now) != QuotaKnown {
		t.Fatal("known zero not reported as known", zero)
	}
	om, _ := m.CheckOpenRouterKey(context.Background(), "omitted")
	if om.RemainingUSD != nil || QuotaState(om, om.CheckedAt, now) != QuotaUnavailable {
		t.Fatal("omitted balance not unavailable", om)
	}
	if QuotaState(zero, now.Add(-2*StaleAfter).Format(time.RFC3339Nano), now) != QuotaStale {
		t.Fatal("old reading not stale")
	}
	_, _, _ = s.DB.Exec(`INSERT INTO quota_sample(route_id,sampled_at,body_json) VALUES('r','x','{"verified":true,"limit_usd":5,"remaining_usd":0}')`)
	smp, _ := m.LatestSample("r")
	if c := smp["reading"].(*Cap); c.RemainingUSD != nil {
		t.Fatal("legacy ambiguous zero shown as a known balance")
	}
}
