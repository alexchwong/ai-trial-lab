//go:build integration

package integration

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
)

func lbl(app, role string) map[string]string {
	return map[string]string{engine.LabelManaged: "true", engine.LabelApp: app, engine.LabelRole: role}
}

// runCall runs a one-shot helper http-call on a network under an alias.
func runCall(ctx context.Context, e engine.Engine, network, alias, url string) (string, int, error) {
	spec := &engine.Spec{Name: "atl_itcall_" + strconv.FormatInt(time.Now().UnixNano(), 36), Image: image,
		Argv: []string{"http-call", "--method", "GET", "--url", url, "--timeout", "5"}, Network: network, Aliases: []string{alias},
		MemoryBytes: 32 << 20, PidsLimit: 32, TmpfsBytes: 1 << 20, Labels: lbl("itcall", "call")}
	out, code, err := e.RunOnce(ctx, spec)
	return string(out), code, err
}

// Amendment §3 private local links on a real engine: the relay serves only
// the named consumer, reaches only the fixed provider, is attached only to
// the two internal app networks and publishes nothing.
func TestPrivateLinkRelay(t *testing.T) {
	ctx, e, sb := setup(t)
	n := strconv.FormatInt(time.Now().UnixNano()%100000, 10)
	prov, cons := "itprov"+n, "itcons"+n
	t.Cleanup(func() { cleanupApp(e, prov); cleanupApp(e, cons) })
	for _, a := range []string{prov, cons} {
		if err := sb.EnsureAppNetwork(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	pspec := &engine.Spec{Name: "atl_" + prov + "_app", Image: image, Argv: []string{"fake-app", "--listen", ":8080"}, Network: sandbox.AppNetwork(prov),
		Aliases: []string{"prov-" + n}, MemoryBytes: 32 << 20, PidsLimit: 32, TmpfsBytes: 1 << 20, Labels: lbl(prov, "app")}
	pid, err := e.Create(ctx, pspec, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Start(ctx, pid); err != nil {
		t.Fatal(err)
	}
	if err := sb.EnsureLink(ctx, cons, "cons-"+n, prov, "prov-"+n, "atl_"+prov+"_app", 8080, "itest"); err != nil {
		t.Fatal(err)
	}
	ids, _ := e.ListContainers(ctx, map[string]string{engine.LabelRole: "link", engine.LabelApp: cons})
	if len(ids) != 1 {
		t.Fatalf("relays %v", ids)
	}
	cs, err := e.Inspect(ctx, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(cs[0].Ports) != 0 || len(cs[0].Networks) != 2 || cs[0].Labels[engine.LabelProvider] != prov {
		t.Fatalf("relay %+v", cs[0])
	}
	for _, nw := range cs[0].Networks {
		if nw != sandbox.AppNetwork(prov) && nw != sandbox.AppNetwork(cons) {
			t.Fatalf("relay attached to %s", nw)
		}
	}
	url := "http://prov-" + n + ":8080/ping"
	var out string
	ok := false
	for i := 0; i < 20 && !ok; i++ {
		out, _, err = runCall(ctx, e, sandbox.AppNetwork(cons), "cons-"+n, url)
		ok = err == nil && strings.Contains(out, `"status":200`)
		if !ok {
			time.Sleep(500 * time.Millisecond)
		}
	}
	if !ok {
		logs, _ := e.Logs(ctx, ids[0], 50)
		t.Fatalf("named consumer could not reach the provider: %s %v\nrelay log:\n%s", out, err, logs)
	}
	if out, _, err := runCall(ctx, e, sandbox.AppNetwork(cons), "intruder-"+n, url); err == nil && strings.Contains(out, `"status":200`) {
		t.Fatalf("another container on the consumer network used the relay: %s", out)
	}
	// Removing links to the provider ends access.
	if err := sb.RemoveLinksTo(ctx, prov); err != nil {
		t.Fatal(err)
	}
	if out, _, _ := runCall(ctx, e, sandbox.AppNetwork(cons), "cons-"+n, url); strings.Contains(out, `"status":200`) {
		t.Fatal("provider reachable after the link was removed")
	}
}

// Amendment §5: the research gateway serves only its app network and
// relays requests over attached stdio; the supervisor side answers on
// stdin. No port is published and no other network is attached.
func TestResearchGatewayRelaysOverStdio(t *testing.T) {
	ctx, e, sb := setup(t)
	app := "itgw" + strconv.FormatInt(time.Now().UnixNano()%100000, 10)
	t.Cleanup(func() { cleanupApp(e, app) })
	if err := sb.EnsureAppNetwork(ctx, app); err != nil {
		t.Fatal(err)
	}
	spec := &engine.Spec{Name: "atl_" + app + "_research", Image: image, Argv: []string{"mcp-gateway", "--listen", ":8765"},
		Network: sandbox.AppNetwork(app), Aliases: []string{"atl-research"}, MemoryBytes: 32 << 20, PidsLimit: 32, TmpfsBytes: 1 << 20, Labels: lbl(app, "research")}
	gctx, cancel := context.WithCancel(ctx)
	defer cancel()
	in, out, wait, err := e.RunStream(gctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			var r map[string]any
			if json.Unmarshal(sc.Bytes(), &r) != nil {
				continue
			}
			b, _ := json.Marshal(map[string]any{"id": r["id"], "status": 200, "headers": map[string]string{"Content-Type": "text/plain"},
				"body": fmt.Sprintf("answered %v %v", r["method"], r["path"])})
			in.Write(append(b, '\n'))
		}
	}()
	var got string
	for i := 0; i < 20; i++ {
		got, _, _ = runCall(ctx, e, sandbox.AppNetwork(app), "client", "http://atl-research:8765/mcp")
		if strings.Contains(got, "answered GET /mcp") {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if !strings.Contains(got, "answered GET /mcp") {
		t.Fatalf("gateway did not relay: %s", got)
	}
	ids, _ := e.ListContainers(ctx, map[string]string{engine.LabelRole: "research", engine.LabelApp: app})
	cs, _ := e.Inspect(ctx, ids...)
	if len(cs) != 1 || len(cs[0].Ports) != 0 || len(cs[0].Networks) != 1 {
		t.Fatalf("gateway %+v", cs)
	}
	in.Close()
	cancel()
	_ = wait()
}

// Amendment §2: a volume's identity (engine creation time plus ATL's marker)
// changes when a volume with the same name is recreated; an image in use is
// never removed without force.
func TestVolumeIdentityAndImageRemoval(t *testing.T) {
	ctx, e, _ := setup(t)
	app := "itvol" + strconv.FormatInt(time.Now().UnixNano()%100000, 10)
	t.Cleanup(func() { cleanupApp(e, app) })
	name := "atl_" + app + "_data"
	l := lbl(app, "state")
	l[engine.LabelCreated] = "m1"
	if err := e.EnsureVolume(ctx, name, l); err != nil {
		t.Fatal(err)
	}
	v1, err := e.InspectVolume(ctx, name)
	if err != nil || v1.CreatedAt == "" || v1.Labels[engine.LabelCreated] != "m1" {
		t.Fatalf("%+v %v", v1, err)
	}
	if err := e.RemoveVolume(ctx, name); err != nil {
		t.Fatal(err)
	}
	if _, err := e.InspectVolume(ctx, name); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("absent volume: %v", err)
	}
	time.Sleep(1100 * time.Millisecond)
	l[engine.LabelCreated] = "m2"
	e.EnsureVolume(ctx, name, l)
	v2, _ := e.InspectVolume(ctx, name)
	if v2.Identity() == v1.Identity() {
		t.Fatal("a recreated volume has the same identity")
	}
	tag := "atl/helper:itest-rm" + app
	if _, _, err := e.R.Run(ctx, nil, "tag", image, tag); err != nil {
		t.Fatal(err)
	}
	spec := &engine.Spec{Name: "atl_" + app + "_user", Image: tag, Argv: []string{"fake-app"}, Network: "atl_app_" + app, MemoryBytes: 32 << 20, Labels: lbl(app, "app")}
	e.EnsureNetwork(ctx, "atl_app_"+app, true, nil)
	id, err := e.Create(ctx, spec, "")
	if err != nil {
		t.Fatal(err)
	}
	users, err := e.ContainersUsingImage(ctx, tag)
	if err != nil || len(users) == 0 {
		t.Fatalf("users %v %v", users, err)
	}
	if err := e.RemoveImageRef(ctx, tag); err == nil {
		// Removing a tag that other references share is allowed; the image stays.
		if _, _, err := e.ImageInfo(ctx, image); err != nil {
			t.Fatal("shared image removed")
		}
	}
	e.R.Run(ctx, nil, "rm", "--force", id)
	e.RemoveImageRef(ctx, tag)
	if _, _, err := e.ImageInfo(ctx, image); err != nil {
		t.Fatal("the shared base reference was removed")
	}
}
