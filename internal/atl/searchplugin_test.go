package atl

import (
	"strings"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/testutil"
)

func TestSettingsKeepAppliedRouteAndRevokeSearchRelay(t *testing.T) {
	fe := testutil.NewFakeEngine()
	c := newClientWith(t, Options{Engine: fe})
	if err := c.l.S.SetSetting("instance.installer.route", "r1@3|search=true", -1); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	for _, subject := range []string{installer.Installer, installer.SearchSubject} {
		if err := c.l.SB.EnsureAppNetwork(ctx, subject); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.l.SB.EnsureLinkRole(ctx, sandbox.SearchLinkRole, installer.Installer, "installer", installer.SearchSubject,
		"search", installer.SearchContainer(), 8080, "approved-search"); err != nil {
		t.Fatal(err)
	}
	name := sandbox.ContainerName(installer.Installer, sandbox.SearchLinkRole+"_"+installer.SearchSubject)
	relay, err := c.l.Eng.ContainerState(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if code := c.do("POST", "/api/v1/settings", map[string]string{"search.enabled": "false"}, nil, nil); code != 200 {
		t.Fatalf("settings: %d", code)
	}
	if v, _, _ := c.l.S.GetSetting("instance.installer.route"); !strings.HasPrefix(v, "r1@") {
		t.Fatalf("settings save cleared the applied route identity: %q", v)
	}
	if _, ok := fe.Containers[relay.ID]; ok {
		t.Fatal("turning search off left the search relay in place")
	}
	var e apiError
	if code := c.do("POST", "/api/v1/settings", map[string]string{"search.destinations": "evil.example:443"}, nil, &e); code != 400 {
		t.Fatalf("retired search destinations accepted: %d", code)
	}
}
