package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// mcpGateway is the app-scoped Web Research MCP endpoint (amendment §5). It
// runs on the app's internal network only and has no other network. Each
// HTTP request is framed as one JSON line on stdout; the supervisor, which
// holds this container's attached stdio through the engine, answers with one
// JSON line on stdin. There is no network path from the app to the
// supervisor, the host or the internet through this helper, and it holds no
// approval capability: it only relays requests to the broker.

// GatewayRequest is one framed HTTP request.
type GatewayRequest struct {
	ID      int64             `json:"id"`
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
	Remote  string            `json:"remote"`
}

// GatewayResponse is the supervisor's answer.
type GatewayResponse struct {
	ID      int64             `json:"id"`
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

// Gateway frames requests over a writer and matches responses by ID.
type Gateway struct {
	mu      sync.Mutex
	out     io.Writer
	next    int64
	pending map[int64]chan GatewayResponse
	Timeout time.Duration
}

// forwardedHeaders is the fixed set relayed to the broker.
var forwardedHeaders = []string{"Authorization", "Mcp-Session-Id", "Accept", "Content-Type", "Mcp-Protocol-Version"}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/mcp" {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20+1))
	if err != nil || len(body) > 1<<20 {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	req := GatewayRequest{Method: r.Method, Path: r.URL.Path, Headers: map[string]string{}, Body: string(body), Remote: r.RemoteAddr}
	for _, h := range forwardedHeaders {
		if v := r.Header.Get(h); v != "" {
			req.Headers[h] = v
		}
	}
	ch := make(chan GatewayResponse, 1)
	g.mu.Lock()
	g.next++
	req.ID = g.next
	g.pending[req.ID] = ch
	b, _ := json.Marshal(req)
	_, werr := g.out.Write(append(b, '\n'))
	g.mu.Unlock()
	defer func() { g.mu.Lock(); delete(g.pending, req.ID); g.mu.Unlock() }()
	if werr != nil {
		http.Error(w, "broker unavailable", http.StatusBadGateway)
		return
	}
	select {
	case resp := <-ch:
		for k, v := range resp.Headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(resp.Status)
		_, _ = io.WriteString(w, resp.Body)
	case <-time.After(g.Timeout):
		http.Error(w, "broker timeout", http.StatusGatewayTimeout)
	case <-r.Context().Done():
	}
}

// Deliver routes one response line.
func (g *Gateway) Deliver(line []byte) {
	var resp GatewayResponse
	if json.Unmarshal(line, &resp) != nil {
		return
	}
	g.mu.Lock()
	ch := g.pending[resp.ID]
	g.mu.Unlock()
	if ch != nil {
		ch <- resp
	}
}

func mcpGateway(args []string) error {
	fs := flag.NewFlagSet("mcp-gateway", flag.ExitOnError)
	listen := fs.String("listen", ":8765", "")
	_ = fs.Parse(args)
	g := &Gateway{out: os.Stdout, pending: map[int64]chan GatewayResponse{}, Timeout: 135 * time.Second}
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		sc.Buffer(make([]byte, 64<<10), 4<<20)
		for sc.Scan() {
			if line := strings.TrimSpace(sc.Text()); line != "" {
				g.Deliver([]byte(line))
			}
		}
		os.Exit(0) // the supervisor closed the link: stop serving
	}()
	srv := &http.Server{Addr: *listen, Handler: g, ReadHeaderTimeout: 10 * time.Second}
	err := srv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
