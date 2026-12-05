package lab

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/folders"
	"github.com/alexchwong/ai-trial-lab/internal/jobs"
	"github.com/alexchwong/ai-trial-lab/internal/recipe"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
)

// appRoute returns an app's model route and how ATL knows it:
// "configured" (from the last approved plan; ATL does not observe the
// app's own provider sign-in) or "unknown" (legacy, no plan recorded).
func (l *Lab) appRoute(appID string) (route, basis string) {
	r, err := l.S.DB.QueryRow(`SELECT body_json FROM install_plan WHERE app_id=? AND status IN ('applied','approved')
		ORDER BY CASE status WHEN 'applied' THEN 0 ELSE 1 END, created_at DESC LIMIT 1`, appID)
	if err != nil {
		return "", "unknown"
	}
	var p struct {
		Route string `json:"route"`
	}
	if json.Unmarshal([]byte(r.Str("body_json")), &p) != nil || p.Route == "" {
		return "", "unknown"
	}
	return p.Route, "configured"
}

// cloudRoute reports whether a route sends model requests to a provider.
func cloudRoute(route string) bool { return route != "" && route != "none" && route != "local" }

func installKindClass(kind string) string {
	switch kind {
	case recipe.KindContainer:
		return "container"
	case recipe.KindWebLink:
		return "web"
	}
	return "native"
}

// recipientsFor lists the apps that can read a folder: the owning app,
// apps with remembered grants, apps whose running containers mount it, and
// native apps (host-account access to everything). Websites receive only
// explicit uploads and are not recipients.
func (l *Lab) recipientsFor(f folders.Folder) folders.RecipientScope {
	rs := folders.RecipientScope{OwnerApp: f.AppID, Complete: true}
	rows, err := l.S.DB.Query("SELECT id, name, profile, install_kind FROM app WHERE state!='removed' ORDER BY name")
	if err != nil {
		rs.Complete = false
		rs.Gaps = append(rs.Gaps, "the app list could not be read")
		return rs
	}
	grants := map[string]bool{}
	if gs, err := l.S.DB.Query("SELECT app_id FROM grant_ WHERE folder_id=? AND state!='revoked' AND access!='none'", f.ID); err == nil {
		for _, g := range gs {
			grants[g.Str("app_id")] = true
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, a := range rows {
		id, kind := a.Str("id"), installKindClass(a.Str("install_kind"))
		route, _ := l.appRoute(id)
		exposure := "unknown"
		switch {
		case cloudRoute(route):
			exposure = "configured"
		case route == "":
			exposure = "unknown"
		case kind == "native" || a.Str("profile") == "cloud":
			exposure = "possible"
		default:
			exposure = "none"
		}
		rec := folders.Recipient{AppID: id, Name: a.Str("name"), Route: route, Exposure: exposure}
		switch {
		case kind == "web":
			continue
		case kind == "native":
			rec.Basis = "host_account"
		case id == f.AppID:
			rec.Basis = "owner"
		case grants[id]:
			rec.Basis = "grant"
		}
		if kind == "container" && rec.Basis != "owner" {
			cs, err := l.Eng.InspectProject(ctx, jobs.Project(id))
			if err != nil {
				rs.Complete = false
				rs.Gaps = append(rs.Gaps, a.Str("name")+": containers could not be inspected")
			} else if mountsFolder(cs, f.Path) {
				rec.Basis = "observed_mount"
			}
		}
		if rec.Basis != "" {
			rs.Apps = append(rs.Apps, rec)
		}
	}
	return rs
}

func mountsFolder(cs []engine.ContainerState, path string) bool {
	p := filepath.Clean(path)
	for _, c := range cs {
		if c.State != "running" {
			continue
		}
		for _, m := range c.Mounts {
			src := filepath.Clean(m.Source)
			if m.Type == "bind" && (src == p || strings.HasPrefix(src, p+string(filepath.Separator)) || strings.HasPrefix(p, src+string(filepath.Separator))) {
				return true
			}
		}
	}
	return false
}

// lastCheck returns the scoped result of the checks run by the operation
// that deployed the app's current version: which check ran, what it
// establishes, and the result. Legacy apps (no such operation) have none.
func (l *Lab) lastCheck(appID, installed string) map[string]any {
	op, err := l.S.DB.QueryRow(`SELECT o.id, o.plan_id FROM operation o JOIN install_plan p ON p.id=o.plan_id
		WHERE o.app_id=? AND o.kind IN ('install','update') AND o.state='succeeded' ORDER BY o.updated_at DESC LIMIT 1`, appID)
	if err != nil {
		return nil
	}
	pl, err := l.S.DB.QueryRow("SELECT body_json FROM install_plan WHERE id=?", op.Str("plan_id"))
	if err != nil {
		return nil
	}
	var p struct {
		Version string `json:"version"`
		Route   string `json:"route"`
	}
	_ = json.Unmarshal([]byte(pl.Str("body_json")), &p)
	if installed != "" && p.Version != "" && p.Version != installed {
		return nil
	}
	steps, _ := l.S.DB.Query("SELECT name, state, detail, finished_at FROM operation_step WHERE operation_id=? AND name IN ('readiness','functional_test') ORDER BY seq", op.Str("id"))
	var checks []map[string]any
	for _, s := range steps {
		scope := "HTTP readiness: the app's page answered. This establishes UI reachability only, not that any feature works."
		if s.Str("name") == "functional_test" {
			scope = "The recipe's functional test ran against this version and route. It is not a per-feature verification."
		}
		res := "pass"
		if s.Str("state") != "done" {
			res = "fail"
		}
		checks = append(checks, map[string]any{"check": s.Str("name"), "scope": scope, "result": res, "detail": s.Str("detail"),
			"at": s.Str("finished_at"), "version": p.Version, "route": p.Route, "operation": op.Str("id")})
	}
	if len(checks) == 0 {
		return nil
	}
	return map[string]any{"checks": checks}
}

// matrixInstances builds matrix columns with per-app observation status.
func (l *Lab) matrixInstances(ctx context.Context) ([]folders.Instance, map[string][]engine.ContainerState, error) {
	rows, err := l.S.DB.Query("SELECT id, name, profile, install_kind, state FROM app WHERE state!='removed' ORDER BY name")
	if err != nil {
		return nil, nil, err
	}
	var inst []folders.Instance
	obs := map[string][]engine.ContainerState{}
	for _, r := range rows {
		in := folders.Instance{AppID: r.Str("id"), Name: r.Str("name"), Profile: r.Str("profile"), Kind: installKindClass(r.Str("install_kind")), Project: jobs.Project(r.Str("id"))}
		in.Route, _ = l.appRoute(in.AppID)
		if in.Kind == "container" {
			cs, err := l.Eng.InspectProject(ctx, in.Project)
			if err != nil {
				in.Observation = "inspection_unavailable"
			} else {
				obs[in.AppID] = cs
			}
		}
		inst = append(inst, in)
	}
	return inst, obs, nil
}

func rowsToMaps(rows []sqlite.Row) []map[string]any {
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		out = append(out, map[string]any(r))
	}
	return out
}

// activityFeed merges operations, audit events and transfer receipts in
// reverse chronological order with stable IDs. kind filters by
// operation, audit or transfer; app by affected app.
func (l *Lab) activityFeed(kind, app string) ([]map[string]any, error) {
	var out []map[string]any
	appName := map[string]string{}
	if as, err := l.S.DB.Query("SELECT id, name FROM app"); err == nil {
		for _, a := range as {
			appName[a.Str("id")] = a.Str("name")
		}
	}
	folderApp := map[string]string{}
	if fs, err := l.Folders.List(); err == nil {
		for _, f := range fs {
			folderApp[f.ID] = f.AppID
		}
	}
	if kind == "" || kind == "operation" {
		ops, err := l.S.DB.Query("SELECT id, plan_id, app_id, kind, state, error, created_at, updated_at FROM operation ORDER BY created_at DESC LIMIT 200")
		if err != nil {
			return nil, err
		}
		for _, o := range ops {
			if app != "" && o.Str("app_id") != app {
				continue
			}
			out = append(out, map[string]any{"id": o.Str("id"), "type": "operation", "at": o.Str("created_at"), "updated_at": o.Str("updated_at"),
				"app_id": o.Str("app_id"), "app_name": appName[o.Str("app_id")], "action": o.Str("kind"), "state": o.Str("state"),
				"error": o.Str("error"), "actor": "owner", "plan_id": o.Str("plan_id")})
		}
	}
	if kind == "" || kind == "transfer" {
		ts, err := l.S.DB.Query("SELECT id, source_folder, dest_folder, source_app, dest_app, classification, state, approved_by_human, created_at, updated_at, preview_ref FROM transfer ORDER BY created_at DESC LIMIT 200")
		if err != nil {
			return nil, err
		}
		for _, t := range ts {
			dApp := t.Str("dest_app")
			if dApp == "" {
				dApp = folderApp[t.Str("dest_folder")]
			}
			sApp := t.Str("source_app")
			if sApp == "" {
				sApp = folderApp[t.Str("source_folder")]
			}
			if app != "" && dApp != app && sApp != app {
				continue
			}
			out = append(out, map[string]any{"id": t.Str("id"), "type": "transfer", "at": t.Str("created_at"), "updated_at": t.Str("updated_at"),
				"app_id": dApp, "app_name": appName[dApp], "action": "copy", "state": t.Str("state"), "actor": "owner",
				"source_folder": t.Str("source_folder"), "dest_folder": t.Str("dest_folder"), "classification": t.Str("classification"),
				"approved_by_human": t.Int("approved_by_human") == 1, "bound": t.Str("preview_ref") != ""})
		}
	}
	if kind == "" || kind == "audit" {
		ev, err := l.S.DB.Query("SELECT id, at, actor, action, subject, detail FROM audit_event ORDER BY id DESC LIMIT 300")
		if err != nil {
			return nil, err
		}
		for _, e := range ev {
			subj := e.Str("subject")
			subjApp := ""
			if _, ok := appName[subj]; ok {
				subjApp = subj
			} else if strings.HasPrefix(subj, "openrouter:") {
				subjApp = strings.TrimPrefix(subj, "openrouter:")
			} else {
				var d map[string]any
				if json.Unmarshal([]byte(e.Str("detail")), &d) == nil {
					if a, ok := d["app"].(string); ok {
						subjApp = a
					}
				}
			}
			if app != "" && subjApp != app && !strings.Contains(e.Str("detail"), `"`+app+`"`) {
				continue
			}
			link := ""
			switch {
			case strings.HasPrefix(subj, "op_"):
				link = "operation"
			case strings.HasPrefix(subj, "xfer_"):
				link = "transfer"
			case strings.HasPrefix(subj, "plan_"):
				link = "plan"
			}
			out = append(out, map[string]any{"id": "audit_" + strconvI(e.Int("id")), "type": "audit", "at": e.Str("at"), "actor": e.Str("actor"),
				"action": e.Str("action"), "subject": subj, "subject_link": link, "app_id": subjApp, "app_name": appName[subjApp], "detail": e.Str("detail")})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		ai, _ := time.Parse(time.RFC3339Nano, out[i]["at"].(string))
		aj, _ := time.Parse(time.RFC3339Nano, out[j]["at"].(string))
		if !ai.Equal(aj) {
			return ai.After(aj)
		}
		return out[i]["id"].(string) > out[j]["id"].(string)
	})
	if len(out) > 300 {
		out = out[:300]
	}
	return out, nil
}

func strconvI(n int64) string { return strconv.FormatInt(n, 10) }
