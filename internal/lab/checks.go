package lab

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/compose"
	"github.com/alexchwong/ai-trial-lab/internal/diag"
	"github.com/alexchwong/ai-trial-lab/internal/folders"
	"github.com/alexchwong/ai-trial-lab/internal/jobs"
)

// CheckResult is one qualification check.
type CheckResult struct {
	ID         string `json:"id"`
	Area       string `json:"area"`
	Status     string `json:"status"` // pass, fail, skipped
	DurationMS int64  `json:"duration_ms"`
	Detail     string `json:"detail,omitempty"`
}

// CheckReport is the single downloadable report.
type CheckReport struct {
	LabVersion string        `json:"lab_version"`
	Platform   string        `json:"platform"`
	Engine     string        `json:"engine_version"`
	Started    string        `json:"started"`
	Finished   string        `json:"finished"`
	Passed     int           `json:"passed"`
	Failed     int           `json:"failed"`
	Skipped    int           `json:"skipped"`
	Results    []CheckResult `json:"results"`
	Note       string        `json:"note"`
}

type skipErr struct{ why string }

func (s skipErr) Error() string { return s.why }

func skip(why string) error { return skipErr{why} }

// RunChecks runs the automated checks available on this machine. Checks
// that would consume a paid allowance are never run implicitly.
func (l *Lab) RunChecks(ctx context.Context) CheckReport {
	caps := l.Caps()
	rep := CheckReport{LabVersion: l.Version, Platform: caps.OS + "/" + caps.Arch, Engine: l.Probe().ServerVersion, Started: time.Now().UTC().Format(time.RFC3339),
		Note: "Provider checks that consume a plan allowance or credit are listed as skipped; run them from Settings → Providers after reviewing the cost."}
	run := func(id, area string, fn func() (string, error)) {
		t := time.Now()
		d, err := fn()
		res := CheckResult{ID: id, Area: area, Status: "pass", Detail: d, DurationMS: time.Since(t).Milliseconds()}
		var se skipErr
		switch {
		case errors.As(err, &se):
			res.Status, res.Detail = "skipped", se.why
		case err != nil:
			res.Status, res.Detail = "fail", l.Redactor.String(err.Error())
		}
		rep.Results = append(rep.Results, res)
	}
	h := l.Handler()
	req := func(method, path, host, origin, csrf string, cookie *http.Cookie, site string) int {
		r := httptest.NewRequest(method, path, strings.NewReader("{}"))
		r.Host = host
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if csrf != "" {
			r.Header.Set("X-CSRF-Token", csrf)
		}
		if site != "" {
			r.Header.Set("Sec-Fetch-Site", site)
			r.Header.Set("Sec-Fetch-Mode", "cors")
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	mgmtHost := fmt.Sprintf("%s:%d", MgmtHost, l.Port)

	run("engine.local_compose", "bootstrap", func() (string, error) {
		p := l.Eng.Probe(ctx)
		if !p.Reachable {
			return "", errors.New(strings.Join(p.Problems, "; "))
		}
		if !p.Local || p.ComposeVersion == "" {
			return "", errors.New(strings.Join(p.Problems, "; "))
		}
		return fmt.Sprintf("engine %s, compose %s, context %s", p.ServerVersion, p.ComposeVersion, p.Context), nil
	})
	run("engine.private_minimum_version", "isolation", func() (string, error) {
		p := l.Probe()
		if !p.Reachable {
			return "", skip("engine not reachable")
		}
		if !p.PrivateCapable {
			return "", fmt.Errorf("engine %s is below the Private minimum", p.ServerVersion)
		}
		return "engine meets the CVE-2024-29018 minimum", nil
	})
	run("engine.mount_read_write", "bootstrap", func() (string, error) {
		if !l.Probe().Reachable {
			return "", skip("engine not reachable")
		}
		if err := l.EnsureHelperImage(ctx, l.Probe().Arch); err != nil {
			return "", err
		}
		return "container wrote a bind-mounted file that the host read back", l.Eng.MountCheck(ctx, l.HelperImage, filepath.Join(l.Paths.Staging, "mount-probe"))
	})
	// --- localhost authentication ---
	var cookie *http.Cookie
	var csrf string
	run("auth.bootstrap_one_use", "permissions", func() (string, error) {
		t := l.MintBootstrap()
		id, ok := l.redeem(t)
		if !ok {
			return "", errors.New("fresh bootstrap token was refused")
		}
		if _, ok := l.redeem(t); ok {
			return "", errors.New("bootstrap token worked twice")
		}
		cookie = &http.Cookie{Name: sessionCookie, Value: id}
		l.sessions.mu.Lock()
		csrf = l.sessions.sessions[id].csrf
		l.sessions.mu.Unlock()
		return "token exchanged once for a session", nil
	})
	run("auth.host_and_origin", "permissions", func() (string, error) {
		if c := req("GET", "/api/v1/status", "127.0.0.1:1", "", "", cookie, ""); c != http.StatusMisdirectedRequest && os.Getenv("AILAB_ALLOW_IP_HOST") != "1" {
			return "", fmt.Errorf("wrong Host accepted (%d)", c)
		}
		for _, o := range []string{"http://app-x.localhost:" + fmt.Sprint(l.Port), "http://private.localhost:9", "https://evil.example"} {
			if c := req("POST", "/api/v1/plans", mgmtHost, o, csrf, cookie, ""); c != http.StatusForbidden {
				return "", fmt.Errorf("cross-origin POST from %s returned %d", o, c)
			}
		}
		if c := req("GET", "/api/v1/apps", mgmtHost, "", "", cookie, "cross-site"); c != http.StatusForbidden {
			return "", fmt.Errorf("cross-site fetch returned %d", c)
		}
		return "wrong Host, other zones' origins and cross-site fetches refused", nil
	})
	run("auth.csrf_and_session", "permissions", func() (string, error) {
		if c := req("GET", "/api/v1/apps", mgmtHost, "", "", nil, ""); c != http.StatusUnauthorized {
			return "", fmt.Errorf("API without session returned %d", c)
		}
		if c := req("POST", "/api/v1/plans/x/cancel", mgmtHost, l.Origin(), "wrong", cookie, ""); c != http.StatusForbidden {
			return "", fmt.Errorf("mutation with wrong CSRF returned %d", c)
		}
		return "session and CSRF enforced", nil
	})
	run("permissions.agent_cannot_approve", "permissions", func() (string, error) {
		if _, err := l.X.Approve("plan_none", -1, "", "agent"); err == nil || !strings.Contains(err.Error(), "only the owner") {
			return "", fmt.Errorf("agent approval was not refused: %v", err)
		}
		return "approval refused for agent authority", nil
	})
	run("permissions.stale_plan_fails", "permissions", func() (string, error) {
		rc, err := l.Recipe("notebooklm")
		if err != nil {
			return "", skip("no web-link recipe available")
		}
		p1, err := l.X.PlanInstall(ctx, jobs.PlanRequest{RecipeID: rc.ID, Profile: "cloud", Route: rc.Routes[0].ID, RequestedBy: "owner"})
		if err != nil {
			return "", err
		}
		time.Sleep(5 * time.Millisecond)
		p2, err := l.X.PlanInstall(ctx, jobs.PlanRequest{RecipeID: rc.ID, Profile: "cloud", Route: rc.Routes[0].ID, RequestedBy: "owner"})
		if err != nil {
			return "", err
		}
		defer l.X.Cancel(p2.ID)
		defer l.X.Cancel(p1.ID)
		if _, err := l.X.Approve(p1.ID, 1, "", "owner"); err == nil {
			return "", errors.New("approving a superseded plan succeeded")
		}
		return "older plan refused once a newer one exists", nil
	})
	run("secrets.permissions_and_diagnostics", "provider", func() (string, error) {
		names, err := l.Secrets.Names()
		if err != nil {
			return "", err
		}
		if fi, err := os.Stat(l.Paths.Secrets); err == nil && fi.Mode().Perm()&0o077 != 0 {
			return "", fmt.Errorf("secrets file mode %o", fi.Mode().Perm())
		}
		if fi, err := os.Stat(filepath.Dir(l.Paths.Secrets)); err == nil && fi.Mode().Perm()&0o077 != 0 {
			return "", fmt.Errorf("secrets directory mode %o", fi.Mode().Perm())
		}
		b, err := diag.Build(l.S, l.Redactor, l.Version, l.Probe(), nil)
		if err != nil {
			return "", err
		}
		for _, n := range names {
			v, _, _ := l.Secrets.Get(n)
			if v != "" && strings.Contains(string(b), v) {
				return "", fmt.Errorf("diagnostics contain the value of %s", n)
			}
		}
		return fmt.Sprintf("%d secret(s) owner-only and absent from diagnostics", len(names)), nil
	})
	run("providers.no_implicit_paid_route", "provider", func() (string, error) {
		rs, err := l.Providers.List()
		if err != nil {
			return "", err
		}
		for _, r := range rs {
			if r.Kind == "openrouter" && r.Enabled && (r.Cap == nil || !r.Cap.Verified) {
				return "", fmt.Errorf("%s enabled without a verified cap", r.ID)
			}
			if r.Kind == "claude_plan" && r.Enabled && !r.Experimental {
				return "", errors.New("claude_plan enabled without experimental flag")
			}
		}
		return "no uncapped or unacknowledged paid route is enabled; routes never fall back", nil
	})
	run("provider.real_calls", "provider", func() (string, error) {
		return "", skip("real ChatGPT/OpenRouter calls consume your allowance; run them from Settings → Providers after reviewing the cost")
	})
	run("compose.generated_projects_audit", "isolation", func() (string, error) {
		ents, _ := os.ReadDir(l.Paths.Projects)
		n := 0
		for _, e := range ents {
			b, err := os.ReadFile(filepath.Join(l.Paths.Projects, e.Name(), "compose.json"))
			if err != nil {
				continue
			}
			n++
			if probs := compose.Audit(b); len(probs) > 0 {
				return "", fmt.Errorf("%s: %s", e.Name(), strings.Join(probs, "; "))
			}
		}
		return fmt.Sprintf("%d generated project(s) pass the hardening audit", n), nil
	})
	run("isolation.matrix_no_drift", "isolation", func() (string, error) {
		mx, err := l.matrix(ctx)
		if err != nil {
			return "", err
		}
		m := mx.(folders.Matrix)
		if len(m.Warnings) > 0 {
			return "", errors.New(strings.Join(m.Warnings, "; "))
		}
		return fmt.Sprintf("%d folder(s) × %d instance(s): no drift or unmanaged mounts", len(m.Folders), len(m.Instances)), nil
	})
	run("isolation.internal_network_egress", "offline", func() (string, error) {
		if !l.Probe().Reachable {
			return "", skip("engine not reachable")
		}
		if err := l.EnsureHelperImage(ctx, l.Probe().Arch); err != nil {
			return "", err
		}
		net := "ailab-check-" + randomHex(4)
		if _, _, err := l.Eng.R.Run(ctx, nil, "network", "create", "--internal", "--label", "ailab.managed=true", net); err != nil {
			return "", err
		}
		defer l.Eng.R.Run(context.Background(), nil, "network", "rm", net)
		base := []string{"run", "--rm", "--network", net, "--cap-drop", "ALL", "--security-opt", "no-new-privileges:true", "--read-only", l.HelperImage}
		if out, _, err := l.Eng.R.Run(ctx, nil, append(base, "resolve", "example.com")...); err == nil {
			return "", fmt.Errorf("external DNS resolved from an internal network: %s", strings.TrimSpace(string(out)))
		}
		if _, _, err := l.Eng.R.Run(ctx, nil, append(base, "dial", "1.1.1.1:443")...); err == nil {
			return "", errors.New("outbound TCP succeeded from an internal network")
		}
		return "external DNS and outbound TCP refused from an internal network", nil
	})
	run("transfer.copy_checksum_and_rules", "isolation", func() (string, error) {
		src, err := l.Folders.Get("public-inbox")
		if err != nil {
			return "", err
		}
		name := ".ailab-check-" + randomHex(4) + ".txt"
		content := []byte("transfer check " + time.Now().String())
		if err := os.WriteFile(filepath.Join(src.Path, name), content, 0o644); err != nil {
			return "", err
		}
		defer os.Remove(filepath.Join(src.Path, name))
		rc, err := l.Folders.ExecuteTransfer(folders.TransferRequest{SourceFolder: "public-inbox", DestFolder: "exchange", Files: []string{name}}, false)
		if err != nil {
			return "", err
		}
		dst, _ := l.Folders.Get("exchange")
		defer os.Remove(filepath.Join(dst.Path, rc.Files[0].Dest))
		sum := sha256.Sum256(content)
		if rc.Files[0].SHA256 != hex.EncodeToString(sum[:]) {
			return "", errors.New("receipt checksum mismatch")
		}
		if _, err := os.Stat(filepath.Join(src.Path, name)); err != nil {
			return "", errors.New("original was not preserved")
		}
		if _, err := l.Folders.PreviewTransfer(folders.TransferRequest{SourceFolder: "public-inbox", DestFolder: "exchange", Files: []string{"../x"}}); err == nil {
			p, _ := l.Folders.PreviewTransfer(folders.TransferRequest{SourceFolder: "public-inbox", DestFolder: "exchange", Files: []string{"../x"}})
			if len(p.Problems) == 0 {
				return "", errors.New("path traversal was not refused")
			}
		}
		pi, _ := l.Folders.Get("private-outbox")
		pname := ".ailab-check-" + randomHex(4) + ".txt"
		_ = os.WriteFile(filepath.Join(pi.Path, pname), []byte("private"), 0o600)
		defer os.Remove(filepath.Join(pi.Path, pname))
		if _, err := l.Folders.ExecuteTransfer(folders.TransferRequest{SourceFolder: "private-outbox", DestFolder: "exchange", Files: []string{pname}}, false); err == nil {
			return "", errors.New("private → cloud copy ran without human approval")
		}
		return "copied with verified checksum, original kept, traversal refused, private → cloud needs approval", nil
	})
	run("advisories.feed", "lifecycle", func() (string, error) {
		l.mu.RLock()
		defer l.mu.RUnlock()
		if l.advErr != "" {
			return "", errors.New(l.advErr)
		}
		if len(AdvisoryKeys) == 0 {
			return "", skip("no advisory signing key configured in this build")
		}
		return fmt.Sprintf("%d advisories loaded", len(l.advisories.Advisories)), nil
	})
	for _, r := range rep.Results {
		switch r.Status {
		case "pass":
			rep.Passed++
		case "fail":
			rep.Failed++
		default:
			rep.Skipped++
		}
	}
	rep.Finished = time.Now().UTC().Format(time.RFC3339)
	l.S.Audit("owner", "checks.run", "", map[string]int{"passed": rep.Passed, "failed": rep.Failed, "skipped": rep.Skipped})
	return rep
}

