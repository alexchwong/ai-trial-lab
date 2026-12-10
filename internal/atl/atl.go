package atl

import (
	"archive/tar"
	"bytes"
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
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/catalogue"
	"github.com/alexchwong/ai-trial-lab/internal/config"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/fetch"
	"github.com/alexchwong/ai-trial-lab/internal/hostact"
	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/models"
	"github.com/alexchwong/ai-trial-lab/internal/ops"
	"github.com/alexchwong/ai-trial-lab/internal/ownership"
	"github.com/alexchwong/ai-trial-lab/internal/registry"
	"github.com/alexchwong/ai-trial-lab/internal/release"
	"github.com/alexchwong/ai-trial-lab/internal/research"
	"github.com/alexchwong/ai-trial-lab/internal/resources"
	"github.com/alexchwong/ai-trial-lab/internal/routes"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/secrets"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
	"github.com/alexchwong/ai-trial-lab/internal/transfer"
)

// Build identity, set with -ldflags at release time.
var (
	Version   = "0.1.0-dev"
	SourceSHA = "unknown"
	// SafetyDisposition is set on packaged builds. Unfinished packages
	// declare safety_test_only and retain the legacy supervisor admission.
	SafetyDisposition = ""
	// SafetyCandidateKind binds the native candidate's package kind to its executable.
	SafetyCandidateKind = ""
	PackageTarget       = ""
)

// MgmtHost is the management UI hostname.
const MgmtHost = "lab.localhost"

// Options configure a supervisor instance (tests override engine and HTTP).
type Options struct {
	Port           int
	Engine         engine.Runner
	Host           hostact.Host
	HTTP           *http.Client
	Fetcher        *fetch.Fetcher
	HelperPath     string
	NoHelperImage  bool
	OpenRouterBase string
	Devices        []resources.Device
	Arch           string
	Diagnostics    io.Writer
}

// Lab is one supervisor.
type Lab struct {
	Paths       config.Paths
	S           *store.Store
	Eng         engine.Engine
	Reg         *resources.Registry
	Routes      *routes.Manager
	Secrets     *secrets.Store
	SB          *sandbox.Sandbox
	OC          *installer.Adapter
	Ops         *ops.Manager
	Transfers   *transfer.Manager
	Models      *models.Inventory
	Cat         *catalogue.Catalogue
	Host        hostact.Host
	diagnostics io.Writer

	Port        int
	HelperImage string
	// ManifestDir holds the packaged MANIFEST.json (default: the executable's directory).
	ManifestDir   string
	buildIdentity release.Identity
	helperPath    string
	// pluginHTTP fetches the pinned search plugin archive (nil: default client).
	pluginHTTP *http.Client
	noHelper   bool
	startedAt  time.Time

	mu    sync.RWMutex
	probe engine.Probe
	// healthID/healthAt cache the last successful search health check.
	healthID            string
	healthAt            time.Time
	boot                bootState
	bootGen             uint64 // incremented when a bootstrap approval is admitted
	sharedBusy          bool
	sharedError         string
	sharedWindowsDigest string
	sharedRetries       int
	sharedRetryAfter    time.Time
	actStore            *activityStore
	actInit             sync.Once
	siStore             *signIns
	siInit              sync.Once
	sessions            sessionStore
	shutdown            shutdownState
	safetyStore         bool
	startupAdmission    string
	startupDevices      []resources.Device
	engineAuthority     engine.Engine
	disp                *displays
	dispInit            sync.Once
	gws                 *gateways
	gwInit              sync.Once
	// Research is the Web Research broker (amendment §5).
	Research       *research.Broker
	lock           *os.File
	generationLock *os.File
	ctx            context.Context
	cancel         context.CancelFunc
}

// New opens (or initialises) the supervisor for the current user.
func New(opt Options) (*Lab, error) {
	return newLab(opt, nil)
}

func newLab(opt Options, openStore func(string) (*store.Store, error)) (*Lab, error) {
	build, err := LocalBuildIdentity()
	if err != nil {
		return nil, err
	}
	if err := checkQualificationPackage(build); err != nil {
		return nil, err
	}
	generationLock, err := acquireGenerationLock(build)
	if err != nil {
		return nil, err
	}
	keepLocks := false
	defer func() {
		if !keepLocks && generationLock != nil {
			generationLock.Close()
		}
	}()
	p, err := config.Resolve()
	if err != nil {
		return nil, err
	}
	if generationLock == nil {
		if err := p.Ensure(); err != nil {
			return nil, err
		}
	} else if err := checkGenerationAdmission(build, p); err != nil {
		// Refuse changed WSL paths before creating directories or lock files.
		return nil, err
	}
	lockF, err := acquireInstanceLock(p.InstanceLockPath())
	if err != nil {
		return nil, err
	}
	defer func() {
		if !keepLocks {
			lockF.Close()
		}
	}()
	setupEngine, err := generationAdmission(build, p)
	if err != nil {
		return nil, err
	}
	if generationLock != nil {
		if err := p.Ensure(); err != nil {
			return nil, err
		}
	}
	run := opt.Engine
	if run == nil {
		run = engine.CLI{}
	}
	rawEngine := engine.Engine{R: run}
	if openStore == nil {
		openStore = store.OpenLegacy
		if build.Disposition == "safety_rollout_candidate" {
			openStore = func(path string) (*store.Store, error) {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
					if err := checkFreshData(p); err != nil {
						return nil, err
					}
				}
				return ownership.OpenNormal(ctx, rawEngine, path, generationLock == nil || setupEngine != "", setupEngine)
			}
		}
	}
	s, err := openStore(p.DB)
	if err != nil {
		lockF.Close()
		return nil, err
	}
	schema, err := s.DB.QueryRow("PRAGMA user_version")
	if err != nil {
		s.Close()
		lockF.Close()
		return nil, err
	}
	if build.Disposition == "safety_rollout_candidate" {
		run = ownership.ClaimedRunner{Underlying: run, Store: s}
	}
	h := opt.Host
	if h == nil {
		h = hostact.New()
	}
	arch := opt.Arch
	if arch == "" {
		arch = runtime.GOARCH
	}
	l := &Lab{Paths: p, S: s, Eng: engine.Engine{R: run, LocalFiles: s}, Host: h, lock: lockF, generationLock: generationLock, helperPath: opt.HelperPath, noHelper: opt.NoHelperImage,
		HelperImage: "atl/helper:" + Version, buildIdentity: build, startedAt: time.Now(), safetyStore: schema.Int("user_version") == store.SchemaVersion,
		engineAuthority: rawEngine, diagnostics: opt.Diagnostics}
	if build.Disposition == "safety_rollout_candidate" {
		l.Eng.Ownership = ownership.Ledger{Engine: rawEngine, Store: s}
	}
	l.Secrets = &secrets.Store{Path: p.Secrets}
	l.Reg = &resources.Registry{S: s, Protected: []string{p.Config, p.Staging, p.Run}}
	devs := opt.Devices
	if devs == nil {
		devs = resources.DetectGPUDevices()
	}
	if build.Disposition == "safety_rollout_candidate" {
		l.startupDevices = devs
	} else if err := l.Reg.EnsureBuiltins(devs); err != nil {
		return nil, err
	}
	l.Routes = &routes.Manager{S: s, HTTP: opt.HTTP, OpenRouterBase: opt.OpenRouterBase}
	l.SB = &sandbox.Sandbox{E: l.Eng, HelperImage: l.HelperImage, Store: s}
	lock, err := installer.LoadLock()
	if err != nil {
		return nil, err
	}
	infra, err := installer.LoadInfraLock()
	if err != nil {
		return nil, err
	}
	l.pluginHTTP = opt.HTTP
	l.OC = &installer.Adapter{E: l.Eng, SB: l.SB, Lock: lock, Infra: infra, EnvDir: p.Run, Secrets: l.Secrets,
		SearchEnabled: func() bool { v, _, _ := s.GetSetting("search.enabled"); return v == "true" },
		Search:        &installer.SearchService{E: l.Eng, SB: l.SB, Infra: infra, Dir: filepath.Join(p.Data, "infrastructure", "searxng"), EnvDir: p.Run}}
	if rec := l.bootRecord(); rec != nil {
		l.OC.Image = rec.Image
		// Only a record whose plugin matches this build's lock carries the
		// plugin; any other plugin stays disabled until setup is reviewed.
		sp := rec.SearchPlugin
		l.OC.SetSearchApproved(sp != nil && sp.Integrity == infra.SearchPlugin.Integrity &&
			sp.Version == infra.SearchPlugin.Version && sp.ManifestDigest == infra.SearchPlugin.ExpectedManifestDigest())
		// Likewise only a search service matching this build is reused.
		if ss := rec.SearchService; ss != nil && ss.ConfigHash == l.OC.Search.ConfigHash() {
			for _, d := range infra.SearXNG.Digests {
				if ss.Image == infra.SearXNG.Repository+"@"+d {
					l.OC.SearchImage = ss.Image
				}
			}
		}
	}
	l.Cat, err = catalogue.Load()
	if err != nil {
		return nil, err
	}
	f := opt.Fetcher
	if f == nil {
		f = &fetch.Fetcher{}
	}
	envID := "env_" + runtime.GOOS + "_" + arch
	l.Ops = &ops.Manager{S: s, Paths: p, Reg: l.Reg, Routes: l.Routes, Secrets: l.Secrets, E: l.Eng, SB: l.SB, OC: l.OC, Fetch: f,
		Registry: registry.Client{HTTP: opt.HTTP}, Cat: l.Cat, EnvironmentID: envID, Arch: arch}
	l.Ops.Deterministic = l.deterministicPackage()
	l.Ops.PackageDigest = build.ManifestDigest
	l.Transfers = &transfer.Manager{S: s, Reg: l.Reg, Staging: p.Staging, CloudCapable: l.cloudCapable, PrivateApp: l.privateApp}
	l.Models = &models.Inventory{S: s, ManagedDir: p.Models}
	if v, _, _ := s.GetSetting("port"); v != "" && opt.Port == 0 {
		l.Port, _ = strconv.Atoi(v)
	} else {
		l.Port = opt.Port
	}
	if img, _, _ := s.GetSetting("display.image"); img != "" {
		l.Ops.BrowserImage = img
	}
	// Exposure ends before an app stops, is uninstalled, drifts or loses a
	// grant: displays close and research access is revoked first.
	rf := &fetch.Fetcher{TLS: f.TLS, Lookup: f.Lookup, AllowAddr: f.AllowAddr}
	l.Research = &research.Broker{Fetch: rf, SearchReason: "no ATL-managed SearXNG instance is pinned in this build",
		Audit: func(action, subject string, d map[string]any) { s.Audit("broker", action, subject, d) }}
	l.Ops.OnRevoke = func(appID string) {
		l.CloseDisplays(appID)
		l.revokeResearch(appID)
	}
	l.Ops.SharedSearchReady = func(ctx context.Context) error {
		if _, err := l.sharedWebEndpoints(ctx); err != nil {
			return err
		}
		return nil
	}
	l.ctx, l.cancel = context.WithCancel(context.Background())
	l.shutdown.quit = make(chan struct{})
	l.Ops.Start(l.ctx)
	keepLocks = true
	return l, nil
}

func (l *Lab) writeDiagnostic(message string) {
	w := l.diagnostics
	if w == nil {
		w = os.Stderr
	}
	fmt.Fprintln(w, message)
}

// Close stops background work and releases the instance lock.
func (l *Lab) Close() error {
	l.stopAdmissions()
	l.drainWork()
	err := l.S.Close()
	if l.lock != nil {
		l.lock.Close()
	}
	if l.generationLock != nil {
		l.generationLock.Close()
	}
	return err
}

// Origin is the management origin.
func (l *Lab) Origin() string { return fmt.Sprintf("http://%s:%d", MgmtHost, l.Port) }

// checkFreshData allows the empty directories created by Ensure. Existing
// app files and staging evidence must survive a lost metadata directory.
func checkFreshData(p config.Paths) error {
	for _, dir := range []string{p.Data, p.Staging, p.Models, p.Folders} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			child := filepath.Join(dir, entry.Name())
			if dir == p.Data && entry.IsDir() && (child == p.Staging || child == p.Models || child == p.Folders) {
				continue
			}
			return errors.New("metadata_unsupported: existing app data requires inspection before initialization")
		}
	}
	return nil
}

// Listen binds the management server to loopback only.
func (l *Lab) Listen() (net.Listener, error) {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", l.Port))
	if err != nil && l.Port != 0 {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		return nil, err
	}
	l.Port = ln.Addr().(*net.TCPAddr).Port
	if l.buildIdentity.Disposition != "safety_rollout_candidate" {
		_ = l.S.SetSetting("port", fmt.Sprint(l.Port), -1)
	}
	return ln, nil
}

// Startup probes the engine, prepares the helper image and reconciles
// interrupted operations against labelled engine objects.
func (l *Lab) Startup(ctx context.Context) []string {
	var notes []string
	pr := l.Eng.Probe(ctx)
	l.mu.Lock()
	l.probe = pr
	l.mu.Unlock()
	notes = append(notes, pr.Problems...)
	if l.buildIdentity.Disposition == "safety_rollout_candidate" {
		l.startupAdmission = "lab_engine_conflict"
		if !pr.Reachable || !pr.Local || pr.OS != "linux" {
			l.startupAdmission = "engine_unavailable"
			return append(notes, "lifecycle ownership requires a reachable local Linux engine")
		}
		if active, err := l.S.ActiveMaintenance(); err == nil && active.Action == "start_new_lab" {
			if err := ownership.ObserveInterruptedFreshLab(ctx, l.engineAuthority, l.S, active); err != nil {
				l.shutdown.mu.Lock()
				l.shutdown.maintenance = active.ID
				l.shutdown.mu.Unlock()
				return append(notes, "the approved new lab marker still requires exact observation")
			}
		}
		if retirement, err := ownership.ObserveLabRetirement(ctx, l.engineAuthority, l.S); retirement != "" || err != nil {
			if retirement == "retired" && err == nil {
				l.startupAdmission = "retired_lab"
				return append(notes, "the previous lab is retired; a new claim requires a separate approval")
			}
			if active, readErr := l.S.ActiveMaintenance(); readErr == nil {
				if err == nil && active.Action == "remove_lab" {
					_ = l.observeInterruptedLabCleanup(ctx, active)
				}
				l.shutdown.mu.Lock()
				l.shutdown.maintenance = active.ID
				l.shutdown.mu.Unlock()
			}
			return append(notes, "lab marker finalisation requires review")
		}
		if active, err := l.S.ActiveMaintenance(); err == nil && active.Action == "reconnect_lab" {
			if err := ownership.ObserveInterruptedReconnect(ctx, l.engineAuthority, l.S, active); err != nil {
				l.shutdown.mu.Lock()
				l.shutdown.maintenance = active.ID
				l.shutdown.mu.Unlock()
				return append(notes, "previous engine reconnect still requires exact observation")
			}
		}
		if _, err := ownership.AdmitCurrentClaim(ctx, l.engineAuthority, l.S); err != nil {
			return append(notes, "lifecycle ownership requires reconciliation before runtime effects: "+err.Error())
		}
		l.startupAdmission = "startup_incomplete"
		ledger := ownership.Ledger{Engine: l.engineAuthority, Store: l.S}
		recovered, preserved, err := ledger.ReconcilePending(ctx)
		if err != nil {
			return append(notes, "interrupted engine ownership receipts could not be reconciled")
		}
		if recovered != 0 || preserved != 0 {
			notes = append(notes, fmt.Sprintf("engine creation receipts: %d recovered, %d preserved for inspection", recovered, preserved))
		}
		if err := l.Reg.EnsureBuiltins(l.startupDevices); err != nil {
			return append(notes, "could not register built-in resources")
		}
		if err := l.S.SetSetting("port", fmt.Sprint(l.Port), -1); err != nil {
			return append(notes, "could not record the management port")
		}
		l.startupAdmission = "established"
	}
	if l.safetyStore {
		transfers, err := l.Transfers.ReconcileInterrupted()
		if err != nil {
			return append(notes, "interrupted transfer receipts could not be reconciled")
		}
		if transfers != 0 {
			notes = append(notes, fmt.Sprintf("%d interrupted transfers require inspection", transfers))
		}
		removed, preserved, err := l.S.RecoverLocalTemporaries()
		if err != nil {
			return append(notes, "local temporary-file receipts could not be read")
		}
		if removed != 0 || preserved != 0 {
			notes = append(notes, fmt.Sprintf("temporary files: %d reconciled, %d preserved for inspection", removed, preserved))
		}
	}
	if err := l.recoverShutdown(ctx); err != nil {
		return append(notes, "previous lifecycle shutdown still requires attention")
	}
	if l.safetyStore {
		current, err := l.S.ActiveMaintenance()
		if err == nil && current.Action == "cleanup_unused" && pr.Reachable {
			if recoverErr := ownership.ObserveInterruptedCache(ctx, l.claimEngine(), l.S, current); recoverErr == nil {
				current, err = l.S.ActiveMaintenance()
			}
		}
		if err == nil && current.Action == ownership.LegacyCacheAction && pr.Reachable {
			if recoverErr := ownership.RunLegacyCache(ctx, l.claimEngine(), l.S, current, true); recoverErr == nil {
				current, err = l.S.ActiveMaintenance()
			}
		}
		if err == nil && current.Action == "remove_lab" && pr.Reachable {
			if recoverErr := l.observeInterruptedLabCleanup(ctx, current); recoverErr == nil {
				current, err = l.S.ActiveMaintenance()
			}
		}
		if err == nil {
			l.shutdown.mu.Lock()
			l.shutdown.maintenance = current.ID
			l.shutdown.mu.Unlock()
			return append(notes, "an earlier lifecycle maintenance attempt requires observation")
		}
		if !errors.Is(err, sqlite.ErrNoRows) {
			return append(notes, "lifecycle maintenance records could not be read")
		}
	}
	if pr.Reachable {
		recovery, cancel := context.WithTimeout(ctx, engine.StopObservationWindow+5*time.Second)
		notes = append(notes, l.recoverDisplayWriters(recovery)...)
		cancel()
	}
	if pr.Reachable && !l.noHelper {
		if err := l.EnsureHelperImage(ctx, pr.Arch); err != nil {
			notes = append(notes, "helper image: "+err.Error())
		}
	}
	notes = append(notes, l.Ops.Reconcile(ctx)...)
	if pr.Reachable && l.Eng.Ownership != nil {
		if approved, _, _ := l.S.GetSetting("shared.webspell.approved"); approved != "" {
			if err := l.admitSharedWeb(ctx, approved, false); err != nil {
				notes = append(notes, "shared web services: "+err.Error())
			}
		}
	}
	if pr.Reachable && !l.safetyStore {
		l.shutdown.workers.Add(1)
		go func() {
			defer l.shutdown.workers.Done()
			l.resumeInfrastructure()
		}()
	}
	return notes
}

func (l *Lab) background(ctx context.Context) {
	if l.Probe().Reachable {
		l.Ops.CheckDrift(ctx)
		l.sweepDisplays(ctx)
		if l.Ops.Deterministic {
			l.superviseSharedWeb(ctx)
		}
	}
	rs, _ := l.Routes.List()
	for _, r := range rs {
		if r.Kind == routes.OpenRouter && r.Enabled {
			if routes.QuotaStateOf(r.Cap, time.Now()) != routes.QuotaKnown {
				l.refreshCap(ctx, r)
			}
		}
	}
}

func (l *Lab) refreshCap(ctx context.Context, r routes.Route) {
	key, ok, err := l.Secrets.Get(r.SecretName)
	if err != nil || !ok {
		return
	}
	c, err := l.Routes.CheckOpenRouterKey(ctx, key)
	if err != nil {
		_, _ = l.Routes.Record(r.ID, "cap", "fail", err.Error(), "")
		return
	}
	_, _ = l.Routes.SetCap(r.ID, c)
	if !c.Verified {
		_, _ = l.Routes.Enable(r.ID, false) // a cap that disappears disables the route
	}
}

// Probe returns the last engine probe.
func (l *Lab) Probe() engine.Probe {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.probe
}

// EnsureHelperImage builds the local helper image from the shipped static
// binary with `docker import` (no registry needed).
//
// The tag is derived from the binary's content, not the version alone, so a
// rebuilt candidate with the same version never reuses an older helper image
// (audit 6a39fbb C6). It runs once at startup, before any worker uses the
// sandbox.
func (l *Lab) EnsureHelperImage(ctx context.Context, arch string) error {
	path := l.findHelper(arch)
	if path == "" {
		return errors.New("helper binary not found next to the supervisor")
	}
	bin, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(bin)
	digest := hex.EncodeToString(sum[:])
	ref := "atl/helper:" + Version + "-" + digest[:16]
	if _, _, err := l.Eng.ImageInfo(ctx, ref); err == nil && l.Eng.Ownership == nil {
		l.HelperImage, l.SB.HelperImage = ref, ref
		return nil
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, d := range []string{"tmp/", "etc/"} {
		if err := tw.WriteHeader(&tar.Header{Name: d, Typeflag: tar.TypeDir, Mode: 0o1777}); err != nil {
			return err
		}
	}
	if err := tw.WriteHeader(&tar.Header{Name: "atl-helper", Mode: 0o755, Size: int64(len(bin)), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	if _, err := tw.Write(bin); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := l.Eng.ImportHelper(ctx, buf.Bytes(), ref, digest); err != nil {
		return err
	}
	if l.Eng.Ownership != nil {
		claim, err := ownership.VerifyEstablished(ctx, l.Eng, l.S)
		if err != nil {
			return err
		}
		id, _, err := l.Eng.ImageInfo(ctx, ref)
		if err != nil {
			return err
		}
		if err := l.S.ActivateHelperReference(claim.LabID, claim.EngineID, ref, id); err != nil {
			return err
		}
	}
	l.HelperImage, l.SB.HelperImage = ref, ref
	return nil
}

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

// cloudCapable reports whether an app's runtime has external egress, cloud
// credentials or an unverified boundary.
// privateApp reports whether an app is a verified private recipient: a
// managed private workload that is not cloud-capable.
func (l *Lab) privateApp(appID string) bool {
	a, err := l.S.DB.QueryRow("SELECT management_kind, private FROM app WHERE id=?", appID)
	return err == nil && a.Str("management_kind") == "managed" && a.Int("private") == 1 && !l.cloudCapable(appID)
}

func (l *Lab) cloudCapable(appID string) bool {
	a, err := l.S.DB.QueryRow("SELECT management_kind, runtime_json FROM app WHERE id=?", appID)
	if err != nil {
		return true // unknown is treated as cloud-capable
	}
	if a.Str("management_kind") != "managed" {
		return true
	}
	var rt ops.Runtime
	if json.Unmarshal([]byte(a.Str("runtime_json")), &rt) != nil {
		return true
	}
	gs, _ := l.Reg.Grants(appID, "", "committed")
	for _, g := range gs {
		if g.ResourceID == resources.SharedSearch {
			return true
		}
		if res, err := l.Reg.Get(g.ResourceID); err == nil && (res.Kind == "credential" || res.Kind == "destination") {
			return true
		}
	}
	return len(rt.Allow) > 0
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Platform returns a short platform label.
func Platform() string { return runtime.GOOS + "/" + runtime.GOARCH }
