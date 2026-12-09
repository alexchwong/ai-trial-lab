package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/release"
)

func TestPackagedWSLActivation(t *testing.T) {
	exe := os.Getenv("ATL_WINDOWS_TEST_PACKAGE")
	if exe == "" {
		t.Skip("requires a disposable GitHub-hosted WSL2 job and a verified package")
	}
	name := os.Getenv("ATL_WINDOWS_TEST_DISTRO")
	if os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" || os.Getenv("RUNNER_OS") != "Windows" ||
		!regexp.MustCompile(`^ATL-CI-[0-9]+-[0-9]+$`).MatchString(name) || !filepath.IsAbs(exe) {
		t.Fatal("invalid disposable WSL binding")
	}
	labDistro = name
	appDir = t.TempDir()
	kernel, err := wslOut(name, "root", "uname", "-r")
	if err != nil || !strings.Contains(strings.ToLower(kernel), "wsl2") {
		t.Fatalf("expected real WSL2: %q %v", kernel, err)
	}
	if _, err := wslOut(name, "root", "test", "!", "-e", "/opt/ailab"); err != nil {
		t.Fatal("the disposable WSL environment already contains ATL")
	}
	previousResolve := launcherExecutable
	launcherExecutable = func() (string, error) { return exe, nil }
	t.Cleanup(func() { launcherExecutable = previousResolve })
	packageBuild, err = release.VerifyWindows(exe, release.Identity{
		Version: os.Getenv("ATL_WINDOWS_TEST_VERSION"), Commit: os.Getenv("GITHUB_SHA"),
		Target: "windows-amd64", Disposition: "safety_test_only",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("package manifest %s, kernel %s", packageBuild.ManifestDigest, strings.TrimSpace(kernel))
	st := state{Engine: "existing:" + name, EngineDistro: name}
	route := os.Getenv("ATL_WINDOWS_TEST_ROUTE")
	if route == "dedicated" {
		distros, err := listDistros()
		if err != nil || contains(distros, distro) {
			t.Fatalf("dedicated qualification expects the ATL distro to be absent: %v", err)
		}
		st.Engine, st.EngineDistro, labDistro = "dedicated", "", distro
	} else if route != "existing" {
		t.Fatal("the disposable runner must select a dedicated or existing Docker route")
	}
	if err := saveState(&st); err != nil {
		t.Fatal(err)
	}
	if err := ensureDistro(&st); err != nil {
		t.Fatal(err)
	}
	if _, err := wslOut(labDistro, "", "docker", "compose", "version", "--short"); err != nil {
		t.Fatalf("the actual supervisor user lacks Docker Compose access: %v", err)
	}
	engineBefore, err := wslOut(labDistro, "", "docker", "info", "--format", "{{.ID}}")
	if err != nil || strings.TrimSpace(engineBefore) == "" {
		t.Fatalf("could not bind the selected disposable engine: %v", err)
	}
	t.Logf("Verified normal-user Docker access on the %s route.", route)
	g, err := activateGeneration(&st)
	if err != nil {
		t.Fatal(err)
	}
	again, err := activateGeneration(&st)
	if err != nil || again != g {
		t.Fatalf("repeated activation lost the exact attempt: %+v %v", again, err)
	}
	cmd := exec.Command("wsl.exe", "-d", labDistro, "--cd", "~", "--exec", generationExecutable(), "supervise")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	log, err := openLauncherLog(appDir)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// This job owns the entire newly provisioned distro and never reuses it.
		_, _ = runOut("wsl.exe", "--terminate", labDistro)
	})
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	deadline := time.Now().Add(30 * time.Second)
	var running string
	for time.Now().Before(deadline) {
		running, err = wslOut(labDistro, "", generationExecutable(), "running-identity")
		if err == nil {
			break
		}
		select {
		case err := <-done:
			body, _ := os.ReadFile(filepath.Join(appDir, launcherLogName))
			t.Fatalf("supervisor exited before admission: %v\n%s", err, body)
		case <-time.After(time.Second):
		}
	}
	if strings.TrimSpace(running) != packageIdentity() {
		body, _ := os.ReadFile(filepath.Join(appDir, launcherLogName))
		t.Fatalf("wrong live identity: %s %v\n%s", running, err, body)
	}
	if _, err := activateGeneration(&st); err == nil || !strings.Contains(err.Error(), "update_blocked_running") {
		t.Fatalf("live supervisor did not block activation: %v", err)
	}
	bootstrap, err := wslOut(labDistro, "", generationExecutable(), "url")
	if err != nil {
		t.Fatal(err)
	}
	if err := quitPackagedWSL(strings.TrimSpace(bootstrap)); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("supervisor quit: %v", err)
		}
	case <-time.After(45 * time.Second):
		t.Fatal("supervisor stayed active after signed-in Quit")
	}
	if err := saveGenerationReady(&st, g); err != nil {
		t.Fatal(err)
	}
	// Corrupt a known payload in this disposable generation. A repair must
	// preserve the exact attempt and the damaged directory as evidence.
	guide := strings.TrimSuffix(generationExecutable(), "linux/ailab") + "Owner_Guide.md.txt"
	if _, err := wslOut(labDistro, "root", "/usr/bin/truncate", "-s", "0", guide); err != nil {
		t.Fatal(err)
	}
	if _, err := wslOut(labDistro, "", generationExecutable(), "preflight"); err == nil {
		t.Fatal("corrupt generation passed package verification")
	}
	repaired, err := activateGeneration(&st)
	if err != nil || repaired != g {
		t.Fatalf("repair changed the original generation attempt: %+v %v", repaired, err)
	}
	if _, err := wslOut(labDistro, "", generationExecutable(), "preflight"); err != nil {
		t.Fatalf("repaired generation failed complete verification: %v", err)
	}
	engineAfter, err := wslOut(labDistro, "", "docker", "info", "--format", "{{.ID}}")
	if err != nil || strings.TrimSpace(engineAfter) != strings.TrimSpace(engineBefore) {
		t.Fatalf("selected Docker engine changed during the lifecycle test: %v", err)
	}
	if _, err := wslOut(name, "root", "uname", "-r"); err != nil {
		t.Fatalf("host preflight distro is unavailable after lifecycle test: %v", err)
	}

	t.Log("Verified live activation refusal, signed-in Quit, and exact-manifest repair in WSL2.")

}

func quitPackagedWSL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() != "lab.localhost" {
		return errors.New("invalid WSL bootstrap URL")
	}
	origin := "http://" + u.Host
	client := &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, "127.0.0.1:"+u.Port())
		}},
	}
	bootstrap, err := client.Get(raw)
	if err != nil {
		return err
	}
	bootstrap.Body.Close()
	if bootstrap.StatusCode != http.StatusSeeOther || len(bootstrap.Cookies()) == 0 {
		return fmt.Errorf("bootstrap returned HTTP %d", bootstrap.StatusCode)
	}
	sessionReq, err := http.NewRequest(http.MethodGet, origin+"/api/v1/session", nil)
	if err != nil {
		return err
	}
	cookie := bootstrap.Cookies()[0]
	sessionReq.AddCookie(cookie)
	session, err := client.Do(sessionReq)
	if err != nil {
		return err
	}
	var token struct {
		CSRF string `json:"csrf"`
	}
	decodeErr := json.NewDecoder(session.Body).Decode(&token)
	session.Body.Close()
	if session.StatusCode != http.StatusOK || decodeErr != nil || token.CSRF == "" {
		return fmt.Errorf("session read returned HTTP %d", session.StatusCode)
	}
	req, err := http.NewRequest(http.MethodPost, origin+"/api/v1/quit", strings.NewReader(`{"mode":"leave_running"}`))
	if err != nil {
		return err
	}
	req.AddCookie(cookie)
	req.Header.Set("Origin", origin)
	req.Header.Set("X-CSRF-Token", token.CSRF)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("Quit admission returned HTTP %d", resp.StatusCode)
	}
	return nil
}
