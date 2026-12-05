// Command ailab-helper is a small static binary packaged as the local image
// "ailab/helper". It provides the private UI relay, the fixed private
// extraction workflow, HTTP checks, volume snapshots, the agent adapter CLI
// and a test double model server. It is built with CGO_ENABLED=0.
package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: ailab-helper relay|extract|http-check|write-file|tar-create|tar-restore|agent|fake-llm ...")
		os.Exit(2)
	}
	var err error
	args := os.Args[2:]
	switch os.Args[1] {
	case "relay":
		err = relay(args)
	case "extract":
		err = extract(args)
	case "http-check":
		err = httpCheck(args)
	case "write-file":
		if len(args) != 2 {
			err = errors.New("write-file PATH CONTENT")
		} else {
			err = os.WriteFile(args[0], []byte(args[1]+"\n"), 0o644)
		}
	case "tar-create":
		err = tarCreate(args)
	case "tar-restore":
		err = tarRestore(args)
	case "agent":
		err = agent(args)
	case "fake-llm":
		err = fakeLLM(args)
	case "dial":
		err = dial(args)
	case "resolve":
		err = resolve(args)
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(s string) error { *m = append(*m, s); return nil }

// ---------------- relay ----------------

const cookieName = "ailab_private"

func relay(args []string) error {
	fs := flag.NewFlagSet("relay", flag.ExitOnError)
	listen := fs.String("listen", ":8080", "")
	upstream := fs.String("upstream", "", "host:port on the private network")
	tokenFile := fs.String("token-file", "", "")
	origin := fs.String("origin", "", "this zone's own origin, e.g. http://private.localhost:47900")
	authOrigin := fs.String("auth-origin", "", "management origin allowed to hand over sign-in")
	var allow multi
	fs.Var(&allow, "allow", "allowed path prefix (repeatable)")
	_ = fs.Parse(args)
	tok, err := os.ReadFile(*tokenFile)
	if err != nil {
		return err
	}
	h, err := NewRelay(strings.TrimSpace(string(tok)), *upstream, *origin, *authOrigin, allow)
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: *listen, Handler: h, ReadHeaderTimeout: 10 * time.Second}
	return srv.ListenAndServe()
}

// Relay is the private zone's only browser entry point.
type Relay struct {
	token      string
	session    string
	origin     *url.URL
	authOrigin string
	allow      []string
	proxy      *httputil.ReverseProxy
}

// NewRelay builds the relay handler.
func NewRelay(token, upstream, origin, authOrigin string, allow []string) (*Relay, error) {
	if len(token) < 32 || upstream == "" || origin == "" {
		return nil, errors.New("relay needs a token, an upstream and its own origin")
	}
	ou, err := url.Parse(origin)
	if err != nil || ou.Host == "" {
		return nil, errors.New("invalid origin")
	}
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte("ailab-private-session"))
	r := &Relay{token: token, session: hex.EncodeToString(mac.Sum(nil)), origin: ou, authOrigin: authOrigin, allow: allow}
	if len(r.allow) == 0 {
		r.allow = []string{"/"}
	}
	target := &url.URL{Scheme: "http", Host: upstream}
	tr := &http.Transport{
		Proxy: nil, // never use an HTTP proxy
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			// Always dial the configured upstream, whatever the request says.
			var d net.Dialer
			return d.DialContext(ctx, "tcp", upstream)
		},
		ResponseHeaderTimeout: 10 * time.Minute,
	}
	r.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host
			stripCookie(pr.Out)
			pr.Out.Header.Del("Authorization")
		},
		Transport: tr,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			http.Error(w, "The private app is not responding. It may be stopped; nothing was sent anywhere else.", http.StatusBadGateway)
		},
	}
	return r, nil
}

func (rl *Relay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if !strings.EqualFold(r.Host, rl.origin.Host) {
		http.Error(w, "wrong host", http.StatusMisdirectedRequest)
		return
	}
	if r.URL.Path == "/ailab-auth" {
		rl.auth(w, r)
		return
	}
	origin := r.Header.Get("Origin")
	upgrade := strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
	if upgrade && origin == "" {
		http.Error(w, "websocket without origin", http.StatusForbidden)
		return
	}
	if origin != "" && origin != rl.origin.Scheme+"://"+rl.origin.Host {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	// Fetch metadata: only top-level GET navigations may arrive from other sites.
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		if !(r.Method == http.MethodGet && r.Header.Get("Sec-Fetch-Mode") == "navigate") {
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return
		}
	}
	if !rl.authed(r) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, "<!doctype html><title>Private</title><p>Open this private app from the AI Trial Lab management page (Apps → Open).</p>")
		return
	}
	allowed := false
	for _, a := range rl.allow {
		if strings.HasPrefix(r.URL.Path, a) {
			allowed = true
		}
	}
	if !allowed {
		http.Error(w, "path not allowed", http.StatusForbidden)
		return
	}
	rl.proxy.ServeHTTP(w, r)
}

func (rl *Relay) authed(r *http.Request) bool {
	if c, err := r.Cookie(cookieName); err == nil && subtle.ConstantTimeCompare([]byte(c.Value), []byte(rl.session)) == 1 {
		return true
	}
	if b := r.Header.Get("Authorization"); strings.HasPrefix(b, "Bearer ") {
		return subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(b, "Bearer ")), []byte(rl.token)) == 1
	}
	return false
}

// auth accepts a sign-in hand-over POSTed by the management page.
func (rl *Relay) auth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if rl.authOrigin == "" || r.Header.Get("Origin") != rl.authOrigin {
		http.Error(w, "sign-in hand-over must come from the lab management page", http.StatusForbidden)
		return
	}
	_ = r.ParseForm()
	if subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(rl.token)) != 1 {
		http.Error(w, "invalid token", http.StatusForbidden)
		return
	}
	// Host-only (no Domain), SameSite=Lax: sent on top-level navigation but
	// not on cross-site fetch, XHR or WebSocket.
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: rl.session, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode})
	next := r.PostForm.Get("next")
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") {
		next = "/"
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func stripCookie(r *http.Request) {
	cs := r.Cookies()
	r.Header.Del("Cookie")
	for _, c := range cs {
		if c.Name != cookieName {
			r.AddCookie(c)
		}
	}
}

// ---------------- extract ----------------

func extract(args []string) error {
	fs := flag.NewFlagSet("extract", flag.ExitOnError)
	llm := fs.String("llm", "", "llama.cpp server base URL on the private network")
	in := fs.String("in", "", "")
	out := fs.String("out", "", "")
	question := fs.String("question", "", "")
	maxBytes := fs.Int64("max-bytes", 200_000, "")
	_ = fs.Parse(args)
	doc, err := os.ReadFile(*in)
	if err != nil {
		return err
	}
	if int64(len(doc)) > *maxBytes {
		return fmt.Errorf("document is %d bytes; the fixed workflow accepts up to %d", len(doc), *maxBytes)
	}
	sum := sha256.Sum256(doc)
	prompt := "You extract facts from a document. Answer the question using only the document. " +
		"Then give the exact sentence from the document that supports the answer, prefixed with 'Source:'.\n\n" +
		"Question: " + *question + "\n\nDocument:\n" + string(doc) + "\n\nAnswer:"
	body, _ := json.Marshal(map[string]any{"prompt": prompt, "n_predict": 256, "temperature": 0, "cache_prompt": false})
	start := time.Now()
	hc := &http.Client{Timeout: 30 * time.Minute, Transport: &http.Transport{Proxy: nil}}
	resp, err := hc.Post(strings.TrimRight(*llm, "/")+"/completion", "application/json", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("local model unavailable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("local model returned %s: %s", resp.Status, b)
	}
	var r struct {
		Content string `json:"content"`
		Timings struct {
			PredictedPerSecond float64 `json:"predicted_per_second"`
			PromptPerSecond    float64 `json:"prompt_per_second"`
			PromptN            int     `json:"prompt_n"`
			PredictedN         int     `json:"predicted_n"`
		} `json:"timings"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return err
	}
	elapsed := time.Since(start)
	report := fmt.Sprintf("Question: %s\nSource file: %s (sha256 %s)\nRoute: local private model (no cloud)\nElapsed: %s\n\n%s\n",
		*question, filepath.Base(*in), hex.EncodeToString(sum[:]), elapsed.Round(time.Millisecond), strings.TrimSpace(r.Content))
	if err := os.WriteFile(*out, []byte(report), 0o644); err != nil {
		return err
	}
	verified := false
	if m := regexp.MustCompile(`(?m)Source:\s*(.+)$`).FindStringSubmatch(r.Content); m != nil {
		verified = strings.Contains(string(doc), strings.Trim(strings.TrimSpace(m[1]), `"'`))
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"output": filepath.Base(*out), "elapsed_ms": elapsed.Milliseconds(),
		"tokens_per_second": r.Timings.PredictedPerSecond, "prompt_tokens_per_second": r.Timings.PromptPerSecond,
		"prompt_tokens": r.Timings.PromptN, "source_quote_found_in_document": verified})
}

// ---------------- http-check / dial / resolve ----------------

func httpCheck(args []string) error {
	fs := flag.NewFlagSet("http-check", flag.ExitOnError)
	u := fs.String("url", "", "")
	method := fs.String("method", "GET", "")
	body := fs.String("body", "", "")
	status := fs.Int("expect-status", 200, "")
	expect := fs.String("expect-body", "", "")
	_ = fs.Parse(args)
	var rd io.Reader
	if *body != "" {
		rd = strings.NewReader(*body)
	}
	req, err := http.NewRequest(*method, *u, rd)
	if err != nil {
		return err
	}
	if *body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := &http.Client{Timeout: 10 * time.Minute, Transport: &http.Transport{Proxy: nil}}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != *status {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if *expect != "" && !strings.Contains(string(b), *expect) {
		return fmt.Errorf("response did not contain %q", *expect)
	}
	fmt.Printf("HTTP %d ok\n", resp.StatusCode)
	return nil
}

func dial(args []string) error {
	if len(args) != 1 {
		return errors.New("dial HOST:PORT")
	}
	c, err := net.DialTimeout("tcp", args[0], 5*time.Second)
	if err != nil {
		return err
	}
	c.Close()
	fmt.Println("connected")
	return nil
}

func resolve(args []string) error {
	if len(args) != 1 {
		return errors.New("resolve NAME")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupHost(ctx, args[0])
	if err != nil {
		return err
	}
	fmt.Println(strings.Join(addrs, " "))
	return nil
}

// ---------------- tar snapshots ----------------

func tarCreate(args []string) error {
	if len(args) != 2 {
		return errors.New("tar-create SRC_DIR DEST.tar")
	}
	src := args[0]
	f, err := os.Create(args[1])
	if err != nil {
		return err
	}
	defer f.Close()
	tw := tar.NewWriter(f)
	err = filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if rel == "." {
			return nil
		}
		link := ""
		if info.Mode()&os.ModeSymlink != 0 {
			link, _ = os.Readlink(p)
		}
		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			fh, err := os.Open(p)
			if err != nil {
				return err
			}
			_, err = io.Copy(tw, fh)
			fh.Close()
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

func tarRestore(args []string) error {
	if len(args) != 2 {
		return errors.New("tar-restore SRC.tar DEST_DIR")
	}
	dst := filepath.Clean(args[1])
	ents, _ := os.ReadDir(dst)
	for _, e := range ents {
		if err := os.RemoveAll(filepath.Join(dst, e.Name())); err != nil {
			return err
		}
	}
	f, err := os.Open(args[0])
	if err != nil {
		return err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		target := filepath.Join(dst, filepath.FromSlash(h.Name))
		if !strings.HasPrefix(target, dst+string(filepath.Separator)) {
			return fmt.Errorf("unsafe path in snapshot: %s", h.Name)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, os.FileMode(h.Mode)&0o7777); err != nil {
				return err
			}
			_ = os.Lchown(target, h.Uid, h.Gid)
			_ = os.Chmod(target, os.FileMode(h.Mode)&0o7777)
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(h.Mode)&0o777)
			if err != nil {
				return err
			}
			_, err = io.Copy(out, tr)
			out.Close()
			if err != nil {
				return err
			}
			_ = os.Lchown(target, h.Uid, h.Gid) // original owners (needs CAP_CHOWN)
			_ = os.Chmod(target, os.FileMode(h.Mode)&0o7777)
		case tar.TypeSymlink:
			if filepath.IsAbs(h.Linkname) || strings.Contains(h.Linkname, "..") {
				continue // do not recreate links that point outside the volume
			}
			_ = os.Symlink(h.Linkname, target)
			_ = os.Lchown(target, h.Uid, h.Gid)
		}
	}
}

// ---------------- agent adapter CLI ----------------

// agent lets the master agent call the scoped adapter socket. It can read
// inventory, request assessments and plans and read job status. It cannot
// approve plans, read secrets or change permissions.
func agent(args []string) error {
	sock := envOr("AILAB_ADAPTER_SOCKET", "/run/ailab/adapter.sock")
	tokFile := envOr("AILAB_ADAPTER_TOKEN_FILE", "/run/ailab/adapter-token")
	tok, err := os.ReadFile(tokFile)
	if err != nil {
		return fmt.Errorf("adapter token: %w", err)
	}
	hc := &http.Client{Timeout: 5 * time.Minute, Transport: &http.Transport{
		Proxy:       nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { var d net.Dialer; return d.DialContext(ctx, "unix", sock) },
	}}
	if len(args) == 0 {
		return errors.New("agent inventory|apps|recipes|assess URL|plan RECIPE [--route R] [--profile P]|status OPERATION")
	}
	var method, path string
	var body any
	switch args[0] {
	case "inventory":
		method, path = "GET", "/adapter/v1/inventory"
	case "apps":
		method, path = "GET", "/adapter/v1/apps"
	case "recipes":
		method, path = "GET", "/adapter/v1/recipes"
	case "assess":
		if len(args) < 2 {
			return errors.New("assess URL")
		}
		method, path, body = "POST", "/adapter/v1/assess", map[string]string{"url": args[1]}
	case "plan":
		fs := flag.NewFlagSet("plan", flag.ExitOnError)
		route := fs.String("route", "chatgpt_plan", "")
		profile := fs.String("profile", "cloud", "")
		if len(args) < 2 {
			return errors.New("plan RECIPE")
		}
		_ = fs.Parse(args[2:])
		method, path, body = "POST", "/adapter/v1/plans", map[string]string{"recipe_id": args[1], "route": *route, "profile": *profile}
	case "status":
		if len(args) < 2 {
			return errors.New("status OPERATION")
		}
		method, path = "GET", "/adapter/v1/operations/"+url.PathEscape(args[1])
	default:
		return fmt.Errorf("unknown agent command %q", args[0])
	}
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, "http://adapter"+path, rd)
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(os.Stdout, resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("adapter returned %s", resp.Status)
	}
	return err
}

// ---------------- fake-llm (test double) ----------------

// fakeLLM answers /completion by echoing a marker sentence found in the
// prompt. It exists so offline/private tests can run where a real model
// image is unavailable. It is never used by recipes.
func fakeLLM(args []string) error {
	fs := flag.NewFlagSet("fake-llm", flag.ExitOnError)
	listen := fs.String("listen", ":8080", "")
	_ = fs.Parse(args)
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"status":"ok"}`) })
	mux.HandleFunc("/completion", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Prompt string `json:"prompt"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		line := "not found"
		for _, l := range strings.Split(req.Prompt, "\n") {
			if strings.Contains(l, "UNIQUE-") {
				line = strings.TrimSpace(l)
				break
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"content": "The marker is present.\nSource: " + line,
			"timings": map[string]any{"predicted_per_second": 0, "prompt_per_second": 0, "prompt_n": len(req.Prompt) / 4, "predicted_n": 12}})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "<!doctype html><title>test model</title><p>private test double</p>")
	})
	return http.ListenAndServe(*listen, mux)
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
