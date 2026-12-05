// Package assess implements "Assess URL" (spec §4/§5): it gathers evidence
// from official metadata (public Git repository, release metadata, OCI
// registry manifests and image config), caches it with retrieval date and
// version, and produces a candidate recipe for normal plan approval.
// Missing information is reported as unknown; a missing starter recipe
// never yields an incompatibility verdict. Plain-English discovery is the
// master agent's job; it calls this through the adapter.
package assess

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/compat"
	"github.com/alexchwong/ai-trial-lab/internal/host"
	"github.com/alexchwong/ai-trial-lab/internal/recipe"
	"github.com/alexchwong/ai-trial-lab/internal/registry"
)

// Evidence is one cited fact.
type Evidence struct {
	Fact      string `json:"fact"`
	SourceURL string `json:"source_url"`
	Retrieved string `json:"retrieved"`
}

// Assessment is the result returned to the UI and the agent.
type Assessment struct {
	Input       string         `json:"input"`
	Kind        string         `json:"kind"` // github, registry, website
	Name        string         `json:"name"`
	Version     string         `json:"version"`
	Evidence    []Evidence     `json:"evidence"`
	Missing     []string       `json:"missing_evidence"`
	Candidate   *recipe.Recipe `json:"candidate_recipe,omitempty"`
	Validation  []recipe.Problem `json:"candidate_problems,omitempty"`
	Compat      *compat.Result `json:"compatibility,omitempty"`
	Unsupported []string       `json:"unsupported_steps,omitempty"`
	Cached      bool           `json:"from_cache"`
	Retrieved   string         `json:"retrieved"`
}

// Assessor fetches metadata.
type Assessor struct {
	HTTP      *http.Client
	Registry  registry.Client
	CacheDir  string
	GitHubAPI string // default https://api.github.com
	Offline   bool
}

var ghRe = regexp.MustCompile(`^https://github\.com/([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+?)(?:\.git)?/?$`)
var imageRe = regexp.MustCompile(`^(?:[a-z0-9.-]+(?::[0-9]+)?/)?[a-z0-9._/-]+(?::[A-Za-z0-9._-]+)?(?:@sha256:[a-f0-9]{64})?$`)

// Assess evaluates an official URL or image reference.
func (a *Assessor) Assess(ctx context.Context, input string, caps host.Capabilities, pol compat.Policy) (Assessment, error) {
	input = strings.TrimSpace(input)
	if cached, ok := a.loadCache(input); ok && (a.Offline || time.Since(parseTime(cached.Retrieved)) < 24*time.Hour) {
		cached.Cached = true
		a.evaluate(&cached, caps, pol)
		return cached, nil
	}
	if a.Offline {
		return Assessment{Input: input, Missing: []string{"no cached metadata; connect to assess this app"}}, nil
	}
	var as Assessment
	var err error
	switch {
	case ghRe.MatchString(input):
		as, err = a.github(ctx, input, caps)
	case strings.HasPrefix(input, "https://"):
		as, err = a.website(ctx, input, caps)
	case imageRe.MatchString(input) && strings.Contains(input, "/"):
		as, err = a.image(ctx, input, caps, nil)
	default:
		return Assessment{}, errors.New("enter an official https URL, a public GitHub repository or a registry image reference")
	}
	if err != nil {
		return as, err
	}
	as.Input, as.Retrieved = input, now()
	a.saveCache(input, as)
	a.evaluate(&as, caps, pol)
	return as, nil
}

func (a *Assessor) evaluate(as *Assessment, caps host.Capabilities, pol compat.Policy) {
	if as.Candidate == nil {
		return
	}
	as.Validation = as.Candidate.Validate()
	res := compat.Evaluate(as.Candidate, caps, pol, nil)
	as.Compat = &res
}

func (a *Assessor) github(ctx context.Context, u string, caps host.Capabilities) (Assessment, error) {
	m := ghRe.FindStringSubmatch(u)
	owner, repo := m[1], m[2]
	api := a.GitHubAPI
	if api == "" {
		api = "https://api.github.com"
	}
	as := Assessment{Kind: "github", Name: repo}
	var meta struct {
		FullName    string `json:"full_name"`
		Description string `json:"description"`
		Homepage    string `json:"homepage"`
		License     *struct {
			SPDX string `json:"spdx_id"`
		} `json:"license"`
		Archived bool `json:"archived"`
	}
	src := fmt.Sprintf("%s/repos/%s/%s", api, owner, repo)
	if err := a.getJSON(ctx, src, &meta); err != nil {
		return as, fmt.Errorf("repository metadata: %w", err)
	}
	as.ev("Repository "+meta.FullName+": "+meta.Description, u)
	if meta.License != nil {
		as.ev("License: "+meta.License.SPDX, u)
	}
	if meta.Archived {
		as.ev("Repository is archived (no longer maintained)", u)
	}
	var rel struct {
		TagName string `json:"tag_name"`
		HTMLURL string `json:"html_url"`
		Assets  []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
			Size int64  `json:"size"`
		} `json:"assets"`
	}
	if err := a.getJSON(ctx, src+"/releases/latest", &rel); err == nil {
		as.Version = rel.TagName
		as.ev("Latest release "+rel.TagName, rel.HTMLURL)
		for _, as2 := range rel.Assets {
			as.ev(fmt.Sprintf("Release asset %s (%d bytes)", as2.Name, as2.Size), as2.URL)
		}
	} else {
		as.Missing = append(as.Missing, "official release metadata")
	}
	// Official container image published by the same owner on GHCR.
	img := strings.ToLower(fmt.Sprintf("ghcr.io/%s/%s:%s", owner, repo, nonEmpty(as.Version, "latest")))
	ia, err := a.image(ctx, img, caps, &as)
	if err != nil {
		as.Missing = append(as.Missing, "an official container image (none found at "+img+")")
		as.Unsupported = append(as.Unsupported, "No pinned container image: building from source needs a staged build plan (toolchain, storage, outputs) that the generic installer will not run automatically. Register an existing installation instead, or supply a revised recipe.")
		return as, nil
	}
	return ia, nil
}

func (a *Assessor) website(ctx context.Context, u string, caps host.Capabilities) (Assessment, error) {
	as := Assessment{Kind: "website"}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	resp, err := a.client().Do(req)
	if err != nil {
		return as, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	page := string(b)
	if t := regexp.MustCompile(`(?is)<title>(.*?)</title>`).FindStringSubmatch(page); t != nil {
		as.Name = strings.TrimSpace(t[1])
		as.ev("Page title: "+as.Name, u)
	}
	// Links to an official repository on the same page are followed.
	if gh := regexp.MustCompile(`https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+`).FindString(page); gh != "" {
		as.ev("Site links to repository "+gh, u)
		ga, err := a.github(ctx, gh, caps)
		if err == nil {
			ga.Evidence = append(as.Evidence, ga.Evidence...)
			return ga, nil
		}
	}
	as.Missing = append(as.Missing, "a repository or registry image linked from the official site")
	return as, nil
}

func (a *Assessor) image(ctx context.Context, ref string, caps host.Capabilities, base *Assessment) (Assessment, error) {
	as := Assessment{Kind: "registry"}
	if base != nil {
		as = *base
	}
	r, err := registry.Parse(ref)
	if err != nil {
		return as, err
	}
	res, err := a.Registry.Resolve(ctx, r, "linux", caps.Arch)
	if err != nil {
		return as, err
	}
	srcURL := "https://" + r.Registry + "/v2/" + r.Repo
	as.ev(fmt.Sprintf("Image %s resolves to %s; linux/%s layers total %d bytes compressed", r.Name(), res.IndexDigest, caps.Arch, res.CompressedBytes), srcURL)
	if len(res.Platforms) > 0 {
		sort.Strings(res.Platforms)
		as.ev("Published platforms: "+strings.Join(res.Platforms, ", "), srcURL)
	}
	var ic registry.ImageConfig
	if res.ConfigDigest != "" {
		ic, _ = a.Registry.Config(ctx, r, res.ConfigDigest)
	}
	if v := ic.Labels["org.opencontainers.image.version"]; v != "" && as.Version == "" {
		as.Version = v
	}
	if s := ic.Labels["org.opencontainers.image.source"]; s != "" {
		as.ev("Image source label: "+s, srcURL)
	}
	if as.Name == "" {
		as.Name = filepath.Base(r.Repo)
	}
	id := strings.Trim(regexp.MustCompile(`[^a-z0-9-]+`).ReplaceAllString(strings.ToLower(as.Name), "-"), "-")
	if len(id) < 2 {
		id = "app-" + id
	}
	cand := &recipe.Recipe{
		Schema: recipe.SchemaID, ID: id, Name: as.Name, Version: nonEmpty(as.Version, r.Tag),
		Publisher:   recipe.Publisher{Name: strings.Split(r.Repo, "/")[0], URL: nonEmpty(ic.Labels["org.opencontainers.image.source"], srcURL)},
		Sources:     []recipe.Source{{URL: srcURL, Kind: "registry", Retrieved: now()}},
		InstallKind: recipe.KindContainer, Profiles: []string{"cloud"},
		Artifacts:   []recipe.Artifact{{Kind: "oci", Ref: r.Name() + ":" + r.Tag, Digest: res.IndexDigest, SizeBytes: res.CompressedBytes, Verification: "oci_digest"}},
		Retention:   recipe.Retention{Outputs: "keep", AppData: "keep"},
		Provenance:  recipe.Provenance{GeneratedBy: "assessor"},
		// No credentials are granted to a generated recipe, so the lab cannot
		// bill anything through it; any account the app asks for in its own
		// UI is outside the lab and shown as unknown evidence.
		Routes:      []recipe.Route{{ID: "none", Provider: "none", Billing: "none", Mechanism: "no credentials granted by the lab"}},
		Features:    []recipe.Feature{{ID: "run", Label: "Start and open the app", Routes: []string{"none"}}},
		Notes:       "Generated from registry metadata. Model/billing route, accounts and data destinations are unknown until documented evidence or a live trial shows them.",
	}
	for _, p := range res.Platforms {
		if os, arch, ok := strings.Cut(p, "/"); ok && os == "linux" {
			cand.Platforms = append(cand.Platforms, recipe.Platform{OS: caps.OS, Arch: arch})
		}
	}
	if len(cand.Platforms) == 0 {
		cand.Platforms = []recipe.Platform{{OS: caps.OS, Arch: caps.Arch}}
	}
	svc := recipe.Service{Name: "app", Artifact: 0}
	if ic.User == "" || ic.User == "root" || ic.User == "0" {
		svc.HardeningExceptions = []string{"writable_root"}
		f := false
		svc.ReadOnlyRoot = &f
		as.ev("Image does not declare a non-root user; the trial runs it as your user id with a writable root", srcURL)
	}
	if len(ic.ExposedPorts) > 0 {
		sort.Ints(ic.ExposedPorts)
		svc.Ports = []recipe.Port{{Container: ic.ExposedPorts[0], Name: "ui"}}
		cand.UI = recipe.UI{Type: "browser", Service: "app", Port: ic.ExposedPorts[0], Path: "/"}
		cand.Health = &recipe.Check{Kind: "http", Service: "app", Path: "/", ExpectStatus: 200, TimeoutS: 120}
	} else {
		cand.UI = recipe.UI{Type: "none"}
		as.Missing = append(as.Missing, "a declared web UI port")
	}
	for i, v := range ic.Volumes {
		cand.ManagedPaths = append(cand.ManagedPaths, recipe.ManagedPath{Name: fmt.Sprintf("data%d", i), Target: v, Kind: "app_data"})
	}
	cand.Services = []recipe.Service{svc}
	cand.Mounts = []recipe.Mount{{Folder: "app_inbox", Target: "/ailab/inbox", Access: "read"}, {Folder: "app_outbox", Target: "/ailab/outbox", Access: "read_write"}}
	as.Candidate = cand
	as.Missing = append(as.Missing, "model/billing route", "required accounts", "data destinations")
	return as, nil
}

func (as *Assessment) ev(fact, src string) {
	as.Evidence = append(as.Evidence, Evidence{Fact: fact, SourceURL: src, Retrieved: now()})
}

func (a *Assessor) getJSON(ctx context.Context, u string, v any) error {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := a.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("%s: %s", u, resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(v)
}

func (a *Assessor) client() *http.Client {
	if a.HTTP != nil {
		return a.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (a *Assessor) cachePath(input string) string {
	s := sha256.Sum256([]byte(input))
	return filepath.Join(a.CacheDir, hex.EncodeToString(s[:8])+".json")
}

func (a *Assessor) loadCache(input string) (Assessment, bool) {
	if a.CacheDir == "" {
		return Assessment{}, false
	}
	b, err := os.ReadFile(a.cachePath(input))
	if err != nil {
		return Assessment{}, false
	}
	var as Assessment
	return as, json.Unmarshal(b, &as) == nil
}

func (a *Assessor) saveCache(input string, as Assessment) {
	if a.CacheDir == "" {
		return
	}
	_ = os.MkdirAll(a.CacheDir, 0o700)
	b, _ := json.MarshalIndent(as, "", "  ")
	_ = os.WriteFile(a.cachePath(input), b, 0o600)
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

func nonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// ValidURL is a light pre-check used by the API.
func ValidURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Host != ""
}
