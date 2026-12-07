package atl

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/research"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
)

// Controlled Web Research wiring (amendment §5). Each private app that the
// owner enables gets an app-scoped MCP endpoint served by a helper gateway on
// the app's internal network only. The gateway's requests reach the broker
// over the engine's attached stdio, so the app has no network path to the
// supervisor, the host or the internet. Caller identity is the capability
// plus the observed runtime address.

// GatewayAlias and GatewayPort locate the app-scoped MCP endpoint.
const (
	GatewayAlias = "atl-research"
	GatewayPort  = 8765
)

type gateway struct {
	cancel context.CancelFunc
	name   string
}

type gateways struct {
	mu   sync.Mutex
	byID map[string]*gateway
}

func (l *Lab) gw() *gateways {
	l.gwInit.Do(func() { l.gws = &gateways{byID: map[string]*gateway{}} })
	return l.gws
}

type gwRequest struct {
	ID      int64             `json:"id"`
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
	Remote  string            `json:"remote"`
}

type gwResponse struct {
	ID int64 `json:"id"`
	research.HTTPResponse
}

// EnableResearch provisions the app's MCP endpoint and issues its capability
// bound to the enabling owner session.
func (l *Lab) EnableResearch(ctx context.Context, appID, sessionID string) (map[string]any, error) {
	rt, err := l.Ops.PrivateEligible(ctx, appID)
	if err != nil {
		return nil, err
	}
	l.stopGateway(appID)
	c := l.Research.Issue(appID, sessionID)
	name := sandbox.ContainerName(appID, "research")
	_ = l.Eng.Remove(ctx, name)
	spec := &engine.Spec{Name: name, Image: l.SB.HelperImage, Argv: []string{"mcp-gateway", "--listen", fmt.Sprintf(":%d", GatewayPort)},
		Network: sandbox.AppNetwork(appID), Aliases: []string{GatewayAlias}, MemoryBytes: 64 << 20, PidsLimit: 64, TmpfsBytes: 1 << 20,
		Labels: map[string]string{engine.LabelManaged: "true", engine.LabelApp: appID, engine.LabelRole: "research"}}
	gctx, cancel := context.WithCancel(l.ctx)
	in, out, wait, err := l.Eng.RunStream(gctx, spec)
	if err != nil {
		cancel()
		l.Research.RevokeApp(appID)
		return nil, &apiError{Code: "research_unavailable", Reason: "the research endpoint could not start: " + err.Error(), HTTP: 502}
	}
	g := &gateway{cancel: cancel, name: name}
	l.gw().mu.Lock()
	l.gw().byID[appID] = g
	l.gw().mu.Unlock()
	go l.serveGateway(gctx, appID, rt.ContainerID, in, out, wait)
	l.S.Audit("owner", "research.enable", appID, nil)
	return map[string]any{"endpoint": fmt.Sprintf("http://%s:%d/mcp", GatewayAlias, GatewayPort), "capability": c.Token, "transport": "MCP Streamable HTTP",
		"authorization": "Bearer <capability>", "note": "Configure the app's MCP client with this endpoint and capability. Every call waits for your approval in ATL."}, nil
}

// serveGateway relays framed requests to the broker and answers on stdin.
func (l *Lab) serveGateway(ctx context.Context, appID, runtimeID string, in io.WriteCloser, out io.ReadCloser, wait func() error) {
	var wmu sync.Mutex
	defer func() {
		_ = in.Close()
		_ = out.Close()
		if wait != nil {
			_ = wait()
		}
	}()
	go func() { <-ctx.Done(); _ = in.Close(); _ = out.Close() }()
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 64<<10), 2<<20)
	for sc.Scan() {
		var req gwRequest
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		go func(req gwRequest) {
			resp := l.gatewayCall(ctx, appID, runtimeID, req)
			b, _ := json.Marshal(gwResponse{ID: req.ID, HTTPResponse: resp})
			wmu.Lock()
			_, _ = in.Write(append(b, '\n'))
			wmu.Unlock()
		}(req)
	}
}

// gatewayCall derives the caller from the observed runtime and capability.
func (l *Lab) gatewayCall(ctx context.Context, appID, runtimeID string, req gwRequest) research.HTTPResponse {
	host, _, _ := net.SplitHostPort(req.Remote)
	ip, err := l.Eng.ContainerIP(ctx, runtimeID, sandbox.AppNetwork(appID))
	if err != nil || host == "" || host != ip {
		return research.HTTPResponse{Status: 403, Headers: map[string]string{"Content-Type": "text/plain"}, Body: "caller is not the app's verified runtime"}
	}
	if _, err := l.Ops.PrivateEligible(ctx, appID); err != nil {
		return research.HTTPResponse{Status: 403, Headers: map[string]string{"Content-Type": "text/plain"}, Body: "the app is not currently eligible"}
	}
	return l.Research.ServeMCP(ctx, appID, research.HTTPRequest{Method: req.Method, Headers: req.Headers, Body: req.Body})
}

func (l *Lab) stopGateway(appID string) {
	l.gw().mu.Lock()
	g := l.gw().byID[appID]
	delete(l.gw().byID, appID)
	l.gw().mu.Unlock()
	if g != nil {
		g.cancel()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		_ = l.Eng.Remove(ctx, g.name)
		cancel()
	}
}

// revokeResearch ends an app's research access (capability, pending
// requests and endpoint).
func (l *Lab) revokeResearch(appID string) {
	if l.Research != nil {
		l.Research.RevokeApp(appID)
	}
	l.stopGateway(appID)
}

// ImportResult writes a completed result into a private folder that only
// the selected private app can read (explicit local import).
func (l *Lab) ImportResult(sessionID, reqID, folderID string) (map[string]any, error) {
	rq, err := l.Research.Get(reqID, sessionID)
	if err != nil {
		return nil, &apiError{Code: "not_found", Reason: err.Error(), HTTP: 404}
	}
	if rq.State != research.Done || rq.Result == nil {
		return nil, &apiError{Code: "state_conflict", Reason: "only a completed result can be imported", HTTP: 409}
	}
	if !l.privateApp(rq.AppID) {
		return nil, &apiError{Code: "policy_denied", Reason: "the selected app is not a verified private app", HTTP: 403}
	}
	res, err := l.Reg.Get(folderID)
	if err != nil || res.Kind != "folder" || res.Sensitivity != "private" {
		return nil, &apiError{Code: "policy_denied", Reason: "import only into a private folder", HTTP: 403}
	}
	gs, _ := l.Reg.Grants("", "", "committed", "provisional")
	holder := false
	for _, g := range gs {
		if g.ResourceID != folderID {
			continue
		}
		if g.Subject != rq.AppID {
			return nil, &apiError{Code: "policy_denied", Reason: "the folder is shared with another app; import targets only the selected app", HTTP: 403}
		}
		holder = true
	}
	if !holder {
		return nil, &apiError{Code: "policy_denied", Reason: "the selected app has no grant to this folder", HTTP: 403}
	}
	text := "Source: " + rq.Result.Source + "\n\n" + rq.Result.Text
	if len(rq.Result.Headings) > 0 {
		text = "Source: " + rq.Result.Source + "\n\n" + strings.Join(rq.Result.Headings, "\n")
	}
	name := "research-" + strings.TrimPrefix(rq.ID, "rr_") + ".txt"
	p := filepath.Join(res.Location, name)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, &apiError{Code: "conflict", Reason: "already imported", HTTP: 409}
		}
		return nil, err
	}
	_, werr := f.WriteString(text)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(p)
		return nil, fmt.Errorf("import failed: %v %v", werr, cerr)
	}
	l.S.Audit("owner", "research.import", rq.ID, map[string]any{"app": rq.AppID, "folder": folderID})
	return map[string]any{"file": name, "folder": res.Label}, nil
}

func (l *Lab) researchRoutes(h func(string, func(http.ResponseWriter, *http.Request) (any, error))) {
	const p = "/api/v1"
	sess := func(r *http.Request) string { id, _ := l.sessionID(r); return id }
	h("GET "+p+"/research", func(w http.ResponseWriter, r *http.Request) (any, error) {
		st := map[string]any{"search_enabled": l.Research.Search != nil, "search_reason": l.Research.SearchReason, "notice": research.Notice,
			"enabled_apps": l.Research.Enabled()}
		return map[string]any{"status": st, "requests": l.Research.List(sess(r))}, nil
	})
	h("POST "+p+"/research/requests", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b struct {
			AppID string   `json:"app_id"`
			Tool  string   `json:"tool"`
			Value string   `json:"value"`
			Batch []string `json:"batch"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		if !l.privateApp(b.AppID) {
			return nil, &apiError{Code: "policy_denied", Reason: "select a private app to receive the research", HTTP: 403}
		}
		vals := append([]string{}, b.Batch...)
		if b.Value != "" {
			vals = append(vals, b.Value)
		}
		var out []research.Request
		for _, v := range vals {
			rq, err := l.Research.Submit(b.AppID, sess(r), "panel", b.Tool, v)
			if err != nil {
				return nil, &apiError{Code: "refused", Reason: err.Error(), HTTP: 422}
			}
			out = append(out, rq.View())
		}
		return out, nil
	})
	h("POST "+p+"/research/approve", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b struct {
			Items []research.Approval `json:"items"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		sid := sess(r)
		return l.track(r, actSpec{Kind: "research", Label: "Send approved Web Research requests", Stage: "retrieving approved requests", Page: "workspace"},
			func(ctx context.Context) (any, error) {
				// Settled count is read from the broker's own request states.
				total := len(b.Items)
				l.trackUnits(ctx, func() (*int, *int) {
					n := 0
					for _, it := range b.Items {
						if q, err := l.Research.Get(it.ID, sid); err == nil && q.State != research.Pending && q.State != research.Dispatched {
							n++
						}
					}
					return &n, &total
				}, "requests")
				out, err := l.Research.Approve(ctx, sid, b.Items)
				if err != nil {
					return nil, &apiError{Code: "refused", Reason: err.Error(), HTTP: 409}
				}
				return out, nil
			})
	})
	h("POST "+p+"/research/requests/{id}/reject", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if err := l.Research.Reject(r.PathValue("id"), sess(r)); err != nil {
			return nil, &apiError{Code: "refused", Reason: err.Error(), HTTP: 409}
		}
		return map[string]any{"rejected": r.PathValue("id")}, nil
	})
	h("POST "+p+"/research/requests/{id}/edit", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b struct {
			Value string `json:"value"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		rq, err := l.Research.Edit(r.PathValue("id"), sess(r), b.Value)
		if err != nil {
			return nil, &apiError{Code: "refused", Reason: err.Error(), HTTP: 422}
		}
		return rq, nil
	})
	h("POST "+p+"/research/requests/{id}/import", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b struct {
			FolderID string `json:"folder_id"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		return l.ImportResult(sess(r), r.PathValue("id"), b.FolderID)
	})
	h("POST "+p+"/apps/{id}/research/enable", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return l.EnableResearch(r.Context(), r.PathValue("id"), sess(r))
	})
	h("POST "+p+"/apps/{id}/research/disable", func(w http.ResponseWriter, r *http.Request) (any, error) {
		l.revokeResearch(r.PathValue("id"))
		return map[string]any{"disabled": true}, nil
	})
}
