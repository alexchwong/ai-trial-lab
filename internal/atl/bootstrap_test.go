package atl

import (
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/routes"

	"github.com/alexchwong/ai-trial-lab/internal/testutil"
)

const bootDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"

func TestRetiredInstallerRoutesHaveNoEngineEffects(t *testing.T) {
	fe := testutil.NewFakeEngine()
	c := newClientWith(t, Options{Engine: fe})
	const historical = `{"image":"ghcr.io/openclaw/openclaw@sha256:historical","version":"recorded"}`
	if err := c.l.S.SetSetting("bootstrap", historical, -1); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/v1/bootstrap/plan", "/api/v1/bootstrap/approve"} {
		var result apiError
		if status := c.do("POST", path, struct{}{}, nil, &result); status != 409 || result.Code != "installer_retired" {
			t.Fatalf("%s returned %d %+v", path, status, result)
		}
	}
	route, err := c.l.Routes.Create(routes.ChatGPT, "ChatGPT", "gpt-x", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []struct{ method, suffix string }{
		{"POST", "/check"},
		{"POST", "/sign-in"},
		{"GET", "/sign-in/status"},
		{"POST", "/sign-out"},
	} {
		var result apiError
		if got := c.do(endpoint.method, "/api/v1/routes/"+route.ID+endpoint.suffix, nil, nil, &result); got != 409 || result.Code != "installer_retired" {
			t.Fatalf("%s returned %d %+v", endpoint.suffix, got, result)
		}
	}
	var status struct {
		Deterministic bool `json:"deterministic_setup"`
		Bootstrap     struct{ State string }
	}
	if got := c.do("GET", "/api/v1/bootstrap", nil, nil, &status); got != 200 || status.Bootstrap.State != "ready" || !status.Deterministic {
		t.Fatalf("management failed to start without the retired installer: %d %+v", got, status)
	}
	saved, _, err := c.l.S.GetSetting("bootstrap")
	if err != nil || saved != historical || fe.CallsWith("pull")+fe.CallsWith("create")+fe.CallsWith("start")+fe.CallsWith("exec") != 0 {
		t.Fatalf("setup changed historical records or touched the engine: %q %v", saved, err)
	}
}
