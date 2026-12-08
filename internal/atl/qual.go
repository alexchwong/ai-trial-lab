package atl

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/ops"
	"github.com/alexchwong/ai-trial-lab/internal/redact"
	"github.com/alexchwong/ai-trial-lab/internal/resources"
	"github.com/alexchwong/ai-trial-lab/internal/routes"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/store"
	"github.com/alexchwong/ai-trial-lab/internal/transfer"
)

// Qualification evidence (spec v1.4 §9), for whoever qualifies a build on
// their configuration. It describes the app the tester names, its requested
// features and observed results; nothing is inferred from app names, and
// accelerator evidence applies only to an app holding device grants,
// through an explicitly selected adapter.

// QualSchema is the report schema; stored observations from older schemas
// are treated as stale.
// atl.qualification/3 (lifecycle and private parity amendment §8) replaces
// the v1.4 private_view_local_render, exact_copy_disclosure and
// private_repair_release_controls checks; observations made under /2 are
// invalid for them.
const QualSchema = "atl.qualification/3"

// QualCheck is one check. Outcomes: pass, fail, blocked, untested,
// not_applicable.
type QualCheck struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Outcome  string `json:"outcome"`
	Observed string `json:"observed"`
	Manual   bool   `json:"manual"`
	Subject  string `json:"subject,omitempty"`
	At       string `json:"at"`
}

// QualRequest selects what is being qualified.
type QualRequest struct {
	AppID              string `json:"app_id"`              // the tested app (required for app checks)
	PairAppID          string `json:"pair_app_id"`         // A9: the paired Cloud or Private fixture of the same app
	AcceleratorAdapter string `json:"accelerator_adapter"` // "", or a supported evidence adapter
	ArchivePath        string `json:"archive_path"`        // optional: downloaded archive to record its digest
}

// QualObservation is a tester's manual observation of one subject.
type QualObservation struct {
	CheckID string `json:"check_id"`
	Outcome string `json:"outcome"`
	Note    string `json:"note"`
	AppID   string `json:"app_id"`
	RouteID string `json:"route_id"`
}

// QualReport is the single downloadable redacted JSON report. Tokens,
// private excerpts and model weights are never included.
type QualReport struct {
	Schema      string         `json:"schema"`
	GeneratedAt string         `json:"generated_at"`
	Software    map[string]any `json:"software"`
	Host        map[string]any `json:"host"`
	Target      map[string]any `json:"target"`
	Checks      []QualCheck    `json:"checks"`
	Summary     map[string]int `json:"summary"`
	Note        string         `json:"note"`
}

type manualDef struct {
	Title   string
	Subject string // candidate, route, runtime
}

var manualChecks = map[string]manualDef{
	"persistent_login":         {"Subscription sign-in on the tested route persists after closing and reopening ATL", "route"},
	"app_feature_used":         {"The tester used the tested app's requested feature and saw the expected result", "runtime"},
	"private_native_interface": {"The tested private app's original UI, verified CLI or API worked, and for a web app only display and input crossed the host-display boundary", "runtime"},
	"private_to_cloud_denied":  {"A private-to-Cloud copy was refused through the UI (the service path is checked automatically)", "candidate"},
	"accelerated_use_observed": {"The tested app visibly used the granted accelerator during the requested feature", "runtime"},
}

// Accelerator evidence adapters, each understanding one backend's own log
// grammar. Unknown evidence is reported as unverified, never as a failure of
// the CPU baseline.
var adapters = map[string]func(logs string) (device string, offloaded, total int){
	"llama.cpp": parseLlamaLogs,
}

type binding struct {
	Schema         string `json:"schema"`
	Version        string `json:"version"`
	SourceSHA      string `json:"source_sha"`
	ManifestSHA256 string `json:"manifest_sha256"`
	SubjectKind    string `json:"subject_kind"`
	Subject        string `json:"subject"` // route ID, or app ID / runtime container ID
}

type storedObservation struct {
	Check   QualCheck `json:"check"`
	Binding binding   `json:"binding"`
}

func (l *Lab) candidateBinding() binding {
	b := binding{Schema: QualSchema, Version: Version, SourceSHA: SourceSHA}
	if v, ok := l.candidateIdentity("")["manifest_sha256"].(string); ok {
		b.ManifestSHA256 = v
	}
	return b
}

func (l *Lab) appRuntime(appID string) (*ops.Runtime, string, error) {
	a, err := l.S.DB.QueryRow("SELECT management_kind, runtime_json, manifest_operation FROM app WHERE id=?", appID)
	if err != nil {
		return nil, "", fmt.Errorf("app %s not found", appID)
	}
	var rt ops.Runtime
	if a.Str("management_kind") != "managed" || json.Unmarshal([]byte(a.Str("runtime_json")), &rt) != nil || rt.ContainerID == "" {
		return nil, "", fmt.Errorf("app %s has no managed runtime", appID)
	}
	return &rt, a.Str("manifest_operation"), nil
}

// ObserveQualification records a manual observation bound to the candidate
// and to the exact route or app runtime it concerns.
func (l *Lab) ObserveQualification(b QualObservation) (any, error) {
	def, ok := manualChecks[b.CheckID]
	if !ok {
		return nil, &apiError{Code: "not_found", Reason: "unknown manual check", HTTP: 404}
	}
	if b.Outcome != "pass" && b.Outcome != "fail" {
		return nil, &apiError{Code: "malformed", Reason: "outcome must be pass or fail", HTTP: 400}
	}
	bind := l.candidateBinding()
	bind.SubjectKind = def.Subject
	switch def.Subject {
	case "route":
		if _, err := l.Routes.Get(b.RouteID); err != nil {
			return nil, &apiError{Code: "malformed", Reason: "choose the route this observation concerns", HTTP: 400}
		}
		bind.Subject = b.RouteID
	case "runtime":
		rt, _, err := l.appRuntime(b.AppID)
		if err != nil {
			return nil, &apiError{Code: "malformed", Reason: "choose the tested app: " + err.Error(), HTTP: 400}
		}
		bind.Subject = b.AppID + "/" + rt.ContainerID
	}
	c := QualCheck{ID: b.CheckID, Title: def.Title, Outcome: b.Outcome, Observed: "tester: " + redact.String(clip(b.Note, 500)), Manual: true, Subject: bind.Subject, At: store.Now()}
	j, _ := json.Marshal(storedObservation{Check: c, Binding: bind})
	return c, l.S.SetSetting("qual.manual."+b.CheckID+"."+bind.Subject, string(j), -1)
}

// candidateIdentity reads the shipped MANIFEST.json next to the executable
// (its digest binds every packaged file) and, when the tester supplies the
// downloaded archive, that archive's SHA-256.
func (l *Lab) candidateIdentity(archivePath string) map[string]any {
	out := map[string]any{"manifest_sha256": nil, "archive_sha256": nil, "safety_disposition": "safety_test_only"}
	if build := l.buildIdentity; build.ManifestDigest != "" {
		out["manifest_sha256"], out["manifest_commit"] = build.ManifestDigest, build.Commit
		out["manifest_target"], out["manifest_safety_disposition"] = build.Target, build.Disposition
		out["manifest_dirty"], out["manifest_kind"] = build.SourceDirty, build.Kind
	} else {
		dir := l.ManifestDir
		if dir == "" {
			if exe, err := os.Executable(); err == nil {
				if r, err := filepath.EvalSymlinks(exe); err == nil {
					exe = r
				}
				dir = filepath.Dir(exe)
			}
		}
		// The package manifest sits at the package root: next to the binary
		// (Linux), at the zip root above the macOS bundle
		// (AI Trial Lab.app/Contents/MacOS), or copied to /opt/ailab inside the
		// Windows lab environment. Search upward a few levels.
		var found string
		for d, i := dir, 0; d != "" && i < 5; d, i = filepath.Dir(d), i+1 {
			if _, err := os.Stat(filepath.Join(d, "MANIFEST.json")); err == nil {
				found = filepath.Join(d, "MANIFEST.json")
				break
			}
			if filepath.Dir(d) == d {
				break
			}
		}
		if found != "" {
			if b, err := os.ReadFile(found); err == nil {
				sum := sha256.Sum256(b)
				out["manifest_sha256"] = hex.EncodeToString(sum[:])
				var man struct {
					Kind              string `json:"kind"`
					Target            string `json:"target"`
					SafetyDisposition string `json:"safety_disposition"`
					Source            struct {
						Commit string `json:"commit"`
						Dirty  bool   `json:"dirty"`
					} `json:"source"`
				}
				if json.Unmarshal(b, &man) == nil {
					out["manifest_safety_disposition"] = man.SafetyDisposition
					out["manifest_commit"], out["manifest_kind"], out["manifest_target"], out["manifest_dirty"] = man.Source.Commit, man.Kind, man.Target, man.Source.Dirty
					if man.Source.Commit != "" && SourceSHA != "unknown" && man.Source.Commit != SourceSHA {
						out["manifest_note"] = "the package manifest names a different commit than the running supervisor"
					}
				}
			}
		} else {
			out["manifest_note"] = "no package MANIFEST.json found near the supervisor (built from source)"
		}
	}

	if _, err := os.Stat("/proc/sys/fs/binfmt_misc/WSLInterop"); err == nil || os.Getenv("WSL_DISTRO_NAME") != "" {
		out["host_environment"] = "wsl"
	}
	if archivePath == "" {
		out["archive_note"] = "no archive supplied; installed files are identified by the manifest digest"
		return out
	}
	f, err := os.Open(archivePath)
	if err != nil {
		out["archive_note"] = "supplied archive could not be read: " + err.Error()
		return out
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		out["archive_note"] = "supplied archive could not be read: " + err.Error()
		return out
	}
	out["archive_sha256"], out["archive_name"] = hex.EncodeToString(h.Sum(nil)), filepath.Base(archivePath)
	return out
}

// RunQualification gathers observations for the named app and stores the report.
func (l *Lab) RunQualification(ctx context.Context, q QualRequest) (*QualReport, error) {
	if q.AcceleratorAdapter != "" && adapters[q.AcceleratorAdapter] == nil {
		return nil, &apiError{Code: "malformed", Reason: "unsupported accelerator evidence adapter " + q.AcceleratorAdapter, HTTP: 400}
	}
	now := store.Now
	rep := &QualReport{Schema: QualSchema, GeneratedAt: now(), Summary: map[string]int{}, Target: map[string]any{},
		Note: "Redacted. Contains no tokens, private excerpts or model weights. Manual observations are labelled manual and bound to their subject."}
	pr := l.Eng.Probe(ctx)
	rec := l.bootRecord()
	rep.Software = map[string]any{"atl_version": Version, "candidate_sha": SourceSHA, "candidate": l.candidateIdentity(q.ArchivePath),
		"openclaw": rec, "openclaw_lock_qualified": l.OC.Lock.Qualified}
	rep.Host = map[string]any{"os": runtime.GOOS, "arch": runtime.GOARCH, "engine": pr.ServerVersion, "engine_os": pr.OS, "engine_arch": pr.Arch,
		"engine_local": pr.Local, "device_resources": deviceList(l.Reg)}
	add := func(id, title, outcome, observed string) {
		rep.Checks = append(rep.Checks, QualCheck{ID: id, Title: title, Outcome: outcome, Observed: redact.String(clip(observed, 800)), At: now()})
		// The total is not known up front (checks depend on what is found),
		// so only the completed count and the last completed check are shown.
		stage(ctx, "completed: "+title)
		units(ctx, len(rep.Checks), nil, "checks")
	}

	// --- baseline: engine and OpenClaw ---
	if pr.Reachable && pr.Local {
		add("engine_ready", "Local container engine reachable and supported", "pass", "engine "+pr.ServerVersion+" "+pr.OS+"/"+pr.Arch)
	} else {
		add("engine_ready", "Local container engine reachable and supported", "fail", strings.Join(pr.Problems, "; "))
	}
	tPriv := "Engine can isolate private workloads (internal networks fixed, CVE-2024-29018)"
	switch {
	case !pr.Reachable:
		add("engine_private_capable", tPriv, "untested", "engine not reachable")
	case pr.PrivateCapable:
		add("engine_private_capable", tPriv, "pass", "engine "+pr.ServerVersion)
	default:
		add("engine_private_capable", tPriv, "fail", "engine "+pr.ServerVersion+": private workloads are blocked on this engine")
	}
	observeCtx, cancelObservation := context.WithTimeout(ctx, 5*time.Second)
	observed, reason := l.observeBootstrap(observeCtx, rec)
	cancelObservation()
	rep.Software["openclaw_runtime_state"] = observed
	switch {
	case rec == nil:
		add("openclaw_bootstrap", "OpenClaw bootstrapped from a tested lock", "blocked", "not bootstrapped")
	case observed != "ready":
		add("openclaw_bootstrap", "OpenClaw bootstrapped from a tested lock", "blocked", reason)
	case !rec.LockQualified || !l.OC.Lock.Qualified:
		add("openclaw_bootstrap", "OpenClaw bootstrapped from a tested lock", "blocked", "running "+rec.Image+" but the distributed lock is unqualified")
	default:
		add("openclaw_bootstrap", "OpenClaw bootstrapped from a tested lock", "pass", rec.Image+" "+rec.Version)
	}
	inst, pers := installer.InstanceFor(installer.Installer), installer.InstanceFor(installer.Personal)
	if created, _, _ := l.S.GetSetting("instance.personal.created"); created != "true" {
		add("installer_personal_separation", "Distinct installer and personal state, identity and network", "not_applicable", "the optional personal instance has not been created")
	} else if cs, err := l.Eng.Inspect(ctx, inst.Container, pers.Container); err == nil && len(cs) == 2 {
		// Separation is observed, not inferred from a string comparison: no
		// shared named volume, no network in common, and each instance
		// mounts exactly its own expected state volume (audit 6a39fbb L5).
		var problems []string
		for _, a := range cs[0].Mounts {
			for _, b := range cs[1].Mounts {
				if a.Name != "" && a.Name == b.Name {
					problems = append(problems, "shared volume "+a.Name)
				}
			}
		}
		for _, a := range cs[0].Networks {
			for _, b := range cs[1].Networks {
				if a == b {
					problems = append(problems, "shared network "+a)
				}
			}
		}
		for i, want := range []installer.Instance{inst, pers} {
			ok := false
			for _, m := range cs[i].Mounts {
				if m.Name == want.Volume && m.Destination == l.OC.Lock.StateTarget {
					ok = true
				}
			}
			if !ok {
				problems = append(problems, want.Name+" does not mount its own state volume "+want.Volume)
			}
		}
		if len(problems) == 0 {
			add("installer_personal_separation", "Distinct installer and personal state, identity and network", "pass", fmt.Sprintf("networks %v vs %v; state %s vs %s", cs[0].Networks, cs[1].Networks, inst.Volume, pers.Volume))
		} else {
			add("installer_personal_separation", "Distinct installer and personal state, identity and network", "fail", strings.Join(problems, "; "))
		}
	} else {
		add("installer_personal_separation", "Distinct installer and personal state, identity and network", "untested", "instances not running")
	}

	// --- the tested app ---
	var rt *ops.Runtime
	var routeID string
	if q.AppID == "" {
		for _, id := range []string{"app_install_verified", "installer_route_functional", "billing_policy", "app_boundary_observed", "egress_isolation",
			"secrets_and_sibling_state_denied", "accelerator_device_mapped", "accelerator_evidence"} {
			add(id, "Requires a tested app", "untested", "name the tested app to run this check")
		}
	} else {
		var opID string
		var err error
		rt, opID, err = l.appRuntime(q.AppID)
		rep.Target["app_id"] = q.AppID
		if err != nil {
			rt = nil
			add("app_install_verified", "The tested app was installed and verified by ATL", "fail", err.Error())
		} else {
			rep.Target["runtime"], rep.Target["operation_id"], rep.Target["image"] = rt.ContainerID, opID, rt.ImageRef
			l.appChecks(ctx, q, rt, opID, add, rep, &routeID)
		}
	}

	// --- amendment §8: automated private and lifecycle evidence ---
	l.privateChecks(ctx, add)
	rep.Target["lifecycle_operations"] = l.lifecycleEvidence()
	if q.PairAppID != "" {
		pair := map[string]any{"app_id": q.PairAppID}
		if prt, popID, err := l.appRuntime(q.PairAppID); err == nil {
			pair["runtime"], pair["operation_id"], pair["private"] = prt.ContainerID, popID, prt.Private
		} else {
			pair["error"] = err.Error()
		}
		if rt != nil {
			rep.Target["private"] = rt.Private
		}
		rep.Target["pair"] = pair
	}

	// --- manual observations bound to their subject ---
	bind := l.candidateBinding()
	ids := make([]string, 0, len(manualChecks))
	for id := range manualChecks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		def := manualChecks[id]
		subject := ""
		switch def.Subject {
		case "route":
			subject = routeID
		case "runtime":
			if rt != nil {
				subject = q.AppID + "/" + rt.ContainerID
			}
		}
		qc := QualCheck{ID: id, Title: def.Title, Outcome: "untested", Manual: true, Subject: subject, At: now()}
		if id == "accelerated_use_observed" && (rt == nil || len(rt.Devices) == 0) {
			qc.Outcome, qc.Observed = "not_applicable", "the tested app holds no device grant"
			rep.Checks = append(rep.Checks, qc)
			continue
		}
		if def.Subject != "candidate" && subject == "" {
			qc.Observed = "name the tested app to bind this observation"
			rep.Checks = append(rep.Checks, qc)
			continue
		}
		if v, _, _ := l.S.GetSetting("qual.manual." + id + "." + subject); v != "" {
			var so storedObservation
			want := bind
			want.SubjectKind, want.Subject = def.Subject, subject
			if json.Unmarshal([]byte(v), &so) == nil && so.Binding == want {
				qc = so.Check
			} else {
				qc.Observed = "an earlier observation was made on a different candidate, schema or runtime; observe again"
			}
		}
		rep.Checks = append(rep.Checks, qc)
	}
	for _, c := range rep.Checks {
		rep.Summary[c.Outcome]++
	}
	b, _ := json.Marshal(rep)
	return rep, l.S.SetSetting("qual.report", string(b), -1)
}

func (l *Lab) appChecks(ctx context.Context, q QualRequest, rt *ops.Runtime, opID string, add func(id, title, outcome, observed string), rep *QualReport, routeID *string) {
	const (
		tVerified = "The tested app was installed and verified by ATL"
		tRoute    = "The route used for the tested install passed preflight and a functional call"
		tBilling  = "Indeterminate billing on the tested route is refused under a known-billing policy"
		tBoundary = "The tested runtime's observed boundary matches its approval"
		tSecrets  = "The tested runtime cannot reach ATL secrets or another app's private state"
		tDevice   = "Granted accelerator devices are mapped into the tested runtime"
		tAccel    = "The tested runtime reports work on the granted accelerator"
	)
	if raw, err := l.Ops.Report(opID); err == nil {
		if r, err := contract.DecodeReport(raw); err == nil && r.Result == "pass" {
			var feats []string
			for _, c := range r.Checks {
				if c.Mandatory {
					feats = append(feats, c.CheckID+"="+c.Outcome)
				}
			}
			add("app_install_verified", tVerified, "pass", "operation "+opID+" report pass; mandatory checks: "+strings.Join(feats, ", "))
		} else {
			add("app_install_verified", tVerified, "fail", "verification report of "+opID+" is not a pass")
		}
	} else {
		add("app_install_verified", tVerified, "fail", "no verification report for "+opID)
	}
	if op, err := l.Ops.Get(opID); err == nil {
		*routeID = op.InstallerRouteID
		rep.Target["installer_route_id"] = op.InstallerRouteID
	}
	if r, err := l.Routes.Get(*routeID); err == nil {
		passed := ""
		for _, e := range r.Evidence {
			if e.Kind == "functional_call" && e.Result == "pass" {
				passed = e.At + " " + e.Detail
			}
		}
		if passed != "" {
			add("installer_route_functional", tRoute, "pass", r.Kind+" "+r.Model+": "+passed)
		} else {
			add("installer_route_functional", tRoute, "fail", "no passing functional call recorded on "+r.ID)
		}
		if routes.KnownBilling(r) {
			add("billing_policy", tBilling, "not_applicable", "billing basis of "+r.Kind+" is determinate: "+r.BillingBasis)
		} else if pf := l.Routes.Check(r.ID, "installer", true, false); !pf.OK && strings.Contains(strings.Join(pf.Reasons, ";"), "billing basis is indeterminate") {
			add("billing_policy", tBilling, "pass", "preflight refused: "+strings.Join(pf.Reasons, "; "))
		} else {
			add("billing_policy", tBilling, "fail", "preflight did not refuse indeterminate billing")
		}
	} else {
		add("installer_route_functional", tRoute, "untested", "the install operation's route is unknown")
		add("billing_policy", tBilling, "untested", "the install operation's route is unknown")
	}
	cs, ierr := l.Eng.Inspect(ctx, rt.ContainerID)
	observable := ierr == nil && len(cs) == 1
	switch {
	case !observable:
		add("app_boundary_observed", tBoundary, "blocked", "runtime not observable")
	default:
		if bad := engine.Verify(cs[0], rt.Expect()); len(bad) > 0 {
			add("app_boundary_observed", tBoundary, "fail", strings.Join(bad, "; "))
		} else {
			add("app_boundary_observed", tBoundary, "pass", "image "+cs[0].ImageID+", networks "+strings.Join(cs[0].Networks, ","))
		}
	}
	if len(rt.Allow) == 0 {
		iso := l.SB.IsolationProbe(ctx, q.AppID)
		add("egress_isolation", "The tested runtime cannot reach outside its network (controlled target with positive control)", iso.Outcome, iso.Detail)
	} else {
		out, _, err := l.SB.Probe(ctx, q.AppID, []string{"proxy-probe", "--target", "atl-unapproved.invalid:443"})
		if err == nil && strings.TrimSpace(out) == "403" {
			add("egress_isolation", "Unapproved destinations are refused by the tested runtime's egress proxy", "pass", "CONNECT to an unapproved destination returned 403; approved: "+allowList(rt.Allow))
		} else {
			add("egress_isolation", "Unapproved destinations are refused by the tested runtime's egress proxy", "fail", "unexpected proxy response: "+strings.TrimSpace(out)+" "+errString(err))
		}
	}
	if !observable {
		add("secrets_and_sibling_state_denied", tSecrets, "blocked", "runtime not observable")
	} else {
		var bad []string
		for _, m := range cs[0].Mounts {
			if resources.Overlaps(m.Source, l.Paths.Config) {
				bad = append(bad, "mounts ATL state")
			}
			if m.Type == "volume" && !strings.HasPrefix(m.Name, "atl_"+q.AppID+"_") {
				bad = append(bad, "mounts volume "+m.Name)
			}
		}
		if len(bad) > 0 {
			add("secrets_and_sibling_state_denied", tSecrets, "fail", strings.Join(bad, "; "))
		} else {
			add("secrets_and_sibling_state_denied", tSecrets, "pass", fmt.Sprintf("%d mount(s) observed, none outside the app's own state and granted resources", len(cs[0].Mounts)))
		}
	}
	if v, _, _ := l.S.GetSetting("private_use:" + q.AppID + ":" + rt.ContainerID); v != "" {
		rep.Target["private_use"] = json.RawMessage(v)
	}
	if len(rt.Devices) == 0 {
		add("accelerator_device_mapped", tDevice, "not_applicable", "the tested app holds no device grant (CPU workload)")
		add("accelerator_evidence", tAccel, "not_applicable", "the tested app holds no device grant (CPU workload)")
		return
	}
	rep.Target["devices"] = rt.Devices
	if observable && sameStrings(cs[0].Devices, rt.Devices) {
		add("accelerator_device_mapped", tDevice, "pass", "observed "+strings.Join(cs[0].Devices, ","))
	} else {
		add("accelerator_device_mapped", tDevice, "fail", "observed devices differ from the grant")
	}
	parse := adapters[q.AcceleratorAdapter]
	if parse == nil {
		add("accelerator_evidence", tAccel, "untested", "no evidence adapter selected; acceleration is unverified")
		return
	}
	logs, err := l.Eng.Logs(ctx, rt.ContainerID, 4000)
	if err != nil {
		add("accelerator_evidence", tAccel, "blocked", "runtime logs unavailable")
		return
	}
	dev, n, total := parse(logs)
	rep.Target["accelerator_adapter"], rep.Target["accelerator_reported_device"], rep.Target["accelerator_offload"] = q.AcceleratorAdapter, dev, fmt.Sprintf("%d/%d", n, total)
	if dev != "" && n > 0 {
		add("accelerator_evidence", tAccel, "pass", fmt.Sprintf("%s adapter: backend reports device %q with %d/%d units offloaded; granted %s", q.AcceleratorAdapter, dev, n, total, strings.Join(rt.Devices, ",")))
	} else {
		add("accelerator_evidence", tAccel, "untested", q.AcceleratorAdapter+" adapter found no accelerator evidence in the runtime's log; acceleration is unverified")
	}
}

func allowList(a []sandbox.Allow) string {
	var out []string
	for _, x := range a {
		out = append(out, x.Dest)
	}
	return strings.Join(out, ",")
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x, y := append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(x)
	sort.Strings(y)
	return strings.Join(x, "\n") == strings.Join(y, "\n")
}

// privateChecks records the replacement Gate E clauses that ATL can observe
// itself: refusal of a private-to-Cloud copy through the service path and
// separation of the local-only private installer.
func (l *Lab) privateChecks(ctx context.Context, add func(id, title, outcome, observed string)) {
	const tCopy = "A private-to-Cloud copy is refused through the service path"
	dir, err := os.MkdirTemp("", "atl-qual-")
	if err != nil {
		add("private_to_cloud_denied_service", tCopy, "blocked", "staging unavailable: "+err.Error())
	} else {
		defer os.RemoveAll(dir)
		src, dst := filepath.Join(dir, "private"), filepath.Join(dir, "cloud")
		_ = os.MkdirAll(src, 0o700)
		_ = os.MkdirAll(dst, 0o700)
		_ = os.WriteFile(filepath.Join(src, "canary.txt"), []byte("benign canary "+randomHex(4)), 0o600)
		ps, e1 := l.Reg.RegisterFolder("qualification private fixture", src, "private", "owner")
		pd, e2 := l.Reg.RegisterFolder("qualification cloud fixture", dst, "normal", "owner")
		switch {
		case e1 != nil || e2 != nil:
			add("private_to_cloud_denied_service", tCopy, "blocked", fmt.Sprint(e1, e2))
		default:
			_, err := l.Transfers.NewPreview(ps.ID, pd.ID, []string{"canary.txt"})
			entries, _ := os.ReadDir(dst)
			if errors.Is(err, transfer.ErrPrivate) && len(entries) == 0 {
				add("private_to_cloud_denied_service", tCopy, "pass", "preview refused before any copy: "+err.Error())
			} else {
				add("private_to_cloud_denied_service", tCopy, "fail", fmt.Sprintf("preview error %v; files at destination %d", err, len(entries)))
			}
		}
		_ = l.Reg.Remove(ps.ID)
		_ = l.Reg.Remove(pd.ID)
	}
	const tInst = "Private planning uses a local-only installer whose state a Cloud operation cannot read"
	priv, cloud := installer.InstanceFor(installer.PrivateInstaller), installer.InstanceFor(installer.Installer)
	cs, err := l.Eng.Inspect(ctx, priv.Container)
	if err != nil || len(cs) != 1 {
		add("private_installer_local_only", tInst, "untested", "the private installer has not been created on this configuration (no private planning yet)")
		return
	}
	var bad []string
	if len(cs[0].Networks) != 1 || cs[0].Networks[0] != priv.Network {
		bad = append(bad, fmt.Sprintf("networks %v", cs[0].Networks))
	}
	for _, n := range cs[0].EnvNames {
		for _, k := range l.OC.Lock.CredentialEnv {
			if n == k {
				bad = append(bad, "cloud credential variable "+n)
			}
		}
	}
	if ids, err := l.Eng.ListContainers(ctx, map[string]string{engine.LabelManaged: "true", engine.LabelApp: priv.Name, engine.LabelRole: "egress"}); err != nil || len(ids) > 0 {
		bad = append(bad, "an egress proxy is attached")
	}
	if cc, err := l.Eng.Inspect(ctx, cloud.Container); err == nil && len(cc) == 1 {
		for _, m := range cc[0].Mounts {
			if m.Name == priv.Volume {
				bad = append(bad, "the Cloud installer mounts the private installer's state")
			}
		}
		for _, n := range cc[0].Networks {
			if n == priv.Network {
				bad = append(bad, "the Cloud installer shares the private installer's network")
			}
		}
	}
	if len(bad) > 0 {
		add("private_installer_local_only", tInst, "fail", strings.Join(bad, "; "))
	} else {
		add("private_installer_local_only", tInst, "pass", "observed: own network "+priv.Network+", no egress, no credential variables; the Cloud installer does not mount "+priv.Volume+". Manual part: refuse a cloud repair of a private failure, then run a Cloud operation.")
	}
}

// lifecycleEvidence binds destructive and reinstall evidence to app ID and
// mutation operation ID with the resource identities observed, including
// apps since retired. No content or paths of private data are included.
func (l *Lab) lifecycleEvidence() []map[string]any {
	rows, err := l.S.DB.Query(`SELECT id, app_id, action, state, error_json, created_at, updated_at FROM operation
WHERE action IN ('remove_keep_data','uninstall','delete_retained_data','reinstall','retry_cleanup','make_private') ORDER BY created_at DESC LIMIT 50`)
	if err != nil {
		return nil
	}
	out := []map[string]any{}
	for _, r := range rows {
		effs, _ := l.Ops.Effects(r.Str("id"))
		var ev []map[string]any
		for _, e := range effs {
			ev = append(ev, map[string]any{"kind": e["kind"], "name": e["name"], "identity": e["identity"], "effect": e["effect"], "state": e["state"]})
		}
		item := map[string]any{"app_id": r.Str("app_id"), "operation_id": r.Str("id"), "action": r.Str("action"), "state": r.Str("state"),
			"started": r.Str("created_at"), "finished": r.Str("updated_at"), "effects": ev}
		if e := r.Str("error_json"); e != "" {
			var oe map[string]any
			if json.Unmarshal([]byte(e), &oe) == nil {
				item["error_code"] = oe["code"]
			}
		}
		if a, err := l.S.DB.QueryRow("SELECT state, runtime_json FROM app WHERE id=?", r.Str("app_id")); err == nil {
			item["app_state_now"] = a.Str("state")
			var rt ops.Runtime
			if json.Unmarshal([]byte(a.Str("runtime_json")), &rt) == nil {
				item["runtime_now"] = rt.ContainerID
			}
		}
		out = append(out, item)
	}
	return out
}

// QualificationReport returns the latest report.
func (l *Lab) QualificationReport() (any, error) {
	v, _, _ := l.S.GetSetting("qual.report")
	if v == "" {
		return nil, &apiError{Code: "not_found", Reason: "collect candidate evidence first", HTTP: 404}
	}
	return json.RawMessage(v), nil
}

// llama.cpp evidence adapter: the server's own log grammar for its Vulkan
// backend (device enumeration and layer offload lines).
var (
	offloadRe = regexp.MustCompile(`offloaded (\d+)/(\d+) layers to GPU`)
	vulkanRe  = regexp.MustCompile(`ggml_vulkan: \d+ = ([^|\n]+)`)
)

func parseLlamaLogs(s string) (dev string, layers, total int) {
	if m := vulkanRe.FindStringSubmatch(s); m != nil {
		dev = strings.TrimSpace(m[1])
	}
	if m := offloadRe.FindStringSubmatch(s); m != nil {
		fmt.Sscan(m[1], &layers)
		fmt.Sscan(m[2], &total)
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

// Diagnostics is the redacted diagnostic export available in every build:
// versions, engine probe, operation summaries with failing steps and
// redacted errors. It never contains private logs, prompts, excerpts,
// outputs or credentials.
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
		"excluded": "private logs, prompts, excerpts, outputs and credentials", "collected_at": time.Now().UTC().Format(time.RFC3339)}
}
