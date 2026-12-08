package ops

import (
	"context"
	"errors"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/fetch"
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
	observed := map[string]bool{official: true, guide: true, "https://missing.example.com": true}
	calls := map[string]int{}
	reader := func(_ context.Context, u string) (*fetch.Result, error) {
		calls[u]++
		if u != official && u != guide {
			return nil, errors.New("source unavailable")
		}
		return &fetch.Result{CanonicalURL: u, Text: found + " It does not support an OpenAI API key."}, nil
	}
	result, err := groundDiscovery(context.Background(), DiscoveryResult{}, candidates, observed, reader)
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
	if _, err := groundDiscovery(ctx, DiscoveryResult{}, candidates, observed, reader); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled discovery continued: %v", err)
	}
}
