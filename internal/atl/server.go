// Package atl is the ATL supervisor: one local Go service per OS user that
// owns the database, credential store, engine access, named folders,
// approval screen, job journal and runtime observations (spec v1.3 §2.1).
//
// server.go is reused from the 1.x supervisor: loopback-only binding,
// one-use bootstrap links, a host-only SameSite=Strict session cookie,
// per-session CSRF tokens, and Host, Origin and fetch-metadata checks.
package atl

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/catalogue"
	"github.com/alexchwong/ai-trial-lab/internal/ownership"
	"github.com/alexchwong/ai-trial-lab/internal/release"
	"github.com/alexchwong/ai-trial-lab/web"
)

const sessionCookie = release.ManagementSessionCookie

type session struct {
	discovered      []catalogue.Entry
	discoveryExpiry time.Time
	discoveryCancel context.CancelFunc
	csrf            string
	created         time.Time
	probe           bool
}

func (s session) expired() bool {
	if s.probe {
		return time.Since(s.created) > 15*time.Second
	}
	return time.Since(s.created) > 7*24*time.Hour
}

type sessionStore struct {
	mu        sync.Mutex
	sessions  map[string]session
	bootstrap map[string]time.Time
}

// MintBootstrap returns a one-use token valid for two minutes.
func (l *Lab) MintBootstrap() string {
	t := randomHex(24)
	l.sessions.mu.Lock()
	defer l.sessions.mu.Unlock()
	if l.sessions.bootstrap == nil {
		l.sessions.bootstrap = map[string]time.Time{}
	}
	for k, exp := range l.sessions.bootstrap {
		if time.Now().After(exp) {
			delete(l.sessions.bootstrap, k)
		}
	}
	l.sessions.bootstrap[t] = time.Now().Add(2 * time.Minute)
	return t
}

// BootstrapURL returns the URL the launcher opens.
func (l *Lab) BootstrapURL() string {
	return l.Origin() + "/bootstrap?t=" + l.MintBootstrap()
}

func (l *Lab) redeem(t string) (string, bool) {
	l.sessions.mu.Lock()
	defer l.sessions.mu.Unlock()
	exp, ok := l.sessions.bootstrap[t]
	if !ok || time.Now().After(exp) {
		return "", false
	}
	delete(l.sessions.bootstrap, t) // one use
	if l.sessions.sessions == nil {
		l.sessions.sessions = map[string]session{}
	}
	id := randomHex(32)
	l.sessions.sessions[id] = session{csrf: randomHex(24), created: time.Now()}
	return id, true
}

// windowsLaunch binds the sign-in URL and proof to this live supervisor.
func (l *Lab) windowsLaunch() release.WindowsLaunch {
	admission := l.startupAdmission
	if l.buildIdentity.Disposition == "safety_rollout_candidate" {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		e := l.claimEngine()
		if err := ownership.RequireLocalSetupEngine(ctx, e); err != nil || admission == "engine_unavailable" {
			admission = "engine_unavailable"
		} else if _, err := ownership.VerifyEstablished(ctx, e, l.S); err != nil {
			admission = "lab_engine_conflict"
			if ownership.VerifiedRetired(l.S) {
				admission = "retired_lab"
			}
		} else if admission != "startup_incomplete" {
			admission = "established"
		}
	}
	launch := release.WindowsLaunch{
		Admission:   admission,
		StartID:     os.Getenv("AILAB_WINDOWS_START_ID"),
		Identity:    ControlIdentity(l.buildIdentity.ManifestDigest),
		BrowserURL:  l.BootstrapURL(),
		ProbeCookie: randomHex(32),
		Proof:       randomHex(24),
	}
	l.sessions.mu.Lock()
	defer l.sessions.mu.Unlock()
	if l.sessions.sessions == nil {
		l.sessions.sessions = map[string]session{}
	}
	for id, s := range l.sessions.sessions {
		if s.probe && s.expired() {
			delete(l.sessions.sessions, id)
		}
	}
	l.sessions.sessions[launch.ProbeCookie] = session{csrf: launch.Proof, created: time.Now(), probe: true}
	return launch
}

// sessionID returns the request's valid owner session ID.
func (l *Lab) sessionID(r *http.Request) (string, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return "", false
	}
	if _, ok := l.sessionFor(r); !ok {
		return "", false
	}
	return c.Value, true
}

// sessionValid reports whether an owner session still exists.
func (l *Lab) sessionValid(id string) bool {
	l.sessions.mu.Lock()
	defer l.sessions.mu.Unlock()
	s, ok := l.sessions.sessions[id]
	return ok && !s.probe && !s.expired()
}

// endSession ends an owner session and everything bound to it.
func (l *Lab) endSession(id string) {
	l.sessions.mu.Lock()
	s := l.sessions.sessions[id]
	delete(l.sessions.sessions, id)
	l.sessions.mu.Unlock()
	if s.discoveryCancel != nil {
		s.discoveryCancel()
	}
	l.closeSessionDisplays(id)
	l.acts().endSession(id)
	l.endSignIns(id)
	if l.Research != nil {
		l.Research.EndSession(id)
	}
}

func (l *Lab) sessionFor(r *http.Request) (session, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return session{}, false
	}
	l.sessions.mu.Lock()
	defer l.sessions.mu.Unlock()
	s, ok := l.sessions.sessions[c.Value]
	if ok && s.expired() {
		delete(l.sessions.sessions, c.Value)
		return session{}, false
	}
	webProof := r.URL.Path == release.WindowsSharedWebPath && (r.Method == http.MethodGet || r.Method == http.MethodPost)
	if s.probe && !webProof && (r.Method != http.MethodGet || r.URL.Path != release.ManagementSessionPath) {
		return session{}, false
	}
	return s, ok
}

// Handler returns the management HTTP handler with all protections.
func (l *Lab) Handler() http.Handler {
	mux := http.NewServeMux()
	l.routes(mux)
	mux.HandleFunc("GET /api/v1/display/{inst}/ws", l.serveDisplay)
	static, _ := fs.Sub(web.FS, "static")
	files := http.FileServer(http.FS(static))
	mux.HandleFunc("GET /bootstrap", func(w http.ResponseWriter, r *http.Request) {
		l.shutdown.mu.Lock()
		if l.shutdown.closing {
			l.shutdown.mu.Unlock()
			http.Error(w, ClosingMessage, http.StatusConflict)
			return
		}
		id, ok := l.redeem(r.URL.Query().Get("t"))
		l.shutdown.mu.Unlock()
		if !ok {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, "<!doctype html><title>AI Trial Lab</title><p>This link has expired or was already used. Double-click <b>Start AI Trial Lab</b> again.</p>")
			return
		}
		// Host-only cookie on lab.localhost; never sent to other zones' hostnames.
		http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: id, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	mux.Handle("GET /", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := l.sessionFor(r); !ok && (r.URL.Path == "/" || r.URL.Path == "/index.html") {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, "<!doctype html><title>AI Trial Lab</title><p>Open the lab by double-clicking <b>Start AI Lab</b>.</p>")
			return
		}
		files.ServeHTTP(w, r)
	}))
	return l.guard(mux)
}

// guard enforces Host, Origin, fetch metadata, sessions and CSRF.
func (l *Lab) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self' ws://"+fmt.Sprintf("%s:%d", MgmtHost, l.Port)+"; frame-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		if !l.hostOK(r.Host) {
			http.Error(w, "wrong host: open the lab at "+l.Origin(), http.StatusMisdirectedRequest)
			return
		}
		origin := r.Header.Get("Origin")
		if origin != "" && origin != l.Origin() {
			http.Error(w, "cross-origin request refused", http.StatusForbidden)
			return
		}
		if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
			// Only a top-level GET navigation (e.g. the bootstrap link) may come from elsewhere.
			if !(r.Method == http.MethodGet && r.Header.Get("Sec-Fetch-Mode") == "navigate") {
				http.Error(w, "cross-site request refused", http.StatusForbidden)
				return
			}
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			s, ok := l.sessionFor(r)
			if !ok {
				writeAPIErr(w, &apiError{Code: "unauthenticated", Reason: "not signed in: double-click Start AI Trial Lab", HTTP: 401})
				return
			}
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				if origin != l.Origin() {
					writeAPIErr(w, &apiError{Code: "origin_refused", Reason: "missing or wrong Origin", HTTP: 403})
					return
				}
				if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(s.csrf)) != 1 {
					writeAPIErr(w, &apiError{Code: "csrf_refused", Reason: "missing or wrong CSRF token", HTTP: 403})
					return
				}
				if r.Method != http.MethodPost || (r.URL.Path != "/api/v1/quit" && !l.shutdownControlPath(r.URL.Path) && !l.labControlPath(r.URL.Path)) {
					done, err := l.beginEffect()
					if err != nil {
						fail(w, err)
						return
					}
					defer done()
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (l *Lab) hostOK(h string) bool {
	if h == fmt.Sprintf("%s:%d", MgmtHost, l.Port) {
		return true
	}
	return os.Getenv("AILAB_ALLOW_IP_HOST") == "1" && h == fmt.Sprintf("127.0.0.1:%d", l.Port)
}

// Serve runs the management server, control socket and agent adapter
// until ctx ends.
func (l *Lab) Serve(ctx context.Context, ln net.Listener) error {
	ctl, err := l.listenUnix("control.sock")
	if err != nil {
		_ = ln.Close()
		return err
	}
	return l.serve(ctx, ln, ctl)
}

func (l *Lab) serve(ctx context.Context, ln, ctl net.Listener) error {
	srv := &http.Server{Handler: l.Handler(), ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 20 * time.Second, BaseContext: func(net.Listener) context.Context { return l.ctx }}
	ctlSrv := &http.Server{Handler: l.controlHandler(), ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second}
	var err error
	errc := make(chan error, 2)
	go func() { errc <- srv.Serve(ln) }()
	go func() { errc <- ctlSrv.Serve(ctl) }()
	backgroundDone := make(chan struct{})
	go func() {
		defer close(backgroundDone)
		l.backgroundLoop(l.ctx)
	}()
	select {
	case <-ctx.Done():
		l.shutdown.mu.Lock()
		l.shutdown.osShutdown = true
		l.shutdown.mu.Unlock()
	case <-l.shutdown.quit:
	case err = <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
	}
	l.stopAdmissions()
	// Shutdown delivers admitted responses and joins non-hijacked handlers.
	// Keep the control socket available during the drain so a second launch
	// can distinguish shutdown from startup.
	timer := time.AfterFunc(10*time.Second, func() {
		l.writeDiagnostic("AI Trial Lab is still closing. Waiting for active connections or workers to finish.")
	})
	defer timer.Stop()
	err = errors.Join(err, srv.Shutdown(context.Background()))
	<-backgroundDone
	l.drainWork()
	return errors.Join(err, ctlSrv.Shutdown(context.Background()))
}

func (l *Lab) listenUnix(name string) (net.Listener, error) {
	p, err := l.Paths.SocketPath(name)
	if err != nil {
		return nil, err
	}
	_ = os.Remove(p)
	old := syscall.Umask(0o077)
	ln, err := net.Listen("unix", p)
	syscall.Umask(old)
	if err != nil {
		return nil, err
	}
	return ln, os.Chmod(p, 0o600)
}

// controlHandler serves the owner-only control socket used by launchers:
// it mints a fresh bootstrap URL so a second launch opens the UI instead
// of starting duplicate services.
func (l *Lab) controlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /url", func(w http.ResponseWriter, _ *http.Request) {
		l.shutdown.mu.Lock()
		defer l.shutdown.mu.Unlock()
		if l.shutdown.closing {
			http.Error(w, ClosingMessage, http.StatusConflict)
			return
		}
		fmt.Fprintln(w, l.BootstrapURL())
	})
	mux.HandleFunc("GET /identity", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, ControlIdentity(l.buildIdentity.ManifestDigest))
	})
	mux.HandleFunc("GET /windows-launch", func(w http.ResponseWriter, _ *http.Request) {
		l.shutdown.mu.Lock()
		defer l.shutdown.mu.Unlock()
		if l.shutdown.closing {
			http.Error(w, ClosingMessage, http.StatusConflict)
			return
		}
		writeJSON(w, l.windowsLaunch())
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	return mux
}

func (l *Lab) backgroundLoop(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			done, err := l.beginEffect()
			if err == nil {
				l.background(ctx)
				done()
			}
		}
	}
}

func acquireInstanceLock(p string) (*os.File, error) {
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, ErrAlreadyRunning
	}
	return f, nil
}

// ErrAlreadyRunning means another supervisor owns this lab.
var ErrAlreadyRunning = errors.New("the lab supervisor is already running for this user")

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	// Empty lists are sent as [] rather than null so the UI can iterate them.
	if rv := reflect.ValueOf(v); v == nil || (rv.Kind() == reflect.Slice && rv.IsNil()) {
		_, _ = w.Write([]byte("[]\n"))
		return
	}
	_ = json.NewEncoder(w).Encode(v)
}

func jsonIndent(v any) ([]byte, error) { return json.MarshalIndent(v, "", "  ") }
