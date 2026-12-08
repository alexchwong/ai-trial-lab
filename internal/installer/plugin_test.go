package installer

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
	"strings"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/testutil"
)

func TestInfraLockScopesSearchPolicyToOrdinaryInstaller(t *testing.T) {
	infra, err := LoadInfraLock()
	if err != nil {
		t.Fatal(err)
	}
	lock, err := LoadLock()
	if err != nil {
		t.Fatal(err)
	}
	if infra.Qualified {
		t.Fatal("infrastructure lock marked qualified without live search evidence")
	}
	if infra.SearchPlugin.ExpectedManifestDigest() == "" || len(infra.SearchPlugin.DeclaredSurface) != 1 {
		t.Fatal("plugin manifest or surface missing")
	}
	a := &Adapter{Lock: lock, Infra: infra}
	count := func(cfg []ConfigEntry, path string) (int, any) {
		n, v := 0, any(nil)
		for _, c := range cfg {
			if c.Path == path {
				n, v = n+1, c.Value
			}
		}
		return n, v
	}
	on, off := a.SearchConfig(true), a.SearchConfig(false)
	if n, v := count(on, "plugins.enabled"); n != 1 || v != true {
		t.Fatalf("active policy sets plugins.enabled %d times to %v", n, v)
	}
	if n, v := count(off, "plugins.enabled"); n != 1 || v != false {
		t.Fatalf("inactive policy sets plugins.enabled %d times to %v", n, v)
	}
	if n, v := count(on, "tools.deny"); n != 1 || len(v.([]any)) != 2 {
		t.Fatal("search activation weakened the tool denial")
	}
	for _, cfg := range [][]ConfigEntry{lock.PrivateInstallerConfig, lock.PersonalConfig} {
		for _, c := range cfg {
			if strings.HasPrefix(c.Path, "tools.web") || strings.HasPrefix(c.Path, "plugins.entries") ||
				c.Path == "plugins.allow" || c.Path == "tools.alsoAllow" || (c.Path == "plugins.enabled" && c.Value != false) {
				t.Fatalf("search policy reached a private or personal configuration: %s", c.Path)
			}
		}
	}
	if !strings.HasPrefix(a.ConfigRevision(), "sha256:") {
		t.Fatal("no configuration revision")
	}
}

func TestEnsureRefusesPluginStageForOtherInstances(t *testing.T) {
	lock, _ := LoadLock()
	infra, _ := LoadInfraLock()
	a := &Adapter{Lock: lock, Infra: infra, Image: "img@sha256:" + strings.Repeat("0", 64)}
	for _, name := range []string{PrivateInstaller, Personal} {
		err := a.EnsureWith(context.Background(), InstanceFor(name), nil, "t", EnsureOptions{PluginStage: "/stage"})
		if err == nil || !strings.Contains(err.Error(), "only the ordinary installer") {
			t.Fatalf("%s accepted the search plugin: %v", name, err)
		}
	}
}

type pkgFile struct {
	name string
	body string
	typ  byte
}

func buildArchive(t *testing.T, files []pkgFile) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		typ := f.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		h := &tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.body)), Typeflag: typ}
		if typ == tar.TypeSymlink {
			h.Size, h.Linkname = 0, "/etc/passwd"
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			tw.Write([]byte(f.body))
		}
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func pluginFor(data []byte, files []pkgFile) SearchPlugin {
	sum := sha512.Sum512(data)
	digests := map[string]string{}
	for _, f := range files {
		if f.typ == 0 {
			s := sha256.Sum256([]byte(f.body))
			digests[strings.TrimPrefix(f.name, "package/")] = hex.EncodeToString(s[:])
		}
	}
	return SearchPlugin{Package: "@openclaw/searxng-plugin", ID: "searxng", Version: "1.0.0",
		Integrity: "sha512-" + base64.StdEncoding.EncodeToString(sum[:]), ArchiveBytes: int64(len(data)),
		ArchiveFiles: digests, HostPeer: ">=1.0.0", DeclaredSurface: []string{"webSearchProviders: searxng"},
		ReviewedKeys: []string{"id", "contracts", "configSchema"}, StageFile: "p.tgz",
		InstalledLinks: map[string]string{"node_modules/openclaw": "/app"}}
}

func goodFiles(manifest map[string]any, pkg map[string]any) []pkgFile {
	if manifest == nil {
		manifest = map[string]any{"id": "searxng", "contracts": map[string]any{"webSearchProviders": []string{"searxng"}}, "configSchema": map[string]any{}}
	}
	if pkg == nil {
		pkg = map[string]any{"name": "@openclaw/searxng-plugin", "version": "1.0.0", "peerDependencies": map[string]string{"openclaw": ">=1.0.0"}}
	}
	m, _ := json.Marshal(manifest)
	p, _ := json.Marshal(pkg)
	return []pkgFile{{name: "package/package.json", body: string(p)}, {name: "package/openclaw.plugin.json", body: string(m)},
		{name: "package/dist/index.js", body: "export {}"}}
}

func TestVerifyArchiveAcceptsOnlyTheReviewedPlugin(t *testing.T) {
	files := goodFiles(nil, nil)
	data := buildArchive(t, files)
	p := pluginFor(data, files)
	if err := p.VerifyArchive(data); err != nil {
		t.Fatalf("reviewed archive refused: %v", err)
	}
	wrongIntegrity := p
	wrongIntegrity.Integrity = "sha512-AAAA"
	if err := wrongIntegrity.VerifyArchive(data); err == nil {
		t.Fatal("integrity mismatch accepted")
	}
	cases := map[string][]pkgFile{
		"extra contract": goodFiles(map[string]any{"id": "searxng", "contracts": map[string]any{
			"webSearchProviders": []string{"searxng"}, "webFetchProviders": []string{"x"}}}, nil),
		"unreviewed manifest field": goodFiles(map[string]any{"id": "searxng", "hooks": []string{"before_tool"},
			"contracts": map[string]any{"webSearchProviders": []string{"searxng"}}}, nil),
		"runtime dependency": goodFiles(nil, map[string]any{"name": "@openclaw/searxng-plugin", "version": "1.0.0",
			"dependencies": map[string]string{"left-pad": "1"}, "peerDependencies": map[string]string{"openclaw": ">=1.0.0"}}),
		"other package": goodFiles(nil, map[string]any{"name": "evil", "version": "1.0.0",
			"peerDependencies": map[string]string{"openclaw": ">=1.0.0"}}),
		"symlink member":   append(goodFiles(nil, nil), pkgFile{name: "package/link", typ: tar.TypeSymlink}),
		"traversal member": append(goodFiles(nil, nil), pkgFile{name: "package/../x", body: "x"}),
	}
	for name, files := range cases {
		data := buildArchive(t, files)
		p := pluginFor(data, files) // integrity matches: only content checks can refuse
		p.ArchiveFiles = pluginFor(buildArchive(t, goodFiles(nil, nil)), goodFiles(nil, nil)).ArchiveFiles
		if err := p.VerifyArchive(data); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	extra := append(goodFiles(nil, nil), pkgFile{name: "package/dist/extra.js", body: "x"})
	data = buildArchive(t, extra)
	p = pluginFor(data, extra)
	p.ArchiveFiles = pluginFor(buildArchive(t, files), files).ArchiveFiles
	if err := p.VerifyArchive(data); err == nil || !strings.Contains(err.Error(), "reviewed manifest") {
		t.Fatalf("unlisted file accepted: %v", err)
	}
}

func TestAcquireStagesVerifiedArchiveReadOnlyWithoutRedirects(t *testing.T) {
	files := goodFiles(nil, nil)
	data := buildArchive(t, files)
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/p.tgz", http.StatusFound)
			return
		}
		w.Write(data)
	}))
	defer srv.Close()
	p := pluginFor(data, files)
	dir := filepath.Join(t.TempDir(), "stage")
	p.Tarball = srv.URL + "/redirect"
	if err := p.Acquire(context.Background(), srv.Client(), dir, nil, "test-download"); err == nil || !strings.Contains(err.Error(), "HTTP 302") {
		t.Fatalf("redirect followed: %v", err)
	}
	p.Tarball = srv.URL + "/p.tgz"
	if err := p.Acquire(context.Background(), srv.Client(), dir, nil, "test-download"); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dir, p.StageFile))
	if err != nil || st.Mode().Perm() != 0o444 {
		t.Fatalf("stage file mode %v: %v", st.Mode(), err)
	}
	if d, _ := os.Stat(dir); d.Mode().Perm() != 0o755 {
		t.Fatalf("stage dir mode %v", d.Mode())
	}
	before := hits
	if err := p.Acquire(context.Background(), srv.Client(), dir, nil, "test-download"); err != nil || hits != before {
		t.Fatalf("verified stage was not reused: %v (hits %d→%d)", err, before, hits)
	}
	os.Chmod(filepath.Join(dir, p.StageFile), 0o644)
	os.WriteFile(filepath.Join(dir, p.StageFile), []byte("tampered"), 0o644)
	if err := p.Acquire(context.Background(), srv.Client(), dir, nil, "test-download"); err != nil || hits != before+1 {
		t.Fatalf("tampered stage not replaced from the registry: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, p.StageFile)); !bytes.Equal(got, data) {
		t.Fatal("stage does not hold the verified archive")
	}
}

func TestCheckReportFailsClosedOnDriftAndUnexpectedActivation(t *testing.T) {
	infra, _ := LoadInfraLock()
	p := infra.SearchPlugin
	report := func(mut func(*PluginReport)) []byte {
		r := PluginReport{OK: true, Files: map[string]string{}, Links: map[string]string{}, Enabled: []string{"searxng"}}
		for k, v := range p.ArchiveFiles {
			r.Files[k] = v
		}
		for k, v := range p.InstalledLinks {
			r.Links[k] = v
		}
		if mut != nil {
			mut(&r)
		}
		b, _ := json.Marshal(r)
		return append([]byte("noise\n{\"atl_plugin_verify\":1,"), b[1:]...)
	}
	if _, err := p.checkReport(report(nil), []string{"searxng"}); err != nil {
		t.Fatalf("matching installation refused: %v", err)
	}
	for name, mut := range map[string]func(*PluginReport){
		"changed file": func(r *PluginReport) { r.Files["dist/index.js"] = strings.Repeat("0", 64) },
		"extra file":   func(r *PluginReport) { r.Files["dist/x.js"] = strings.Repeat("0", 64) },
		"other link":   func(r *PluginReport) { r.Links["node_modules/openclaw"] = "/etc" },
		"absent":       func(r *PluginReport) { r.OK, r.Step, r.Reason = false, "files", "plugin is not installed" },
	} {
		if _, err := p.checkReport(report(mut), nil); err == nil || !strings.Contains(err.Error(), "differs from its approved version") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := p.checkReport(report(func(r *PluginReport) { r.Enabled = []string{"openai", "searxng"} }), []string{"searxng"}); err == nil {
		t.Fatal("unexpected plugin activation accepted")
	}
	if _, err := p.checkReport(report(nil), []string{}); err == nil {
		t.Fatal("search enabled while the owner turned it off")
	}
	if _, err := p.checkReport([]byte("no report"), nil); err == nil {
		t.Fatal("missing verifier output accepted")
	}
}

func TestSearchProbeMapsFailuresToSpecificErrors(t *testing.T) {
	line := func(s string) []byte { return []byte("noise\n{\"atl_search_probe\":1," + s + "}\n") }
	cases := map[string]error{
		`"status":404,"error":"not_found"`:                                                      ErrSearchToolMissing,
		`"status":401,"error":"unauthorized"`:                                                   ErrSearchForbidden,
		`"status":403,"error":"tool_call_blocked"`:                                              ErrSearchForbidden,
		`"status":503,"error":"unavailable"`:                                                    ErrSearchUnavailable,
		`"status":500,"error":"tool_error","message":"x"`:                                       ErrSearchFailed,
		`"status":200,"provider":"brave","results":[]`:                                          ErrSearchFailed,
		`"status":200,"provider":"searxng","results":[]`:                                        ErrSearchNoResults,
		`"status":200,"provider":"searxng","results":[{"url":"http://x.example/","title":"t"}]`: ErrSearchNoResults,
	}
	for body, want := range cases {
		if _, err := mapProbe(line(body)); !errors.Is(err, want) {
			t.Errorf("%s: got %v, want %v", body, err, want)
		}
	}
	if _, err := mapProbe([]byte("garbage")); !errors.Is(err, ErrSearchFailed) {
		t.Fatal("missing probe report accepted")
	}
	got, err := mapProbe(line(`"status":200,"provider":"searxng","results":[{"url":"https://docs.searxng.org/","title":"SearXNG","snippet":"s"},{"url":"https://u:p@x.example/","title":"t"}]`))
	if err != nil || len(got) != 1 || got[0].URL != "https://docs.searxng.org/" {
		t.Fatalf("usable results: %v %v", got, err)
	}
}

func TestSearchServiceConfigIsLockedAndSecretFree(t *testing.T) {
	infra, _ := LoadInfraLock()
	s := &SearchService{Infra: infra, Dir: t.TempDir()}
	cfg := string(s.Settings())
	for _, want := range []string{`keep_only: ["bing"]`, "limiter: false", "formats: [json]", `all://: ["http://atl-egress:3128"]`, "enable_metrics: false"} {
		if !strings.Contains(cfg, want) {
			t.Errorf("settings lack %q", want)
		}
	}
	if strings.Contains(cfg, "secret_key") {
		t.Fatal("the generated settings file holds a secret")
	}
	spec := s.spec("docker.io/searxng/searxng@sha256:"+strings.Repeat("a", 64), "t")
	if err := spec.Validate(); err != nil {
		t.Fatal(err)
	}
	args, err := engine.CreateArgs(spec, "/run/x.env")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	if strings.Contains(joined, spec.Env["SEARXNG_SECRET"]) || !strings.Contains(joined, "--user 977:977") ||
		!strings.Contains(joined, "/var/cache/searxng:rw,nosuid,nodev,noexec,uid=977,gid=977,mode=0700") ||
		!strings.Contains(joined, "--read-only") || strings.Contains(joined, "--publish") {
		t.Fatalf("unexpected search service boundary: %s", joined)
	}
	if spec.Network != "atl_app_search" || len(spec.ExtraNetworks) != 0 {
		t.Fatal("the search service must be on its own network only")
	}
}

func TestOfflineStepRetriesOnlyStateMaintenance(t *testing.T) {
	old := maintenanceRetry
	maintenanceRetry = 10 * time.Millisecond
	defer func() { maintenanceRetry = old }()
	lock, _ := LoadLock()
	fe := testutil.NewFakeEngine()
	calls := 0
	fe.Attached = func(*testutil.FakeContainer) (string, int) {
		calls++
		if calls == 1 {
			return "OpenClaw state at /home/node/.openclaw/state/openclaw.sqlite is undergoing offline maintenance by sqlite-maintenance process 60, started x; retry when it finishes.", 1
		}
		return "{}", 0
	}
	img := "img@sha256:" + strings.Repeat("0", 64)
	fe.Images[img] = "sha256:img"
	a := &Adapter{E: engine.Engine{R: fe}, Lock: lock, Image: img, EnvDir: t.TempDir()}
	if err := a.configureOffline(context.Background(), InstanceFor(PrivateInstaller), map[string]string{}, lock.PrivateInstallerConfig, false, "", ""); err != nil {
		t.Fatalf("maintenance refusal was not retried: %v", err)
	}
	if calls != 3 {
		t.Fatalf("offline calls = %d, want apply twice then validate", calls)
	}
	calls = 0
	fe.Attached = func(*testutil.FakeContainer) (string, int) { calls++; return "some other failure", 1 }
	if err := a.configureOffline(context.Background(), InstanceFor(PrivateInstaller), map[string]string{}, lock.PrivateInstallerConfig, false, "", ""); err == nil || calls != 1 {
		t.Fatalf("a non-maintenance failure was retried or accepted: %v (%d calls)", err, calls)
	}
}

func TestStatusSeparatesPendingSearchSettingFromDrift(t *testing.T) {
	lock, _ := LoadLock()
	infra, _ := LoadInfraLock()
	fe := testutil.NewFakeEngine()
	on := true
	applied := "off" // the installer was last configured with search off
	report := func(ok bool) string {
		r := map[string]any{"atl_plugin_verify": 1, "ok": ok, "files": infra.SearchPlugin.ArchiveFiles, "links": infra.SearchPlugin.InstalledLinks}
		if !ok {
			r["step"], r["reason"] = "config", "effective tools.web.search.enabled differs"
		}
		b, _ := json.Marshal(r)
		return string(b)
	}
	fe.Exec = func(_ *testutil.FakeContainer, argv []string, _ []byte) (string, int) {
		policy := argv[len(argv)-1]
		offPolicy := strings.Contains(policy, `"tools.web.search.enabled","value":false`)
		return report((applied == "off") == offPolicy), 0
	}
	fe.Containers["c"] = &testutil.FakeContainer{ID: "c", Name: "x", Running: true, Networks: []string{"atl_app_installer"}}
	a := &Adapter{E: engine.Engine{R: fe}, Lock: lock, Infra: infra, SearchEnabled: func() bool { return on }}
	a.SetSearchApproved(true)
	if _, err := a.VerifySearchPlugin(context.Background(), "c", false); !errors.Is(err, ErrSearchPolicyPending) {
		t.Fatalf("pending setting reported as %v", err)
	}
	applied = "neither"
	fe.Exec = func(_ *testutil.FakeContainer, _ []string, _ []byte) (string, int) { return report(false), 0 }
	if _, err := a.VerifySearchPlugin(context.Background(), "c", false); !errors.Is(err, ErrPluginDrift) {
		t.Fatalf("policy matching neither approved state reported as %v", err)
	}
}
