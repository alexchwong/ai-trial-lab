package research

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// MCP Streamable HTTP server for the three read-only tools (amendment §5).
// Each POST carries one JSON-RPC message; responses are application/json.
// A tool call creates a pending request and waits up to ApprovalWait for the
// owner; it is cancelled, never resumed, if rejected, expired or
// disconnected before dispatch.

// ApprovalWait is the longest a tool call waits for the owner.
var ApprovalWait = 120 * time.Second

// ProtocolVersion is the MCP protocol revision served.
const ProtocolVersion = "2025-03-26"

// HTTPRequest is one framed request from an app's gateway.
type HTTPRequest struct {
	Method  string
	Headers map[string]string
	Body    string
}

// HTTPResponse is the reply relayed to the gateway.
type HTTPResponse struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

type rpc struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

var toolDefs = []map[string]any{
	{"name": ToolSearch, "description": "Search the public web through ATL. The owner reviews and approves the exact query before anything is sent. Never include confidential details.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string", "maxLength": MaxQuery}}, "required": []string{"query"}, "additionalProperties": false}},
	{"name": ToolFetch, "description": "Retrieve one public HTTPS page as plain text after the owner approves the exact URL.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"url": map[string]any{"type": "string"}}, "required": []string{"url"}, "additionalProperties": false}},
	{"name": ToolHeadings, "description": "Retrieve the headings of one public HTTPS page after the owner approves the exact URL.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"url": map[string]any{"type": "string"}}, "required": []string{"url"}, "additionalProperties": false}},
}

func jsonResp(status int, v any) HTTPResponse {
	b, _ := json.Marshal(v)
	return HTTPResponse{Status: status, Headers: map[string]string{"Content-Type": "application/json"}, Body: string(b)}
}

func rpcErr(id json.RawMessage, code int, msg string) HTTPResponse {
	return jsonResp(200, map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}})
}

// ServeMCP handles one request from the gateway of appID. Caller identity
// comes from the presented capability (and, in the caller, the observed
// runtime address); an app capability can submit but never approve.
func (b *Broker) ServeMCP(ctx context.Context, appID string, req HTTPRequest) HTTPResponse {
	if req.Method != "POST" {
		return HTTPResponse{Status: 405, Headers: map[string]string{"Allow": "POST"}, Body: "only POST is supported"}
	}
	tok := strings.TrimPrefix(req.Headers["Authorization"], "Bearer ")
	c, err := b.Resolve(tok, appID)
	if err != nil {
		return jsonResp(401, map[string]any{"error": err.Error()})
	}
	var m rpc
	if err := json.Unmarshal([]byte(req.Body), &m); err != nil || m.JSONRPC != "2.0" || m.Method == "" {
		return rpcErr(nil, -32700, "parse error: send one JSON-RPC 2.0 message")
	}
	switch m.Method {
	case "initialize":
		r := jsonResp(200, map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{
			"protocolVersion": ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":   map[string]any{"name": "atl-web-research", "version": "0.1.0"},
			"instructions": Notice}})
		r.Headers["Mcp-Session-Id"] = newID("mcps")
		return r
	case "notifications/initialized", "notifications/cancelled":
		return HTTPResponse{Status: 202, Headers: map[string]string{}}
	case "ping":
		return jsonResp(200, map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{}})
	case "tools/list":
		return jsonResp(200, map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{"tools": toolDefs}})
	case "tools/call":
		var p struct {
			Name      string            `json:"name"`
			Arguments map[string]string `json:"arguments"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil {
			return rpcErr(m.ID, -32602, "invalid params")
		}
		arg := p.Arguments["url"]
		if p.Name == ToolSearch {
			arg = p.Arguments["query"]
		}
		r, err := b.Submit(appID, c.Session, "mcp", p.Name, arg)
		if err != nil {
			return toolResult(m.ID, "Refused locally: "+err.Error(), true)
		}
		done := b.Wait(ctx, r.ID, ApprovalWait)
		switch done.State {
		case Done:
			if done.Result != nil && len(done.Result.Headings) > 0 {
				return toolResult(m.ID, "Source: "+done.Result.Source+"\n"+strings.Join(done.Result.Headings, "\n"), false)
			}
			text := ""
			if done.Result != nil {
				text = "Source: " + done.Result.Source + "\n\n" + done.Result.Text
				if done.Result.Truncated {
					text += "\n[truncated]"
				}
			}
			return toolResult(m.ID, text, false)
		case Failed:
			return toolResult(m.ID, "Retrieval error: "+done.Result.Error, true)
		case Rejected:
			return toolResult(m.ID, "The owner rejected this request. Nothing was sent.", true)
		case Expired:
			return toolResult(m.ID, fmt.Sprintf("No owner approval within %d seconds; the request was cancelled and nothing was sent. A retry is a new request.", int(ApprovalWait.Seconds())), true)
		default:
			return toolResult(m.ID, "The request was cancelled before dispatch; nothing was sent.", true)
		}
	}
	return rpcErr(m.ID, -32601, "method not found")
}

func toolResult(id json.RawMessage, text string, isErr bool) HTTPResponse {
	return jsonResp(200, map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}}, "isError": isErr}})
}
