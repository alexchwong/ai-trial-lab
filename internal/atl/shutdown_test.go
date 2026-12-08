package atl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/installer"
)

func TestQuitAdmissionAcrossSessions(t *testing.T) {
	c, fe := plannedLab(t, Options{})
	other := c.second()
	const quitPath = "/api/v1/quit"
	body := struct{}{}

	if code := c.do("GET", quitPath, nil, nil, nil); code == 202 {
		t.Fatal("GET admitted Quit")
	}
	if code := c.do("POST", quitPath, body, map[string]string{"Origin": "https://example.org"}, nil); code != 403 {
		t.Fatalf("cross-origin Quit returned %d", code)
	}
	if code := c.do("POST", quitPath, body, map[string]string{"X-CSRF-Token": "wrong"}, nil); code != 403 {
		t.Fatalf("invalid CSRF Quit returned %d", code)
	}
	anon := *c
	anon.cookie = nil
	if code := anon.do("POST", quitPath, body, nil, nil); code != 401 {
		t.Fatalf("unauthenticated Quit returned %d", code)
	}

	pulling := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	finishPull := func() { once.Do(func() { close(release) }) }
	t.Cleanup(finishPull)
	fe.Before = func(args []string) {
		if args[0] == "pull" {
			close(pulling)
			<-release
		}
	}
	if code := c.do("POST", "/api/v1/bootstrap/approve", approveBody(bootDigest), nil, nil); code != 200 {
		t.Fatalf("approval returned %d", code)
	}
	<-pulling
	var e apiError
	if code := other.do("POST", quitPath, body, nil, &e); code != 409 || e.Code != "quit_busy" {
		t.Fatalf("Quit during another session's setup returned %d %+v", code, e)
	}
	finishPull()
	c.waitBoot(func(v bootView) bool { return usable(v.Bootstrap.State) })

	// A saved plan is not an executing operation.
	c.l.mu.Lock()
	c.l.boot.State = "planned"
	c.l.mu.Unlock()
	accepted := make(chan int, 2)
	go func() { accepted <- c.do("POST", quitPath, body, nil, nil) }()
	go func() { accepted <- other.do("POST", quitPath, body, nil, nil) }()
	for range 2 {
		if code := <-accepted; code != 202 {
			t.Fatalf("concurrent Quit returned %d", code)
		}
	}
	<-c.l.shutdown.quit
	if code := other.do("POST", "/api/v1/bootstrap/approve", approveBody(bootDigest), nil, &e); code != 409 || e.Code != "shutting_down" {
		t.Fatalf("mutation after Quit returned %d %+v", code, e)
	}
	w := httptest.NewRecorder()
	c.l.controlHandler().ServeHTTP(w, httptest.NewRequest("GET", "/url", nil))
	if w.Code != 409 || !strings.Contains(w.Body.String(), ClosingMessage) {
		t.Fatalf("launcher during Quit returned %d %q", w.Code, w.Body.String())
	}
}

func TestQuitRefusesInFlightMutationAdmission(t *testing.T) {
	c := newClient(t)
	finish, err := c.l.beginEffect()
	if err != nil {
		t.Fatal(err)
	}
	if code := c.do("POST", "/api/v1/quit", struct{}{}, nil, nil); code != 409 {
		t.Errorf("Quit with an in-flight mutation returned %d", code)
	}
	finish()
	if code := c.do("POST", "/api/v1/quit", struct{}{}, nil, nil); code != 202 {
		t.Fatalf("Quit after mutation returned %d", code)
	}
}

func TestLeaveRunningQuitPreservesInstallerAndRecordsOutcome(t *testing.T) {
	c, fe := plannedLab(t, Options{})
	if code := c.do("POST", "/api/v1/bootstrap/approve", approveBody(bootDigest), nil, nil); code != 200 {
		t.Fatalf("bootstrap approval returned %d", code)
	}
	c.waitBoot(func(v bootView) bool { return usable(v.Bootstrap.State) })
	name := installer.InstanceFor(installer.Installer).Container
	before, err := c.l.Eng.ContainerState(t.Context(), name)
	if err != nil || !before.Running {
		t.Fatalf("installer did not start: %v", err)
	}
	if code := c.do("POST", "/api/v1/quit", map[string]string{"mode": "leave_running"}, nil, nil); code != 202 {
		t.Fatalf("leave-running Quit returned %d", code)
	}
	if code := c.do("POST", "/api/v1/quit", struct{}{}, nil, nil); code != 409 {
		t.Fatalf("second session could change the shutdown mode: %d", code)
	}
	c.l.stopAdmissions()
	c.l.drainWork()
	after, err := c.l.Eng.ContainerState(t.Context(), before.ID)
	if err != nil || !after.Running || fe.CallsWith("kill", "--signal", "SIGKILL") != 0 {
		t.Fatalf("leave-running changed the installer: %v", err)
	}
	receipt, _, err := c.l.S.GetSetting("shutdown.receipt")
	if err != nil || receipt != `{"mode":"leave_running","state":"closed","stopped_all":false}` {
		t.Fatalf("incorrect leave-running receipt: %s %v", receipt, err)
	}
}

// Exercise the actual serve/drain path over local listeners. The installed
// package smoke separately exercises the real Unix control socket.
func TestServeDrainsQuitAndSignal(t *testing.T) {
	for _, bySignal := range []bool{false, true} {
		t.Run(fmt.Sprint("signal=", bySignal), func(t *testing.T) {
			c := newClient(t)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			ctl, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				ln.Close()
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- c.l.serve(ctx, ln, ctl) }()

			if bySignal {
				cancel()
			} else {
				req, err := http.NewRequest("POST", "http://"+ln.Addr().String()+"/api/v1/quit", strings.NewReader("{}"))
				if err != nil {
					t.Fatal(err)
				}
				req.Host = fmt.Sprintf("%s:%d", MgmtHost, c.l.Port)
				req.AddCookie(c.cookie)
				req.Header.Set("Origin", c.l.Origin())
				req.Header.Set("X-CSRF-Token", c.csrf)
				h := &http.Client{Timeout: 5 * time.Second}
				resp, err := h.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				var result map[string]string
				if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || resp.StatusCode != 202 || result["state"] != "shutting_down" {
					t.Fatalf("Quit response: HTTP %d, %v, %v", resp.StatusCode, result, err)
				}
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("server did not drain")
			}
			// A closed listener refuses Accept. Dialing the freed port instead
			// races with other tests that may be given the same port.
			for _, listener := range []net.Listener{ln, ctl} {
				if conn, err := listener.Accept(); !errors.Is(err, net.ErrClosed) {
					if conn != nil {
						conn.Close()
					}
					t.Fatalf("listener still open after shutdown: %v", err)
				}
			}
		})
	}
}
