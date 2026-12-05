package compat

import (
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/host"
	"github.com/alexchwong/ai-trial-lab/internal/recipe"
)

func tr() *bool { b := true; return &b }

func TestFeatureStates(t *testing.T) {
	r := &recipe.Recipe{ID: "x", Platforms: []recipe.Platform{{OS: "windows", Arch: "amd64"}},
		Routes: []recipe.Route{{ID: "none", Billing: "none"}, {ID: "local", Billing: "local"}, {ID: "openrouter", Billing: "capped_api"}, {ID: "chatgpt_plan", Billing: "unknown"}},
		Features: []recipe.Feature{
			{ID: "train", Requires: recipe.Requirements{GPU: tr()}, Routes: []string{"none"}},
			{ID: "infer", Routes: []string{"local"}},
			{ID: "paid", Routes: []string{"openrouter"}},
			{ID: "mystery", Routes: []string{"chatgpt_plan"}},
			{ID: "acct", Requires: recipe.Requirements{Accounts: []string{"slack"}}, Routes: []string{"none"}},
		}}
	h := host.Capabilities{OS: "windows", Arch: "amd64", GPU: "none", RAMMiB: 16000, InstructionSets: []string{"avx2"}}
	res := Evaluate(r, h, DefaultPolicy(), map[string]bool{"infer": true})
	want := map[string]string{"train": Incompatible, "infer": Compatible, "paid": Incompatible, "mystery": Unknown, "acct": Incompatible}
	for _, f := range res.Features {
		if f.State != want[f.Feature] {
			t.Errorf("%s: got %s want %s (%v %v)", f.Feature, f.State, want[f.Feature], f.Reasons, f.Missing)
		}
	}
	if res.Overall != Partial {
		t.Fatalf("overall %s", res.Overall)
	}
	if !res.Features[1].Verified {
		t.Fatal("verified badge lost")
	}
}

func TestWrongPlatformIsIncompatibleNotMissingRecipe(t *testing.T) {
	r := &recipe.Recipe{ID: "x", Platforms: []recipe.Platform{{OS: "darwin", Arch: "arm64"}}, Routes: []recipe.Route{{ID: "none", Billing: "none"}},
		Features: []recipe.Feature{{ID: "a", Routes: []string{"none"}}}}
	res := Evaluate(r, host.Capabilities{OS: "linux", Arch: "amd64"}, DefaultPolicy(), nil)
	if res.Features[0].State != Incompatible {
		t.Fatal(res.Features[0])
	}
}

func TestUnknownHostFactsAreUnknown(t *testing.T) {
	r := &recipe.Recipe{ID: "x", Platforms: []recipe.Platform{{OS: "linux", Arch: "amd64"}}, Routes: []recipe.Route{{ID: "none", Billing: "none"}},
		Features: []recipe.Feature{{ID: "a", Requires: recipe.Requirements{MinRAMMiB: 1000, InstructionSets: []string{"avx2"}}, Routes: []string{"none"}}}}
	res := Evaluate(r, host.Capabilities{OS: "linux", Arch: "amd64"}, DefaultPolicy(), nil)
	if res.Features[0].State != Unknown {
		t.Fatal(res.Features[0])
	}
}
