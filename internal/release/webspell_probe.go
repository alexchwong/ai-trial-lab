package release

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const WindowsSharedWebPath = "/api/v1/windows/shared-web"

type SharedWebEndpoints struct {
	Digest  string `json:"digest"`
	Name    string `json:"name"`
	MCP     string `json:"mcp_url"`
	SearXNG string `json:"searxng_url"`
}

func (e SharedWebEndpoints) Verify(ctx context.Context) error {
	for _, portURL := range []struct{ raw, path string }{{e.MCP, "/mcp"}, {e.SearXNG, ""}} {
		u, err := url.Parse(portURL.raw)
		if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Path != portURL.path || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return errors.New("shared service endpoint is outside IPv4 loopback")
		}
		port, err := strconv.Atoi(u.Port())
		if err != nil || port < 1 || port > 65535 {
			return errors.New("shared service endpoint has an invalid port")
		}
	}
	if err := VerifyMCP(ctx, e.MCP, e.Name); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "GET", e.SearXNG+"/config", nil)
	if err != nil {
		return err
	}
	client := &http.Client{Transport: &http.Transport{}, Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var config struct {
		Name    string `json:"instance_name"`
		Engines []struct {
			Name    string
			Enabled bool
		}
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&config) != nil || config.Name != e.Name {
		return errors.New("shared SearXNG returned a different instance")
	}
	active := 0
	for _, engine := range config.Engines {
		if engine.Enabled {
			active++
			if engine.Name != "bing" {
				return errors.New("shared SearXNG has an unexpected active engine")
			}
		}
	}
	if active != 1 {
		return errors.New("shared SearXNG did not prove its Bing profile")
	}
	return nil
}

func VerifyMCP(ctx context.Context, endpoint, name string) error {
	client := &http.Client{Transport: &http.Transport{}, Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, method := range []string{"initialize", "tools/list"} {
		body := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method}
		if method == "initialize" {
			body["params"] = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "ATL", "version": "0.1.0"}}
		}
		raw, _ := json.Marshal(body)
		req, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(raw))
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("MCP-Protocol-Version", "2025-06-18")
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		result, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 {
			return errors.New("shared MCP endpoint did not answer")
		}
		if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
			for _, line := range strings.Split(string(result), "\n") {
				if line, ok := strings.CutPrefix(line, "data:"); ok {
					result = []byte(strings.TrimSpace(line))
					break
				}
			}
		}
		var reply struct {
			Result struct {
				ServerInfo struct{ Name string }
				Tools      []struct{ Name string }
			}
		}
		if json.Unmarshal(result, &reply) != nil {
			return errors.New("shared MCP endpoint returned malformed data")
		}
		if method == "initialize" {
			if reply.Result.ServerInfo.Name != name {
				return errors.New("shared MCP endpoint returned a different instance")
			}
		} else {
			tools := map[string]bool{}
			for _, tool := range reply.Result.Tools {
				tools[tool.Name] = true
			}
			for _, want := range []string{"web_search_results", "web_evidence_passages", "web_page_text"} {
				if !tools[want] {
					return errors.New("shared MCP endpoint is missing " + want)
				}
			}
		}
	}
	return nil
}
