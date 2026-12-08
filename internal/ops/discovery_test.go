package ops

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/fetch"
	"github.com/alexchwong/ai-trial-lab/internal/routes"
)

func TestDecodeDiscoveryReplyRefusesInvalidContracts(t *testing.T) {
	for _, raw := range []string{
		`{"schema":"atl.discovery/1","schema":"atl.discovery/1","candidates":[]}`,
		`{"schema":"atl.discovery/1","candidates":[],"install":true}`,
		`{"schema":"atl.discovery/1","candidates":[]}{}`,
		`{"schema":"atl.discovery/1","candidates":[{"name":"Private","official_url":"https://127.0.0.1","reason":"candidate"}]}`,
	} {
		if _, err := decodeDiscoveryReply([]byte(raw)); err == nil {
			t.Fatalf("accepted invalid discovery document %q", raw)
		}
	}
}

func TestGroundDiscoveryAcceptsOnlyObservedProjectSources(t *testing.T) {
	const official = "https://github.com/example/tool"
	const guide = official + "/blob/main/readme.md"
	const unknown = "https://unobserved.example.com"
	const logo = official + "/raw/main/icon.png"
	const found = "Tool supports Ollama and can run local models."
	sample := discoveryCandidate{Name: "Tool", URL: guide, Reason: "Can inspect documents.", Logo: logo,
		Sources: []string{official, unknown}, Access: []discoveryAccess{
			{Kinds: []string{"local_model"}, Source: official, Quote: found},
			{Kinds: []string{"claude_subscription"}, Source: official, Quote: "Claude Max subscription is available."},
			{Kinds: []string{"openai_api"}, Source: official, Quote: "It does not support an OpenAI API key."},
		}}
	candidates := []discoveryCandidate{sample,
		{Name: "Tool duplicate", URL: official, Reason: "Duplicate"},
		{Name: "Fake", URL: unknown, Reason: "Not observed"},
		{Name: "Missing", URL: "https://missing.example.com", Reason: "Unavailable"}}
	observed := map[string]bool{official: true, guide: true, logo: true, "https://missing.example.com": true}
	calls := map[string]int{}
	reader := func(_ context.Context, u string) (*fetch.Result, error) {
		calls[u]++
		if u != official && u != guide {
			return nil, errors.New("source unavailable")
		}
		return &fetch.Result{CanonicalURL: u, Status: 200, Text: found + " It does not support an OpenAI API key."}, nil
	}
	result, err := groundDiscovery(context.Background(), DiscoveryResult{}, candidates, observed, nil, reader)
	if err != nil || !result.Partial || len(result.Candidates) != 1 {
		t.Fatalf("unexpected candidates: %+v, %v", result, err)
	}
	item := result.Candidates[0]
	if !item.LinkVerified || item.LogoCandidate != logo || len(item.AccessOptions) != 1 ||
		item.AccessOptions[0].Kinds[0] != "local_model" || calls[unknown] != 0 || calls[logo] != 0 {
		t.Fatalf("unexpected evidence, access or fetches: %+v, %+v", item, calls)
	}
	ctx, stop := context.WithCancel(context.Background())
	stop()
	if _, err := groundDiscovery(ctx, DiscoveryResult{}, candidates, observed, nil, reader); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled discovery continued: %v", err)
	}
}

func TestThirdPartyMentionDoesNotBecomeOfficialProject(t *testing.T) {
	const article = "https://news.example.com/articles/tool"
	result, err := groundDiscovery(context.Background(), DiscoveryResult{}, []discoveryCandidate{
		{Name: "Tool", URL: article, Reason: "The article mentions the product."},
	}, map[string]bool{article: true}, nil, func(_ context.Context, _ string) (*fetch.Result, error) {
		return &fetch.Result{CanonicalURL: article, Status: 200, Text: "Tool is mentioned in this unrelated article."}, nil
	})
	if err != nil || len(result.Candidates) != 1 || result.Candidates[0].LinkVerified || result.Candidates[0].OfficialURL != "" {
		t.Fatalf("third-party mention treated as an official project: %+v, %v", result, err)
	}
	for _, ambiguous := range []discoveryAccess{
		{Kinds: []string{"openai_api", "openrouter_api"}, Quote: "OpenAI API key or OpenRouter API key"},
		{Kinds: []string{"no_ai_billing"}, Quote: "No API key is required to log in."},
	} {
		if supportedAccess(ambiguous, ambiguous.Quote) {
			t.Fatalf("ambiguous pricing claim treated as documented: %+v", ambiguous)
		}
	}
}

func TestDiscoveryAdmissionDoesNotRunTurnsOrCreateOperations(t *testing.T) {
	h := newHarness(t)
	valid := DiscoveryRequest{Query: "Find a tool for public documents", RouteID: h.route.ID, Approved: true}
	cancelled, stop := context.WithCancel(context.Background())
	stop()

	paid, err := h.m.Routes.Create(routes.OpenRouter, "OpenRouter sample", "example/model", "")
	if err != nil {
		t.Fatal(err)
	}
	remaining := int64(100_000)
	if _, err := h.m.Routes.Record(paid.ID, "test", "pass", "", routes.Verified); err != nil {
		t.Fatal(err)
	}
	if _, err := h.m.Routes.Approve(paid.ID, "installer", true); err != nil {
		t.Fatal(err)
	}
	if _, err := h.m.Routes.SetCap(paid.ID, &routes.Cap{Verified: true, RemainingMicros: &remaining,
		CheckedAt: time.Now().UTC().Format(time.RFC3339Nano), Currency: "USD"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.m.Routes.Enable(paid.ID, true); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name string
		ctx  context.Context
		req  DiscoveryRequest
		code string
	}{
		{"missing explicit approval", context.Background(), DiscoveryRequest{Query: valid.Query, RouteID: valid.RouteID}, "discovery_input"},
		{"missing route", context.Background(), DiscoveryRequest{Query: valid.Query, RouteID: "unknown", Approved: true}, "discovery_route"},
		{"search off", context.Background(), valid, "discovery_search"},
		{"paid allowance too small", context.Background(), DiscoveryRequest{Query: valid.Query, RouteID: paid.ID, Approved: true, Spend: 1}, "spend_unenforceable"},
		{"cancelled", cancelled, valid, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := h.m.Discover(c.ctx, c.req)
			if c.code == "" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("got %v, want cancellation", err)
				}
				return
			}
			var operationError *Error
			if !errors.As(err, &operationError) || operationError.Code != c.code {
				t.Fatalf("got %v, want %s", err, c.code)
			}
		})
	}
	rows, err := h.m.S.DB.Query("SELECT id FROM operation")
	if err != nil || len(rows) != 0 || h.turns != 0 {
		t.Fatalf("rejected discovery had effects: %d operations, %d turns, %v", len(rows), h.turns, err)
	}
}

func TestDiscoveryCorrectionRetainsOriginalEvidence(t *testing.T) {
	const original = "Public request for a local app. Observed source: https://github.com/example/tool"
	var messages []string
	reply, err := resolveDiscoveryReply(original, func(message string) (string, error) {
		messages = append(messages, message)
		if len(messages) == 1 {
			return "broken response", nil
		}
		return `{"schema":"atl.discovery/1","candidates":[]}`, nil
	})
	if err != nil || reply.Schema != "atl.discovery/1" || len(messages) != 2 ||
		messages[0] != original || !strings.HasPrefix(messages[1], original+"\n") {
		t.Fatalf("correction lost its original context: %+v, %v", messages, err)
	}
}
