// Package plan builds immutable install plans and decides when a change
// requires a revised approval (spec §5).
package plan

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/alexchwong/ai-trial-lab/internal/recipe"
)

// Plan is what the user approves. Binding fields are hashed into Digest.
type Plan struct {
	ID            string        `json:"id"`
	AppID         string        `json:"app_id"`
	Kind          string        `json:"kind"` // install, update, remove, grant
	Profile       string        `json:"profile"`
	RecipeID      string        `json:"recipe_id"`
	RecipeDigest  string        `json:"recipe_digest"`
	Version       string        `json:"version"`
	Route         string        `json:"route"`
	Billing       string        `json:"billing"`
	InstallKind   string        `json:"install_kind"`
	Privileges    []string      `json:"privileges"`
	Artifacts     []Download    `json:"artifacts"`
	Disk          DiskEstimate  `json:"disk"`
	SecretGrants  []string      `json:"secret_grants"`
	Mounts        []MountPlan   `json:"mounts"`
	HostAccess    string        `json:"host_access"` // container, host_account, browser_upload
	Effects       []string      `json:"effects"`     // plain-language material effects
	Warnings      []string      `json:"warnings"`
	MaxDownload   int64         `json:"max_download_bytes,omitempty"` // user-selected budget when sizes are unknown
	Model         string        `json:"model,omitempty"`              // model digest for runtimes
	Experimental  bool          `json:"experimental"`
	Digest        string        `json:"digest"`
}

// Download is one artifact to fetch.
type Download struct {
	Ref        string `json:"ref"`
	Digest     string `json:"digest"`
	Bytes      int64  `json:"bytes"` // -1 unknown
	Estimated  bool   `json:"estimated"`
	Verify     string `json:"verify"`
	AlreadyLocal bool `json:"already_local"`
}

// DiskEstimate separates the numbers spec §8 asks for.
type DiskEstimate struct {
	WrapperPrereqBytes int64 `json:"wrapper_prereq_bytes"`
	AppTransferBytes   int64 `json:"app_transfer_bytes"`   // -1 unknown
	AfterExtractBytes  int64 `json:"after_extract_bytes"`  // -1 unknown
	ModelBytes         int64 `json:"model_bytes"`
	StagingBytes       int64 `json:"staging_bytes"`
	FreeBytes          int64 `json:"free_bytes"`
	Estimated          bool  `json:"estimated"`
}

// MountPlan is one folder grant in the plan.
type MountPlan struct {
	FolderID string `json:"folder_id"`
	Role     string `json:"role"`
	Path     string `json:"path"`
	Target   string `json:"target"`
	Access   string `json:"access"`
	Service  string `json:"service,omitempty"`
}

// binding is the subset of fields one approval binds.
type binding struct {
	RecipeDigest string
	Version      string
	Route        string
	Billing      string
	Profile      string
	Privileges   []string
	Artifacts    []string
	Disk         int64
	MaxDownload  int64
	Secrets      []string
	Mounts       []string
	HostAccess   string
	Model        string
}

// Seal computes the binding digest. Call after the plan is complete.
func (p *Plan) Seal() {
	b := binding{RecipeDigest: p.RecipeDigest, Version: p.Version, Route: p.Route, Billing: p.Billing, Profile: p.Profile,
		Privileges: sorted(p.Privileges), Secrets: sorted(p.SecretGrants), HostAccess: p.HostAccess, MaxDownload: p.MaxDownload,
		Disk: p.Disk.AfterExtractBytes, Model: p.Model}
	for _, a := range p.Artifacts {
		b.Artifacts = append(b.Artifacts, a.Ref+"@"+a.Digest)
	}
	sort.Strings(b.Artifacts)
	for _, m := range p.Mounts {
		b.Mounts = append(b.Mounts, fmt.Sprintf("%s:%s:%s:%s", m.FolderID, m.Path, m.Target, m.Access))
	}
	sort.Strings(b.Mounts)
	raw, _ := json.Marshal(b)
	sum := sha256.Sum256(raw)
	p.Digest = "sha256:" + hex.EncodeToString(sum[:])
}

// Verify reports whether the stored digest still matches the plan body.
func (p Plan) Verify() bool {
	q := p
	q.Seal()
	return q.Digest == p.Digest
}

// TransferBytes sums known artifact transfer sizes; unknown returns -1.
func (p Plan) TransferBytes() int64 {
	var n int64
	for _, a := range p.Artifacts {
		if a.AlreadyLocal {
			continue
		}
		if a.Bytes < 0 {
			return -1
		}
		n += a.Bytes
	}
	return n
}

// RevisionReasons lists why a newly observed plan cannot reuse an approval.
// Empty means the approval still covers it (routine retry).
func RevisionReasons(approved, next Plan) []string {
	var rs []string
	if approved.RecipeDigest != next.RecipeDigest {
		rs = append(rs, "the recipe changed")
	}
	if approved.Version != next.Version {
		rs = append(rs, "the resolved version changed")
	}
	if approved.Route != next.Route {
		rs = append(rs, "the model/billing route changed")
	}
	if recipe.BillingRank[next.Billing] > recipe.BillingRank[approved.Billing] {
		rs = append(rs, fmt.Sprintf("billing exposure rose from %s to %s", approved.Billing, next.Billing))
	}
	for _, pr := range next.Privileges {
		if !has(approved.Privileges, pr) {
			rs = append(rs, "new privileged action: "+pr)
		}
	}
	for _, s := range next.SecretGrants {
		if !has(approved.SecretGrants, s) {
			rs = append(rs, "new secret grant: "+s)
		}
	}
	if accessRank(next.HostAccess) > accessRank(approved.HostAccess) {
		rs = append(rs, "broader host access: "+next.HostAccess)
	}
	am := map[string]string{}
	for _, m := range approved.Mounts {
		am[m.FolderID+"|"+m.Target] = m.Access
	}
	for _, m := range next.Mounts {
		prev, ok := am[m.FolderID+"|"+m.Target]
		if !ok || (prev == "read" && m.Access == "read_write") {
			rs = append(rs, fmt.Sprintf("broader folder access: %s → %s (%s)", m.Role, m.Target, m.Access))
		}
	}
	ad := map[string]bool{}
	for _, a := range approved.Artifacts {
		ad[a.Ref+"@"+a.Digest] = true
	}
	for _, a := range next.Artifacts {
		if !ad[a.Ref+"@"+a.Digest] {
			rs = append(rs, "unapproved extra artifact: "+a.Ref)
		}
	}
	if r := SizeGrowthReason(approved.TransferBytes(), next.TransferBytes(), approved.MaxDownload); r != "" {
		rs = append(rs, r)
	}
	return rs
}

// SizeGrowthReason applies the "substantial growth" rule: more than the
// greater of 100 MiB or 20% of the approved incremental download. When the
// approved size was unknown, the user-selected budget is the ceiling.
func SizeGrowthReason(approved, next, budget int64) string {
	const mib = int64(1) << 20
	if next < 0 {
		if approved < 0 && budget > 0 {
			return "" // still bounded by the approved budget, enforced while streaming
		}
		return "download size became unknown"
	}
	if approved < 0 {
		if budget > 0 && next > budget {
			return fmt.Sprintf("download %d MiB exceeds the approved budget %d MiB", next/mib, budget/mib)
		}
		if budget <= 0 {
			return "the approved plan had no size or budget"
		}
		return ""
	}
	allow := approved / 5
	if allow < 100*mib {
		allow = 100 * mib
	}
	if next-approved > allow {
		return fmt.Sprintf("download grew by %d MiB (limit %d MiB)", (next-approved)/mib, allow/mib)
	}
	return ""
}

func accessRank(a string) int {
	switch a {
	case "browser_upload":
		return 0
	case "container":
		return 1
	case "host_account":
		return 2
	}
	return 3
}

func has(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func sorted(xs []string) []string {
	c := append([]string(nil), xs...)
	sort.Strings(c)
	return c
}
