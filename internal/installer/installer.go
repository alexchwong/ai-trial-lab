// Package installer bootstraps and drives OpenClaw (spec v1.3 §2.2, §3, §8).
// ATL runs two separate OpenClaw instances from the official image pinned by
// digest: the installer, which researches and proposes plans, and the
// owner's personal instance. Each has its own network, state volume,
// credentials and egress allowlist. The installer is driven turn by turn
// through the documented agent CLI with JSON output; it never receives
// engine access, host tools or personal data.
package installer

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/redact"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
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
	EnvDir string
}

// ModelID returns the provider/model identifier for a route.
func (a *Adapter) ModelID(kind, model string) string {
	if strings.Contains(model, "/") && kind != "openrouter" {
		return model
	}
	return a.Lock.ModelPrefix[kind] + model
}

// Ensure (re)creates an instance with exactly the given route's credential
// and egress. A nil route creates it with no model access at all.
func (a *Adapter) Ensure(ctx context.Context, inst Instance, rc *RouteConfig, op string) error {
	if a.Image == "" {
		return errors.New("OpenClaw is not bootstrapped")
	}
	cfg, err := a.Lock.instanceConfig(inst.Name)
	if err != nil {
		return err
	}
	if rc != nil {
		if inst.Name == PrivateInstaller && (rc.Credential != "" || len(rc.Allow) > 0) {
			return errors.New("the private installer cannot hold cloud credentials or egress")
		}
		if inst.Name != PrivateInstaller && rc.Link != nil {
			return errors.New("only the private installer reaches a local endpoint over a private link")
		}
	}
	existing, err := a.Observe(ctx, inst)
	if err != nil && !errors.Is(err, engine.ErrNotFound) {
		return err
	}
	lbl := instanceLabels(inst)
	vol, err := a.E.InspectVolume(ctx, inst.Volume)
	if errors.Is(err, engine.ErrNotFound) && existing == nil {
		if err = a.E.EnsureVolume(ctx, inst.Volume, lbl); err != nil {
			return err
		}
		vol, err = a.E.InspectVolume(ctx, inst.Volume)
	}
	if err != nil {
		return err
	}
	if vol.Name != inst.Volume || vol.CreatedAt == "" || !hasInstanceLabels(vol.Labels, inst) {
		return errors.New("OpenClaw state volume ownership could not be verified. The volume was preserved.")
	}
	users, _, err := a.E.R.Run(ctx, nil, "ps", "-aq", "--no-trunc", "--filter", "volume="+inst.Volume)
	if err != nil {
		return err
	}
	for _, id := range strings.Fields(string(users)) {
		if existing == nil || id != existing.ID {
			return errors.New("another container uses the OpenClaw state volume. The volume was preserved.")
		}
	}
	if existing != nil {
		if existing.Running {
			if err := a.E.Stop(ctx, existing.ID); err != nil {
				return err
			}
		}
		if err := a.E.Remove(ctx, existing.ID); err != nil {
			return err
		}
	}
	if err := a.SB.EnsureAppNetwork(ctx, inst.Name); err != nil {
		return err
	}
	env := map[string]string{}
	for k, v := range a.Lock.Env {
		env[k] = v
	}
	if rc != nil && rc.Kind == "local" {
		for _, c := range a.Lock.LocalProviderConfig {
			v := c.Value
			if s, ok := v.(string); ok {
				v = strings.ReplaceAll(s, "{endpoint}", rc.Endpoint)
			}
			cfg = append(cfg, ConfigEntry{Path: c.Path, Value: v})
		}
	}
	if err := a.configureOffline(ctx, inst, env, cfg); err != nil {
		return err
	}
	if inst.Name != Personal {
		env["OPENCLAW_GATEWAY_TOKEN"] = rand.Text()
	}
	var allow []sandbox.Allow
	if rc != nil {
		if k := a.Lock.CredentialEnv[rc.Kind]; k != "" && rc.Credential != "" {
			env[k] = rc.Credential
		}
		allow = rc.Allow
		if len(allow) > 0 {
			for k, v := range sandbox.ProxyEnv() {
				env[k] = v
			}
		}
	}
	if err := a.SB.EnsureEgress(ctx, inst.Name, op, allow); err != nil {
		return err
	}
	_ = a.SB.RemoveAuxiliaryRole(ctx, inst.Name, "link")
	if rc != nil && rc.Link != nil {
		if err := a.SB.EnsureLink(ctx, inst.Name, inst.UniqueAlias(), rc.Link.Provider, rc.Link.ProviderAlias, rc.Link.Target, rc.Link.Port, op); err != nil {
			return err
		}
	}
	spec := &engine.Spec{Name: inst.Container, Image: a.Image, Argv: a.Lock.GatewayArgv, Env: env, Network: inst.Network,
		Aliases: []string{"openclaw", inst.UniqueAlias()}, Volumes: []engine.VolumeMount{{Name: inst.Volume, Target: a.Lock.StateTarget}},
		MemoryBytes: 2 << 30, PidsLimit: 512, TmpfsBytes: 512 << 20, Labels: lbl}
	id, err := a.E.Create(ctx, spec, a.EnvDir+"/"+inst.Name+".env")
	if err != nil {
		return err
	}
	if err := a.E.Start(ctx, id); err != nil {
		return err
	}
	return a.waitHealthy(ctx, id)
}

func (l *Lock) instanceConfig(name string) ([]ConfigEntry, error) {
	var cfg []ConfigEntry
	switch name {
	case Installer:
		cfg = l.InstallerConfig
	case PrivateInstaller:
		cfg = l.PrivateInstallerConfig
	case Personal:
		cfg = l.PersonalConfig
	default:
		return nil, fmt.Errorf("unknown OpenClaw instance %q", name)
	}
	return append([]ConfigEntry(nil), cfg...), nil
}

func (a *Adapter) configureOffline(ctx context.Context, inst Instance, env map[string]string, cfg []ConfigEntry) error {
	batch, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("encode OpenClaw configuration: %w", err)
	}
	labels := instanceLabels(inst)
	labels[engine.LabelRole] = "openclaw-config"
	spec := &engine.Spec{
		Name: inst.Container + "_config", Image: a.Image, Env: env, Network: "none",
		Volumes:     []engine.VolumeMount{{Name: inst.Volume, Target: a.Lock.StateTarget}},
		MemoryBytes: 2 << 30, PidsLimit: 512, TmpfsBytes: 512 << 20, Labels: labels,
	}
	for _, step := range []struct {
		name string
		args []string
	}{
		{"apply", append(append([]string{}, a.Lock.ConfigArgv...), string(batch))},
		{"validate", []string{"config", "validate", "--json"}},
	} {
		spec.Argv = append(append([]string{}, a.Lock.CLIArgv...), step.args...)
		configCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		output, code, err := a.E.RunOfflineOnce(configCtx, spec, a.EnvDir+"/"+inst.Name+"-config.env")
		cancel()
		if err != nil {
			return fmt.Errorf("could not %s the %s configuration in an offline container", step.name, inst.Name)
		}
		if code != 0 {
			diagnostic := strings.ToLower(string(output))
			if strings.Contains(diagnostic, "eacces") || strings.Contains(diagnostic, "permission denied") ||
				strings.Contains(diagnostic, "read-only file system") || strings.Contains(diagnostic, "unable to create fallback openclaw temp dir") {
				return fmt.Errorf("OpenClaw could not write to its state or temporary directory for %s. The state volume was preserved", inst.Name)
			}
			return fmt.Errorf("OpenClaw could not %s the %s configuration (exit %d)", step.name, inst.Name, code)
		}
	}
	return nil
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

// StartupError carries an allowlisted diagnosis. Raw container logs, gateway
// output and config values never cross this boundary.
type StartupError struct {
	Reason string
	Detail string
}

func (e *StartupError) Error() string { return e.Reason }

func (a *Adapter) waitHealthy(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	last := "no successful health response"
	for ctx.Err() == nil {
		if err := a.runningForHealth(ctx, id); err != nil {
			return err
		}
		probeCtx, cancelProbe := context.WithTimeout(ctx, 8*time.Second)
		_, code, err := a.E.Exec(probeCtx, id, append(append([]string{}, a.Lock.CLIArgv...), a.Lock.HealthArgv...), nil)
		cancelProbe()
		if ctx.Err() != nil {
			break
		}
		if err := a.runningForHealth(ctx, id); err != nil {
			return err
		}
		if err == nil && code == 0 {
			return nil
		}
		last = fmt.Sprintf("gateway health check returned exit %d", code)
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
	return &StartupError{
		Reason: "The installation assistant did not become healthy before setup timed out.",
		Detail: a.startupDetail(id, last),
	}
}

func (a *Adapter) startupDetail(id, diagnosis string) string {
	return fmt.Sprintf("OpenClaw gateway health · image %s · container %s · %s", a.Image, id, diagnosis)
}

func (a *Adapter) runningForHealth(ctx context.Context, id string) error {
	inspectCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	c, err := a.E.ContainerState(inspectCtx, id)
	if err != nil {
		return &StartupError{
			Reason: "AI Trial Lab could not verify that the installation assistant was running.",
			Detail: a.startupDetail(id, "container could not be inspected"),
		}
	}
	if c.Running {
		return nil
	}

	logCtx, cancelLogs := context.WithTimeout(ctx, 4*time.Second)
	defer cancelLogs()
	logs, _ := a.E.Logs(logCtx, id, 12)
	reason := "The installation assistant stopped before it became healthy."
	diagnosis := "no recognized startup error"
	switch {
	case c.OOMKilled:
		reason = "The installation assistant ran out of memory during startup."
		diagnosis = "engine reported an out-of-memory kill"
	case strings.Contains(strings.ToLower(logs), "missing config"):
		reason = "The installation assistant stopped because its configuration is missing."
		diagnosis = "OpenClaw reported missing gateway configuration"
	case strings.Contains(strings.ToLower(logs), "unable to create fallback openclaw temp dir"),
		strings.Contains(strings.ToLower(logs), "permission denied"):
		reason = "The installation assistant could not write to its state or temporary directory."
		diagnosis = "OpenClaw reported a state or temporary directory permission error"
	}
	return &StartupError{
		Reason: reason,
		Detail: a.startupDetail(id, fmt.Sprintf("container %s · exit %d · %s", c.State, c.ExitCode, diagnosis)),
	}
}

// Version reports the running instance's self-reported version.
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

// Interactive runs a sign-in or sign-out argv for a route kind and returns
// its redacted output (device code or URL for the owner to open).
func (a *Adapter) Interactive(ctx context.Context, inst Instance, argv []string) (string, int, error) {
	if len(argv) == 0 {
		return "", -1, errors.New("this route has no supported sign-in command in the pinned OpenClaw lock")
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	out, code, err := a.E.Exec(cctx, inst.Container, append(append([]string{}, a.Lock.CLIArgv...), argv...), nil)
	return redact.String(string(out)), code, err
}

// InteractiveStream runs a sign-in argv like Interactive, but delivers each
// output line (stdout and stderr, both drained, raw and unredacted) to
// onLine while the command runs, so instructions can be shown before it
// finishes. The caller must sanitise lines before showing or keeping them.
// Without a streaming runner it falls back to Interactive (lines then
// arrive only at the end). The returned text is redacted and bounded.
func (a *Adapter) InteractiveStream(ctx context.Context, inst Instance, argv []string, onLine func(line string)) (string, int, error) {
	if len(argv) == 0 {
		return "", -1, errors.New("this route has no supported sign-in command in the pinned OpenClaw lock")
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	stdout, stderr, wait, err := a.E.ExecOutput(cctx, inst.Container, append(append([]string{}, a.Lock.CLIArgv...), argv...))
	if errors.Is(err, engine.ErrNoOutputStream) {
		text, code, err := a.Interactive(ctx, inst, argv)
		for _, ln := range strings.Split(text, "\n") {
			onLine(ln)
		}
		return text, code, err
	}
	if err != nil {
		return "", -1, err
	}
	var mu sync.Mutex
	var kept strings.Builder
	var wg sync.WaitGroup
	for _, r := range []io.Reader{stdout, stderr} {
		wg.Add(1)
		go func(r io.Reader) {
			defer wg.Done()
			drainLines(r, 4096, func(line string) {
				mu.Lock()
				if kept.Len() < 64<<10 {
					kept.WriteString(line + "\n")
				}
				mu.Unlock()
				onLine(line)
			})
		}(r)
	}
	wg.Wait()
	code, werr := wait()
	return redact.String(kept.String()), code, werr
}

// drainLines reads r to EOF, calling fn for each line (lines longer than max
// bytes are truncated, never left unread).
func drainLines(r io.Reader, max int, fn func(string)) {
	br := bufio.NewReaderSize(r, max)
	var cur []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if len(cur) < max {
			room := max - len(cur)
			if len(chunk) < room {
				room = len(chunk)
			}
			cur = append(cur, chunk[:room]...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if len(cur) > 0 || err == nil {
			fn(strings.TrimRight(string(cur), "\r\n"))
		}
		cur = cur[:0]
		if err != nil {
			return
		}
	}
}

// Reply is the installer's structured answer.
type Reply struct {
	Type       string          `json:"type"` // proposal, clarification, assessment, candidates
	Proposal   json.RawMessage `json:"proposal,omitempty"`
	Question   string          `json:"question,omitempty"`
	Assessment *Assessment     `json:"assessment,omitempty"`
	Candidates []Candidate     `json:"candidates,omitempty"`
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
