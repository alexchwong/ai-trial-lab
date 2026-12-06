package ops

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
)

// Amendment §3 first setup: the deterministic reconfiguration revokes
// external destinations, credentials and host publication, recreates the
// service on its internal network with fresh private state (its earlier
// state was cloud-capable), keeps the old state untouched and makes the
// endpoint eligible only after private verification.
func TestMakePrivateReconfiguresFirstEndpoint(t *testing.T) {
	h := newHarness(t)
	h.reply = h.apiProposal
	app := h.installApp("model")
	old := h.m.runtimeOf(app)
	if len(old.Allow) == 0 {
		t.Fatal("fixture should start cloud-capable")
	}
	p, err := h.m.PreviewLifecycle(context.Background(), app, ActMakePrivate)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Privatize.FreshState || !p.Privatize.RemovePublication || len(p.Privatize.RevokeGrants) != 2 {
		t.Fatalf("plan %+v", p.Privatize)
	}
	op, err := h.m.ConfirmLifecycle(context.Background(), p.ID, p.Digest, "mp")
	if err != nil {
		t.Fatal(err)
	}
	op = h.waitState(op.ID, Succeeded, Failed, Blocked)
	if op.State != Succeeded {
		t.Fatalf("%+v", op.Error)
	}
	rt := h.m.runtimeOf(app)
	if !rt.Private || len(rt.Allow) != 0 || len(rt.Volumes) != 1 || !strings.HasSuffix(rt.Volumes[0].Name, "-private") {
		t.Fatalf("runtime %+v", rt)
	}
	for _, p := range rt.Ports {
		if p.HostPort != 0 {
			t.Fatal("host publication kept")
		}
	}
	for _, c := range h.fe.Containers {
		if c.Labels[engine.LabelApp] == app && (c.Labels[engine.LabelRole] == "egress" || c.Labels[engine.LabelRole] == "publish") {
			t.Fatalf("%s survived", c.Labels[engine.LabelRole])
		}
	}
	if _, ok := h.fe.Volumes[old.Volumes[0].Name]; !ok {
		t.Fatal("earlier state deleted")
	}
	if _, err := h.m.PrivateEligible(context.Background(), app); err != nil {
		t.Fatalf("not eligible: %v", err)
	}
}

// Amendment §3 private local links: a private consumer reaches a private
// provider only over a fixed-target relay; revoking the grant stops it.
func TestPrivateConsumerLinkAndRevocation(t *testing.T) {
	h := newHarness(t)
	route := h.privateRoute()
	provider := h.lastPrivateProvider
	eps, _ := h.m.Reg.List("endpoint")
	var epID string
	for _, e := range eps {
		if e.Owner == provider {
			epID = e.ID
		}
	}
	h.reply = func(p string) string {
		return h.proposalJSON(p, func(pp map[string]any) {
			app := regexp.MustCompile(`app_[0-9a-f]{20}`).FindString(h.lastApp())
			var keep []any
			for _, g := range pp["grants"].([]any) {
				if g.(map[string]any)["id"] != "g_pub" {
					keep = append(keep, g)
				}
			}
			pp["grants"] = append(keep, map[string]any{"id": "g_ep", "resource_id": epID, "subject": app, "mode": "connect", "destination": nil, "scope": "runtime"})
			pp["steps"].([]any)[1].(map[string]any)["params"].(map[string]any)["network_grant_ids"] = []any{"g_ep"}
		})
	}
	op := h.create("c", map[string]any{"private": true, "installer_route_id": route.ID, "resource_ids": []string{h.inbox.ID, epID}})
	op = h.waitState(op.ID, AwaitingApproval)
	h.approve(op)
	op = h.waitState(op.ID, Succeeded, Failed)
	if op.State != Succeeded {
		t.Fatalf("%+v", op.Error)
	}
	consumer := op.AppID
	rt := h.m.runtimeOf(consumer)
	if len(rt.Links) != 1 || len(rt.Allow) != 0 {
		t.Fatalf("runtime %+v", rt)
	}
	var relay *struct{ nets []string }
	for _, c := range h.fe.Containers {
		if c.Labels[engine.LabelRole] == "link" && c.Labels[engine.LabelApp] == consumer {
			relay = &struct{ nets []string }{c.Networks}
			if c.Labels[engine.LabelProvider] != provider || c.Cmd[0] != "relay" {
				t.Fatalf("relay %+v", c)
			}
		}
	}
	if relay == nil || len(relay.nets) != 2 || relay.nets[0] != "atl_app_"+consumer || relay.nets[1] != "atl_app_"+provider {
		t.Fatalf("relay networks %+v", relay)
	}
	gs, _ := h.m.Reg.Grants(consumer, "", "committed")
	for _, g := range gs {
		if g.ResourceID == epID {
			if _, err := h.m.Reg.RevokeGrant(g.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	h.lifecycle(consumer, "stop", "after-revoke")
	if bad := h.m.revalidate(context.Background(), consumer, h.m.runtimeOf(consumer)); len(bad) == 0 {
		t.Fatal("revoked link still revalidates")
	}
	if _, err := h.m.Lifecycle(consumer, "start", "restart"); err != nil {
		t.Fatal(err)
	}
	h.m.Wait()
	if st := h.appState(consumer); st == "ready" {
		t.Fatal("consumer restarted without its grant")
	}
}
