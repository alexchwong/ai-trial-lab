package atl

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/testutil"
)

type driftRunner struct {
	engine.Runner
	args []string
	run  func(context.Context) error
}

func (r driftRunner) Run(ctx context.Context, stdin []byte, args ...string) ([]byte, []byte, error) {
	if slices.Equal(args, r.args) {
		if err := r.run(ctx); err != nil {
			return nil, nil, err
		}
	}
	return r.Runner.Run(ctx, stdin, args...)
}

func TestDriftShutdownAndPrivateReopen(t *testing.T) {
	for _, scenario := range []string{"interrupted observation", "confirmed mismatch", "ordinary inspection failure"} {
		t.Run(scenario, func(t *testing.T) {
			c := newClient(t)
			app, fake := privateWebApp(t, c)
			const operation = "op_drift_fixture"
			id := strings.Repeat("a", 64)
			container := fake.Containers["c_app"]
			delete(fake.Containers, "c_app")
			container.ID = id
			container.Labels[engine.LabelOperation] = operation
			fake.Containers[id] = container
			if _, _, err := c.l.S.DB.Exec(`UPDATE app SET runtime_json=json_set(runtime_json, '$.operation_id', ?, '$.container_id', ?),
manifest_json=json_set(manifest_json, '$.runtime_ids[0]', ?) WHERE id=?`, operation, id, id, app); err != nil {
				t.Fatal(err)
			}
			fake.Exec = func(_ *testutil.FakeContainer, _ []string, _ []byte) (string, int) { return "", 0 }
			setBrowser := func(l *Lab) {
				browser := testBrowserRef(t, l)
				fake.Images[browser] = "sha256:browser"
				l.Ops.BrowserImage = browser
				if err := l.S.SetSetting("display.image", browser, -1); err != nil {
					t.Fatal(err)
				}
			}
			setBrowser(c.l)
			launch := "/api/v1/apps/" + app + "/launch"
			var old map[string]any
			if code := c.do("POST", launch, struct{}{}, nil, &old); code != 200 {
				t.Fatalf("initial launch: %d %v", code, old)
			}

			inspecting := make(chan struct{})
			r := driftRunner{Runner: fake, args: []string{"container", "inspect", id}}
			r.run = func(ctx context.Context) error {
				close(inspecting)
				<-ctx.Done()
				return ctx.Err()
			}
			switch scenario {
			case "confirmed mismatch":
				// Finish observing drift before shutdown interrupts the next
				// Docker call for the same app.
				container.ReadOnly = false
				r.args = []string{"ps", "-aq", "--no-trunc", "--filter", "label=atl.app=" + app,
					"--filter", "label=atl.managed=true", "--filter", "label=atl.role=publish"}
			case "ordinary inspection failure":
				failed := false
				r.run = func(context.Context) error {
					if failed {
						return nil
					}
					failed = true
					return errors.New("Docker daemon unavailable")
				}
			}
			c.l.Ops.E.R = r
			done := make(chan struct{})
			go func() {
				defer close(done)
				c.l.Ops.CheckDrift(c.l.ctx)
			}()
			if scenario != "ordinary inspection failure" {
				select {
				case <-inspecting:
				case <-time.After(3 * time.Second):
					t.Fatal("drift checker did not reach the injected observation")
				}
				c.l.stopAdmissions()
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("drift checker did not drain")
			}

			if err := c.l.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := New(Options{Engine: fake, NoHelperImage: true, Port: 4321})
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			setBrowser(reopened)
			owner := signInTestOwner(t, reopened)
			if owner.cookie.Value == c.cookie.Value {
				t.Fatal("reopen reused owner authentication")
			}
			state, err := reopened.S.DB.QueryRow("SELECT state FROM app WHERE id=?", app)
			if err != nil {
				t.Fatal(err)
			}
			audit, err := reopened.S.DB.QueryRow("SELECT count(*) AS n FROM audit_event WHERE subject=? AND action='app.suspended'", app)
			if err != nil {
				t.Fatal(err)
			}
			drift, _, err := reopened.S.GetSetting("drift:" + app)
			if err != nil {
				t.Fatal(err)
			}
			var result map[string]any
			code := owner.do("POST", launch, struct{}{}, nil, &result)
			if scenario == "interrupted observation" {
				if state.Str("state") != "ready" || audit.Int("n") != 0 || drift != "" || code != 200 {
					t.Fatalf("canceled observation: state=%v audit=%v reason=%q launch=%d %v", state, audit, drift, code, result)
				}
				path := "/api/v1/display/" + old["instance"].(string) + "/ws?ticket=" + old["ticket"].(string)
				conn, _, status := wsDial(t, owner, path, reopened.Origin())
				defer conn.Close()
				if status != http.StatusForbidden || result["ticket"] == old["ticket"] {
					t.Fatal("old display ticket survived reopen")
				}
				return
			}
			if state.Str("state") != "suspended" || audit.Int("n") != 1 || code != 409 || container.Running {
				t.Fatalf("drift escaped containment: state=%v audit=%v launch=%d %v", state, audit, code, result)
			}
			if scenario == "ordinary inspection failure" && !strings.Contains(drift, "runtime cannot be observed") {
				t.Fatalf("missing inspection diagnostic: %s", drift)
			}
		})
	}
}
