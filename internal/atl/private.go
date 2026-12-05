package atl

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"regexp"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/ops"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// PrivateChat is a typed local call to an allowlisted app operation: an
// OpenAI-compatible chat completion on a named service port. It is offered
// only when the app's verification demonstrated that operation on that port.
type PrivateChat struct {
	PortName  string `json:"port_name"`
	Model     string `json:"model"`
	Prompt    string `json:"prompt"`
	MaxTokens int    `json:"max_tokens"`
}

// PrivateResult is rendered as text by ATL's view; it carries no markup.
type PrivateResult struct {
	Text      string         `json:"text"`
	Usage     map[string]any `json:"usage,omitempty"`
	Timings   map[string]any `json:"timings,omitempty"`
	Model     string         `json:"model,omitempty"`
	ElapsedMS int64          `json:"elapsed_ms"`
}

var (
	markupRe = regexp.MustCompile(`(?is)<\s*(script|style|iframe|frame|object|embed|img|link|meta|svg|form|base)[^>]*>(.*?<\s*/\s*(script|style|iframe|frame|object|embed|svg|form)\s*>)?`)
	tagRe    = regexp.MustCompile(`(?s)<[^>]{0,1000}>`)
)

// StripMarkup removes executable markup and tags from a private result, so
// the view can render only text (scripts, frames, redirects and remote
// assets are never loaded).
func StripMarkup(s string) string {
	s = markupRe.ReplaceAllString(s, "")
	s = tagRe.ReplaceAllString(s, "")
	return html.UnescapeString(s)
}

// PrivateChat calls the app's endpoint from inside its own network through
// a one-shot helper; nothing is published on the host for private work.
func (l *Lab) PrivateChat(ctx context.Context, appID string, b PrivateChat) (*PrivateResult, error) {
	if strings.TrimSpace(b.Prompt) == "" || len(b.Prompt) > 32000 {
		return nil, &apiError{Code: "malformed", Reason: "prompt must be 1–32000 characters", HTTP: 400}
	}
	// Observe private eligibility before anything is sent.
	rt, err := l.Ops.PrivateEligible(ctx, appID)
	if err != nil {
		return nil, err
	}
	caps, err := l.Ops.PrivateCapabilities(appID)
	if err != nil {
		return nil, err
	}
	var capability *ops.Capability
	for i := range caps {
		if caps[i].Operation == "openai_chat" && caps[i].PortName == b.PortName {
			capability = &caps[i]
		}
	}
	if capability == nil {
		return nil, &apiError{Code: "capability_unverified", Reason: "no verified chat operation on port " + b.PortName + "; this app's private actions are limited to what its verification demonstrated", HTTP: 422}
	}
	if b.Model == "" {
		b.Model = capability.Model
	}
	port := 0
	for _, p := range rt.Ports {
		if p.Name == b.PortName {
			port = p.ContainerPort
		}
	}
	if port == 0 {
		return nil, &apiError{Code: "not_found", Reason: "the app has no port named " + b.PortName, HTTP: 404}
	}
	if b.MaxTokens <= 0 || b.MaxTokens > 4096 {
		b.MaxTokens = 256
	}
	req, _ := json.Marshal(map[string]any{"model": b.Model, "max_tokens": b.MaxTokens, "stream": false,
		"messages": []map[string]string{{"role": "user", "content": b.Prompt}}})
	start := time.Now()
	res, err := l.SB.HTTPCall(ctx, appID, "POST", fmt.Sprintf("http://%s:%d%s", rt.ServiceID, port, capability.Path), "application/json", string(req), 300*time.Second)
	if err != nil {
		return nil, &apiError{Code: "call_failed", Reason: err.Error(), Retryable: true, HTTP: 502}
	}
	if res.Status != 200 {
		return nil, &apiError{Code: "call_failed", Reason: fmt.Sprintf("the app returned HTTP %d", res.Status), Retryable: true, HTTP: 502}
	}
	var body struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage   map[string]any `json:"usage"`
		Timings map[string]any `json:"timings"`
	}
	if err := json.Unmarshal([]byte(res.Body), &body); err != nil || len(body.Choices) == 0 {
		return nil, &apiError{Code: "call_failed", Reason: "the app's reply was not an OpenAI-compatible completion", HTTP: 502}
	}
	out := &PrivateResult{Text: StripMarkup(body.Choices[0].Message.Content), Usage: body.Usage, Timings: body.Timings, Model: body.Model,
		ElapsedMS: time.Since(start).Milliseconds()}
	// Evidence is kept per app and runtime, never as a global "last run".
	ev, _ := json.Marshal(map[string]any{"app": appID, "runtime": rt.ContainerID, "operation": "openai_chat", "at": store.Now(), "model": body.Model,
		"usage": body.Usage, "timings": body.Timings, "chars": len(out.Text)})
	_ = l.S.SetSetting("private_use:"+appID+":"+rt.ContainerID, string(ev), -1)
	return out, nil
}
