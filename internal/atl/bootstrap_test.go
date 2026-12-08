package atl

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/testutil"
)

const bootDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"

// plannedLab returns a signed-in client whose bootstrap holds an approvable
// plan, and the fake engine behind it.
func plannedLab(t *testing.T, opt Options) (*client, *testutil.FakeEngine) {
	t.Helper()
	fe := testutil.NewFakeEngine()
	lock, err := installer.LoadLock()
	if err != nil {
		t.Fatal(err)
	}
	fe.Exec = func(_ *testutil.FakeContainer, argv []string, _ []byte) (string, int) {
		if strings.Contains(strings.Join(argv, " "), "--version") {
			return *lock.Image.Version, 0
		}
		return "{}", 0
	}
	opt.Engine = fe
	c := newClientWith(t, opt)
	c.l.mu.Lock()
	c.l.boot = bootState{State: "planned", Plan: &BootPlan{Repository: "ghcr.io/openclaw/openclaw", Tag: "latest", Digest: bootDigest,
		DigestSource: "resolved_at_bootstrap", Platform: "linux/amd64"}}
	c.l.mu.Unlock()
	return c, fe
}

type bootView struct {
	Bootstrap bootState   `json:"bootstrap"`
	Record    *BootRecord `json:"record"`
}

func (c *client) bootStatus() bootView {
	c.t.Helper()
	var v bootView
	if code := c.do("GET", "/api/v1/bootstrap", nil, nil, &v); code != 200 {
		c.t.Fatalf("GET /bootstrap: %d", code)
	}
	return v
}

func (c *client) waitBoot(pred func(bootView) bool) bootView {
	c.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if v := c.bootStatus(); pred(v) {
			return v
		}
		time.Sleep(10 * time.Millisecond)
	}
	c.t.Fatalf("bootstrap did not reach the expected state: %+v", c.bootStatus())
	return bootView{}
}

// usable is a completed setup: ready, or degraded for a legacy plan
// without ATL's search service (still usable with known official URLs).
func usable(state string) bool { return state == "ready" || state == "degraded" }

func approveBody(d string) map[string]any {
	return map[string]any{"digest": d, "acknowledge_unqualified": true}
}

// A01/A02 (spec P1): approval returns the admitted state, never the
// pre-admission plan; one worker runs; repeat approval and a new plan are
// refused while it runs; the poll shows real stage changes to success.
func TestBootstrapApprovalReturnsAdmittedStateAndRunsOnce(t *testing.T) {
	c, fe := plannedLab(t, Options{})
	release := make(chan struct{})
	var entered sync.Once
	pulling := make(chan struct{})
	fe.Before = func(args []string) {
		if args[0] == "pull" {
			entered.Do(func() { close(pulling) })
			<-release
		}
	}
	var v bootView
	if code := c.do("POST", "/api/v1/bootstrap/approve", approveBody(bootDigest), nil, &v); code != 200 {
		t.Fatalf("approve: %d %+v", code, v)
	}
	if v.Bootstrap.State != "running" || v.Bootstrap.StartedAt == "" || v.Bootstrap.Stage == "" {
		t.Fatalf("approval must report the admitted running state, got %+v", v.Bootstrap)
	}
	<-pulling
	if got := c.waitBoot(func(v bootView) bool { return v.Bootstrap.Stage == "downloading the approved OpenClaw image" }); got.Bootstrap.State != "running" {
		t.Fatalf("stage while pulling: %+v", got.Bootstrap)
	}
	var e apiError
	if code := c.do("POST", "/api/v1/bootstrap/approve", approveBody(bootDigest), nil, &e); code != 409 || e.Code != "bootstrap_running" {
		t.Fatalf("repeat approval while running: %d %+v", code, e)
	}
	if code := c.do("POST", "/api/v1/bootstrap/plan", nil, nil, &e); code != 409 || e.Code != "bootstrap_running" {
		t.Fatalf("new plan while running: %d %+v", code, e)
	}
	close(release)
	done := c.waitBoot(func(v bootView) bool { return v.Bootstrap.State != "running" })
	if !usable(done.Bootstrap.State) || done.Record == nil || done.Record.Digest != bootDigest || done.Bootstrap.FinishedAt == "" {
		t.Fatalf("expected ready with record, got %+v", done)
	}
	if n := fe.CallsWith("pull"); n != 1 {
		t.Fatalf("pulls = %d, want exactly 1", n)
	}
	var stages []string
	for _, s := range done.Bootstrap.Steps {
		stages = append(stages, s[strings.Index(s, " ")+1:])
	}
	want := []string{"checking for the approved image", "downloading the approved OpenClaw image", "starting the installation assistant",
		"checking the installation assistant's version", "saving the setup result"}
	for _, w := range want {
		found := false
		for _, s := range stages {
			if strings.HasPrefix(s, w) {
				found = true
			}
		}
		if !found {
			t.Fatalf("stage %q not recorded in %v", w, stages)
		}
	}
}

// A02: rapid completion still never returns the planned snapshot.
func TestBootstrapApprovalRapidCompletion(t *testing.T) {
	c, _ := plannedLab(t, Options{})
	var v bootView
	if code := c.do("POST", "/api/v1/bootstrap/approve", approveBody(bootDigest), nil, &v); code != 200 {
		t.Fatalf("approve: %d", code)
	}
	if v.Bootstrap.State != "running" && !usable(v.Bootstrap.State) {
		t.Fatalf("approval returned %q, want running or ready", v.Bootstrap.State)
	}
	c.waitBoot(func(v bootView) bool { return usable(v.Bootstrap.State) })
}

// A02: a failure keeps its reason and plan; retry is only a fresh explicit
// approval of the same digest; a wrong digest is refused.
func TestBootstrapFailureKeepsReasonAndNeedsFreshApproval(t *testing.T) {
	c, fe := plannedLab(t, Options{})
	fe.FailPull = true
	var v bootView
	c.do("POST", "/api/v1/bootstrap/approve", approveBody(bootDigest), nil, &v)
	f := c.waitBoot(func(v bootView) bool { return v.Bootstrap.State == "failed" })
	if !strings.Contains(f.Bootstrap.Error, "pull failed") || f.Bootstrap.Plan == nil || f.Bootstrap.FinishedAt == "" {
		t.Fatalf("failure: %+v", f.Bootstrap)
	}
	var e apiError
	if code := c.do("POST", "/api/v1/bootstrap/approve", approveBody("sha256:"+strings.Repeat("9", 64)), nil, &e); code != 409 || e.Code != "digest_mismatch" {
		t.Fatalf("wrong digest: %d %+v", code, e)
	}
	if code := c.do("POST", "/api/v1/bootstrap/approve", map[string]any{"digest": bootDigest}, nil, &e); code != 409 || e.Code != "unqualified_lock" {
		t.Fatalf("missing acknowledgement: %d %+v", code, e)
	}
	if n := fe.CallsWith("pull"); n != 1 {
		t.Fatalf("failure was retried automatically: %d pulls", n)
	}
	fe.FailPull = false
	c.do("POST", "/api/v1/bootstrap/approve", approveBody(bootDigest), nil, &v)
	c.waitBoot(func(v bootView) bool { return usable(v.Bootstrap.State) })
}

// blockingTransport holds registry requests until released, then fails
// them (the lock's pinned digest makes a failed resolution non-fatal).
type blockingTransport struct {
	hit     chan struct{}
	once    sync.Once
	release chan struct{}
}

func (b *blockingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	b.once.Do(func() { close(b.hit) })
	<-b.release
	return nil, errors.New("registry unavailable (test)")
}

// A02: a plan resolved while an approval was admitted never replaces the
// admitted worker's plan or state.
func TestBootstrapConcurrentPlanCannotReplaceAdmittedWorker(t *testing.T) {
	bt := &blockingTransport{hit: make(chan struct{}), release: make(chan struct{})}
	c, fe := plannedLab(t, Options{HTTP: &http.Client{Transport: bt}})
	other := "sha256:" + strings.Repeat("3", 64)
	c.l.OC.Lock.Image.Digests["linux/amd64"] = &other
	pullRelease := make(chan struct{})
	fe.Before = func(args []string) {
		if args[0] == "pull" {
			<-pullRelease
		}
	}
	type res struct {
		code int
		e    apiError
	}
	planDone := make(chan res, 1)
	go func() {
		var e apiError
		code := c.do("POST", "/api/v1/bootstrap/plan", nil, nil, &e)
		planDone <- res{code, e}
	}()
	<-bt.hit // the plan is resolving outside the state lock
	var v bootView
	if code := c.do("POST", "/api/v1/bootstrap/approve", approveBody(bootDigest), nil, &v); code != 200 || v.Bootstrap.State != "running" {
		t.Fatalf("approve during plan resolution: %d %+v", code, v.Bootstrap)
	}
	close(bt.release)
	r := <-planDone
	if r.code != 409 {
		t.Fatalf("plan committed over an admitted worker: %d %+v", r.code, r.e)
	}
	cur := c.bootStatus()
	if cur.Bootstrap.State != "running" || cur.Bootstrap.Plan == nil || cur.Bootstrap.Plan.Digest != bootDigest {
		t.Fatalf("admitted state replaced: %+v", cur.Bootstrap)
	}
	close(pullRelease)
	c.waitBoot(func(v bootView) bool { return usable(v.Bootstrap.State) })
	// After completion a plan may be prepared again only if no approval
	// intervened; the admitted outcome stays reported as ready by its record.
	if n := fe.CallsWith("pull"); n != 1 {
		t.Fatalf("pulls = %d", n)
	}
}

func TestBootstrapVersionFailureDoesNotReportReady(t *testing.T) {
	c, fe := plannedLab(t, Options{})
	fe.Exec = func(_ *testutil.FakeContainer, argv []string, _ []byte) (string, int) {
		if strings.Contains(strings.Join(argv, " "), "--version") {
			return "", 1
		}
		return "{}", 0
	}
	c.do("POST", "/api/v1/bootstrap/approve", approveBody(bootDigest), nil, nil)
	got := c.waitBoot(func(v bootView) bool { return v.Bootstrap.State == "failed" })
	if got.Record != nil || !strings.Contains(got.Bootstrap.Error, "expected OpenClaw version") {
		t.Fatalf("unexpected bootstrap result: %+v", got)
	}
}

func TestBootstrapConfiguresOfflineBeforeStartingGateway(t *testing.T) {
	for _, writable := range []bool{true, false} {
		t.Run(fmt.Sprint("writable=", writable), func(t *testing.T) {
			c, fe := plannedLab(t, Options{})
			inst := installer.InstanceFor(installer.Installer)
			var commands []string
			fe.Attached = func(init *testutil.FakeContainer) (string, int) {
				if init.Networks[0] != "none" || !init.ReadOnly || len(init.Mounts) != 1 ||
					init.Mounts[0]["Name"] != inst.Volume {
					t.Error("setup must run offline with only the installer state volume writable")
				}
				for _, item := range init.Env {
					if strings.HasPrefix(item, "OPENCLAW_GATEWAY_TOKEN=") || strings.HasPrefix(item, "OPENROUTER_API_KEY=") {
						t.Error("setup received credentials")
					}
				}
				commands = append(commands, strings.Join(init.Cmd, " "))
				if !writable {
					return "EACCES: sample-private-path", 1
				}
				return "{}", 0
			}
			fe.Tamper = func(container *testutil.FakeContainer) {
				if container.Name == inst.Container && (len(commands) != 2 ||
					!strings.Contains(commands[0], "config set --batch-json") ||
					!strings.Contains(commands[1], "config validate --json")) {
					t.Error("gateway created before initial config was written and validated")
				}
			}
			fe.Exec = func(_ *testutil.FakeContainer, argv []string, _ []byte) (string, int) {
				if slices.Contains(argv, "--version") {
					return *c.l.OC.Lock.Image.Version, 0
				}
				return "{}", 0
			}
			if code := c.do("POST", "/api/v1/bootstrap/approve", approveBody(bootDigest), nil, nil); code != 200 {
				t.Fatalf("approve: %d", code)
			}
			got := c.waitBoot(func(v bootView) bool { return v.Bootstrap.State != "running" })
			if writable {
				if !usable(got.Bootstrap.State) || got.Record == nil {
					t.Fatalf("setup did not become ready: %+v", got)
				}
			} else if got.Record != nil || !strings.Contains(got.Bootstrap.Error, "The state volume was preserved") ||
				strings.Contains(got.Bootstrap.Error, "sample-private-path") || fe.CallsWith("start") != 1 {
				t.Fatalf("failed setup started the gateway or leaked details: %+v", got)
			}
		})
	}
}

func TestBootstrapRecordedAssistantCanBeStopped(t *testing.T) {
	c, _ := plannedLab(t, Options{})
	c.do("POST", "/api/v1/bootstrap/approve", approveBody(bootDigest), nil, nil)
	c.waitBoot(func(v bootView) bool { return usable(v.Bootstrap.State) })
	inst := installer.InstanceFor(installer.Installer)
	current, err := c.l.Eng.ContainerState(context.Background(), inst.Container)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.l.Eng.StopAndObserve(context.Background(), current.ID); err != nil {
		t.Fatal(err)
	}
	if got := c.bootStatus(); got.Record == nil || got.Bootstrap.State != "stopped" {
		t.Fatalf("stopped gateway reported as ready: %+v", got)
	}
}

func TestBootstrapRefusesUnownedVolume(t *testing.T) {
	c, fe := plannedLab(t, Options{})
	inst := installer.InstanceFor(installer.Installer)
	fe.Volumes[inst.Volume] = map[string]string{"owner": "someone-else"}
	fe.VolumeAt[inst.Volume] = "2026-12-06T00:00:00Z"
	c.do("POST", "/api/v1/bootstrap/approve", approveBody(bootDigest), nil, nil)
	got := c.waitBoot(func(v bootView) bool { return v.Bootstrap.State == "failed" })
	if got.Record != nil || !strings.Contains(got.Bootstrap.Error, "ownership could not be verified") ||
		fe.CallsWith("rm") != 0 {
		t.Fatalf("unowned state was not refused safely: %+v", got)
	}
}
