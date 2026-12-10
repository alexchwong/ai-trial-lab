package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/release"
)

func TestWindowsLoopbackReadiness(t *testing.T) {
	const identity = "0.1.0 commit exact-manifest"
	cookieValue := strings.Repeat("a", 64)
	proof := strings.Repeat("b", 48)
	for _, tc := range []struct {
		name     string
		identity string
		status   int
		proof    string
		request  bool
		wantOK   bool
	}{
		{"exact authenticated supervisor", identity, http.StatusOK, proof, true, true},
		{"unrelated sign-in challenge", identity, http.StatusUnauthorized, "", true, false},
		{"different live server", identity, http.StatusOK, strings.Repeat("c", 48), true, false},
		{"reflected request cookie", identity, http.StatusOK, cookieValue, true, false},
		{"redirect", identity, http.StatusFound, proof, true, false},
		{"different manifest", "0.1.0 commit different-manifest", http.StatusOK, proof, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requested := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requested <- struct{}{}
				if r.URL.Path != release.ManagementSessionPath || r.URL.RawQuery != "" ||
					!strings.HasPrefix(r.Host, "lab.localhost:") {
					t.Error("the probe did not use the forwarded management session endpoint")
				}
				cookie, err := r.Cookie(release.ManagementSessionCookie)
				if err != nil || cookie.Value != cookieValue {
					t.Error("the probe did not use its scoped session cookie")
				}
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Location", "/bootstrap")
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(map[string]string{"csrf": tc.proof})
			}))
			defer server.Close()
			browserURL := strings.Replace(server.URL, "127.0.0.1", "lab.localhost", 1) + "/bootstrap?t=browser"
			u, err := verifiedSignIn(release.WindowsLaunch{
				Identity: tc.identity, BrowserURL: browserURL, ProbeCookie: cookieValue, Proof: proof,
			}, identity)
			if (err == nil) != tc.wantOK || (tc.wantOK && u != browserURL) {
				t.Fatalf("verifiedSignIn returned an incorrect decision: %v", err)
			}
			if (len(requested) != 0) != tc.request {
				t.Fatal("unexpected loopback request decision")
			}
			if !tc.request && !errors.Is(err, errDifferentSupervisor) {
				t.Fatalf("wrong manifest error: %v", err)
			}
		})
	}
}

func TestSupervisorExitCancelsReadinessProbe(t *testing.T) {
	finished := make(chan error, 1)
	started := make(chan struct{})
	result := make(chan error, 1)
	probeExit := make(chan struct{})
	go func() {
		result <- waitForSupervisor(finished, time.Millisecond, func(ctx context.Context) {
			close(started)
			<-ctx.Done()
			close(probeExit)
		})
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("readiness check did not start")
	}
	childErr := errors.New("supervisor finished")
	finished <- childErr
	select {
	case err := <-result:
		if !errors.Is(err, childErr) {
			t.Fatalf("launcher lost the supervisor's exit result: %v", err)
		}
		select {
		case <-probeExit:
		default:
			t.Fatal("readiness check remained after supervisor exit")
		}
	case <-time.After(time.Second):
		t.Fatal("in-flight readiness prevented launcher exit")
	}
}
