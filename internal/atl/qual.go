package atl

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/ops"
	"github.com/alexchwong/ai-trial-lab/internal/redact"
	"github.com/alexchwong/ai-trial-lab/internal/resources"
	"github.com/alexchwong/ai-trial-lab/internal/routes"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// QualCheck is one qualification check (spec v1.3 §9 owner report).
type QualCheck struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Outcome  string `json:"outcome"` // pass, fail, blocked, untested
	Observed string `json:"observed"`
	Manual   bool   `json:"manual"`
	At       string `json:"at"`
}

// QualObservation is an owner's manual observation.
type QualObservation struct {
	CheckID string `json:"check_id"`
	Outcome string `json:"outcome"`
	Note    string `json:"note"`
}

// QualReport is the single downloadable redacted JSON report. Tokens,
// private excerpts and model weights are never included.
type QualReport struct {
	Schema      string         `json:"schema"`
	GeneratedAt string         `json:"generated_at"`
	Software    map[string]any `json:"software"`
	Host        map[string]any `json:"host"`
	Workload    map[string]any `json:"workload"`
	Checks      []QualCheck    `json:"checks"`
	Summary     map[string]int `json:"summary"`
	Note        string         `json:"note"`
}

var manualChecks = map[string]string{
	"private_repair_release_controls": "Cloud repair of a private failure sends nothing until the exact payload and recipient are approved (owner observation)",
	"persistent_login":                "Subscription sign-in persists after closing and reopening ATL (owner observation)",
	"private_view_local_render":       "The private fixture renders locally in ATL's view; no app page, script or remote asset loads (owner observation)",
	"exact_copy_disclosure":           "A cloud-capable consumer received only the approved exact copy of the private fixture (owner observation)",
	"gpu_inference_owner":             "The owner ran inference on a local GGUF through ATL's own UI on the Strix and saw output (owner observation)",
}

// QualBinding ties an observation to the exact candidate and workload it
// was made on. An observation whose binding no longer matches is stale.
type QualBinding struct {
	Version        string `json:"version"`
	SourceSHA      string `json:"source_sha"`
	ManifestSHA256 string `json:"manifest_sha256"`
	Workload       string `json:"workload"` // runtime container ID of the qualified workload
}

type storedObservation struct {
	Check   QualCheck   `json:"check"`
	Binding QualBinding `json:"binding"`
}

func (l *Lab) binding() QualBinding {
	id := l.candidateIdentity()
	b := QualBinding{Version: Version, SourceSHA: SourceSHA}
	if v, ok := id["manifest_sha256"].(string); ok {
		b.ManifestSHA256 = v
	}
	if rt, _ := l.qualWorkload(); rt != nil {
		b.Workload = rt.ContainerID
	}
	return b
}

// ObserveQualification records a manual observation bound to the current
// candidate and workload.
func (l *Lab) ObserveQualification(b QualObservation) (any, error) {
	if _, ok := manualChecks[b.CheckID]; !ok {
		return nil, &apiError{Code: "not_found", Reason: "unknown manual check", HTTP: 404}
	}
	if b.Outcome != "pass" && b.Outcome != "fail" {
		return nil, &apiError{Code: "malformed", Reason: "outcome must be pass or fail", HTTP: 400}
	}
	c := QualCheck{ID: b.CheckID, Title: manualChecks[b.CheckID], Outcome: b.Outcome, Observed: "owner: " + redact.String(clip(b.Note, 500)), Manual: true, At: store.Now()}
	j, _ := json.Marshal(storedObservation{Check: c, Binding: l.binding()})
	return c, l.S.SetSetting("qual.manual."+b.CheckID, string(j), -1)
}

// candidateIdentity reads the shipped MANIFEST.json next to the executable
// (its digest binds every file hash) and, if the downloaded archive is
// still beside the install folder, that archive's SHA-256.
func (l *Lab) candidateIdentity() map[string]any {
	out := map[string]any{"manifest_sha256": nil, "archive_sha256": nil, "archive_note": "archive not found beside the install folder"}
	exe, err := os.Executable()
	if err != nil {
		return out
	}
	dir := filepath.Dir(exe)
	if b, err := os.ReadFile(filepath.Join(dir, "MANIFEST.json")); err == nil {
		sum := sha256.Sum256(b)
		out["manifest_sha256"] = hex.EncodeToString(sum[:])
		var man map[string]any
		if json.Unmarshal(b, &man) == nil {
			out["manifest_commit"] = man["source_commit"]
			out["manifest_kind"] = man["kind"]
		}
	} else {
		out["manifest_note"] = "MANIFEST.json not found next to the supervisor (development build)"
	}
	matches, _ := filepath.Glob(filepath.Join(filepath.Dir(dir), filepath.Base(dir)+"*.zip"))
	if len(matches) == 1 {
		if f, err := os.Open(matches[0]); err == nil {
			h := sha256.New()
			if _, err := io.Copy(h, f); err == nil {
				out["archive_sha256"] = hex.EncodeToString(h.Sum(nil))
				out["archive_name"] = filepath.Base(matches[0])
				delete(out, "archive_note")
			}
			f.Close()
		}
	}
	return out
}

// qualWorkload returns the ready managed llama.cpp runtime, if any.
func (l *Lab) qualWorkload() (*ops.Runtime, string) {
	apps, _ := l.S.DB.Query("SELECT id, name, runtime_json FROM app WHERE management_kind='managed' AND state='ready'")
	for _, a := range apps {
		if strings.Contains(strings.ToLower(a.Str("name")), "llama") {
			var rt ops.Runtime
			if json.Unmarshal([]byte(a.Str("runtime_json")), &rt) == nil {
				return &rt, a.Str("id")
			}
		}
	}
	return nil, ""
}

// RunQualification gathers observations and stores the report.
func (l *Lab) RunQualification(ctx context.Context) (*QualReport, error) {
	now := func() string { return store.Now() }
	rep := &QualReport{Schema: "atl.qualification/1", GeneratedAt: now(), Summary: map[string]int{},
		Note: "Redacted. Contains no tokens, private excerpts or model weights. Manual observations are labelled manual."}
	pr := l.Eng.Probe(ctx)
	rec := l.bootRecord()
	rep.Software = map[string]any{"atl_version": Version, "candidate_sha": SourceSHA, "candidate": l.candidateIdentity(),
		"openclaw": rec, "openclaw_lock_qualified": l.OC.Lock.Qualified}
	bind := l.binding()
	rep.Host = map[string]any{"os": runtime.GOOS, "arch": runtime.GOARCH, "kernel": firstLine(cmdOut("uname", "-r")),
		"engine": pr.ServerVersion, "engine_os": pr.OS, "engine_local": pr.Local, "driver": gpuDriver(), "devices": deviceList(l.Reg)}
	add := func(id, title, outcome, observed string) {
		rep.Checks = append(rep.Checks, QualCheck{ID: id, Title: title, Outcome: outcome, Observed: redact.String(clip(observed, 800)), At: now()})
	}
	if pr.Reachable && pr.Local {
		add("engine_ready", "Local Docker Engine reachable and supported", "pass", "engine "+pr.ServerVersion)
	} else {
		add("engine_ready", "Local Docker Engine reachable and supported", "fail", strings.Join(pr.Problems, "; "))
	}
	switch {
	case rec == nil:
		add("openclaw_bootstrap", "OpenClaw bootstrapped by digest", "blocked", "not bootstrapped")
	case !rec.LockQualified:
		add("openclaw_bootstrap", "OpenClaw bootstrapped by digest", "blocked", "running "+rec.Image+" but the distributed lock is unqualified")
	default:
		add("openclaw_bootstrap", "OpenClaw bootstrapped by digest", "pass", rec.Image+" "+rec.Version)
	}
	// Installer and personal separation, observed on the engine.
	inst, pers := installer.InstanceFor(installer.Installer), installer.InstanceFor(installer.Personal)
	if cs, err := l.Eng.Inspect(ctx, inst.Container, pers.Container); err == nil && len(cs) == 2 {
		shared := false
		for _, a := range cs[0].Mounts {
			for _, b := range cs[1].Mounts {
				if a.Name != "" && a.Name == b.Name {
					shared = true
				}
			}
		}
		netShared := strings.Join(cs[0].Networks, ",") == strings.Join(cs[1].Networks, ",")
		if !shared && !netShared {
			add("installer_personal_separation", "Distinct installer and personal state, identity and network", "pass", fmt.Sprintf("%v vs %v", cs[0].Networks, cs[1].Networks))
		} else {
			add("installer_personal_separation", "Distinct installer and personal state, identity and network", "fail", "shared volume or network observed")
		}
	} else {
		add("installer_personal_separation", "Distinct installer and personal state, identity and network", "blocked", "instances not observed")
	}
	// Routes.
	rs, _ := l.Routes.List()
	verified := []string{}
	for _, r := range rs {
		if r.Connection == routes.Verified {
			verified = append(verified, r.Kind+":"+r.Model)
		}
	}
	if len(verified) > 0 {
		add("installer_route_functional", "Selected route passed preflight and a functional call", "pass", strings.Join(verified, ", "))
	} else {
		add("installer_route_functional", "Selected route passed preflight and a functional call", "untested", "no verified route")
	}
	// Exercise the real preflight on a configured Claude subscription route.
	billingTitle := "Indeterminate subscription billing is rejected under a known-billing policy"
	exercised := false
	for _, r := range rs {
		if r.Kind != routes.Claude {
			continue
		}
		exercised = true
		pf := l.Routes.Check(r.ID, "installer", true, false)
		if !pf.OK && strings.Contains(strings.Join(pf.Reasons, ";"), "billing basis is indeterminate") {
			add("unknown_subscription_billing_rejected", billingTitle, "pass", "preflight on route "+r.ID+" refused: "+strings.Join(pf.Reasons, "; "))
		} else {
			add("unknown_subscription_billing_rejected", billingTitle, "fail", "preflight on route "+r.ID+" did not refuse indeterminate billing")
		}
		break
	}
	if !exercised {
		add("unknown_subscription_billing_rejected", billingTitle, "untested", "add a Claude subscription route in Settings to exercise this check")
	}
	// Workload (llama.cpp on the Strix).
	work := map[string]any{}
	apps, _ := l.S.DB.Query("SELECT id, name, runtime_json, private FROM app WHERE management_kind='managed' AND state='ready'")
	llama, llamaApp := l.qualWorkload()
	if llama == nil {
		add("llama_cpp_ready", "llama.cpp set up by ATL and verified", "untested", "no ready managed app named llama.cpp")
		add("gpu_work_evidence", "Runtime evidence of GPU work (Strix device and nonzero offloaded layers)", "untested", "no llama.cpp runtime")
	} else {
		work["app_id"], work["image"], work["devices"] = llamaApp, llama.ImageRef, llama.Devices
		add("llama_cpp_ready", "llama.cpp set up by ATL and verified", "pass", llama.ImageRef)
		logs, _ := l.Eng.Logs(ctx, llama.ContainerID, 2000)
		dev, layers, total, build := parseLlamaLogs(logs)
		work["llama_cpp_build"], work["vulkan_device"], work["layers_offloaded"] = build, dev, fmt.Sprintf("%d/%d", layers, total)
		if v, _, _ := l.S.GetSetting("qual.last_private_inference"); v != "" {
			work["last_inference"] = json.RawMessage(v)
		}
		switch {
		case dev != "" && layers > 0 && len(llama.Devices) > 0:
			add("gpu_work_evidence", "Runtime evidence of GPU work (Strix device and nonzero offloaded layers)", "pass", fmt.Sprintf("device %q, %d/%d layers offloaded", dev, layers, total))
		case len(llama.Devices) == 0:
			add("gpu_work_evidence", "Runtime evidence of GPU work (Strix device and nonzero offloaded layers)", "fail", "CPU-only runtime (no device grant): blocks release")
		default:
			add("gpu_work_evidence", "Runtime evidence of GPU work (Strix device and nonzero offloaded layers)", "fail", "no Vulkan device or offloaded layers in the server log")
		}
		if out, code, err := l.SB.Probe(ctx, llamaApp, []string{"dial", "--timeout", "5", "1.1.1.1:443"}); err == nil {
			if code != 0 {
				add("offline_denial", "Private runtime cannot reach the internet", "pass", "direct dial refused: "+out)
			} else {
				add("offline_denial", "Private runtime cannot reach the internet", "fail", "direct dial succeeded")
			}
		} else {
			add("offline_denial", "Private runtime cannot reach the internet", "blocked", err.Error())
		}
	}
	rep.Workload = work
	// Secrets and sibling private state are never mounted.
	bad := []string{}
	for _, a := range apps {
		var rt ops.Runtime
		if json.Unmarshal([]byte(a.Str("runtime_json")), &rt) != nil {
			continue
		}
		cs, err := l.Eng.Inspect(ctx, rt.ContainerID)
		if err != nil || len(cs) != 1 {
			bad = append(bad, a.Str("id")+": not observable")
			continue
		}
		for _, m := range cs[0].Mounts {
			if resources.Overlaps(m.Source, l.Paths.Config) {
				bad = append(bad, a.Str("id")+" mounts ATL state")
			}
			if m.Type == "volume" && !strings.HasPrefix(m.Name, "atl_"+a.Str("id")+"_") {
				bad = append(bad, a.Str("id")+" mounts volume "+m.Name)
			}
		}
		if a.Int("private") == 1 && len(rt.Allow) > 0 {
			bad = append(bad, a.Str("id")+" is private but has egress")
		}
	}
	if len(apps) == 0 {
		add("secrets_and_sibling_state_denied", "No app can reach ATL secrets or another app's private state", "untested", "no running managed apps")
	} else if len(bad) == 0 {
		add("secrets_and_sibling_state_denied", "No app can reach ATL secrets or another app's private state", "pass", fmt.Sprintf("%d runtime(s) observed", len(apps)))
	} else {
		add("secrets_and_sibling_state_denied", "No app can reach ATL secrets or another app's private state", "fail", strings.Join(bad, "; "))
	}
	// Manual observations.
	ids := make([]string, 0, len(manualChecks))
	for id := range manualChecks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if v, _, _ := l.S.GetSetting("qual.manual." + id); v != "" {
			var so storedObservation
			if json.Unmarshal([]byte(v), &so) == nil && so.Check.ID == id {
				if so.Binding == bind {
					rep.Checks = append(rep.Checks, so.Check)
				} else {
					rep.Checks = append(rep.Checks, QualCheck{ID: id, Title: manualChecks[id], Outcome: "untested", Manual: true, At: now(),
						Observed: "earlier observation was made on a different candidate or workload; observe again"})
				}
				continue
			}
		}
		rep.Checks = append(rep.Checks, QualCheck{ID: id, Title: manualChecks[id], Outcome: "untested", Manual: true, At: now()})
	}
	for _, c := range rep.Checks {
		rep.Summary[c.Outcome]++
	}
	b, _ := json.Marshal(rep)
	return rep, l.S.SetSetting("qual.report", string(b), -1)
}

// QualificationReport returns the latest report.
func (l *Lab) QualificationReport() (any, error) {
	v, _, _ := l.S.GetSetting("qual.report")
	if v == "" {
		return nil, &apiError{Code: "not_found", Reason: "run qualification first", HTTP: 404}
	}
	return json.RawMessage(v), nil
}

var (
	offloadRe = regexp.MustCompile(`offloaded (\d+)/(\d+) layers to GPU`)
	vulkanRe  = regexp.MustCompile(`ggml_vulkan: \d+ = ([^|\n]+)`)
	buildRe   = regexp.MustCompile(`build: (\d+ \([0-9a-f]+\))`)
)

func parseLlamaLogs(s string) (dev string, layers, total int, build string) {
	if m := vulkanRe.FindStringSubmatch(s); m != nil {
		dev = strings.TrimSpace(m[1])
	}
	if m := offloadRe.FindStringSubmatch(s); m != nil {
		fmt.Sscan(m[1], &layers)
		fmt.Sscan(m[2], &total)
	}
	if m := buildRe.FindStringSubmatch(s); m != nil {
		build = m[1]
	}
	return
}

func deviceList(r *resources.Registry) []string {
	ds, _ := r.List("device")
	var out []string
	for _, d := range ds {
		out = append(out, d.Location)
	}
	return out
}

func gpuDriver() string {
	if b, err := os.ReadFile("/sys/module/amdgpu/version"); err == nil {
		return "amdgpu " + strings.TrimSpace(string(b))
	}
	if _, err := os.Stat("/sys/module/amdgpu"); err == nil {
		return "amdgpu (in-kernel)"
	}
	return "unknown"
}

func cmdOut(name string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b, _ := exec.CommandContext(ctx, name, args...).Output()
	return string(b)
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// Diagnostics is the redacted diagnostic export: versions, engine probe,
// operation summaries with failing steps and redacted errors. It never
// contains private logs, prompts, excerpts, outputs or credentials.
func (l *Lab) Diagnostics(ctx context.Context) map[string]any {
	opsList, _ := l.Ops.List("", 50)
	var summ []map[string]any
	for _, o := range opsList {
		m := map[string]any{"id": o.ID, "app": o.AppID, "action": o.Action, "state": o.State, "step": o.CurrentStep, "updated_at": o.UpdatedAt}
		if o.Error != nil {
			m["error"] = map[string]any{"code": o.Error.Code, "reason": redact.String(o.Error.Reason)}
		}
		if steps, err := l.S.DB.Query("SELECT step_id, action, state, exit_status, error FROM operation_step WHERE operation_id=? AND state='failed'", o.ID); err == nil {
			var fs []map[string]any
			for _, s := range steps {
				fs = append(fs, map[string]any{"step": s.Str("step_id"), "action": s.Str("action"), "exit": s["exit_status"], "error": redact.String(s.Str("error"))})
			}
			m["failed_steps"] = fs
		}
		summ = append(summ, m)
	}
	rs, _ := l.Routes.List()
	var rv []map[string]any
	for _, r := range rs {
		rv = append(rv, map[string]any{"kind": r.Kind, "model": r.Model, "enabled": r.Enabled, "connection": r.Connection, "quota_state": r.QuotaState})
	}
	return map[string]any{"schema": "atl.diagnostics/1", "generated_at": store.Now(), "version": Version, "source_sha": SourceSHA,
		"platform": Platform(), "engine": l.Probe(), "openclaw": l.bootRecord(), "routes": rv, "operations": summ,
		"labels": []string{engine.LabelManaged, engine.LabelApp}, "networks": []string{sandbox.EgressNetwork, sandbox.EdgeNetwork},
		"excluded": "private logs, prompts, excerpts, outputs and credentials"}
}
