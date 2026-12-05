package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/plan"
	"github.com/alexchwong/ai-trial-lab/internal/recipe"
	"github.com/alexchwong/ai-trial-lab/internal/registry"
	"github.com/alexchwong/ai-trial-lab/internal/secrets"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// PlanRequest asks for an install plan. Agents may create requests; only
// the owner can approve them.
type PlanRequest struct {
	RecipeID    string `json:"recipe_id"`
	Profile     string `json:"profile"`
	Route       string `json:"route"`
	MaxDownload int64  `json:"max_download_bytes,omitempty"`
	Model       string `json:"model,omitempty"` // model digest for runtimes that need one
	RequestedBy string `json:"-"`               // owner or agent
	kind        string // install (default) or update
}

// AppID returns the instance id for a recipe and profile.
func AppID(recipeID, profile string) string {
	if profile == "private" {
		return recipeID + "-private"
	}
	return recipeID
}

// PlanInstall resolves a recipe into an immutable plan awaiting approval.
func (x *Executor) PlanInstall(ctx context.Context, req PlanRequest) (plan.Plan, error) {
	r, err := x.Recipes(req.RecipeID)
	if err != nil {
		return plan.Plan{}, err
	}
	if probs := r.Validate(); len(probs) > 0 {
		var ms []string
		for _, p := range probs {
			ms = append(ms, p.Error())
		}
		return plan.Plan{}, fmt.Errorf("recipe is not executable: %s", strings.Join(ms, "; "))
	}
	if req.Profile == "" {
		req.Profile = r.Profiles[0]
	}
	if req.MaxDownload < 0 {
		return plan.Plan{}, errors.New("the maximum download must be positive")
	}
	if !contains(r.Profiles, req.Profile) {
		return plan.Plan{}, fmt.Errorf("%s does not support the %s profile", r.ID, req.Profile)
	}
	var route recipe.Route
	found := false
	for _, rt := range r.Routes {
		if rt.ID == req.Route {
			route, found = rt, true
		}
	}
	if !found {
		return plan.Plan{}, fmt.Errorf("route %q is not declared by %s", req.Route, r.ID)
	}
	appID := AppID(r.ID, req.Profile)
	if route.Experimental {
		if ok, _ := x.routeEnabled(route.ID, appID); !ok {
			return plan.Plan{}, fmt.Errorf("route %s is experimental and has not been enabled in Settings", route.ID)
		}
	}
	if route.ID == "openrouter" {
		if ok, _ := x.routeEnabled("openrouter", appID); !ok {
			return plan.Plan{}, errors.New("OpenRouter is disabled until you enable it for this app with a verified capped key")
		}
	}
	if req.Profile == "private" && route.ID != "local" && route.ID != "none" {
		return plan.Plan{}, errors.New("private instances only use local routes")
	}
	kind := req.kind
	if kind == "" {
		kind = "install"
	}
	p := plan.Plan{ID: store.NewID("plan"), AppID: appID, Kind: kind, Profile: req.Profile, RecipeID: r.ID, RecipeDigest: r.Digest(),
		Version: r.Version, Route: route.ID, Billing: route.Billing, InstallKind: r.InstallKind, MaxDownload: req.MaxDownload,
		Experimental: route.Experimental, Model: req.Model}
	switch r.InstallKind {
	case recipe.KindContainer:
		p.HostAccess = "container"
		if err := x.planContainer(ctx, r, &p); err != nil {
			return plan.Plan{}, err
		}
	case recipe.KindNativeInstaller, recipe.KindUserPackage:
		p.HostAccess = "host_account"
		if err := x.planNative(r, &p); err != nil {
			return plan.Plan{}, err
		}
	case recipe.KindExternalRuntime:
		p.HostAccess = "host_account"
		p.Effects = append(p.Effects, "Registers an existing application already on this computer; nothing is downloaded.")
		p.Warnings = append(p.Warnings, threatModelNotice)
		p.Disk.AppTransferBytes = 0
	case recipe.KindWebLink:
		p.HostAccess = "browser_upload"
		p.Effects = append(p.Effects, "Adds a shortcut that opens "+r.UI.URL+" in your browser. Files reach it only when you upload them; its own account and data rules apply.")
	default:
		return plan.Plan{}, fmt.Errorf("install kind %s is planned through its own action", r.InstallKind)
	}
	if r.Provenance.GeneratedBy != "curated" || !r.Provenance.Reviewed {
		p.Experimental = true
		p.Warnings = append(p.Warnings, "Experimental trial: this recipe was generated from "+r.Provenance.GeneratedBy+" sources and has not been reviewed. It gets no credentials; anything it asks you to sign into happens in its own page.")
	}
	if route.Experimental {
		p.Warnings = append(p.Warnings, "Experimental route: billing is unverified and may be charged as extra usage by the provider. Not covered by release testing.")
	}
	if p.Kind == "update" {
		p.Effects = append(p.Effects, "Saves the current configuration and a data snapshot first (temporary extra disk), and restores both if the update fails.")
	}
	p.Disk.FreeBytes = x.HostCaps().DataFreeMiB << 20
	p.Seal()
	return p, x.savePlan(p, req.RequestedBy)
}

const threatModelNotice = "Native apps run as your account. They can read everything the lab stores, including provider keys and the private workspace. Lab isolation applies only to container apps (spec v1.1 §6)."

func (x *Executor) planContainer(ctx context.Context, r *recipe.Recipe, p *plan.Plan) error {
	caps := x.HostCaps()
	arch := caps.Arch
	var transfer int64
	unknown := false
	for i, a := range r.Artifacts {
		d := plan.Download{Ref: a.Ref, Digest: a.Digest, Bytes: -1, Verify: "oci_digest"}
		if strings.HasPrefix(a.Ref, "ailab/") { // built locally from the shipped helper binary
			d.AlreadyLocal, d.Bytes, d.Verify = true, 0, "bundled"
			if dg, err := x.Eng.ImageDigest(ctx, a.Ref); err == nil {
				d.Digest = dg
			}
			p.Artifacts = append(p.Artifacts, d)
			continue
		}
		ref, err := registry.Parse(a.Ref)
		if err != nil {
			return fmt.Errorf("artifact %d: %w", i, err)
		}
		if a.Digest != "" {
			ref.Digest = a.Digest
		}
		if x.Resolver != nil {
			res, err := x.Resolver.Resolve(ctx, ref, "linux", arch)
			if err == nil {
				d.Digest = res.IndexDigest
				d.Bytes = res.CompressedBytes
				d.Estimated = false
			} else if a.Digest == "" {
				return fmt.Errorf("cannot pin %s to a digest: %v. Retry when online, or supply a pinned recipe", a.Ref, err)
			} else {
				p.Warnings = append(p.Warnings, "Could not read the size of "+a.Ref+" from its registry; size unknown.")
			}
		} else if a.Digest == "" {
			return fmt.Errorf("cannot pin %s: no registry access", a.Ref)
		}
		if d.Bytes < 0 && a.SizeBytes > 0 {
			d.Bytes, d.Estimated = a.SizeBytes, true
		}
		pinned := ref.Name() + "@" + d.Digest
		if _, err := x.Eng.ImageDigest(ctx, pinned); err == nil {
			d.AlreadyLocal = true
		}
		d.Ref = ref.Name()
		if d.Bytes < 0 {
			unknown = true
		} else if !d.AlreadyLocal {
			transfer += d.Bytes
		}
		p.Artifacts = append(p.Artifacts, d)
	}
	if unknown {
		p.Disk.AppTransferBytes, p.Disk.AfterExtractBytes, p.Disk.Estimated = -1, -1, true
		if p.MaxDownload <= 0 {
			p.Warnings = append(p.Warnings, "Download size is unknown. Choose a maximum download budget before approving; large artifacts stop at that limit.")
		}
	} else {
		p.Disk.AppTransferBytes = transfer
		p.Disk.AfterExtractBytes = transfer * 22 / 10 // compressed layers typically expand ~2x; marked as an estimate
		p.Disk.StagingBytes = transfer
		p.Disk.Estimated = true
	}
	inbox, outbox, err := x.Folders.EnsureAppFolders(p.AppID, p.Profile)
	if err != nil {
		return err
	}
	for _, m := range r.Mounts {
		var fid, path string
		switch m.Folder {
		case "app_inbox":
			fid, path = inbox.ID, inbox.Path
		case "app_outbox":
			fid, path = outbox.ID, outbox.Path
		default:
			f, err := x.Folders.RolePath(m.Folder, p.AppID)
			if err != nil {
				return err
			}
			fid, path = f.ID, f.Path
		}
		p.Mounts = append(p.Mounts, plan.MountPlan{FolderID: fid, Role: m.Folder, Path: path, Target: m.Target, Access: m.Access, Service: m.Service})
	}
	for _, s := range r.Services {
		if s.ModelTarget == "" {
			continue
		}
		if p.Model == "" {
			return errors.New("choose a model for " + r.Name + " (import an existing GGUF in Settings → Private models)")
		}
		if x.Models == nil {
			return errors.New("model inventory unavailable")
		}
		m, err := x.Models.Get(p.Model)
		if err != nil {
			return fmt.Errorf("model %s is not in the inventory", p.Model)
		}
		p.Mounts = append(p.Mounts, plan.MountPlan{FolderID: "model:" + m.Digest, Role: "model", Path: m.Path, Target: s.ModelTarget, Access: "read", Service: s.Name})
		p.Effects = append(p.Effects, fmt.Sprintf("Mounts model %s (%s %s, %d MiB) read-only.", filepath.Base(m.Path), m.Architecture, m.Quantisation, m.SizeBytes>>20))
	}
	for _, s := range r.Secrets {
		name := secrets.EntryName(s.Ref, p.AppID)
		if _, ok, _ := x.Secrets.Get(name); ok {
			p.SecretGrants = append(p.SecretGrants, name)
		}
	}
	for _, s := range r.Services {
		for _, e := range s.HardeningExceptions {
			p.Privileges = append(p.Privileges, s.Name+":"+e)
		}
	}
	p.Effects = append(p.Effects,
		fmt.Sprintf("Runs %d container service(s) with all capabilities dropped and no-new-privileges; web pages bound to this computer only.", len(r.Services)),
		"Removing the app later keeps its outputs and, by default, its data.")
	if p.Profile == "private" {
		p.Effects = append(p.Effects, "Private: the app runs on an internal network with no internet access and no cloud credentials; your browser reaches it through a local relay.")
	}
	return nil
}

func (x *Executor) planNative(r *recipe.Recipe, p *plan.Plan) error {
	t := nativeTarget(r, x.HostCaps().OS)
	if t == nil {
		return fmt.Errorf("%s has no native delivery for %s", r.ID, x.HostCaps().OS)
	}
	switch {
	case t.PackageManager != nil:
		p.Privileges = append(p.Privileges, "package_manager_install:"+t.PackageManager.Kind)
		p.Artifacts = append(p.Artifacts, plan.Download{Ref: t.PackageManager.Kind + ":" + t.PackageManager.ID, Bytes: -1, Verify: "package_manager"})
		p.Warnings = append(p.Warnings,
			"Verification is delegated to "+t.PackageManager.Kind+": the lab does not check the package's bytes or publisher itself.",
			"Download size is unknown and no lab download limit applies: "+t.PackageManager.Kind+" downloads what the package needs.")
	case t.URL != "":
		p.Privileges = append(p.Privileges, "run_native_installer")
		v := "sha256"
		if t.Signature != nil {
			v = "sha256+" + t.Signature.Type
		} else {
			p.Warnings = append(p.Warnings, "The installer is checked against the recipe's SHA-256 only; no publisher signature is verified.")
		}
		p.Artifacts = append(p.Artifacts, plan.Download{Ref: t.URL, Digest: "sha256:" + t.SHA256, Bytes: -1, Verify: v})
		if p.MaxDownload > 0 {
			p.Warnings = append(p.Warnings, fmt.Sprintf("Download size is unknown; the lab stops the download above %d MiB.", p.MaxDownload>>20))
		} else {
			p.Warnings = append(p.Warnings, "Download size is unknown and no lab download limit applies to this installer.")
		}
	}
	p.Disk.AppTransferBytes, p.Disk.AfterExtractBytes, p.Disk.Estimated = -1, -1, true
	p.Warnings = append(p.Warnings, threatModelNotice)
	switch t.Uninstall {
	case "vendor":
		p.Warnings = append(p.Warnings, "Removal is managed by the vendor's own uninstaller; the lab can only remove its shortcut.")
	case "none":
		p.Warnings = append(p.Warnings, "This app has no reliable uninstall path. Installing it cannot be fully undone.")
	}
	if r.Teardown.Irreversible != "" {
		p.Warnings = append(p.Warnings, "Irreversible: "+r.Teardown.Irreversible)
	}
	return nil
}

func nativeTarget(r *recipe.Recipe, osName string) *recipe.NativeTarget {
	if r.Native == nil {
		return nil
	}
	switch osName {
	case "windows":
		return r.Native.Windows
	case "darwin":
		return r.Native.Darwin
	default:
		return r.Native.Linux
	}
}

func (x *Executor) savePlan(p plan.Plan, by string) error {
	if by == "" {
		by = "owner"
	}
	b, _ := json.Marshal(p)
	_, _, err := x.S.DB.Exec(`INSERT INTO install_plan(id,app_id,kind,body_json,binding_digest,status,requested_by,created_at) VALUES(?,?,?,?,?,'proposed',?,?)`,
		p.ID, p.AppID, p.Kind, string(b), p.Digest, by, store.Now())
	if err == nil {
		x.S.Audit(by, "plan.proposed", p.ID, map[string]any{"app": p.AppID, "route": p.Route, "kind": p.Kind})
	}
	return err
}

// GetPlan loads a stored plan with its status and version.
func (x *Executor) GetPlan(id string) (plan.Plan, string, int64, error) {
	r, err := x.S.DB.QueryRow("SELECT body_json, status, version FROM install_plan WHERE id=?", id)
	if err != nil {
		return plan.Plan{}, "", 0, fmt.Errorf("plan %s: %w", id, err)
	}
	var p plan.Plan
	if err := json.Unmarshal([]byte(r.Str("body_json")), &p); err != nil {
		return p, "", 0, err
	}
	return p, r.Str("status"), r.Int("version"), nil
}

func (x *Executor) routeEnabled(kind, appID string) (bool, error) {
	rows, err := x.S.DB.Query("SELECT enabled, state, cap_json FROM provider_route WHERE kind=? AND (app_id=? OR app_id IS NULL)", kind, appID)
	if err != nil {
		return false, err
	}
	for _, r := range rows {
		if r.Int("enabled") != 1 {
			continue
		}
		if kind == "openrouter" {
			var c struct {
				Verified bool `json:"verified"`
			}
			_ = json.Unmarshal([]byte(r.Str("cap_json")), &c)
			if !c.Verified {
				continue // never label or enable an unverified cap
			}
		}
		return true, nil
	}
	return false, nil
}

// ErrConflict means another lifecycle operation holds the app.
var ErrConflict = errors.New("another operation is running for this app; wait for it to finish")

// Approve records the owner's approval once and starts the operation.
// Approving again returns the same operation (idempotent).
func (x *Executor) Approve(planID string, expectVersion int64, idemKey, actor string) (string, error) {
	if actor != "owner" {
		return "", errors.New("only the owner can approve plans")
	}
	var opID string
	var start bool
	err := x.S.DB.Tx(func(tx *sqlite.Tx) error {
		r, err := tx.QueryRow("SELECT body_json, status, version FROM install_plan WHERE id=?", planID)
		if err != nil {
			return fmt.Errorf("plan %s: %w", planID, err)
		}
		if idemKey != "" {
			if o, err := tx.QueryRow("SELECT id, plan_id FROM operation WHERE idempotency_key=?", idemKey); err == nil {
				if o.Str("plan_id") != planID {
					return errors.New("idempotency key reused for a different plan")
				}
				opID = o.Str("id")
				return nil
			}
		}
		if r.Str("status") == "approved" || r.Str("status") == "applied" {
			o, err := tx.QueryRow("SELECT id FROM operation WHERE plan_id=? ORDER BY created_at LIMIT 1", planID)
			if err == nil {
				opID = o.Str("id")
				return nil
			}
		}
		if r.Str("status") != "proposed" {
			return fmt.Errorf("plan is %s and cannot be approved", r.Str("status"))
		}
		if expectVersion >= 0 && r.Int("version") != expectVersion {
			return store.ErrStale
		}
		var p plan.Plan
		if err := json.Unmarshal([]byte(r.Str("body_json")), &p); err != nil {
			return err
		}
		if !p.Verify() {
			return errors.New("plan body does not match its approval digest; it was modified after it was proposed")
		}
		if p.Disk.AppTransferBytes < 0 && p.MaxDownload <= 0 && p.InstallKind == recipe.KindContainer {
			return errors.New("the download size is unknown: set a maximum download budget and prepare a replacement plan before approving")
		}
		if newer, err := tx.QueryRow("SELECT id FROM install_plan WHERE app_id=? AND status='proposed' AND created_at>(SELECT created_at FROM install_plan WHERE id=?) LIMIT 1", p.AppID, planID); err == nil {
			return fmt.Errorf("plan is stale: a newer plan %s exists for this app", newer.Str("id"))
		}
		if busy, err := tx.QueryRow("SELECT id FROM operation WHERE app_id=? AND state IN ('queued','running')", p.AppID); err == nil {
			return fmt.Errorf("%w (%s)", ErrConflict, busy.Str("id"))
		}
		opID = store.NewID("op")
		now := store.Now()
		if _, _, err := tx.Exec("UPDATE install_plan SET status='approved', approved_at=?, version=version+1 WHERE id=?", now, planID); err != nil {
			return err
		}
		var key any
		if idemKey != "" {
			key = idemKey
		}
		if _, _, err := tx.Exec(`INSERT INTO operation(id,plan_id,app_id,profile,kind,state,idempotency_key,created_at,updated_at) VALUES(?,?,?,?,?,'queued',?,?,?)`,
			opID, planID, p.AppID, p.Profile, p.Kind, key, now, now); err != nil {
			return err
		}
		start = true
		return nil
	})
	if err != nil {
		return "", err
	}
	if start {
		x.S.Audit("owner", "plan.approved", planID, map[string]string{"operation": opID})
		x.start(opID)
	}
	return opID, nil
}

// ReplaceWithBudget prepares a replacement for a proposed container plan
// whose download size is unknown, binding the owner's positive budget, and
// supersedes the old proposal so it can no longer be approved.
func (x *Executor) ReplaceWithBudget(ctx context.Context, planID string, budget int64) (plan.Plan, error) {
	if budget <= 0 {
		return plan.Plan{}, errors.New("enter a positive maximum download")
	}
	old, st, _, err := x.GetPlan(planID)
	if err != nil {
		return plan.Plan{}, err
	}
	if st != "proposed" {
		return plan.Plan{}, fmt.Errorf("plan is %s; only a proposed plan can be replaced", st)
	}
	if old.InstallKind != recipe.KindContainer || old.Disk.AppTransferBytes >= 0 {
		return plan.Plan{}, errors.New("a download budget applies only to container plans whose download size is unknown")
	}
	p, err := x.PlanInstall(ctx, PlanRequest{RecipeID: old.RecipeID, Profile: old.Profile, Route: old.Route, Model: old.Model,
		MaxDownload: budget, RequestedBy: "owner", kind: old.Kind})
	if err != nil {
		return p, err
	}
	if old.Kind == "update" {
		if last, err := x.S.DB.QueryRow("SELECT body_json FROM install_plan WHERE app_id=? AND status='applied' ORDER BY created_at DESC LIMIT 1", old.AppID); err == nil {
			var prev plan.Plan
			if json.Unmarshal([]byte(last.Str("body_json")), &prev) == nil {
				p.Warnings = append(p.Warnings, RevisionReasons(prev, p)...)
				p.Seal()
				b, _ := json.Marshal(p)
				_, _, _ = x.S.DB.Exec("UPDATE install_plan SET body_json=?, binding_digest=? WHERE id=?", string(b), p.Digest, p.ID)
			}
		}
	}
	_, _, err = x.S.DB.Exec("UPDATE install_plan SET status='superseded', version=version+1 WHERE id=? AND status='proposed'", planID)
	x.S.Audit("owner", "plan.replaced", planID, map[string]any{"replacement": p.ID, "max_download_bytes": budget})
	return p, err
}

// Cancel cancels a proposed plan.
func (x *Executor) Cancel(planID string) error {
	_, n, err := x.S.DB.Exec("UPDATE install_plan SET status='cancelled', version=version+1 WHERE id=? AND status='proposed'", planID)
	if err == nil && n == 0 {
		return errors.New("only proposed plans can be cancelled")
	}
	return err
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
