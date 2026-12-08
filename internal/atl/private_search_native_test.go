//go:build nativesearch

package atl

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/config"
	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/ops"
	"github.com/alexchwong/ai-trial-lab/internal/redact"
	"github.com/alexchwong/ai-trial-lab/internal/resources"
	"github.com/alexchwong/ai-trial-lab/internal/routes"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/store"
	"github.com/alexchwong/ai-trial-lab/internal/testutil"
)

// Run only from the native packaged check while its approved search is live.
// The private app serves synthetic content, with a real runtime inspected by
// ATL's private admission and isolated display code.
func TestNativePrivateSearchBoundary(t *testing.T) {
	if os.Getenv("ATL_NATIVE_PRIVATE_SEARCH") != "1" {
		t.Fatal("requires the disposable native packaged test engine")
	}
	if err := testutil.CheckDisposableEngine("resume"); err != nil {
		t.Fatal(err)
	}
	packagedPaths, err := config.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	// The packaged supervisor left its existing infrastructure running and
	// released the lifetime lock. This fixture takes that same lock and uses
	// the same disposable metadata, including the recorded helper identities.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	l, err := New(Options{NoHelperImage: true, Devices: []resources.Device{}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		// Return the ordinary infrastructure to the packaged supervisor.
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
	instance := installer.InstanceFor(installer.Installer)
	l.OC.Image = state(instance.Container).ImageRef
	l.OC.SearchImage = state(installer.SearchContainer()).ImageRef
	l.OC.Search.Dir = filepath.Join(packagedPaths.Data, "infrastructure", "searxng")
	helper := state(sandbox.ContainerName(installer.SearchSubject, "egress")).ImageRef
	l.HelperImage, l.SB.HelperImage = helper, helper
	l.OC.SetSearchApproved(true)
	if err := l.S.SetSetting("search.enabled", "true", -1); err != nil {
		t.Fatal(err)
	}

	checkNativeOfflineWorkerRecovery(t, ctx, l, instance)
	checkNativeSearchRouteSwitch(t, ctx, l, instance)
	ordinary := state(instance.Container)
	relayName := sandbox.ContainerName(installer.Installer, sandbox.SearchLinkRole+"_"+installer.SearchSubject)
	service := state(installer.SearchContainer())
	relay := state(relayName)

	private := installer.InstanceFor(installer.PrivateInstaller)
	defer l.Eng.RemoveNetwork(context.Background(), private.Network)
	defer l.Eng.RemoveVolume(context.Background(), private.Volume)
	if err := l.OC.Ensure(ctx, private, nil, "native-private-search"); err != nil {
		t.Fatal(err)
	}
	pc := state(private.Container)
	defer l.Eng.R.Run(context.Background(), nil, "rm", "--force", pc.ID)
	assertNativePrivateInstaller(t, ctx, l, pc)

	app := store.NewID("app")
	network, alias := sandbox.AppNetwork(app), resources.UniqueAlias(app, "web")
	if err := l.SB.EnsureAppNetwork(ctx, app); err != nil {
		t.Fatal(err)
	}
	defer l.Eng.RemoveNetwork(context.Background(), network)
	spec := &engine.Spec{Name: sandbox.ContainerName(app, "web"), Image: helper, Network: network,
		Aliases: []string{alias}, Argv: []string{"fake-app", "--log-requests"}, MemoryBytes: 64 << 20, PidsLimit: 64, TmpfsBytes: 1 << 20,
		Labels: map[string]string{engine.LabelManaged: "true", engine.LabelApp: app, engine.LabelRole: "app"}}
	id, err := l.Eng.Create(ctx, spec, "")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Eng.R.Run(context.Background(), nil, "rm", "--force", id)
	if err := l.Eng.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	ac := state(id)
	rt := &ops.Runtime{ServiceID: "web", ContainerID: id, ContainerName: ac.Name, ImageID: ac.ImageID, Network: network,
		Private: true, Ports: []ops.PortMap{{Name: "http", ContainerPort: 8080}}}
	port, target := "http", "/atl-marker-"+randomHex(12)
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
	lk, err := loadBrowserLock()
	if err != nil {
		t.Fatal(err)
	}
	ref := os.Getenv("ATL_PACKAGED_BROWSER_REF")
	if ref == "" || lk.pinnedRef(l.probe.Arch) != ref || browserLockHash() != os.Getenv("ATL_PACKAGED_BROWSER_LOCK") {
		t.Fatal("packaged and native display artifact or embedded lock differs")
	}
	checkFreshDisplayProfile(t, ctx, l, app+"fresh", lk.ProfileFormat)
	legacy := "atl_" + app + "_browser"
	legacyLabels := map[string]string{
		engine.LabelManaged: "true", engine.LabelApp: app, engine.LabelRole: "state", engine.LabelCreated: store.NewID("vol"),
	}
	if err := l.Eng.EnsureVolume(ctx, legacy, legacyLabels); err != nil {
		t.Fatal(err)
	}
	defer l.Eng.RemoveVolume(context.Background(), legacy)
	withLegacyProfile(t, ctx, l, lk, app, ref, legacy, "write")
	legacyState, err := l.Eng.InspectVolume(ctx, legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.S.SetSetting("display.volume:"+app, legacy+"|"+legacyState.Identity(), -1); err != nil {
		t.Fatal(err)
	}
	oldRef := "docker.io/jlesage/firefox@sha256:c1f2a060722946329871aa2811bd0a56a97de3d5ea149089dd5a823f0800ce65"
	if err := l.S.SetSetting("display.image", oldRef, -1); err != nil {
		t.Fatal(err)
	}
	if status := l.DisplayStatus(ctx); status["installed"] != false || status["reason_code"] != "replacement_required" {
		t.Fatalf("superseded browser status = %v", status)
	}
	if _, err := l.openDisplay(ctx, app, "stale", man, rt, nil); err == nil || !strings.Contains(err.Error(), "superseded") {
		t.Fatalf("stale browser approval did not require replacement: %v", err)
	}
	if err := l.S.SetSetting("display.image", ref, -1); err != nil {
		t.Fatal(err)
	}
	l.Ops.BrowserImage = ref
	t.Logf("packaged isolated browser artifact %s (lock %s)", ref, browserLockHash())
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
	defer l.Eng.RemoveVolume(context.Background(), "atl_"+app+"_browser_"+lk.ProfileFormat)
	owner := signInTestOwner(t, l)
	defer l.endSession(owner.cookie.Value)
	display, err := l.openDisplay(ctx, app, owner.cookie.Value, man, rt, reportReadinessFailure)
	if err != nil {
		t.Fatal(err)
	}
	defer l.CloseDisplays(app)
	receipt := display.(map[string]any)
	path := "/api/v1/display/" + receipt["instance"].(string) + "/ws?ticket=" + receipt["ticket"].(string)
	other := signInTestOwner(t, l)
	defer l.endSession(other.cookie.Value)
	for _, refusal := range []struct {
		client *client
		origin string
	}{{other, l.Origin()}, {owner, "http://invalid.example"}} {
		conn, _, code := wsDial(t, refusal.client, path, refusal.origin)
		conn.Close()
		if code != 403 {
			t.Fatalf("display authorization refusal returned %d", code)
		}
	}
	checkNativeFramebuffer(t, owner, path)
	browserStage = "verify the running browser's network and probe the private app and search targets"
	browser := state(sandbox.ContainerName(app, "display"))
	if !slices.Equal(browser.Networks, []string{network}) || !browser.ReadonlyRootfs || len(browser.Ports) != 0 {
		t.Fatal("unexpected isolated browser boundary")
	}
	verifyBrowserListeners(t, ctx, l.Eng, browser.ID)
	addressOutput, _, err := l.Eng.R.Run(ctx, nil, "inspect", "--format",
		"{{range .NetworkSettings.Networks}}{{.IPAddress}} {{.GlobalIPv6Address}} {{end}}", browser.ID)
	addresses := strings.Fields(string(addressOutput))
	if err != nil || len(addresses) == 0 {
		t.Fatalf("cannot observe private browser addresses: %v", err)
	}
	for _, address := range addresses {
		probe("private app to browser VNC", ac, appDial(address, 5900), 1)
	}
	browserDial := func(host string, port int) []string {
		return []string{"/usr/bin/python3", "-c", `
import errno, socket, sys
try:
    socket.create_connection((sys.argv[1], int(sys.argv[2])), timeout=3).close()
except (socket.gaierror, TimeoutError):
    sys.exit(1)
except OSError as exc:
    sys.exit(1 if exc.errno in (errno.ECONNREFUSED, errno.EHOSTUNREACH, errno.ENETUNREACH) else 2)
`, host, strconv.Itoa(port)}
	}
	probe("isolated browser to private app", browser, browserDial(alias, 8080), 0)
	for _, dst := range targets {
		probe("isolated browser to "+dst.host, browser, browserDial(dst.host, dst.port), 1)
	}
	checkNavigation := func(addresses []string) {
		for range 10 {
			logs, err := l.Eng.Logs(ctx, ac.ID, 200)
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range strings.Split(logs, "\n") {
				parts := strings.Fields(line)
				if len(parts) == 3 && parts[0] == "GET" && parts[2] == target {
					host, _, err := net.SplitHostPort(parts[1])
					if err == nil && slices.Contains(addresses, host) {
						return
					}
				}
			}
			time.Sleep(time.Second)
		}
		t.Fatal("synthetic marker request from browser address missing")
	}
	checkNavigation(addresses)
	t.Logf("PASS P1-04 isolated browser denied all %d live search targets, with a private app positive control", len(targets))
	browserStage = "verify profile preservation and recover after browser exit"
	profile := "atl_" + app + "_browser_" + lk.ProfileFormat
	for _, mount := range browser.Mounts {
		if mount.Name == legacy {
			t.Fatal("replacement browser mounted legacy profile")
		}
	}
	openPath := func() string {
		t.Helper()
		result, err := l.openDisplay(ctx, app, owner.cookie.Value, man, rt, reportReadinessFailure)
		if err != nil {
			t.Fatal(err)
		}
		r := result.(map[string]any)
		return "/api/v1/display/" + r["instance"].(string) + "/ws?ticket=" + r["ticket"].(string)
	}
	active, reader, status := wsDial(t, owner, openPath(), l.Origin())
	defer active.Close()
	_ = active.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := reader.Peek(1); status != 101 || err != nil {
		t.Fatalf("active display stream did not receive VNC data: HTTP %d, %v", status, err)
	}
	oldPath := openPath()
	probe("terminate only Firefox", browser, []string{"/bin/sh", "-c", "kill -KILL \"$(cat /tmp/atl-firefox.pid)\""}, 0)
	// Drain the greeting and require EOF or a reset, never a read deadline.
	for {
		_, err := reader.ReadByte()
		if err != nil {
			if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
				t.Fatal("Firefox exit left the display stream open")
			}
			break
		}
	}
	target = "/atl-marker-" + randomHex(12)
	reopened, err := l.openDisplay(ctx, app, owner.cookie.Value, man, rt, reportReadinessFailure)
	if err != nil {
		t.Fatal(err)
	}
	if reopened.(map[string]any)["instance"] == receipt["instance"] {
		t.Fatal("Open re-used the stopped browser")
	}
	oldConn, _, code := wsDial(t, owner, oldPath, l.Origin())
	oldConn.Close()
	if code != 403 {
		t.Fatalf("closed display ticket returned %d", code)
	}
	replacement := state(sandbox.ContainerName(app, "display"))
	newAddresses, _, err := l.Eng.R.Run(ctx, nil, "inspect", "--format",
		"{{range .NetworkSettings.Networks}}{{.IPAddress}} {{.GlobalIPv6Address}} {{end}}", replacement.ID)
	if err != nil || len(strings.Fields(string(newAddresses))) == 0 {
		t.Fatalf("cannot observe replacement browser addresses: %v", err)
	}
	checkNavigation(strings.Fields(string(newAddresses)))
	checkNativeFramebuffer(t, owner, openPath())
	t.Log("PASS Firefox-only exit closed the stream and revoked the ticket, and the replacement navigated")
	if err := l.CloseDisplays(app); err != nil {
		t.Fatal(err)
	}
	checkStoppedFirefoxHistory(t, ctx, l, lk, app, ref, profile, target)
	inventory, err := l.Ops.Inventory(ctx, app, ops.ActUninstall)
	if err != nil {
		t.Fatal(err)
	}
	preserved := map[string]string{}
	for _, item := range append(append(inventory.Remove, inventory.Preserve...), inventory.Unresolved...) {
		if item.Kind == "volume" {
			preserved[item.Name] = item.Identity
		}
	}
	if preserved[legacy] != legacyState.Identity() || preserved[profile] == "" {
		t.Fatalf("lifecycle preview lost browser profile identities: %v", preserved)
	}
	withLegacyProfile(t, ctx, l, lk, app, ref, legacy, "read")
	for _, command := range []string{"create", "start"} {
		runner := l.Eng.R
		l.Eng.R = &displayFaultRunner{Runner: runner, image: ref, failCommand: command}
		got, err := l.openDisplay(ctx, app, owner.cookie.Value, man, rt, nil)
		l.Eng.R = runner
		want := map[string]string{"create": "the display browser could not be created", "start": "the display browser could not start"}[command]
		var failure *apiError
		if got != nil || !errors.As(err, &failure) || failure.Code != "display_unavailable" || failure.HTTP != 502 || failure.Reason != want {
			t.Fatalf("unexpected public %s failure: %v", command, err)
		}
		if _, err := l.Eng.ContainerState(ctx, sandbox.ContainerName(app, "display")); !errors.Is(err, engine.ErrNotFound) {
			t.Fatalf("failed display was not cleaned up: %v", err)
		}
		if command == "create" {
			writer, rev, err := l.readDisplayWriter(app)
			if err != nil || writer.Claim == "" || writer.Container != "" {
				t.Fatalf("ambiguous create did not preserve its intent: %+v %v", writer, err)
			}
			// This fixture rejected the invocation before Docker saw it. The
			// source supervisor cannot assume that from a generic CLI error.
			if err := l.S.SetSetting(displayJournalPrefix+app, "", rev); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Log("PASS create/start failures suppressed synthetic private paths")
	for _, fault := range []struct {
		argv []string
		want string
	}{
		{[]string{"/bin/sh", "-c", "exit 42"}, "exited before VNC was ready (exit 42)"},
		{[]string{"/bin/sleep", "60"}, "VNC backend did not become ready"},
	} {
		trapped := false
		runner := l.Eng.R
		l.Eng.R = &displayFaultRunner{Runner: runner, image: ref, argv: fault.argv}
		got, err := l.openDisplay(ctx, app, owner.cookie.Value, man, rt, func(id string, _ []byte, _ int, _ error) {
			_, inspectErr := l.Eng.ContainerState(ctx, id)
			trapped = inspectErr == nil
		})
		l.Eng.R = runner
		if got != nil || err == nil || !strings.Contains(err.Error(), fault.want) || !trapped {
			t.Fatalf("startup fault %v returned %v / %v, observed before cleanup: %t", fault.argv, got, err, trapped)
		}
		if _, err := l.Eng.ContainerState(ctx, sandbox.ContainerName(app, "display")); !errors.Is(err, engine.ErrNotFound) {
			t.Fatalf("failed display was not cleaned up: %v", err)
		}
	}

	// Competing owner sessions may both complete Open, but only one instance survives.
	type opened struct {
		result any
		err    error
	}
	opens := make(chan opened, 2)
	for _, session := range []string{owner.cookie.Value, other.cookie.Value} {
		go func() {
			result, err := l.openDisplay(ctx, app, session, man, rt, nil)
			opens <- opened{result, err}
		}()
	}
	for range 2 {
		if outcome := <-opens; outcome.err != nil || outcome.result == nil {
			t.Fatalf("overlapping private Open failed: %v", outcome.err)
		}
	}
	if len(l.DisplayInstances()) != 1 {
		t.Fatal("overlapping Opens did not converge on one display")
	}
	forceBrowser := state(sandbox.ContainerName(app, "display"))
	writer, _, err := l.readDisplayWriter(app)
	if err != nil || !writer.matches(forceBrowser, app) || !l.verifyDisplayProfile(ctx, writer) {
		t.Fatal("native Force fixture could not verify the exact browser writer and profile")
	}
	forcedBrowser, err := l.Eng.ForceStop(ctx, forceBrowser.ID)
	if err != nil || forcedBrowser.Outcome != "forced" {
		t.Fatalf("browser Force outcome could not be observed: %+v %v", forcedBrowser, err)
	}
	l.endSession(owner.cookie.Value)
	l.endSession(other.cookie.Value)
	if len(l.DisplayInstances()) != 0 {
		t.Fatal("session revocation left a display alive")
	}
	if volume, err := l.Eng.InspectVolume(ctx, profile); err != nil || volume.Identity() != writer.Boundary.Volumes[0].Identity {
		t.Fatal("browser Force changed the recorded profile generation")
	}
	_, profileCode, profileErr := inspectStoppedFirefoxHistory(ctx, l, lk, app, ref, profile, target)
	t.Logf("PASS A14 Firefox Force observed on the exact browser, original profile preserved, data_consistency=forced_unverified, read-only SQLite check=%t", profileErr == nil && profileCode == 0)
	t.Log("PASS stale approval refusal, retained legacy profile and browser exit recovery")
	t.Run("managed_app", func(t *testing.T) {
		checkNativeManagedApp(t, ctx, l, signInTestOwner(t, l))
	})
	t.Run("ordinary_configuration", func(t *testing.T) {
		checkNativeOpenClawSettings(t, ctx, l, instance, "warn")
	})
	t.Run("private_configuration", func(t *testing.T) {
		checkNativeOpenClawSettings(t, ctx, l, private, "error")
	})
	t.Run("personal_configuration", func(t *testing.T) {
		personal := installer.InstanceFor(installer.Personal)
		defer l.Eng.RemoveNetwork(context.Background(), personal.Network)
		defer l.Eng.RemoveVolume(context.Background(), personal.Volume)
		if err := l.OC.Ensure(ctx, personal, nil, "native-personal-persistence"); err != nil {
			var startup *installer.StartupError
			if errors.As(err, &startup) {
				t.Log(startup.Detail)
			}
			t.Fatal(err)
		}
		person, err := l.OC.Observe(ctx, personal)
		if err != nil || !person.Running {
			t.Fatalf("personal runtime could not be observed: %v", err)
		}
		defer func() {
			clean, stop := context.WithTimeout(context.Background(), engine.StopObservationWindow+5*time.Second)
			defer stop()
			if _, err := l.Eng.StopAndObserve(clean, person.ID); errors.Is(err, engine.ErrNotFound) {
				return
			} else if err != nil {
				t.Error(err)
				return
			}
			if err := l.Eng.RemoveStopped(clean, person.ID); err != nil {
				t.Error(err)
			}
		}()
		if _, err := l.personalBrowserHandoff(ctx, installer.PersonalPort); err != nil {
			t.Error(err)
		}
		checkNativeOpenClawSettings(t, ctx, l, personal, "info")
		checkNativeOpenClawForce(t, ctx, l, personal, person.ID)
	})

}

func checkNativeOpenClawForce(t *testing.T, ctx context.Context, l *Lab, inst installer.Instance, id string) {
	t.Helper()
	volume, err := l.Eng.InspectVolume(ctx, inst.Volume)
	if err != nil {
		t.Fatal(err)
	}
	stream, ok := l.Eng.R.(engine.Streamer)
	if !ok {
		t.Fatal("the native runner does not expose the configuration worker's progress")
	}
	mutation, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	batch, _ := json.Marshal([]installer.ConfigEntry{{Path: "logging.level", Value: "error"}})
	argv := append([]string{"exec", "-i", id, "node", "-e", `
const {spawn} = require('node:child_process');
const [file, ...args] = process.argv.slice(1);
const worker = spawn(file, args, {stdio: 'ignore'});
worker.once('spawn', () => process.stdout.write('config-process-started\n'));
worker.once('exit', (code) => process.exitCode = code ?? 1);
`, "node"}, l.OC.Lock.CLIArgv[1:]...)
	argv = append(argv, l.OC.Lock.ConfigArgv...)
	argv = append(argv, string(batch))
	in, out, wait, err := stream.Stream(mutation, argv...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { in.Close(); out.Close(); cancel(); _ = wait() }()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "config-process-started" {
		t.Fatal("native OpenClaw configuration command did not start")
	}
	forced, err := l.Eng.ForceStop(ctx, id)
	if err != nil || forced.Outcome != "forced" {
		t.Fatalf("OpenClaw Force outcome could not be verified: %+v %v", forced, err)
	}
	if after, err := l.Eng.InspectVolume(ctx, inst.Volume); err != nil || after.Identity() != volume.Identity() {
		t.Fatal("OpenClaw Force changed the original state volume")
	}
	validation := &engine.Spec{Name: inst.Container + "_force_validation", Image: l.OC.Image, Network: "none",
		Argv: append([]string{"node", "-e", `
const fs = require('node:fs');
const path = require('node:path');
const {spawnSync} = require('node:child_process');
const tmp = fs.mkdtempSync('/tmp/atl-config-validation-');
const config = path.join(tmp, 'openclaw.json');
fs.copyFileSync(path.join(process.env.OPENCLAW_STATE_DIR, 'openclaw.json'), config, fs.constants.COPYFILE_EXCL);
const env = {...process.env, HOME: tmp, OPENCLAW_STATE_DIR: tmp, OPENCLAW_CONFIG_PATH: config, XDG_CACHE_HOME: tmp};
function validate() {
  const result = spawnSync(process.execPath, [...process.argv.slice(1), 'config', 'validate'], {env, stdio: 'ignore', timeout: 15000});
  if (result.error || result.status === null) process.exit(3);
  return result.status === 0;
}
const intact = validate();
fs.writeFileSync(config, JSON.stringify({gateway: {mode: 'local'}}));
if (!validate()) process.exit(4);
fs.writeFileSync(config, '{ invalid');
if (validate()) process.exit(2);
console.log('atl-copy-validation ' + JSON.stringify({intact, corruptRefused: true}));
`}, l.OC.Lock.CLIArgv[1:]...), Env: l.OC.Lock.Env,
		Volumes:     []engine.VolumeMount{{Name: inst.Volume, Target: l.OC.Lock.StateTarget, ReadOnly: true}},
		MemoryBytes: 2 << 30, PidsLimit: 512, TmpfsBytes: 640 << 20,
		Labels: map[string]string{engine.LabelManaged: "true", engine.LabelApp: inst.Name, engine.LabelRole: installer.OfflineConfigRole}}
	checked, code, checkErr := l.Eng.RunOfflineOnce(ctx, validation, filepath.Join(l.Paths.Run, inst.Name+"-force-validation.env"))
	var copyCheck struct{ Intact, CorruptRefused bool }
	for _, line := range bytes.Split(checked, []byte{'\n'}) {
		if receipt, ok := bytes.CutPrefix(line, []byte("atl-copy-validation ")); ok {
			if err := json.Unmarshal(receipt, &copyCheck); err != nil {
				t.Fatal("native config validation receipt was malformed")
			}
		}
	}
	if checkErr != nil || code != 0 || !copyCheck.CorruptRefused {
		t.Fatalf("native validation could not distinguish a truncated config copy: exit=%d error=%v", code, checkErr)
	}
	t.Logf("PASS A14 OpenClaw Force observed after native config started, original volume preserved, data_consistency=forced_unverified, offline config copy valid=%t and its truncated copy refused", copyCheck.Intact)
	if err := l.Eng.RemoveStopped(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := l.Eng.RemoveVolume(ctx, inst.Volume); err != nil {
		t.Fatal(err)
	}
	if err := l.OC.Ensure(ctx, inst, nil, "missing-recorded-state-fixture"); err == nil || !strings.Contains(err.Error(), "state volume is missing") {
		t.Fatalf("missing native state was not refused: %v", err)
	}
	if _, err := l.Eng.InspectVolume(ctx, inst.Volume); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("missing-state refusal created a new volume: %v", err)
	}
}

func checkNativeOpenClawSettings(t *testing.T, ctx context.Context, l *Lab, inst installer.Instance, setting string) {
	t.Helper()
	c, err := l.OC.Observe(ctx, inst)
	if err != nil || !c.Running {
		t.Fatalf("%s runtime could not be observed: %v", inst.Name, err)
	}
	id, image := c.ID, c.ImageRef
	cli := func(args ...string) ([]byte, int, error) {
		return l.Eng.Exec(ctx, id, append(slices.Clone(l.OC.Lock.CLIArgv), args...), nil)
	}
	old, oldCode, oldErr := cli("config", "get", "logging.level", "--json")
	if oldErr != nil || (oldCode != 0 && oldCode != 1) {
		t.Fatalf("%s read initial configuration: status %d, %v", inst.Name, oldCode, oldErr)
	}
	batch, _ := json.Marshal([]installer.ConfigEntry{{Path: "logging.level", Value: setting}})
	output, code, err := cli(append(slices.Clone(l.OC.Lock.ConfigArgv), string(batch))...)
	if err != nil || code != 0 {
		t.Fatalf("%s set native configuration: status %d, %v, %s", inst.Name, code, err, output)
	}
	if _, err := l.Eng.StopAndObserve(ctx, id); err != nil {
		t.Fatalf("%s stop was not observed: %v", inst.Name, err)
	}
	if c, err := l.Eng.ContainerState(ctx, id); err != nil || c.Running {
		t.Fatalf("%s stopped state could not be verified: %v", inst.Name, err)
	}
	if err := l.Eng.Start(ctx, id); err != nil {
		t.Fatalf("%s restart: %v", inst.Name, err)
	}
	if c, err := l.OC.Observe(ctx, inst); err != nil || c.ID != id || !c.Running {
		t.Fatalf("%s verified runtime was not reused: %v", inst.Name, err)
	}
	waitNativeOpenClawReady(t, ctx, l, id)
	output, code, err = cli("config", "get", "logging.level", "--json")
	var actual string
	if err != nil || code != 0 || json.Unmarshal(bytes.TrimSpace(output), &actual) != nil || actual != setting {
		t.Fatalf("%s native configuration was not retained: status %d, %v, %s", inst.Name, code, err, output)
	}
	var restore []string
	if oldCode == 0 && json.Valid(bytes.TrimSpace(old)) {
		restore = []string{"config", "set", "--batch-json", `[{"path":"logging.level","value":` + strings.TrimSpace(string(old)) + `}]`}
	} else {
		restore = []string{"config", "unset", "logging.level"}
	}
	if _, err := l.Eng.StopAndObserve(ctx, id); err != nil {
		t.Fatalf("%s could not stop before restoring fixture config: %v", inst.Name, err)
	}
	worker := &engine.Spec{Name: inst.Container + "_fixture_restore", Image: image, Network: "none",
		Argv: append(slices.Clone(l.OC.Lock.CLIArgv), restore...), Env: l.OC.Lock.Env,
		Volumes:     []engine.VolumeMount{{Name: inst.Volume, Target: l.OC.Lock.StateTarget}},
		MemoryBytes: 2 << 30, PidsLimit: 512, TmpfsBytes: 640 << 20,
		Labels: map[string]string{engine.LabelManaged: "true", engine.LabelApp: inst.Name, engine.LabelRole: installer.OfflineConfigRole}}
	if out, code, err := l.Eng.RunOfflineOnce(ctx, worker, filepath.Join(l.Paths.Run, inst.Name+"-fixture-restore.env")); err != nil || code != 0 {
		t.Fatalf("%s restore fixture configuration: status %d, %v, %s", inst.Name, code, err, out)
	}
	if err := l.Eng.Start(ctx, id); err != nil {
		t.Fatalf("%s restart with restored configuration: %v", inst.Name, err)
	}
	waitNativeOpenClawReady(t, ctx, l, id)
	t.Logf("PASS A13 %s retained native OpenClaw configuration across graceful stop and exact restart", inst.Name)
}

func waitNativeOpenClawReady(t *testing.T, ctx context.Context, l *Lab, id string) {
	t.Helper()
	wait, stop := context.WithTimeout(ctx, 25*time.Second)
	defer stop()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for wait.Err() == nil {
		if c, err := l.Eng.ContainerState(wait, id); err == nil && l.OC.Ready(wait, c) {
			return
		}
		select {
		case <-wait.Done():
		case <-ticker.C:
		}
	}
	t.Fatal("the restarted OpenClaw gateway did not become ready")
}

// checkNativeOfflineWorkerRecovery reproduces the Docker objects left
// behind if the supervisor process ended after creating its setup worker.
func checkNativeOfflineWorkerRecovery(t *testing.T, ctx context.Context, l *Lab, inst installer.Instance) {
	t.Helper()
	spec := &engine.Spec{
		Name: inst.Container + "_config", Image: l.OC.Image, Network: "none",
		Argv: []string{"node", "-e", "setInterval(() => {}, 1000)"}, MemoryBytes: 128 << 20, PidsLimit: 32, TmpfsBytes: 16 << 20,
		Volumes: []engine.VolumeMount{{Name: inst.Volume, Target: l.OC.Lock.StateTarget}},
	}
	for _, owned := range []bool{false, true} {
		attempt, err := l.beginAttempt(ctx)
		if err != nil {
			t.Fatal(err)
		}
		spec.Labels = map[string]string{engine.LabelManaged: "true", engine.LabelApp: inst.Name, engine.LabelRole: installer.OfflineConfigRole}
		if owned {
			spec.Labels[engine.LabelOperation] = attempt.ID
		}
		id, err := l.Eng.Create(ctx, spec, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := l.Eng.Start(ctx, id); err != nil {
			_, _, _ = l.Eng.R.Run(ctx, nil, "rm", "--force", id)
			t.Fatal(err)
		}
		l.recoverAttempt()
		c, err := l.Eng.ContainerState(ctx, id)
		if owned {
			if !errors.Is(err, engine.ErrNotFound) {
				_, _, _ = l.Eng.R.Run(ctx, nil, "rm", "--force", id)
				t.Fatalf("crash recovery retained the ATL offline worker: %v", err)
			}
		} else {
			if err != nil || !c.Running {
				t.Fatalf("crash recovery changed the foreign offline worker: %v", err)
			}
			if _, _, err := l.Eng.R.Run(ctx, nil, "rm", "--force", id); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := l.Eng.InspectVolume(ctx, inst.Volume); err != nil {
		t.Fatalf("crash recovery removed the installer state volume: %v", err)
	}
	t.Log("PASS P1-05: interrupted setup recovery removed its isolated offline worker and preserved foreign objects and installer state")
}

// checkNativeSearchRouteSwitch uses ATL's real route configuration and disable
// paths, invoking only web_search and public retrieval, with no model request.
func checkNativeSearchRouteSwitch(t *testing.T, ctx context.Context, l *Lab, inst installer.Instance) {
	t.Helper()
	route, err := l.Routes.Create(routes.ChatGPT, "Native search policy check", "gpt-5.1-codex", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Ops.WithInstaller(ctx, route, "native-search-cloud-route", func() error { return nil }); err != nil {
		t.Fatalf("apply credential-free cloud-route config: %v", err)
	}
	check := func(phase, query string, wantProxy map[string]string) {
		t.Helper()
		c, err := l.OC.Observe(ctx, inst)
		if err != nil || c == nil || !c.Running {
			t.Fatalf("%s: installer is unavailable: %v", phase, err)
		}
		for _, name := range l.OC.Lock.CredentialEnv {
			if slices.Contains(c.EnvNames, name) {
				t.Fatalf("%s: an installer credential was injected", phase)
			}
		}
		proxyCheck := `const keys = Object.keys(process.env).filter(k => /proxy$/i.test(k));
			const actual = Object.fromEntries(keys.map(k => [k, process.env[k]]));
			const expected = JSON.parse(process.argv[1]);
			process.exit(keys.length === Object.keys(expected).length &&
				Object.entries(expected).every(([k, v]) => actual[k] === v) ? 0 : 1)`
		policy, _ := json.Marshal(wantProxy)
		if _, code, err := l.Eng.Exec(ctx, c.ID, []string{"node", "-e", proxyCheck, string(policy)}, nil); err != nil || code != 0 {
			t.Fatalf("%s: unexpected proxy policy (status %d): %v", phase, code, err)
		}
		if err := l.OC.SearchLinkReady(ctx); err != nil {
			t.Fatalf("%s: %v", phase, err)
		}
		results, err := l.OC.InvokeSearch(ctx, c.ID, "web_search", "env", query, 5)
		if err != nil || len(results) == 0 {
			t.Fatalf("%s: live search failed: %v", phase, err)
		}
		t.Logf("PASS P1-05 %s: exact proxy policy, no route credentials, %d usable live results", phase, len(results))
	}
	alias := l.OC.Infra.SearchRelay.Alias
	wantProxy := sandbox.ProxyEnv()
	wantProxy["NO_PROXY"], wantProxy["no_proxy"] = alias, alias
	check("cloud route", "SearXNG project search engine documentation", wantProxy)
	checkNativeKnownURLDuringOutage(t, ctx, l, route)
	for deadline := time.Now().Add(45 * time.Second); ; {
		if err := l.OC.Search.Check(ctx); err == nil {
			break
		} else if time.Now().After(deadline) || ctx.Err() != nil {
			t.Fatalf("search service did not become ready after retrieval check: %v", err)
		}
		time.Sleep(time.Second)
	}
	out, err := l.DisableRoute(ctx, route.ID)
	if err != nil || out[installer.Installer+"_local_access_removed"] != true {
		t.Fatalf("disable cloud route and remove its access: %v", err)
	}
	if _, err := l.Eng.ContainerState(ctx, sandbox.ContainerName(installer.Installer, "egress")); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("disabled cloud route left its proxy in place: %v", err)
	}
	check("route disabled", "SearXNG project user guide", map[string]string{"NO_PROXY": alias, "no_proxy": alias})
	checkNativeSearchConfigDrift(t, ctx, l, inst)

}

func checkNativeSearchConfigDrift(t *testing.T, ctx context.Context, l *Lab, inst installer.Instance) {
	t.Helper()
	cfg := filepath.Join(l.OC.Search.Dir, "settings.yml")
	original, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	edit := cfg + ".native-drift"
	replace := func(data []byte) {
		t.Helper()
		if err := os.WriteFile(edit, data, 0o444); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(edit, cfg); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		replace(original)
		if err := l.OC.Ensure(ctx, inst, nil, "native-search-config-restored"); err != nil {
			t.Errorf("restore route-free search link after drift test: %v", err)
		}
	}()
	replace(append(slices.Clone(original), []byte("\n# controlled CI config drift\n")...))
	if err := l.OC.Search.VerifyPolicy(ctx); !errors.Is(err, installer.ErrSearchDrift) {
		t.Fatalf("did not detect modified service config: %v", err)
	}
	if err := l.OC.Ensure(ctx, inst, nil, "native-search-config-drift"); err != nil {
		t.Fatal(err)
	}
	if l.OC.SearchLinkReady(ctx) == nil {
		t.Fatal("a reconfigured installer gained search authority despite config drift")
	}
	t.Log("PASS P1-05: live config drift blocked the search link during installer reconfiguration")
}

// noModelRunner guards the native acceptance operation before it can send
// a model request. Docker executes every setup and source retrieval step.
type noModelRunner struct {
	engine.Runner
}

func (r noModelRunner) Run(ctx context.Context, stdin []byte, args ...string) ([]byte, []byte, error) {
	if slices.Contains(args, "--session-id") && slices.Contains(args, "--message-file") {
		return nil, nil, errors.New("native acceptance stopped before model inference")
	}
	return r.Runner.Run(ctx, stdin, args...)
}

func checkNativeKnownURLDuringOutage(t *testing.T, ctx context.Context, l *Lab, route routes.Route) {
	t.Helper()
	// The route's stored preflight is synthetic and remains in this test
	// database. Credential-free native validation ends before any model turn.
	for _, allow := range []func() error{
		func() error {
			_, err := l.Routes.Record(route.ID, "native", "synthetic admission", "", routes.Verified)
			return err
		},
		func() error { _, err := l.Routes.Approve(route.ID, installer.Installer, true); return err },
		func() error { _, err := l.Routes.Enable(route.ID, true); return err },
	} {
		if err := allow(); err != nil {
			t.Fatal(err)
		}
	}

	l.OC.E.R = noModelRunner{l.OC.E.R}
	service := installer.SearchContainer()
	current, err := l.Eng.ContainerState(ctx, service)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Eng.StopAndObserve(ctx, current.ID); err != nil {
		t.Fatalf("stop search service for public retrieval check: %v", err)
	}
	defer func() {
		if err := l.Eng.Start(ctx, service); err != nil {
			t.Errorf("restart search service after public retrieval check: %v", err)
		}
	}()
	if c, err := l.Eng.ContainerState(ctx, service); err != nil || c.Running {
		t.Fatalf("search was still running during outage check: %v", err)
	}
	const official = "https://raw.githubusercontent.com/searxng/searxng/cd6d28091/README.rst"
	request, err := json.Marshal(ops.CreateBody{
		Action: "install", Name: "Native public retrieval check", OfficialURL: official, Goal: "Inspect the official documentation.",
		InstallerRouteID: route.ID, AppRoutePolicy: contract.RoutePolicy{RequireKnownBilling: true},
		ResourceIDs: []string{},
		Checks: []contract.Check{{ID: "c1", Feature: "public documentation", Mandatory: true, Kind: "http",
			Fixture: "GET /", Expected: "HTTP 200 containing SearXNG"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	op, _, err := l.Ops.Create("native-known-url", request)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		current, err := l.Ops.Get(op.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !ops.Active(current.State) {
			sources, err := l.Ops.Sources(op.ID)
			if err != nil || len(sources) != 1 || sources[0].RequestedURL != official ||
				sources[0].Status != 200 || !strings.Contains(strings.ToLower(sources[0].Text), "searxng") {
				t.Fatalf("known official URL was not selected, retrieved and saved with search down: state %s, %v", current.State, err)
			}
			t.Log("PASS P1-05: normal install research saved the supplied official source with search stopped and inference guarded")
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("known-URL operation did not finish before the deadline")
}

// displayFaultRunner injects errors or a replacement command into the synthetic launch.
type displayFaultRunner struct {
	engine.Runner
	image       string
	argv        []string
	failCommand string
}

func (r *displayFaultRunner) Run(ctx context.Context, stdin []byte, args ...string) ([]byte, []byte, error) {
	if len(args) > 0 && args[0] == r.failCommand {
		return nil, nil, errors.New("engine failure at /synthetic/private/path/display.env")
	}
	if len(args) > 0 && args[0] == "create" {
		if image := slices.Index(args, r.image); image >= 0 && r.argv != nil {
			args = append(slices.Clone(args[:image+1]), r.argv...)
		}
	}
	return r.Runner.Run(ctx, stdin, args...)
}

func checkFreshDisplayProfile(t *testing.T, ctx context.Context, l *Lab, app, format string) {
	t.Helper()
	name, err := l.ensureDisplayProfile(ctx, app, format)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Eng.RemoveVolume(context.Background(), name)
	key := "display.profiles:" + app
	record, version, err := l.S.GetSetting(key)
	var profiles []engine.VolumeMount
	if err != nil || json.Unmarshal([]byte(record), &profiles) != nil || len(profiles) != 1 || profiles[0].Name != name || profiles[0].Identity == "" {
		t.Fatalf("expected one recorded profile generation: %v", err)
	}
	retry, err := l.ensureDisplayProfile(ctx, app, format)
	if err != nil || retry != name {
		t.Fatalf("fresh profile retry did not reuse the same volume: %v", err)
	}
	volumes, _, err := l.Eng.R.Run(ctx, nil, "volume", "ls", "-q", "--filter", "label="+engine.LabelApp+"="+app)
	if err != nil || !slices.Equal(strings.Fields(string(volumes)), []string{name}) {
		t.Fatalf("fresh profile and retry did not leave exactly one engine volume: %q, %v", volumes, err)
	}
	if err := l.Eng.RemoveVolume(ctx, name); err != nil {
		t.Fatal(err)
	}
	if _, err := l.ensureDisplayProfile(ctx, app, format); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("expected missing profile refusal: %v", err)
	}
	after, afterVersion, err := l.S.GetSetting(key)
	if err != nil || after != record || afterVersion != version {
		t.Fatalf("missing profile refusal changed the recorded generation: %v", err)
	}
	if _, err := l.Eng.InspectVolume(ctx, name); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("missing profile refusal allocated a replacement: %v", err)
	}
	t.Log("PASS fresh profile allocated once across retry and missing generation stayed recorded")
}

func checkStoppedFirefoxHistory(t *testing.T, ctx context.Context, l *Lab, lk *BrowserLock, app, ref, volume, marker string) {
	t.Helper()
	output, code, err := inspectStoppedFirefoxHistory(ctx, l, lk, app, ref, volume, marker)
	if err != nil || code != 0 {
		t.Fatalf("stopped Firefox history or its integrity check did not pass: status %d, %v, %s", code, err, output)
	}
	t.Log("PASS graceful Firefox close retained a real navigation in an integrity-checked profile copy")
}

func inspectStoppedFirefoxHistory(ctx context.Context, l *Lab, lk *BrowserLock, app, ref, volume, marker string) ([]byte, int, error) {
	spec := lk.containerSpec(app, ref, volume, "about:blank")
	spec.Name += "_history_fixture"
	spec.Network = "none"
	spec.Volumes[0].ReadOnly = true
	spec.Argv = []string{"/usr/bin/python3", "-c", `
from pathlib import Path
import shutil, sqlite3, sys
profile = Path(sys.argv[1]) / "atl-profile"
prefix = "/tmp/"
for suffix in ("", "-wal", "-shm"):
    name = "places.sqlite" + suffix
    if (profile / name).is_file():
        shutil.copyfile(profile / name, prefix + name)
with sqlite3.connect("file:/tmp/places.sqlite?mode=ro", uri=True) as db:
    assert db.execute("PRAGMA integrity_check").fetchall() == [("ok",)]
    assert db.execute("SELECT count(*) FROM moz_places WHERE instr(url, ?) > 0 AND visit_count > 0",
                      (sys.argv[2],)).fetchone()[0] > 0
`, lk.ProfileTarget, marker}
	return l.Eng.RunOnce(ctx, spec)
}

func withLegacyProfile(t *testing.T, ctx context.Context, l *Lab, lk *BrowserLock, app, ref, volume, action string) {
	t.Helper()
	spec := lk.containerSpec(app, ref, volume, "about:blank")
	spec.Name += "_profile_fixture"
	spec.Argv = []string{"/usr/bin/python3", "-c", `
from pathlib import Path
import sys
p = Path.home() / "atl-legacy-profile-sentinel"
if sys.argv[1] == "write":
    p.write_text("legacy synthetic fixture")
else:
    assert p.read_text() == "legacy synthetic fixture"
`, action}
	id, err := l.Eng.Create(ctx, spec, filepath.Join(t.TempDir(), "profile.env"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Eng.R.Run(context.Background(), nil, "rm", "--force", id)
	if err := l.Eng.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	for range 30 {
		state, err := l.Eng.ContainerState(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if state.State == "exited" {
			if state.ExitCode != 0 {
				logs, _ := l.Eng.Logs(ctx, id, 12)
				t.Fatalf("legacy profile fixture returned %d: %s", state.ExitCode, logs)
			}
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("legacy profile fixture did not exit")
}

func checkNativeFramebuffer(t *testing.T, owner *client, path string) {
	t.Helper()
	conn, br, code := wsDial(t, owner, path, owner.l.Origin())
	defer conn.Close()
	if code != 101 {
		t.Fatalf("display upgrade returned %d", code)
	}
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	var buffered []byte
	read := func(n int) []byte {
		for len(buffered) < n {
			op, data, err := wsRecv(br)
			if err != nil || op != opBinary {
				t.Fatalf("reading RFB response: websocket opcode=%d error=%v", op, err)
			}
			buffered = append(buffered, data...)
		}
		data := buffered[:n]
		buffered = buffered[n:]
		return data
	}
	if greeting := string(read(12)); greeting != "RFB 003.008\n" {
		t.Fatalf("unexpected RFB greeting %q", greeting)
	}
	wsSend(conn, []byte("RFB 003.008\n"))
	if !slices.Contains(read(int(read(1)[0])), byte(1)) {
		t.Fatal("loopback VNC did not offer RFB security type None")
	}
	wsSend(conn, []byte{1})
	if binary.BigEndian.Uint32(read(4)) != 0 {
		t.Fatal("RFB negotiation failed")
	}
	wsSend(conn, []byte{1})
	init := read(24)
	nameLen := binary.BigEndian.Uint32(init[20:24])
	if nameLen > 4096 {
		t.Fatal("RFB desktop name is too large")
	}
	_ = read(int(nameLen))
	// Request a 1×1 non-incremental update. The default raw encoding returns a pixel.
	wsSend(conn, []byte{3, 0, 0, 0, 0, 0, 0, 1, 0, 1})
	update := read(4)
	if update[0] != 0 || binary.BigEndian.Uint16(update[2:4]) == 0 {
		t.Fatalf("expected a framebuffer update, received % x", update)
	}
	rect := read(12)
	if binary.BigEndian.Uint32(rect[8:12]) != 0 || init[4] == 0 || init[4] > 32 || init[4]%8 != 0 {
		t.Fatalf("expected a raw framebuffer rectangle, received % x", rect)
	}
	_ = read(int(init[4] / 8))
	t.Log("PASS authenticated RFB greeting and framebuffer update")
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
