package plan

import (
	"strings"
	"testing"
)

const mib = int64(1) << 20

func basePlan() Plan {
	p := Plan{RecipeDigest: "sha256:a", Version: "1", Route: "chatgpt_plan", Billing: "subscription", Profile: "cloud", HostAccess: "container",
		Artifacts: []Download{{Ref: "img", Digest: "sha256:1", Bytes: 500 * mib}},
		Mounts:    []MountPlan{{FolderID: "x-inbox", Role: "app_inbox", Path: "/p", Target: "/in", Access: "read"}}}
	p.Seal()
	return p
}

func TestSealVerify(t *testing.T) {
	p := basePlan()
	if !p.Verify() {
		t.Fatal("fresh plan does not verify")
	}
	p.Mounts[0].Access = "read_write"
	if p.Verify() {
		t.Fatal("tampered plan verifies")
	}
}

func TestRoutineRetryNeedsNoRevision(t *testing.T) {
	a, b := basePlan(), basePlan()
	if rs := RevisionReasons(a, b); len(rs) != 0 {
		t.Fatal(rs)
	}
}

func TestRevisionTriggers(t *testing.T) {
	cases := map[string]func(*Plan){
		"privileged":    func(p *Plan) { p.Privileges = []string{"svc:chown_capability"} },
		"billing":       func(p *Plan) { p.Billing = "capped_api" },
		"folder access": func(p *Plan) { p.Mounts[0].Access = "read_write" },
		"extra artifact": func(p *Plan) { p.Artifacts = append(p.Artifacts, Download{Ref: "other", Digest: "sha256:2", Bytes: 1}) },
		"host access":   func(p *Plan) { p.HostAccess = "host_account" },
		"secret":        func(p *Plan) { p.SecretGrants = []string{"OPENROUTER__X"} },
	}
	for want, mut := range cases {
		a, b := basePlan(), basePlan()
		mut(&b)
		rs := strings.Join(RevisionReasons(a, b), "; ")
		if !strings.Contains(rs, want) {
			t.Errorf("%s: reasons %q", want, rs)
		}
	}
}

func TestSizeGrowthRule(t *testing.T) {
	// 500 MiB approved: allowance max(100 MiB, 100 MiB) = 100 MiB.
	if r := SizeGrowthReason(500*mib, 599*mib, 0); r != "" {
		t.Fatal("99 MiB growth flagged:", r)
	}
	if r := SizeGrowthReason(500*mib, 601*mib, 0); r == "" {
		t.Fatal("101 MiB growth not flagged")
	}
	// 2 GiB approved: 20% = 409.6 MiB.
	if r := SizeGrowthReason(2048*mib, 2048*mib+400*mib, 0); r != "" {
		t.Fatal("within 20% flagged:", r)
	}
	if r := SizeGrowthReason(2048*mib, 2048*mib+420*mib, 0); r == "" {
		t.Fatal("over 20% not flagged")
	}
	// Unknown sizes need a budget.
	if r := SizeGrowthReason(-1, 300*mib, 0); r == "" {
		t.Fatal("unknown approved size without budget accepted")
	}
	if r := SizeGrowthReason(-1, 300*mib, 400*mib); r != "" {
		t.Fatal("within budget flagged:", r)
	}
	if r := SizeGrowthReason(-1, 500*mib, 400*mib); r == "" {
		t.Fatal("over budget not flagged")
	}
}
