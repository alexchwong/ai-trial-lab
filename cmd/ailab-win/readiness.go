package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/release"
)

var errDifferentSupervisor = errors.New("another_build_started: a different AI Trial Lab supervisor is running")

func verifiedSignIn(launch release.WindowsLaunch, identity string) (string, error) {
	if launch.Identity != identity || identity == "" {
		return "", errDifferentSupervisor
	}
	u, err := url.Parse(launch.BrowserURL)
	if err != nil || u.Scheme != "http" || u.Hostname() != "lab.localhost" || u.User != nil ||
		u.Port() == "" || u.Path != "/bootstrap" || u.Query().Get("t") == "" {
		return "", errors.New("the supervisor returned an invalid sign-in URL")
	}
	cookie, err := hex.DecodeString(launch.ProbeCookie)
	if err != nil || len(cookie) != 32 || len(launch.Proof) != 48 {
		return "", errors.New("the supervisor returned invalid readiness credentials")
	}
	req, err := http.NewRequest("GET", "http://127.0.0.1:"+u.Port()+release.ManagementSessionPath, nil)
	if err != nil {
		return "", errors.New("the supervisor returned an invalid loopback port")
	}
	req.Host = u.Host
	req.AddCookie(&http.Cookie{Name: release.ManagementSessionCookie, Value: launch.ProbeCookie})
	client := &http.Client{
		Timeout:       5 * time.Second,
		Transport:     &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("the Windows loopback readiness request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "no-store" {
		return "", fmt.Errorf("the Windows loopback endpoint did not return an authenticated lab session (HTTP %d)", resp.StatusCode)
	}
	var session struct {
		CSRF string `json:"csrf"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&session); err != nil ||
		subtle.ConstantTimeCompare([]byte(launch.Proof), []byte(session.CSRF)) != 1 {
		return "", errors.New("the Windows loopback endpoint did not prove the exact lab supervisor identity")
	}
	return launch.BrowserURL, nil
}

func verifySharedWeb(launch release.WindowsLaunch, identity string) error {
	return verifySharedWebContext(context.Background(), launch, identity)
}

func verifySharedWebContext(ctx context.Context, launch release.WindowsLaunch, identity string) error {
	if launch.Identity != identity || launch.ProbeCookie == "" || launch.Proof == "" {
		return errDifferentSupervisor
	}
	browser, err := url.Parse(launch.BrowserURL)
	if err != nil || browser.Hostname() != "lab.localhost" || browser.Port() == "" {
		return errors.New("invalid shared service management origin")
	}
	const maxResponse = 4096
	origin := "http://" + browser.Host
	target := "http://127.0.0.1:" + browser.Port() + release.WindowsSharedWebPath
	ctx, cancel := context.WithTimeout(ctx, 18*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	do := func(method string, body []byte) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Host = browser.Host
		req.AddCookie(&http.Cookie{Name: release.ManagementSessionCookie, Value: launch.ProbeCookie})
		if method == "POST" {
			req.Header.Set("Origin", origin)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-CSRF-Token", launch.Proof)
		}
		return client.Do(req)
	}
	resp, err := do("GET", nil)
	if err != nil {
		return err
	}
	var pair release.SharedWebEndpoints
	readErr := json.NewDecoder(io.LimitReader(resp.Body, maxResponse)).Decode(&pair)
	resp.Body.Close()
	if resp.StatusCode != 200 || readErr != nil {
		return errors.New("shared web services are not available for a Windows endpoint check")
	}
	if pair.Digest == "" || pair.Name == "" {
		return errors.New("supervisor did not bind the shared endpoints")
	}
	if err := pair.Verify(ctx); err != nil {
		return err
	}
	raw, _ := json.Marshal(map[string]string{"digest": pair.Digest})
	resp, err = do("POST", raw)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return errors.New("supervisor declined the Windows verification report")
	}
	return nil
}

// waitForSupervisor keeps one readiness probe in flight at a time. The
// selected supervisor's exit cancels an in-flight WSL or loopback request.
func waitForSupervisor(finished <-chan error, interval time.Duration, check func(context.Context)) error {
	ctx, cancel := context.WithCancel(context.Background())
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ctx.Err() == nil {
					check(ctx)
				}
			}
		}
	}()
	err := <-finished
	cancel()
	<-drained
	return err
}
