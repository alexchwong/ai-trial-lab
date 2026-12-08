//go:build integration

// Package integration exercises ATL's network sandbox and hardened runtime
// against a real Docker Engine. It needs no registry and no model: every
// container runs the locally imported helper image.
package integration

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/testutil"
)

const image = "atl/helper:itest"

var disposablePreflight = sync.OnceValue(func() error {
	if os.Getenv("ATL_TEST_RESUME") == "1" {
		return testutil.CheckDisposableEngine("resume")
	}
	return testutil.CheckDisposableEngine("begin")
})

func requireDisposableEngine(t *testing.T) {
	t.Helper()
	if err := disposablePreflight(); err != nil {
		t.Fatal(err)
	}
	if err := testutil.CheckDisposableEngine("resume"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := testutil.CheckDisposableEngine("checkpoint"); err != nil {
			t.Error(err)
		}
	})
}

func setup(t *testing.T) (context.Context, engine.Engine, *sandbox.Sandbox) {
	t.Helper()
	requireDisposableEngine(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	e := engine.Engine{R: engine.CLI{}}
	if p := e.Probe(ctx); !p.Reachable {
		t.Fatalf("docker engine not reachable: %v", p.Problems)
	}
	if _, _, err := e.R.Run(ctx, fixtureImageArchive(t), "import", "--change", `ENTRYPOINT ["/atl-helper"]`, "--change", "USER 65534:65534", "-", image); err != nil {
		t.Fatal(err)
	}
	return ctx, e, &sandbox.Sandbox{E: e, HelperImage: image}
}

func fixtureImageArchive(t *testing.T) []byte {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "atl-helper")
	cmd := exec.Command("go", "build", "-o", bin, "../cmd/ailab-helper")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build helper: %v %s", err, out)
	}
	b, _ := os.ReadFile(bin)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	tw.WriteHeader(&tar.Header{Name: "tmp/", Typeflag: tar.TypeDir, Mode: 0o1777})
	tw.WriteHeader(&tar.Header{Name: "atl-helper", Mode: 0o755, Size: int64(len(b)), Typeflag: tar.TypeReg})
	tw.Write(b)
	tw.Close()
	return buf.Bytes()
}

func cleanupApp(e engine.Engine, app string) {
	ctx := context.Background()
	ids, _ := e.ListContainers(ctx, map[string]string{engine.LabelApp: app})
	for _, id := range ids {
		e.R.Run(ctx, nil, "rm", "--force", id)
	}
	e.RemoveNetwork(ctx, sandbox.AppNetwork(app))
	e.RemoveVolume(ctx, "atl_"+app+"_data")
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func TestHardenedRuntimeEgressAndPublication(t *testing.T) {
	ctx, e, sb := setup(t)
	app := "itapp" + strconv.FormatInt(time.Now().UnixNano()%100000, 10)
	t.Cleanup(func() { cleanupApp(e, app) })
	if err := sb.EnsureAppNetwork(ctx, app); err != nil {
		t.Fatal(err)
	}
	in := t.TempDir()
	os.WriteFile(filepath.Join(in, "input.txt"), []byte("fixture"), 0o644)
	if err := e.EnsureVolume(ctx, "atl_"+app+"_data", map[string]string{engine.LabelManaged: "true", engine.LabelApp: app}); err != nil {
		t.Fatal(err)
	}
	spec := &engine.Spec{Name: sandbox.ContainerName(app, "app"), Image: image, Argv: []string{"fake-app", "--listen", ":8080"},
		Network: sandbox.AppNetwork(app), Aliases: []string{"app"}, Binds: []engine.Bind{{Source: in, Target: "/in", ReadOnly: true}},
		Volumes: []engine.VolumeMount{{Name: "atl_" + app + "_data", Target: "/data"}}, MemoryBytes: 64 << 20, CPUMillis: 500,
		Env:    map[string]string{"SECRET_VALUE": "do-not-leak"},
		Labels: map[string]string{engine.LabelManaged: "true", engine.LabelApp: app, engine.LabelRole: "app"}}
	id, err := e.Create(ctx, spec, filepath.Join(t.TempDir(), "env"))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	imgID, _, _ := e.ImageInfo(ctx, image)
	cs, err := e.Inspect(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	x := engine.Expect{ImageID: imgID, Binds: spec.Binds, Volumes: spec.Volumes, Devices: []string{}, Networks: []string{spec.Network}, Ports: []string{}}
	if bad := engine.Verify(cs[0], x); len(bad) != 0 {
		t.Fatalf("observed boundary differs: %v", bad)
	}
	// The env value never appears in the engine's argv-visible configuration.
	out, _, _ := e.R.Run(ctx, nil, "container", "inspect", "--format", "{{json .Args}}", id)
	if strings.Contains(string(out), "do-not-leak") {
		t.Fatal("environment value visible in args")
	}

	// Typed call from inside the app network (functional check path).
	var res sandbox.HTTPResult
	deadline := time.Now().Add(30 * time.Second)
	for {
		res, err = sb.HTTPCall(ctx, app, "GET", "http://app:8080/hello", "", "", 10*time.Second)
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Second)
	}
	if err != nil || res.Status != 200 || !strings.Contains(res.Body, "Hostname") {
		t.Fatalf("http-call: %v %+v", err, res)
	}

	// Internal network: a controlled target reachable from the edge network
	// (positive control) is unreachable from the app network.
	if iso := sb.IsolationProbe(ctx, app); iso.Outcome != "pass" {
		t.Fatalf("isolation probe: %+v", iso)
	}

	// Egress proxy: allowlisted destination passes policy, others are refused.
	if err := sb.EnsureEgress(ctx, app, "op_it", []sandbox.Allow{{Dest: "example.com:443"}, {Dest: "app:8080"}}); err != nil {
		t.Fatal(err)
	}
	// The verifier reads the allowlist from the running proxy's arguments.
	px, _ := e.ListContainers(ctx, map[string]string{engine.LabelApp: app, engine.LabelRole: "egress"})
	pcs, err := e.Inspect(ctx, px...)
	if err != nil || len(pcs) != 1 || !strings.Contains(strings.Join(pcs[0].Args, " "), "--allow example.com:443") {
		t.Fatalf("proxy args not observable: %v %+v", err, pcs)
	}
	var o string
	for i := 0; i < 20; i++ {
		o, _, _ = sb.Probe(ctx, app, []string{"proxy-probe", "--target", "evil.example.org:443"})
		if strings.TrimSpace(o) != "" && !strings.Contains(o, "refused") {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if strings.TrimSpace(o) != "403" {
		t.Fatalf("non-allowlisted CONNECT: %q", o)
	}
	if o, _, _ := sb.Probe(ctx, app, []string{"proxy-probe", "--target", "example.com:443"}); strings.TrimSpace(o) == "403" {
		t.Fatalf("allowlisted CONNECT refused by policy: %q", o)
	}
	if o, _, _ := sb.Probe(ctx, app, []string{"proxy-probe", "--target", "host.docker.internal:443"}); strings.TrimSpace(o) != "403" {
		t.Fatalf("host destination not refused: %q", o)
	}

	// Docker DNS resolves the allowlisted name to the running fixture.
	// The public rule must still reject its private address after resolution.
	if out, code, err := sb.Probe(ctx, app, []string{"proxy-probe", "--target", "app:8080"}); err != nil || code != 0 || strings.TrimSpace(out) != "403" {
		t.Fatalf("allowlisted private DNS answer was not denied: exit=%d output=%q error=%v", code, out, err)
	}

	// Loopback publication only.
	hp := freePort(t)
	if err := sb.EnsurePublish(ctx, app, "op_it", "web", "app", 8080, hp); err != nil {
		t.Fatal(err)
	}
	var resp *http.Response
	for i := 0; i < 30; i++ {
		resp, err = http.Get("http://127.0.0.1:" + strconv.Itoa(hp) + "/")
		if err == nil {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "Hostname") {
		t.Fatalf("published endpoint: %s", body)
	}
	pubs, _ := e.ListContainers(ctx, map[string]string{engine.LabelApp: app, engine.LabelRole: "publish"})
	pc, _ := e.Inspect(ctx, pubs...)
	for _, p := range pc[0].Ports {
		if !strings.HasPrefix(p, "127.0.0.1:") {
			t.Fatalf("published beyond loopback: %s", p)
		}
	}

	// Stop removes egress and publication; the app no longer answers.
	if err := sb.RemoveAuxiliary(ctx, app); err != nil {
		t.Fatal(err)
	}
	if _, err := http.Get("http://127.0.0.1:" + strconv.Itoa(hp) + "/"); err == nil {
		t.Fatal("publication survived removal")
	}
}

func TestVerifyDetectsRealTampering(t *testing.T) {
	ctx, e, sb := setup(t)
	app := "ittamper" + strconv.FormatInt(time.Now().UnixNano()%100000, 10)
	t.Cleanup(func() { cleanupApp(e, app) })
	sb.EnsureAppNetwork(ctx, app)
	host := t.TempDir()
	// A container created outside ATL's typed spec: writable root and an extra bind.
	out, _, err := e.R.Run(ctx, nil, "create", "--name", "atl_"+app+"_app", "--network", sandbox.AppNetwork(app), "--label", engine.LabelApp+"="+app,
		"--mount", "type=bind,source="+host+",target=/host", "--cap-add", "NET_ADMIN", image, "fake-app")
	if err != nil {
		t.Fatal(err)
	}
	id := strings.TrimSpace(string(out))
	cs, err := e.Inspect(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	bad := strings.Join(engine.Verify(cs[0], engine.Expect{Devices: []string{}, Ports: []string{}}), "; ")
	for _, want := range []string{"capabilities added", "capabilities not dropped", "privilege escalation not disabled", "root filesystem is writable", "unapproved mount at /host"} {
		if !strings.Contains(bad, want) {
			t.Errorf("missing %q in %s", want, bad)
		}
	}
}
