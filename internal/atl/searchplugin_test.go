package atl

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/testutil"
)

// fixturePlugin is a synthetic plugin archive with a matching lock entry.
func fixturePlugin(t *testing.T, url string) ([]byte, installer.SearchPlugin) {
	t.Helper()
	files := map[string]string{
		"package.json":         `{"name":"@openclaw/searxng-plugin","version":"9.9.9","peerDependencies":{"openclaw":">=9.9.9"}}`,
		"openclaw.plugin.json": `{"id":"searxng","contracts":{"webSearchProviders":["searxng"]}}`,
		"dist/index.js":        "export {}",
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	digests := map[string]string{}
	for _, name := range []string{"package.json", "openclaw.plugin.json", "dist/index.js"} {
		body := files[name]
		tw.WriteHeader(&tar.Header{Name: "package/" + name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
		s := sha256.Sum256([]byte(body))
		digests[name] = hex.EncodeToString(s[:])
	}
	tw.Close()
	gz.Close()
	data := buf.Bytes()
	sum := sha512.Sum512(data)
	return data, installer.SearchPlugin{Package: "@openclaw/searxng-plugin", ID: "searxng", Version: "9.9.9",
		Tarball: url, Integrity: "sha512-" + base64.StdEncoding.EncodeToString(sum[:]), ArchiveBytes: int64(len(data)),
		ArchiveFiles: digests, HostPeer: ">=9.9.9", InstalledRoot: "extensions/searxng",
		InstalledLinks: map[string]string{"node_modules/openclaw": "/app"}, DeclaredSurface: []string{"webSearchProviders: searxng"},
		ReviewedKeys: []string{"id", "contracts"}, StageTarget: "/atl-stage", StageFile: "p.tgz",
		InstallArgv: []string{"plugins", "install", "{archive}", "--force", "--no-enable", "--accept-capabilities"}}
}

func verifierReport(sp installer.SearchPlugin, enabled []string, tamper bool) string {
	files := map[string]string{}
	for k, v := range sp.ArchiveFiles {
		files[k] = v
	}
	if tamper {
		files["dist/index.js"] = strings.Repeat("0", 64)
	}
	b, _ := json.Marshal(map[string]any{"atl_plugin_verify": 1, "ok": true, "files": files, "links": sp.InstalledLinks, "enabled": enabled})
	return string(b)
}

// P1-02 (slice): the plan carries the plugin pins and a whole-plan digest;
// a stale plan is refused; the approved plugin is downloaded once, staged
// read-only, installed offline before configuration, verified, recorded,
// and later drift blocks the installer until setup is reviewed.
func TestBootstrapInstallsApprovedSearchPluginOfflineAndDetectsDrift(t *testing.T) {
	var data []byte
	var mu sync.Mutex
	downloads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		downloads++
		mu.Unlock()
		w.Write(data)
	}))
	defer srv.Close()
	c, fe := plannedLab(t, Options{HTTP: srv.Client()})
	fe.Images[c.l.HelperImage] = "sha256:atl-helper"
	data, sp := fixturePlugin(t, srv.URL+"/p.tgz")
	infra := *c.l.OC.Infra
	infra.SearchPlugin = sp
	c.l.OC.Infra = &infra

	var commands []string
	var stageMounts []map[string]any
	tamper := false
	probes := 0
	fe.Attached = func(init *testutil.FakeContainer) (string, int) {
		mu.Lock()
		defer mu.Unlock()
		cmd := strings.Join(init.Cmd, " ")
		if init.Networks[0] != "none" || !init.ReadOnly {
			t.Error("plugin setup must run offline on a read-only root")
		}
		switch {
		case strings.Contains(cmd, "plugins install"):
			commands = append(commands, "install")
			stageMounts = init.Mounts
			return "Installed plugin: searxng", 0
		case slices.Contains(init.Cmd, "-e"):
			commands = append(commands, "verify")
			if len(init.Mounts) != 1 {
				t.Error("the verifier received the plugin stage")
			}
			return verifierReport(sp, []string{"searxng"}, false), 0
		case strings.Contains(cmd, "config set --batch-json"):
			commands = append(commands, "apply")
			// A newly approved setup turns search on by default.
			if !strings.Contains(cmd, `"plugins.entries.searxng.enabled","value":true`) || !strings.Contains(cmd, `"tools.web.search.provider","value":"searxng"`) {
				t.Error("search policy was not activated for a new setup")
			}
		case strings.Contains(cmd, "config validate"):
			commands = append(commands, "validate")
		}
		return "{}", 0
	}
	fe.Exec = func(_ *testutil.FakeContainer, argv []string, _ []byte) (string, int) {
		if slices.Contains(argv, "--version") {
			return *c.l.OC.Lock.Image.Version, 0
		}
		if slices.Contains(argv, "-e") {
			mu.Lock()
			defer mu.Unlock()
			if strings.Contains(strings.Join(argv, " "), "atl_search_probe") {
				probes++
				return `{"atl_search_probe":1,"status":200,"provider":"searxng","results":[{"url":"https://docs.searxng.org/","title":"SearXNG","snippet":"docs"}]}`, 0
			}
			return verifierReport(sp, []string{"searxng"}, tamper), 0
		}
		return "{}", 0
	}
	fe.RunOnce = func(network string, argv []string) (string, int) {
		if network != "atl_app_search" {
			t.Errorf("a search service check ran on %s", network)
		}
		u := argv[slices.Index(argv, "--url")+1]
		switch {
		case strings.HasSuffix(u, "/healthz"):
			return `{"status":200,"body":"OK"}`, 0
		case strings.HasSuffix(u, "/config"):
			return `{"status":200,"body":"{\"engines\":[{\"name\":\"bing\",\"enabled\":true}],\"autocomplete\":\"\"}"}`, 0
		default:
			return `{"status":200,"body":"{\"results\":[{\"url\":\"https://docs.searxng.org/\",\"title\":\"SearXNG\",\"content\":\"x\",\"engine\":\"bing\"}],\"unresponsive_engines\":[]}"}`, 0
		}
	}

	c.l.mu.Lock()
	plan := c.l.boot.Plan
	c.l.completePlan(plan)
	c.l.mu.Unlock()
	if plan.SearchPlugin == nil || plan.SearchPlugin.Integrity != sp.Integrity || plan.ConfigRevision == "" || plan.PlanDigest == "" {
		t.Fatalf("plan lacks plugin pins or digests: %+v", plan)
	}
	var e apiError
	stale := approveBody(bootDigest)
	stale["plan_digest"] = "sha256:" + strings.Repeat("1", 64)
	if code := c.do("POST", "/api/v1/bootstrap/approve", stale, nil, &e); code != 409 || e.Code != "plan_mismatch" {
		t.Fatalf("stale plan approved: %d %+v", code, e)
	}
	ok := approveBody(bootDigest)
	ok["plan_digest"] = plan.PlanDigest
	if code := c.do("POST", "/api/v1/bootstrap/approve", ok, nil, nil); code != 200 {
		t.Fatalf("approve: %d", code)
	}
	got := c.waitBoot(func(v bootView) bool { return v.Bootstrap.State != "running" })
	if got.Bootstrap.State != "ready" || got.Record == nil || got.Record.SearchPlugin == nil {
		t.Fatalf("setup did not complete with the plugin: %+v", got)
	}
	if got.Record.SearchPlugin.ManifestDigest != sp.ExpectedManifestDigest() || got.Record.PlanDigest != plan.PlanDigest {
		t.Fatalf("record does not bind the approved plugin and plan: %+v", got.Record)
	}
	if got.Bootstrap.State != "ready" || got.Record.SearchService == nil || got.Record.SearchService.Check == nil ||
		got.Record.SearchService.Check.Outcome != "passed" || got.Record.SearchService.Check.UsableByEngine["bing"] != 1 || probes != 1 {
		t.Fatalf("setup completed without a live gateway search: %+v (probes %d)", got.Record.SearchService, probes)
	}
	if strings.Join(commands, ",") != "install,apply,validate,verify" || downloads != 1 {
		t.Fatalf("offline steps %v, downloads %d", commands, downloads)
	}
	stage := c.l.pluginStage()
	var bind map[string]any
	for _, m := range stageMounts {
		if m["Type"] == "bind" {
			bind = m
		}
	}
	if len(stageMounts) != 2 || bind == nil || bind["Source"] != stage || bind["Destination"] != "/atl-stage" || bind["RW"] != false {
		t.Fatalf("plugin stage was not mounted read-only alone: %+v", stageMounts)
	}
	if st, err := os.Stat(filepath.Join(stage, sp.StageFile)); err != nil || st.Mode().Perm() != 0o444 {
		t.Fatalf("staged archive: %v", err)
	}
	if !c.l.OC.SearchApproved() {
		t.Fatal("verified plugin not marked approved")
	}

	// Audit 3345a9a #4: ready needs a passed check for this config and a
	// verified service; each failure below must degrade status.
	setCheck := func(outcome string) {
		rec := c.l.bootRecord()
		rec.SearchService.Check.Outcome = outcome
		b, _ := json.Marshal(rec)
		c.l.S.SetSetting("bootstrap", string(b), -1)
	}
	setCheck("skipped_search_off")
	if st := c.bootStatus().Bootstrap; st.State != "degraded" || !strings.Contains(st.Error, "live check") {
		t.Fatalf("ready without a passed live search: %+v", st)
	}
	setCheck("passed")
	cfgFile := filepath.Join(c.l.OC.Search.Dir, "settings.yml")
	orig, _ := os.ReadFile(cfgFile)
	os.Chmod(cfgFile, 0o644)
	os.WriteFile(cfgFile, append(orig, []byte("\n# edited\n")...), 0o644)
	c.l.mu.Lock()
	c.l.healthAt = time.Time{}
	c.l.mu.Unlock()
	if st := c.bootStatus().Bootstrap; st.State != "degraded" {
		t.Fatalf("ready with edited search configuration: %+v", st)
	}
	os.WriteFile(cfgFile, orig, 0o444)
	for _, ct := range fe.Containers {
		if ct.Name == "atl_search_egress" {
			ct.Cmd = append(ct.Cmd, "--allow", "evil.example:443")
		}
	}
	c.l.mu.Lock()
	c.l.healthAt = time.Time{}
	c.l.mu.Unlock()
	if st := c.bootStatus().Bootstrap; st.State != "degraded" || !strings.Contains(st.Error, "egress proxy differs from approved policy") {
		t.Fatalf("ready with a widened search egress allowlist: %+v", st)
	}

	mu.Lock()
	tamper = true
	mu.Unlock()
	drift := c.bootStatus()
	if drift.Bootstrap.State != "failed" || !strings.Contains(drift.Bootstrap.Error, "differ from the approved version") {
		t.Fatalf("plugin drift not reported as a blocking failure: %+v", drift.Bootstrap)
	}
}

// A3: saving settings keeps the applied route identity that route disable
// relies on, and turning search off removes the search relay at once.
func TestSettingsKeepAppliedRouteAndRevokeSearchRelay(t *testing.T) {
	c, fe := plannedLab(t, Options{})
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

// Audit 3345a9a #2: a failed first setup stops what it started, and Quit
// stops leftover owned infrastructure even without a completion record,
// while preserving a foreign container that only shares a name.
func TestFailedSetupAndQuitLeaveNoInfrastructureRunning(t *testing.T) {
	c, fe := plannedLab(t, Options{})
	var data []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(data) }))
	defer srv.Close()
	c.l.pluginHTTP = srv.Client()
	data, sp := fixturePlugin(t, srv.URL+"/p.tgz")
	infra := *c.l.OC.Infra
	infra.SearchPlugin = sp
	c.l.OC.Infra = &infra
	c.l.OC.Search.Infra = &infra
	fe.Attached = func(init *testutil.FakeContainer) (string, int) {
		if strings.Contains(strings.Join(init.Cmd, " "), "config set --batch-json") {
			return "some unrecoverable configuration error", 1
		}
		return "{}", 0
	}
	fe.RunOnce = func(_ string, argv []string) (string, int) {
		u := argv[slices.Index(argv, "--url")+1]
		if strings.HasSuffix(u, "/config") {
			return `{"status":200,"body":"{\"engines\":[{\"name\":\"bing\",\"enabled\":true}],\"autocomplete\":\"\"}"}`, 0
		}
		return `{"status":200,"body":"OK"}`, 0
	}
	c.l.mu.Lock()
	plan := c.l.boot.Plan
	c.l.completePlan(plan)
	c.l.mu.Unlock()
	body := approveBody(bootDigest)
	body["plan_digest"] = plan.PlanDigest
	if code := c.do("POST", "/api/v1/bootstrap/approve", body, nil, nil); code != 200 {
		t.Fatalf("approve: %d", code)
	}
	got := c.waitBoot(func(v bootView) bool { return v.Bootstrap.State == "failed" })
	if got.Record != nil {
		t.Fatal("failed setup saved a record")
	}
	running := func(name string) bool {
		for _, ct := range fe.Containers {
			if ct.Name == name && ct.Running {
				return true
			}
		}
		return false
	}
	if running(installer.SearchContainer()) {
		t.Fatal("the failed setup left the search service running")
	}
	if v, _, _ := c.l.S.GetSetting("bootstrap.attempt"); v != "" {
		t.Fatal("the attempt journal was not cleared after cleanup")
	}

	// Quit without a completion record: owned leftovers stop, foreign stays.
	// Simulate the owned service left running (Docker allows one per name).
	var left *testutil.FakeContainer
	for _, ct := range fe.Containers {
		if ct.Name == installer.SearchContainer() {
			left = ct
		}
	}
	if left == nil {
		t.Fatal("the failed attempt did not create the search service")
	}
	left.Running = true
	fe.Containers["foreign"] = &testutil.FakeContainer{ID: "foreign", Name: "atl_installer_openclaw", Running: true, Networks: []string{"bridge"},
		Labels: map[string]string{"owner": "someone-else"}}
	c.l.mu.Lock()
	c.l.probe.Reachable = true
	c.l.mu.Unlock()
	if err := c.l.stopInfrastructure(); err != nil {
		t.Fatal(err)
	}
	if left.Running || !fe.Containers["foreign"].Running {
		t.Fatal("Quit did not stop owned infrastructure or touched a foreign container")
	}

	// A same-name, same-shape service still needs the recorded identity.
	record, err := json.Marshal(BootRecord{SearchService: &ServiceRecord{ContainerID: "recorded-before-replacement"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.l.S.SetSetting("bootstrap", string(record), -1); err != nil {
		t.Fatal(err)
	}
	left.Running = true
	if err := c.l.stopInfrastructure(); err == nil || !left.Running {
		t.Fatal("Quit touched an unrecognized replacement or failed to report it")
	}

	c.l.Eng.R = unavailableContainerInspection{fe}
	if err := c.l.stopInfrastructure(); err == nil || !strings.Contains(err.Error(), "engine inspection unavailable") {
		t.Fatalf("Quit treated an inspection failure as an absent container: %v", err)
	}
}

type unavailableContainerInspection struct {
	engine.Runner
}

func (r unavailableContainerInspection) Run(ctx context.Context, input []byte, args ...string) ([]byte, []byte, error) {
	if len(args) > 1 && args[0] == "container" && args[1] == "inspect" {
		return nil, nil, errors.New("engine inspection unavailable")
	}
	return r.Runner.Run(ctx, input, args...)
}
