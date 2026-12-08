package atl

import (
	"net/http"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/catalogue"
)

func TestShopRejectsPrivateInputsAndSavesAnObservedSelectionIdempotently(t *testing.T) {
	client := newClient(t)
	var e apiError
	if code := client.do("POST", "/api/v1/catalogue/discover", map[string]any{
		"query": "Find an app", "route_id": "route_missing", "approved_public_research": true,
		"resource_ids": []string{"private-file"},
	}, nil, &e); code != http.StatusBadRequest || e.Code != "discovery_input" {
		t.Fatalf("private resources admitted: %d %+v", code, e)
	}
	item := catalogue.Entry{ID: "test-project", Name: "Test Project", OfficialURL: "https://example.com/project",
		Category: "Other", Description: "Project with a verified homepage.", LinkVerified: true}
	var saved catalogue.Entry
	if code := client.do("POST", "/api/v1/catalogue/save/"+item.ID, nil, nil, &e); code != http.StatusConflict {
		t.Fatalf("unobserved selection accepted: %d", code)
	}
	client.l.sessions.mu.Lock()
	s := client.l.sessions.sessions[client.cookie.Value]
	s.discovered, s.discoveryExpiry = []catalogue.Entry{item}, time.Now().Add(time.Minute)
	client.l.sessions.sessions[client.cookie.Value] = s
	client.l.sessions.mu.Unlock()
	for range 2 {
		if code := client.do("POST", "/api/v1/catalogue/save/"+item.ID, nil, nil, &saved); code != http.StatusOK || saved.ID != item.ID {
			t.Fatalf("save returned %d %+v", code, saved)
		}
	}
	entries, err := client.l.shopEntries()
	if err != nil || len(entries) != len(client.l.Cat.Entries)+1 {
		t.Fatalf("saved project duplicated or lost: %d, %v", len(entries), err)
	}
	apps, err := client.l.S.DB.Query("SELECT id FROM app")
	if err != nil || len(apps) != 0 {
		t.Fatalf("catalogue save created an app: %v, %v", apps, err)
	}
}
