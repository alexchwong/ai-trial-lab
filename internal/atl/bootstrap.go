package atl

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/redact"
	"github.com/alexchwong/ai-trial-lab/internal/registry"
	"github.com/alexchwong/ai-trial-lab/internal/routes"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// BootPlan is shown to the owner before the OpenClaw bootstrap download.
type BootPlan struct {
	Repository     string   `json:"repository"`
	Tag            string   `json:"tag"`
	Digest         string   `json:"digest"`
	DigestSource   string   `json:"digest_source"`
	Platform       string   `json:"platform"`
	DownloadBytes  *int64   `json:"download_bytes"`
	LockQualified  bool     `json:"lock_qualified"`
	LockNote       string   `json:"lock_note"`
	StateLocations []string `json:"state_locations"`
	Instances      []string `json:"instances"`
	// SearchPlugin is the fixed official search plugin this plan installs
	// into the ordinary installer (spec v1.1 §3.1). Nil for legacy plans.
	SearchPlugin *PlanPlugin `json:"search_plugin,omitempty"`
	// SearchService is ATL's dedicated SearXNG service and the public
	// destinations its searches reach.
	SearchService *PlanService `json:"search_service,omitempty"`
	// ConfigRevision binds every lock-defined OpenClaw configuration and
	// search policy; PlanDigest binds the whole plan for approval.
	ConfigRevision string `json:"config_revision,omitempty"`
	PlanDigest     string `json:"plan_digest,omitempty"`
}

// PlanPlugin is the exact plugin artifact a setup plan approves.
type PlanPlugin struct {
	Package         string   `json:"package"`
	ID              string   `json:"id"`
	Version         string   `json:"version"`
	Tarball         string   `json:"tarball"`
	Integrity       string   `json:"integrity"`
	ArchiveBytes    int64    `json:"archive_bytes"`
	ManifestDigest  string   `json:"manifest_digest"`
	AcceptedSurface []string `json:"accepted_surface"`
	StageLocation   string   `json:"stage_location"`
	Activation      string   `json:"activation"`
}

// PlanService is the exact search service a setup plan approves.
type PlanService struct {
	Image          string   `json:"image"`
	Tag            string   `json:"tag"`
	IndexDigest    string   `json:"index_digest"`
	Engines        []string `json:"engines"`
	Destinations   []string `json:"destinations"`
	ConfigHash     string   `json:"config_hash"`
	ConfigLocation string   `json:"config_location"`
	Disclosure     string   `json:"disclosure"`
	// DownloadBytes is the compressed image size when the registry reports
	// it; nil is shown as Unknown. Disk use after unpacking is not estimated.
	DownloadBytes *int64 `json:"download_bytes"`
}

// ServiceRecord is the search service identity and live check saved with a setup.
type ServiceRecord struct {
	Image       string       `json:"image"`
	ConfigHash  string       `json:"config_hash"`
	ContainerID string       `json:"container_id"`
	NetworkID   string       `json:"network_id"`
	SizeBytes   *int64       `json:"size_bytes"`
	Check       *SearchCheck `json:"check,omitempty"`
}

// SearchCheck is the content-free outcome of the setup's live search.
type SearchCheck struct {
	At             string         `json:"at"`
	Outcome        string         `json:"outcome"` // passed, skipped_search_off
	Results        int            `json:"results"`
	UsableByEngine map[string]int `json:"usable_by_engine,omitempty"`
	Unresponsive   []string       `json:"unresponsive_engines,omitempty"`
}

// PluginRecord is the verified plugin identity saved with a setup.
type PluginRecord struct {
	Package        string `json:"package"`
	ID             string `json:"id"`
	Version        string `json:"version"`
	Integrity      string `json:"integrity"`
	ManifestDigest string `json:"manifest_digest"`
	InstalledAt    string `json:"installed_at"`
}

func planDigest(p BootPlan) string {
	p.PlanDigest = ""
	b, _ := json.Marshal(p)
	h := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(h[:])
}

func (l *Lab) pluginStage() string {
	p := l.OC.Infra.SearchPlugin
	return filepath.Join(l.Paths.Data, "artifacts", "openclaw-plugin-"+p.ID+"-"+p.Version)
}

// BootRecord is persisted after a successful bootstrap.
type BootRecord struct {
	Image         string `json:"image"`
	Digest        string `json:"digest"`
	Version       string `json:"version"`
	LockQualified bool   `json:"lock_qualified"`
	At            string `json:"at"`
	// Fields below are absent from legacy records, which therefore do not
	// evidence the foundational search setup.
	SizeBytes      *int64         `json:"size_bytes,omitempty"`
	SearchPlugin   *PluginRecord  `json:"search_plugin,omitempty"`
	SearchService  *ServiceRecord `json:"search_service,omitempty"`
	ConfigRevision string         `json:"config_revision,omitempty"`
	PlanDigest     string         `json:"plan_digest,omitempty"`
}

type bootState struct {
	State  string    `json:"state"` // not_started, planned, running, ready, failed
	Plan   *BootPlan `json:"plan,omitempty"`
	Error  string    `json:"error,omitempty"`
	Detail string    `json:"detail,omitempty"`
	Steps  []string  `json:"steps"`
	// Stage is the step the worker most recently entered; StartedAt and
	// FinishedAt bound the latest admitted attempt (in memory only).
	Stage      string `json:"stage,omitempty"`
	StartedAt  string `json:"started_at,omitempty"`
	FinishedAt string `json:"finished_at,omitempty"`
}

func (l *Lab) bootRecord() *BootRecord {
	v, _, _ := l.S.GetSetting("bootstrap")
	if v == "" {
		return nil
	}
	var r BootRecord
	if json.Unmarshal([]byte(v), &r) != nil {
		return nil
	}
	return &r
}

// BootStatus reports engine readiness and bootstrap progress.
func (l *Lab) BootStatus() map[string]any {
	if l.deterministicPackage() {
		return map[string]any{"engine": l.Probe(), "bootstrap": map[string]string{"state": "ready"}, "deterministic_setup": true,
			"data_location": l.Paths.Data, "config_location": l.Paths.Config}
	}
	l.mu.RLock()
	st := l.boot
	st.Steps = append([]string{}, l.boot.Steps...)
	l.mu.RUnlock()
	rec := l.bootRecord()
	if rec != nil && (st.State == "" || st.State == "ready" || st.State == "degraded") {
		ctx, cancel := context.WithTimeout(l.ctx, 20*time.Second)
		st.State, st.Error = l.observeBootstrap(ctx, rec)
		cancel()
	}
	if st.State == "" {
		st.State = "not_started"
	}
	return map[string]any{"engine": l.Probe(), "bootstrap": st, "record": rec, "data_location": l.Paths.Data, "config_location": l.Paths.Config,
		"search_plugin": l.searchPluginStatus(rec)}
}

// searchPluginStatus reports the plugin component without contacting the
// engine; drift is detected by observeBootstrap and Ensure.
func (l *Lab) searchPluginStatus(rec *BootRecord) map[string]any {
	switch {
	case rec == nil:
		return map[string]any{"state": "not_started"}
	case rec.SearchPlugin == nil:
		return map[string]any{"state": "not_set_up", "reason": "This setup predates the search plugin. Review setup to add it."}
	case !l.OC.SearchApproved():
		return map[string]any{"state": "needs_review", "reason": "The approved search plugin differs from the version this build ships. Review setup to update it."}
	}
	on, _, _ := l.S.GetSetting("search.enabled")
	activation := "inactive: search is turned off in Settings"
	if on == "true" {
		activation = "active for the ordinary installer only"
	}
	return map[string]any{"state": "installed", "version": rec.SearchPlugin.Version, "manifest_digest": rec.SearchPlugin.ManifestDigest, "activation": activation}
}

func (l *Lab) observeBootstrap(ctx context.Context, rec *BootRecord) (state, reason string) {
	if rec == nil {
		return "not_started", "The installation assistant has not been set up."
	}
	inst := installer.InstanceFor(installer.Installer)
	c, err := l.OC.ObserveImage(ctx, inst, rec.Image)
	switch {
	case errors.Is(err, engine.ErrNotFound) || (err == nil && !c.Running):
		return "stopped", "The installation assistant is stopped. Review setup to start it again."
	case err != nil:
		return "unknown", "AI Trial Lab could not verify the installation assistant. Check the container engine."
	case rec.Version == "" || rec.Version == "unknown" || !l.OC.Ready(ctx, c):
		return "unknown", "AI Trial Lab could not confirm the installation assistant's health and version."
	}
	if rec.SearchPlugin != nil {
		if !l.OC.SearchApproved() {
			return "failed", "The approved search plugin differs from the version this build ships. Review setup to update it."
		}
		if _, err := l.OC.VerifySearchPlugin(ctx, c.ID, false); err != nil {
			if errors.Is(err, installer.ErrSearchPolicyPending) {
				return "degraded", "The new search setting is applied the next time the installation assistant is used, or review setup."
			}
			if errors.Is(err, installer.ErrPluginDrift) {
				return "failed", "The search plugin's files differ from the approved version, so the installation assistant is blocked. Review setup to repair it."
			}
			return "unknown", "AI Trial Lab could not verify the installation assistant's search plugin."
		}
	}
	// Combined readiness needs the approved search service and its relay.
	// Without them the assistant still works with known official URLs.
	switch on, _, _ := l.S.GetSetting("search.enabled"); {
	case rec.SearchPlugin == nil || rec.SearchService == nil:
		return "degraded", "This setup predates ATL's search service, so name lookup is unavailable. Review setup to add it."
	case on != "true":
		return "degraded", "Search is turned off in Settings, so name lookup is unavailable. Known official URLs still work."
	}
	if err := l.OC.SearchServiceRunning(ctx); err != nil {
		return "degraded", "ATL's search service is unavailable (" + err.Error() + "). Name lookup is unavailable; known official URLs still work. Review setup to repair it."
	}
	if err := l.OC.SearchLinkReady(ctx); err != nil {
		return "degraded", "The installation assistant is not connected to ATL's search service yet. It reconnects the next time it is used, or review setup."
	}
	// Ready only after a passed live search for exactly this approved
	// service, configuration and identity, with its health re-verified.
	svc := rec.SearchService
	switch {
	case svc.Check == nil || svc.Check.Outcome != "passed":
		return "degraded", "Search has not passed a live check since it was turned on. Review setup to run the check."
	case svc.ConfigHash != l.OC.Search.ConfigHash() || svc.Image != l.OC.SearchImage:
		return "degraded", "ATL's search service differs from the approved version. Review setup to repair it."
	}
	sc, err := l.Eng.ContainerState(ctx, installer.SearchContainer())
	if err != nil || sc.ID != svc.ContainerID {
		return "degraded", "ATL's search service is not the one recorded by setup. Review setup to repair it."
	}
	if netID, err := l.Eng.NetworkID(ctx, sandbox.AppNetwork(installer.SearchSubject)); err != nil || netID != svc.NetworkID {
		return "degraded", "ATL's search network is not the one recorded by setup. Review setup to repair it."
	}
	if err := l.searchHealth(ctx, sc.ID); err != nil {
		return "degraded", "ATL's search service failed its health or policy check (" + clip(err.Error(), 160) + "). Review setup to repair it."
	}
	return "ready", ""
}

// searchHealth caches only the live health result for 30 s per container.
// The config and proxy policy are observed for every status read.
func (l *Lab) searchHealth(ctx context.Context, id string) error {
	l.mu.RLock()
	fresh := l.healthID == id && time.Since(l.healthAt) < 30*time.Second
	l.mu.RUnlock()
	if fresh {
		return l.OC.Search.VerifyPolicy(ctx)
	}
	if err := l.OC.Search.Verify(ctx); err != nil {
		return err
	}
	l.mu.Lock()
	l.healthID, l.healthAt = id, time.Now()
	l.mu.Unlock()
	return nil
}

// PlanBootstrap resolves the pinned OpenClaw image for the owner to approve.
//
// It is refused while a bootstrap runs, and a plan resolved while an
// approval was admitted (or a worker ran) is discarded rather than replacing
// the admitted plan or its outcome.
func (l *Lab) PlanBootstrap(ctx context.Context) (*BootPlan, error) {
	l.mu.Lock()
	if l.boot.State == "running" {
		l.mu.Unlock()
		return nil, errBootRunning()
	}
	gen := l.bootGen
	l.mu.Unlock()
	pr := l.Eng.Probe(ctx)
	l.mu.Lock()
	l.probe = pr
	l.mu.Unlock()
	if !pr.Reachable || !pr.Local {
		return nil, fmt.Errorf("the container engine is not ready: %s", strings.Join(pr.Problems, "; "))
	}
	lk := l.OC.Lock
	p := &BootPlan{Repository: lk.Image.Repository, Tag: lk.Image.Tag, Platform: "linux/" + pr.Arch, LockQualified: lk.Qualified, LockNote: lk.Note,
		StateLocations: []string{"engine volume atl_installer_state", l.Paths.Config},
		Instances:      []string{"installer (research and proposals only); your personal OpenClaw is created later, only if you choose to"}}
	ref, err := registry.Parse(lk.Image.Repository + ":" + lk.Image.Tag)
	if err != nil {
		return nil, err
	}
	digest := lk.Image.Digests[p.Platform]
	if digest == nil || !strings.HasPrefix(*digest, "sha256:") || len(*digest) != 71 {
		return nil, fmt.Errorf("this build has no pinned OpenClaw image for %s", p.Platform)
	}
	p.Digest, p.DigestSource = *digest, "lock"
	ref.Digest = *digest
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, rerr := l.Ops.Registry.Resolve(rctx, ref, "linux", pr.Arch)
	if rerr == nil {
		n := res.CompressedBytes
		p.DownloadBytes = &n
	}
	l.completePlan(p)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.boot.State == "running" {
		return nil, errBootRunning()
	}
	if l.bootGen != gen {
		return nil, &apiError{Code: "conflict", Reason: "setup was approved while this download was being prepared; its status is shown instead", Retryable: true, HTTP: 409}
	}
	l.boot = bootState{State: "planned", Plan: p}
	return p, nil
}

// completePlan adds the fixed infrastructure (search plugin pins and the
// configuration revision) and binds the whole plan with its digest.
func (l *Lab) completePlan(p *BootPlan) {
	if inf := l.OC.Infra; inf != nil {
		sp := inf.SearchPlugin
		p.LockQualified = p.LockQualified && inf.Qualified
		if !inf.Qualified {
			p.LockNote = strings.TrimSpace(p.LockNote + " " + inf.Note)
		}
		p.SearchPlugin = &PlanPlugin{Package: sp.Package, ID: sp.ID, Version: sp.Version, Tarball: sp.Tarball, Integrity: sp.Integrity,
			ArchiveBytes: sp.ArchiveBytes, ManifestDigest: sp.ExpectedManifestDigest(), AcceptedSurface: sp.DeclaredSurface,
			StageLocation: l.pluginStage(),
			Activation:    "installed offline into the ordinary installer only; search is on for a new setup unless you turned it off earlier in Settings"}
		p.StateLocations = append(p.StateLocations, l.pluginStage())
		if img, err := l.OC.Search.Image(p.Platform); err == nil {
			x := inf.SearXNG
			p.SearchService = &PlanService{Image: img, Tag: x.Tag, IndexDigest: x.IndexDigest, Engines: x.Engines,
				Destinations: x.Destinations, ConfigHash: l.OC.Search.ConfigHash(), ConfigLocation: l.OC.Search.Dir,
				Disclosure: "Search queries from the installation assistant go to these public search engines. No private data, files or credentials are sent, and no search API key is needed."}
			if ref, err := registry.Parse(img); err == nil {
				rctx, cancel := context.WithTimeout(l.ctx, 20*time.Second)
				if res, err := l.Ops.Registry.Resolve(rctx, ref, "linux", strings.TrimPrefix(p.Platform, "linux/")); err == nil && res.CompressedBytes > 0 {
					n := res.CompressedBytes
					p.SearchService.DownloadBytes = &n
				}
				cancel()
			}
			p.StateLocations = append(p.StateLocations, "engine network atl_app_search", l.OC.Search.Dir)
		}
		p.ConfigRevision = l.OC.ConfigRevision()
	}
	p.PlanDigest = planDigest(*p)
}

// ApproveBootstrap pulls the approved digest and starts both instances.
// It runs in the background; failures keep diagnostics and allow retry of
// incomplete work (completed effects are detected and skipped).
func (l *Lab) ApproveBootstrap(digest, digestOfPlan string, acknowledgeUnqualified bool) error {
	l.shutdown.mu.Lock()
	defer l.shutdown.mu.Unlock()
	if l.shutdown.closing {
		return shuttingDown()
	}
	l.mu.Lock()
	plan := l.boot.Plan
	if plan == nil || plan.Digest != digest || !strings.HasPrefix(digest, "sha256:") {
		l.mu.Unlock()
		return &apiError{Code: "digest_mismatch", Reason: "approve the digest shown in the current bootstrap plan", HTTP: 409}
	}
	// The approval binds the whole plan: image, plugin pins and config
	// revision. A stale, edited or substituted plan is refused.
	if plan.PlanDigest != digestOfPlan || plan.PlanDigest != "" && plan.PlanDigest != planDigest(*plan) {
		l.mu.Unlock()
		return &apiError{Code: "plan_mismatch", Reason: "this setup plan changed or is stale. Review the current plan and approve it again", HTTP: 409}
	}
	if (!plan.LockQualified || plan.DigestSource != "lock") && !acknowledgeUnqualified {
		l.mu.Unlock()
		reason := "this candidate does not ship a tested OpenClaw lock; the digest was resolved now."
		if plan.DigestSource == "lock" {
			reason = "the image digest is pinned in the lock, but this OpenClaw lock is unqualified."
		}
		return &apiError{Code: "unqualified_lock", Reason: reason + " Acknowledge that explicitly to continue (qualification stays blocked)", HTTP: 409}
	}
	if l.boot.State == "running" {
		l.mu.Unlock()
		return errBootRunning()
	}
	if l.boot.State != "planned" && l.boot.State != "failed" {
		l.mu.Unlock()
		return &apiError{Code: "approval_consumed", Reason: "this setup plan was already used. Review a new plan if setup is needed again", HTTP: 409}
	}
	l.bootGen++
	l.boot.State, l.boot.Error, l.boot.Detail, l.boot.Steps, l.boot.Stage = "running", "", "", nil, "starting setup"
	l.boot.StartedAt, l.boot.FinishedAt = time.Now().UTC().Format(time.RFC3339Nano), ""
	l.mu.Unlock()
	l.S.Audit("owner", "bootstrap.approve", digest, nil)
	l.shutdown.workers.Add(1)
	go func() {
		defer l.shutdown.workers.Done()
		l.runBootstrap(plan)
	}()
	return nil
}

// errBootRunning is returned when a bootstrap is already running; clients
// follow its status (GET /bootstrap) rather than submitting again.
func errBootRunning() error {
	return &apiError{Code: "bootstrap_running", Reason: "setup is already running; its progress is shown", HTTP: 409}
}

// bootStep records the stage the worker is entering. detail (optional) is
// appended to the step journal only.
func (l *Lab) bootStep(stage string, detail ...string) {
	line := stage
	if len(detail) > 0 && detail[0] != "" {
		line += ": " + detail[0]
	}
	l.mu.Lock()
	l.boot.Stage = stage
	l.boot.Steps = append(l.boot.Steps, time.Now().UTC().Format(time.RFC3339)+" "+line)
	l.mu.Unlock()
}

func (l *Lab) runBootstrap(plan *BootPlan) {
	ctx, cancel := context.WithTimeout(l.ctx, 30*time.Minute)
	defer cancel()
	attempt, journalErr := l.beginAttempt(ctx)
	previous := l.bootRecord()
	err := func() error {
		if journalErr != nil {
			return errors.New("could not record setup intent")
		}
		ref := plan.Repository + "@" + plan.Digest
		l.bootStep("checking for the approved image", ref)
		if _, _, err := l.Eng.ImageInfo(ctx, ref); err != nil {
			l.bootStep("downloading the approved OpenClaw image", ref)
			if err := l.Eng.Pull(ctx, ref); err != nil {
				return err
			}
		} else {
			l.bootStep("reusing the approved image already present", ref)
		}
		if _, _, err := l.Eng.ImageInfo(ctx, ref); err != nil {
			return errors.New("the pulled image could not be observed")
		}
		l.OC.Image = ref
		if sp := plan.SearchPlugin; sp != nil {
			lk := l.OC.Infra.SearchPlugin
			if sp.Integrity != lk.Integrity || sp.Version != lk.Version || sp.ManifestDigest != lk.ExpectedManifestDigest() {
				return errors.New("the approved search plugin differs from this build's lock")
			}
		}
		var svc *ServiceRecord
		if ps := plan.SearchService; ps != nil {
			want, err := l.OC.Search.Image(plan.Platform)
			if err != nil || ps.Image != want || ps.ConfigHash != l.OC.Search.ConfigHash() {
				return errors.New("the approved search service differs from this build's lock")
			}
			l.bootStep("checking for the approved search service image", ps.Image)
			if _, _, err := l.Eng.ImageInfo(ctx, ps.Image); err != nil {
				l.bootStep("downloading the approved search service image", ps.Image)
				if err := l.Eng.Pull(ctx, ps.Image); err != nil {
					return fmt.Errorf("search service image: %w", err)
				}
			}
			if _, _, err := l.Eng.ImageInfo(ctx, ps.Image); err != nil {
				return errors.New("the pulled search service image could not be observed")
			}
			// Search is on by default for a newly approved setup; an
			// explicit earlier choice to turn it off is kept.
			if v, _, _ := l.S.GetSetting("search.enabled"); v == "" {
				if err := l.S.SetSetting("search.enabled", "true", -1); err != nil {
					return err
				}
			}
			l.bootStep("starting the search service", strings.Join(ps.Engines, ", "))
			l.OC.SearchImage = ps.Image
			if err := l.OC.Search.Ensure(ctx, ps.Image, attempt.ID); err != nil {
				return fmt.Errorf("search service: %w", err)
			}
			svc = &ServiceRecord{Image: ps.Image, ConfigHash: ps.ConfigHash}
			c, err := l.Eng.ContainerState(ctx, installer.SearchContainer())
			if err != nil {
				return fmt.Errorf("search service: %w", err)
			}
			svc.ContainerID = c.ID
			if svc.NetworkID, err = l.Eng.NetworkID(ctx, sandbox.AppNetwork(installer.SearchSubject)); err != nil {
				return fmt.Errorf("search service network: %w", err)
			}
			if _, size, err := l.Eng.ImageInfo(ctx, ps.Image); err == nil && size > 0 {
				svc.SizeBytes = &size
			}
		}
		// v1.4 §3: only the installer starts at bootstrap; the personal
		// instance is opt-in and created on first explicit use.
		route, _, routeErr := l.S.GetSetting("instance.installer.route")
		reuseInstaller := svc != nil && plan.SearchPlugin != nil && previous != nil && previous.SearchPlugin != nil &&
			previous.Image == ref && previous.ConfigRevision == plan.ConfigRevision &&
			previous.SearchPlugin.ManifestDigest == plan.SearchPlugin.ManifestDigest &&
			previous.SearchService != nil && previous.SearchService.Image == svc.Image &&
			previous.SearchService.ConfigHash == svc.ConfigHash &&
			previous.SearchService.Check != nil && previous.SearchService.Check.Outcome == "passed" &&
			routeErr == nil && route == "" && l.OC.CanReuseSearchInstaller(ctx)
		if reuseInstaller {
			l.bootStep("reusing the verified running installation assistant")
		} else {
			var opts installer.EnsureOptions
			if sp := plan.SearchPlugin; sp != nil {
				l.bootStep("obtaining the approved search plugin (reused only if it verifies)", sp.Package+"@"+sp.Version)
				opts.PluginStage = l.pluginStage()
				if err := l.OC.Infra.SearchPlugin.Acquire(ctx, l.pluginHTTP, opts.PluginStage, l.S, attempt.ID); err != nil {
					return fmt.Errorf("search plugin: %w", err)
				}
				l.bootStep("installing the search plugin offline")
			}
			l.bootStep("starting the installation assistant")
			if err := l.OC.EnsureWith(ctx, installer.InstanceFor(installer.Installer), nil, attempt.ID, opts); err != nil {
				return fmt.Errorf("installer instance: %w", err)
			}
		}
		l.bootStep("checking the installation assistant's version")
		versionCtx, stopVersion := context.WithTimeout(ctx, 8*time.Second)
		ver := l.OC.Version(versionCtx, installer.InstanceFor(installer.Installer))
		stopVersion()
		if ver == "unknown" || ver == "" || (l.OC.Lock.Image.Version != nil && ver != *l.OC.Lock.Image.Version) {
			return errors.New("the installation assistant did not report the expected OpenClaw version")
		}
		if svc != nil {
			check, err := l.setupSearchCheck(ctx)
			if err != nil {
				return err
			}
			svc.Check = check
		}
		l.bootStep("saving the setup result")
		rec := BootRecord{Image: ref, Digest: plan.Digest, Version: ver, LockQualified: plan.LockQualified, At: store.Now(),
			ConfigRevision: plan.ConfigRevision, PlanDigest: plan.PlanDigest}
		if reuseInstaller {
			rec.SearchPlugin = previous.SearchPlugin
		} else if sp := plan.SearchPlugin; sp != nil {
			rec.SearchPlugin = &PluginRecord{Package: sp.Package, ID: sp.ID, Version: sp.Version, Integrity: sp.Integrity,
				ManifestDigest: sp.ManifestDigest, InstalledAt: store.Now()}
		}
		rec.SearchService = svc
		if _, size, err := l.Eng.ImageInfo(ctx, ref); err == nil && size > 0 {
			rec.SizeBytes = &size
		}
		b, _ := json.Marshal(rec)
		_ = l.S.SetSetting("instance.installer.route", "", -1)
		if err := l.S.SetSetting("bootstrap", string(b), -1); err != nil {
			return err
		}
		l.OC.SetSearchApproved(rec.SearchPlugin != nil)
		return nil
	}()
	if err != nil {
		l.bootStep("stopping what this failed attempt started")
	}
	if journalErr == nil {
		l.endAttempt(attempt, err != nil)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.boot.FinishedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if err != nil {
		l.boot.State, l.boot.Error = "failed", redact.String(err.Error())
		var startupErr *installer.StartupError
		if errors.As(err, &startupErr) {
			l.boot.Detail = startupErr.Detail
			l.S.Audit("supervisor", "bootstrap.failed", plan.Digest, map[string]string{"stage": l.boot.Stage, "reason": startupErr.Reason, "detail": startupErr.Detail})
		}
		return
	}
	l.boot.State, l.boot.Stage = "ready", "completed"
}

// setupSearchCheck runs the real web_search tool through the ordinary
// installer's authenticated gateway, credential-free, for the fixed harmless
// query. It is required before setup completes unless the owner turned
// search off. A failure is never recorded as an empty successful search.
func (l *Lab) setupSearchCheck(ctx context.Context) (*SearchCheck, error) {
	if v, _, _ := l.S.GetSetting("search.enabled"); v != "true" {
		l.bootStep("skipping the live search check: search is turned off in Settings")
		return &SearchCheck{At: store.Now(), Outcome: "skipped_search_off"}, nil
	}
	l.bootStep("checking a live search through the installation assistant")
	if err := l.OC.SearchLinkReady(ctx); err != nil {
		return nil, fmt.Errorf("search check: %w", err)
	}
	c, err := l.OC.Observe(ctx, installer.InstanceFor(installer.Installer))
	if err != nil {
		return nil, fmt.Errorf("search check: %w", err)
	}
	x := l.OC.Infra.SearXNG
	results, err := l.OC.InvokeSearch(ctx, c.ID, "web_search", "env", x.ProbeQuery, x.ProbeCount)
	if err != nil {
		reason := err.Error()
		if d, derr := l.OC.Search.EngineDiagnostics(ctx); derr == nil && len(d.Unresponsive) > 0 {
			reason += "; search engines reported: " + strings.Join(d.Unresponsive, "; ")
		}
		return nil, fmt.Errorf("search check: %s", reason)
	}
	check := &SearchCheck{At: store.Now(), Outcome: "passed", Results: len(results)}
	if d, err := l.OC.Search.EngineDiagnostics(ctx); err == nil {
		check.UsableByEngine, check.Unresponsive = d.UsableByEngine, d.Unresponsive
	}
	return check, nil
}

// CheckRoute runs the route preflight then an authorised minimal functional
// call (a fixed harmless test turn) through the installer on exactly this
// route, and records the evidence. It never selects a substitute.
func (l *Lab) CheckRoute(ctx context.Context, id string) (routes.Route, error) {
	r, err := l.Routes.Get(id)
	if err != nil {
		return r, err
	}
	if l.OC.Image == "" {
		return r, &apiError{Code: "not_bootstrapped", Reason: "set up OpenClaw first", HTTP: 409}
	}
	pf := l.Routes.Check(id, "installer", false, true)
	if !pf.OK {
		return r, &apiError{Code: "route_blocked", Reason: strings.Join(pf.Reasons, "; "), HTTP: 403}
	}
	if r.Kind == routes.OpenRouter {
		stage(ctx, "checking the spending cap")
		key, ok, _ := l.Secrets.Get(r.SecretName)
		if !ok {
			return r, &apiError{Code: "missing_key", Reason: "store the OpenRouter key first", HTTP: 409}
		}
		c, err := l.Routes.CheckOpenRouterKey(ctx, key)
		if err != nil {
			l.Routes.Record(id, "cap", "fail", err.Error(), routes.Failed)
			return l.Routes.Get(id)
		}
		l.Routes.SetCap(id, c)
		if !c.Verified {
			l.Routes.Record(id, "cap", "fail", routes.ErrUncapped.Error(), routes.Failed)
			return l.Routes.Get(id)
		}
	}
	var res *installer.TurnResult
	var turnErr error
	inst := l.Ops.InstallerForRoute(r)
	stage(ctx, "waiting for and configuring the shared installation assistant")
	if err := l.Ops.WithInstallerFor(ctx, inst, r, "route-check", func() error {
		stage(ctx, "sending the approved test message")
		res, turnErr = l.OC.Turn(ctx, installer.InstanceFor(inst), "atl-route-check-"+id, l.OC.ModelID(r.Kind, r.Model), 120*time.Second, l.OC.Lock.TestTurn)
		return nil
	}); err != nil {
		l.Routes.Record(id, "config", "fail", err.Error(), routes.Failed)
		return l.Routes.Get(id)
	}
	stage(ctx, "reading the result")
	err = turnErr
	if err != nil {
		state := routes.Failed
		if strings.Contains(strings.ToLower(err.Error()), "auth") || strings.Contains(strings.ToLower(err.Error()), "login") {
			state = routes.NeedsSignIn
		}
		l.Routes.Record(id, "functional_call", "fail", err.Error(), state)
		return l.Routes.Get(id)
	}
	if !strings.Contains(res.Text, l.OC.Lock.TestExpect) {
		l.Routes.Record(id, "functional_call", "fail", "unexpected reply: "+clip(res.Text, 120), routes.Failed)
		return l.Routes.Get(id)
	}
	// A successful response alone cannot establish subscription billing.
	detail := "test turn answered on model " + l.OC.ModelID(r.Kind, r.Model)
	if r.Kind == routes.ChatGPT || r.Kind == routes.Claude {
		detail += "; billing basis not established by this call"
	}
	l.Routes.Record(id, "functional_call", "pass", detail, routes.Verified)
	return l.Routes.Get(id)
}

// SignIn runs the route's supported app-owned login inside the installer
// instance; the owner completes it on the provider's sign-in surface.
func (l *Lab) SignIn(ctx context.Context, id string, out bool) (string, error) {
	r, err := l.Routes.Get(id)
	if err != nil {
		return "", err
	}
	if l.OC.Image == "" {
		return "", &apiError{Code: "not_bootstrapped", Reason: "set up OpenClaw first", HTTP: 409}
	}
	argv := l.OC.Lock.LoginArgv[r.Kind]
	kind := "sign_in"
	if out {
		argv, kind = l.OC.Lock.LogoutArgv[r.Kind], "revocation"
	}
	var text string
	var code int
	if werr := l.Ops.WithInstaller(ctx, r, "sign-in", func() error {
		text, code, err = l.OC.Interactive(ctx, installer.InstanceFor(installer.Installer), argv)
		return nil
	}); werr != nil {
		return "", werr
	}
	result := "pass"
	if err != nil || code != 0 {
		result = "fail"
	}
	detail := fmt.Sprintf("exit %d", code)
	if out {
		detail += "; local sign-in removed=" + fmt.Sprint(result == "pass") + "; provider-side revocation not confirmed"
	}
	conn := ""
	if out && result == "pass" {
		conn = routes.NeedsSignIn
	}
	l.Routes.Record(id, kind, result, detail, conn)
	if err != nil {
		return text, err
	}
	return text, nil
}

// DisableRoute blocks model work on a route immediately, stops affected
// consumers and reconfigures them without the route's access.
func (l *Lab) DisableRoute(ctx context.Context, id string) (map[string]any, error) {
	r, err := l.Routes.Enable(id, false)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"route": r}
	stage(ctx, "removing this provider's access from the assistants")
	for _, name := range []string{installer.Installer, installer.PrivateInstaller, installer.Personal} {
		cur, _, _ := l.S.GetSetting("instance." + name + ".route")
		if strings.HasPrefix(cur, id+"@") {
			unlock := l.Ops.LockInstaller()
			err := l.OC.Ensure(ctx, installer.InstanceFor(name), nil, "route-disable")
			unlock()
			_ = l.S.SetSetting("instance."+name+".route", "", -1)
			out[name+"_local_access_removed"] = err == nil
		}
	}
	stage(ctx, "stopping apps that use this provider")
	affected := []string{}
	apps, _ := l.S.DB.Query("SELECT id FROM app WHERE management_kind='managed' AND state='ready'")
	for _, a := range apps {
		gs, _ := l.Reg.Grants(a.Str("id"), "", "committed")
		for _, g := range gs {
			if g.ResourceID == "res_cred_"+id {
				if _, err := l.Ops.Lifecycle(a.Str("id"), "stop", "route-disable-"+id+"-"+a.Str("id")+"-"+fmt.Sprint(time.Now().UnixNano())); err == nil {
					affected = append(affected, a.Str("id"))
				}
				_, _ = l.Reg.RevokeGrant(g.ID)
			}
		}
	}
	out["stopped_apps"] = affected
	out["provider_side_revocation"] = "not confirmed: revoke the key or sign out at the provider to be certain"
	if r.Kind == routes.OpenRouter && r.SecretName != "" {
		_ = l.Secrets.Delete(r.SecretName)
		out["local_key_deleted"] = true
	}
	return out, nil
}

// PersonalStatus reports whether the opt-in personal instance exists.
//
// A personal instance left by an earlier build (which created it at
// bootstrap) is recognised as already created, without starting it
// (audit 6a39fbb L7).
func (l *Lab) PersonalStatus(ctx context.Context) map[string]any {
	v, _, _ := l.S.GetSetting("instance.personal.created")
	if v != "true" {
		inst := installer.InstanceFor(installer.Personal)
		if cs, err := l.Eng.Inspect(ctx, inst.Container); err == nil && len(cs) == 1 {
			v = "true"
		}
	}
	route, _, _ := l.S.GetSetting("instance.personal.route")
	return map[string]any{"created": v == "true", "route": strings.SplitN(route, "@", 2)[0],
		"creates": []string{"engine volume atl_personal_state", "network atl_app_personal", "a loopback-only web UI"}}
}

// ConfigurePersonal creates (on first use, only with explicit approval) or
// reconfigures the personal OpenClaw with a route and publishes its UI on
// loopback.
func (l *Lab) ConfigurePersonal(ctx context.Context, routeID string, approveCreate bool) (string, error) {
	if l.deterministicPackage() && l.PersonalStatus(ctx)["created"] != true {
		return "", &apiError{Code: "personal_setup_retired", Reason: "Use the OpenClaw catalogue entry to prepare a new installation.", HTTP: 409}
	}
	if v, _, _ := l.S.GetSetting("instance.personal.created"); v != "true" && !approveCreate {
		return "", &apiError{Code: "approval_required", Reason: "creating your personal OpenClaw needs your approval: it adds its own state volume, network and a loopback-only web UI", HTTP: 409}
	}
	r, err := l.Routes.Get(routeID)
	if err != nil {
		return "", err
	}
	pf := l.Routes.Check(routeID, "personal", false, false)
	if !pf.OK {
		return "", &apiError{Code: "route_blocked", Reason: strings.Join(pf.Reasons, "; "), HTTP: 403}
	}
	rc, err := l.Ops.RouteConfig(r)
	if err != nil {
		return "", err
	}
	stage(ctx, "preparing and starting your OpenClaw")
	inst := installer.InstanceFor(installer.Personal)
	hp, err := l.personalPort()
	if err != nil {
		return "", err
	}
	if err := l.OC.EnsureWith(ctx, inst, rc, "personal", installer.EnsureOptions{PersonalPort: hp}); err != nil {
		return "", err
	}
	_ = l.S.SetSetting("instance.personal.route", r.ID+"@"+fmt.Sprint(r.Version), -1)
	if err := l.S.SetSetting("instance.personal.created", "true", -1); err != nil {
		return "", err
	}
	stage(ctx, "publishing its address on this computer")
	if err := l.SB.EnsurePublish(ctx, installer.Personal, "personal", "web", "openclaw", l.OC.Lock.GatewayPort, hp); err != nil {
		return "", err
	}
	return l.personalBrowserHandoff(ctx, hp)
}

func (l *Lab) personalPort() (int, error) {
	v, rev, err := l.S.GetSetting("port:personal:web")
	if err != nil {
		return 0, err
	}
	if rev > 0 {
		hp, err := strconv.Atoi(v)
		if err != nil || hp < 1 || hp > 65535 {
			return 0, errors.New("personal OpenClaw has an invalid loopback publication port")
		}
		return hp, nil
	}
	return installer.PersonalPort, l.S.SetSetting("port:personal:web", strconv.Itoa(installer.PersonalPort), 0)
}

// personalBrowserHandoff delivers the pinned CLI's one-time owner bootstrap
// exclusively to the authenticated caller. Its JSON may contain credentials.
func (l *Lab) personalBrowserHandoff(ctx context.Context, hostPort int) (string, error) {
	c, err := l.OC.Observe(ctx, installer.InstanceFor(installer.Personal))
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	argv := append(append([]string{}, l.OC.Lock.CLIArgv...), "dashboard", "--json")
	out, exit, err := l.Eng.Exec(ctx, c.ID, argv, nil)
	if err != nil || exit != 0 {
		return "", errors.New("OpenClaw did not issue a one-time browser link")
	}
	return parsePersonalBrowserHandoff(out, l.OC.Lock.GatewayPort, hostPort)
}

func parsePersonalBrowserHandoff(out []byte, gatewayPort, hostPort int) (string, error) {
	invalid := errors.New("OpenClaw returned an invalid one-time browser link")
	var handoff struct {
		OK         bool
		BrowserURL string `json:"browserUrl"`
		Expires    int64  `json:"browserBootstrapExpiresAtMs"`
	}
	if json.Unmarshal(out, &handoff) != nil || !handoff.OK || handoff.Expires <= time.Now().UnixMilli() {
		return "", invalid
	}
	internal := net.JoinHostPort("127.0.0.1", strconv.Itoa(gatewayPort))
	browser, err := url.Parse(handoff.BrowserURL)
	if err != nil || browser.Scheme != "http" || browser.Host != internal || browser.User != nil ||
		(browser.EscapedPath() != "/" && browser.EscapedPath() != "") || browser.RawQuery != "" || browser.ForceQuery {
		return "", invalid
	}
	fragment, err := url.ParseQuery(browser.Fragment)
	if err != nil || len(fragment) != 3 || len(fragment["bootstrapToken"]) != 1 || fragment.Get("bootstrapToken") == "" ||
		len(fragment["bootstrapProfile"]) != 1 || fragment.Get("bootstrapProfile") != "owner" ||
		len(fragment["gatewayUrl"]) != 1 || (fragment.Get("gatewayUrl") != "ws://"+internal && fragment.Get("gatewayUrl") != "ws://"+internal+"/") {
		return "", invalid
	}
	browser.Host = net.JoinHostPort("127.0.0.1", strconv.Itoa(hostPort))
	browser.Path = "/"
	fragment.Set("gatewayUrl", "ws://"+browser.Host)
	browser.Fragment, browser.RawFragment = fragment.Encode(), ""
	return browser.String(), nil
}

var _ = sandbox.AppNetwork

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
