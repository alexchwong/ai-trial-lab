package research

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
)

// SearchProfile is the single pinned upstream engine configuration of the
// ATL-managed SearXNG instance (amendment §5). Search is enabled only while
// the running instance reports exactly this profile; any drift disables it.
type SearchProfile struct {
	// Instance is the ATL-managed SearXNG endpoint (reachable only by ATL).
	Instance string `json:"instance"`
	// Engine is the one enabled engine name; suggestions, plugins and
	// per-request engine selection are disabled in the instance settings.
	Engine string `json:"engine"`
	// UpstreamOrigin is the exact origin that receives the query.
	UpstreamOrigin string `json:"upstream_origin"`
	Method         string `json:"method"`         // GET
	Fields         string `json:"fields"`         // fixed request fields, e.g. "q, language=en"
	QueryEncoding  string `json:"query_encoding"` // e.g. "application/x-www-form-urlencoded"
	// Pinned is the digest of the approved profile; Observe returns the
	// running instance's profile digest.
	Pinned  string                                    `json:"pinned"`
	Observe func(ctx context.Context) (string, error) `json:"-"`
	Client  *http.Client                              `json:"-"`
}

// Digest is the profile's identity.
func (p *SearchProfile) Digest() string {
	b, _ := json.Marshal([]string{p.Engine, p.UpstreamOrigin, p.Method, p.Fields, p.QueryEncoding})
	return contract.Digest(b)
}

// Recipients names who receives an approved query.
func (p *SearchProfile) Recipients() []string {
	return []string{"ATL-managed SearXNG (this computer)", p.UpstreamOrigin + " (engine " + p.Engine + ")"}
}

// Check refuses search when the profile is incomplete or drifted.
func (p *SearchProfile) Check() error {
	if p.Instance == "" || p.Engine == "" || p.UpstreamOrigin == "" || p.Method != "GET" || p.Pinned == "" {
		return errors.New("the search profile is incomplete")
	}
	if p.Pinned != p.Digest() {
		return errors.New("the search profile changed since it was approved; search is disabled")
	}
	return nil
}

// Query sends one approved query to the local instance restricted to the
// pinned engine and returns inert text results. Result links are listed,
// never followed.
func (p *SearchProfile) Query(ctx context.Context, q string) (string, error) {
	if err := p.Check(); err != nil {
		return "", err
	}
	if p.Observe != nil {
		got, err := p.Observe(ctx)
		if err != nil || got != p.Pinned {
			return "", errors.New("the running search instance does not match the approved profile; search is disabled")
		}
	}
	u, err := url.Parse(p.Instance)
	if err != nil {
		return "", err
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/search"
	u.RawQuery = url.Values{"q": {q}, "format": {"json"}, "engines": {p.Engine}, "safesearch": {"1"}}.Encode()
	c := p.Client
	if c == nil {
		c = &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	req.Header.Set("Accept", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("search returned HTTP %d", resp.StatusCode)
	}
	var body struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
			Engine  string `json:"engine"`
		} `json:"results"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return "", err
	}
	var b strings.Builder
	n := 0
	for _, r := range body.Results {
		if r.Engine != "" && r.Engine != p.Engine {
			return "", errors.New("the search instance used an engine outside the approved profile")
		}
		fmt.Fprintf(&b, "%d. %s\n   %s\n   %s\n", n+1, oneLine(r.Title), oneLine(r.URL), oneLine(r.Content))
		if n++; n >= 10 {
			break
		}
	}
	if n == 0 {
		return "No results.", nil
	}
	return b.String(), nil
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}
