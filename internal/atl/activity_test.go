package atl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/routes"
	"github.com/alexchwong/ai-trial-lab/internal/store"
	"github.com/alexchwong/ai-trial-lab/internal/testutil"
)

type activityResp struct {
	Items           []Activity `json:"items"`
	ResearchPending int        `json:"research_pending"`
}

func (c *client) activity() activityResp {
	c.t.Helper()
	var v activityResp
	if code := c.do("GET", "/api/v1/activity", nil, nil, &v); code != 200 {
		c.t.Fatalf("GET /activity: %d", code)
	}
	return v
}

func (c *client) findActivity(kind string) *Activity {
	for _, a := range c.activity().Items {
		if a.Kind == kind {
			a := a
			return &a
		}
	}
	return nil
}

func (c *client) waitActivity(kind string, pred func(*Activity) bool) *Activity {
	c.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if a := c.findActivity(kind); a != nil && pred(a) {
			return a
		}
		time.Sleep(10 * time.Millisecond)
	}
	c.t.Fatalf("activity %s did not reach the expected state: %+v", kind, c.findActivity(kind))
	return nil
}

// second signs in another owner session on the same supervisor.
func (c *client) second() *client {
	c.t.Helper()
	d := &client{t: c.t, srv: c.srv, l: c.l}
	req, _ := http.NewRequest("GET", c.srv.URL+"/bootstrap?t="+c.l.MintBootstrap(), nil)
	req.Host = fmt.Sprintf("%s:%d", MgmtHost, c.l.Port)
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	for _, ck := range resp.Cookies() {
		if ck.Name == sessionCookie {
			d.cookie = ck
		}
	}
	var s map[string]any
	d.do("GET", "/api/v1/session", nil, nil, &s)
	d.csrf = s["csrf"].(string)
	return d
}

// A06 (display pull) through the real handler: named stages while the pull
// is held, conflicting plan/approve refused with the existing activity's
// identity, success only after read-back, and nothing visible to another
// session.
func TestDisplayPullProgressConflictAndReadBack(t *testing.T) {
	fe := testutil.NewFakeEngine()
	c := newClientWith(t, Options{Engine: fe})
	ref, digest, _ := strings.Cut(testBrowserRef(t, c.l), "@")
	plan, _ := json.Marshal(DisplayPlan{Reference: ref, Digest: digest, LockSHA256: browserLockHash()})
	c.l.S.SetSetting("display.plan", string(plan), -1)
	release := make(chan struct{})
	var rel sync.Once
	t.Cleanup(func() { rel.Do(func() { close(release) }) })
	fe.Before = func(args []string) {
		if args[0] == "pull" {
			<-release
		}
	}
	done := make(chan int, 1)
	var st map[string]any
	go func() {
		done <- c.do("POST", "/api/v1/display/approve", map[string]any{"digest": digest, "acknowledge_unqualified": true}, nil, &st)
	}()
	a := c.waitActivity("display_download", func(a *Activity) bool { return a.Stage == "downloading the approved display browser image" })
	if a.State != "running" || a.FinishedAt != nil || a.Page != "settings" {
		t.Fatalf("running summary: %+v", a)
	}
	var e apiError
	if code := c.do("POST", "/api/v1/display/approve", map[string]any{"digest": digest, "acknowledge_unqualified": true}, nil, &e); code != 409 || e.Code != "activity_conflict" || e.ActivityID != a.ID {
		t.Fatalf("competing approve: %d %+v", code, e)
	}
	if code := c.do("POST", "/api/v1/display/plan", nil, nil, &e); code != 409 || e.Code != "activity_conflict" {
		t.Fatalf("competing plan: %d %+v", code, e)
	}
	other := c.second()
	var oe apiError
	if code := other.do("POST", "/api/v1/display/approve", map[string]any{"digest": digest, "acknowledge_unqualified": true}, nil, &oe); code != 409 || oe.ActivityID != "" {
		t.Fatalf("other session must be refused without the activity identity: %d %+v", code, e)
	}
	if b := other.findActivity("display_download"); b != nil {
		t.Fatalf("another session sees a session-scoped summary: %+v", b)
	}
	rel.Do(func() { close(release) })
	if code := <-done; code != 200 {
		t.Fatalf("approve: %d", code)
	}
	if st["installed"] != true {
		t.Fatalf("read-back after approval must report installed: %v", st)
	}
	f := c.waitActivity("display_download", func(a *Activity) bool { return a.FinishedAt != nil })
	if f.State != "succeeded" {
		t.Fatalf("settled: %+v", f)
	}
	if n := fe.CallsWith("pull"); n != 1 {
		t.Fatalf("pulls = %d, want 1", n)
	}
}

// A06: a failed pull settles as failed with a redacted reason and releases
// the conflict lock so a fresh explicit approval can be tried.
func TestDisplayPullFailureSettles(t *testing.T) {
	fe := testutil.NewFakeEngine()
	c := newClientWith(t, Options{Engine: fe})
	ref, digest, _ := strings.Cut(testBrowserRef(t, c.l), "@")
	plan, _ := json.Marshal(DisplayPlan{Reference: ref, Digest: digest, LockSHA256: browserLockHash()})
	c.l.S.SetSetting("display.plan", string(plan), -1)
	fe.FailPull = true
	var e apiError
	if code := c.do("POST", "/api/v1/display/approve", map[string]any{"digest": digest, "acknowledge_unqualified": true}, nil, &e); code == 200 {
		t.Fatal("failed pull reported success")
	}
	a := c.findActivity("display_download")
	if a == nil || a.State != "failed" || !strings.Contains(a.Reason, "pull failed") {
		t.Fatalf("failed summary: %+v", a)
	}
	var st map[string]any
	c.do("GET", "/api/v1/display", nil, nil, &st)
	if s := st["status"].(map[string]any); s["installed"] == true {
		t.Fatal("installed after a failed pull")
	}
	fe.FailPull = false
	if code := c.do("POST", "/api/v1/display/approve", map[string]any{"digest": digest, "acknowledge_unqualified": true}, nil, &e); code != 200 {
		t.Fatalf("lock not released after failure: %d %+v", code, e)
	}
}

// A04/A05: every active durable operation is listed (with owner-waiting and
// interrupted states), conflicting app actions are not offered while one is
// active, and Stop stays available.
func TestActivityListsActiveOperationsAndAppActionsIntersect(t *testing.T) {
	c := newClient(t)
	now := store.Now()
	for i, st := range []struct{ state, step string }{{"applying", "pull"}, {"researching", "awaiting_owner"}, {"interrupted", ""}} {
		app := fmt.Sprintf("app_t%d", i)
		if _, _, err := c.l.S.DB.Exec(`INSERT INTO app(id,name,target_json,management_kind,state,created_at,updated_at) VALUES(?,?,'{}','managed','ready',?,?)`, app, "Test "+app, now, now); err != nil {
			t.Fatal(err)
		}
		if _, _, err := c.l.S.DB.Exec(`INSERT INTO operation(id,app_id,action,state,request_sha256,request_json,current_step,created_at,updated_at) VALUES(?,?,?,?,'x','{}',?,?,?)`,
			"op_t"+fmt.Sprint(i), app, "repair", st.state, st.step, now, now); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]string{"op_t0": "running", "op_t1": "waiting", "op_t2": "interrupted"}
	got := map[string]string{}
	for _, a := range c.activity().Items {
		if a.Kind == "operation" {
			got[a.OperationID] = a.State
			if a.Page != "apps" || a.SubjectID == nil {
				t.Fatalf("operation summary: %+v", a)
			}
		}
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("operation %s presented as %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
	var apps []map[string]any
	c.do("GET", "/api/v1/apps", nil, nil, &apps)
	for _, a := range apps {
		acts := fmt.Sprint(a["actions"])
		if a["active_operation"] == nil {
			t.Fatalf("active operation not reported for %v", a["id"])
		}
		if strings.Contains(acts, "repair") || strings.Contains(acts, "uninstall") || strings.Contains(acts, "configure") || !strings.Contains(acts, "stop") {
			t.Fatalf("conflicting actions offered while active: %v", acts)
		}
	}
}

// Transient summaries: bounded admission, per-session retention, session
// end revoking visibility while the conflict lock is held until the worker
// settles, and nonzero completion presented as failed.
func TestTransientActivityBoundsAndSessionEnd(t *testing.T) {
	s := &activityStore{active: map[string]*tracked{}, keys: map[string]*tracked{}}
	var ts []*tracked
	for i := 0; i < maxActiveTransient; i++ {
		tr, err := s.admit("s1", actSpec{Kind: "k", Label: "x"})
		if err != nil {
			t.Fatal(err)
		}
		ts = append(ts, tr)
	}
	if _, err := s.admit("s1", actSpec{Kind: "k"}); err == nil {
		t.Fatal("admission is not bounded")
	}
	for _, tr := range ts {
		tr.settle(nil, false)
	}
	if n := len(s.view("s1")); n != maxDoneTransient {
		t.Fatalf("retained %d completed summaries, want %d", n, maxDoneTransient)
	}
	held, _ := s.admit("s2", actSpec{Kind: "k", Key: "subject"})
	s.endSession("s2")
	if len(s.view("s2")) != 0 {
		t.Fatal("ended session still sees its summaries")
	}
	if _, err := s.admit("s3", actSpec{Kind: "k", Key: "subject"}); err == nil {
		t.Fatal("conflict lock released before the worker settled")
	}
	held.settle(errors.New("boom"), false)
	if _, err := s.admit("s3", actSpec{Kind: "k", Key: "subject"}); err != nil {
		t.Fatalf("lock not released after settlement: %v", err)
	}
	if len(s.view("s2")) != 0 {
		t.Fatal("a settled summary of an ended session became visible")
	}
}

// A request that ends before the outcome is observed is unknown, not
// success or failure; a panic settles the summary before propagating.
func TestTrackSettlesOnDisconnectAndPanic(t *testing.T) {
	c := newClient(t)
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("POST", "/x", nil).WithContext(ctx)
	req.AddCookie(c.cookie)
	_, _ = c.l.track(req, actSpec{Kind: "k1", Label: "x"}, func(ctx context.Context) (any, error) {
		cancel()
		return nil, ctx.Err()
	})
	func() {
		defer func() { _ = recover() }()
		_, _ = c.l.track(req.WithContext(context.Background()), actSpec{Kind: "k2", Label: "y", Key: "p"}, func(context.Context) (any, error) { panic("x") })
	}()
	_, _ = c.l.track(req.WithContext(context.Background()), actSpec{Kind: "k3", Label: "z"}, func(ctx context.Context) (any, error) {
		settleAs(ctx, "failed", "exited with status 3")
		return map[string]any{"exit": 3}, nil
	})
	states := map[string]string{}
	for _, a := range c.activity().Items {
		states[a.Kind] = a.State
	}
	if states["k1"] != "unknown" || states["k2"] != "failed" || states["k3"] != "failed" {
		t.Fatalf("settled states: %v", states)
	}
	if _, err := c.l.acts().admit("s", actSpec{Key: "p"}); err != nil {
		t.Fatal("panic left the conflict lock held")
	}
}

// signInFixture prepares a bootstrapped lab with a ChatGPT route and a fake
// login command whose output is fed by the test.
type signInFixture struct {
	c       *client
	fe      *testutil.FakeEngine
	route   routes.Route
	stdout  *io.PipeWriter
	stderr  *io.PipeWriter
	exit    chan int
	started chan struct{}
	runs    int
}

func newSignInFixture(t *testing.T) *signInFixture {
	f := &signInFixture{fe: testutil.NewFakeEngine(), exit: make(chan int, 1), started: make(chan struct{})}
	f.fe.Exec = func(_ *testutil.FakeContainer, argv []string, _ []byte) (string, int) { return "{}", 0 }
	var once sync.Once
	f.fe.OutputFn = func(args []string) (io.ReadCloser, io.ReadCloser, func() error, error) {
		f.runs++
		or, ow := io.Pipe()
		er, ew := io.Pipe()
		f.stdout, f.stderr = ow, ew
		once.Do(func() { close(f.started) })
		return or, er, func() error {
			code := <-f.exit
			if code != 0 {
				return testutil.ExitError{Code: code}
			}
			return nil
		}, nil
	}
	f.c = newClientWith(t, Options{Engine: f.fe})
	t.Cleanup(func() {
		if f.stdout != nil {
			f.stdout.Close()
			f.stderr.Close()
		}
		select {
		case f.exit <- 0:
		default:
		}
	})
	img := "ghcr.io/openclaw/openclaw@" + bootDigest
	f.fe.Images[img] = "sha256:oc"
	f.c.l.OC.Image = img
	r, err := f.c.l.Routes.Create(routes.ChatGPT, "ChatGPT", "gpt-x", "")
	if err != nil {
		t.Fatal(err)
	}
	f.route = r
	return f
}

// A07: the owner instruction is visible before the command exits, only to
// the initiating session; secrets and non-provider links are redacted; the
// general summary carries no instructions; one command runs; the real exit
// result decides the outcome.
func TestSignInInstructionsBeforeExit(t *testing.T) {
	f := newSignInFixture(t)
	c := f.c
	done := make(chan int, 1)
	go func() { done <- c.do("POST", "/api/v1/routes/"+f.route.ID+"/sign-in", nil, nil, nil) }()
	<-f.started
	go func() {
		fmt.Fprintln(f.stdout, "Starting login\x1b[0m")
		fmt.Fprintln(f.stderr, "Open https://auth.openai.com/codex/device in your browser and enter code ABCD-1234")
		fmt.Fprintln(f.stdout, "debug token=sk-proj-abcdefghijklmnopqrstuvwxyz")
		fmt.Fprintln(f.stdout, "or visit https://evil.example/login?code=zzz")
	}()
	var st struct {
		State        string       `json:"state"`
		Instructions []SignInLine `json:"instructions"`
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		c.do("GET", "/api/v1/routes/"+f.route.ID+"/sign-in/status", nil, nil, &st)
		if len(st.Instructions) >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st.State != "waiting" || len(st.Instructions) < 3 {
		t.Fatalf("instructions not shown while the command runs: %+v", st)
	}
	all, _ := json.Marshal(st)
	links := 0
	for _, in := range st.Instructions {
		if in.URL == "https://auth.openai.com/codex/device" {
			links++
		}
	}
	if !strings.Contains(string(all), "ABCD-1234") || links != 1 {
		t.Fatalf("device instruction missing or link not offered: %s", all)
	}
	if strings.Contains(string(all), "sk-proj-") || strings.Contains(string(all), "evil.example/login") || strings.Contains(string(all), "zzz") {
		t.Fatalf("secret or unverified link exposed: %s", all)
	}
	for _, in := range st.Instructions {
		if in.URL != "" && !strings.HasPrefix(in.URL, "https://auth.openai.com/") {
			t.Fatalf("unverified clickable link: %+v", in)
		}
	}
	a := c.findActivity("route_sign_in")
	if a == nil || a.State != "waiting" {
		t.Fatalf("summary: %+v", a)
	}
	sum, _ := json.Marshal(c.activity())
	if strings.Contains(string(sum), "ABCD") || strings.Contains(string(sum), "auth.openai.com") {
		t.Fatalf("instructions leaked into the general summary: %s", sum)
	}
	other := c.second()
	var e apiError
	if code := other.do("GET", "/api/v1/routes/"+f.route.ID+"/sign-in/status", nil, nil, &e); code != 404 {
		t.Fatalf("another session read sign-in instructions: %d", code)
	}
	if code := c.do("POST", "/api/v1/routes/"+f.route.ID+"/sign-in", nil, nil, &e); code != 409 {
		t.Fatalf("repeat sign-in while pending: %d %+v", code, e)
	}
	f.stdout.Close()
	f.stderr.Close()
	f.exit <- 0
	if code := <-done; code != 200 {
		t.Fatalf("sign-in: %d", code)
	}
	c.do("GET", "/api/v1/routes/"+f.route.ID+"/sign-in/status", nil, nil, &st)
	if st.State != "succeeded" || len(st.Instructions) != 0 {
		t.Fatalf("finished attempt: %+v", st)
	}
	if n := f.runs; n != 1 {
		t.Fatalf("login command runs = %d, want 1", n)
	}
	r, _ := c.l.Routes.Get(f.route.ID)
	if r.Connection == routes.Verified {
		t.Fatal("a successful login was treated as a verified route")
	}
}

// A07: a command that exits nonzero without offering instructions is
// reported as unsupported (Gate A), never as working.
func TestSignInWithoutInstructionsIsUnsupported(t *testing.T) {
	f := newSignInFixture(t)
	c := f.c
	done := make(chan int, 1)
	go func() { done <- c.do("POST", "/api/v1/routes/"+f.route.ID+"/sign-in", nil, nil, nil) }()
	<-f.started
	fmt.Fprintln(f.stderr, "Error: stdin is not a TTY")
	f.stdout.Close()
	f.stderr.Close()
	f.exit <- 1
	<-done
	var st struct {
		State, Reason string
	}
	c.do("GET", "/api/v1/routes/"+f.route.ID+"/sign-in/status", nil, nil, &st)
	if st.State != "unsupported" || !strings.Contains(st.Reason, "Gate A") {
		t.Fatalf("unsupported flow: %+v", st)
	}
	if a := c.findActivity("route_sign_in"); a == nil || a.State != "failed" {
		t.Fatalf("summary of a failed sign-in: %+v", a)
	}
}

func TestSanitizeSignInLine(t *testing.T) {
	for _, tc := range []struct {
		in, wantURL string
		keep        bool
	}{
		{"Visit https://auth.openai.com/codex/device.", "https://auth.openai.com/codex/device", true},
		{"Visit http://auth.openai.com/x", "", true},
		{"Visit https://auth.openai.com.evil.example/x", "", true},
		{"Visit https://user@auth.openai.com/x", "", true},
		{"compiling 42 modules", "", false},
	} {
		got, ok := sanitizeSignInLine(routes.ChatGPT, tc.in)
		if ok != tc.keep || got.URL != tc.wantURL {
			t.Errorf("%q → %+v %v", tc.in, got, ok)
		}
	}
	if got, _ := sanitizeSignInLine(routes.Claude, "open https://auth.openai.com/x"); got.URL != "" {
		t.Error("a destination of another provider became clickable")
	}
}
