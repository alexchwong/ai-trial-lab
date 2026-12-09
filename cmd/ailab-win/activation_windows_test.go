package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
	raw := os.Getenv("ATL_WINDOWS_TEST_PACKAGE")
	if raw == "" {
		t.Skip("requires a disposable GitHub-hosted WSL2 job and a verified package")
	}
	name := os.Getenv("ATL_WINDOWS_TEST_DISTRO")
	if os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" || os.Getenv("RUNNER_OS") != "Windows" ||
		!regexp.MustCompile(`^ATL-CI-[0-9]+-[0-9]+$`).MatchString(name) {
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
	executables := filepath.SplitList(raw)
	if len(executables) != 3 {
		t.Fatal("the fixture must supply three distinct complete packages")
	}
	previousResolve := launcherExecutable
	t.Cleanup(func() { launcherExecutable = previousResolve })
	builds := make([]release.Identity, len(executables))
	digests := make(map[string]bool)
	for i, exe := range executables {
		if !filepath.IsAbs(exe) {
			t.Fatal("expected an absolute packaged launcher path")
		}
		build, err := release.VerifyWindows(exe, release.Identity{
			Version: os.Getenv("ATL_WINDOWS_TEST_VERSION"), Commit: os.Getenv("GITHUB_SHA"),
			Target: "windows-amd64", Disposition: "safety_test_only",
		})
		if err != nil || digests[build.ManifestDigest] {
			t.Fatalf("expected another complete package: %+v %v", build, err)
		}
		builds[i], digests[build.ManifestDigest] = build, true
	}
	t.Logf("Verified three package manifests on kernel %s.", strings.TrimSpace(kernel))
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
	verifier := bindDisposableWSLEngine(t, strings.TrimSpace(engineBefore))

	t.Cleanup(func() {
		// Both environments were created for this job and are discarded by CI.
		_, _ = runOut("wsl.exe", "--terminate", labDistro)
	})
	for cycle := 0; cycle <= 10; cycle++ {
		variant := cycle % len(builds)
		exe := executables[variant]
		launcherExecutable = func() (string, error) { return exe, nil }
		packageBuild = builds[variant]
		switch cycle {
		case 1:
			interruptActivation(t, &st, "staging")
		case 2:
			interruptActivation(t, &st, "verified")
		case 3:
			interruptActivation(t, &st, "activated")
		}
		runWSLCycle(t, &st, cycle)
		if _, err := wslOut(labDistro, "", "/usr/bin/python3", "-I", verifier, "checkpoint"); err != nil {
			t.Fatalf("the disposable engine could not record the observed lifecycle effects: %v", err)
		}
		generations, err := wslOut(labDistro, "", "/usr/bin/ls", "-1", "/opt/ailab/generations")
		if err != nil || len(strings.Fields(generations)) > 3 {
			t.Fatalf("generation retention exceeded the transient bound: %s %v", generations, err)
		}
		t.Logf("Cycle %d manifest %s, installed generations %d", cycle, packageBuild.ManifestDigest, len(strings.Fields(generations)))
	}
	fixture := strings.TrimSuffix(verifier, "/atl_test_engine.py") + "/check-wsl-migration-fixture.py"
	if _, err := wslOut(labDistro, "", "/usr/bin/python3", "-I", fixture, "seed", generationExecutable()); err != nil {
		t.Fatalf("could not establish the populated schema-2 test fixture: %v", err)
	}

	qualifyWindowsMigration(t, &st)
	if _, err := wslOut(labDistro, "", "/usr/bin/python3", "-I", fixture, "verify", generationExecutable()); err != nil {
		t.Fatalf("migrated volume evidence changed: %v", err)
	}
	engineAfter, err := wslOut(labDistro, "", "docker", "info", "--format", "{{.ID}}")
	if err != nil || strings.TrimSpace(engineAfter) != strings.TrimSpace(engineBefore) {
		t.Fatalf("selected Docker engine changed during the lifecycle test: %v", err)
	}
	if _, err := wslOut(name, "root", "uname", "-r"); err != nil {
		t.Fatalf("host preflight distro is unavailable after lifecycle test: %v", err)
	}
}

func interruptActivation(t *testing.T, st *state, phase string) {
	t.Helper()
	original := activationScript
	defer func() { activationScript = original }()
	const entry = "if __name__ == \"__main__\":"
	hook := fmt.Sprintf(`
_persist = persist
def persist(state):
    _persist(state)
    pending = state.get("pending")
    if pending and pending["phase"] == %q and (pending["phase"] != "staging" or pending.get("stage_identity")):
        print("CI activation interruption after", pending["phase"], flush=True)
        os._exit(71)
`, phase)
	activationScript = []byte(strings.Replace(string(original), entry, hook+"\n"+entry, 1))
	if _, err := activateGeneration(st); err == nil || !strings.Contains(err.Error(), "CI activation interruption after "+phase) {
		t.Fatalf("expected durable %s interruption: %v", phase, err)
	}
	if phase == "activated" {
		if _, err := wslOut(labDistro, "", "/usr/bin/timeout", "10", generationExecutable(), "supervise"); err == nil ||
			!strings.Contains(err.Error(), "generation_superseded") {
			t.Fatalf("candidate became runnable before its launch admission was journalled: %v", err)
		}
	}
}

func bindDisposableWSLEngine(t *testing.T, engineID string) string {
	t.Helper()
	root, err := wslOut(labDistro, "", "/usr/bin/mktemp", "-d")
	if err != nil {
		t.Fatal(err)
	}
	root = strings.TrimSpace(root)
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	clientRoot, err := wslOut(labDistro, "", "wslpath", "-a", os.Getenv("GITHUB_WORKSPACE"))
	if err != nil {
		t.Fatal(err)
	}
	verifier := strings.TrimSpace(clientRoot) + "/scripts/atl_test_engine.py"
	entries := map[string]string{
		"ATL_TEST_ENGINE": "disposable", "ATL_TEST_ENGINE_ID": engineID,
		"ATL_TEST_RUN_ID": hex.EncodeToString(random[:]), "ATL_TEST_ROOT": root,
		"AILAB_HOME": root + "/lab", "DOCKER_HOST": "unix:///var/run/docker.sock",
	}
	bridged := strings.Split(os.Getenv("WSLENV"), ":")
	for key, value := range entries {
		t.Setenv(key, value)
		bridged = append(bridged, key+"/u")
	}
	t.Setenv("WSLENV", strings.Join(bridged, ":"))
	if _, err := wslOut(labDistro, "", "/usr/bin/python3", "-I", verifier, "begin"); err != nil {
		t.Fatalf("disposable-engine preflight: %v", err)
	}
	return verifier
}

func qualifyWindowsMigration(t *testing.T, st *state) {
	t.Helper()
	exe := os.Getenv("ATL_WINDOWS_MIGRATION_CANDIDATE")
	if !filepath.IsAbs(exe) {
		t.Fatal("the fixture must supply the exact rollout-candidate archive")
	}
	previousBuild, previousExecutable := packageBuild, launcherExecutable
	launcherExecutable = func() (string, error) { return exe, nil }
	candidate, err := release.VerifyWindows(exe, release.Identity{
		Version: os.Getenv("ATL_WINDOWS_TEST_VERSION"), Commit: os.Getenv("GITHUB_SHA"),
		Target: "windows-amd64", Kind: "candidate", Disposition: "safety_rollout_candidate",
	})
	if err != nil {
		t.Fatal(err)
	}
	packageBuild = candidate
	g, err := activateGeneration(st)
	if err != nil {
		t.Fatal(err)
	}
	target := generationExecutable()
	output, err := wslOut(labDistro, "", target, "lifecycle-migration", "preview")
	if err != nil {
		t.Fatalf("migration preview: %v", err)
	}
	var preview struct {
		Challenge string           `json:"challenge"`
		Build     release.Identity `json:"build"`
		Engine    string           `json:"engine_id"`
		Snapshot  struct {
			Schema int    `json:"schema"`
			Digest string `json:"sha256"`
		} `json:"snapshot"`
	}
	if err := json.Unmarshal([]byte(output), &preview); err != nil || preview.Challenge == "" ||
		preview.Build.ManifestDigest != candidate.ManifestDigest || preview.Engine != os.Getenv("ATL_TEST_ENGINE_ID") ||
		preview.Snapshot.Schema != 2 || !hexDigest.MatchString(preview.Snapshot.Digest) {
		t.Fatal("migration preview did not bind a schema-2 snapshot to the candidate and disposable engine")
	}
	if _, err := wslOut(labDistro, "", "/usr/bin/timeout", "10", target, "supervise"); err == nil ||
		(!strings.Contains(err.Error(), "lifecycle-migration-approval.json") && !strings.Contains(err.Error(), "owner approval")) {
		t.Fatalf("unapproved candidate did not refuse startup: %v", err)
	}
	packageBuild, launcherExecutable = previousBuild, previousExecutable
	_, blocked := activateGeneration(st)
	if blocked == nil || !strings.Contains(blocked.Error(), "reopen the current verified package") {
		t.Fatalf("an unresolved post-launch generation permitted switching: %v", blocked)
	}
	packageBuild = candidate
	launcherExecutable = func() (string, error) { return exe, nil }
	if _, err := wslOut(labDistro, "", target, "lifecycle-migration", "approve", "invalid-CI-challenge"); err == nil {
		t.Fatal("stale migration challenge was accepted")
	}
	if _, err := wslOut(labDistro, "", target, "lifecycle-migration", "approve", preview.Challenge); err != nil {
		t.Fatal("the exact migration challenge was rejected")
	}
	runWSLCycle(t, st, 11)
	schema, err := wslOut(labDistro, "", "/usr/bin/python3", "-I", "-c",
		"import sqlite3,sys; print(sqlite3.connect('file:'+sys.argv[1]+'?mode=ro', uri=True).execute('PRAGMA user_version').fetchone()[0])",
		g.MetadataRoot+"/atl.db")
	if err != nil || strings.TrimSpace(schema) != "3" {
		t.Fatalf("expected exact candidate to complete schema 3: %q %v", schema, err)
	}
	t.Logf("Migrated schema 2 to 3 after exact disposable approval of manifest %s.", candidate.ManifestDigest)
}

func runWSLCycle(t *testing.T, st *state, cycle int) {
	t.Helper()

	g, err := activateGeneration(st)
	if err != nil {
		t.Fatal(err)
	}
	again, err := activateGeneration(st)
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
	if _, err := activateGeneration(st); err == nil || !strings.Contains(err.Error(), "update_blocked_running") {
		t.Fatalf("live supervisor did not block activation: %v", err)
	}
	bootstrap, err := wslOut(labDistro, "", generationExecutable(), "url")
	if err != nil {
		t.Fatal(err)
	}
	if err := quitPackagedWSL(strings.TrimSpace(bootstrap), packageBuild.Disposition == "safety_rollout_candidate"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("supervisor quit: %v", err)
		}
	case <-time.After(45 * time.Second):
		body, _ := os.ReadFile(filepath.Join(appDir, launcherLogName))
		receipt, _ := wslOut(labDistro, "", "/usr/bin/python3", "-I", "-c",
			"import json,sqlite3,sys; db=sqlite3.connect('file:'+sys.argv[1]+'?mode=ro', uri=True); print(json.dumps(db.execute(\"select action,state,result_json from maintenance order by updated_at desc limit 3\").fetchall()))",
			g.MetadataRoot+"/atl.db")
		t.Fatalf("supervisor stayed active after signed-in Quit: %s\n%s", strings.TrimSpace(receipt), tailDiagnostic(body))
	}
	if err := saveGenerationReady(st, g); err != nil {
		t.Fatal(err)
	}
	if cycle == 0 {
		// Corrupt a known payload in this disposable generation. A repair must
		// preserve the exact attempt and the damaged directory as evidence.
		guide := strings.TrimSuffix(generationExecutable(), "linux/ailab") + "Owner_Guide.md.txt"
		if _, err := wslOut(labDistro, "root", "/usr/bin/truncate", "-s", "0", guide); err != nil {
			t.Fatal(err)
		}
		if _, err := wslOut(labDistro, "", generationExecutable(), "preflight"); err == nil {
			t.Fatal("corrupt generation passed package verification")
		}
		repaired, err := activateGeneration(st)
		if err != nil || repaired != g {
			t.Fatalf("repair changed the original generation attempt: %+v %v", repaired, err)
		}
		if _, err := wslOut(labDistro, "", generationExecutable(), "preflight"); err != nil {
			t.Fatalf("repaired generation failed complete verification: %v", err)
		}
	}
}

func quitPackagedWSL(raw string, migrated bool) error {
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
	quitBody := `{"mode":"leave_running"}`
	if migrated {
		quitBody = `{"mode":"stop_all"}`
	}
	req, err := http.NewRequest(http.MethodPost, origin+"/api/v1/quit", strings.NewReader(quitBody))
	if err != nil {
		return err
	}
	req.AddCookie(cookie)
	req.Header.Set("Origin", origin)
	req.Header.Set("X-CSRF-Token", token.CSRF)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "wsl-ci-quit")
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

func tailDiagnostic(body []byte) []byte {
	const limit = 8192
	if len(body) > limit {
		return body[len(body)-limit:]
	}
	return body
}
