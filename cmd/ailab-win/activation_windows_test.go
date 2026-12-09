package main

import (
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
	if err := saveState(&st); err != nil {
		t.Fatal(err)
	}
	g, err := activateGeneration(&st)
	if err != nil {
		t.Fatal(err)
	}
	again, err := activateGeneration(&st)
	if err != nil || again != g {
		t.Fatalf("repeated activation lost the exact attempt: %+v %v", again, err)
	}
	cmd := exec.Command("wsl.exe", "-d", name, "--cd", "~", "--exec", generationExecutable(), "supervise")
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
		_, _ = runOut("wsl.exe", "--terminate", name)
	})
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	deadline := time.Now().Add(30 * time.Second)
	var running string
	for time.Now().Before(deadline) {
		running, err = wslOut(name, "", generationExecutable(), "running-identity")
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
}
