package atl

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/ops"
	"github.com/alexchwong/ai-trial-lab/internal/registry"
	"github.com/alexchwong/ai-trial-lab/internal/resources"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// Original private interfaces (amendment §4). Open dispatches by the
// verified launch kind. A private web app opens in an on-demand isolated
// browser instance on that app's internal network; the owner sees it through
// ATL's own noVNC client served from ATL's origin. Only display and input
// cross the boundary: the browser's VNC backend is reached through an engine
// exec byte stream bridged to an authenticated same-origin WebSocket bound
// to the owner session, the app and the display instance. The app's port
// and the VNC backend are never published, and the app's HTML and scripts
// never load in the ordinary host browser.

//go:embed browser.lock.json
var browserLockJSON []byte

// BrowserLock is the display browser's pinned image and argv.
type BrowserLock struct {
	Schema    string `json:"schema"`
	Qualified bool   `json:"qualified"`
	Note      string `json:"note"`
	Image     struct {
		Repository string             `json:"repository"`
		Tag        string             `json:"tag"`
		Digests    map[string]*string `json:"digests"`
	} `json:"image"`
	Source        string            `json:"source"`
	Permissions   string            `json:"permissions"`
	Env           map[string]string `json:"env"`
	Startup       string            `json:"startup,omitempty"`
	ProfileFormat string            `json:"profile_format,omitempty"`
	ProfileTarget string            `json:"profile_target"`
	ReadyArgv     []string          `json:"-"`
	BridgeArgv    []string          `json:"-"`
	MemoryBytes   int64             `json:"memory_bytes"`
}

func loadBrowserLock() (*BrowserLock, error) {
	var lk BrowserLock
	dec := json.NewDecoder(strings.NewReader(string(browserLockJSON)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&lk); err != nil {
		return nil, err
	}
	if lk.Schema != "atl.browser-lock/1" || lk.Image.Repository == "" || lk.ProfileTarget == "" || lk.ProfileFormat == "" {
		return nil, errors.New("invalid browser lock")
	}
	switch lk.Startup {
	case "selenium_firefox":
		lk.ReadyArgv = []string{"/bin/sh", "-c", seleniumReady}
		lk.BridgeArgv = []string{"/usr/bin/python3", "-u", "-c", seleniumRelay}
	default:
		return nil, errors.New("unsupported browser startup")
	}
	return &lk, nil
}

// display is one open isolated browser instance.
type display struct {
	ID        string
	AppID     string
	Session   string
	Container string
	boundary  engine.Expect
	claim     string
	cleanupMu sync.Mutex
	ticket    string
	ticketExp time.Time
	conns     map[*wsConn]context.CancelFunc
}

type displays struct {
	open    sync.Mutex
	mu      sync.Mutex
	byID    map[string]*display
	pending map[string]*display
}

// DisplayPlan discloses the browser image before any download.
type DisplayPlan struct {
	Reference     string `json:"reference"`
	Digest        string `json:"digest"`
	DownloadBytes *int64 `json:"download_bytes"`
	Source        string `json:"source"`
	Permissions   string `json:"permissions"`
	LockQualified bool   `json:"lock_qualified"`
	LockSHA256    string `json:"lock_sha256"`
	LockNote      string `json:"lock_note"`
}

func browserLockHash() string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(browserLockJSON))
}

func (lk *BrowserLock) pinnedRef(arch string) string {
	if digest := lk.Image.Digests["linux/"+arch]; digest != nil && *digest != "" {
		return lk.Image.Repository + "@" + *digest
	}
	return ""
}

// DisplayStatus reports whether the display browser is installed.
func (l *Lab) DisplayStatus(ctx context.Context) map[string]any {
	img, _, _ := l.S.GetSetting("display.image")
	out := map[string]any{"image": img, "installed": false}
	if lk, err := loadBrowserLock(); err == nil {
		out["lock_qualified"], out["source"], out["permissions"] = lk.Qualified, lk.Source, lk.Permissions
		if want := lk.pinnedRef(l.Probe().Arch); img != "" && want != img {
			out["reason_code"] = "replacement_required"
			return out
		}
	}
	if img != "" {
		if _, _, err := l.Eng.ImageInfo(ctx, img); err == nil {
			out["installed"] = true
		}
	}
	return out
}

// PlanDisplay resolves the display browser's digest and size for approval.
func (l *Lab) PlanDisplay(ctx context.Context) (*DisplayPlan, error) {
	lk, err := loadBrowserLock()
	if err != nil {
		return nil, err
	}
	arch := l.Probe().Arch
	if lk.pinnedRef(arch) == "" {
		return nil, &apiError{Code: "display_unavailable", Reason: "this engine architecture has no pinned display browser", HTTP: 409}
	}
	// Docker Hub accepts docker.io in image names, while its Distribution API
	// is served at registry-1.docker.io. The parser uses that host for short names.
	ref, err := registry.Parse(strings.TrimPrefix(lk.Image.Repository, "docker.io/") + ":" + lk.Image.Tag)
	if err != nil {
		return nil, err
	}
	p := &DisplayPlan{Reference: lk.Image.Repository, Source: lk.Source, Permissions: lk.Permissions, LockQualified: lk.Qualified, LockNote: lk.Note, LockSHA256: browserLockHash()}
	if d := lk.Image.Digests["linux/"+arch]; d != nil && *d != "" {
		p.Digest, ref.Digest = *d, *d
	}
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, rerr := l.Ops.Registry.Resolve(rctx, ref, "linux", arch)
	switch {
	case rerr == nil:
		if p.Digest == "" {
			p.Digest = res.IndexDigest
		}
		n := res.CompressedBytes
		p.DownloadBytes = &n
	case p.Digest == "":
		return nil, fmt.Errorf("could not resolve the display browser image: %v", rerr)
	}
	b, _ := json.Marshal(p)
	return p, l.S.SetSetting("display.plan", string(b), -1)
}

// ApproveDisplay pulls exactly the approved browser digest.
func (l *Lab) ApproveDisplay(ctx context.Context, digest string, acknowledgeUnqualified bool) (map[string]any, error) {
	v, _, _ := l.S.GetSetting("display.plan")
	var p DisplayPlan
	if v == "" || json.Unmarshal([]byte(v), &p) != nil || p.Digest != digest {
		return nil, &apiError{Code: "digest_mismatch", Reason: "approve the digest shown in the current display plan", HTTP: 409}
	}
	lk, err := loadBrowserLock()
	if err != nil {
		return nil, err
	}
	if want := lk.pinnedRef(l.Probe().Arch); want == "" ||
		want != p.Reference+"@"+p.Digest || p.LockSHA256 != browserLockHash() || p.LockQualified != lk.Qualified {
		return nil, &apiError{Code: "digest_mismatch", Reason: "prepare a fresh display plan for this browser lock", HTTP: 409}
	}
	if !p.LockQualified && !acknowledgeUnqualified {
		return nil, &apiError{Code: "lock_unqualified", Reason: "the display browser lock is unqualified; acknowledge it explicitly to continue", HTTP: 409}
	}
	ref := p.Reference + "@" + p.Digest
	stage(ctx, "downloading the approved display browser image")
	if err := l.Eng.Pull(ctx, ref); err != nil {
		return nil, err
	}
	stage(ctx, "recording the installed image")
	if err := l.S.SetSetting("display.image", ref, -1); err != nil {
		return nil, err
	}
	l.Ops.BrowserImage = ref
	l.S.Audit("owner", "display.image_approved", ref, map[string]any{"qualified": p.LockQualified})
	stage(ctx, "reading back the installed image")
	return l.DisplayStatus(ctx), nil
}

// openPrivate dispatches a private app's Open by its verified launch kind.
func (l *Lab) openPrivate(ctx context.Context, r *http.Request, appID string, man *contract.Manifest, rt *ops.Runtime) (any, error) {
	if _, err := l.Ops.PrivateEligible(ctx, appID); err != nil {
		return nil, err
	}
	switch man.Launch.Kind {
	case "argv":
		return map[string]any{"kind": "cli", "argv": man.Launch.Argv, "note": "Verified command; Run executes exactly this inside the private app (output bounded)."}, nil
	case "service":
		if man.InterfaceKind == "api" {
			for _, pm := range rt.Ports {
				if man.Launch.PortName != nil && pm.Name == *man.Launch.PortName {
					return map[string]any{"kind": "api", "endpoint": fmt.Sprintf("http://%s:%d%s", resources.UniqueAlias(appID, rt.ServiceID), pm.ContainerPort, deref(man.Launch.Target)),
						"exposure": "inside the private boundary only: reachable by approved private apps through a private link; never published on this computer"}, nil
				}
			}
			return nil, &apiError{Code: "launch_unverified", Reason: "the verified API port is not in the runtime record", HTTP: 409}
		}
		sid, _ := l.sessionID(r)
		return l.openDisplay(ctx, appID, sid, man, rt, nil)
	}
	return nil, &apiError{Code: "unsupported", Reason: "no verified launch target", HTTP: 422}
}

func deref(s *string) string {
	if s == nil {
		return "/"
	}
	return *s
}

// containerSpec builds the production display's isolated engine arguments.
func (lk *BrowserLock) containerSpec(appID, img, vol, origin string) *engine.Spec {
	env := map[string]string{}
	for k, v := range lk.Env {
		env[k] = strings.ReplaceAll(v, "{url}", origin)
	}
	return &engine.Spec{Name: sandbox.ContainerName(appID, "display"), Image: img, Env: env, User: "1200:1201", Argv: []string{"/bin/bash", "-c", seleniumBrowserCommand}, Network: sandbox.AppNetwork(appID),
		Volumes: []engine.VolumeMount{{Name: vol, Target: lk.ProfileTarget}}, MemoryBytes: lk.MemoryBytes, PidsLimit: 1024, TmpfsBytes: 512 << 20,
		Labels: map[string]string{engine.LabelManaged: "true", engine.LabelApp: appID, engine.LabelRole: "display"}}
}

// openDisplay starts (or reuses) the app's isolated browser and issues a
// single-use ticket for the display stream, bound to the owner session.
func (l *Lab) openDisplay(ctx context.Context, appID, sessionID string, man *contract.Manifest, rt *ops.Runtime, onReadinessFailure func(id string, output []byte, code int, err error)) (any, error) {
	lk, err := loadBrowserLock()
	if err != nil {
		return nil, &apiError{Code: "display_unavailable", Reason: "the display helper lock is invalid: " + err.Error(), HTTP: 503}
	}
	img, _, _ := l.S.GetSetting("display.image")
	if img == "" || !strings.Contains(img, "@sha256:") {
		return nil, &apiError{Code: "display_unavailable", Reason: "the isolated display browser is not installed: set it up in Settings (its digest, size, source and permissions are shown first). The app is not published as a fallback.", HTTP: 409}
	}
	if want := lk.pinnedRef(l.Probe().Arch); img != want {
		return nil, &apiError{Code: "display_unavailable", ReasonCode: "replacement_required", Reason: "the installed display browser has been superseded; approve the replacement in Settings. Any previous profile is retained and may require a fresh profile.", HTTP: 409}
	}
	imageID, _, err := l.Eng.ImageInfo(ctx, img)
	if err != nil {
		return nil, &apiError{Code: "display_unavailable", Reason: "the pinned display browser image is missing locally; set it up again in Settings", HTTP: 409}
	}
	port := 0
	for _, pm := range rt.Ports {
		if man.Launch.PortName != nil && pm.Name == *man.Launch.PortName {
			port = pm.ContainerPort
		}
	}
	if port == 0 {
		return nil, &apiError{Code: "launch_unverified", Reason: "the verified web port is not in the runtime record", HTTP: 409}
	}
	origin := fmt.Sprintf("http://%s:%d%s", resources.UniqueAlias(appID, rt.ServiceID), port, deref(man.Launch.Target))
	mu := l.dmu()
	l.disp.open.Lock()
	defer l.disp.open.Unlock()
	if !l.sessionValid(sessionID) {
		return nil, &apiError{Code: "display_refused", Reason: "sign in before opening a private display", HTTP: 403}
	}
	mu.Lock()
	var existing *display
	for _, d := range l.disp.byID {
		if d.AppID == appID && d.Session == sessionID {
			existing = d
			break
		}
	}
	mu.Unlock()
	if existing != nil && existing.boundary.ImageID == imageID && l.displayRunning(ctx, existing) {
		mu.Lock()
		if l.disp.byID[existing.ID] == existing && l.sessionValid(sessionID) {
			existing.ticket, existing.ticketExp = randomHex(24), time.Now().Add(2*time.Minute)
			out := displayResponse(existing)
			mu.Unlock()
			return out, nil
		}
		mu.Unlock()
	}
	if err := l.closeDisplays(ctx, func(d *display) bool { return d.AppID == appID }); err != nil {
		return nil, &apiError{Code: "display_unavailable", Reason: "the previous display could not be stopped", HTTP: 502}
	}
	mu.Lock()
	pending := l.disp.pending[appID]
	mu.Unlock()
	if pending != nil {
		// A previous stop already had its signal. Opening again can
		// observe its exit, but cannot resend the signal or replace it.
		if err := l.cleanupDisplay(ctx, pending, false); err != nil {
			return nil, &apiError{Code: "display_unavailable", Reason: "the previous display stop is unresolved; its profile was preserved", HTTP: 409}
		}
	}
	if err := l.recoverDisplayWriter(ctx, appID); err != nil {
		return nil, &apiError{Code: "display_unavailable", Reason: "the recorded display writer could not be reconciled; its profile was preserved", HTTP: 409}
	}
	name := sandbox.ContainerName(appID, "display")
	if _, err := l.Eng.ContainerState(ctx, name); err == nil {
		return nil, &apiError{Code: "display_unavailable", Reason: "a previous display has no verified session identity; its profile was preserved", HTTP: 409}
	} else if !errors.Is(err, engine.ErrNotFound) {
		return nil, &apiError{Code: "display_unavailable", Reason: "the previous display could not be inspected", HTTP: 502}
	}
	vol, err := l.ensureDisplayProfile(ctx, appID, lk.ProfileFormat)
	if errors.Is(err, engine.ErrNotFound) {
		return nil, &apiError{Code: "display_unavailable", ReasonCode: "profile_missing", Reason: "the recorded browser profile is missing", HTTP: 409}
	}
	if err != nil {
		return nil, &apiError{Code: "display_unavailable", Reason: "the browser profile could not be verified and recorded", HTTP: 409}
	}
	users, _, err := l.Eng.R.Run(ctx, nil, "ps", "-aq", "--no-trunc", "--filter", "volume="+vol)
	if err != nil || strings.TrimSpace(string(users)) != "" {
		return nil, &apiError{Code: "display_unavailable", Reason: "the browser profile may still be in use", HTTP: 409}
	}
	spec := lk.containerSpec(appID, img, vol, origin)
	identity, err := l.recordedDisplayProfile(appID, vol)
	if err != nil {
		return nil, &apiError{Code: "display_unavailable", Reason: "the browser profile generation could not be observed", HTTP: 409}
	}
	engineID, err := l.Eng.ID(ctx)
	if err != nil {
		return nil, &apiError{Code: "display_unavailable", Reason: "the browser engine identity could not be observed", HTTP: 409}
	}
	boundary := engine.Expect{ImageID: imageID, Networks: []string{spec.Network}, Volumes: spec.Volumes}
	boundary.Volumes[0].Identity = identity
	writer := displayWriter{EngineID: engineID, Claim: store.NewID("display"), Boundary: boundary}
	if !l.verifyDisplayProfile(ctx, writer) {
		return nil, &apiError{Code: "display_unavailable", Reason: "the browser profile generation changed", HTTP: 409}
	}
	spec.Labels[engine.LabelCreated] = writer.Claim
	previous, rev, err := l.readDisplayWriter(appID)
	if err != nil || previous.Claim != "" || l.saveDisplayWriter(appID, rev, writer) != nil {
		return nil, &apiError{Code: "display_unavailable", Reason: "the browser creation intent could not be recorded", HTTP: 409}
	}
	id, err := l.Eng.Create(ctx, spec, l.Paths.Run+"/display-"+appID+".env")
	if err != nil {
		return nil, &apiError{Code: "display_unavailable", Reason: "the display browser could not be created", HTTP: 502}
	}
	writer.Container = id
	observed, err := l.Eng.ContainerState(ctx, id)
	if err != nil || !writer.matches(observed, appID) || !l.verifyDisplayProfile(ctx, writer) ||
		l.saveDisplayWriter(appID, rev+1, writer) != nil {
		return nil, &apiError{Code: "display_unavailable", Reason: "the browser creation identity could not be verified and recorded", HTTP: 502}
	}
	d := &display{ID: randomHex(12), AppID: appID, Session: sessionID, Container: id, boundary: boundary, claim: writer.Claim,
		conns: map[*wsConn]context.CancelFunc{}}
	if err := l.Eng.Start(ctx, id); err != nil {
		return nil, &apiError{Code: "display_unavailable", Reason: l.discardDisplay(d, "the display browser could not start"), HTTP: 502}
	}
	reason := "the display browser's VNC backend did not become ready (launch verification failed)"
	var probeOutput []byte
	var probeCode int
	var probeErr error
	ready := false
	for range 30 {
		c, err := l.Eng.ContainerState(ctx, id)
		if err != nil || !ownsDisplay(c, appID) || len(engine.Verify(*c, boundary)) != 0 {
			reason = "the display browser's isolation could not be verified"
			break
		}
		if !c.Running {
			reason = fmt.Sprintf("the display browser exited before VNC was ready (exit %d)", c.ExitCode)
			break
		}
		probeOutput, probeCode, probeErr = l.Eng.Exec(ctx, id, lk.ReadyArgv, nil)
		if probeErr == nil && probeCode == 0 {
			ready = true
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	if !ready {
		if onReadinessFailure != nil {
			onReadinessFailure(id, probeOutput, probeCode, probeErr)
		}
		l.S.Audit("supervisor", "app.display_start_failed", appID, map[string]any{"reason": reason, "probe_exit": probeCode})
		return nil, &apiError{Code: "display_unavailable", Reason: l.discardDisplay(d, reason), HTTP: 502}
	}
	d.ticket, d.ticketExp = randomHex(24), time.Now().Add(2*time.Minute)
	mu.Lock()
	if !l.sessionValid(sessionID) {
		mu.Unlock()
		return nil, &apiError{Code: "display_refused", Reason: l.discardDisplay(d, "the owner session ended during display startup"), HTTP: 403}
	}
	out := displayResponse(d)
	l.disp.byID[d.ID] = d
	mu.Unlock()
	l.S.Audit("owner", "app.display_open", appID, map[string]any{"instance": d.ID})
	return out, nil
}

// Versioned profiles have a separate inventory key so the legacy record remains
// readable and purge can account for both volumes.
type displayProfile struct {
	engine.VolumeMount
	Claim string `json:"creation_claim,omitempty"`
}

func (l *Lab) ensureDisplayProfile(ctx context.Context, appID, format string) (string, error) {
	vol := "atl_" + appID + "_browser"
	labels := map[string]string{engine.LabelManaged: "true", engine.LabelApp: appID, engine.LabelRole: "state", engine.LabelCreated: store.NewID("vol")}

	vol += "_" + format
	const formatLabel = "atl.browser-profile-format"
	labels[formatLabel] = format
	key := "display.profiles:" + appID
	raw, version, err := l.S.GetSetting(key)
	if err != nil {
		return "", err
	}
	var profiles []displayProfile
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &profiles); err != nil {
			return "", err
		}
	}
	index := len(profiles)
	for i, profile := range profiles {
		if profile.Name == vol {
			index = i
			break
		}
	}
	obs, err := l.Eng.InspectVolume(ctx, vol)
	if errors.Is(err, engine.ErrNotFound) && index == len(profiles) {
		profiles = append(profiles, displayProfile{VolumeMount: engine.VolumeMount{Name: vol}, Claim: labels[engine.LabelCreated]})
		body, encodeErr := json.Marshal(profiles)
		if encodeErr != nil {
			return "", encodeErr
		}
		if err := l.S.SetSetting(key, string(body), version); err != nil {
			return "", err
		}
		version++
		if err := l.Eng.EnsureVolume(ctx, vol, labels); err != nil {
			return "", err
		}
		obs, err = l.Eng.InspectVolume(ctx, vol)
	}
	if err != nil {
		return "", err
	}
	if obs.Labels[engine.LabelManaged] != "true" || obs.Labels[engine.LabelApp] != appID ||
		obs.Labels[engine.LabelRole] != "state" || obs.Labels[formatLabel] != format || obs.Labels[engine.LabelCreated] == "" {
		return "", errors.New("versioned browser profile ownership mismatch")
	}
	if index == len(profiles) {
		return "", errors.New("existing browser profile has no recorded generation; preserved")
	}
	if profiles[index].Identity != "" {
		if profiles[index].Identity != obs.Identity() {
			return "", errors.New("browser profile generation mismatch")
		}
		return vol, nil
	}
	if profiles[index].Claim == "" || profiles[index].Claim != obs.Labels[engine.LabelCreated] {
		return "", errors.New("browser profile creation identity mismatch")
	}
	profiles[index].Identity = obs.Identity()
	record, err := json.Marshal(profiles)
	if err != nil {
		return "", err
	}
	return vol, l.S.SetSetting(key, string(record), version)
}

func displayResponse(d *display) map[string]any {
	return map[string]any{"kind": "display", "instance": d.ID, "ticket": d.ticket, "page": "/display.html"}
}

func ownsDisplay(c *engine.Container, appID string) bool {
	return c != nil && c.Labels[engine.LabelManaged] == "true" && c.Labels[engine.LabelApp] == appID && c.Labels[engine.LabelRole] == "display"
}

func (l *Lab) displayRunning(ctx context.Context, d *display) bool {
	c, err := l.Eng.ContainerState(ctx, d.Container)
	return err == nil && ownsDisplay(c, d.AppID) && c.Running && len(engine.Verify(*c, d.boundary)) == 0
}

func (l *Lab) dmu() *sync.Mutex {
	l.dispInit.Do(func() { l.disp = &displays{byID: map[string]*display{}, pending: map[string]*display{}} })
	return &l.disp.mu
}

// serveDisplay upgrades the display stream after validating the owner
// session, exact origin, app, instance and single-use ticket, and rechecking
// the app's private eligibility.
func (l *Lab) serveDisplay(w http.ResponseWriter, r *http.Request) {
	if !l.startSessionWorker() {
		fail(w, shuttingDown())
		return
	}
	defer l.shutdown.workers.Done()
	sid, ok := l.sessionID(r)
	if !ok || r.Header.Get("Origin") != l.Origin() {
		writeAPIErr(w, &apiError{Code: "origin_refused", Reason: "the display stream needs the owner session and ATL's exact origin", HTTP: 403})
		return
	}
	l.dmu().Lock()
	d := l.disp.byID[r.PathValue("inst")]
	valid := d != nil && d.Session == sid && d.ticket != "" && d.ticket == r.URL.Query().Get("ticket") && time.Now().Before(d.ticketExp)
	if valid {
		d.ticket = "" // single use
	}
	l.dmu().Unlock()
	if !valid {
		writeAPIErr(w, &apiError{Code: "display_refused", Reason: "unknown display instance, another session's display, or a used or expired ticket", HTTP: 403})
		return
	}
	if _, err := l.Ops.PrivateEligible(r.Context(), d.AppID); err != nil {
		l.CloseDisplays(d.AppID)
		fail(w, err)
		return
	}
	if !l.displayRunning(r.Context(), d) {
		_ = l.closeDisplays(r.Context(), func(other *display) bool { return other == d })
		writeAPIErr(w, &apiError{Code: "display_unavailable", Reason: "the isolated display stopped; open the app again", HTTP: 409})
		return
	}
	lk, err := loadBrowserLock()
	if err != nil {
		writeAPIErr(w, &apiError{Code: "display_unavailable", Reason: err.Error(), HTTP: 503})
		return
	}
	ws, err := upgradeWS(w, r)
	if err != nil {
		writeAPIErr(w, &apiError{Code: "malformed", Reason: err.Error(), HTTP: 400})
		return
	}
	ctx, cancel := context.WithCancel(l.ctx)
	l.dmu().Lock()
	if _, still := l.disp.byID[d.ID]; !still {
		l.dmu().Unlock()
		cancel()
		ws.Close()
		return
	}
	d.conns[ws] = cancel
	l.dmu().Unlock()
	defer func() {
		cancel()
		ws.Close()
		l.dmu().Lock()
		delete(d.conns, ws)
		l.dmu().Unlock()
	}()
	// The relay target is the browser instance the supervisor selected.
	in, out, wait, err := l.Eng.ExecStream(ctx, d.Container, lk.BridgeArgv)
	if err != nil {
		return
	}
	var streams sync.WaitGroup
	streams.Add(2)
	go func() {
		defer streams.Done()
		defer cancel()
		buf := make([]byte, 64<<10)
		for {
			n, err := out.Read(buf)
			if n > 0 {
				if werr := ws.WriteBinary(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		defer streams.Done()
		<-ctx.Done()
		ws.abort()
		_ = in.Close()
		_ = out.Close()
	}()
	for {
		msg, err := ws.ReadMessage()
		if err != nil {
			break
		}
		if _, err := in.Write(msg); err != nil {
			break
		}
	}
	cancel()
	streams.Wait()
	if wait != nil {
		_ = wait()
	}
	_ = io.EOF
}

// CloseDisplays closes every display stream of an app and stops its browser.
func (l *Lab) CloseDisplays(appID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), engine.StopObservationWindow+5*time.Second)
	defer cancel()
	if err := l.closeDisplays(ctx, func(d *display) bool { return d.AppID == appID }); err != nil {
		return err
	}
	l.dmu().Lock()
	pending := l.disp.pending[appID]
	l.dmu().Unlock()
	if pending != nil {
		return l.cleanupDisplay(ctx, pending, false)
	}
	return nil
}

// closeSessionDisplays closes displays bound to an owner session.
func (l *Lab) closeSessionDisplays(sessionID string) {
	l.closeWhere(func(d *display) bool { return d.Session == sessionID })
}

func (l *Lab) closeWhere(match func(*display) bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = l.closeDisplays(ctx, match)
}

func (l *Lab) closeDisplays(ctx context.Context, match func(*display) bool) error {
	l.dmu().Lock()
	var gone []*display
	for id, d := range l.disp.byID {
		if match(d) {
			gone = append(gone, d)
			l.disp.pending[d.AppID] = d
			delete(l.disp.byID, id)
		}
	}
	l.dmu().Unlock()
	var cleanupErr error
	for _, d := range gone {
		l.dmu().Lock()
		for ws, cancel := range d.conns {
			cancel()
			ws.abort()
		}
		l.dmu().Unlock()
		action := "app.display_closed"
		if err := l.cleanupDisplay(ctx, d, true); err != nil {
			action = "app.display_cleanup_unknown"
			cleanupErr = errors.Join(cleanupErr, err)
		}
		l.S.Audit("supervisor", action, d.AppID, map[string]any{"instance": d.ID})
	}
	return cleanupErr
}

func (l *Lab) discardDisplay(d *display, reason string) string {
	l.dmu().Lock()
	l.disp.pending[d.AppID] = d
	l.dmu().Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), engine.StopObservationWindow+5*time.Second)
	defer cancel()
	if err := l.cleanupDisplay(ctx, d, true); err != nil {
		return reason + "; the previous display stop is unresolved and its profile was preserved"
	}
	return reason
}

func (l *Lab) cleanupDisplay(ctx context.Context, d *display, signal bool) error {
	d.cleanupMu.Lock()
	defer d.cleanupMu.Unlock()
	writer, rev, err := l.readDisplayWriter(d.AppID)
	if err != nil {
		return err
	}
	if writer.Claim != "" {
		selected, err := l.Eng.ID(ctx)
		if err != nil || selected != writer.EngineID || writer.Claim != d.claim || writer.Container != d.Container {
			return errors.New("recorded display writer identity differs")
		}
	}
	c, err := l.Eng.ContainerState(ctx, d.Container)
	if !errors.Is(err, engine.ErrNotFound) {
		if err != nil {
			return err
		}
		if d.claim != "" && writer.Claim == "" {
			return errors.New("recorded display writer evidence is missing")
		}
		if !ownsDisplay(c, d.AppID) || c.ID != d.Container || c.ImageID != d.boundary.ImageID {
			return errors.New("display ownership could not be verified")
		}
		if writer.Claim != "" && (!writer.matches(c, d.AppID) || !l.verifyDisplayProfile(ctx, writer)) {
			return errors.New("recorded display boundary or profile differs")
		}
		if signal && !writer.Stopping {
			if err := ctx.Err(); err != nil {
				return err
			}
			if writer.Claim != "" {
				writer.Stopping = true
				if err := l.saveDisplayWriter(d.AppID, rev, writer); err != nil {
					return err
				}
				rev++
			}
			if _, err := l.Eng.StopAndObserve(ctx, d.Container); err != nil {
				return err
			}
		}
		if err := l.Eng.RemoveStopped(ctx, d.Container); err != nil {
			return err
		}
	}
	if writer.Claim != "" {
		if err := l.S.SetSetting(displayJournalPrefix+d.AppID, "", rev); err != nil {
			return err
		}
	}
	l.dmu().Lock()
	if l.disp.pending[d.AppID] == d {
		delete(l.disp.pending, d.AppID)
	}
	l.dmu().Unlock()
	return nil
}

// sweepDisplays closes displays whose owner session ended or whose app is
// no longer eligible.
func (l *Lab) sweepDisplays(ctx context.Context) {
	l.dmu().Lock()
	var ds []*display
	for _, d := range l.disp.byID {
		ds = append(ds, d)
	}
	l.dmu().Unlock()
	for _, d := range ds {
		if ctx.Err() != nil {
			return
		}
		if !l.sessionValid(d.Session) {
			l.closeSessionDisplays(d.Session)
			continue
		}
		if !l.displayRunning(ctx, d) {
			if ctx.Err() != nil {
				return
			}
			_ = l.closeDisplays(ctx, func(other *display) bool { return other == d })
			continue
		}
		if _, err := l.Ops.PrivateEligible(ctx, d.AppID); err != nil {
			l.CloseDisplays(d.AppID)
		}
	}
}

// DisplayInstances lists open displays (diagnostics and tests).
func (l *Lab) DisplayInstances() []map[string]any {
	l.dmu().Lock()
	defer l.dmu().Unlock()
	out := []map[string]any{}
	for _, d := range l.disp.byID {
		out = append(out, map[string]any{"instance": d.ID, "app_id": d.AppID, "streams": len(d.conns)})
	}
	return out
}
