package atl

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/installer"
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
	data, sp := fixturePlugin(t, srv.URL+"/p.tgz")
	infra := *c.l.OC.Infra
	infra.SearchPlugin = sp
	c.l.OC.Infra = &infra

	var commands []string
	var stageMounts []map[string]any
	tamper := false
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
			return verifierReport(sp, []string{}, false), 0
		case strings.Contains(cmd, "config set --batch-json"):
			commands = append(commands, "apply")
			if !strings.Contains(cmd, `"plugins.entries.searxng.enabled","value":false`) || !strings.Contains(cmd, `"tools.web.search.enabled","value":false`) {
				t.Error("search was activated although the owner has not turned it on")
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
			return verifierReport(sp, nil, tamper), 0
		}
		return "{}", 0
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

	mu.Lock()
	tamper = true
	mu.Unlock()
	drift := c.bootStatus()
	if drift.Bootstrap.State != "failed" || !strings.Contains(drift.Bootstrap.Error, "differ from the approved version") {
		t.Fatalf("plugin drift not reported as a blocking failure: %+v", drift.Bootstrap)
	}
}
