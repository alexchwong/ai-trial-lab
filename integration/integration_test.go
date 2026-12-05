//go:build integration

// Package integration drives the real supervisor binary against a real
// Docker Engine through the same HTTP entry points the GUI uses.
// Run with: go test -tags integration ./integration -v
// Requires a local Docker Engine (>= 25.0.5) and Compose v2. Uses only the
// locally built helper image, so no registry access is needed.
package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type sup struct {
	t       *testing.T
	home    string
	bin     string
	cmd     *exec.Cmd
	origin  string
	port    string
	hc      *http.Client
	csrf    string
	version string
}

var binDir string

func TestMain(m *testing.M) {
	d, err := os.MkdirTemp("", "ailab-it-bin")
	if err != nil {
		panic(err)
	}
	binDir = d
	build := func(out, pkg string, cgo bool, extra ...string) {
		args := append([]string{"build", "-o", filepath.Join(d, out)}, extra...)
		args = append(args, pkg)
		c := exec.Command("go", args...)
		c.Dir = ".."
		c.Env = append(os.Environ(), "CGO_ENABLED="+map[bool]string{true: "1", false: "0"}[cgo])
		if b, err := c.CombinedOutput(); err != nil {
			panic(string(b))
		}
	}
	build("ailab", "./cmd/ailab", true, "-ldflags", "-X github.com/alexchwong/ai-trial-lab/internal/lab.Version=0.0.0-it")
	build("ailab-helper", "./cmd/ailab-helper", false)
	code := m.Run()
	os.RemoveAll(d)
	os.Exit(code)
}

func start(t *testing.T, home string) *sup {
	s := &sup{t: t, home: home, bin: filepath.Join(binDir, "ailab")}
	env := append(os.Environ(), "AILAB_HOME="+home, "AILAB_HELPER="+filepath.Join(binDir, "ailab-helper"))
	logf, _ := os.OpenFile(filepath.Join(home, "sup.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	s.cmd = exec.Command(s.bin, "supervise")
	s.cmd.Env, s.cmd.Stdout, s.cmd.Stderr = env, logf, logf
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var u string
	for i := 0; i < 150; i++ {
		c := exec.Command(s.bin, "url")
		c.Env = env
		if out, err := c.Output(); err == nil && strings.HasPrefix(string(out), "http") {
			u = strings.TrimSpace(string(out))
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if u == "" {
		b, _ := os.ReadFile(filepath.Join(home, "sup.log"))
		t.Fatalf("supervisor did not start: %s", b)
	}
	pu, _ := url.Parse(u)
	s.origin = pu.Scheme + "://" + pu.Host
	s.port = pu.Port()
	jar, _ := cookiejar.New(nil)
	// The browser resolves *.localhost to loopback; emulate that.
	s.hc = &http.Client{Jar: jar, Timeout: 10 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{Proxy: nil, DialContext: func(ctx context.Context, n, addr string) (net.Conn, error) {
			_, port, _ := net.SplitHostPort(addr)
			var d net.Dialer
			return d.DialContext(ctx, n, "127.0.0.1:"+port)
		}}}
	resp, err := s.hc.Get(u)
	if err != nil || resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("bootstrap: %v %v", err, resp)
	}
	var sess struct{ CSRF, Version string }
	s.get("/api/v1/session", &sess)
	s.csrf, s.version = sess.CSRF, sess.Version
	return s
}

func (s *sup) stop() {
	_ = s.cmd.Process.Signal(os.Interrupt)
	_, _ = s.cmd.Process.Wait()
}

func (s *sup) req(method, path string, body any, out any) (int, string) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	r, _ := http.NewRequest(method, s.origin+path, rd)
	if method != "GET" {
		r.Header.Set("Origin", s.origin)
		r.Header.Set("X-CSRF-Token", s.csrf)
		r.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.hc.Do(r)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode < 300 {
		if err := json.Unmarshal(b, out); err != nil {
			s.t.Fatalf("%s %s: %v: %s", method, path, err, b)
		}
	}
	return resp.StatusCode, string(b)
}

func (s *sup) get(path string, out any) { s.must("GET", path, nil, out) }
func (s *sup) post(path string, body, out any) { s.must("POST", path, body, out) }
func (s *sup) must(method, path string, body, out any) {
	if code, b := s.req(method, path, body, out); code >= 300 {
		s.t.Fatalf("%s %s: %d %s", method, path, code, b)
	}
}

func (s *sup) waitOp(id string) map[string]any {
	for i := 0; i < 600; i++ {
		var o struct {
			Operation map[string]any   `json:"operation"`
			Steps     []map[string]any `json:"steps"`
		}
		s.get("/api/v1/operations/"+id, &o)
		switch o.Operation["state"] {
		case "succeeded", "failed", "interrupted":
			return map[string]any{"state": o.Operation["state"], "error": o.Operation["error"], "steps": o.Steps}
		}
		time.Sleep(200 * time.Millisecond)
	}
	s.t.Fatal("operation did not finish")
	return nil
}

func (s *sup) install(recipeID, profile, route string) map[string]any {
	var p struct{ ID string }
	s.post("/api/v1/plans", map[string]any{"recipe_id": recipeID, "profile": profile, "route": route}, &p)
	var op struct{ Operation string }
	s.post("/api/v1/plans/"+p.ID+"/approve", map[string]any{"version": 1, "idempotency_key": "it-" + p.ID}, &op)
	return s.waitOp(op.Operation)
}

func docker(t *testing.T, args ...string) (string, error) {
	out, err := exec.Command("docker", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func testRecipe(id, profile, helperImage string, extra map[string]any) map[string]any {
	r := map[string]any{
		"schema": "ailab.recipe/1", "id": id, "name": "IT " + id, "version": "1",
		"publisher": map[string]any{"name": "test", "url": "https://example.org"},
		"sources":   []any{map[string]any{"url": "https://example.org", "kind": "docs"}},
		"install_kind": "container", "profiles": []string{profile},
		"platforms": []any{map[string]any{"os": "linux", "arch": "amd64"}, map[string]any{"os": "linux", "arch": "arm64"}, map[string]any{"os": "windows", "arch": "amd64"}},
		"features":  []any{map[string]any{"id": "run", "requires": map[string]any{}, "routes": []string{"local"}}},
		"routes":    []any{map[string]any{"id": "local", "provider": "local", "billing": "local", "mechanism": "test double"}},
		"ui":        map[string]any{"type": "browser", "service": "web", "port": 8080, "path": "/"},
		"artifacts": []any{map[string]any{"kind": "oci", "ref": helperImage, "verification": "oci_digest"}},
		"services":  []any{map[string]any{"name": "web", "artifact": 0, "command": []string{"fake-llm", "--listen", ":8080"}, "ports": []any{map[string]any{"container": 8080, "name": "ui"}}}},
		"managed_paths": []any{map[string]any{"name": "data", "target": "/data", "kind": "app_data"}},
		"health":         map[string]any{"kind": "http", "service": "web", "path": "/health", "expect_status": 200, "timeout_s": 60},
		"functional_test": map[string]any{"kind": "inference", "service": "web", "method": "POST", "path": "/completion", "body": `{"prompt":"x UNIQUE-OK y"}`, "expect_body": "UNIQUE-OK"},
		"teardown": map[string]any{}, "retention": map[string]any{"outputs": "keep", "app_data": "keep"},
		"provenance": map[string]any{"generated_by": "user", "reviewed": false},
	}
	if profile == "private" {
		r["mounts"] = []any{map[string]any{"folder": "private_inbox", "target": "/in", "access": "read"}, map[string]any{"folder": "private_outbox", "target": "/out", "access": "read_write"}}
	} else {
		r["mounts"] = []any{map[string]any{"folder": "app_inbox", "target": "/in", "access": "read"}, map[string]any{"folder": "app_outbox", "target": "/out", "access": "read_write"}}
	}
	for k, v := range extra {
		r[k] = v
	}
	return r
}

func TestEndToEnd(t *testing.T) {
	if _, err := docker(t, "info"); err != nil {
		t.Skip("no docker engine")
	}
	home := t.TempDir()
	s := start(t, home)
	defer func() { s.stop() }()
	defer cleanupDocker(t)
	helper := "ailab/helper:" + strings.ReplaceAll(s.version, "+", "-")

	t.Run("engine status and mount check", func(t *testing.T) {
		s.t = t
		var st struct{ Engine map[string]any }
		s.get("/api/v1/status", &st)
		if st.Engine["mount_check"] != "passed" || st.Engine["private_capable"] != true {
			t.Fatalf("%v", st.Engine)
		}
	})

	t.Run("run checks", func(t *testing.T) {
		s.t = t
		var rep struct {
			Failed  int
			Results []map[string]any
		}
		s.post("/api/v1/checks/run", map[string]any{}, &rep)
		for _, r := range rep.Results {
			t.Logf("%-40v %-8v %v", r["id"], r["status"], r["detail"])
		}
		if rep.Failed > 0 {
			t.Fatal("checks failed")
		}
	})

	t.Run("cloud container install is hardened", func(t *testing.T) {
		s.t = t
		s.post("/api/v1/recipes/accept", testRecipe("it-web", "cloud", helper, nil), nil)
		res := s.install("it-web", "cloud", "local")
		if res["state"] != "succeeded" {
			t.Fatalf("%v", res)
		}
		id, _ := docker(t, "ps", "-q", "--filter", "label=com.docker.compose.project=ailab-it-web")
		out, _ := docker(t, "inspect", "--format", `{{json .HostConfig.CapDrop}}|{{.HostConfig.ReadonlyRootfs}}|{{json .HostConfig.SecurityOpt}}|{{.Config.User}}|{{json .HostConfig.PortBindings}}|{{.HostConfig.Privileged}}`, id)
		for _, want := range []string{`["ALL"]`, "|true|", "no-new-privileges:true", fmt.Sprintf("|%d:%d|", os.Getuid(), os.Getgid()), `"HostIp":"127.0.0.1"`, "|false"} {
			if !strings.Contains(out, want) {
				t.Errorf("container missing %s: %s", want, out)
			}
		}
		var apps []map[string]any
		s.get("/api/v1/apps", &apps)
		var ui string
		for _, a := range apps {
			if a["id"] == "it-web" {
				ui, _ = a["ui_url"].(string)
			}
		}
		if !strings.HasPrefix(ui, "http://app-it-web.localhost:") {
			t.Fatal(ui)
		}
		resp, err := s.hc.Get(ui)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("app UI: %v %v", err, resp)
		}
		// The management session cookie is host-only: not sent to the app's hostname.
		u, _ := url.Parse(ui)
		if len(s.hc.Jar.Cookies(u)) != 0 {
			t.Fatal("management cookie would be sent to the app's hostname")
		}
		var mx struct {
			Cells    map[string]map[string]map[string]any
			Warnings []string
		}
		s.get("/api/v1/folders/matrix", &mx)
		if len(mx.Warnings) > 0 || mx.Cells["it-web-inbox"]["it-web"]["state"] != "read" || mx.Cells["it-web-outbox"]["it-web"]["state"] != "read_write" {
			t.Fatalf("matrix %v %v", mx.Cells["it-web-inbox"], mx.Warnings)
		}
	})

	t.Run("update failure rolls back version and data", func(t *testing.T) {
		s.t = t
		vol := "ailab_cloud_it_web_data"
		if out, err := docker(t, "run", "--rm", "--network", "none", "-v", vol+":/d", helper, "write-file", "/d/marker", "before-update"); err != nil {
			t.Fatal(out)
		}
		bad := testRecipe("it-web", "cloud", helper, map[string]any{"version": "2",
			"functional_test": map[string]any{"kind": "inference", "service": "web", "method": "POST", "path": "/completion", "body": `{"prompt":"x"}`, "expect_body": "NEVER-PRESENT"}})
		s.post("/api/v1/recipes/accept", bad, nil)
		var p struct{ ID string }
		s.post("/api/v1/apps/it-web/update-plan", map[string]any{}, &p)
		var pv struct{ Version int64 }
		s.get("/api/v1/plans/"+p.ID, &pv)
		var op struct{ Operation string }
		s.post("/api/v1/plans/"+p.ID+"/approve", map[string]any{"version": pv.Version, "idempotency_key": "upd"}, &op)
		res := s.waitOp(op.Operation)
		if res["state"] != "failed" || !strings.Contains(fmt.Sprint(res["error"]), "rolled back") {
			t.Fatalf("%v", res)
		}
		probe := t.TempDir()
		os.Chmod(probe, 0o777)
		if out, err := docker(t, "run", "--rm", "--network", "none", "-v", vol+":/d:ro", "-v", probe+":/o", helper, "tar-create", "/d", "/o/x.tar"); err != nil {
			t.Fatal(out)
		}
		tb, _ := os.ReadFile(filepath.Join(probe, "x.tar"))
		if !bytes.Contains(tb, []byte("before-update")) {
			t.Fatal("data not restored after rollback")
		}
		var apps []map[string]any
		s.get("/api/v1/apps", &apps)
		for _, a := range apps {
			if a["id"] == "it-web" && (a["state"] != "ready" || a["installed_version"] != "1") {
				t.Fatalf("not rolled back: %v", a)
			}
		}
		running, _ := docker(t, "ps", "-q", "--filter", "label=com.docker.compose.project=ailab-it-web")
		if running == "" {
			t.Fatal("previous version not running after rollback")
		}
		// The rolled-back attempt cannot be resumed or cleaned up, even by a
		// direct request; the restored containers keep running.
		for _, action := range []string{"resume", "cleanup"} {
			if code, body := s.req("POST", "/api/v1/operations/"+op.Operation+"/"+action, map[string]any{}, nil); code < 400 {
				t.Fatalf("%s of a rolled-back update accepted: %d %s", action, code, body)
			}
		}
		if again, _ := docker(t, "ps", "-q", "--filter", "label=com.docker.compose.project=ailab-it-web"); again != running {
			t.Fatal("restored containers changed after rejected recovery requests")
		}
		// Restore the good recipe for later steps.
		s.post("/api/v1/recipes/accept", testRecipe("it-web", "cloud", helper, nil), nil)
	})

	t.Run("private app: relay, egress, extraction, fail closed", func(t *testing.T) {
		s.t = t
		s.post("/api/v1/recipes/accept", testRecipe("it-priv", "private", helper, nil), nil)
		res := s.install("it-priv", "private", "local")
		if res["state"] != "succeeded" {
			t.Fatalf("%v", res)
		}
		var open struct{ Action, Token, Next string }
		s.post("/api/v1/private/it-priv-private/open", map[string]any{}, &open)
		relayBase := strings.TrimSuffix(open.Action, "/ailab-auth")
		resp, _ := s.hc.Get(relayBase + "/")
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("relay without sign-in: %d", resp.StatusCode)
		}
		form := url.Values{"token": {open.Token}, "next": {"/"}}
		r, _ := http.NewRequest("POST", open.Action, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", "http://app-it-web.localhost:"+s.port)
		if resp, _ := s.hc.Do(r); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("hand-over from a cloud app origin: %d", resp.StatusCode)
		}
		r, _ = http.NewRequest("POST", open.Action, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", s.origin)
		if resp, _ := s.hc.Do(r); resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("hand-over from lab: %d", resp.StatusCode)
		}
		resp, _ = s.hc.Get(relayBase + "/")
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 || !strings.Contains(string(b), "private test double") {
			t.Fatalf("private UI via relay: %d %s", resp.StatusCode, b)
		}
		// A cloud app page's script (other origin) cannot read the private zone.
		r, _ = http.NewRequest("POST", relayBase+"/completion", strings.NewReader(`{"prompt":"x"}`))
		r.Header.Set("Origin", "http://app-it-web.localhost:"+s.port)
		if resp, _ := s.hc.Do(r); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("cross-origin request into private zone: %d", resp.StatusCode)
		}
		// Egress from the private network.
		net := "ailab-private-it-priv-private"
		if out, err := docker(t, "run", "--rm", "--network", net, helper, "resolve", "example.com"); err == nil {
			t.Fatalf("external DNS from private network: %s", out)
		}
		if out, err := docker(t, "run", "--rm", "--network", net, helper, "dial", "1.1.1.1:443"); err == nil {
			t.Fatalf("outbound TCP from private network: %s", out)
		}
		gw, _ := docker(t, "network", "inspect", "-f", "{{(index .IPAM.Config 0).Gateway}}", net)
		if gw != "" {
			if out, err := docker(t, "run", "--rm", "--network", net, helper, "dial", gw+":"+s.port); err == nil {
				t.Fatalf("private network reached the lab management service: %s", out)
			}
		}
		// Fixed extraction workflow.
		var fs []map[string]any
		s.get("/api/v1/folders", &fs)
		var inbox string
		for _, f := range fs {
			if f["id"] == "private-inbox" {
				inbox = f["path"].(string)
			}
		}
		os.WriteFile(filepath.Join(inbox, "doc.txt"), []byte("Intro line.\nThe code is UNIQUE-7f3a9 in the archive.\nEnd."), 0o644)
		var ex struct{ Result map[string]any }
		s.post("/api/v1/private/extract", map[string]any{"app_id": "it-priv-private", "file": "doc.txt", "question": "What is the code?"}, &ex)
		if ex.Result["source_quote_found_in_document"] != true {
			t.Fatalf("%v", ex.Result)
		}
		// Stop inference: visible failure, no cloud retry.
		s.post("/api/v1/apps/it-priv-private/stop", map[string]any{}, nil)
		code, body := s.req("POST", "/api/v1/private/extract", map[string]any{"app_id": "it-priv-private", "file": "doc.txt", "question": "q"}, nil)
		if code < 400 || !strings.Contains(body, "no cloud retry") {
			t.Fatalf("stopped model did not fail visibly: %d %s", code, body)
		}
		// Private → cloud handoff needs approval.
		code, body = s.req("POST", "/api/v1/transfers", map[string]any{"source_folder": "private-inbox", "dest_folder": "exchange", "files": []string{"doc.txt"}}, nil)
		if code < 400 || !strings.Contains(body, "approval") {
			t.Fatalf("private → cloud without approval: %d %s", code, body)
		}
	})

	t.Run("remove keeps data, delete data removes it", func(t *testing.T) {
		s.t = t
		var op struct{ Operation string }
		s.post("/api/v1/apps/it-web/remove", map[string]any{}, &op)
		if res := s.waitOp(op.Operation); res["state"] != "succeeded" {
			t.Fatalf("%v", res)
		}
		if out, _ := docker(t, "volume", "ls", "-q", "--filter", "name=ailab_cloud_it_web_data"); out == "" {
			t.Fatal("remove deleted the app's data volume")
		}
		s.post("/api/v1/apps/it-web/delete-data", map[string]any{}, &op)
		if res := s.waitOp(op.Operation); res["state"] != "succeeded" {
			t.Fatalf("%v", res)
		}
		if out, _ := docker(t, "volume", "ls", "-q", "--filter", "name=ailab_cloud_it_web_data"); out != "" {
			t.Fatal("delete data left the volume")
		}
		if out, _ := docker(t, "image", "inspect", helper); out == "" {
			t.Fatal("shared image removed")
		}
	})

	t.Run("restart keeps folders, apps and preferences", func(t *testing.T) {
		s.t = t
		s.post("/api/v1/settings", map[string]any{"key": "pref.theme", "value": "dark", "version": 0}, nil)
		s.stop()
		s = start(t, home)
		var settings []map[string]any
		s.get("/api/v1/settings", &settings)
		found := false
		for _, x := range settings {
			if x["key"] == "pref.theme" && x["value"] == "dark" {
				found = true
			}
		}
		if !found {
			t.Fatal("preference lost on restart")
		}
		var apps []map[string]any
		s.get("/api/v1/apps", &apps)
		if len(apps) == 0 {
			t.Fatal("apps lost on restart")
		}
		// Second launch creates no duplicate supervisor.
		c := exec.Command(s.bin, "supervise")
		c.Env = append(os.Environ(), "AILAB_HOME="+home)
		if out, err := c.CombinedOutput(); err == nil || !strings.Contains(string(out), "already running") {
			t.Fatalf("second supervisor: %v %s", err, out)
		}
	})
}

func cleanupDocker(t *testing.T) {
	for _, p := range []string{"ailab-it-web", "ailab-it-priv-private"} {
		ids, _ := docker(t, "ps", "-aq", "--filter", "label=com.docker.compose.project="+p)
		for _, id := range strings.Fields(ids) {
			docker(t, "rm", "-f", id)
		}
	}
	vols, _ := docker(t, "volume", "ls", "-q", "--filter", "label=ailab.managed=true")
	for _, v := range strings.Fields(vols) {
		docker(t, "volume", "rm", "-f", v)
	}
	nets, _ := docker(t, "network", "ls", "-q", "--filter", "label=ailab.managed=true")
	for _, n := range strings.Fields(nets) {
		docker(t, "network", "rm", n)
	}
}
