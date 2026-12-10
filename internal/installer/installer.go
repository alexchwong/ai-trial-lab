// Package installer manages shared web services and reads legacy OpenClaw identities.
package installer

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/redact"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/secrets"
)

//go:embed openclaw.lock.json
var lockJSON []byte

// ConfigEntry is one `config set --batch-json` entry.
type ConfigEntry struct {
	Path  string `json:"path"`
	Value any    `json:"value"`
}

// Lock is the distributed version/digest lock and CLI contract.
type Lock struct {
	Schema    string `json:"schema"`
	Qualified bool   `json:"qualified"`
	Note      string `json:"note"`
	Image     struct {
		Repository string             `json:"repository"`
		Tag        string             `json:"tag"`
		Version    *string            `json:"version"`
		Digests    map[string]*string `json:"digests"`
	} `json:"image"`
	CLIArgv             []string            `json:"cli_argv"`
	GatewayArgv         []string            `json:"gateway_argv"`
	Env                 map[string]string   `json:"env"`
	StateTarget         string              `json:"state_target"`
	GatewayPort         int                 `json:"gateway_port"`
	HealthArgv          []string            `json:"health_argv"`
	VersionArgv         []string            `json:"version_argv"`
	ConfigArgv          []string            `json:"config_argv"`
	InstallerConfig     []ConfigEntry       `json:"installer_config"`
	PersonalConfig      []ConfigEntry       `json:"personal_config"`
	AgentArgv           []string            `json:"agent_argv"`
	ModelPrefix         map[string]string   `json:"model_prefix"`
	LocalProviderConfig []ConfigEntry       `json:"local_provider_config"`
	LoginArgv           map[string][]string `json:"login_argv"`
	LogoutArgv          map[string][]string `json:"logout_argv"`
	Egress              map[string][]string `json:"egress"`
	CredentialEnv       map[string]string   `json:"credential_env"`
	TestTurn            string              `json:"test_turn"`
	TestExpect          string              `json:"test_expect"`

	PrivateInstallerConfig []ConfigEntry `json:"private_installer_config"`
}

// LoadLock parses the embedded lock.
func LoadLock() (*Lock, error) {
	var l Lock
	dec := json.NewDecoder(bytes.NewReader(lockJSON))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&l); err != nil {
		return nil, fmt.Errorf("openclaw lock: %w", err)
	}
	if l.Schema != "atl.openclaw-lock/1" || len(l.CLIArgv) == 0 || len(l.AgentArgv) == 0 ||
		len(l.InstallerConfig) == 0 || len(l.PrivateInstallerConfig) == 0 || len(l.PersonalConfig) == 0 {
		return nil, errors.New("openclaw lock: unsupported or incomplete")
	}
	return &l, nil
}

// Instance names.
const (
	Installer = "installer"
	Personal  = "personal"
	// PrivateInstaller is the dedicated local-only installer identity for
	// private planning, configuration and repair (amendment §3). Its state
	// volume, network and sessions are separate from the Cloud installer's;
	// it never has egress or cloud credentials and reaches only an approved
	// local endpoint over a private link.
	PrivateInstaller = "privinstaller"
)

// Instance is one running OpenClaw.
type Instance struct {
	Name      string `json:"name"`
	Container string `json:"container"`
	Volume    string `json:"volume"`
	Network   string `json:"network"`
}

// InstanceFor returns the canonical engine names of an instance.
func InstanceFor(name string) Instance {
	return Instance{Name: name, Container: sandbox.ContainerName(name, "openclaw"), Volume: "atl_" + name + "_state", Network: sandbox.AppNetwork(name)}
}

// RouteConfig is what an instance needs to use a route. Only the authorised
// credential is injected.
type RouteConfig struct {
	RouteID    string
	Kind       string
	Model      string
	Endpoint   string          // local route
	Credential string          // secret value, injected as env only
	Allow      []sandbox.Allow // egress allowlist for this route
	// Link, for the private installer, is the private local link to the
	// approved local endpoint (no egress proxy is created).
	Link *Link
}

// Link names the provider endpoint a private local link reaches.
type Link struct {
	Provider      string
	ProviderAlias string // the address the consumer uses
	Target        string // the provider's container name (dialled by the relay)
	Port          int
}

// UniqueAlias is an instance's own DNS name on its network (link peers).
func (i Instance) UniqueAlias() string { return "atl-" + i.Name }

// Adapter drives OpenClaw instances through the engine.
type Adapter struct {
	E    engine.Engine
	SB   *sandbox.Sandbox
	Lock *Lock
	// Image is the pinned reference repo@sha256:… recorded at bootstrap.
	Image string
	// EnvDir holds transient owner-only env files.
	EnvDir  string
	Secrets *secrets.Store
	// Infra is the fixed infrastructure lock (search plugin identity and
	// the ordinary installer's search policy).
	Infra *InfraLock
	// SearchEnabled reports the owner's search preference. Search is
	// activated only when it returns true and the plugin was approved.
	SearchEnabled func() bool
	// Search is ATL's search service; SearchImage its approved reference.
	Search      *SearchService
	SearchImage string

	searchApproved atomic.Bool
}

// SetSearchApproved records whether the bootstrap record holds an approved,
// verified search plugin for the ordinary installer.
func (a *Adapter) SetSearchApproved(v bool) { a.searchApproved.Store(v) }

// SearchApproved reports whether the ordinary installer carries the plugin.
func (a *Adapter) SearchApproved() bool { return a.searchApproved.Load() && a.Infra != nil }

func (a *Adapter) searchActive() bool { return a.SearchEnabled != nil && a.SearchEnabled() }

// SearchActive reports whether search policy is active for the ordinary
// installer: approved plugin and the owner's search setting on.
func (a *Adapter) SearchActive() bool { return a.SearchApproved() && a.searchActive() }

// SearchServiceRunning verifies the approved search service is running.
func (a *Adapter) SearchServiceRunning(ctx context.Context) error {
	if a.Search == nil || a.SearchImage == "" {
		return errors.New("the search service has not been set up")
	}
	c, err := a.Search.Observe(ctx, a.SearchImage)
	if err != nil {
		return err
	}
	if !c.Running {
		return errors.New("the search service is stopped")
	}
	return nil
}

// EnsureOptions carries approved setup effects for one Ensure call.
type EnsureOptions struct {
	// PluginStage is a host directory holding the verified plugin archive.
	// It is set only by an approved setup plan, and only for the ordinary
	// installer, and is mounted read-only into the offline worker.
	PluginStage  string
	PersonalPort int
}

const PersonalPort = 40900

// SearchConfig is the exact ordinary-installer configuration in effect for
// the given search state: the base policy with the lock's on/off overlay.
func (a *Adapter) SearchConfig(active bool) []ConfigEntry {
	overlay := a.Infra.InstallerSearchOffConfig
	if active {
		overlay = a.Infra.InstallerSearchConfig
	}
	return mergeConfig(a.Lock.InstallerConfig, overlay)
}

// mergeConfig replaces base entries with overlay entries of the same path
// and appends the rest, so each path is set exactly once.
func mergeConfig(base, overlay []ConfigEntry) []ConfigEntry {
	out := make([]ConfigEntry, 0, len(base)+len(overlay))
	over := map[string]ConfigEntry{}
	for _, o := range overlay {
		over[o.Path] = o
	}
	for _, b := range base {
		if o, ok := over[b.Path]; ok {
			out = append(out, o)
			delete(over, b.Path)
			continue
		}
		out = append(out, b)
	}
	for _, o := range overlay {
		if _, ok := over[o.Path]; ok {
			out = append(out, o)
		}
	}
	return out
}

// ConfigRevision is the canonical digest of every lock-defined OpenClaw
// configuration and search policy, bound into setup approval.
func (a *Adapter) ConfigRevision() string {
	b, _ := json.Marshal([]any{a.Lock.InstallerConfig, a.Lock.PrivateInstallerConfig, a.Lock.PersonalConfig,
		a.Lock.LocalProviderConfig, a.Infra.InstallerSearchConfig, a.Infra.InstallerSearchOffConfig})
	h := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(h[:])
}

// searchPolicy is the exact overlay that must be in effect now.
func (a *Adapter) searchPolicy() []ConfigEntry {
	if a.searchActive() {
		return a.Infra.InstallerSearchConfig
	}
	return a.Infra.InstallerSearchOffConfig
}

func (a *Adapter) expectedEnabled() []string {
	if a.searchActive() {
		return []string{a.Infra.SearchPlugin.ID}
	}
	return []string{}
}

// VerifySearchPlugin checks the plugin installed in a running ordinary
// installer. full also checks OpenClaw's effective plugin inventory.
func (a *Adapter) VerifySearchPlugin(ctx context.Context, containerID string, full bool) (*PluginReport, error) {
	if !a.SearchApproved() {
		return nil, nil
	}
	return a.verifySearchPlugin(ctx, containerID, full, a.searchPolicy())
}

func (a *Adapter) verifySearchPlugin(ctx context.Context, containerID string, full bool, policy []ConfigEntry) (*PluginReport, error) {
	p := &a.Infra.SearchPlugin
	mode, want := "files", []string(nil)
	if full {
		mode, want = "full", a.expectedEnabled()
	}
	timeout := 8 * time.Second
	if full {
		timeout = 70 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, code, err := a.E.Exec(cctx, containerID, p.verifyArgv(mode, policy), nil)
	if err != nil || code != 0 {
		return nil, errors.New("the search plugin could not be verified in the installation assistant")
	}
	r, err := p.checkReport(out, want)
	if err != nil && !full && r != nil && r.Step == "config" {
		// The owner changed the search setting after the installer was last
		// configured: the other approved policy is pending, not drift.
		other := a.Infra.InstallerSearchConfig
		if a.searchActive() {
			other = a.Infra.InstallerSearchOffConfig
		}
		if out2, code2, err2 := a.E.Exec(cctx, containerID, p.verifyArgv(mode, other), nil); err2 == nil && code2 == 0 {
			if _, err3 := p.checkReport(out2, nil); err3 == nil {
				return r, ErrSearchPolicyPending
			}
		}
	}
	return r, err
}

// ErrSearchPolicyPending marks an installer still configured for the other
// approved search state; it is reconfigured on its next use.
var ErrSearchPolicyPending = errors.New("the installation assistant applies the new search setting on its next use")

// ModelID returns the provider/model identifier for a route.
func (a *Adapter) ModelID(kind, model string) string {
	if strings.Contains(model, "/") && kind != "openrouter" {
		return model
	}
	return a.Lock.ModelPrefix[kind] + model
}

// OfflineConfigRole identifies previously created installer maintenance workers.
const OfflineConfigRole = "openclaw-config"

func lastLine(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	return clip(redact.String(strings.TrimSpace(lines[len(lines)-1])), 240)
}

func instanceLabels(inst Instance) map[string]string {
	return map[string]string{engine.LabelManaged: "true", engine.LabelApp: inst.Name, engine.LabelRole: "openclaw"}
}

func hasInstanceLabels(got map[string]string, inst Instance) bool {
	for k, v := range instanceLabels(inst) {
		if got[k] != v {
			return false
		}
	}
	return true
}

// Observe checks ownership and sandbox shape before the caller can reuse or
// remove a named gateway. The returned ID is the observed container, not its alias.
func (a *Adapter) Observe(ctx context.Context, inst Instance) (*engine.Container, error) {
	return a.ObserveImage(ctx, inst, a.Image)
}

// ObserveImage verifies an instance against the caller's recorded image.
func (a *Adapter) ObserveImage(ctx context.Context, inst Instance, image string) (*engine.Container, error) {
	c, err := a.E.ContainerState(ctx, inst.Container)
	if err != nil {
		return nil, err
	}
	if c.ID == "" || c.Name != inst.Container || c.ImageRef != image || !hasInstanceLabels(c.Labels, inst) {
		return nil, errors.New("OpenClaw container identity could not be verified. The container was preserved.")
	}
	violations := engine.Verify(*c, engine.Expect{
		Networks: []string{inst.Network},
		Volumes:  []engine.VolumeMount{{Name: inst.Volume, Target: a.Lock.StateTarget}},
	})
	if len(violations) != 0 {
		return nil, errors.New("OpenClaw container has unexpected mounts, networking or isolation. The container was preserved.")
	}
	return c, nil
}

// Ready checks the running gateway over the same internal CLI as startup.
func (a *Adapter) Ready(ctx context.Context, c *engine.Container) bool {
	if c == nil || !c.Running {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, code, err := a.E.Exec(ctx, c.ID, append(append([]string{}, a.Lock.CLIArgv...), a.Lock.HealthArgv...), nil)
	return err == nil && code == 0
}

func (a *Adapter) Version(ctx context.Context, inst Instance) string {
	out, code, err := a.E.Exec(ctx, inst.Container, append(append([]string{}, a.Lock.CLIArgv...), a.Lock.VersionArgv...), nil)
	if err != nil || code != 0 {
		return "unknown"
	}
	return clip(strings.TrimSpace(string(out)), 80)
}

// TurnResult is one agent turn's outcome.
type TurnResult struct {
	Text     string          `json:"text"`
	Meta     json.RawMessage `json:"meta,omitempty"`
	Duration time.Duration   `json:"duration"`
}

// ErrProtocol marks output that does not match the pinned CLI contract.
var ErrProtocol = errors.New("OpenClaw protocol drift")

// Turn runs one agent turn in the instance's operation-scoped session.
func (a *Adapter) Turn(ctx context.Context, inst Instance, session, model string, timeout time.Duration, message string) (*TurnResult, error) {
	if strings.TrimSpace(session) == "" {
		return nil, errors.New("empty session")
	}
	argv := append([]string{}, a.Lock.CLIArgv...)
	for _, x := range a.Lock.AgentArgv {
		x = strings.ReplaceAll(x, "{session}", session)
		x = strings.ReplaceAll(x, "{model}", model)
		x = strings.ReplaceAll(x, "{timeout}", strconv.Itoa(int(timeout.Seconds())))
		argv = append(argv, x)
	}
	start := time.Now()
	cctx, cancel := context.WithTimeout(ctx, timeout+30*time.Second)
	defer cancel()
	out, code, err := a.E.Exec(cctx, inst.Container, argv, []byte(message))
	if err != nil {
		return nil, err
	}
	res, perr := ParseAgentOutput(out)
	if perr != nil {
		return nil, fmt.Errorf("%w (exit %d): %v: %s", ErrProtocol, code, perr, clip(redact.String(string(out)), 400))
	}
	if code != 0 && res.Text == "" {
		return nil, fmt.Errorf("agent turn failed (exit %d)", code)
	}
	res.Duration = time.Since(start)
	return res, nil
}

// ParseAgentOutput reads the `--json` envelope: reply text at
// result.payloads[].text (gateway) or payloads[].text (--local); failures
// carry ok:false with error.
func ParseAgentOutput(out []byte) (*TurnResult, error) {
	s := strings.TrimSpace(string(out))
	if i := strings.Index(s, "{"); i > 0 {
		s = s[i:] // tolerate leading log lines
	}
	var env struct {
		OK    *bool `json:"ok"`
		Error *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
		Payloads []struct {
			Text string `json:"text"`
		} `json:"payloads"`
		Meta   json.RawMessage `json:"meta"`
		Result *struct {
			Payloads []struct {
				Text string `json:"text"`
			} `json:"payloads"`
			Meta json.RawMessage `json:"meta"`
		} `json:"result"`
	}
	dec := json.NewDecoder(strings.NewReader(s))
	if err := dec.Decode(&env); err != nil {
		return nil, fmt.Errorf("no JSON envelope: %v", err)
	}
	if env.OK != nil && !*env.OK {
		msg := "unknown error"
		if env.Error != nil {
			msg = env.Error.Type + ": " + env.Error.Message
		}
		return nil, fmt.Errorf("agent reported failure: %s", redact.String(msg))
	}
	res := &TurnResult{Meta: env.Meta}
	payloads := env.Payloads
	if env.Result != nil {
		payloads = env.Result.Payloads
		res.Meta = env.Result.Meta
	}
	if len(payloads) == 0 {
		return nil, errors.New("envelope has no payloads")
	}
	var parts []string
	for _, p := range payloads {
		parts = append(parts, p.Text)
	}
	res.Text = strings.Join(parts, "\n")
	return res, nil
}

// Reply is the installer's structured answer.
type Reply struct {
	Type          string          `json:"type"` // proposal, clarification, assessment, candidates
	Proposal      json.RawMessage `json:"proposal,omitempty"`
	Question      string          `json:"question,omitempty"`
	Assessment    *Assessment     `json:"assessment,omitempty"`
	Candidates    []Candidate     `json:"candidates,omitempty"`
	LogoCandidate string          `json:"logo_candidate_url,omitempty"`
	LogoSourceID  string          `json:"logo_source_id,omitempty"`
}

// Assessment explains why the app cannot be installed by the 0.1.0 methods.
type Assessment struct {
	Compatible        string   `json:"compatible"` // yes, partial, no, unknown
	Method            string   `json:"method"`     // e.g. prebuilt_oci, multi_service, source_build, native_desktop, cloud_service
	Supported         bool     `json:"supported"`
	Reason            string   `json:"reason"`
	MissingPrereqs    []string `json:"missing_prerequisites"`
	EvidenceSourceIDs []string `json:"evidence_source_ids"`
}

// Candidate is a plausible official identity found by search.
type Candidate struct {
	Name string `json:"name"`
	URL  string `json:"url"`
	Why  string `json:"why"`
}

var fenceRe = regexp.MustCompile("(?s)```(?:json)?\\s*(\\{.*\\})\\s*```")

// ParseReply extracts exactly one structured reply from the turn text.
func ParseReply(text string) (*Reply, error) {
	body := strings.TrimSpace(text)
	if m := fenceRe.FindStringSubmatch(body); m != nil {
		body = m[1]
	} else if i, j := strings.Index(body, "{"), strings.LastIndex(body, "}"); i >= 0 && j > i {
		body = body[i : j+1]
	}
	dec := json.NewDecoder(strings.NewReader(body))
	dec.DisallowUnknownFields()
	var r Reply
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("reply is not one structured JSON object: %v", err)
	}
	switch r.Type {
	case "proposal":
		if len(r.Proposal) == 0 {
			return nil, errors.New("proposal reply without a proposal")
		}
	case "clarification":
		if strings.TrimSpace(r.Question) == "" {
			return nil, errors.New("clarification reply without a question")
		}
	case "assessment":
		if r.Assessment == nil {
			return nil, errors.New("assessment reply without an assessment")
		}
	case "candidates":
		if len(r.Candidates) == 0 {
			return nil, errors.New("candidates reply without candidates")
		}
	default:
		return nil, fmt.Errorf("unsupported reply type %q", r.Type)
	}
	return &r, nil
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
