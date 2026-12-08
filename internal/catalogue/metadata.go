package catalogue

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/fetch"
)

type Evidence struct {
	Status string   `json:"status"`
	URLs   []string `json:"urls,omitempty"`
	Date   string   `json:"checked_date,omitempty"`
	Detail string   `json:"detail,omitempty"`
}

type Option struct {
	Kinds      []string `json:"kinds"`
	Processing string   `json:"processing,omitempty"`
	Evidence   Evidence `json:"evidence"`
}

type Requirements struct {
	OS       []string `json:"os,omitempty"`
	Arch     []string `json:"arch,omitempty"`
	RAM      *int64   `json:"ram_bytes,omitempty"`
	Disk     *int64   `json:"disk_bytes,omitempty"`
	GPU      *int64   `json:"gpu_memory_bytes,omitempty"`
	Download *int64   `json:"download_bytes,omitempty"`
}

type Logo struct {
	Asset   string `json:"asset"`
	Source  string `json:"source"`
	License string `json:"license"`
}

var categories = []string{"General-purpose agents", "Coding assistants", "Local inference", "AI interfaces", "Automation",
	"Research and knowledge", "Model development", "Multimedia", "Infrastructure", "Other"}

var accessKinds = []string{"chatgpt_subscription", "claude_subscription", "openrouter_api", "openai_api",
	"anthropic_api", "local_model", "no_ai_billing", "other"}

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
var assetName = regexp.MustCompile(`^[a-z0-9-]{1,64}\.png$`)
var entryID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// PublicURL normalizes metadata URLs. The fetcher additionally revalidates
// every resolved address if a URL is retrieved. This function never fetches.
func PublicURL(raw string) string {
	if raw == "" || len(raw) > 2048 {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" ||
		u.Port() != "" || u.RawQuery != "" || u.ForceQuery || u.RawPath != "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if ip, err := netip.ParseAddr(host); err == nil {
		if !fetch.PublicAddr(ip) {
			return ""
		}
	} else {
		parts := strings.Split(host, ".")
		if len(parts) < 2 || len(host) > 253 || !strings.ContainsAny(parts[len(parts)-1], "abcdefghijklmnopqrstuvwxyz") ||
			strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
			return ""
		}
		for _, label := range parts {
			if !dnsLabel.MatchString(label) {
				return ""
			}
		}
	}
	if host == "" || strings.Contains(u.Path, "\\") {
		return ""
	}
	u.Host = strings.ToLower(u.Host)
	u.Fragment = ""
	u.Path = strings.TrimSuffix(path.Clean("/"+strings.TrimPrefix(u.Path, "/")), "/")
	if host == "github.com" {
		parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
		if len(parts) == 2 {
			u.Path = "/" + strings.ToLower(parts[0]+"/"+strings.TrimSuffix(parts[1], ".git"))
		}
	}
	return u.String()
}

// ProjectURL is the canonical identity for observed project URLs.
func ProjectURL(raw string) string {
	canonical := PublicURL(raw)
	u, _ := url.Parse(canonical)
	if u != nil && u.Hostname() == "github.com" {
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) >= 2 {
			u.Path = "/" + strings.ToLower(parts[0]+"/"+strings.TrimSuffix(parts[1], ".git"))
			return u.String()
		}
	}
	return canonical
}

func Identity(official string) string {
	sum := sha256.Sum256([]byte(official))
	return "project-" + hex.EncodeToString(sum[:12])
}

func (e Entry) Validate() error {
	if !entryID.MatchString(e.ID) || len(strings.TrimSpace(e.Name)) == 0 || len(e.Name) > 100 ||
		len(strings.TrimSpace(e.Description)) == 0 || len(e.Description) > 500 ||
		!slices.Contains(categories, e.Category) || len(e.UseCases) > 12 || len(e.Aliases) > 12 || len(e.AccessOptions) > 8 {
		return errors.New("invalid catalogue identity, category or text")
	}
	for _, values := range [][]string{e.UseCases, e.Aliases} {
		for _, value := range values {
			if strings.TrimSpace(value) == "" || len(value) > 100 {
				return errors.New("invalid catalogue use case or alias")
			}
		}
	}
	if e.OfficialURL != "" && PublicURL(e.OfficialURL) == "" || e.LinkVerified && e.OfficialURL == "" ||
		e.LogoCandidate != "" && PublicURL(e.LogoCandidate) == "" {
		return errors.New("invalid catalogue URL")
	}
	if e.Logo != nil && (!assetName.MatchString(e.Logo.Asset) || PublicURL(e.Logo.Source) == "" || e.Logo.License == "") {
		return errors.New("invalid bundled logo provenance")
	}
	if !validProcessing(e.Processing) || !validEvidence(e.Evidence) {
		return errors.New("invalid catalogue evidence or processing locality")
	}
	for _, option := range e.AccessOptions {
		if !validProcessing(option.Processing) || !validEvidence(option.Evidence) || len(option.Kinds) == 0 || len(option.Kinds) > len(accessKinds) {
			return errors.New("invalid catalogue access option")
		}
		seen := map[string]bool{}
		for _, kind := range option.Kinds {
			if !slices.Contains(accessKinds, kind) || seen[kind] {
				return errors.New("invalid or duplicate access kind")
			}
			seen[kind] = true
		}
	}
	r := e.Requirements
	if len(r.OS) > 8 || len(r.Arch) > 8 {
		return errors.New("too many host requirements")
	}
	for _, operatingSystem := range r.OS {
		if !slices.Contains([]string{"linux", "windows", "macos"}, operatingSystem) {
			return errors.New("invalid documented OS")
		}
	}
	for _, arch := range r.Arch {
		if !slices.Contains([]string{"amd64", "arm64"}, arch) {
			return errors.New("invalid documented architecture")
		}
	}
	for _, n := range []*int64{r.RAM, r.Disk, r.GPU, r.Download} {
		if n != nil && *n < 0 {
			return errors.New("negative resource requirement")
		}
	}
	return nil
}

func validProcessing(value string) bool {
	return slices.Contains([]string{"", "local", "cloud", "hybrid", "unknown"}, value)
}

func validEvidence(value Evidence) bool {
	if !slices.Contains([]string{"", "documented", "live_verified", "estimated", "unknown", "contradicted"}, value.Status) ||
		len(value.URLs) > 3 || len(value.Detail) > 500 || len(value.Date) > 10 {
		return false
	}
	if (value.Status == "documented" || value.Status == "live_verified") && (len(value.URLs) == 0 || value.Date == "") {
		return false
	}
	if value.Date != "" {
		if _, err := time.Parse("2006-01-02", value.Date); err != nil {
			return false
		}
	}
	if value.Status == "live_verified" && len(value.Detail) == 0 {
		return false
	}
	for _, raw := range value.URLs {
		if PublicURL(raw) == "" {
			return false
		}
	}
	return true
}

type Host struct {
	OS, Arch       string
	RAM, Disk, GPU *int64
}

type Compatibility struct {
	Status string `json:"status"`
	Reason string `json:"reason"`
}

// Assess is guidance only. Approval and actual resource checks remain in the
// ordinary installer. Missing evidence does not produce a compatible badge.
func (e Entry) Assess(host Host, access map[string]bool) Compatibility {
	unknown := Compatibility{"unknown", "Requirements or access evidence need assessment."}
	r := e.Requirements
	if e.Evidence.Status == "contradicted" {
		return Compatibility{"incompatible", "Published evidence contradicts this configuration."}
	}
	hostKnown := len(r.OS) != 0 && host.OS != "" && len(r.Arch) != 0 && host.Arch != ""
	for _, check := range []struct {
		name, observed string
		options        []string
	}{{"OS", host.OS, r.OS}, {"architecture", host.Arch, r.Arch}} {
		if check.observed != "" && len(check.options) > 0 && !slices.Contains(check.options, check.observed) {
			return Compatibility{"incompatible", "The documented " + check.name + " requirement is unmet."}
		}
	}
	for _, bound := range []struct {
		name          string
		min, observed *int64
	}{{"RAM", r.RAM, host.RAM}, {"storage", r.Disk, host.Disk}, {"GPU memory", r.GPU, host.GPU}} {
		if bound.min != nil && *bound.min > 0 {
			if bound.observed == nil {
				hostKnown = false
			} else if *bound.observed < *bound.min {
				return Compatibility{"incompatible", "The documented " + bound.name + " requirement is unmet."}
			}
		}
	}
	needsSetup, allUnsupported := false, len(e.AccessOptions) > 0
	for _, option := range e.AccessOptions {
		if option.Evidence.Status != "documented" && option.Evidence.Status != "live_verified" {
			allUnsupported = false
			continue
		}
		unsupported, missing := false, false
		for _, kind := range option.Kinds {
			switch kind {
			case "openai_api", "anthropic_api", "other":
				unsupported = true
			case "no_ai_billing":
				// These options use the app's own local inference or no provider.
			default:
				missing = missing || !access[kind]
			}
		}
		if !unsupported && !missing && hostKnown && (e.Evidence.Status == "documented" || e.Evidence.Status == "live_verified") {
			return Compatibility{"compatible", "A documented option matches the observed host and configured access."}
		}
		allUnsupported = allUnsupported && unsupported
		needsSetup = needsSetup || !unsupported && missing
	}
	if needsSetup {
		return Compatibility{"needs_setup", "An access option needs a configured provider."}
	}
	if allUnsupported {
		return Compatibility{"incompatible", "The documented options require access ATL does not provide."}
	}
	return unknown
}
