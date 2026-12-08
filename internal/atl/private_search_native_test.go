//go:build nativesearch

package atl

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/ops"
	"github.com/alexchwong/ai-trial-lab/internal/redact"
	"github.com/alexchwong/ai-trial-lab/internal/resources"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// Run only from the native packaged check while its approved search is live.
// The private app serves synthetic content, with a real runtime inspected by
// ATL's private admission and isolated display code.
func TestNativePrivateSearchBoundary(t *testing.T) {
	if os.Getenv("ATL_NATIVE_PRIVATE_SEARCH") != "1" {
		t.Fatal("requires the disposable native packaged test engine")
	}
	t.Setenv("AILAB_HOME", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	l, err := New(Options{NoHelperImage: true, Devices: []resources.Device{}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		// The packaged supervisor owns the shared ordinary infrastructure.
		l.probe = engine.Probe{}
		_ = l.Close()
	}()

	state := func(name string) *engine.Container {
		t.Helper()
		c, err := l.Eng.ContainerState(ctx, name)
		if err != nil || !c.Running {
			t.Fatalf("expected a running container %s: %v", name, err)
		}
		return c
	}
	ordinary := state(installer.InstanceFor(installer.Installer).Container)
	relayName := sandbox.ContainerName(installer.Installer, sandbox.SearchLinkRole+"_"+installer.SearchSubject)
	service := state(installer.SearchContainer())
	relay := state(relayName)
	helper := state(sandbox.ContainerName(installer.SearchSubject, "egress")).ImageRef
	l.OC.Image = ordinary.ImageRef
	l.OC.SetSearchApproved(true)
	if err := l.S.SetSetting("search.enabled", "true", -1); err != nil {
		t.Fatal(err)
	}

	private := installer.InstanceFor(installer.PrivateInstaller)
	defer l.Eng.RemoveNetwork(context.Background(), private.Network)
	defer l.Eng.RemoveVolume(context.Background(), private.Volume)
	if err := l.OC.Ensure(ctx, private, nil, "native-private-search"); err != nil {
		t.Fatal(err)
	}
	pc := state(private.Container)
	defer l.Eng.Remove(context.Background(), pc.ID)
	assertNativePrivateInstaller(t, ctx, l, pc)

	app := store.NewID("app")
	network, alias := sandbox.AppNetwork(app), resources.UniqueAlias(app, "web")
	if err := l.SB.EnsureAppNetwork(ctx, app); err != nil {
		t.Fatal(err)
	}
	defer l.Eng.RemoveNetwork(context.Background(), network)
	spec := &engine.Spec{Name: sandbox.ContainerName(app, "web"), Image: helper, Network: network,
		Aliases: []string{alias}, Argv: []string{"fake-app"}, MemoryBytes: 64 << 20, PidsLimit: 64, TmpfsBytes: 1 << 20,
		Labels: map[string]string{engine.LabelManaged: "true", engine.LabelApp: app, engine.LabelRole: "app"}}
	id, err := l.Eng.Create(ctx, spec, "")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Eng.Remove(context.Background(), id)
	if err := l.Eng.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	ac := state(id)
	rt := &ops.Runtime{ServiceID: "web", ContainerID: id, ContainerName: ac.Name, ImageID: ac.ImageID, Network: network,
		Private: true, Ports: []ops.PortMap{{Name: "http", ContainerPort: 8080}}}
	port, target := "http", "/"
	man := &contract.Manifest{AppID: app, InterfaceKind: "web", Launch: contract.Launch{Kind: "service", PortName: &port, Target: &target}}
	record, err := json.Marshal(rt)
	if err != nil {
		t.Fatal(err)
	}
	now := store.Now()
	if _, _, err := l.S.DB.Exec(`INSERT INTO app(id,name,target_json,management_kind,interface_kind,state,private,runtime_json,created_at,updated_at)
VALUES(?,?,'{}','managed','web','ready',1,?,?,?)`, app, "Synthetic private web app", string(record), now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Ops.PrivateEligible(ctx, app); err != nil {
		t.Fatal(err)
	}

	infra := l.OC.Infra
	type endpoint struct {
		host string
		port int
	}
	targets := []endpoint{{infra.SearchRelay.Alias, infra.SearchRelay.Port}, {relayName, infra.SearchRelay.Port},
		{"searxng", infra.SearXNG.Port}, {service.Name, infra.SearXNG.Port}}
	for _, entry := range []struct {
		id   string
		port int
	}{{service.ID, infra.SearXNG.Port}, {relay.ID, infra.SearchRelay.Port}} {
		addresses, _, err := l.Eng.R.Run(ctx, nil, "inspect", "--format",
			"{{range .NetworkSettings.Networks}}{{.IPAddress}} {{.GlobalIPv6Address}} {{end}}", entry.id)
		if err != nil || len(strings.Fields(string(addresses))) == 0 {
			t.Fatalf("could not observe search endpoint addresses: %v", err)
		}
		for _, addr := range strings.Fields(string(addresses)) {
			if net.ParseIP(addr) == nil {
				t.Fatal("invalid observed search endpoint address")
			}
			targets = append(targets, endpoint{addr, entry.port})
		}
	}
	// Exit 3 is reserved by this fixture for DNS or TCP denial.
	nodeDial := func(host string, port int) []string {
		return []string{"node", "-e", `
const s = require("node:net").connect(Number(process.argv[2]), process.argv[1]);
s.once("connect", () => { s.destroy(); process.exit(0); });
s.once("error", e => process.exit(["ENOTFOUND", "EAI_AGAIN", "ECONNREFUSED", "ENETUNREACH", "EHOSTUNREACH", "ETIMEDOUT"].includes(e.code) ? 3 : 4));
s.setTimeout(2500, () => { s.destroy(); process.exit(3); });
`, host, strconv.Itoa(port)}
	}
	appDial := func(host string, port int) []string {
		return []string{"/atl-helper", "dial", "--timeout", "3", net.JoinHostPort(host, strconv.Itoa(port))}
	}
	probe := func(subject string, c *engine.Container, argv []string, want int) {
		t.Helper()
		callCtx, stop := context.WithTimeout(ctx, 8*time.Second)
		defer stop()
		if out, code, err := l.Eng.Exec(callCtx, c.ID, argv, nil); err != nil || code != want {
			t.Fatalf("%s probe returned %d, wanted %d: %v (%s)", subject, code, want, err, out)
		}
	}
	probe("ordinary installer to search relay", ordinary, nodeDial(infra.SearchRelay.Alias, infra.SearchRelay.Port), 0)
	probe("private installer gateway", pc, nodeDial("127.0.0.1", l.OC.Lock.GatewayPort), 0)
	probe("private app web server", ac, appDial(alias, 8080), 0)
	for _, dst := range targets {
		probe("private installer to "+dst.host, pc, nodeDial(dst.host, dst.port), 3)
		probe("private app to "+dst.host, ac, appDial(dst.host, dst.port), 1)
	}
	t.Logf("PASS P1-04 private installer and app denied all %d live search targets, with positive controls", len(targets))
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		fmt.Println("::notice title=P1-04 private workloads::The private installer policy and installer and app reachability checks passed.")
	}

	l.probe = l.Eng.Probe(ctx)
	browserStage := "resolve the browser image"
	defer func() {
		if t.Failed() && os.Getenv("GITHUB_ACTIONS") == "true" {
			fmt.Printf("::error title=P1-04 isolated browser::Failed to %s. See the native test output.\n", browserStage)
		}
	}()
	plan, err := l.PlanDisplay(ctx)
	if err != nil {
		t.Fatal(err)
	}
	browserStage = "pull the approved browser digest"
	if _, err := l.ApproveDisplay(ctx, plan.Digest, !plan.LockQualified); err != nil {
		t.Fatal(err)
	}
	t.Logf("isolated browser artifact %s@%s (lock qualified=%t)", plan.Reference, plan.Digest, plan.LockQualified)
	defer l.Eng.RemoveVolume(context.Background(), "atl_"+app+"_browser")
	browserStage = "launch the approved browser under the production isolation policy"
	reportReadinessFailure := func(id string, output []byte, code int, probeErr error) {
		diagnosticsCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		redactor := redact.Redactor{Paths: map[string]string{alias: "<private-app>"}}
		t.Logf("isolated browser VNC probe exit=%d error=%q output=%q", code, redactor.String(fmt.Sprint(probeErr)), redactor.String(string(output)))
		if browser, err := l.Eng.ContainerState(diagnosticsCtx, id); err != nil {
			t.Logf("isolated browser state unavailable: %q", redactor.String(err.Error()))
		} else {
			t.Logf("isolated browser running=%t", browser.Running)
		}
		if logs, err := l.Eng.Logs(diagnosticsCtx, id, 40); err != nil {
			t.Logf("isolated browser startup logs unavailable: %q", redactor.String(err.Error()))
		} else {
			t.Logf("isolated browser startup logs: %q", redactor.String(logs))
		}
	}
	if _, err := l.openDisplay(ctx, app, "native-private-search", man, rt, reportReadinessFailure); err != nil {
		t.Fatal(err)
	}
	defer l.CloseDisplays(app)
	browserStage = "verify the running browser's network and probe the private app and search targets"
	browser := state(sandbox.ContainerName(app, "display"))
	if !slices.Equal(browser.Networks, []string{network}) || !browser.ReadonlyRootfs || len(browser.Ports) != 0 {
		t.Fatal("unexpected isolated browser boundary")
	}
	nc := func(host string, port int) []string {
		return []string{"nc", "-z", "-w", "3", host, strconv.Itoa(port)}
	}
	probe("isolated browser to private app", browser, nc(alias, 8080), 0)
	for _, dst := range targets {
		probe("isolated browser to "+dst.host, browser, nc(dst.host, dst.port), 1)
	}
	t.Logf("PASS P1-04 isolated browser denied all %d live search targets, with a private app positive control", len(targets))
}

func assertNativePrivateInstaller(t *testing.T, ctx context.Context, l *Lab, c *engine.Container) {
	t.Helper()
	obs, err := l.OC.Observe(ctx, installer.InstanceFor(installer.PrivateInstaller))
	if err != nil || obs.ID != c.ID || !l.OC.Ready(ctx, c) {
		t.Fatalf("could not verify private installer: %v", err)
	}
	for _, name := range c.EnvNames {
		switch strings.ToUpper(name) {
		case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY":
			t.Fatalf("private installer has proxy configuration: %s", name)
		}
		for _, key := range l.OC.Lock.CredentialEnv {
			if name == key {
				t.Fatalf("private installer has a provider credential variable: %s", name)
			}
		}
	}
	links, err := l.Eng.ListContainers(ctx, map[string]string{engine.LabelApp: installer.PrivateInstaller})
	if err != nil || len(links) != 1 || links[0] != c.ID {
		t.Fatal("private installer has unexpected auxiliary containers")
	}
	run := func(args ...string) []byte {
		t.Helper()
		out, code, err := l.Eng.Exec(ctx, c.ID, args, nil)
		if err != nil || code != 0 {
			t.Fatalf("private policy probe failed: exit %d, %v", code, err)
		}
		return out
	}
	cli := l.OC.Lock.CLIArgv
	if strings.TrimSpace(string(run(append(slices.Clone(cli), "config", "get", "plugins.enabled", "--json")...))) != "false" {
		t.Fatal("private installer plugins are enabled")
	}
	var inventory struct {
		Plugins []struct {
			ID      string
			Enabled bool
		}
	}
	if err := json.Unmarshal(run(append(slices.Clone(cli), "plugins", "list", "--json")...), &inventory); err != nil || inventory.Plugins == nil {
		t.Fatalf("could not read effective private installer plugin inventory: %v", err)
	}
	for _, plugin := range inventory.Plugins {
		if plugin.Enabled || plugin.ID == l.OC.Infra.SearchPlugin.ID {
			t.Fatalf("unexpected private plugin %s (enabled=%t)", plugin.ID, plugin.Enabled)
		}
	}
	run("node", "-e", `
const fs = require("node:fs"), path = require("node:path");
const dir = process.env.OPENCLAW_STATE_DIR;
const config = JSON.parse(fs.readFileSync(path.join(dir, "openclaw.json"), "utf8"));
if (config.tools?.web?.search?.provider || config.tools?.web?.search?.enabled === true ||
    fs.existsSync(path.join(dir, process.argv[1]))) process.exit(1);
`, l.OC.Infra.SearchPlugin.InstalledRoot)
	t.Logf("PASS P1-04 private policy: %d discovered plugins, zero enabled, no search plugin, provider or proxy exemption", len(inventory.Plugins))
}
