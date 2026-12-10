// Package contract implements ATL's four versioned v1 JSON objects (spec
// v1.3 §4): Request, Proposal, Manifest and Verification report, plus the
// typed parameters of each proposal step. It ships Go encoders, strict
// decoders and the machine-readable schemas in schema/.
//
// Decoding rejects invalid UTF-8, duplicate keys, unknown fields, missing
// required fields, unsupported schema versions, malformed enum values and
// negative limits; semantic validation then rejects invalid references,
// cyclic or missing step dependencies and plans outside the 0.1.0 execution
// vocabulary.
package contract

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

//go:embed schema/*.json
var schemaFS embed.FS

// Schema version strings.
const (
	RequestV1      = "atl.request/1"
	RequestV2      = "atl.request/2"
	ProposalV1     = "atl.proposal/1"
	ProposalV2     = "atl.proposal/2"
	ManifestV1     = "atl.manifest/1"
	ManifestV2     = "atl.manifest/2"
	VerificationV1 = "atl.verification/1"
)

// SchemaFile returns a machine-readable schema by name (request, proposal,
// manifest, verification_report, step_params).
func SchemaFile(name string) ([]byte, error) {
	return schemaFS.ReadFile("schema/" + name + ".schema.json")
}

func loadSchema(name string) map[string]any {
	b, err := SchemaFile(name)
	if err != nil {
		panic(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		panic(err)
	}
	return m
}

var (
	requestSchema    = loadSchema("request")
	requestV2Schema  = loadSchema("request_v2")
	proposalSchema   = loadSchema("proposal")
	proposalV2Schema = loadSchema("proposal_v2")
	manifestSchema   = loadSchema("manifest")
	manifestV2Schema = loadSchema("manifest_v2")
	recipeSchema     = loadSchema("recipe")
	reportSchema     = loadSchema("verification_report")
	stepSchemas      = loadSchema("step_params")["$defs"].(map[string]any)
)

// Limits are the enforceable limits of a request or proposal. Null means no
// ceiling was requested for that measure; spend defaults to zero.
type Limits struct {
	MemoryMaxBytes     *int64 `json:"memory_max_bytes"`
	CPUMaxMillis       *int64 `json:"cpu_max_millis"`
	DurationMaxSeconds *int64 `json:"duration_max_seconds"`
	DownloadMaxBytes   *int64 `json:"download_max_bytes"`
	WritableMaxBytes   *int64 `json:"writable_max_bytes"`
	SpendMaxMicros     int64  `json:"spend_max_micros"`
	Currency           string `json:"currency"`
}

// HTTPProbe is an HTTP request/response assertion against a service port.
type HTTPProbe struct {
	Method             string  `json:"method"`
	PortName           string  `json:"port_name"`
	Path               string  `json:"path"`
	ContentType        *string `json:"content_type"`
	Body               *string `json:"body"`
	ExpectStatus       int     `json:"expect_status"`
	ExpectBodyContains *string `json:"expect_body_contains"`
}

// CLIProbe is a sandboxed process exit/output assertion.
type CLIProbe struct {
	Argv                 []string `json:"argv"`
	TimeoutSeconds       int      `json:"timeout_seconds"`
	ExpectExit           int      `json:"expect_exit"`
	ExpectOutputContains *string  `json:"expect_output_contains"`
}

// Check names a feature, a concrete input fixture and the observable
// success condition. Requests may leave the probe null; proposals must
// supply the probe for http and cli checks.
type Check struct {
	ID        string     `json:"id"`
	Feature   string     `json:"feature"`
	Mandatory bool       `json:"mandatory"`
	Kind      string     `json:"kind"`
	Fixture   string     `json:"fixture"`
	Expected  string     `json:"expected"`
	HTTP      *HTTPProbe `json:"http"`
	CLI       *CLIProbe  `json:"cli"`
}

// Target identifies the app: name and/or official URL for install, only the
// server-issued app ID otherwise.
type Target struct {
	Name        *string `json:"name"`
	OfficialURL *string `json:"official_url"`
	AppID       *string `json:"app_id"`
}

// RoutePolicy is the target app's model-route policy.
type RoutePolicy struct {
	RouteID             *string `json:"route_id"`
	RequireKnownBilling bool    `json:"require_known_billing"`
}

// Request is the owner's request for a model-assisted operation.
type Request struct {
	SchemaVersion    string      `json:"schema_version"`
	RequestID        string      `json:"request_id"`
	Action           string      `json:"action"`
	Target           Target      `json:"target"`
	Goal             string      `json:"goal"`
	EnvironmentID    string      `json:"environment_id"`
	InstallerRouteID string      `json:"installer_route_id,omitempty"`
	AppRoutePolicy   RoutePolicy `json:"app_route_policy"`
	ResourceIDs      []string    `json:"resource_ids"`
	Limits           Limits      `json:"limits"`
	Checks           []Check     `json:"checks"`
	Strategy         string      `json:"strategy,omitempty"`
	Recipe           *Recipe     `json:"recipe,omitempty"`
}

// Recipe describes a single service and its observable acceptance check.
type Recipe struct {
	SchemaVersion   string       `json:"schema_version"`
	ID              string       `json:"id"`
	Version         string       `json:"version"`
	Name            string       `json:"name"`
	OfficialURL     string       `json:"official_url"`
	Image           string       `json:"image"`
	Source          string       `json:"source"`
	StoragePath     string       `json:"storage_path"`
	Port            int          `json:"port"`
	Check           Check        `json:"check"`
	Build           *BuildSource `json:"build,omitempty"`
	SharedSearchEnv string       `json:"shared_search_env,omitempty"`
	Env             []RecipeEnv  `json:"env,omitempty"`
}

type RecipeEnv struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type BuildSource struct {
	BuildTimeoutSeconds int64    `json:"build_timeout_seconds,omitempty"`
	URL                 string   `json:"url"`
	ArchiveDigest       string   `json:"archive_digest"`
	Subdirectory        string   `json:"subdirectory"`
	Dockerfile          string   `json:"dockerfile"`
	Target              string   `json:"target"`
	Bases               []string `json:"bases"`
	Destinations        []string `json:"destinations"`
}

type BuildImage struct {
	Selector string `json:"selector"`
	Ref      string `json:"ref"`
}

type BuildPlan struct {
	Strategy          string       `json:"strategy"`
	PlannerID         string       `json:"planner_id,omitempty"`
	OriginalDigest    string       `json:"original_plan_digest,omitempty"`
	InformationDigest string       `json:"information_digest,omitempty"`
	ProxyIP           string       `json:"proxy_ip,omitempty"`
	ProxyContainerID  string       `json:"proxy_container_id,omitempty"`
	SourceReference   string       `json:"source_reference,omitempty"`
	SourceCommit      string       `json:"source_commit,omitempty"`
	Source            BuildSource  `json:"source"`
	Worker            string       `json:"worker"`
	WorkerSnapshotter string       `json:"worker_snapshotter,omitempty"`
	Frontend          string       `json:"frontend"`
	Platform          string       `json:"platform"`
	ContextDigest     string       `json:"context_digest"`
	DefinitionDigest  string       `json:"definition_digest"`
	Images            []BuildImage `json:"images"`
}

func DecodeRecipe(b []byte) (*Recipe, error) {
	var r Recipe
	if err := decodeStrict(b, recipeSchema, &r); err != nil {
		return nil, err
	}
	if !r.Check.Mandatory {
		return nil, fmt.Errorf("recipe requires a mandatory functional assertion")
	}
	switch r.Check.Kind {
	case "http":
		if r.Port == 0 || r.Check.CLI != nil || r.Check.HTTP == nil || r.Check.HTTP.PortName != "http" ||
			r.Check.HTTP.ExpectBodyContains == nil || strings.TrimSpace(*r.Check.HTTP.ExpectBodyContains) == "" {
			return nil, fmt.Errorf("recipe requires an HTTP port and expected response text")
		}
	case "cli":
		check := r.Check.CLI
		if r.Port != 0 || r.Check.HTTP != nil || check == nil || len(check.Argv) == 0 || strings.TrimSpace(check.Argv[0]) == "" ||
			check.ExpectOutputContains == nil || strings.TrimSpace(*check.ExpectOutputContains) == "" {
			return nil, fmt.Errorf("recipe requires an explicit CLI argument array and expected output")
		}
	default:
		return nil, fmt.Errorf("recipe requires an HTTP or CLI assertion")
	}
	if err := CheckHTTPSURL(r.OfficialURL); err != nil {
		return nil, err
	}
	if err := CheckHTTPSURL(r.Source); err != nil {
		return nil, err
	}
	if r.StoragePath != "" && badTarget(r.StoragePath) {
		return nil, fmt.Errorf("recipe storage path is reserved")
	}
	seenEnv := make(map[string]bool, len(r.Env))
	for _, setting := range r.Env {
		if seenEnv[setting.Name] || setting.Name == r.SharedSearchEnv || strings.ContainsAny(setting.Value, "\r\n\x00") {
			return nil, fmt.Errorf("invalid or duplicate recipe environment setting %q", setting.Name)
		}
		seenEnv[setting.Name] = true
	}
	if r.Image == "" && r.Build == nil {
		return nil, fmt.Errorf("recipe requires an image or a pinned source archive")
	}
	if r.Build != nil {
		if err := CheckHTTPSURL(r.Build.URL); err != nil {
			return nil, err
		}
		if r.Build.ArchiveDigest == "" {
			u, err := url.Parse(r.Build.URL)
			if err != nil || u.Host != "github.com" {
				return nil, fmt.Errorf("a standalone public source archive requires its SHA-256 digest")
			}
		}
	}
	return &r, nil
}

// Evidence ties a claim to a retrieved source.
type Evidence struct {
	SourceID    string `json:"source_id"`
	URL         string `json:"url"`
	RetrievedAt string `json:"retrieved_at"`
	Claim       string `json:"claim"`
}

// Artifact is an immutable input: an image by digest, HTTPS bytes by
// digest, or an official repository at an immutable commit.
type Artifact struct {
	ID        string  `json:"id"`
	Kind      string  `json:"kind"`
	Source    string  `json:"source"`
	Digest    *string `json:"digest"`
	Commit    *string `json:"commit"`
	SizeBytes *int64  `json:"size_bytes"`
}

// Step is one action of the execution vocabulary.
type Step struct {
	ID        string          `json:"id"`
	Action    string          `json:"action"`
	Params    json.RawMessage `json:"params"`
	DependsOn []string        `json:"depends_on"`
}

// Grant gives a subject access to a named resource.
type Grant struct {
	ID          string  `json:"id"`
	ResourceID  string  `json:"resource_id"`
	Subject     string  `json:"subject"`
	Mode        string  `json:"mode"`
	Destination *string `json:"destination"`
	Scope       string  `json:"scope"`
}

// Estimates are disclosed before approval; null means unknown.
type Estimates struct {
	DownloadBytes       *int64 `json:"download_bytes"`
	InstalledBytes      *int64 `json:"installed_bytes"`
	WritableBytes       *int64 `json:"writable_bytes"`
	AppCostMicros       *int64 `json:"app_cost_micros"`
	InstallerCostMicros *int64 `json:"installer_cost_micros"`
	Currency            string `json:"currency"`
}

// PersistentData is an app-private named volume.
type PersistentData struct {
	Volume  string `json:"volume"`
	Target  string `json:"target"`
	Purpose string `json:"purpose"`
}

// Retention states what removal keeps.
type Retention struct {
	KeepDataOnRemove bool             `json:"keep_data_on_remove"`
	PersistentData   []PersistentData `json:"persistent_data"`
}

// Recovery states how a failed change is undone.
type Recovery struct {
	Rollback              string  `json:"rollback"`
	IrreversibleMigration bool    `json:"irreversible_migration"`
	BackupResourceID      *string `json:"backup_resource_id"`
}

// ProposalLaunch is the declared launch target; verification must exercise it.
type ProposalLaunch struct {
	Interface string   `json:"interface"` // web, api, cli
	ServiceID string   `json:"service_id"`
	PortName  *string  `json:"port_name"`
	Path      *string  `json:"path"`
	Argv      []string `json:"argv"`
}

// Proposal is an installer plan revision. The supervisor stores its exact
// serialised bytes and their SHA-256 digest; approval binds both.
type Proposal struct {
	SchemaVersion     string         `json:"schema_version"`
	RequestID         string         `json:"request_id"`
	Revision          int            `json:"revision"`
	Evidence          []Evidence     `json:"evidence"`
	ResolvedArtifacts []Artifact     `json:"resolved_artifacts"`
	Steps             []Step         `json:"steps"`
	Grants            []Grant        `json:"grants"`
	Limits            Limits         `json:"limits"`
	Estimates         Estimates      `json:"estimates"`
	Checks            []Check        `json:"checks"`
	Retention         Retention      `json:"retention"`
	Recovery          Recovery       `json:"recovery"`
	Launch            ProposalLaunch `json:"launch"`
	Phase             string         `json:"phase,omitempty"`
	ImageConfigDigest string         `json:"image_config_digest,omitempty"`
	Build             *BuildPlan     `json:"build,omitempty"`
	ArchiveDigest     string         `json:"archive_digest,omitempty"`
}

// Launch says how the owner opens the app.
type Launch struct {
	Kind      string   `json:"kind"`
	ServiceID *string  `json:"service_id"`
	PortName  *string  `json:"port_name"`
	Argv      []string `json:"argv"`
	Target    *string  `json:"target"`
}

// ProviderRoute is the app's route and how it was observed.
type ProviderRoute struct {
	RouteID  *string `json:"route_id"`
	Observed string  `json:"observed"`
}

// Manifest describes an installed or registered app.
type Manifest struct {
	SchemaVersion     string           `json:"schema_version"`
	AppID             string           `json:"app_id"`
	OperationID       *string          `json:"operation_id"`
	Revision          int              `json:"revision"`
	Name              string           `json:"name"`
	ObservedVersion   *string          `json:"observed_version"`
	ManagementKind    string           `json:"management_kind"`
	InterfaceKind     string           `json:"interface_kind"`
	RuntimeIDs        []string         `json:"runtime_ids"`
	Launch            Launch           `json:"launch"`
	Resources         []Grant          `json:"resources"`
	ProviderRoute     ProviderRoute    `json:"provider_route"`
	LifecycleActions  []string         `json:"lifecycle_actions"`
	HealthChecks      []Check          `json:"health_checks"`
	PersistentData    []PersistentData `json:"persistent_data"`
	Recipe            *Recipe          `json:"recipe,omitempty"`
	ArtifactRef       string           `json:"artifact_ref,omitempty"`
	ImageConfigDigest string           `json:"image_config_digest,omitempty"`
	ArchiveDigest     string           `json:"archive_digest,omitempty"`
}

// Observation is one independently observed runtime property.
type Observation struct {
	Subject  string `json:"subject"`
	Property string `json:"property"`
	Expected string `json:"expected"`
	Observed string `json:"observed"`
	At       string `json:"at"`
}

// CheckResult records a check's expected condition, observation and outcome.
type CheckResult struct {
	CheckID     string  `json:"check_id"`
	Mandatory   bool    `json:"mandatory"`
	Expected    string  `json:"expected"`
	Observed    *string `json:"observed"`
	EvidenceRef *string `json:"evidence_ref"`
	Outcome     string  `json:"outcome"`
	At          string  `json:"at"`
}

// Report is a verification report.
type Report struct {
	SchemaVersion string        `json:"schema_version"`
	OperationID   string        `json:"operation_id"`
	Revision      int           `json:"revision"`
	Observations  []Observation `json:"observations"`
	Checks        []CheckResult `json:"checks"`
	Deviations    []string      `json:"deviations"`
	Result        string        `json:"result"`
	Unresolved    []string      `json:"unresolved"`
}

// Overall computes the report result: pass requires at least one mandatory
// check and every mandatory check to pass; a blocked or untested mandatory
// check, or no mandatory check at all, blocks; any failure fails.
func (r *Report) Overall() string {
	res := "pass"
	mandatory := 0
	for _, c := range r.Checks {
		if !c.Mandatory {
			continue
		}
		mandatory++
		switch c.Outcome {
		case "fail":
			return "fail"
		case "blocked", "untested":
			res = "blocked"
		}
	}
	if res == "pass" && (len(r.Unresolved) > 0 || mandatory == 0) {
		res = "blocked"
	}
	return res
}

// decodeStrict runs syntax and schema validation, then decodes into out
// with unknown fields refused.
func decodeStrict(b []byte, schema map[string]any, out any) error {
	if err := checkSyntax(b); err != nil {
		return &ValidationError{Problems: []string{err.Error()}}
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var generic any
	if err := dec.Decode(&generic); err != nil {
		return &ValidationError{Problems: []string{err.Error()}}
	}
	ve := &ValidationError{}
	validate(schema, generic, "", ve)
	if len(ve.Problems) > 0 {
		return ve
	}
	d2 := json.NewDecoder(bytes.NewReader(b))
	d2.DisallowUnknownFields()
	if err := d2.Decode(out); err != nil {
		return &ValidationError{Problems: []string{err.Error()}}
	}
	return nil
}

// DecodeRequest strictly decodes and validates a request.
func DecodeRequest(b []byte) (*Request, error) {
	var r Request
	if err := decodeStrict(b, versionSchema(b, RequestV2, requestSchema, requestV2Schema), &r); err != nil {
		return nil, err
	}
	if r.Recipe != nil {
		raw, _ := json.Marshal(r.Recipe)
		if _, err := DecodeRecipe(raw); err != nil {
			return nil, err
		}
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return &r, nil
}

// DecodeProposal strictly decodes a proposal (schema only; call
// ValidateProposal for references and policy).
func DecodeProposal(b []byte) (*Proposal, error) {
	var p Proposal
	if err := decodeStrict(b, versionSchema(b, ProposalV2, proposalSchema, proposalV2Schema), &p); err != nil {
		return nil, err
	}
	if p.SchemaVersion == ProposalV2 {
		if p.Phase == "build" && (p.Build == nil || p.ImageConfigDigest != "" || p.ArchiveDigest != "" || len(p.Steps)+len(p.Grants)+len(p.ResolvedArtifacts) != 0 || p.Launch.Interface != "" || p.Recovery.Rollback != "") ||
			p.Phase == "runtime" && (p.Build != nil || !digestRe.MatchString(p.ImageConfigDigest) || p.Launch.Interface == "" || p.Recovery.Rollback == "") {
			return nil, fmt.Errorf("proposal contains invalid build or runtime authority")
		}
	}
	return &p, nil
}

// DecodeManifest strictly decodes a manifest.
func DecodeManifest(b []byte) (*Manifest, error) {
	var m Manifest
	if err := decodeStrict(b, versionSchema(b, ManifestV2, manifestSchema, manifestV2Schema), &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func versionSchema(b []byte, version string, v1, v2 map[string]any) map[string]any {
	var header struct {
		Version string `json:"schema_version"`
	}
	if json.Unmarshal(b, &header) == nil && header.Version == version {
		return v2
	}
	return v1
}

// DecodeReport strictly decodes a verification report.
func DecodeReport(b []byte) (*Report, error) {
	var r Report
	if err := decodeStrict(b, reportSchema, &r); err != nil {
		return nil, err
	}
	if r.Overall() != r.Result {
		return nil, &ValidationError{Problems: []string{fmt.Sprintf("/result: %q contradicts the mandatory check outcomes (%q)", r.Result, r.Overall())}}
	}
	return &r, nil
}

// DecodeParams strictly decodes a step's params for its action.
func DecodeParams(action string, raw json.RawMessage, out any) error {
	s, ok := stepSchemas[action].(map[string]any)
	if !ok {
		return &ValidationError{Problems: []string{"unsupported action " + action}}
	}
	return decodeStrict(raw, s, out)
}

// Encode serialises v canonically (struct field order, no HTML escaping, no
// trailing newline). Encode output is what the supervisor stores and digests.
func Encode(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(normalise(v)); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// Digest returns "sha256:<hex>" of b.
func Digest(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

// normalise turns nil slices into empty arrays so encoded documents always
// carry the required array fields.
func normalise(v any) any {
	switch x := v.(type) {
	case *Proposal:
		c := *x
		fixProposal(&c)
		if c.SchemaVersion == ProposalV2 && c.Phase == "build" {
			return struct {
				*Proposal
				Launch   *ProposalLaunch `json:"launch,omitempty"`
				Recovery *Recovery       `json:"recovery,omitempty"`
			}{Proposal: &c}
		}
		return &c
	case *Manifest:
		c := *x
		if c.RuntimeIDs == nil {
			c.RuntimeIDs = []string{}
		}
		if c.Resources == nil {
			c.Resources = []Grant{}
		}
		if c.LifecycleActions == nil {
			c.LifecycleActions = []string{}
		}
		if c.HealthChecks == nil {
			c.HealthChecks = []Check{}
		}
		if c.PersistentData == nil {
			c.PersistentData = []PersistentData{}
		}
		return &c
	case *Report:
		c := *x
		if c.Observations == nil {
			c.Observations = []Observation{}
		}
		if c.Checks == nil {
			c.Checks = []CheckResult{}
		}
		if c.Deviations == nil {
			c.Deviations = []string{}
		}
		if c.Unresolved == nil {
			c.Unresolved = []string{}
		}
		return &c
	case *Request:
		c := *x
		if c.ResourceIDs == nil {
			c.ResourceIDs = []string{}
		}
		if c.Checks == nil {
			c.Checks = []Check{}
		}
		return &c
	}
	return v
}

func fixProposal(c *Proposal) {
	if c.Evidence == nil {
		c.Evidence = []Evidence{}
	}
	if c.ResolvedArtifacts == nil {
		c.ResolvedArtifacts = []Artifact{}
	}
	if c.Steps == nil {
		c.Steps = []Step{}
	}
	steps := make([]Step, len(c.Steps))
	for i, s := range c.Steps {
		if s.DependsOn == nil {
			s.DependsOn = []string{}
		}
		steps[i] = s
	}
	c.Steps = steps
	if c.Grants == nil {
		c.Grants = []Grant{}
	}
	if c.Checks == nil {
		c.Checks = []Check{}
	}
	if c.Retention.PersistentData == nil {
		c.Retention.PersistentData = []PersistentData{}
	}
}
