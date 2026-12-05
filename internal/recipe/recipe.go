// Package recipe defines the schema-versioned JSON recipe (spec §5) and its
// validation rules, including the v1.1 trust-anchor rule for agent-generated
// native installs.
package recipe

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// SchemaID is the only accepted recipe schema identifier.
const SchemaID = "ailab.recipe/1"

// Install kinds supported by the executor.
const (
	KindContainer       = "container"
	KindNativeInstaller = "native_installer"
	KindUserPackage     = "user_package"
	KindWebLink         = "web_link"
	KindExternalRuntime = "external_runtime"
	KindModelImport     = "model_import"
)

// Billing classes, ordered by exposure.
var BillingRank = map[string]int{"none": 0, "local": 1, "subscription": 2, "capped_api": 3, "unknown": 4, "uncapped_api": 5}

// Recipe is one installable application definition. It never holds
// credential values.
type Recipe struct {
	Schema        string         `json:"schema"`
	ID            string         `json:"id"`
	Name          string         `json:"name"`
	Summary       string         `json:"summary,omitempty"`
	Publisher     Publisher      `json:"publisher"`
	Sources       []Source       `json:"sources"`
	Version       string         `json:"version"`
	InstallKind   string         `json:"install_kind"`
	Profiles      []string       `json:"profiles"` // cloud, private
	Platforms     []Platform     `json:"platforms"`
	Features      []Feature      `json:"features"`
	Routes        []Route        `json:"routes"`
	UI            UI             `json:"ui"`
	Artifacts     []Artifact     `json:"artifacts,omitempty"`
	Services      []Service      `json:"services,omitempty"`
	Mounts        []Mount        `json:"mounts,omitempty"`
	ManagedPaths  []ManagedPath  `json:"managed_paths,omitempty"`
	Secrets       []SecretRef    `json:"secrets,omitempty"`
	Health        *Check         `json:"health,omitempty"`
	FunctionalTest *Check        `json:"functional_test,omitempty"`
	Teardown      Teardown       `json:"teardown"`
	Retention     Retention      `json:"retention"`
	Native        *Native        `json:"native,omitempty"`
	Provenance    Provenance     `json:"provenance"`
	Notes         string         `json:"notes,omitempty"`
}

// Publisher identifies who publishes the app.
type Publisher struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	Domain string `json:"domain,omitempty"` // official domain used to match download URLs
}

// Source is a cited primary source.
type Source struct {
	URL       string `json:"url"`
	Kind      string `json:"kind"` // docs, release, repo, registry
	Retrieved string `json:"retrieved"`
}

// Platform is a supported host OS/architecture.
type Platform struct {
	OS   string `json:"os"`   // windows, darwin, linux
	Arch string `json:"arch"` // amd64, arm64
}

// Feature is evaluated separately for compatibility (spec §4).
type Feature struct {
	ID       string       `json:"id"`
	Label    string       `json:"label"`
	Requires Requirements `json:"requires"`
	Routes   []string     `json:"routes"`
}

// Requirements of one feature. Zero values mean "no requirement"; nil
// pointers mean "unknown".
type Requirements struct {
	GPU             *bool    `json:"gpu,omitempty"`
	MinRAMMiB       int64    `json:"min_ram_mib,omitempty"`
	MinDiskMiB      int64    `json:"min_disk_mib,omitempty"`
	InstructionSets []string `json:"instruction_sets,omitempty"`
	Accounts        []string `json:"accounts,omitempty"`
	DataDestinations []string `json:"data_destinations,omitempty"`
	Interactive     bool     `json:"interactive_terminal,omitempty"`
}

// Route declares how a feature reaches a model and how it is billed.
type Route struct {
	ID           string `json:"id"` // chatgpt_plan, claude_plan, openrouter, local, none
	Provider     string `json:"provider"`
	Billing      string `json:"billing"`
	Mechanism    string `json:"mechanism"`
	Doc          string `json:"doc,omitempty"`
	Experimental bool   `json:"experimental,omitempty"`
}

// UI is the launch target.
type UI struct {
	Type    string `json:"type"` // browser, native, external_web, none
	Service string `json:"service,omitempty"`
	Port    int    `json:"port,omitempty"`
	Path    string `json:"path,omitempty"`
	URL     string `json:"url,omitempty"`
}

// Artifact is an exact download.
type Artifact struct {
	Kind         string `json:"kind"` // oci, file
	Ref          string `json:"ref"`
	Digest       string `json:"digest,omitempty"` // resolved at plan time when empty
	SizeBytes    int64  `json:"size_bytes,omitempty"`
	Verification string `json:"verification"` // oci_digest, sha256, signature, package_manager
	SHA256       string `json:"sha256,omitempty"`
}

// Service is one container service.
type Service struct {
	Name                string            `json:"name"`
	Artifact            int               `json:"artifact"`
	Command             []string          `json:"command,omitempty"`
	Env                 map[string]string `json:"env,omitempty"`
	Ports               []Port            `json:"ports,omitempty"`
	User                string            `json:"user,omitempty"`
	ReadOnlyRoot        *bool             `json:"read_only_root,omitempty"`
	HardeningExceptions []string          `json:"hardening_exceptions,omitempty"`
	Tmpfs               []string          `json:"tmpfs,omitempty"`
	// ModelTarget mounts the model chosen in the plan, read-only, at this path.
	ModelTarget string `json:"model_target,omitempty"`
	// Adapter gives this service the scoped lab adapter socket (curated
	// master-agent recipes only): inventory, assess, propose plans, job status.
	Adapter bool `json:"adapter,omitempty"`
}

// Port is a container port published to loopback only.
type Port struct {
	Container int    `json:"container"`
	Name      string `json:"name"`
}

// Mount requests access to a lab folder.
type Mount struct {
	Folder  string `json:"folder"` // folder role: app_inbox, app_outbox, public_inbox, exchange, models, private_inbox, private_outbox
	Target  string `json:"target"`
	Access  string `json:"access"` // read, read_write
	Service string `json:"service,omitempty"`
}

// ManagedPath is app-owned persistent state.
type ManagedPath struct {
	Name    string `json:"name"`
	Target  string `json:"target"`
	Kind    string `json:"kind"` // app_data, auth
	Service string `json:"service,omitempty"`
}

// SecretRef names a secret by reference only.
type SecretRef struct {
	Ref     string `json:"ref"`               // e.g. openrouter
	File    string `json:"file,omitempty"`    // preferred: mounted file path
	Env     string `json:"env,omitempty"`     // only when the app requires it
	Service string `json:"service,omitempty"`
}

// Check is a readiness or functional check.
type Check struct {
	Kind         string   `json:"kind"` // http, exec, inference
	Service      string   `json:"service,omitempty"`
	Path         string   `json:"path,omitempty"`
	ExpectStatus int      `json:"expect_status,omitempty"`
	ExpectBody   string   `json:"expect_body,omitempty"`
	Exec         []string `json:"exec,omitempty"`
	Method       string   `json:"method,omitempty"`
	Body         string   `json:"body,omitempty"`
	TimeoutS     int      `json:"timeout_s,omitempty"`
	Description  string   `json:"description,omitempty"`
}

// Teardown says what removal touches.
type Teardown struct {
	VendorManaged bool   `json:"vendor_managed,omitempty"`
	Irreversible  string `json:"irreversible,omitempty"`
}

// Retention defaults on removal.
type Retention struct {
	Outputs string `json:"outputs"`  // keep
	AppData string `json:"app_data"` // keep, delete_on_request
}

// Native describes a native installer or package.
type Native struct {
	Windows *NativeTarget `json:"windows,omitempty"`
	Darwin  *NativeTarget `json:"darwin,omitempty"`
	Linux   *NativeTarget `json:"linux,omitempty"`
}

// NativeTarget is one OS's native delivery.
type NativeTarget struct {
	URL            string          `json:"url,omitempty"`
	SHA256         string          `json:"sha256,omitempty"`
	Signature      *Signature      `json:"signature,omitempty"`
	PackageManager *PackageManager `json:"package_manager,omitempty"`
	Uninstall      string          `json:"uninstall"` // package_manager, vendor, none
	Launch         string          `json:"launch,omitempty"`
	DetectPaths    []string        `json:"detect_paths,omitempty"`
}

// Signature is an OS-verified publisher signature expectation.
type Signature struct {
	Type      string `json:"type"` // authenticode, apple_notarized
	Publisher string `json:"publisher"`
}

// PackageManager is a manifest in a curated package repository.
type PackageManager struct {
	Kind string `json:"kind"` // winget, homebrew_cask, flathub
	ID   string `json:"id"`
}

// Provenance records how the recipe was produced.
type Provenance struct {
	GeneratedBy string `json:"generated_by"` // curated, agent, assessor, user
	Reviewed    bool   `json:"reviewed"`
}

var (
	idRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,62}$`)
	digestRe  = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	hexRe     = regexp.MustCompile(`^[a-f0-9]{64}$`)
	secretish = regexp.MustCompile(`(?i)(sk-[a-z0-9_-]{16,}|sk-or-v1-[a-f0-9]{16,}|ghp_[A-Za-z0-9]{20,}|xox[bp]-[A-Za-z0-9-]{10,}|Bearer\s+[A-Za-z0-9._-]{16,}|AKIA[0-9A-Z]{16})`)
	folderRoles = map[string]string{"app_inbox": "cloud", "app_outbox": "cloud", "public_inbox": "cloud", "exchange": "cloud", "models": "any", "private_inbox": "private", "private_outbox": "private"}
	forbiddenTargets = []string{"/var/run/docker.sock", "/run/docker.sock", "/proc", "/sys", "/dev", "/"}
	knownRoutes = map[string]bool{"chatgpt_plan": true, "claude_plan": true, "openrouter": true, "local": true, "none": true, "google_account": true}
	hardeningOK = map[string]bool{"writable_root": true, "root_user": true, "chown_capability": true, "setuid_capability": true}
)

// Problem is one validation failure.
type Problem struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

func (p Problem) Error() string { return p.Field + ": " + p.Message }

// Validate checks the recipe against the schema and the lab's hard rules.
// It returns all problems found, not only the first.
func (r *Recipe) Validate() []Problem {
	var ps []Problem
	add := func(f, m string, a ...any) { ps = append(ps, Problem{f, fmt.Sprintf(m, a...)}) }
	if r.Schema != SchemaID {
		add("schema", "must be %q", SchemaID)
	}
	if !idRe.MatchString(r.ID) {
		add("id", "must be lowercase letters, digits and dashes")
	}
	if strings.TrimSpace(r.Name) == "" {
		add("name", "required")
	}
	if r.Publisher.Name == "" || !httpsURL(r.Publisher.URL) {
		add("publisher", "name and https url required")
	}
	if len(r.Sources) == 0 {
		add("sources", "at least one primary source is required")
	}
	for i, s := range r.Sources {
		if !httpsURL(s.URL) {
			add(fmt.Sprintf("sources[%d].url", i), "must be https")
		}
	}
	if r.Version == "" {
		add("version", "required")
	}
	switch r.InstallKind {
	case KindContainer, KindNativeInstaller, KindUserPackage, KindWebLink, KindExternalRuntime, KindModelImport:
	default:
		add("install_kind", "unknown kind %q", r.InstallKind)
	}
	if len(r.Profiles) == 0 {
		add("profiles", "at least one of cloud, private")
	}
	for _, p := range r.Profiles {
		if p != "cloud" && p != "private" {
			add("profiles", "unknown profile %q", p)
		}
	}
	if len(r.Platforms) == 0 {
		add("platforms", "required")
	}
	routeIDs := map[string]Route{}
	for i, rt := range r.Routes {
		if !knownRoutes[rt.ID] {
			add(fmt.Sprintf("routes[%d].id", i), "unknown route %q", rt.ID)
		}
		if _, ok := BillingRank[rt.Billing]; !ok {
			add(fmt.Sprintf("routes[%d].billing", i), "unknown billing class %q", rt.Billing)
		}
		if rt.ID == "claude_plan" && !rt.Experimental {
			add(fmt.Sprintf("routes[%d]", i), "claude_plan must be marked experimental (spec v1.1 §3)")
		}
		if rt.ID == "claude_plan" && rt.Billing != "unknown" {
			add(fmt.Sprintf("routes[%d].billing", i), "claude_plan billing must be \"unknown\" (spec v1.1 §3)")
		}
		routeIDs[rt.ID] = rt
	}
	if len(r.Features) == 0 {
		add("features", "at least one feature")
	}
	for i, f := range r.Features {
		if f.ID == "" {
			add(fmt.Sprintf("features[%d].id", i), "required")
		}
		for _, rid := range f.Routes {
			if _, ok := routeIDs[rid]; !ok {
				add(fmt.Sprintf("features[%d].routes", i), "route %q is not declared", rid)
			}
		}
	}
	if contains(r.Profiles, "private") {
		for _, rt := range r.Routes {
			if rt.ID != "local" && rt.ID != "none" {
				for _, f := range r.Features {
					if contains(f.Routes, rt.ID) {
						add("routes", "private profile cannot declare cloud route %q on feature %q", rt.ID, f.ID)
					}
				}
			}
		}
	}
	r.validateContainer(add)
	r.validateNative(add)
	if r.InstallKind == KindWebLink && !httpsURL(r.UI.URL) {
		add("ui.url", "web link requires https url")
	}
	for i, m := range r.Mounts {
		zone, ok := folderRoles[m.Folder]
		if !ok {
			add(fmt.Sprintf("mounts[%d].folder", i), "unknown or non-shareable folder role %q", m.Folder)
		}
		if zone == "private" && !contains(r.Profiles, "private") {
			add(fmt.Sprintf("mounts[%d]", i), "private folders can only be mounted into private-profile apps")
		}
		if zone == "cloud" && contains(r.Profiles, "private") && !contains(r.Profiles, "cloud") {
			add(fmt.Sprintf("mounts[%d]", i), "cloud folders cannot be mounted into private-profile apps")
		}
		if m.Access != "read" && m.Access != "read_write" {
			add(fmt.Sprintf("mounts[%d].access", i), "must be read or read_write")
		}
		if m.Folder == "models" && m.Access != "read" {
			add(fmt.Sprintf("mounts[%d].access", i), "models are mounted read-only")
		}
		if contains(r.Profiles, "private") && zone == "private" && m.Folder == "private_inbox" && m.Access != "read" {
			add(fmt.Sprintf("mounts[%d].access", i), "private inputs are mounted read-only")
		}
		if badTarget(m.Target) {
			add(fmt.Sprintf("mounts[%d].target", i), "target %q is not allowed", m.Target)
		}
	}
	for i, s := range r.Secrets {
		if s.Ref == "" || (s.File == "" && s.Env == "") {
			add(fmt.Sprintf("secrets[%d]", i), "needs ref and file or env")
		}
		if contains(r.Profiles, "private") && !contains(r.Profiles, "cloud") {
			add(fmt.Sprintf("secrets[%d]", i), "private apps receive no cloud credentials")
		}
	}
	// No credential values anywhere in the recipe.
	raw, _ := json.Marshal(r)
	if secretish.Match(raw) {
		add("recipe", "contains what looks like a credential value; recipes may only hold secret references")
	}
	return ps
}

func (r *Recipe) validateContainer(add func(string, string, ...any)) {
	if r.InstallKind != KindContainer {
		return
	}
	if len(r.Services) == 0 {
		add("services", "container recipes need at least one service")
	}
	if len(r.Artifacts) == 0 {
		add("artifacts", "container recipes need image artifacts")
	}
	for i, a := range r.Artifacts {
		if a.Kind != "oci" && a.Kind != "file" {
			add(fmt.Sprintf("artifacts[%d].kind", i), "must be oci or file")
		}
		if a.Kind == "oci" && a.Digest != "" && !digestRe.MatchString(a.Digest) {
			add(fmt.Sprintf("artifacts[%d].digest", i), "must be sha256:<64 hex>")
		}
		if a.Kind == "file" && !hexRe.MatchString(a.SHA256) {
			add(fmt.Sprintf("artifacts[%d].sha256", i), "file artifacts need a pinned sha256")
		}
	}
	names := map[string]bool{}
	for i, s := range r.Services {
		f := fmt.Sprintf("services[%d]", i)
		if !idRe.MatchString(s.Name) {
			add(f+".name", "invalid name")
		}
		names[s.Name] = true
		if s.Artifact < 0 || s.Artifact >= len(r.Artifacts) || r.Artifacts[s.Artifact].Kind != "oci" {
			add(f+".artifact", "must reference an oci artifact")
		}
		for _, e := range s.HardeningExceptions {
			if !hardeningOK[e] {
				add(f+".hardening_exceptions", "exception %q is not permitted", e)
			}
		}
		for k := range s.Env {
			if strings.HasPrefix(strings.ToUpper(k), "DOCKER_") {
				add(f+".env", "DOCKER_* variables are not allowed")
			}
		}
		for _, p := range s.Ports {
			if p.Container <= 0 || p.Container > 65535 {
				add(f+".ports", "invalid port")
			}
		}
		if s.Adapter && (r.Provenance.GeneratedBy != "curated" || contains(r.Profiles, "private")) {
			add(f+".adapter", "only curated cloud recipes may receive the lab adapter")
		}
		if s.ModelTarget != "" && badTarget(s.ModelTarget) {
			add(f+".model_target", "invalid target")
		}
		for _, t := range s.Tmpfs {
			if badTarget(t) {
				add(f+".tmpfs", "invalid tmpfs target %q", t)
			}
		}
	}
	if r.UI.Type == "browser" && (!names[r.UI.Service] || r.UI.Port == 0) {
		add("ui", "browser UI must name a service and port")
	}
	for i, m := range r.ManagedPaths {
		if badTarget(m.Target) || (m.Kind != "app_data" && m.Kind != "auth") {
			add(fmt.Sprintf("managed_paths[%d]", i), "invalid managed path")
		}
	}
}

// validateNative enforces the v1.1 trust-anchor rule: recipes produced by
// an agent or assessor may only install natively when an OS-verified
// publisher signature matching the project or a curated package-manager
// manifest exists.
func (r *Recipe) validateNative(add func(string, string, ...any)) {
	if r.InstallKind != KindNativeInstaller && r.InstallKind != KindUserPackage && r.InstallKind != KindExternalRuntime {
		return
	}
	if r.Native == nil {
		add("native", "required for native install kinds")
		return
	}
	untrustedSource := r.Provenance.GeneratedBy != "curated" || !r.Provenance.Reviewed
	for osName, t := range map[string]*NativeTarget{"windows": r.Native.Windows, "darwin": r.Native.Darwin, "linux": r.Native.Linux} {
		if t == nil {
			continue
		}
		f := "native." + osName
		if t.Uninstall != "package_manager" && t.Uninstall != "vendor" && t.Uninstall != "none" {
			add(f+".uninstall", "must be package_manager, vendor or none")
		}
		if r.InstallKind == KindExternalRuntime {
			continue
		}
		hasPM := t.PackageManager != nil && t.PackageManager.ID != ""
		hasSig := t.Signature != nil && t.Signature.Publisher != ""
		if t.URL != "" {
			if !httpsURL(t.URL) {
				add(f+".url", "must be https")
			}
			if !hexRe.MatchString(t.SHA256) {
				add(f+".sha256", "direct downloads need a pinned sha256")
			}
			if r.Publisher.Domain != "" && !hostUnder(t.URL, r.Publisher.Domain) {
				add(f+".url", "download host is not under the publisher's official domain %q", r.Publisher.Domain)
			}
		}
		if hasSig && t.Signature.Type != "authenticode" && t.Signature.Type != "apple_notarized" {
			add(f+".signature.type", "must be authenticode or apple_notarized")
		}
		if hasPM {
			switch t.PackageManager.Kind {
			case "winget", "homebrew_cask", "flathub":
			default:
				add(f+".package_manager.kind", "must be winget, homebrew_cask or flathub")
			}
		}
		if !hasPM && t.URL == "" {
			add(f, "needs a package manager manifest or a download url")
		}
		if untrustedSource && !hasPM && !hasSig {
			add(f, "agent-generated native installs need an independent trust anchor: an OS-verified publisher signature or a winget/Homebrew/Flathub manifest (spec v1.1 §5)")
		}
	}
}

func badTarget(t string) bool {
	if !strings.HasPrefix(t, "/") || strings.Contains(t, "..") {
		return true
	}
	c := filepath.Clean(t)
	for _, f := range forbiddenTargets {
		if c == f || (f != "/" && strings.HasPrefix(c, f+"/")) {
			return true
		}
	}
	return false
}

func httpsURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Host != ""
}

func hostUnder(raw, domain string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	d := strings.ToLower(domain)
	return h == d || strings.HasSuffix(h, "."+d)
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// Digest returns the canonical sha256 of the recipe JSON.
func (r *Recipe) Digest() string {
	b, _ := json.Marshal(r) // struct field order is stable
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Parse decodes a recipe, rejecting unknown fields.
func Parse(b []byte) (*Recipe, error) {
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	var r Recipe
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("recipe json: %w", err)
	}
	return &r, nil
}

// LoadDir reads every *.json recipe in a directory.
func LoadDir(dir string) (map[string]*Recipe, error) {
	out := map[string]*Recipe{}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		r, err := Parse(b)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		out[r.ID] = r
	}
	return out, nil
}

// Diff returns a readable list of changed top-level fields between two
// recipes, used to show a candidate recipe before approval.
func Diff(a, b *Recipe) []string {
	ma, mb := map[string]json.RawMessage{}, map[string]json.RawMessage{}
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	_ = json.Unmarshal(ja, &ma)
	_ = json.Unmarshal(jb, &mb)
	keys := map[string]bool{}
	for k := range ma {
		keys[k] = true
	}
	for k := range mb {
		keys[k] = true
	}
	var out []string
	for k := range keys {
		if string(ma[k]) != string(mb[k]) {
			switch {
			case ma[k] == nil:
				out = append(out, "+ "+k+": "+string(mb[k]))
			case mb[k] == nil:
				out = append(out, "- "+k)
			default:
				out = append(out, "~ "+k+": "+string(ma[k])+" → "+string(mb[k]))
			}
		}
	}
	sort.Strings(out)
	return out
}
