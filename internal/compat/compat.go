// Package compat evaluates each feature of a recipe separately against the
// host, the account policy and the chosen route (spec §4). A missing starter
// recipe never produces an incompatibility verdict; missing evidence is
// "unknown".
package compat

import (
	"fmt"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/host"
	"github.com/alexchwong/ai-trial-lab/internal/recipe"
)

// States.
const (
	Compatible   = "compatible"
	Partial      = "partially_compatible"
	Unknown      = "untested_unknown"
	Incompatible = "incompatible"
)

// Policy is the account policy in force.
type Policy struct {
	// Accounts the user already has or has explicitly accepted.
	AllowedAccounts []string `json:"allowed_accounts"`
	// Routes the user has enabled (experimental ones only after opt-in).
	EnabledRoutes []string `json:"enabled_routes"`
}

// DefaultPolicy allows an existing Google sign-in and no additional vendor
// accounts (spec §3 "Free / no model").
func DefaultPolicy() Policy {
	return Policy{AllowedAccounts: []string{"google"}, EnabledRoutes: []string{"chatgpt_plan", "local", "none"}}
}

// FeatureResult is the verdict for one feature.
type FeatureResult struct {
	Feature   string   `json:"feature"`
	Label     string   `json:"label"`
	State     string   `json:"state"`
	Reasons   []string `json:"reasons"`
	Missing   []string `json:"missing_evidence,omitempty"`
	Routes    []string `json:"usable_routes"`
	Verified  bool     `json:"verified"`
}

// Result is the verdict for a recipe.
type Result struct {
	RecipeID string          `json:"recipe_id"`
	Overall  string          `json:"overall"`
	Features []FeatureResult `json:"features"`
}

// Evaluate assesses every feature. verified maps feature id → true for an
// observed pass recorded on this platform and version.
func Evaluate(r *recipe.Recipe, h host.Capabilities, p Policy, verified map[string]bool) Result {
	res := Result{RecipeID: r.ID}
	platformOK := false
	for _, pl := range r.Platforms {
		if pl.OS == h.OS && pl.Arch == h.Arch {
			platformOK = true
		}
	}
	routes := map[string]recipe.Route{}
	for _, rt := range r.Routes {
		routes[rt.ID] = rt
	}
	for _, f := range r.Features {
		fr := FeatureResult{Feature: f.ID, Label: f.Label, State: Compatible, Verified: verified[f.ID]}
		block := func(reason string) { fr.State = Incompatible; fr.Reasons = append(fr.Reasons, reason) }
		unknown := func(missing string) {
			if fr.State == Compatible {
				fr.State = Unknown
			}
			fr.Missing = append(fr.Missing, missing)
		}
		if !platformOK {
			block(fmt.Sprintf("no declared build for %s/%s", h.OS, h.Arch))
		}
		rq := f.Requires
		if rq.GPU != nil && *rq.GPU && h.GPU != "nvidia" && h.GPU != "apple" {
			if h.GPU == "unknown" {
				unknown("GPU capability of this host")
			} else {
				block("requires a GPU; this host is CPU-only")
			}
		}
		if rq.MinRAMMiB > 0 {
			if h.RAMMiB == 0 {
				unknown("installed RAM")
			} else if h.RAMMiB < rq.MinRAMMiB {
				block(fmt.Sprintf("needs %d MiB RAM; host has %d MiB", rq.MinRAMMiB, h.RAMMiB))
			}
		}
		if rq.MinDiskMiB > 0 && h.DataFreeMiB > 0 && h.DataFreeMiB < rq.MinDiskMiB {
			block(fmt.Sprintf("needs %d MiB free disk; %d MiB available", rq.MinDiskMiB, h.DataFreeMiB))
		}
		for _, is := range rq.InstructionSets {
			if !has(h.InstructionSets, is) {
				if len(h.InstructionSets) == 0 {
					unknown("CPU instruction set " + is)
				} else {
					block("CPU lacks " + is)
				}
			}
		}
		for _, acct := range rq.Accounts {
			if !has(p.AllowedAccounts, acct) {
				block(fmt.Sprintf("requires a %s account, which the current account policy does not allow", acct))
			}
		}
		if rq.Interactive {
			fr.Reasons = append(fr.Reasons, "needs interactive terminal maintenance")
		}
		unknownBilling := false
		for _, rid := range f.Routes {
			rt := routes[rid]
			switch {
			case rt.Billing == "unknown" && !rt.Experimental:
				// Never guess a paid route: evidence is missing, not incompatible.
				unknownBilling = true
			case rt.Experimental && !has(p.EnabledRoutes, rid):
				// hidden until the user opts in
			case rid == "google_account" && has(p.AllowedAccounts, "google"):
				fr.Routes = append(fr.Routes, rid) // existing Google sign-in is allowed by policy
			case !has(p.EnabledRoutes, rid) && rid != "none":
			default:
				fr.Routes = append(fr.Routes, rid)
			}
		}
		if len(fr.Routes) == 0 && fr.State != Incompatible {
			if len(f.Routes) == 0 || unknownBilling {
				unknown("documented model/billing route")
			} else {
				fr.State = Incompatible
				fr.Reasons = append(fr.Reasons, "no enabled route: "+strings.Join(f.Routes, ", ")+" (enable one in Settings)")
			}
		}
		res.Features = append(res.Features, fr)
	}
	res.Overall = overall(res.Features)
	return res
}

func overall(fs []FeatureResult) string {
	var ok, bad, unk int
	for _, f := range fs {
		switch f.State {
		case Compatible:
			ok++
		case Incompatible:
			bad++
		default:
			unk++
		}
	}
	switch {
	case ok == len(fs):
		return Compatible
	case ok > 0:
		return Partial
	case unk > 0:
		return Unknown
	default:
		return Incompatible
	}
}

func has(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
