package atl

import (
	"context"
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
	ProfileTarget string            `json:"profile_target"`
	ReadyArgv     []string          `json:"ready_argv"`
	BridgeArgv    []string          `json:"bridge_argv"`
	MemoryBytes   int64             `json:"memory_bytes"`
}

func loadBrowserLock() (*BrowserLock, error) {
	var lk BrowserLock
	dec := json.NewDecoder(strings.NewReader(string(browserLockJSON)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&lk); err != nil {
		return nil, err
	}
	if lk.Schema != "atl.browser-lock/1" || lk.Image.Repository == "" || len(lk.BridgeArgv) == 0 || lk.ProfileTarget == "" {
		return nil, errors.New("invalid browser lock")
	}
	return &lk, nil
}

// display is one open isolated browser instance.
type display struct {
	ID        string
	AppID     string
	Session   string
	Container string
	ticket    string
	ticketExp time.Time
	conns     map[*wsConn]context.CancelFunc
}

type displays struct {
	mu   sync.Mutex
	byID map[string]*display
}

// DisplayPlan discloses the browser image before any download.
type DisplayPlan struct {
	Reference     string `json:"reference"`
	Digest        string `json:"digest"`
	DownloadBytes *int64 `json:"download_bytes"`
	Source        string `json:"source"`
	Permissions   string `json:"permissions"`
	LockQualified bool   `json:"lock_qualified"`
	LockNote      string `json:"lock_note"`
}

// DisplayStatus reports whether the display browser is installed.
func (l *Lab) DisplayStatus(ctx context.Context) map[string]any {
	img, _, _ := l.S.GetSetting("display.image")
	out := map[string]any{"image": img, "installed": false}
	if lk, err := loadBrowserLock(); err == nil {
		out["lock_qualified"], out["source"], out["permissions"] = lk.Qualified, lk.Source, lk.Permissions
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
	// Docker Hub accepts docker.io in image names, while its Distribution API
	// is served at registry-1.docker.io. The parser uses that host for short names.
	ref, err := registry.Parse(strings.TrimPrefix(lk.Image.Repository, "docker.io/") + ":" + lk.Image.Tag)
	if err != nil {
		return nil, err
	}
	p := &DisplayPlan{Reference: lk.Image.Repository, Source: lk.Source, Permissions: lk.Permissions, LockQualified: lk.Qualified, LockNote: lk.Note}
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
	return &engine.Spec{Name: sandbox.ContainerName(appID, "display"), Image: img, Env: env, Network: sandbox.AppNetwork(appID),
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
	if _, _, err := l.Eng.ImageInfo(ctx, img); err != nil {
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
	l.dmu().Lock()
	for _, d := range l.disp.byID {
		if d.AppID == appID && d.Session == sessionID {
			d.ticket, d.ticketExp = randomHex(24), time.Now().Add(2*time.Minute)
			out := map[string]any{"kind": "display", "instance": d.ID, "ticket": d.ticket, "page": "/display.html"}
			l.dmu().Unlock()
			return out, nil
		}
	}
	l.dmu().Unlock()
	name := sandbox.ContainerName(appID, "display")
	_ = l.Eng.Remove(ctx, name)
	vol := "atl_" + appID + "_browser"
	lbl := map[string]string{engine.LabelManaged: "true", engine.LabelApp: appID, engine.LabelRole: "state", engine.LabelCreated: store.NewID("vol")}
	if err := l.Eng.EnsureVolume(ctx, vol, lbl); err != nil {
		return nil, err
	}
	obs, err := l.Eng.InspectVolume(ctx, vol)
	if err != nil || obs.Labels[engine.LabelApp] != appID {
		return nil, &apiError{Code: "display_unavailable", Reason: "the browser profile volume is not this app's", HTTP: 409}
	}
	_ = l.S.SetSetting("display.volume:"+appID, vol+"|"+obs.Identity(), -1)
	spec := lk.containerSpec(appID, img, vol, origin)
	id, err := l.Eng.Create(ctx, spec, l.Paths.Run+"/display-"+appID+".env")
	if err != nil {
		return nil, &apiError{Code: "display_unavailable", Reason: "the display browser could not be created: " + err.Error(), HTTP: 502}
	}
	if err := l.Eng.Start(ctx, id); err != nil {
		_ = l.Eng.Remove(context.Background(), id)
		return nil, &apiError{Code: "display_unavailable", Reason: "the display browser could not start: " + err.Error(), HTTP: 502}
	}
	// Launch verification: isolation observed, then the VNC backend ready.
	c, err := l.Eng.ContainerState(ctx, id)
	if err != nil || len(c.Networks) != 1 || c.Networks[0] != sandbox.AppNetwork(appID) || len(c.Ports) != 0 || c.Privileged || len(c.CapAdd) > 0 {
		_ = l.Eng.Remove(context.Background(), id)
		return nil, &apiError{Code: "display_unavailable", Reason: "the display browser's isolation could not be verified", HTTP: 502}
	}
	ready := false
	var probeOutput []byte
	var probeCode int
	var probeErr error
	for i := 0; i < 30 && !ready; i++ {
		probeOutput, probeCode, probeErr = l.Eng.Exec(ctx, id, lk.ReadyArgv, nil)
		ready = probeErr == nil && probeCode == 0
		if !ready {
			time.Sleep(time.Second)
		}
	}
	if !ready {
		if onReadinessFailure != nil {
			onReadinessFailure(id, probeOutput, probeCode, probeErr)
		}
		_ = l.Eng.Remove(context.Background(), id)
		return nil, &apiError{Code: "display_unavailable", Reason: "the display browser's VNC backend did not become ready (launch verification failed)", HTTP: 502}
	}
	d := &display{ID: randomHex(12), AppID: appID, Session: sessionID, Container: id, ticket: randomHex(24), ticketExp: time.Now().Add(2 * time.Minute),
		conns: map[*wsConn]context.CancelFunc{}}
	l.dmu().Lock()
	l.disp.byID[d.ID] = d
	l.dmu().Unlock()
	l.S.Audit("owner", "app.display_open", appID, map[string]any{"instance": d.ID})
	return map[string]any{"kind": "display", "instance": d.ID, "ticket": d.ticket, "page": "/display.html"}, nil
}

func (l *Lab) dmu() *sync.Mutex {
	l.dispInit.Do(func() { l.disp = &displays{byID: map[string]*display{}} })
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
func (l *Lab) CloseDisplays(appID string) {
	l.closeWhere(func(d *display) bool { return d.AppID == appID })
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
		if err := l.Eng.Remove(ctx, d.Container); err != nil {
			if _, inspectErr := l.Eng.ContainerState(ctx, d.Container); !errors.Is(inspectErr, engine.ErrNotFound) {
				action = "app.display_cleanup_unknown"
				cleanupErr = err
			}
		}
		l.S.Audit("supervisor", action, d.AppID, map[string]any{"instance": d.ID})
	}
	return cleanupErr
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
		if !l.sessionValid(d.Session) {
			l.closeSessionDisplays(d.Session)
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
