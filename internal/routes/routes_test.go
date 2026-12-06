package routes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/store"
)

func mgr(t *testing.T) *Manager {
	s, err := store.Open(filepath.Join(t.TempDir(), "atl.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return &Manager{S: s}
}

func TestRoutesStartDisabledAndNeverFallBack(t *testing.T) {
	m := mgr(t)
	r, _ := m.Create(OpenRouter, "OR", "x/y", "")
	if r.Enabled {
		t.Fatal("paid route enabled at creation")
	}
	if _, err := m.Enable(r.ID, true); err == nil {
		t.Fatal("unverified route enabled")
	}
	m.Record(r.ID, "functional_call", "pass", "", Verified)
	if _, err := m.Enable(r.ID, true); err != ErrUncapped {
		t.Fatalf("uncapped OpenRouter enabled: %v", err)
	}
	zero := int64(0)
	m.SetCap(r.ID, &Cap{Verified: true, LimitMicros: 5e6, RemainingMicros: &zero, CheckedAt: store.Now(), Currency: "USD"})
	m.Enable(r.ID, true)
	m.Approve(r.ID, "installer", true)
	p := m.Check(r.ID, "installer", true, false)
	if p.OK || !strings.Contains(strings.Join(p.Reasons, ";"), "quota exhausted") {
		t.Fatalf("exhausted quota allowed: %+v", p)
	}
	if p := m.Check(r.ID, "app_x", false, false); p.OK {
		t.Fatal("unapproved consumer allowed")
	}
	c, _ := m.Create(Claude, "Claude", "sonnet", "")
	if !c.Experimental || KnownBilling(c) {
		t.Fatal("Claude billing must be experimental and unknown")
	}
	m.Record(c.ID, "functional_call", "pass", "", Verified)
	m.Enable(c.ID, true)
	m.Approve(c.ID, "installer", true)
	if p := m.Check(c.ID, "installer", true, false); p.OK {
		t.Fatal("indeterminate billing accepted under known-billing policy")
	}
	if p := m.Check(c.ID, "installer", false, false); !p.OK {
		t.Fatalf("%+v", p)
	}
	if _, err := m.Create(Local, "L", "m", "file:///x"); err == nil {
		t.Fatal("non-http local endpoint accepted")
	}
}

func TestQuotaStates(t *testing.T) {
	now := time.Now()
	v := int64(0)
	if QuotaStateOf(nil, now) != QuotaUnknown {
		t.Fatal("nil cap")
	}
	if QuotaStateOf(&Cap{RemainingMicros: &v, CheckedAt: now.UTC().Format(time.RFC3339Nano)}, now) != QuotaKnown {
		t.Fatal("known zero")
	}
	if QuotaStateOf(&Cap{RemainingMicros: &v, CheckedAt: now.Add(-time.Hour).UTC().Format(time.RFC3339Nano)}, now) != QuotaStale {
		t.Fatal("stale")
	}
}

func TestOpenRouterCapCheck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer capped" {
			w.Write([]byte(`{"data":{"limit":null,"usage":1}}`))
			return
		}
		w.Write([]byte(`{"data":{"limit":10,"limit_remaining":2.5,"usage":7.5}}`))
	}))
	defer srv.Close()
	m := mgr(t)
	m.OpenRouterBase = srv.URL
	c, err := m.CheckOpenRouterKey(context.Background(), "capped")
	if err != nil || !c.Verified || c.LimitMicros != 10e6 || *c.RemainingMicros != 2.5e6 {
		t.Fatalf("%v %+v", err, c)
	}
	c, _ = m.CheckOpenRouterKey(context.Background(), "uncapped")
	if c.Verified {
		t.Fatal("uncapped key verified")
	}
}
