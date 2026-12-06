package catalogue

import (
	"net/url"
	"testing"
)

func TestCatalogueIsDataOnlyWithHTTPSLinks(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Entries) < 45 {
		t.Fatalf("only %d entries", len(c.Entries))
	}
	seen := map[string]bool{}
	for _, e := range c.Entries {
		u, err := url.Parse(e.OfficialURL)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			t.Errorf("%s: %q", e.Name, e.OfficialURL)
		}
		if seen[e.Name] || e.Description == "" || len(e.UseCases) == 0 {
			t.Errorf("bad entry %s", e.Name)
		}
		seen[e.Name] = true
	}
	if _, ok := c.Exact("llama.cpp"); !ok {
		t.Fatal("exact match failed")
	}
}
