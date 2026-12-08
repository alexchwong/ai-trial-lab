//go:build integration && searchpreflight

package integration

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
)

// TestSearchEngineCandidates measures one locked candidate at a time. Run on a
// disposable native Docker runner. It is a prerequisite to choosing a profile,
// separate from the packaged OpenClaw web_search acceptance checks.
func TestSearchEngineCandidates(t *testing.T) {
	requireDisposableEngine(t)
	e := engine.Engine{R: engine.CLI{}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	p := e.Probe(ctx)
	cancel()
	if !p.Reachable || !p.Local || !p.PrivateCapable || runtime.GOOS != "linux" ||
		p.OS != "linux" || p.Arch != runtime.GOARCH {
		t.Fatalf("search preflight needs a disposable local native Linux Docker engine: %v", p.Problems)
	}
	ctx, e, sb := setup(t)
	cmd := exec.CommandContext(ctx, "python3", "../scripts/check-search-artifacts.py")
	data, err := cmd.Output()
	if err != nil {
		t.Fatalf("verify public artifact pins: %v", err)
	}
	var receipt struct {
		SearXNG struct {
			Repository string
			Platforms  map[string]struct {
				Digest string
			}
		}
	}
	if err := json.Unmarshal(data, &receipt); err != nil {
		t.Fatal(err)
	}
	digest := receipt.SearXNG.Platforms["linux/"+p.Arch].Digest
	if digest == "" || receipt.SearXNG.Repository != "docker.io/searxng/searxng" {
		t.Fatal("required SearXNG platform pin missing from the checked receipt")
	}
	ref := receipt.SearXNG.Repository + "@" + digest
	if err := e.Pull(ctx, ref); err != nil {
		t.Fatalf("pull approved test candidate: %v", err)
	}
	id, _, err := e.ImageInfo(ctx, ref)
	if err != nil || id == "" {
		t.Fatalf("observe candidate image: %v", err)
	}
	candidates := []struct {
		name         string
		destinations []string
	}{
		{"bing", []string{"www.bing.com:443"}},
		{"duckduckgo", []string{"duckduckgo.com:443", "html.duckduckgo.com:443"}},
	}
	passing := 0
	for _, c := range candidates {
		t.Run(c.name, func(t *testing.T) {
			count, reason, err := searchCandidate(t, ctx, sb, ref, id, c.name, c.destinations)
			if err != nil {
				t.Fatal(err)
			}
			if count > 0 {
				passing++
			}
			report, err := json.Marshal(map[string]any{
				"platform": "linux/" + p.Arch, "image": ref, "engine": c.name,
				"usable_results": count, "upstream_status": reason,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Log(string(report))
		})
	}
	if passing == 0 {
		t.Fatal("no candidate returned usable results on this native runner")
	}
}

func searchCandidate(t *testing.T, ctx context.Context, sb *sandbox.Sandbox, ref, imageID, candidate string, destinations []string) (int, string, error) {
	t.Helper()
	e := sb.E
	subject := "itsearch" + strconv.FormatInt(time.Now().UnixNano(), 36)
	t.Cleanup(func() { cleanupApp(e, subject) })
	if err := sb.EnsureAppNetwork(ctx, subject); err != nil {
		return 0, "", err
	}
	var allow []sandbox.Allow
	for _, dest := range destinations {
		allow = append(allow, sandbox.Allow{Dest: dest})
	}
	if err := sb.EnsureEgress(ctx, subject, "search-preflight", allow); err != nil {
		return 0, "", err
	}
	dir := filepath.Join(t.TempDir(), "config")
	if err := os.Mkdir(dir, 0o755); err != nil {
		return 0, "", err
	}
	cfg := fmt.Sprintf(`use_default_settings:
  engines:
    keep_only: [%q]
engines:
  - name: %q
    disabled: false
general:
  enable_metrics: false
server:
  secret_key: %q
  limiter: false
  image_proxy: false
search:
  autocomplete: ""
  favicon_resolver: ""
  formats: [json]
outgoing:
  request_timeout: 8.0
  max_request_timeout: 12.0
  proxies:
    all://: ["http://%s:%d"]
`, candidate, candidate, rand.Text(), sandbox.EgressAlias, sandbox.EgressPort)
	if err := os.WriteFile(filepath.Join(dir, "settings.yml"), []byte(cfg), 0o444); err != nil {
		return 0, "", err
	}
	spec := &engine.Spec{
		Name: sandbox.ContainerName(subject, "search"), Image: ref, Network: sandbox.AppNetwork(subject),
		Aliases: []string{"searxng"}, Binds: []engine.Bind{{Source: dir, Target: "/etc/searxng", ReadOnly: true}},
		MemoryBytes: 512 << 20, CPUMillis: 1000, TmpfsBytes: 16 << 20, PidsLimit: 64,
		Labels: lbl(subject, "search"),
	}
	args, err := engine.CreateArgs(spec, "")
	if err != nil {
		return 0, "", err
	}
	// These test-only options suppress the image's root entrypoint branch
	// and anonymous cache volume. The packaged runtime still needs a reviewed
	// typed representation for both and observed native-Docker evidence.
	opts := []string{"--user", "977:977",
		"--tmpfs", "/var/cache/searxng:rw,nosuid,nodev,noexec,uid=977,gid=977,mode=0700,size=33554432"}
	args = append(append([]string{args[0]}, opts...), args[1:]...)
	out, _, err := e.R.Run(ctx, nil, args...)
	if err != nil {
		return 0, "", err
	}
	id := strings.TrimSpace(string(out))
	observed, err := e.Inspect(ctx, id)
	if err != nil || len(observed) != 1 || observed[0].ID != id {
		return 0, "", fmt.Errorf("could not observe test container identity: %v", err)
	}
	mismatches := engine.Verify(observed[0], engine.Expect{
		ImageID: imageID, Binds: spec.Binds, Networks: []string{spec.Network},
	})
	if len(mismatches) > 0 {
		return 0, "", fmt.Errorf("search candidate has an unexpected boundary: %v", mismatches)
	}
	if err := e.Start(ctx, id); err != nil {
		return 0, "", err
	}
	const base = "http://searxng:8080"
	for readyUntil := time.Now().Add(30 * time.Second); ; time.Sleep(500 * time.Millisecond) {
		res, err := sb.HTTPCall(ctx, subject, "GET", base+"/healthz", "", "", 2*time.Second)
		if err == nil && res.Status == 200 {
			break
		}
		if ctx.Err() != nil || time.Now().After(readyUntil) {
			return 0, "", fmt.Errorf("search candidate did not become healthy")
		}
	}
	res, err := sb.HTTPCall(ctx, subject, "GET", base+"/config", "", "", 4*time.Second)
	var config struct {
		Engines []struct {
			Name    string
			Enabled bool
		}
		Autocomplete string
	}
	if err != nil || res.Status != 200 || res.Truncated || json.Unmarshal([]byte(res.Body), &config) != nil ||
		len(config.Engines) != 1 || config.Engines[0].Name != candidate || !config.Engines[0].Enabled || config.Autocomplete != "" {
		return 0, "", fmt.Errorf("search candidate effective config differs from the single-engine profile")
	}
	params := url.Values{"q": {"SearXNG official documentation"}, "format": {"json"}, "categories": {"general"}}
	res, err = sb.HTTPCall(ctx, subject, "GET", base+"/search?"+params.Encode(), "", "", 15*time.Second)
	if err != nil {
		return 0, "request_error", nil
	}
	if res.Status != 200 {
		return 0, fmt.Sprintf("http_%d", res.Status), nil
	}
	var page struct {
		Results []struct {
			URL     string
			Title   string
			Content string
			Engine  string
		}
		Unresponsive [][]string `json:"unresponsive_engines"`
	}
	if res.Truncated || json.Unmarshal([]byte(res.Body), &page) != nil || page.Results == nil {
		return 0, "malformed_or_truncated", nil
	}
	count := 0
	for _, result := range page.Results {
		link, err := url.Parse(result.URL)
		if result.Engine == candidate && err == nil && link.Scheme == "https" && link.Hostname() != "" &&
			link.User == nil && strings.TrimSpace(result.Title) != "" && strings.TrimSpace(result.Content) != "" {
			count++
		}
	}
	if count > 0 {
		return count, "usable", nil
	}
	for _, entry := range page.Unresponsive {
		if len(entry) > 0 && entry[0] == candidate {
			return 0, "engine_unresponsive", nil
		}
	}
	return 0, "no_usable_results", nil
}
