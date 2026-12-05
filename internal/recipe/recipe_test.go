package recipe_test

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/recipe"
	"github.com/alexchwong/ai-trial-lab/recipes"
)

func bundled(t *testing.T) map[string]*recipe.Recipe {
	out := map[string]*recipe.Recipe{}
	_ = fs.WalkDir(recipes.FS, ".", func(p string, d fs.DirEntry, err error) error {
		if d.IsDir() || !strings.HasSuffix(p, ".json") || strings.HasPrefix(p, "schema/") {
			return nil
		}
		b, _ := recipes.FS.ReadFile(p)
		r, err := recipe.Parse(b)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		out[r.ID] = r
		return nil
	})
	return out
}

func TestBundledRecipesValidate(t *testing.T) {
	rs := bundled(t)
	if len(rs) < 8 {
		t.Fatalf("expected starter recipes, got %d", len(rs))
	}
	for id, r := range rs {
		if ps := r.Validate(); len(ps) > 0 {
			t.Errorf("%s: %v", id, ps)
		}
	}
}

func base() *recipe.Recipe {
	b, _ := recipes.FS.ReadFile("node-red.json")
	r, _ := recipe.Parse(b)
	return r
}

func has(ps []recipe.Problem, sub string) bool {
	for _, p := range ps {
		if strings.Contains(p.Error(), sub) {
			return true
		}
	}
	return false
}

func TestRejectsCredentialValues(t *testing.T) {
	r := base()
	r.Services[0].Env = map[string]string{"KEY": "sk-or-v1-0123456789abcdef0123456789"}
	if !has(r.Validate(), "credential") {
		t.Fatal("credential value accepted")
	}
}

func TestRejectsDockerSocketAndBadTargets(t *testing.T) {
	r := base()
	r.Mounts[0].Target = "/var/run/docker.sock"
	if !has(r.Validate(), "not allowed") {
		t.Fatal("docker socket target accepted")
	}
	r = base()
	r.Mounts[0].Folder = "secrets"
	if !has(r.Validate(), "non-shareable") {
		t.Fatal("unknown folder accepted")
	}
	r = base()
	r.Services[0].HardeningExceptions = []string{"privileged"}
	if !has(r.Validate(), "not permitted") {
		t.Fatal("privileged exception accepted")
	}
}

func TestClaudePlanMustBeExperimentalUnknown(t *testing.T) {
	r := base()
	r.Routes = append(r.Routes, recipe.Route{ID: "claude_plan", Provider: "anthropic", Billing: "subscription", Mechanism: "x"})
	ps := r.Validate()
	if !has(ps, "experimental") || !has(ps, "\"unknown\"") {
		t.Fatalf("claude_plan rules not enforced: %v", ps)
	}
}

func TestPrivateRules(t *testing.T) {
	r := base()
	r.Profiles = []string{"private"}
	r.Routes = []recipe.Route{{ID: "openrouter", Provider: "openrouter", Billing: "capped_api", Mechanism: "x"}}
	r.Features[0].Routes = []string{"openrouter"}
	r.Secrets = []recipe.SecretRef{{Ref: "openrouter", Env: "K"}}
	ps := r.Validate()
	if !has(ps, "cloud route") || !has(ps, "no cloud credentials") || !has(ps, "cloud folders cannot") {
		t.Fatalf("private rules not enforced: %v", ps)
	}
}

func TestAgentNativeNeedsTrustAnchor(t *testing.T) {
	b, _ := recipes.FS.ReadFile("obsidian.json")
	r, _ := recipe.Parse(b)
	r.Provenance = recipe.Provenance{GeneratedBy: "agent"}
	if ps := r.Validate(); len(ps) > 0 {
		t.Fatalf("package-manager anchored agent recipe rejected: %v", ps)
	}
	r.Native.Windows = &recipe.NativeTarget{URL: "https://evil.example/setup.exe", SHA256: strings.Repeat("a", 64), Uninstall: "vendor"}
	r.Publisher.Domain = "obsidian.md"
	ps := r.Validate()
	if !has(ps, "trust anchor") || !has(ps, "official domain") {
		t.Fatalf("unanchored agent native install accepted: %v", ps)
	}
	r.Native.Windows.URL = "https://github.com/obsidianmd/obsidian-releases/x.exe"
	r.Publisher.Domain = ""
	r.Native.Windows.Signature = &recipe.Signature{Type: "authenticode", Publisher: "Dynalist Inc."}
	if ps := r.Validate(); has(ps, "trust anchor") {
		t.Fatalf("signature anchor not accepted: %v", ps)
	}
}

func TestAdapterOnlyCurated(t *testing.T) {
	r := base()
	r.Services[0].Adapter = true
	r.Provenance.GeneratedBy = "assessor"
	if !has(r.Validate(), "adapter") {
		t.Fatal("non-curated recipe got the adapter")
	}
}

func TestDigestStableAndDiff(t *testing.T) {
	a, b := base(), base()
	if a.Digest() != b.Digest() {
		t.Fatal("digest not stable")
	}
	b.Version = "2"
	if a.Digest() == b.Digest() || len(recipe.Diff(a, b)) != 1 {
		t.Fatal("diff/digest did not change")
	}
}

func TestParseRejectsUnknownFields(t *testing.T) {
	if _, err := recipe.Parse([]byte(`{"schema":"ailab.recipe/1","privileged":true}`)); err == nil {
		t.Fatal("unknown field accepted")
	}
}
