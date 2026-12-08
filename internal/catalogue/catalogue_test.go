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

func TestCompatibilityUsesAlternativesAndUnknownHardware(t *testing.T) {
	required := int64(16)
	low := int64(8)
	good := int64(32)
	evidence := Evidence{Status: "documented"}
	e := Entry{Evidence: evidence, Requirements: Requirements{OS: []string{"linux"}, Arch: []string{"amd64"}, RAM: &required},
		AccessOptions: []Option{{Kinds: []string{"openai_api"}, Evidence: evidence},
			{Kinds: []string{"claude_subscription", "openrouter_api"}, Evidence: evidence}}}
	cases := []struct {
		name   string
		host   Host
		access map[string]bool
		want   string
	}{
		{"complete combination", Host{OS: "linux", Arch: "amd64", RAM: &good}, map[string]bool{"claude_subscription": true, "openrouter_api": true}, "compatible"},
		{"missing half of combination", Host{OS: "linux", Arch: "amd64", RAM: &good}, map[string]bool{"claude_subscription": true}, "needs_setup"},
		{"hardware unknown", Host{OS: "linux", Arch: "amd64"}, map[string]bool{"claude_subscription": true, "openrouter_api": true}, "unknown"},
		{"too little RAM", Host{OS: "linux", Arch: "amd64", RAM: &low}, nil, "incompatible"},
		{"wrong OS", Host{OS: "windows", Arch: "amd64", RAM: &good}, nil, "incompatible"},
	}
	for _, c := range cases {
		if got := e.Assess(c.host, c.access); got.Status != c.want {
			t.Errorf("%s: got %v, want %s", c.name, got, c.want)
		}
	}
	for _, requirement := range []func(*Requirements){
		func(r *Requirements) { r.GPU = &required },
		func(r *Requirements) { r.Disk = &required },
	} {
		requirement(&e.Requirements)
		host := Host{OS: "linux", Arch: "amd64", RAM: &good, GPU: &low, Disk: &low}
		if got := e.Assess(host, nil); got.Status != "incompatible" {
			t.Errorf("unmet storage/GPU requirement: %v", got)
		}
	}
}
