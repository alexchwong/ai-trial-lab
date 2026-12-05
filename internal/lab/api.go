package lab

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/compat"
	"github.com/alexchwong/ai-trial-lab/internal/diag"
	"github.com/alexchwong/ai-trial-lab/internal/folders"
	"github.com/alexchwong/ai-trial-lab/internal/jobs"
	"github.com/alexchwong/ai-trial-lab/internal/models"
	"github.com/alexchwong/ai-trial-lab/internal/providers"
	"github.com/alexchwong/ai-trial-lab/internal/recipe"
	"github.com/alexchwong/ai-trial-lab/internal/secrets"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/storage"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// policy returns the account policy with enabled routes.
func (l *Lab) policy() compat.Policy {
	p := compat.DefaultPolicy()
	p.EnabledRoutes = nil
	rs, _ := l.Providers.List()
	for _, r := range rs {
		if r.Enabled {
			p.EnabledRoutes = append(p.EnabledRoutes, r.Kind)
		}
	}
	p.EnabledRoutes = append(p.EnabledRoutes, "none")
	return p
}

func (l *Lab) routes(mux *http.ServeMux) {
	api := "/api/v1"
	h := func(pattern string, fn func(http.ResponseWriter, *http.Request) (any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			v, err := fn(w, r)
			if err != nil {
				code := http.StatusBadRequest
				switch {
				case errors.Is(err, store.ErrStale), errors.Is(err, jobs.ErrConflict), errors.Is(err, jobs.ErrNotEligible),
					errors.Is(err, folders.ErrReviewChanged), errors.Is(err, folders.ErrInProgress):
					code = http.StatusConflict
				case errors.Is(err, sqlite.ErrNoRows):
					code = http.StatusNotFound
				}
				writeErr(w, code, errors.New(l.Redactor.String(err.Error())))
				return
			}
			if v != nil {
				writeJSON(w, v)
			}
		})
	}
	method := func(m, p string) string { return m + " " + api + p }

	h(method("GET", "/session"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		s, _ := l.sessionFor(r)
		return map[string]any{"csrf": s.csrf, "version": l.Version, "origin": l.Origin()}, nil
	})
	h(method("GET", "/status"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		l.mu.RLock()
		advErr := l.advErr
		l.mu.RUnlock()
		return map[string]any{"version": l.Version, "host": l.Caps(), "engine": l.Probe(), "capacity": storage.MeasureCapacity(l.Paths.Data, l.Caps().WSL),
			"advisory_feed_error": advErr, "threat_model": "Isolation applies to lab-managed containers only. Software running as your account, including native apps, can read all lab data, keys and the private workspace."}, nil
	})
	h(method("POST", "/engine/probe"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		notes := l.Startup(r.Context())
		return map[string]any{"engine": l.Probe(), "notes": notes}, nil
	})

	// ----- catalogue / assessment -----
	h(method("GET", "/recipes"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		q := strings.ToLower(r.URL.Query().Get("q"))
		caps, pol := l.Caps(), l.policy()
		var out []map[string]any
		for _, rc := range l.RecipeList() {
			if q != "" && !strings.Contains(strings.ToLower(rc.Name+" "+rc.Summary+" "+rc.ID), q) {
				continue
			}
			// Generic verification badges are not shown: a recipe test does not map
			// to a feature, so per-feature verification is not claimed.
			res := compat.Evaluate(rc, caps, pol, nil)
			out = append(out, map[string]any{"id": rc.ID, "name": rc.Name, "summary": rc.Summary, "install_kind": rc.InstallKind,
				"profiles": rc.Profiles, "routes": rc.Routes, "compatibility": res, "provenance": rc.Provenance, "version": rc.Version, "sources": rc.Sources,
				"unreviewed": rc.Provenance.GeneratedBy != "curated" || !rc.Provenance.Reviewed, "needs_model": needsModel(rc),
				"native_scope": nativeScope(rc)})
		}
		return out, nil
	})
	h(method("GET", "/recipes/{id}"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		return l.Recipe(r.PathValue("id"))
	})
	h(method("POST", "/assess"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			URL string `json:"url"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
		defer cancel()
		return l.Assessor.Assess(ctx, in.URL, l.Caps(), l.policy())
	})
	h(method("POST", "/recipes/accept"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		var rc recipe.Recipe
		if err := decode(r, &rc); err != nil {
			return nil, err
		}
		var diff []string
		if old, err := l.Recipe(rc.ID); err == nil {
			diff = recipe.Diff(old, &rc)
		}
		return map[string]any{"accepted": rc.ID, "diff": diff}, l.AcceptRecipe(&rc)
	})

	// ----- plans / operations -----
	h(method("POST", "/plans"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in jobs.PlanRequest
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		in.RequestedBy = "owner"
		return l.X.PlanInstall(r.Context(), in)
	})
	h(method("GET", "/plans"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		q := "SELECT id, app_id, kind, status, requested_by, created_at, version FROM install_plan"
		var args []any
		if st := r.URL.Query().Get("status"); st != "" {
			q += " WHERE status=?"
			args = append(args, st)
		}
		rows, err := l.S.DB.Query(q+" ORDER BY created_at DESC LIMIT 100", args...)
		return rowsToMaps(rows), err
	})
	h(method("GET", "/plans/{id}"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		p, st, ver, err := l.X.GetPlan(r.PathValue("id"))
		return map[string]any{"plan": p, "status": st, "version": ver}, err
	})
	h(method("POST", "/plans/{id}/approve"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			Version        int64  `json:"version"`
			IdempotencyKey string `json:"idempotency_key"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		op, err := l.X.Approve(r.PathValue("id"), in.Version, in.IdempotencyKey, "owner")
		return map[string]string{"operation": op}, err
	})
	h(method("POST", "/plans/{id}/replace"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			MaxDownload int64 `json:"max_download_bytes"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return l.X.ReplaceWithBudget(r.Context(), r.PathValue("id"), in.MaxDownload)
	})
	h(method("POST", "/plans/{id}/cancel"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		return map[string]bool{"cancelled": true}, l.X.Cancel(r.PathValue("id"))
	})
	h(method("GET", "/operations"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		return l.S.DB.Query("SELECT id, plan_id, app_id, profile, kind, state, error, created_at, updated_at FROM operation ORDER BY created_at DESC LIMIT 100")
	})
	h(method("GET", "/operations/{id}"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		return l.operation(r.PathValue("id"))
	})
	mux.HandleFunc(method("GET", "/operations/{id}/events"), l.sse)
	h(method("POST", "/operations/{id}/resume"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		return map[string]bool{"resumed": true}, l.X.Resume(r.PathValue("id"))
	})
	h(method("POST", "/operations/{id}/retry"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		id := r.PathValue("id")
		rec, err := l.X.RecoveryFor(r.Context(), id)
		if err != nil {
			return nil, err
		}
		if rec.Retry == "fresh_plan" {
			p, err := l.X.PrepareRetry(r.Context(), id)
			return map[string]any{"plan": p}, err
		}
		return map[string]any{"operation": id}, l.X.Resume(id)
	})
	h(method("POST", "/operations/{id}/cleanup"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		rec, _ := l.X.RecoveryFor(r.Context(), r.PathValue("id"))
		return map[string]any{"cleaned": true, "kept": rec.Keeps}, l.X.Cleanup(r.Context(), r.PathValue("id"))
	})

	// ----- apps -----
	h(method("GET", "/apps"), func(w http.ResponseWriter, r *http.Request) (any, error) { return l.apps() })
	h(method("POST", "/apps/{id}/{action}"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		return l.appAction(r.Context(), r.PathValue("id"), r.PathValue("action"))
	})

	// ----- folders / transfers -----
	h(method("GET", "/folders"), func(w http.ResponseWriter, r *http.Request) (any, error) { return l.Folders.List() })
	h(method("GET", "/folders/matrix"), func(w http.ResponseWriter, r *http.Request) (any, error) { return l.matrix(r.Context()) })
	h(method("POST", "/folders/{id}/open"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		f, err := l.Folders.Get(r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		return map[string]bool{"opened": true}, l.Host.OpenFolder(f.Path)
	})
	h(method("GET", "/folders/{id}/recipients"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		f, err := l.Folders.Get(r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		rs := l.recipientsFor(f)
		return map[string]any{"folder": f.ID, "zone": f.Zone, "recipients": rs, "exposure": rs.Exposure(f.Zone)}, nil
	})
	h(method("GET", "/folders/{id}/files"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		f, err := l.Folders.Get(r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		ents, err := os.ReadDir(f.Path)
		if err != nil {
			return nil, err
		}
		var out []map[string]any
		for _, e := range ents {
			info, _ := e.Info()
			if info == nil || strings.HasPrefix(e.Name(), ".ailab-partial") {
				continue
			}
			out = append(out, map[string]any{"name": e.Name(), "dir": e.IsDir(), "bytes": info.Size(), "symlink": info.Mode()&os.ModeSymlink != 0, "modified": info.ModTime().UTC()})
		}
		return out, nil
	})
	h(method("POST", "/grants/preview"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			FolderID string `json:"folder_id"`
			AppID    string `json:"app_id"`
			Access   string `json:"access"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		f, err := l.Folders.Get(in.FolderID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"folder": f, "app": in.AppID, "access": in.Access,
			"effect": "The app's containers are recreated with the new access. Revoking access stops new reads, but copies the app already made, its memory and any cloud uploads may remain.",
			"note": "Folder grants are applied by updating the app's plan; the matrix shows the change as pending until inspection and an access test agree."}, nil
	})
	h(method("POST", "/transfers/preview"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in folders.TransferRequest
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return l.Folders.PreviewTransfer(in)
	})
	h(method("POST", "/transfers"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			folders.TransferRequest
			HumanApproved bool   `json:"human_approved"`
			PreviewRef    string `json:"preview_ref"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		var rc folders.Receipt
		var err error
		if in.PreviewRef != "" {
			// Bound private → cloud commit: everything comes from the stored
			// preview; request fields other than move and approval are ignored.
			rc, err = l.Folders.CommitBound(in.PreviewRef, in.Move, in.HumanApproved)
		} else {
			rc, err = l.Folders.ExecuteTransfer(in.TransferRequest, in.HumanApproved)
		}
		if err == nil {
			l.S.Audit("owner", "transfer", rc.ID, map[string]any{"from": in.SourceFolder, "to": in.DestFolder, "files": len(rc.Files),
				"failed": len(rc.Failed), "state": rc.State, "bound": in.PreviewRef != ""})
		}
		return rc, err
	})
	h(method("GET", "/transfers/{id}"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		return l.Folders.GetReceipt(r.PathValue("id"))
	})
	h(method("GET", "/transfers"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		return l.S.DB.Query("SELECT id, source_folder, dest_folder, classification, state, approved_by_human, created_at, files_json FROM transfer ORDER BY created_at DESC LIMIT 100")
	})

	// ----- storage -----
	h(method("GET", "/storage"), func(w http.ResponseWriter, r *http.Request) (any, error) { return l.storageReport(r.Context()) })

	// ----- routes / providers -----
	h(method("GET", "/routes"), func(w http.ResponseWriter, r *http.Request) (any, error) { return l.routeReport() })
	h(method("POST", "/routes/{id}/enable"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			AcknowledgeExperimental bool  `json:"acknowledge_experimental"`
			Enabled                 bool  `json:"enabled"`
			Version                 int64 `json:"version"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		rt, err := l.Providers.Get(r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		if rt.Kind == providers.OpenRouter && in.Enabled && (rt.Cap == nil || !rt.Cap.Verified) {
			return nil, errors.New("OpenRouter can only be enabled after its key's cap is verified")
		}
		if rt.Experimental && in.Enabled && !in.AcknowledgeExperimental {
			return nil, errors.New("this route is experimental: billing is unverified and may be charged as extra usage; acknowledge to enable")
		}
		rt.Enabled = in.Enabled
		l.S.Audit("owner", "route.enable", rt.ID, map[string]bool{"enabled": in.Enabled})
		if err := l.Providers.Upsert(rt, in.Version); err != nil {
			return nil, err
		}
		return map[string]any{"route": rt, "effect": providers.ChangeEffect(rt, in.Enabled)}, nil
	})
	h(method("POST", "/routes/openrouter"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			AppID string `json:"app_id"`
			Key   string `json:"key"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		if in.AppID == "" || strings.TrimSpace(in.Key) == "" {
			return nil, errors.New("choose the app and paste its dedicated key")
		}
		key := strings.TrimSpace(in.Key)
		c, err := l.Providers.CheckOpenRouterKey(r.Context(), key)
		if err != nil {
			return nil, err
		}
		if !c.Verified {
			return nil, providers.ErrUncapped
		}
		name := secrets.EntryName("openrouter", in.AppID)
		if err := l.Secrets.Set(name, key); err != nil {
			return nil, err
		}
		rt := providers.Route{ID: "openrouter:" + in.AppID, AppID: in.AppID, Provider: "openrouter", Kind: providers.OpenRouter,
			State: providers.Connected, Enabled: false, SecretRef: name, Cap: c}
		if old, err := l.Providers.Get(rt.ID); err == nil {
			rt.Version = old.Version
		}
		if err := l.Providers.Upsert(rt, -1); err != nil {
			return nil, err
		}
		l.S.Audit("owner", "route.openrouter.saved", rt.ID, map[string]any{"limit_usd": c.LimitUSD, "reset": c.Reset})
		return map[string]any{"route": rt.ID, "cap": c, "enabled": false, "next": "Enable the route for this app when you are ready."}, nil
	})
	h(method("POST", "/routes/{id}/remove-key"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		rt, err := l.Providers.Get(r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		if rt.SecretRef != "" {
			_ = l.Secrets.Delete(rt.SecretRef)
		}
		rt.Enabled, rt.State, rt.SecretRef, rt.Cap = false, providers.Eligible, "", nil
		l.S.Audit("owner", "route.openrouter.key_removed", rt.ID, nil)
		return map[string]string{
			"scope":  "Removed the key from this lab's secret store and disabled OpenRouter for " + rt.AppID + ". If " + rt.AppID + " is installed with this key, its running copy keeps the key until the app is updated or removed. Outputs were not deleted.",
			"revoke": "The key still works at OpenRouter until you revoke it on OpenRouter's key settings page."}, l.Providers.Upsert(rt, -1)
	})
	h(method("GET", "/quota"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		if r.URL.Query().Get("refresh") == "1" {
			l.pollQuotas(r.Context(), true)
		}
		return l.quotaReport()
	})

	// ----- models / private -----
	h(method("GET", "/models"), func(w http.ResponseWriter, r *http.Request) (any, error) { return l.Models.List() })
	h(method("POST", "/models/import"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			Path       string `json:"path"`
			Copy       bool   `json:"copy"`
			Provenance string `json:"provenance"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		copyIt := in.Copy || models.NeedsCopy(in.Path, l.Caps().WSL)
		return l.Models.Import(r.Context(), in.Path, models.ImportOptions{Copy: copyIt, Provenance: in.Provenance})
	})
	h(method("POST", "/models/import-preview"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			Path string `json:"path"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return l.Models.PreviewImport(in.Path, models.NeedsCopy(in.Path, l.Caps().WSL))
	})
	h(method("POST", "/models/{digest}/remove"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		deleted, err := l.Models.RemoveUnreferenced(r.PathValue("digest"))
		return map[string]bool{"file_deleted": deleted}, err
	})
	h(method("POST", "/private/extract"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			AppID    string `json:"app_id"`
			File     string `json:"file"`
			Question string `json:"question"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		rc, err := l.appRecipe(in.AppID)
		if err != nil {
			return nil, err
		}
		svc, port := rc.UI.Service, rc.UI.Port
		out, err := l.X.PrivateExtract(r.Context(), in.AppID, svc, port, in.File, in.Question)
		var parsed any
		_ = json.Unmarshal([]byte(out), &parsed)
		return map[string]any{"result": parsed}, err
	})
	h(method("POST", "/private/{id}/open"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		a, err := l.S.DB.QueryRow("SELECT ui_url, profile FROM app WHERE id=?", r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		if a.Str("profile") != "private" || a.Str("ui_url") == "" {
			return nil, errors.New("not a private app with a UI")
		}
		tok, err := os.ReadFile(filepath.Join(l.Paths.Run, r.PathValue("id"), "relay-token"))
		if err != nil {
			return nil, err
		}
		u := a.Str("ui_url")
		origin := u
		if i := strings.Index(u[len("http://"):], "/"); i >= 0 {
			origin = u[:len("http://")+i]
		}
		return map[string]string{"action": origin + "/ailab-auth", "token": strings.TrimSpace(string(tok)), "next": strings.TrimPrefix(u, origin)}, nil
	})

	// ----- activity / diagnostics / checks / settings -----
	h(method("GET", "/activity"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		return l.S.DB.Query("SELECT at, actor, action, subject, detail FROM audit_event ORDER BY id DESC LIMIT 200")
	})
	h(method("GET", "/activity/feed"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		return l.activityFeed(r.URL.Query().Get("type"), r.URL.Query().Get("app"))
	})
	mux.HandleFunc(method("GET", "/diagnostics"), func(w http.ResponseWriter, r *http.Request) {
		b, err := diag.Build(l.S, l.Redactor, l.Version, l.Probe(), l.lastChecks)
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", `attachment; filename="ailab-diagnostics.json"`)
		_, _ = w.Write(b)
	})
	h(method("POST", "/checks/run"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		rep := l.RunChecks(r.Context())
		l.mu.Lock()
		l.lastChecks = rep
		l.mu.Unlock()
		return rep, nil
	})
	h(method("GET", "/settings"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		rows, err := l.S.DB.Query("SELECT key, value, version FROM settings WHERE key NOT LIKE 'ports:%' ORDER BY key")
		return rows, err
	})
	h(method("POST", "/settings"), func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			Key     string `json:"key"`
			Value   string `json:"value"`
			Version int64  `json:"version"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		if !strings.HasPrefix(in.Key, "pref.") {
			return nil, errors.New("only preferences (pref.*) can be changed here")
		}
		return map[string]bool{"saved": true}, l.S.SetSetting(in.Key, in.Value, in.Version)
	})
}

func (l *Lab) appRecipe(appID string) (*recipe.Recipe, error) {
	a, err := l.S.DB.QueryRow("SELECT recipe_id FROM app WHERE id=?", appID)
	if err != nil {
		return nil, err
	}
	return l.Recipe(a.Str("recipe_id"))
}

func (l *Lab) operation(id string) (any, error) {
	o, err := l.S.DB.QueryRow("SELECT * FROM operation WHERE id=?", id)
	if err != nil {
		return nil, err
	}
	steps, _ := l.S.DB.Query("SELECT seq, name, state, detail, side_effects, started_at, finished_at FROM operation_step WHERE operation_id=? ORDER BY seq", id)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rec, _ := l.X.RecoveryFor(ctx, id)
	name := o.Str("app_id")
	if a, err := l.S.DB.QueryRow("SELECT name FROM app WHERE id=?", o.Str("app_id")); err == nil {
		name = a.Str("name")
	}
	return map[string]any{"operation": o, "steps": steps, "recovery": rec, "app_name": name}, nil
}

func (l *Lab) sse(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, 500, errors.New("streaming unsupported"))
		return
	}
	id := r.PathValue("id")
	ch, unsub := l.Bus.Subscribe(id)
	defer unsub()
	w.Header().Set("Content-Type", "text/event-stream")
	if op, err := l.operation(id); err == nil {
		b, _ := json.Marshal(op)
		fmt.Fprintf(w, "event: snapshot\ndata: %s\n\n", b)
		fl.Flush()
	}
	tick := time.NewTicker(20 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case e, ok := <-ch:
			if !ok {
				return
			}
			b, _ := json.Marshal(e)
			fmt.Fprintf(w, "event: step\ndata: %s\n\n", b)
			fl.Flush()
		case <-tick.C:
			fmt.Fprint(w, ": keepalive\n\n")
			fl.Flush()
		}
	}
}

func (l *Lab) apps() ([]map[string]any, error) {
	rows, err := l.S.DB.Query("SELECT id, profile, name, recipe_id, install_kind, state, installed_version, ui_url, updated_at, version FROM app WHERE state!='removed' ORDER BY name")
	if err != nil {
		return nil, err
	}
	routes, _ := l.Providers.List()
	out := []map[string]any{}
	for _, r := range rows {
		m := map[string]any(r)
		id := r.Str("id")
		m["delivery"] = installKindClass(r.Str("install_kind"))
		m["advisories"] = l.AdvisoriesFor(r.Str("recipe_id"), r.Str("installed_version"), "")
		if m["delivery"] == "native" {
			m["access_note"] = "Host-account access: runs as your account and can read all lab data, private files and keys."
		}
		route, basis := l.appRoute(id)
		prov := map[string]any{"route": route, "basis": basis}
		for _, rt := range routes {
			if rt.Kind != route || (rt.AppID != "" && rt.AppID != id) {
				continue
			}
			prov["enabled"] = rt.Enabled
			prov["scope"] = providers.Scope(rt.Kind)
			switch rt.Kind {
			case providers.ChatGPTPlan, providers.ClaudePlan:
				prov["sign_in"] = providers.SignInNotObserved
			case providers.OpenRouter:
				smp, _ := l.Providers.LatestSample(rt.ID)
				c, at := rt.Cap, ""
				if smp != nil {
					if rc, ok := smp["reading"].(*providers.Cap); ok {
						c, at = rc, smp["last_updated"].(string)
					}
				} else if c != nil {
					at = c.CheckedAt
				}
				prov["quota"] = map[string]any{"state": providers.QuotaState(c, at, time.Now()), "cap": c, "measured_at": at}
			}
		}
		m["provider"] = prov
		m["last_check"] = l.lastCheck(id, r.Str("installed_version"))
		if op, err := l.S.DB.QueryRow("SELECT id, kind, state, error, updated_at FROM operation WHERE app_id=? ORDER BY rowid DESC LIMIT 1", id); err == nil {
			m["latest_operation"] = map[string]any(op)
		}
		out = append(out, m)
	}
	return out, nil
}

func needsModel(r *recipe.Recipe) bool {
	for _, s := range r.Services {
		if s.ModelTarget != "" {
			return true
		}
	}
	return false
}

// nativeScope is the plain-language host-access boundary for recipes that
// run outside lab containers.
func nativeScope(r *recipe.Recipe) string {
	switch r.InstallKind {
	case recipe.KindContainer, recipe.KindWebLink:
		return ""
	}
	return "Runs as your account outside lab isolation: it can read all lab data, private files and keys. A local backend it starts is not a verified private boundary."
}

func (l *Lab) appAction(ctx context.Context, id, action string) (any, error) {
	a, err := l.S.DB.QueryRow("SELECT * FROM app WHERE id=?", id)
	if err != nil {
		return nil, fmt.Errorf("app %s: %w", id, err)
	}
	file := filepath.Join(l.Paths.Projects, id, "compose.json")
	switch action {
	case "start", "stop":
		if a.Str("install_kind") != recipe.KindContainer {
			return nil, errors.New("start/stop applies to container apps")
		}
		if action == "start" {
			if adv := l.AdvisoriesFor(a.Str("recipe_id"), a.Str("installed_version"), ""); blocksCloud(adv) && a.Str("profile") == "cloud" {
				return nil, fmt.Errorf("blocked by security advisory %s: update this app, or accept the risk in Settings", adv[0].ID)
			}
		}
		if _, err := l.Eng.Compose(ctx, jobs.Project(id), file, action); err != nil {
			return nil, err
		}
		state := map[string]string{"start": "ready", "stop": "stopped"}[action]
		_, _, _ = l.S.DB.Exec("UPDATE app SET state=?, version=version+1 WHERE id=?", state, id)
		l.S.Audit("owner", "app."+action, id, nil)
		return map[string]string{"state": state, "note": "Stop keeps all data."}, nil
	case "remove":
		op, err := l.X.RequestLifecycle(id, "remove")
		return map[string]string{"operation": op, "note": "Removes services and launch entries; keeps outputs and app data."}, err
	case "delete-data":
		op, err := l.X.RequestLifecycle(id, "delete_data")
		return map[string]string{"operation": op}, err
	case "disconnect":
		return map[string]bool{"disconnected": true}, l.X.DisconnectAccount(id)
	case "update-plan":
		return l.X.PlanUpdate(ctx, id)
	case "open":
		u := a.Str("ui_url")
		switch {
		case strings.HasPrefix(u, "native:"):
			return map[string]bool{"launched": true}, l.Host.Launch(strings.TrimPrefix(u, "native:"))
		case u != "":
			return map[string]string{"url": u}, nil
		}
		return nil, errors.New("this app has no UI to open")
	case "delete-preview":
		vols, _, err := l.Eng.R.Run(ctx, nil, "volume", "ls", "-q", "--filter", "label=ailab.app="+id)
		out := map[string]any{"volumes": strings.Fields(string(vols)),
			"deleted": []string{"the app's data volumes listed here", "the app's services and its registration in the lab"},
			"kept":    []string{"files in the app's Inbox and Outbox", "provider sign-in (use Disconnect account separately)", "models", "other apps' data"}}
		if err != nil {
			out["volumes_error"] = "The app's volumes could not be listed; nothing will be deleted that is not labelled as this app's."
		}
		return out, nil
	case "remove-preview":
		out := map[string]any{"kept": []string{"files in the app's Inbox and Outbox", "the app's data (delete it separately)", "provider sign-in (disconnect separately)", "models"}}
		switch installKindClass(a.Str("install_kind")) {
		case "container":
			out["removed"] = []string{"the app's containers and network", "its launch entry", "its registration in the lab and its folder grants"}
		case "web":
			out["removed"] = []string{"the web shortcut", "its registration in the lab"}
		default:
			removed := []string{"the lab's shortcut and its registration in the lab"}
			if rc, err := l.Recipe(a.Str("recipe_id")); err == nil && rc.Native != nil {
				removed = append(removed, "the installed package, where the recipe uses a package manager; otherwise use the vendor's uninstaller")
			}
			out["removed"] = removed
		}
		return out, nil
	case "disconnect-preview":
		d := filepath.Join(l.Paths.Auth, id)
		_, statErr := os.Stat(d)
		return map[string]any{"present": statErr == nil,
			"deleted": []string{"the app's provider sign-in stored by the lab for this app"},
			"kept":    []string{"the app itself and its registration", "outputs and app data", "the account at the provider (sign out or revoke access there to end other sessions)"}}, nil
	}
	return nil, fmt.Errorf("unknown action %q", action)
}

func blocksCloud(adv any) bool {
	b, _ := json.Marshal(adv)
	return strings.Contains(string(b), `"blocks_cloud_routes":true`)
}

func (l *Lab) matrix(ctx context.Context) (any, error) {
	inst, obs, err := l.matrixInstances(ctx)
	if err != nil {
		return nil, err
	}
	var modelPaths []string
	if ms, err := l.Models.List(); err == nil {
		for _, m := range ms {
			modelPaths = append(modelPaths, m.Path)
		}
	}
	return l.Folders.BuildMatrix(inst, obs, modelPaths...)
}

func (l *Lab) storageReport(ctx context.Context) (any, error) {
	caps := l.Caps()
	out := map[string]any{"capacity": storage.MeasureCapacity(l.Paths.Data, caps.WSL)}
	if imgs, err := l.Eng.ImageUsage(ctx); err == nil {
		out["images"] = imgs
	} else {
		out["images_error"] = "unavailable: " + err.Error()
	}
	seen := storage.NewSeen()
	sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	fs, _ := l.Folders.List()
	var scans []any
	for _, f := range fs {
		scans = append(scans, map[string]any{"folder": f.ID, "scan": storage.Scan(sctx, f.Path, storage.Limits{MaxFiles: 200000, MaxTime: 10 * time.Second}, seen)})
	}
	out["folders"] = scans
	ms, _ := l.Models.List()
	out["models"] = ms
	return out, nil
}

func (l *Lab) routeReport() (any, error) {
	rs, err := l.Providers.List()
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, r := range rs {
		m := map[string]any{"id": r.ID, "app_id": r.AppID, "provider": r.Provider, "kind": r.Kind, "state": r.State,
			"experimental": r.Experimental, "enabled": r.Enabled, "billing_note": r.BillingNote, "version": r.Version,
			"scope": providers.Scope(r.Kind), "enable_effect": providers.ChangeEffect(r, true), "disable_effect": providers.ChangeEffect(r, false),
			"has_key": r.SecretRef != ""}
		switch r.Kind {
		case providers.ChatGPTPlan, providers.ClaudePlan:
			m["sign_in"] = providers.SignInNotObserved
			m["eligibility"] = "Available to apps that offer this route. Each app signs in on the provider's own page; the lab never sees the sign-in."
		case providers.OpenRouter:
			c, at := r.Cap, ""
			if c != nil {
				at = c.CheckedAt
			}
			if smp, _ := l.Providers.LatestSample(r.ID); smp != nil {
				if rc, ok := smp["reading"].(*providers.Cap); ok {
					c, at = rc, smp["last_updated"].(string)
				}
			}
			m["cap"] = c
			m["quota"] = map[string]any{"state": providers.QuotaState(c, at, time.Now()), "measured_at": at}
			if c != nil && c.Verified {
				m["eligibility"] = "Verified cap on a dedicated key for " + r.AppID + "."
			} else {
				m["eligibility"] = "No verified cap: add a capped key before enabling."
			}
		}
		out = append(out, m)
	}
	return map[string]any{"routes": out, "states": []string{providers.Eligible, providers.Connected, providers.Expired, providers.Blocked, providers.Unknown},
		"policy": "No route falls back to another. ChatGPT and Claude are lab-wide routes; OpenRouter is set up per app with its own capped key."}, nil
}

func (l *Lab) quotaReport() (any, error) {
	rs, err := l.Providers.List()
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, r := range rs {
		if !r.Enabled {
			continue
		}
		s, _ := l.Providers.LatestSample(r.ID)
		item := map[string]any{"route": r.ID, "kind": r.Kind, "app": r.AppID, "state": providers.QuotaUnavailable, "reading": nil}
		if s != nil {
			c, _ := s["reading"].(*providers.Cap)
			item["reading"], item["last_updated"] = c, s["last_updated"]
			item["state"] = providers.QuotaState(c, s["last_updated"].(string), time.Now())
		}
		if r.Kind == providers.ClaudePlan || r.Kind == providers.ChatGPTPlan {
			item["note"] = "Plan quota is not exposed to the lab; shown as unavailable rather than zero."
		}
		out = append(out, item)
	}
	return map[string]any{"routes": out, "note": "Provider-wide limits include use outside the lab."}, nil
}

// pollQuotas refreshes OpenRouter readings for enabled keys only.
func (l *Lab) pollQuotas(ctx context.Context, manual bool) {
	rs, err := l.Providers.List()
	if err != nil {
		return
	}
	for _, r := range rs {
		if !r.Enabled || r.Kind != providers.OpenRouter || r.SecretRef == "" {
			continue
		}
		if !l.Poller.Allow(r.ID, false, manual) {
			continue
		}
		key, ok, _ := l.Secrets.Get(r.SecretRef)
		if !ok {
			continue
		}
		c, err := l.Providers.CheckOpenRouterKey(ctx, key)
		l.Poller.Result(r.ID, err)
		if err != nil {
			continue
		}
		_ = l.Providers.RecordSample(r.ID, c)
		r.Cap = c
		if !c.Verified {
			r.Enabled = false // cap removed at the provider: disable rather than run uncapped
			l.S.Audit("supervisor", "route.disabled.uncapped", r.ID, nil)
		}
		_ = l.Providers.Upsert(r, -1)
	}
}

// ---------- agent adapter (unix socket, scoped) ----------

func (l *Lab) adapterHandler() http.Handler {
	mux := http.NewServeMux()
	auth := func(fn func(http.ResponseWriter, *http.Request) (any, error)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")), []byte(l.adapterTok)) != 1 {
				writeErr(w, http.StatusUnauthorized, errors.New("adapter token required"))
				return
			}
			v, err := fn(w, r)
			if err != nil {
				writeErr(w, http.StatusBadRequest, errors.New(l.Redactor.String(err.Error())))
				return
			}
			writeJSON(w, v)
		}
	}
	mux.HandleFunc("GET /adapter/v1/inventory", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		return map[string]any{"host": l.Caps(), "engine": l.Probe()}, nil
	}))
	mux.HandleFunc("GET /adapter/v1/apps", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		apps, err := l.apps()
		for _, a := range apps {
			delete(a, "ui_url")
		}
		return apps, err
	}))
	mux.HandleFunc("GET /adapter/v1/recipes", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		var out []map[string]any
		for _, rc := range l.RecipeList() {
			out = append(out, map[string]any{"id": rc.ID, "name": rc.Name, "summary": rc.Summary, "routes": rc.Routes, "profiles": rc.Profiles,
				"compatibility": compat.Evaluate(rc, l.Caps(), l.policy(), nil)})
		}
		return out, nil
	}))
	mux.HandleFunc("POST /adapter/v1/assess", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			URL string `json:"url"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		as, err := l.Assessor.Assess(r.Context(), in.URL, l.Caps(), l.policy())
		return as, err
	}))
	mux.HandleFunc("POST /adapter/v1/plans", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in jobs.PlanRequest
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		in.RequestedBy = "agent"
		p, err := l.X.PlanInstall(r.Context(), in)
		if err != nil {
			return nil, err
		}
		return map[string]any{"plan_id": p.ID, "status": "proposed", "next": "The owner must review and approve this plan in the lab's management page. Agents cannot approve plans.",
			"summary": map[string]any{"app": p.AppID, "route": p.Route, "billing": p.Billing, "warnings": p.Warnings}}, nil
	}))
	mux.HandleFunc("GET /adapter/v1/operations/{id}", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		return l.operation(r.PathValue("id"))
	}))
	// Anything else (approve, secrets, grants, transfers) does not exist here.
	return mux
}
