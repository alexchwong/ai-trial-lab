// Package jobs plans, approves and executes lifecycle operations with a
// persistent journal: intent is recorded before each side effect, and after
// a crash the supervisor reconciles observed state (spec §5).
package jobs

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/compose"
	"github.com/alexchwong/ai-trial-lab/internal/config"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/folders"
	"github.com/alexchwong/ai-trial-lab/internal/host"
	"github.com/alexchwong/ai-trial-lab/internal/hostact"
	"github.com/alexchwong/ai-trial-lab/internal/models"
	"github.com/alexchwong/ai-trial-lab/internal/plan"
	"github.com/alexchwong/ai-trial-lab/internal/recipe"
	"github.com/alexchwong/ai-trial-lab/internal/redact"
	"github.com/alexchwong/ai-trial-lab/internal/registry"
	"github.com/alexchwong/ai-trial-lab/internal/secrets"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// Resolver resolves image references (registry.Client in production).
type Resolver interface {
	Resolve(ctx context.Context, ref registry.Ref, osName, arch string) (registry.Resolution, error)
}

// Executor runs operations.
type Executor struct {
	S           *store.Store
	Eng         engine.Engine
	Paths       config.Paths
	Folders     *folders.Manager
	Secrets     *secrets.Store
	Models      *models.Inventory
	Host        hostact.Host
	Recipes     func(id string) (*recipe.Recipe, error)
	Resolver    Resolver
	HostCaps    func() host.Capabilities
	HelperImage string
	AgentBinary string // static helper binary mounted as the agent's adapter CLI
	MgmtOrigin  func() string // management UI origin, for the private relay hand-over
	Bus         *Bus
	HTTP        *http.Client
	Redactor    redact.Redactor
	ReadyTimeout time.Duration

	locks sync.Map // app id → *sync.Mutex
	wg    sync.WaitGroup
}

// Wait blocks until running operations finish (tests and shutdown).
func (x *Executor) Wait() { x.wg.Wait() }

func (x *Executor) lock(appID string) (*sync.Mutex, bool) {
	m, _ := x.locks.LoadOrStore(appID, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	return mu, mu.TryLock()
}

func (x *Executor) start(opID string) {
	x.wg.Add(1)
	go func() {
		defer x.wg.Done()
		_ = x.Run(context.Background(), opID)
	}()
}

type opCtx struct {
	id      string
	plan    plan.Plan
	recipe  *recipe.Recipe
	done    map[string]bool
	seq     int
	effects []string
	// holdState defers the final operation state (used while an update
	// rolls back, so the UI never shows "failed" before rollback ends).
	holdState bool
}

// Run executes (or resumes) an operation. Steps already journalled as done
// are skipped, so a resumed operation continues where it stopped.
func (x *Executor) Run(ctx context.Context, opID string) error {
	o, err := x.S.DB.QueryRow("SELECT * FROM operation WHERE id=?", opID)
	if err != nil {
		return err
	}
	mu, ok := x.lock(o.Str("app_id"))
	if !ok {
		return ErrConflict
	}
	defer mu.Unlock()
	oc := &opCtx{id: opID, done: map[string]bool{}}
	steps, _ := x.S.DB.Query("SELECT seq, name, state FROM operation_step WHERE operation_id=? ORDER BY seq", opID)
	for _, s := range steps {
		if s.Str("state") == "done" || s.Str("state") == "skipped" {
			oc.done[s.Str("name")] = true
		}
		if int(s.Int("seq")) > oc.seq {
			oc.seq = int(s.Int("seq"))
		}
	}
	if pid := o.Str("plan_id"); pid != "" {
		p, _, _, err := x.GetPlan(pid)
		if err != nil {
			return x.fail(oc, "load plan", err)
		}
		oc.plan = p
		if p.RecipeID != "" {
			if oc.recipe, err = x.Recipes(p.RecipeID); err != nil {
				return x.fail(oc, "load recipe", err)
			}
			if oc.recipe.Digest() != p.RecipeDigest {
				return x.fail(oc, "load recipe", errors.New("the recipe changed since approval; a revised plan is required"))
			}
		}
	}
	x.setOp(opID, "running", "")
	switch o.Str("kind") {
	case "install":
		err = x.runInstall(ctx, oc)
	case "update":
		err = x.runUpdate(ctx, oc)
	case "remove":
		err = x.runRemove(ctx, oc, o.Str("app_id"), false)
	case "delete_data":
		err = x.runRemove(ctx, oc, o.Str("app_id"), true)
	default:
		err = fmt.Errorf("unknown operation kind %s", o.Str("kind"))
	}
	if err != nil {
		return err
	}
	x.setOp(opID, "succeeded", "")
	if oc.plan.ID != "" {
		_, _, _ = x.S.DB.Exec("UPDATE install_plan SET status='applied', version=version+1 WHERE id=?", oc.plan.ID)
	}
	return nil
}

// step journals intent, runs fn and records the outcome.
func (x *Executor) step(oc *opCtx, name string, fn func() (string, error)) error {
	if oc.done[name] {
		return nil
	}
	oc.seq++
	seq := oc.seq
	if _, _, err := x.S.DB.Exec("INSERT INTO operation_step(operation_id,seq,name,state,started_at) VALUES(?,?,?,'intent',?)",
		oc.id, seq, name, store.Now()); err != nil {
		return err
	}
	x.Bus.Publish(Event{Operation: oc.id, Seq: seq, Step: name, State: "running"})
	detail, err := fn()
	state := "done"
	if err != nil {
		state = "failed"
		detail = x.Redactor.String(err.Error())
	}
	eff, _ := json.Marshal(oc.effects)
	_, _, _ = x.S.DB.Exec("UPDATE operation_step SET state=?, detail=?, side_effects=?, finished_at=? WHERE operation_id=? AND seq=?",
		state, detail, string(eff), store.Now(), oc.id, seq)
	x.Bus.Publish(Event{Operation: oc.id, Seq: seq, Step: name, State: state, Detail: detail})
	if err != nil {
		return x.fail(oc, name, err)
	}
	oc.done[name] = true
	return nil
}

func (x *Executor) fail(oc *opCtx, stepName string, err error) error {
	msg := x.Redactor.String(fmt.Sprintf("%s: %v", stepName, err))
	if oc.holdState {
		return errors.New(msg)
	}
	x.setOp(oc.id, "failed", msg)
	if oc.plan.AppID != "" {
		x.setAppState(oc.plan.AppID, "failed")
	}
	x.S.Audit("supervisor", "operation.failed", oc.id, map[string]any{"step": stepName, "side_effects": oc.effects})
	return errors.New(msg)
}

func (x *Executor) setOp(id, state, errMsg string) {
	_, _, _ = x.S.DB.Exec("UPDATE operation SET state=?, error=?, updated_at=?, version=version+1 WHERE id=?", state, nullable(errMsg), store.Now(), id)
	x.Bus.Publish(Event{Operation: id, Step: "operation", State: state, Detail: errMsg})
}

func (x *Executor) setAppState(appID, state string) {
	_, _, _ = x.S.DB.Exec("UPDATE app SET state=?, updated_at=?, version=version+1 WHERE id=?", state, store.Now(), appID)
}

// ---------- install ----------

func (x *Executor) runInstall(ctx context.Context, oc *opCtx) error {
	p, r := oc.plan, oc.recipe
	if err := x.step(oc, "register", func() (string, error) { return "", x.registerApp(p, r, "installing") }); err != nil {
		return err
	}
	if err := x.step(oc, "validate_host", func() (string, error) { return x.validateHost(ctx, p) }); err != nil {
		return err
	}
	switch r.InstallKind {
	case recipe.KindContainer:
		return x.installContainer(ctx, oc)
	case recipe.KindNativeInstaller, recipe.KindUserPackage:
		return x.installNative(ctx, oc)
	case recipe.KindExternalRuntime:
		if err := x.step(oc, "detect", func() (string, error) {
			t := nativeTarget(r, x.HostCaps().OS)
			if t == nil {
				return "", errors.New("no detection rule for this platform")
			}
			if found := hostact.DetectAny(t.DetectPaths); found != "" {
				_, _, err := x.S.DB.Exec("UPDATE app SET ui_url=? WHERE id=?", "native:"+t.Launch, p.AppID)
				return "found " + found, err
			}
			return "", errors.New("the application was not found on this computer; install it first, then register it")
		}); err != nil {
			return err
		}
		return x.step(oc, "ready", func() (string, error) { x.setAppState(p.AppID, "ready"); return "registered existing installation", nil })
	case recipe.KindWebLink:
		return x.step(oc, "ready", func() (string, error) {
			_, _, err := x.S.DB.Exec("UPDATE app SET ui_url=?, state='ready' WHERE id=?", r.UI.URL, p.AppID)
			return "web shortcut registered", err
		})
	}
	return fmt.Errorf("unsupported install kind %s", r.InstallKind)
}

func (x *Executor) registerApp(p plan.Plan, r *recipe.Recipe, state string) error {
	now := store.Now()
	_, _, err := x.S.DB.Exec(`INSERT INTO app(id,profile,name,recipe_id,recipe_digest,install_kind,state,installed_version,compose_project,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET state=excluded.state, recipe_digest=excluded.recipe_digest, updated_at=excluded.updated_at, version=version+1`,
		p.AppID, p.Profile, r.Name, r.ID, p.RecipeDigest, r.InstallKind, state, p.Version, Project(p.AppID), now, now)
	return err
}

// Project returns the compose project name for an app instance.
func Project(appID string) string { return "ailab-" + appID }

func (x *Executor) validateHost(ctx context.Context, p plan.Plan) (string, error) {
	caps := x.HostCaps()
	need := p.Disk.AfterExtractBytes + p.Disk.StagingBytes
	if p.Disk.AfterExtractBytes < 0 {
		need = p.MaxDownload * 2
	}
	free := caps.DataFreeMiB << 20
	if free > 0 && need > 0 && need > free {
		return "", fmt.Errorf("not enough free space: need about %d MiB, %d MiB available", need>>20, free>>20)
	}
	if p.InstallKind != recipe.KindContainer {
		return fmt.Sprintf("free space %d MiB", caps.DataFreeMiB), nil
	}
	pr := x.Eng.Probe(ctx)
	if !pr.Reachable || !pr.Local {
		return "", fmt.Errorf("container engine unavailable: %s", strings.Join(pr.Problems, "; "))
	}
	if p.Profile == "private" && !pr.PrivateCapable {
		return "", fmt.Errorf("Private needs Docker Engine %d.%d.%d or later; this engine is %s", engine.MinPrivateVersion[0], engine.MinPrivateVersion[1], engine.MinPrivateVersion[2], pr.ServerVersion)
	}
	return fmt.Sprintf("engine %s, free space %d MiB", pr.ServerVersion, caps.DataFreeMiB), nil
}

func (x *Executor) installContainer(ctx context.Context, oc *opCtx) error {
	p, r := oc.plan, oc.recipe
	if err := x.step(oc, "stage_verify", func() (string, error) { return x.stageImages(ctx, oc) }); err != nil {
		return err
	}
	var hostPorts map[string]int
	if err := x.step(oc, "create_start", func() (string, error) {
		var err error
		hostPorts, err = x.createStart(ctx, oc)
		return "", err
	}); err != nil {
		return err
	}
	if hostPorts == nil {
		hostPorts, _ = x.loadPorts(p.AppID)
	}
	if err := x.step(oc, "verify_mounts", func() (string, error) { return x.verifyMounts(ctx, p) }); err != nil {
		return err
	}
	if r.Health != nil {
		if err := x.step(oc, "readiness", func() (string, error) { return x.runCheck(ctx, p, r, *r.Health, hostPorts, true) }); err != nil {
			return err
		}
	}
	if r.FunctionalTest != nil {
		if err := x.step(oc, "functional_test", func() (string, error) {
			d, err := x.runCheck(ctx, p, r, *r.FunctionalTest, hostPorts, false)
			res := "pass"
			if err != nil {
				res = "fail"
			}
			x.recordVerification(p, r, "functional_test", res, d)
			return d, err
		}); err != nil {
			return err
		}
	}
	return x.step(oc, "ready", func() (string, error) {
		url := x.uiURL(p, r, hostPorts)
		_, _, err := x.S.DB.Exec("UPDATE app SET state='ready', ui_url=?, installed_version=?, updated_at=?, version=version+1 WHERE id=?",
			url, p.Version, store.Now(), p.AppID)
		return url, err
	})
}

func (x *Executor) stageImages(ctx context.Context, oc *opCtx) (string, error) {
	var pulled, local []string
	var total int64
	for _, a := range oc.plan.Artifacts {
		if a.AlreadyLocal {
			local = append(local, a.Ref)
			continue
		}
		if a.Bytes > 0 {
			total += a.Bytes
		}
		if oc.plan.MaxDownload > 0 && total > oc.plan.MaxDownload {
			return "", fmt.Errorf("download would exceed the approved budget of %d MiB", oc.plan.MaxDownload>>20)
		}
		pinned := a.Ref + "@" + a.Digest
		oc.effects = append(oc.effects, "pulled image "+pinned)
		if err := x.Eng.Pull(ctx, pinned); err != nil {
			return "", err
		}
		got, err := x.Eng.ImageDigest(ctx, pinned)
		if err != nil || got != a.Digest {
			return "", fmt.Errorf("pulled image digest %q does not match approved %s", got, a.Digest)
		}
		pulled = append(pulled, pinned)
	}
	return fmt.Sprintf("verified %d pulled, %d already present", len(pulled), len(local)), nil
}

func (x *Executor) createStart(ctx context.Context, oc *opCtx) (map[string]int, error) {
	p, r := oc.plan, oc.recipe
	ports, err := x.loadPorts(p.AppID)
	if err != nil {
		return nil, err
	}
	for _, s := range r.Services {
		for _, pt := range s.Ports {
			k := fmt.Sprintf("%s/%d", s.Name, pt.Container)
			if ports[k] == 0 {
				if ports[k], err = freePort(); err != nil {
					return nil, err
				}
			}
		}
	}
	in := compose.Input{Project: Project(p.AppID), AppID: p.AppID, Profile: p.Profile, PlanID: p.ID, Recipe: r,
		Images: map[int]string{}, FolderPaths: map[string]string{}, AuthRoot: x.Paths.Auth, HostPorts: ports,
		SecretFiles: map[string]string{}, EnvFiles: map[string]string{}, UID: os.Getuid(), GID: os.Getgid()}
	for i, a := range p.Artifacts {
		if strings.HasPrefix(a.Ref, "ailab/") {
			in.Images[i] = a.Ref
		} else {
			in.Images[i] = a.Ref + "@" + a.Digest
		}
	}
	for _, m := range p.Mounts {
		if m.Role == "model" {
			in.ModelPath = m.Path
			continue
		}
		in.FolderPaths[m.Role] = m.Path
	}
	if x.AgentBinary != "" {
		in.AdapterSocket, _ = x.Paths.SocketPath("adapter.sock")
		in.AdapterToken = filepath.Join(x.Paths.Run, "adapter-token")
		in.AgentBinary = x.AgentBinary
	}
	for _, mp := range r.ManagedPaths {
		if mp.Kind == "auth" {
			d := filepath.Join(x.Paths.Auth, p.AppID, mp.Name)
			if err := os.MkdirAll(d, 0o700); err != nil {
				return nil, err
			}
			oc.effects = append(oc.effects, "created auth directory "+mp.Name)
		}
	}
	runDir := filepath.Join(x.Paths.Run, p.AppID)
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return nil, err
	}
	for _, s := range r.Secrets {
		name := secrets.EntryName(s.Ref, p.AppID)
		if !contains(p.SecretGrants, name) {
			continue
		}
		if s.File != "" {
			f := filepath.Join(runDir, "secret-"+s.Ref)
			if err := x.Secrets.WriteGrantFile(name, f, ""); err != nil {
				return nil, err
			}
			in.SecretFiles[s.Ref] = f
		} else if s.Env != "" {
			f := filepath.Join(runDir, "env-"+s.Service)
			if err := x.Secrets.WriteGrantFile(name, f, s.Env); err != nil {
				return nil, err
			}
			in.EnvFiles[s.Service] = f
		}
	}
	if p.Profile == "private" && r.UI.Type == "browser" {
		k := "ailab-relay/8080"
		if ports[k] == 0 {
			if ports[k], err = freePort(); err != nil {
				return nil, err
			}
		}
		in.RelayPort = ports[k]
		in.HelperImage = x.HelperImage
		in.RelayToken = filepath.Join(runDir, "relay-token")
		if _, err := os.Stat(in.RelayToken); err != nil {
			if err := os.WriteFile(in.RelayToken, []byte(randomToken()), 0o600); err != nil {
				return nil, err
			}
		}
		in.RelayOrigin = fmt.Sprintf("http://private.localhost:%d", in.RelayPort)
		in.AuthOrigin = x.MgmtOrigin()
		in.RelayAllow = []string{"/"}
	}
	if err := x.savePorts(p.AppID, ports); err != nil {
		return nil, err
	}
	rendered, err := compose.Render(in)
	if err != nil {
		return nil, err
	}
	if probs := compose.Audit(rendered.JSON); len(probs) > 0 {
		return nil, fmt.Errorf("generated project failed the safety audit: %s", strings.Join(probs, "; "))
	}
	dir := filepath.Join(x.Paths.Projects, p.AppID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	file := filepath.Join(dir, "compose.json")
	if old, err := os.ReadFile(file); err == nil {
		_ = os.WriteFile(filepath.Join(dir, "compose.prior.json"), old, 0o600)
	}
	if err := os.WriteFile(file, rendered.JSON, 0o600); err != nil {
		return nil, err
	}
	for _, m := range p.Mounts {
		if m.Role != "model" {
			_ = x.Folders.SetGrant(m.FolderID, p.AppID, m.Access, m.Target, -1)
		}
	}
	oc.effects = append(oc.effects, "wrote project "+Project(p.AppID), "started containers")
	if _, err := x.Eng.Compose(ctx, Project(p.AppID), file, "up", "--detach", "--no-build", "--pull", "never", "--remove-orphans"); err != nil {
		return nil, err
	}
	return ports, nil
}

func (x *Executor) verifyMounts(ctx context.Context, p plan.Plan) (string, error) {
	cs, err := x.Eng.InspectProject(ctx, Project(p.AppID))
	if err != nil {
		return "", err
	}
	if len(cs) == 0 {
		return "", errors.New("no containers were created")
	}
	want := map[string]plan.MountPlan{}
	for _, m := range p.Mounts {
		want[filepath.Clean(m.Path)+"|"+m.Target] = m
	}
	for _, c := range cs {
		if c.Privileged || strings.HasPrefix(c.NetworkMode, "host") {
			return "", fmt.Errorf("%s is running with privileges that were not approved", c.Service)
		}
		for _, capName := range c.CapAdd {
			if !capApproved(p, c.Service, capName) {
				return "", fmt.Errorf("%s has capability %s that was not approved", c.Service, capName)
			}
		}
		for _, m := range c.Mounts {
			if m.Type != "bind" {
				continue
			}
			if strings.HasPrefix(m.Source, x.Paths.Auth) || strings.HasPrefix(m.Source, x.Paths.Run) {
				continue
			}
			w, ok := want[filepath.Clean(m.Source)+"|"+m.Destination]
			if !ok {
				return "", fmt.Errorf("%s has an unapproved mount %s", c.Service, m.Source)
			}
			if m.RW && w.Access == "read" {
				return "", fmt.Errorf("%s mounted %s writable; approved read-only", c.Service, w.Role)
			}
		}
	}
	for _, m := range p.Mounts {
		if m.Role == "model" {
			if x.Models != nil {
				_ = x.Models.Reference(strings.TrimPrefix(m.FolderID, "model:"), p.AppID, "runtime")
			}
			continue
		}
		_ = x.Folders.ConfirmGrant(m.FolderID, p.AppID)
	}
	return fmt.Sprintf("%d container(s) match the approved mount plan", len(cs)), nil
}

func capApproved(p plan.Plan, service, capName string) bool {
	capName = strings.TrimPrefix(strings.ToUpper(capName), "CAP_")
	for _, pr := range p.Privileges {
		switch pr {
		case service + ":chown_capability":
			if capName == "CHOWN" {
				return true
			}
		case service + ":setuid_capability":
			if capName == "SETUID" || capName == "SETGID" {
				return true
			}
		}
	}
	return false
}

func (x *Executor) uiURL(p plan.Plan, r *recipe.Recipe, ports map[string]int) string {
	if r.UI.Type != "browser" {
		return ""
	}
	if p.Profile == "private" {
		return fmt.Sprintf("http://private.localhost:%d%s", ports["ailab-relay/8080"], r.UI.Path)
	}
	return fmt.Sprintf("http://app-%s.localhost:%d%s", p.AppID, ports[fmt.Sprintf("%s/%d", r.UI.Service, r.UI.Port)], r.UI.Path)
}

// runCheck executes a readiness or functional check. Private services have
// no published ports, so their checks run in a helper container attached
// to the private internal network.
func (x *Executor) runCheck(ctx context.Context, p plan.Plan, r *recipe.Recipe, c recipe.Check, ports map[string]int, retry bool) (string, error) {
	timeout := time.Duration(c.TimeoutS) * time.Second
	if timeout == 0 {
		timeout = 120 * time.Second
	}
	if x.ReadyTimeout > 0 && x.ReadyTimeout < timeout {
		timeout = x.ReadyTimeout
	}
	deadline := time.Now().Add(timeout)
	var last error
	for {
		d, err := x.checkOnce(ctx, p, r, c, ports)
		if err == nil {
			return d, nil
		}
		last = err
		if !retry || time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return "", fmt.Errorf("%s check failed: %w", c.Kind, last)
}

func (x *Executor) checkOnce(ctx context.Context, p plan.Plan, r *recipe.Recipe, c recipe.Check, ports map[string]int) (string, error) {
	switch c.Kind {
	case "exec":
		file := filepath.Join(x.Paths.Projects, p.AppID, "compose.json")
		out, err := x.Eng.Compose(ctx, Project(p.AppID), file, append([]string{"exec", "-T", c.Service}, c.Exec...)...)
		if err != nil {
			return "", err
		}
		if c.ExpectBody != "" && !strings.Contains(string(out), c.ExpectBody) {
			return "", fmt.Errorf("output did not contain %q", c.ExpectBody)
		}
		return "exec ok", nil
	case "http", "inference":
		port := 0
		for _, s := range r.Services {
			if s.Name == c.Service && len(s.Ports) > 0 {
				port = s.Ports[0].Container
			}
		}
		if p.Profile == "private" {
			url := fmt.Sprintf("http://%s:%d%s", c.Service, port, c.Path)
			args := []string{"run", "--rm", "--network", "ailab-private-" + p.AppID, "--cap-drop", "ALL", "--security-opt", "no-new-privileges:true",
				"--read-only", "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), x.HelperImage, "http-check", "--url", url,
				"--method", def(c.Method, "GET"), "--expect-status", strconv.Itoa(def0(c.ExpectStatus, 200)), "--expect-body", c.ExpectBody, "--body", c.Body}
			out, _, err := x.Eng.R.Run(ctx, nil, args...)
			if err != nil {
				return "", err
			}
			return strings.TrimSpace(string(out)), nil
		}
		hp := ports[fmt.Sprintf("%s/%d", c.Service, port)]
		url := fmt.Sprintf("http://127.0.0.1:%d%s", hp, c.Path)
		var body io.Reader
		if c.Body != "" {
			body = strings.NewReader(c.Body)
		}
		req, _ := http.NewRequestWithContext(ctx, def(c.Method, "GET"), url, body)
		if c.Body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		hc := x.HTTP
		if hc == nil {
			hc = &http.Client{Timeout: 60 * time.Second}
		}
		resp, err := hc.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode != def0(c.ExpectStatus, 200) {
			return "", fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		if c.ExpectBody != "" && !strings.Contains(string(b), c.ExpectBody) {
			return "", fmt.Errorf("response did not contain %q", c.ExpectBody)
		}
		return fmt.Sprintf("HTTP %d from %s", resp.StatusCode, c.Path), nil
	}
	return "", fmt.Errorf("unknown check kind %q", c.Kind)
}

func (x *Executor) recordVerification(p plan.Plan, r *recipe.Recipe, feature, result, detail string) {
	caps := x.HostCaps()
	_, _, _ = x.S.DB.Exec("INSERT INTO verification(app_id,app_version,platform,route,feature,result,detail,verified_at) VALUES(?,?,?,?,?,?,?,?)",
		p.AppID, p.Version, caps.OS+"/"+caps.Arch, p.Route, feature, result, x.Redactor.String(detail), store.Now())
}

// ---------- native ----------

func (x *Executor) installNative(ctx context.Context, oc *opCtx) error {
	p, r := oc.plan, oc.recipe
	t := nativeTarget(r, x.HostCaps().OS)
	if t == nil {
		return x.fail(oc, "native", errors.New("no native delivery for this platform"))
	}
	if t.PackageManager != nil {
		if err := x.step(oc, "package_install", func() (string, error) {
			oc.effects = append(oc.effects, "installed "+t.PackageManager.Kind+" package "+t.PackageManager.ID)
			return "", x.Host.PackageInstall(ctx, t.PackageManager.Kind, t.PackageManager.ID)
		}); err != nil {
			return err
		}
	} else {
		var staged string
		if err := x.step(oc, "stage_verify", func() (string, error) {
			var err error
			staged, err = x.downloadVerified(ctx, t.URL, t.SHA256, p.MaxDownload)
			if err != nil {
				return "", err
			}
			oc.effects = append(oc.effects, "downloaded installer to staging")
			if t.Signature != nil {
				pub, err := x.Host.VerifySignature(staged, t.Signature.Type, t.Signature.Publisher)
				if err != nil {
					return "", err
				}
				return "signature verified: " + pub, nil
			}
			return "sha256 verified (no publisher signature)", nil
		}); err != nil {
			return err
		}
		if err := x.step(oc, "run_installer", func() (string, error) {
			oc.effects = append(oc.effects, "started vendor installer")
			return "vendor installer opened; complete it on screen", x.Host.Launch(staged)
		}); err != nil {
			return err
		}
	}
	if err := x.step(oc, "detect", func() (string, error) {
		deadline := time.Now().Add(10 * time.Minute)
		for time.Now().Before(deadline) {
			if t.PackageManager != nil {
				if ok, _ := x.Host.PackageInstalled(ctx, t.PackageManager.Kind, t.PackageManager.ID); ok {
					return "package present", nil
				}
			}
			if f := hostact.DetectAny(t.DetectPaths); f != "" {
				return "found " + f, nil
			}
			if len(t.DetectPaths) == 0 && t.PackageManager == nil {
				return "no detection rule; assuming installed", nil
			}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(5 * time.Second):
			}
		}
		return "", errors.New("installation was not detected")
	}); err != nil {
		return err
	}
	return x.step(oc, "ready", func() (string, error) {
		_, _, err := x.S.DB.Exec("UPDATE app SET state='ready', ui_url=?, updated_at=? WHERE id=?", "native:"+t.Launch, store.Now(), p.AppID)
		return "", err
	})
}

func (x *Executor) downloadVerified(ctx context.Context, url, wantSHA string, budget int64) (string, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	hc := x.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Minute}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("download returned %s", resp.Status)
	}
	if budget > 0 && resp.ContentLength > budget {
		return "", fmt.Errorf("download is %d MiB, above the approved budget", resp.ContentLength>>20)
	}
	if err := os.MkdirAll(x.Paths.Staging, 0o700); err != nil {
		return "", err
	}
	name := filepath.Base(req.URL.Path)
	if name == "" || name == "/" || name == "." {
		name = "download"
	}
	f, err := os.CreateTemp(x.Paths.Staging, "dl-*-"+name)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	var r io.Reader = resp.Body
	if budget > 0 {
		r = io.LimitReader(resp.Body, budget+1)
	}
	n, err := io.Copy(io.MultiWriter(f, h), r)
	f.Close()
	if err == nil && budget > 0 && n > budget {
		err = errors.New("download exceeded the approved budget")
	}
	if err == nil && hex.EncodeToString(h.Sum(nil)) != strings.ToLower(wantSHA) {
		err = errors.New("checksum does not match the recipe")
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// ---------- remove / delete data ----------

// RequestLifecycle creates an operation that needs no new approval (stop,
// remove keeping data) or that was confirmed with a preview (delete data).
func (x *Executor) RequestLifecycle(appID, kind string) (string, error) {
	if kind != "remove" && kind != "delete_data" {
		return "", errors.New("unknown lifecycle action")
	}
	opID := store.NewID("op")
	err := x.S.DB.Tx(func(tx *sqlite.Tx) error {
		a, err := tx.QueryRow("SELECT profile FROM app WHERE id=?", appID)
		if err != nil {
			return fmt.Errorf("app %s: %w", appID, err)
		}
		if _, err := tx.QueryRow("SELECT id FROM operation WHERE app_id=? AND state IN ('queued','running')", appID); err == nil {
			return ErrConflict
		}
		now := store.Now()
		_, _, err = tx.Exec(`INSERT INTO operation(id,app_id,profile,kind,state,created_at,updated_at) VALUES(?,?,?,?,'queued',?,?)`,
			opID, appID, a.Str("profile"), kind, now, now)
		return err
	})
	if err != nil {
		return "", err
	}
	x.S.Audit("owner", "app."+kind, appID, nil)
	x.start(opID)
	return opID, nil
}

func (x *Executor) runRemove(ctx context.Context, oc *opCtx, appID string, deleteData bool) error {
	a, err := x.S.DB.QueryRow("SELECT * FROM app WHERE id=?", appID)
	if err != nil {
		return x.fail(oc, "load app", err)
	}
	file := filepath.Join(x.Paths.Projects, appID, "compose.json")
	if a.Str("install_kind") == recipe.KindContainer {
		if err := x.step(oc, "stop_services", func() (string, error) {
			if _, err := os.Stat(file); err != nil {
				return "no project file; nothing running", nil
			}
			oc.effects = append(oc.effects, "stopped and removed containers (volumes kept)")
			_, err := x.Eng.Compose(ctx, Project(appID), file, "down", "--remove-orphans")
			return "", err
		}); err != nil {
			return err
		}
	} else if a.Str("install_kind") == recipe.KindNativeInstaller || a.Str("install_kind") == recipe.KindUserPackage {
		r, _ := x.Recipes(a.Str("recipe_id"))
		if r != nil {
			if t := nativeTarget(r, x.HostCaps().OS); t != nil && t.PackageManager != nil && t.Uninstall == "package_manager" {
				if err := x.step(oc, "package_uninstall", func() (string, error) {
					return "", x.Host.PackageUninstall(ctx, t.PackageManager.Kind, t.PackageManager.ID)
				}); err != nil {
					return err
				}
			} else {
				_ = x.step(oc, "vendor_removal_notice", func() (string, error) {
					return "Removed the lab's shortcut only. Use the vendor's uninstaller to remove the application itself.", nil
				})
			}
		}
	}
	if deleteData {
		if err := x.step(oc, "delete_app_data", func() (string, error) {
			var removed []string
			if out, _, err := x.Eng.R.Run(ctx, nil, "volume", "ls", "-q", "--filter", "label=ailab.app="+appID); err == nil {
				for _, v := range strings.Fields(string(out)) {
					if _, _, err := x.Eng.R.Run(ctx, nil, "volume", "rm", v); err != nil {
						return "", err
					}
					removed = append(removed, v)
				}
			}
			oc.effects = append(oc.effects, "deleted app data volumes")
			return "removed volumes: " + strings.Join(removed, ", ") + ". Outputs, auth and other apps' data were kept.", nil
		}); err != nil {
			return err
		}
	}
	return x.step(oc, "unregister", func() (string, error) {
		_, _, _ = x.S.DB.Exec("UPDATE grant_ SET state='revoked', version=version+1 WHERE app_id=?", appID)
		if x.Models != nil {
			_ = x.Models.Unreference(appID)
		}
		state := "removed"
		_, _, err := x.S.DB.Exec("UPDATE app SET state=?, ui_url=NULL, updated_at=?, version=version+1 WHERE id=?", state, store.Now(), appID)
		return "outputs kept in the app's Outbox; app data kept unless deleted separately", err
	})
}

// DisconnectAccount deletes one app's provider auth directory.
func (x *Executor) DisconnectAccount(appID string) error {
	d := filepath.Join(x.Paths.Auth, appID)
	if !strings.HasPrefix(filepath.Clean(d), x.Paths.Auth+string(filepath.Separator)) {
		return errors.New("invalid app id")
	}
	x.S.Audit("owner", "account.disconnect", appID, nil)
	return os.RemoveAll(d)
}

// ---------- update with rollback ----------

func (x *Executor) runUpdate(ctx context.Context, oc *opCtx) error {
	p := oc.plan
	snapDir := filepath.Join(x.Paths.Data, ".snapshots", p.AppID, oc.id)
	if err := x.step(oc, "snapshot", func() (string, error) {
		if err := os.MkdirAll(snapDir, 0o700); err != nil {
			return "", err
		}
		out, _, err := x.Eng.R.Run(ctx, nil, "volume", "ls", "-q", "--filter", "label=ailab.app="+p.AppID)
		if err != nil {
			return "", err
		}
		vols := strings.Fields(string(out))
		for _, v := range vols {
			// The lab's own helper needs to read any app-owned file and write the
			// snapshot into the owner-only directory; it gets only those capabilities.
			if _, _, err := x.Eng.R.Run(ctx, nil, "run", "--rm", "--network", "none", "--cap-drop", "ALL",
				"--cap-add", "DAC_READ_SEARCH", "--cap-add", "DAC_OVERRIDE", "--security-opt", "no-new-privileges:true",
				"-v", v+":/src:ro", "-v", snapDir+":/dst", x.HelperImage, "tar-create", "/src", "/dst/"+v+".tar"); err != nil {
				return "", fmt.Errorf("snapshot %s: %w", v, err)
			}
		}
		oc.effects = append(oc.effects, "saved prior configuration and data snapshot")
		return fmt.Sprintf("snapshotted %d volume(s)", len(vols)), nil
	}); err != nil {
		return err
	}
	oc.holdState = true
	err := x.installContainer(ctx, oc)
	oc.holdState = false
	if err == nil {
		return nil
	}
	// Roll back: restore prior compose file and data, journalled like any step.
	rbErr := x.step(oc, "rollback", func() (string, error) {
		if err := x.rollback(ctx, p.AppID, snapDir); err != nil {
			return "", err
		}
		oc.effects = append(oc.effects, "restored previous configuration and data")
		return "previous version and data restored", nil
	})
	if rbErr != nil {
		x.setOp(oc.id, "failed", x.Redactor.String(fmt.Sprintf("%v; rollback also failed: %v", err, rbErr)))
		return rbErr
	}
	x.setOp(oc.id, "failed", x.Redactor.String(err.Error())+" (rolled back to the previous version and data)")
	_, _, _ = x.S.DB.Exec("UPDATE app SET state='ready', version=version+1 WHERE id=?", p.AppID)
	return err
}

func (x *Executor) rollback(ctx context.Context, appID, snapDir string) error {
	dir := filepath.Join(x.Paths.Projects, appID)
	prior, err := os.ReadFile(filepath.Join(dir, "compose.prior.json"))
	if err != nil {
		return errors.New("no prior configuration saved")
	}
	file := filepath.Join(dir, "compose.json")
	_, _ = x.Eng.Compose(ctx, Project(appID), file, "down", "--remove-orphans")
	if err := os.WriteFile(file, prior, 0o600); err != nil {
		return err
	}
	ents, _ := os.ReadDir(snapDir)
	for _, e := range ents {
		v := strings.TrimSuffix(e.Name(), ".tar")
		// Restoring must recreate original owners and modes inside the volume.
		if _, _, err := x.Eng.R.Run(ctx, nil, "run", "--rm", "--network", "none", "--cap-drop", "ALL",
			"--cap-add", "DAC_OVERRIDE", "--cap-add", "CHOWN", "--cap-add", "FOWNER", "--security-opt", "no-new-privileges:true",
			"-v", v+":/dst", "-v", snapDir+":/src:ro", x.HelperImage, "tar-restore", "/src/"+e.Name(), "/dst"); err != nil {
			return fmt.Errorf("restore %s: %w", v, err)
		}
	}
	_, err = x.Eng.Compose(ctx, Project(appID), file, "up", "--detach", "--no-build", "--pull", "never", "--remove-orphans")
	return err
}

// PlanUpdate creates an update plan from the current recipe; it binds a
// new approval like an install.
func (x *Executor) PlanUpdate(ctx context.Context, appID string) (plan.Plan, error) {
	a, err := x.S.DB.QueryRow("SELECT * FROM app WHERE id=?", appID)
	if err != nil {
		return plan.Plan{}, err
	}
	last, err := x.S.DB.QueryRow("SELECT body_json FROM install_plan WHERE app_id=? AND status='applied' ORDER BY created_at DESC LIMIT 1", appID)
	if err != nil {
		return plan.Plan{}, errors.New("no applied plan to update from")
	}
	var prev plan.Plan
	_ = json.Unmarshal([]byte(last.Str("body_json")), &prev)
	p, err := x.PlanInstall(ctx, PlanRequest{RecipeID: a.Str("recipe_id"), Profile: a.Str("profile"), Route: prev.Route, MaxDownload: prev.MaxDownload, RequestedBy: "owner"})
	if err != nil {
		return p, err
	}
	p.Kind = "update"
	p.Warnings = append(p.Warnings, RevisionReasons(prev, p)...)
	p.Effects = append(p.Effects, "Saves the current configuration and a data snapshot first (temporary extra disk), and restores both if the update fails.")
	p.Seal()
	b, _ := json.Marshal(p)
	_, _, err = x.S.DB.Exec("UPDATE install_plan SET kind='update', body_json=?, binding_digest=? WHERE id=?", string(b), p.Digest, p.ID)
	return p, err
}

// RevisionReasons is re-exported for the API.
func RevisionReasons(a, b plan.Plan) []string { return plan.RevisionReasons(a, b) }

// ---------- reconcile / cleanup ----------

// Reconcile runs at startup: operations interrupted by a crash are marked
// interrupted with the observed state so the owner can resume or clean up.
func (x *Executor) Reconcile(ctx context.Context) ([]string, error) {
	rows, err := x.S.DB.Query("SELECT id, app_id FROM operation WHERE state IN ('queued','running')")
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, r := range rows {
		obs := "unknown"
		if cs, err := x.Eng.InspectProject(ctx, Project(r.Str("app_id"))); err == nil {
			obs = fmt.Sprintf("%d container(s) present", len(cs))
		}
		_, _, _ = x.S.DB.Exec("UPDATE operation_step SET state='failed', detail=?, finished_at=? WHERE operation_id=? AND state='intent'",
			"interrupted before completion; observed: "+obs, store.Now(), r.Str("id"))
		x.setOp(r.Str("id"), "interrupted", "the lab stopped during this operation; observed: "+obs+". Resume or clean up.")
		ids = append(ids, r.Str("id"))
	}
	return ids, nil
}

// Resume re-runs an interrupted or failed operation from its first
// incomplete step under the original approval (identical steps only).
func (x *Executor) Resume(opID string) error {
	_, n, err := x.S.DB.Exec("UPDATE operation SET state='queued', error=NULL, version=version+1 WHERE id=? AND state IN ('interrupted','failed')", opID)
	if err != nil {
		return err
	}
	if n == 0 {
		return errors.New("only interrupted or failed operations can be resumed")
	}
	_, _, _ = x.S.DB.Exec("DELETE FROM operation_step WHERE operation_id=? AND state='failed'", opID)
	x.start(opID)
	return nil
}

// Cleanup removes side effects of a failed install: containers are removed,
// volumes and pre-existing user files are never deleted.
func (x *Executor) Cleanup(ctx context.Context, opID string) error {
	o, err := x.S.DB.QueryRow("SELECT * FROM operation WHERE id=?", opID)
	if err != nil {
		return err
	}
	if s := o.Str("state"); s != "failed" && s != "interrupted" {
		return errors.New("only failed or interrupted operations can be cleaned up")
	}
	appID := o.Str("app_id")
	file := filepath.Join(x.Paths.Projects, appID, "compose.json")
	if _, err := os.Stat(file); err == nil {
		if _, err := x.Eng.Compose(ctx, Project(appID), file, "down", "--remove-orphans"); err != nil {
			return err
		}
	}
	_, _, _ = x.S.DB.Exec("UPDATE app SET state='removed', version=version+1 WHERE id=? AND state IN ('failed','installing')", appID)
	_, _, err = x.S.DB.Exec("UPDATE operation SET state='cleaned_up', version=version+1 WHERE id=?", opID)
	return err
}

// ---------- private extraction workflow (spec v1.1 §6 fallback) ----------

// PrivateExtract runs the fixed private extraction workflow: a one-shot
// helper container on the private internal network calls the private
// llama.cpp service directly with a fixed prompt (no agent loop, no tools),
// reading from the private Inbox (read-only) and writing to the Outbox.
func (x *Executor) PrivateExtract(ctx context.Context, appID, llmService string, llmPort int, inputRel, question string) (string, error) {
	in, err := x.Folders.Get("private-inbox")
	if err != nil {
		return "", err
	}
	out, err := x.Folders.Get("private-outbox")
	if err != nil {
		return "", err
	}
	if strings.Contains(inputRel, "..") || filepath.IsAbs(inputRel) {
		return "", errors.New("invalid input path")
	}
	if fi, err := os.Lstat(filepath.Join(in.Path, inputRel)); err != nil || !fi.Mode().IsRegular() {
		return "", errors.New("input must be a regular file in the Private Inbox")
	}
	outName := strings.TrimSuffix(filepath.Base(inputRel), filepath.Ext(inputRel)) + ".extract." + time.Now().UTC().Format("20060102T150405") + ".txt"
	args := []string{"run", "--rm", "--network", "ailab-private-" + appID, "--cap-drop", "ALL", "--security-opt", "no-new-privileges:true",
		"--read-only", "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"-v", in.Path + ":/in:ro", "-v", out.Path + ":/out", x.HelperImage, "extract",
		"--llm", fmt.Sprintf("http://%s:%d", llmService, llmPort), "--in", "/in/" + inputRel, "--out", "/out/" + outName, "--question", question}
	stdout, _, err := x.Eng.R.Run(ctx, nil, args...)
	if err != nil {
		return "", fmt.Errorf("private extraction failed (no cloud retry was attempted): %w", err)
	}
	x.S.Audit("owner", "private.extract", appID, map[string]string{"output": outName})
	return strings.TrimSpace(string(stdout)), nil
}

// ---------- helpers ----------

func (x *Executor) loadPorts(appID string) (map[string]int, error) {
	v, _, err := x.S.GetSetting("ports:" + appID)
	m := map[string]int{}
	if err != nil || v == "" {
		return m, err
	}
	return m, json.Unmarshal([]byte(v), &m)
}

func (x *Executor) savePorts(appID string, m map[string]int) error {
	b, _ := json.Marshal(m)
	return x.S.SetSetting("ports:"+appID, string(b), -1)
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func def(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func def0(n, d int) int {
	if n == 0 {
		return d
	}
	return n
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
