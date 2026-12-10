package ops

import (
	"net/url"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/catalogue"
)

type DiscoveryRequest struct {
	Query    string `json:"query"`
	RouteID  string `json:"route_id"`
	Spend    int64  `json:"spend_max_micros"`
	Approved bool   `json:"approved_public_research"`
}

type DiscoveryResult struct {
	Candidates  []catalogue.Entry `json:"candidates"`
	SearchCount int               `json:"observed_search_results"`
	Partial     bool              `json:"partial"`
}

func sameProject(official, source string) bool {
	a, _ := url.Parse(official)
	b, _ := url.Parse(source)
	if a == nil || b == nil || a.Host == "" || a.Host != b.Host {
		return false
	}
	if a.Hostname() != "github.com" {
		prefix := strings.TrimSuffix(a.Path, "/")
		return prefix == "" || b.Path == prefix || strings.HasPrefix(b.Path, prefix+"/")
	}
	parts := strings.Split(strings.Trim(a.Path, "/"), "/")
	if len(parts) < 2 {
		return false
	}
	prefix := "/" + strings.ToLower(parts[0]+"/"+parts[1])
	return strings.EqualFold(b.Path, prefix) || strings.HasPrefix(strings.ToLower(b.Path), prefix+"/")
}
