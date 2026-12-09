package main

import (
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
