package installer

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
)

//go:embed search_probe.js
var searchProbeJS string

// Search failures are specific: none of them is an empty successful search.
var (
	ErrSearchToolMissing = errors.New("the installation assistant's web_search tool is missing or not allowed (HTTP 404)")
	ErrSearchForbidden   = errors.New("the installation assistant refused the search authority (HTTP 401/403)")
	ErrSearchUnavailable = errors.New("the installation assistant's gateway is temporarily unavailable (HTTP 503)")
	ErrSearchNoResults   = errors.New("the search returned no usable results")
	ErrSearchFailed      = errors.New("the search failed")
)

// SearchResult is one bounded result returned by the gateway tool.
type SearchResult struct {
	URL     string `json:"url"`
	Title   string `json:"title"`
	Snippet string `json:"snippet"`
}

type probeReport struct {
	Status   int            `json:"status"`
	Error    string         `json:"error"`
	Message  string         `json:"message"`
	Provider string         `json:"provider"`
	Results  []SearchResult `json:"results"`
}

// mapProbe turns a gateway probe report into usable results or a specific error.
func mapProbe(out []byte) ([]SearchResult, error) {
	var r *probeReport
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), `{"atl_search_probe":1`) {
			var x probeReport
			if json.Unmarshal([]byte(strings.TrimSpace(line)), &x) == nil {
				r = &x
			}
		}
	}
	if r == nil {
		return nil, fmt.Errorf("%w: the gateway probe returned no report", ErrSearchFailed)
	}
	switch {
	case r.Status == 404:
		return nil, ErrSearchToolMissing
	case r.Status == 401 || r.Status == 403:
		return nil, ErrSearchForbidden
	case r.Status == 503:
		return nil, ErrSearchUnavailable
	case r.Error != "" || r.Status != 200:
		return nil, fmt.Errorf("%w (HTTP %d, %s): %s", ErrSearchFailed, r.Status, clip(r.Error, 60), clip(r.Message, 200))
	case r.Provider != "searxng":
		return nil, fmt.Errorf("%w: the search came from provider %q, not ATL's search service", ErrSearchFailed, clip(r.Provider, 40))
	}
	var usable []SearchResult
	for _, x := range r.Results {
		u, err := url.Parse(x.URL)
		if err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && x.Title != "" {
			usable = append(usable, x)
		}
	}
	if len(usable) == 0 {
		return nil, ErrSearchNoResults
	}
	return usable, nil
}

// InvokeSearch calls the ordinary installer's web_search tool through its
// authenticated gateway, with no model and no credential. tool and token
// select the deliberate negative checks ("invalid" token, unknown tool).
func (a *Adapter) InvokeSearch(ctx context.Context, containerID, tool, token, query string, count int) ([]SearchResult, error) {
	in, _ := json.Marshal(map[string]any{"port": a.Lock.GatewayPort, "tool": tool, "query": query, "count": count, "token": token})
	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, code, err := a.E.Exec(cctx, containerID, []string{"node", "-e", searchProbeJS}, in)
	if err != nil || code != 0 {
		return nil, fmt.Errorf("%w: the gateway probe could not run", ErrSearchFailed)
	}
	return mapProbe(out)
}

// SearchLinkReady reports whether the ordinary installer's search relay
// exists with the exact approved shape: both internal networks only, the
// installer as its only peer, ATL's service as its only target.
func (a *Adapter) SearchLinkReady(ctx context.Context) error {
	name := sandbox.ContainerName(Installer, sandbox.SearchLinkRole+"_"+SearchSubject)
	c, err := a.E.ContainerState(ctx, name)
	if err != nil {
		return errors.New("the installation assistant has no search link")
	}
	nets := append([]string{}, c.Networks...)
	want := []string{sandbox.AppNetwork(Installer), sandbox.AppNetwork(SearchSubject)}
	ok := c.Running && c.Labels[engine.LabelRole] == sandbox.SearchLinkRole && c.Labels[engine.LabelApp] == Installer &&
		c.Labels[engine.LabelProvider] == SearchSubject && sameSet(nets, want)
	args := " " + strings.Join(c.Args, " ") + " "
	ok = ok && strings.Contains(args, " --peer "+InstanceFor(Installer).UniqueAlias()+" ") &&
		strings.Contains(args, " --to "+SearchContainer()+" ") && strings.Contains(args, fmt.Sprintf(" --port %d ", a.Infra.SearXNG.Port))
	if !ok {
		return errors.New("the installation assistant's search link has an unexpected shape")
	}
	return nil
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	m := map[string]bool{}
	for _, x := range a {
		m[x] = true
	}
	for _, x := range b {
		if !m[x] {
			return false
		}
	}
	return true
}
