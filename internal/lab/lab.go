// Package lab is the supervisor: it owns state, jobs, managed files, Docker
// operations and the management UI (spec §2). It runs with ordinary user
// permissions and never elevates.
package lab

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/advisory"
	"github.com/alexchwong/ai-trial-lab/internal/assess"
	"github.com/alexchwong/ai-trial-lab/internal/config"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/folders"
	"github.com/alexchwong/ai-trial-lab/internal/host"
	"github.com/alexchwong/ai-trial-lab/internal/hostact"
	"github.com/alexchwong/ai-trial-lab/internal/jobs"
	"github.com/alexchwong/ai-trial-lab/internal/models"
	"github.com/alexchwong/ai-trial-lab/internal/providers"
	"github.com/alexchwong/ai-trial-lab/internal/recipe"
	"github.com/alexchwong/ai-trial-lab/internal/redact"
	"github.com/alexchwong/ai-trial-lab/internal/registry"
	"github.com/alexchwong/ai-trial-lab/internal/secrets"
	"github.com/alexchwong/ai-trial-lab/internal/store"
	"github.com/alexchwong/ai-trial-lab/recipes"
)

// Version is set at build time with -ldflags.
var Version = "1.0.0-dev"

// MgmtHost is the management UI hostname (spec v1.1 §2 zone hostnames).
const MgmtHost = "lab.localhost"

// AdvisoryKeys are the trusted advisory-feed signing keys (key id → key).
// Maintainers replace the development key before release.
var AdvisoryKeys = map[string]ed25519.PublicKey{}

// Options configure a lab instance.
type Options struct {
	Port        int    // 0 = persisted or random
	Engine      engine.Runner
	Host        hostact.Host
	HTTP        *http.Client
	Resolver    jobs.Resolver
	HelperPath  string // linux helper binary for the local helper image
	NoHelperImage bool
	OpenRouterBase string
	GitHubAPI   string
}

// Lab is one supervisor instance (one per OS user).
type Lab struct {
	Version   string
	Paths     config.Paths
	S         *store.Store
	Eng       engine.Engine
	X         *jobs.Executor
	Folders   *folders.Manager
	Secrets   *secrets.Store
	Models    *models.Inventory
	Providers *providers.Manager
	Poller    *providers.Poller
	Assessor  *assess.Assessor
	Host      hostact.Host
	Redactor  redact.Redactor
	Bus       *jobs.Bus

	Port        int
	HelperImage string
	helperPath  string

	mu            sync.RWMutex
	reconcileOnce sync.Once
	recipes    map[string]*recipe.Recipe
	caps       host.Capabilities
	capsAt     time.Time
	probe      engine.Probe
	advisories advisory.Payload
	advErr     string
	lastChecks any

	sessions  sessionStore
	adapterTok string
	lock      *os.File
}

// New opens (or initialises) the lab for the current user.
func New(opt Options) (*Lab, error) {
	p, err := config.Resolve()
	if err != nil {
		return nil, err
	}
	if err := p.Ensure(); err != nil {
		return nil, err
	}
	lockF, err := acquireInstanceLock(filepath.Join(p.Run, "supervisor.lock"))
	if err != nil {
		return nil, err
	}
	s, err := store.Open(p.DB)
	if err != nil {
		lockF.Close()
		return nil, err
	}
	if opt.HelperPath == "" {
		opt.HelperPath = os.Getenv("AILAB_HELPER") // maintainers and tests
	}
	l := &Lab{Version: Version, Paths: p, S: s, lock: lockF, Bus: &jobs.Bus{}, helperPath: opt.HelperPath}
	if opt.Engine == nil {
		opt.Engine = engine.CLI{}
	}
	l.Eng = engine.Engine{R: opt.Engine}
	l.Host = opt.Host
	if l.Host == nil {
		l.Host = hostact.New()
	}
	l.Redactor = redact.Redactor{Paths: map[string]string{p.Private: "<private>", p.Auth: "<auth>", p.Config: "<config>"}}
	if home, err := os.UserHomeDir(); err == nil {
		l.Redactor.Paths[home] = "~"
	}
	l.Secrets = &secrets.Store{Path: p.Secrets}
	l.Folders = &folders.Manager{S: s, Paths: p}
	l.Folders.Recipients = l.recipientsFor
	if err := l.Folders.EnsureDefaults(); err != nil {
		return nil, err
	}
	l.Models = &models.Inventory{S: s, ManagedDir: p.Models}
	l.Providers = &providers.Manager{S: s, HTTP: opt.HTTP, OpenRouterBase: opt.OpenRouterBase}
	l.Poller = &providers.Poller{}
	l.HelperImage = "ailab/helper:" + strings.ReplaceAll(Version, "+", "-")
	reg := registry.Client{HTTP: opt.HTTP}
	l.Assessor = &assess.Assessor{HTTP: opt.HTTP, Registry: reg, CacheDir: filepath.Join(p.Config, "assess-cache"), GitHubAPI: opt.GitHubAPI}
	resolver := opt.Resolver
	if resolver == nil {
		resolver = reg
	}
	if err := l.LoadRecipes(); err != nil {
		return nil, err
	}
	l.Port = opt.Port
	if l.Port == 0 {
		if v, _, _ := s.GetSetting("port"); v != "" {
			fmt.Sscanf(v, "%d", &l.Port)
		}
	}
	l.X = &jobs.Executor{S: s, Eng: l.Eng, Paths: p, Folders: l.Folders, Secrets: l.Secrets, Models: l.Models, Host: l.Host,
		Recipes: l.Recipe, Resolver: resolver, HostCaps: l.Caps, HelperImage: l.HelperImage, Bus: l.Bus, HTTP: opt.HTTP,
		Redactor: l.Redactor, MgmtOrigin: l.Origin}
	l.ensureDefaultRoutes()
	l.adapterTok = randomHex(32)
	return l, nil
}

// Close releases resources.
func (l *Lab) Close() {
	l.X.Wait()
	l.S.Close()
	if l.lock != nil {
		l.lock.Close()
	}
}

// Origin is the management UI origin.
func (l *Lab) Origin() string { return fmt.Sprintf("http://%s:%d", MgmtHost, l.Port) }

// Caps returns host capabilities, refreshed at most every 30 seconds.
func (l *Lab) Caps() host.Capabilities {
	l.mu.RLock()
	c, at := l.caps, l.capsAt
	l.mu.RUnlock()
	if time.Since(at) < 30*time.Second {
		return c
	}
	c = host.Detect(l.Paths.Data)
	l.mu.Lock()
	l.caps, l.capsAt = c, time.Now()
	l.mu.Unlock()
	return c
}

// LoadRecipes loads bundled starter recipes and locally accepted ones.
func (l *Lab) LoadRecipes() error {
	all := map[string]*recipe.Recipe{}
	err := fs.WalkDir(recipes.FS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".json") || strings.HasPrefix(p, "schema/") {
			return err
		}
		b, err := recipes.FS.ReadFile(p)
		if err != nil {
			return err
		}
		r, err := recipe.Parse(b)
		if err != nil {
			return fmt.Errorf("bundled %s: %w", p, err)
		}
		all[r.ID] = r
		return nil
	})
	if err != nil {
		return err
	}
	local, err := recipe.LoadDir(filepath.Join(l.Paths.Config, "recipes"))
	if err != nil {
		return err
	}
	for id, r := range local {
		all[id] = r
	}
	l.mu.Lock()
	l.recipes = all
	l.mu.Unlock()
	return nil
}

// Recipe returns a recipe by id.
func (l *Lab) Recipe(id string) (*recipe.Recipe, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	r, ok := l.recipes[id]
	if !ok {
		return nil, fmt.Errorf("no recipe %q", id)
	}
	return r, nil
}

// RecipeList returns recipes sorted by name.
func (l *Lab) RecipeList() []*recipe.Recipe {
	l.mu.RLock()
	defer l.mu.RUnlock()
	var out []*recipe.Recipe
	for _, r := range l.recipes {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// AcceptRecipe stores a validated candidate recipe locally (no wrapper
// release needed). It still requires normal plan approval to install.
func (l *Lab) AcceptRecipe(r *recipe.Recipe) error {
	if probs := r.Validate(); len(probs) > 0 {
		return fmt.Errorf("recipe is invalid: %v", probs[0])
	}
	dir := filepath.Join(l.Paths.Config, "recipes")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, _ := jsonIndent(r)
	if err := os.WriteFile(filepath.Join(dir, r.ID+".json"), b, 0o600); err != nil {
		return err
	}
	l.S.Audit("owner", "recipe.accepted", r.ID, map[string]string{"digest": r.Digest(), "provenance": r.Provenance.GeneratedBy})
	return l.LoadRecipes()
}

func (l *Lab) ensureDefaultRoutes() {
	existing, _ := l.Providers.List()
	have := map[string]bool{}
	for _, r := range existing {
		have[r.ID] = true
	}
	defs := []providers.Route{
		{ID: "chatgpt_plan", Provider: "openai", Kind: providers.ChatGPTPlan, State: providers.Eligible, Enabled: true},
		{ID: "claude_plan", Provider: "anthropic", Kind: providers.ClaudePlan, State: providers.Unknown, Experimental: true, Enabled: false},
		{ID: "local", Provider: "local", Kind: providers.Local, State: providers.Eligible, Enabled: true},
	}
	for _, d := range defs {
		if !have[d.ID] {
			_ = l.Providers.Upsert(d, 0)
		}
	}
}

// Startup probes the engine, ensures the helper image and reconciles
// interrupted operations.
func (l *Lab) Startup(ctx context.Context) []string {
	var notes []string
	pr := l.Eng.Probe(ctx)
	l.mu.Lock()
	l.probe = pr
	l.mu.Unlock()
	if pr.Reachable && pr.Local {
		if err := l.EnsureHelperImage(ctx, pr.Arch); err != nil {
			notes = append(notes, "helper image: "+err.Error())
		} else if err := l.Eng.MountCheck(ctx, l.HelperImage, filepath.Join(l.Paths.Staging, "mount-probe")); err != nil {
			notes = append(notes, "mount check failed: "+err.Error())
			pr.MountCheck = "failed"
		} else {
			pr.MountCheck = "passed"
		}
		l.mu.Lock()
		l.probe = pr
		l.mu.Unlock()
	}
	// Reconcile once per supervisor start: a later engine recheck must not
	// mark operations that are running now as interrupted.
	l.reconcileOnce.Do(func() {
		if ids, err := l.X.Reconcile(ctx); err == nil && len(ids) > 0 {
			notes = append(notes, fmt.Sprintf("%d interrupted operation(s) need attention", len(ids)))
		}
		if ids, err := l.Folders.ReconcileTransfers(); err == nil && len(ids) > 0 {
			notes = append(notes, fmt.Sprintf("%d interrupted transfer(s) settled; check their receipts in Activity", len(ids)))
		}
	})
	l.loadAdvisories()
	return notes
}

// Probe returns the last engine probe.
func (l *Lab) Probe() engine.Probe {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.probe
}

// EnsureHelperImage builds the local helper image from the shipped static
// binary with `docker import` (no registry needed).
func (l *Lab) EnsureHelperImage(ctx context.Context, arch string) error {
	path := l.findHelper(arch)
	if path != "" {
		l.X.AgentBinary = path
	}
	if _, err := l.Eng.ImageDigest(ctx, l.HelperImage); err == nil {
		return nil
	}
	if path == "" {
		return errors.New("helper binary not found next to the supervisor")
	}
	bin, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, d := range []string{"tmp/", "run/", "run/ailab/", "etc/"} {
		_ = tw.WriteHeader(&tar.Header{Name: d, Typeflag: tar.TypeDir, Mode: 0o1777})
	}
	_ = tw.WriteHeader(&tar.Header{Name: "ailab-helper", Mode: 0o755, Size: int64(len(bin)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(bin)
	_ = tw.Close()
	_, _, err = l.Eng.R.Run(ctx, buf.Bytes(), "import", "--change", `ENTRYPOINT ["/ailab-helper"]`,
		"--change", "LABEL ailab.managed=true", "-", l.HelperImage)
	return err
}

// findHelper locates the static Linux helper binary for the engine's
// architecture next to the supervisor (or the configured path).
func (l *Lab) findHelper(arch string) string {
	if l.helperPath != "" {
		return l.helperPath
	}
	exe, _ := os.Executable()
	dir := filepath.Dir(exe)
	for _, c := range []string{"ailab-helper-linux-" + arch, "ailab-helper"} {
		if _, err := os.Stat(filepath.Join(dir, c)); err == nil {
			return filepath.Join(dir, c)
		}
	}
	return ""
}

func (l *Lab) loadAdvisories() {
	b, err := os.ReadFile(filepath.Join(l.Paths.Config, "advisories.json"))
	if err != nil {
		return
	}
	p, err := advisory.Verify(b, AdvisoryKeys, time.Now())
	l.mu.Lock()
	defer l.mu.Unlock()
	if err != nil {
		l.advErr = err.Error()
		return
	}
	l.advisories, l.advErr = p, ""
}

// AdvisoriesFor returns open advisories for an installed app.
func (l *Lab) AdvisoriesFor(appID, version, digest string) []advisory.Advisory {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return advisory.Match(l.advisories, appID, version, digest)
}

// Listen binds the management server to loopback only.
func (l *Lab) Listen() (net.Listener, error) {
	addr := fmt.Sprintf("127.0.0.1:%d", l.Port)
	ln, err := net.Listen("tcp", addr)
	if err != nil && l.Port != 0 {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		return nil, err
	}
	l.Port = ln.Addr().(*net.TCPAddr).Port
	_ = l.S.SetSetting("port", fmt.Sprint(l.Port), -1)
	return ln, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Platform returns a short platform label.
func Platform() string { return runtime.GOOS + "/" + runtime.GOARCH }
