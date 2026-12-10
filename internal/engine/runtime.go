package engine

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/redact"
)

// Label keys on every engine object ATL creates. Reconciliation and removal
// act only on objects carrying LabelManaged and the matching app label.
const (
	LabelManaged   = "atl.managed"
	LabelApp       = "atl.app"
	LabelOperation = "atl.operation"
	LabelStep      = "atl.step"
	LabelRole      = "atl.role"
	// LabelProvider marks a private link relay with the provider app it reaches.
	LabelProvider = "atl.provider"
)

var nameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

// Bind is a host bind mount derived from the resource registry. Callers
// never pass arbitrary host paths: the supervisor resolves resource IDs.
type Bind struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only"`
}

// VolumeMount is a named volume owned by the app.
type VolumeMount struct {
	Name     string `json:"name"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only"`
	// Identity is the observed generation (VolumeInfo.Identity) recorded
	// when ATL created or first attached the volume; empty for records made
	// before the amendment.
	Identity string `json:"identity,omitempty"`
}

// Device is a host device node mapped into a container.
type Device struct {
	Path     string `json:"path"`
	GroupGID int    `json:"group_gid"`
}

// Publish publishes a container port on host loopback.
type Publish struct {
	HostPort      int `json:"host_port"`
	ContainerPort int `json:"container_port"`
}

// TmpfsMount is a bounded, non-executable memory mount owned by uid:gid.
type TmpfsMount struct {
	Target string `json:"target"`
	Bytes  int64  `json:"bytes"`
	UID    int    `json:"uid"`
	GID    int    `json:"gid"`
}

var userRe = regexp.MustCompile(`^[1-9][0-9]{0,9}:[1-9][0-9]{0,9}$`)

// Spec is a fully typed, hardened container specification. Nothing in it
// can express privileged mode, host namespaces, engine sockets, added
// capabilities, arbitrary host mounts or host command strings.
type Spec struct {
	Name           string              `json:"name"`
	Image          string              `json:"image"` // repo@sha256:… or a local ATL image
	Argv           []string            `json:"argv"`  // replaces CMD; entrypoint unchanged
	Env            map[string]string   `json:"-"`     // written to an owner-only env file
	EnvNames       []string            `json:"env_names"`
	Network        string              `json:"network"`
	Aliases        []string            `json:"aliases"`
	ExtraNetworks  []string            `json:"extra_networks"`
	ExtraAliases   map[string][]string `json:"extra_aliases,omitempty"`
	Binds          []Bind              `json:"binds"`
	Volumes        []VolumeMount       `json:"volumes"`
	Devices        []Device            `json:"devices"`
	Publish        []Publish           `json:"publish"`
	BuildWorker    bool                `json:"build_worker,omitempty"`
	WorkerAppArmor bool                `json:"worker_apparmor,omitempty"`
	MemoryBytes    int64               `json:"memory_bytes"`
	CPUMillis      int64               `json:"cpu_millis"`
	PidsLimit      int64               `json:"pids_limit"`
	TmpfsBytes     int64               `json:"tmpfs_bytes"`
	// User runs the container as a fixed numeric uid:gid (never root).
	User        string `json:"user,omitempty"`
	Interactive bool   `json:"interactive,omitempty"`
	// Tmpfs adds narrowly scoped writable memory mounts besides /tmp.
	Tmpfs        []TmpfsMount      `json:"tmpfs,omitempty"`
	WritableRoot bool              `json:"writable_root"` // only for the disposable build container
	Labels       map[string]string `json:"labels"`
}

// Validate rejects malformed specs before any engine call.
func (s *Spec) Validate() error {
	if s.BuildWorker {
		if err := validateWorkerSpec(s); err != nil {
			return err
		}
	} else if s.WorkerAppArmor || s.Labels[LabelRole] == BuildWorkerRole {
		return errors.New("worker permissions require the fixed worker profile")
	}
	if !nameRe.MatchString(s.Name) {
		return fmt.Errorf("invalid container name %q", s.Name)
	}
	if s.Image == "" || strings.ContainsAny(s.Image, " \n") {
		return errors.New("invalid image reference")
	}
	if !strings.Contains(s.Image, "@sha256:") && !strings.HasPrefix(s.Image, "atl/") && !strings.HasPrefix(s.Image, "sha256:") {
		return fmt.Errorf("image %q is not pinned by digest", s.Image)
	}
	if s.Labels[LabelManaged] != "true" || s.Labels[LabelApp] == "" || s.Labels[LabelRole] == "" {
		return errors.New("container labels must identify the managed app and role")
	}
	if s.Network == "" || s.Network == "host" || s.Network == "bridge" || strings.HasPrefix(s.Network, "container:") {
		return fmt.Errorf("network %q is not an ATL network", s.Network)
	}
	networks := append([]string{s.Network}, s.ExtraNetworks...)
	if s.Network == "none" && len(networks) == 1 && len(s.Aliases) == 0 && len(s.Publish) == 0 {
		networks = nil
	}
	for _, n := range networks {
		if !strings.HasPrefix(n, "atl_") {
			return fmt.Errorf("network %q is not an ATL network", n)
		}
	}
	seen := map[string]bool{}
	for _, b := range s.Binds {
		if !filepath.IsAbs(b.Source) || filepath.Clean(b.Source) != b.Source || b.Source == "/" {
			return fmt.Errorf("bind source %q is not a clean absolute path", b.Source)
		}
		if strings.HasSuffix(b.Source, "docker.sock") || strings.Contains(b.Source, "/run/docker") || strings.HasPrefix(b.Source, "/var/run") {
			return errors.New("engine sockets are never mounted")
		}
		if err := checkTarget(b.Target, seen); err != nil {
			return err
		}
	}
	for _, v := range s.Volumes {
		if !nameRe.MatchString(v.Name) || !strings.HasPrefix(v.Name, "atl_") {
			return fmt.Errorf("volume %q is not an ATL volume", v.Name)
		}
		if v.Name == LabOwnerVolume {
			return errors.New("the lab ownership marker is never mounted")
		}
		if err := checkTarget(v.Target, seen); err != nil {
			return err
		}
	}
	if s.User != "" && !userRe.MatchString(s.User) {
		return fmt.Errorf("user %q is not a fixed non-root uid:gid", s.User)
	}
	for _, t := range s.Tmpfs {
		if t.Target == "/tmp" || t.Bytes <= 0 || t.Bytes > 256<<20 || t.UID <= 0 || t.GID <= 0 {
			return fmt.Errorf("tmpfs %q is not a bounded non-root mount", t.Target)
		}
		if err := checkTarget(t.Target, seen); err != nil {
			return err
		}
	}
	for _, d := range s.Devices {
		if !strings.HasPrefix(d.Path, "/dev/dri/") && d.Path != "/dev/kfd" {
			return fmt.Errorf("device %q is outside the GPU allowlist", d.Path)
		}
	}
	for _, p := range s.Publish {
		if p.HostPort < 0 || p.HostPort > 65535 || p.ContainerPort <= 0 || p.ContainerPort > 65535 ||
			p.HostPort == 0 && s.Labels[LabelRole] != "shared-publish" {
			return errors.New("invalid published port")
		}
	}
	for k := range s.Env {
		if !regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`).MatchString(k) {
			return fmt.Errorf("invalid environment name %q", k)
		}
	}
	return nil
}

func checkTarget(t string, seen map[string]bool) error {
	if !filepath.IsAbs(t) || filepath.Clean(t) != t || t == "/" {
		return fmt.Errorf("mount target %q is not a clean absolute path", t)
	}
	if seen[t] {
		return fmt.Errorf("duplicate mount target %q", t)
	}
	seen[t] = true
	return nil
}

const (
	containerLogDriver   = "json-file"
	containerLogMaxSize  = "10m"
	containerLogMaxFiles = "3"
)

// CreateArgs converts a validated spec into `docker create` arguments. envFile
// is an owner-only file holding the environment (values never appear in argv).
func CreateArgs(s *Spec, envFile string) ([]string, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	a := []string{"create", "--name", s.Name,
		"--network", s.Network, "--restart", "no", "--init",
		"--log-driver", containerLogDriver, "--log-opt", "max-size=" + containerLogMaxSize,
		"--log-opt", "max-file=" + containerLogMaxFiles}
	a = append(a, "--cap-drop", "ALL")
	if s.BuildWorker {
		for _, capability := range workerCapabilities {
			a = append(a, "--cap-add", capability)
		}
		a = append(a, "--security-opt", "seccomp=unconfined", "--security-opt", "systempaths=unconfined")
		if s.WorkerAppArmor {
			a = append(a, "--security-opt", "apparmor=unconfined")
		}
	} else {
		a = append(a, "--security-opt", "no-new-privileges:true")
	}
	if !s.WritableRoot {
		a = append(a, "--read-only")
	}
	if s.Interactive {
		a = append(a, "--interactive")
	}
	tmp := s.TmpfsBytes
	if tmp <= 0 {
		tmp = 256 << 20
	}
	a = append(a, "--tmpfs", fmt.Sprintf("/tmp:rw,nosuid,nodev,size=%d", tmp))
	for _, t := range s.Tmpfs {
		a = append(a, "--tmpfs", fmt.Sprintf("%s:rw,nosuid,nodev,noexec,uid=%d,gid=%d,mode=0700,size=%d", t.Target, t.UID, t.GID, t.Bytes))
	}
	if s.User != "" {
		a = append(a, "--user", s.User)
	}
	for _, al := range s.Aliases {
		a = append(a, "--network-alias", al)
	}
	pids := s.PidsLimit
	if pids <= 0 {
		pids = 512
	}
	a = append(a, "--pids-limit", strconv.FormatInt(pids, 10))
	if s.MemoryBytes > 0 {
		a = append(a, "--memory", strconv.FormatInt(s.MemoryBytes, 10), "--memory-swap", strconv.FormatInt(s.MemoryBytes, 10))
	}
	if s.CPUMillis > 0 {
		a = append(a, "--cpus", strconv.FormatFloat(float64(s.CPUMillis)/1000, 'f', 3, 64))
	}
	for _, b := range s.Binds {
		m := "type=bind,source=" + b.Source + ",target=" + b.Target + ",bind-propagation=rprivate"
		if b.ReadOnly {
			m += ",readonly"
		}
		if strings.Contains(b.Source, ",") || strings.Contains(b.Target, ",") {
			return nil, errors.New("mount paths may not contain commas")
		}
		a = append(a, "--mount", m)
	}
	for _, v := range s.Volumes {
		m := "type=volume,source=" + v.Name + ",target=" + v.Target
		if v.ReadOnly {
			m += ",readonly"
		}
		a = append(a, "--mount", m)
	}
	gids := map[int]bool{}
	for _, d := range s.Devices {
		a = append(a, "--device", d.Path+":"+d.Path+":rw")
		if d.GroupGID > 0 && !gids[d.GroupGID] {
			gids[d.GroupGID] = true
			a = append(a, "--group-add", strconv.Itoa(d.GroupGID))
		}
	}
	for _, p := range s.Publish {
		a = append(a, "--publish", fmt.Sprintf("127.0.0.1:%d:%d/tcp", p.HostPort, p.ContainerPort))
	}
	if envFile != "" {
		a = append(a, "--env-file", envFile)
	}
	keys := make([]string, 0, len(s.Labels))
	for k := range s.Labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		a = append(a, "--label", k+"="+s.Labels[k])
	}
	a = append(a, s.Image)
	a = append(a, s.Argv...)
	return a, nil
}

// WriteEnvFile writes env to an owner-only file in docker's env-file format.
// Values containing newlines are refused because the format cannot carry them.
func WriteEnvFile(path string, env map[string]string) error {
	content, err := encodeEnvFile(env)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(content)
	if err = errors.Join(err, f.Close()); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}

func encodeEnvFile(env map[string]string) (string, error) {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		if strings.ContainsAny(env[k], "\r\n") {
			return "", fmt.Errorf("environment value for %s contains a newline", k)
		}
		b.WriteString(k + "=" + env[k] + "\n")
	}
	return b.String(), nil
}

// Create creates a container from a spec and returns its ID.
func (e Engine) Create(ctx context.Context, s *Spec, envFile string) (created string, result error) {
	var receipt ObjectPlanReceipt
	var shape containerOwnershipSpec
	if e.Ownership != nil {
		if _, err := e.ContainerState(ctx, s.Name); !errors.Is(err, ErrNotFound) {
			if err == nil {
				return "", errors.New("container name already exists; preserved")
			}
			return "", err
		}
		var err error
		shape, err = e.expectedContainerOwnership(ctx, s)
		if err != nil {
			return "", err
		}
		record, labels, err := e.planObject(ctx, "container", s.Name, s.Labels, shape)
		if err != nil {
			return "", err
		}
		copy := *s
		copy.Labels = labels
		s, receipt = &copy, record
	}
	if len(s.Env) > 0 {
		if envFile == "" {
			return "", errors.New("an env file path is required for environment values")
		}
		if e.LocalFiles != nil {
			content, err := encodeEnvFile(s.Env)
			if err != nil {
				return "", err
			}
			owner := s.Labels[LabelOperation]
			if owner == "" {
				owner = s.Name
			}
			stage, err := e.LocalFiles.CreateLocalTemporary(filepath.Dir(envFile), ".engine-env-", "engine_env", owner)
			if err != nil {
				return "", fmt.Errorf("%w: environment file intent: %v", ErrOwnershipJournal, err)
			}
			defer func() {
				if err := stage.Remove(); err != nil {
					result = errors.Join(result, fmt.Errorf("%w: environment file cleanup: %v", ErrOwnershipJournal, err))
				}
			}()
			_, err = stage.File.WriteString(content)
			if err = errors.Join(err, stage.File.Close()); err != nil {
				return "", err
			}
			envFile = stage.Path
		} else {
			if err := WriteEnvFile(envFile, s.Env); err != nil {
				return "", err
			}
			defer os.Remove(envFile)
		}
	} else {
		envFile = ""
	}
	args, err := CreateArgs(s, envFile)
	if err != nil {
		return "", err
	}
	out, _, err := e.R.Run(ctx, nil, args...)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(out))
	if id == "" {
		return "", errors.New("container create returned no ID")
	}
	observed, err := e.Inspect(ctx, id)
	if err != nil {
		return id, fmt.Errorf("verify container logging: %w", err)
	}
	if len(observed) != 1 || observed[0].ID != id || !observed[0].HasBoundedLogs() {
		return id, errors.New("created container does not have the expected logging policy")
	}
	for _, n := range s.ExtraNetworks {
		if err := e.NetworkConnect(ctx, n, id, s.ExtraAliases[n]...); err != nil {
			return id, err
		}
	}
	if e.Ownership != nil {
		if observed[0].Labels[LabelLab] != receipt.LabID || observed[0].Labels[LabelStep] != s.Labels[LabelStep] {
			return id, fmt.Errorf("%w: the created container has different ownership evidence", ErrOwnershipJournal)
		}
		actual, err := e.ContainerState(ctx, id)
		if err != nil {
			return id, fmt.Errorf("%w: container configuration could not be verified", ErrOwnershipJournal)
		}
		want, _ := objectConfigDigest(shape)
		if got, err := ObservedContainerOwnership(*actual); err != nil || got != want {
			return id, fmt.Errorf("%w: the created container configuration differs from its receipt", ErrOwnershipJournal)
		}
		if err := e.observeOwned(ctx, receipt, id); err != nil {
			return id, err
		}
	}
	return id, nil
}

// Start starts one container by ID or name.
func (e Engine) Start(ctx context.Context, id string) error {
	if e.Ownership != nil {
		if err := e.Ownership.CanStart(ctx, id); err != nil {
			return err
		}
	}
	_, stderr, err := e.R.Run(ctx, nil, "start", id)
	if err == nil {
		return nil
	}
	for _, line := range strings.Split(string(stderr), "\n") {
		detail, ok := strings.CutPrefix(strings.TrimSpace(line), "Error response from daemon:")
		if !ok || strings.TrimSpace(detail) == "" {
			continue
		}
		detail = redact.String(strings.TrimSpace(detail))
		// Observe the failed start before the caller begins recovery. A failed
		// inspect must leave the original error available to the caller.
		probe, cancel := context.WithTimeout(ctx, 3*time.Second)
		c, inspectErr := e.ContainerState(probe, id)
		cancel()
		if inspectErr == nil && (c.ID == id || c.Name == id) && c.Labels[LabelManaged] == "true" {
			return fmt.Errorf("%w (daemon=%.800q container=%s role=%.64q ports=%.200q state_error=%.800q)",
				err, detail, c.ID, redact.String(c.Labels[LabelRole]), strings.Join(c.Ports, ","), c.stateError)
		}
		return fmt.Errorf("%w (daemon=%.800q)", err, detail)
	}
	return err
}

// Exec runs argv inside a running container (no shell) and returns combined
// output and exit status.
func (e Engine) Exec(ctx context.Context, id string, argv []string, stdin []byte) ([]byte, int, error) {
	args := append([]string{"exec"}, func() []string {
		if stdin != nil {
			return []string{"-i"}
		}
		return nil
	}()...)
	args = append(append(args, id), argv...)
	out, errb, err := e.R.Run(ctx, stdin, args...)
	code := 0
	if err != nil {
		code = exitCode(err)
		if code == 0 {
			return append(out, errb...), -1, err
		}
	}
	return append(out, errb...), code, nil
}

// exitCodeError lets fakes report an exit status.
type exitCodeError interface{ ExitCode() int }

func exitCode(err error) int {
	var ec exitCodeError
	if errors.As(err, &ec) {
		return ec.ExitCode()
	}
	return 0
}

// EnsureNetwork creates a labelled network if missing. internal=true has no
// external routing.
func (e Engine) EnsureNetwork(ctx context.Context, name string, internal bool, labels map[string]string) error {
	if !strings.HasPrefix(name, "atl_") {
		return fmt.Errorf("network %q is not an ATL network", name)
	}
	// An existing network is reused only if ATL created it with these
	// labels and the same isolation; a foreign same-name network is preserved.
	if existing, err := e.InspectNetwork(ctx, name); err == nil {
		for k, v := range labels {
			if existing.Labels[k] != v {
				return fmt.Errorf("network %s exists but is not owned by AI Trial Lab. It was preserved", name)
			}
		}
		if existing.Internal != internal || existing.Driver != "bridge" || existing.Scope != "local" {
			return fmt.Errorf("network %s exists with different isolation. It was preserved", name)
		}
		return e.canChangeOwned(ctx, "network", name, existing.ID)
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	receipt, labels, err := e.planObject(ctx, "network", name, labels, map[string]any{"internal": internal, "driver": "bridge"})
	if err != nil {
		return err
	}
	a := []string{"network", "create", "--driver", "bridge"}
	if internal {
		a = append(a, "--internal")
	}
	for k, v := range labels {
		a = append(a, "--label", k+"="+v)
	}
	if _, _, err := e.R.Run(ctx, nil, append(a, name)...); err != nil {
		return err
	}
	if e.Ownership == nil {
		return nil
	}
	n, err := e.InspectNetwork(ctx, name)
	if err != nil || n.Name != name || n.Labels[LabelLab] != receipt.LabID || n.Labels[LabelCreated] != labels[LabelCreated] ||
		n.Driver != "bridge" || n.Scope != "local" || n.Internal != internal {
		return fmt.Errorf("%w: the created network could not be verified", ErrOwnershipJournal)
	}
	return e.observeOwned(ctx, receipt, n.ID)
}

// NetworkID returns an ATL network's engine ID.
func (e Engine) NetworkID(ctx context.Context, name string) (string, error) {
	if !strings.HasPrefix(name, "atl_") {
		return "", fmt.Errorf("network %q is not an ATL network", name)
	}
	out, _, err := e.R.Run(ctx, nil, "network", "inspect", "--format", "{{.Id}}", name)
	return strings.TrimSpace(string(out)), err
}

type NetworkInfo struct {
	ID       string
	Name     string
	Driver   string
	Scope    string
	Internal bool
	Labels   map[string]string
}

// InspectNetwork observes either an ATL name or a complete network ID.
func (e Engine) InspectNetwork(ctx context.Context, locator string) (NetworkInfo, error) {
	if !strings.HasPrefix(locator, "atl_") && !fullContainerID.MatchString(locator) {
		return NetworkInfo{}, errors.New("invalid ATL network locator")
	}
	out, _, err := e.R.Run(ctx, nil, "network", "inspect", "--format", "{{json .}}", locator)
	if err != nil {
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "no such network") || strings.Contains(lower, "network "+strings.ToLower(locator)+" not found") {
			return NetworkInfo{}, ErrNotFound
		}
		return NetworkInfo{}, err
	}
	var net NetworkInfo
	if err := json.Unmarshal(out, &net); err != nil {
		return NetworkInfo{}, err
	}
	if !fullContainerID.MatchString(net.ID) || net.Name == "" || (locator != net.ID && locator != net.Name) {
		return NetworkInfo{}, errors.New("observed network identity differs from its locator")
	}
	return net, nil
}

// RemoveNetworkID removes a previously verified network, without resolving
// its mutable name at the destructive call.
func (e Engine) RemoveNetworkID(ctx context.Context, id string) error {
	if !fullContainerID.MatchString(id) {
		return errors.New("a full network ID is required")
	}
	current, err := e.InspectNetwork(ctx, id)
	if err != nil {
		return err
	}
	if err := e.canChangeOwned(ctx, "network", current.Name, id); err != nil {
		return err
	}
	if _, _, err := e.R.Run(ctx, nil, "network", "rm", id); err != nil {
		return err
	}
	if _, err := e.InspectNetwork(ctx, id); !errors.Is(err, ErrNotFound) {
		return errors.New("network removal could not be observed")
	}
	return e.observedRemoved(ctx, "network", current.Name, id)
}

// RemoveNetwork removes an ATL network.
func (e Engine) RemoveNetwork(ctx context.Context, name string) error {
	if !strings.HasPrefix(name, "atl_") {
		return fmt.Errorf("network %q is not an ATL network", name)
	}
	_, _, err := e.R.Run(ctx, nil, "network", "rm", name)
	return err
}

// LabelCreated is the ATL creation marker on named volumes: a random value
// recorded in the app's inventory when ATL creates the volume. Docker
// volumes have no immutable engine ID, so a volume's identity is its name,
// engine creation time and this marker together (amendment §2).
const LabelCreated = "atl.created"

// VolumeInfo is an observed volume.
type VolumeInfo struct {
	Name      string            `json:"name"`
	CreatedAt string            `json:"created_at"`
	Labels    map[string]string `json:"labels"`
	Driver    string            `json:"driver"`
	Scope     string            `json:"scope"`
	Options   map[string]string `json:"-"`
}

// Identity is the observable identity of a volume generation.
func (v VolumeInfo) Identity() string { return v.CreatedAt + "|" + v.Labels[LabelCreated] }

// ErrNotFound marks an engine object that was observed to be absent (as
// opposed to an inspection failure, which leaves the state unresolved).
var ErrNotFound = errors.New("not found")

func notFound(err error) bool {
	if err == nil {
		return false
	}
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "no such") || strings.Contains(m, "not found")
}

// InspectVolume observes a volume. A missing volume returns ErrNotFound.
func (e Engine) InspectVolume(ctx context.Context, name string) (VolumeInfo, error) {
	out, _, err := e.R.Run(ctx, nil, "volume", "inspect", "--format", "{{json .}}", name)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such volume") {
			return VolumeInfo{}, fmt.Errorf("volume %s: %w", name, ErrNotFound)
		}
		return VolumeInfo{}, err
	}
	var raw struct {
		Name      string            `json:"Name"`
		CreatedAt string            `json:"CreatedAt"`
		Labels    map[string]string `json:"Labels"`
		Driver    string            `json:"Driver"`
		Scope     string            `json:"Scope"`
		Options   map[string]string `json:"Options"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(out))), &raw); err != nil {
		return VolumeInfo{}, err
	}
	if raw.Labels == nil {
		raw.Labels = map[string]string{}
	}
	return VolumeInfo{Name: raw.Name, CreatedAt: raw.CreatedAt, Labels: raw.Labels, Driver: raw.Driver, Scope: raw.Scope, Options: raw.Options}, nil
}

func containerAbsent(err error) bool {
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "no such container") || strings.Contains(message, "no such object")
}

// ContainerState observes one container by ID. A missing container returns
// ErrNotFound; any other failure leaves the state unresolved.
func (e Engine) ContainerState(ctx context.Context, id string) (*Container, error) {
	cs, err := e.Inspect(ctx, id)
	if err != nil {
		if containerAbsent(err) {
			return nil, fmt.Errorf("container %s: %w", id, ErrNotFound)
		}
		return nil, err
	}
	if len(cs) != 1 {
		return nil, fmt.Errorf("container %s: ambiguous inspection", id)
	}
	return &cs[0], nil
}

// NetworkSubnets returns an ATL network's IPv4 and IPv6 subnets.
func (e Engine) NetworkSubnets(ctx context.Context, name string) ([]string, error) {
	if !strings.HasPrefix(name, "atl_") {
		return nil, fmt.Errorf("network %q is not an ATL network", name)
	}
	out, _, err := e.R.Run(ctx, nil, "network", "inspect", "--format", "{{range .IPAM.Config}}{{.Subnet}} {{end}}", name)
	if err != nil {
		return nil, err
	}
	s := strings.Fields(string(out))
	if len(s) == 0 {
		return nil, fmt.Errorf("network %s has no subnet", name)
	}
	return s, nil
}

// NetworkPresent observes whether an ATL network exists.
func (e Engine) NetworkPresent(ctx context.Context, name string) (bool, error) {
	_, _, err := e.R.Run(ctx, nil, "network", "inspect", "--format", "{{.Name}}", name)
	if err == nil {
		return true, nil
	}
	if notFound(err) {
		return false, nil
	}
	return false, err
}

// ContainersUsingImage lists every container (ATL-managed or not) created
// from an image ID.
func (e Engine) ContainersUsingImage(ctx context.Context, imageID string) ([]string, error) {
	out, _, err := e.R.Run(ctx, nil, "ps", "-aq", "--no-trunc", "--filter", "ancestor="+imageID)
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

// RemoveImageRef removes one image reference without force: the engine
// refuses while a container uses it, and other references keep the image.
func (e Engine) RemoveImageRef(ctx context.Context, ref string) error {
	if ref == "" || strings.HasPrefix(ref, "-") {
		return errors.New("invalid image reference")
	}
	var identity string
	if e.Ownership != nil {
		id, _, err := e.ImageInfo(ctx, ref)
		if err != nil {
			return err
		}
		identity = id
		if err := e.canChangeOwned(ctx, "image_ref", ref, identity); err != nil {
			return err
		}
	}
	_, _, err := e.R.Run(ctx, nil, "image", "rm", "--no-prune", ref)
	if notFound(err) {
		return fmt.Errorf("image %s: %w", ref, ErrNotFound)
	}
	if err != nil || e.Ownership == nil {
		return err
	}
	if _, _, err := e.ImageInfo(ctx, ref); !errors.Is(err, ErrNotFound) {
		return errors.New("image reference removal could not be observed")
	}
	return e.observedRemoved(ctx, "image_ref", ref, identity)
}

// EnsureVolume creates a labelled volume if missing.
func (e Engine) EnsureVolume(ctx context.Context, name string, labels map[string]string) error {
	if name == LabOwnerVolume {
		return errors.New("the lab ownership marker requires its dedicated lifecycle path")
	}
	if !strings.HasPrefix(name, "atl_") {
		return fmt.Errorf("volume %q is not an ATL volume", name)
	}
	if existing, err := e.InspectVolume(ctx, name); err == nil {
		return e.canChangeOwned(ctx, "volume", name, existing.Identity())
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	receipt, labels, err := e.planObject(ctx, "volume", name, labels, "default-local-volume")
	if err != nil {
		return err
	}
	a := []string{"volume", "create"}
	for k, v := range labels {
		a = append(a, "--label", k+"="+v)
	}
	if _, _, err := e.R.Run(ctx, nil, append(a, name)...); err != nil {
		return err
	}
	if e.Ownership == nil {
		return nil
	}
	v, err := e.InspectVolume(ctx, name)
	if err != nil || v.Name != name || v.Labels[LabelLab] != receipt.LabID || v.Labels[LabelCreated] != labels[LabelCreated] {
		return fmt.Errorf("%w: the created volume could not be verified", ErrOwnershipJournal)
	}
	if _, err := ObservedVolumeOwnership(v); err != nil {
		return fmt.Errorf("%w: %v", ErrOwnershipJournal, err)
	}
	return e.observeOwned(ctx, receipt, v.Identity())
}

// ListContainers returns IDs of containers carrying all labels.
func (e Engine) ListContainers(ctx context.Context, labels map[string]string) ([]string, error) {
	a := []string{"ps", "-aq", "--no-trunc"}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		a = append(a, "--filter", "label="+k+"="+labels[k])
	}
	out, _, err := e.R.Run(ctx, nil, a...)
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

// Container is an independently observed container.
type Container struct {
	boundedLogs    bool
	stateError     string
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	ImageID        string            `json:"image_id"`
	ImageRef       string            `json:"image_ref"`
	State          string            `json:"state"`
	Running        bool              `json:"running"`
	StopSignal     string            `json:"-"`
	OOMKilled      bool              `json:"oom_killed"`
	ExitCode       int               `json:"exit_code"`
	Labels         map[string]string `json:"labels"`
	Privileged     bool              `json:"privileged"`
	CapAdd         []string          `json:"cap_add"`
	CapDrop        []string          `json:"cap_drop"`
	SecurityOpt    []string          `json:"security_opt"`
	MaskedPaths    []string          `json:"-"`
	ReadonlyPaths  []string          `json:"-"`
	User           string            `json:"user,omitempty"`
	MemoryBytes    int64             `json:"memory_bytes,omitempty"`
	NanoCPUs       int64             `json:"nano_cpus,omitempty"`
	PidsLimit      int64             `json:"pids_limit,omitempty"`
	ReadonlyRootfs bool              `json:"readonly_rootfs"`
	NetworkMode    string            `json:"network_mode"`
	PidMode        string            `json:"pid_mode"`
	IpcMode        string            `json:"ipc_mode"`
	UsernsMode     string            `json:"userns_mode"`
	Networks       []string          `json:"networks"`
	Mounts         []Mount           `json:"mounts"`
	Devices        []string          `json:"devices"`
	Ports          []string          `json:"ports"` // hostIP:hostPort->containerPort
	AssignedPorts  []string          `json:"assigned_ports,omitempty"`
	Entrypoint     []string          `json:"-"`
	Command        []string          `json:"-"`
	Args           []string          `json:"args"`      // command arguments after the entrypoint
	EnvNames       []string          `json:"env_names"` // names only; values are never returned
}

// HasBoundedLogs reports whether the engine configured ATL's log policy.
func (c Container) HasBoundedLogs() bool {
	return c.boundedLogs
}

// Mount is an observed container mount.
type Mount struct {
	Type        string `json:"type"`
	Source      string `json:"source"`
	Destination string `json:"destination"`
	RW          bool   `json:"rw"`
	Name        string `json:"name,omitempty"`
}

// Inspect returns independently observed state for containers.
func (e Engine) Inspect(ctx context.Context, ids ...string) ([]Container, error) {
	out, _, err := e.R.Run(ctx, nil, append([]string{"container", "inspect"}, ids...)...)
	if err != nil {
		return nil, err
	}
	var raw []struct {
		ID     string   `json:"Id"`
		Name   string   `json:"Name"`
		Image  string   `json:"Image"`
		Args   []string `json:"Args"`
		Config struct {
			User       string            `json:"User"`
			Entrypoint []string          `json:"Entrypoint"`
			Cmd        []string          `json:"Cmd"`
			Image      string            `json:"Image"`
			StopSignal string            `json:"StopSignal"`
			Labels     map[string]string `json:"Labels"`
			Env        []string          `json:"Env"`
		} `json:"Config"`
		State struct {
			Status    string `json:"Status"`
			Error     string `json:"Error"`
			Running   bool   `json:"Running"`
			ExitCode  int    `json:"ExitCode"`
			OOMKilled bool   `json:"OOMKilled"`
		} `json:"State"`
		HostConfig struct {
			LogConfig struct {
				Type   string            `json:"Type"`
				Config map[string]string `json:"Config"`
			} `json:"LogConfig"`
			Privileged     bool     `json:"Privileged"`
			CapAdd         []string `json:"CapAdd"`
			CapDrop        []string `json:"CapDrop"`
			SecurityOpt    []string `json:"SecurityOpt"`
			MaskedPaths    []string `json:"MaskedPaths"`
			ReadonlyPaths  []string `json:"ReadonlyPaths"`
			Memory         int64    `json:"Memory"`
			NanoCPUs       int64    `json:"NanoCpus"`
			PidsLimit      int64    `json:"PidsLimit"`
			NetworkMode    string   `json:"NetworkMode"`
			ReadonlyRootfs bool     `json:"ReadonlyRootfs"`
			PidMode        string   `json:"PidMode"`
			IpcMode        string   `json:"IpcMode"`
			UsernsMode     string   `json:"UsernsMode"`
			Devices        []struct {
				PathOnHost string `json:"PathOnHost"`
			} `json:"Devices"`
			PortBindings map[string][]observedPort `json:"PortBindings"`
		} `json:"HostConfig"`
		Mounts []struct {
			Type        string `json:"Type"`
			Source      string `json:"Source"`
			Destination string `json:"Destination"`
			RW          bool   `json:"RW"`
			Name        string `json:"Name"`
		} `json:"Mounts"`
		NetworkSettings struct {
			Networks map[string]any            `json:"Networks"`
			Ports    map[string][]observedPort `json:"Ports"`
		} `json:"NetworkSettings"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, err
	}
	var res []Container
	for _, r := range raw {
		c := Container{ID: r.ID, Name: strings.TrimPrefix(r.Name, "/"), ImageID: r.Image, ImageRef: r.Config.Image,
			State: r.State.Status, Running: r.State.Running, StopSignal: r.Config.StopSignal, ExitCode: r.State.ExitCode, OOMKilled: r.State.OOMKilled, Labels: r.Config.Labels,
			Privileged: r.HostConfig.Privileged, CapAdd: r.HostConfig.CapAdd, CapDrop: r.HostConfig.CapDrop,
			SecurityOpt: r.HostConfig.SecurityOpt, ReadonlyRootfs: r.HostConfig.ReadonlyRootfs,
			MaskedPaths: r.HostConfig.MaskedPaths, ReadonlyPaths: r.HostConfig.ReadonlyPaths, User: r.Config.User,
			MemoryBytes: r.HostConfig.Memory, NanoCPUs: r.HostConfig.NanoCPUs, PidsLimit: r.HostConfig.PidsLimit,
			NetworkMode: r.HostConfig.NetworkMode, PidMode: r.HostConfig.PidMode, IpcMode: r.HostConfig.IpcMode,
			UsernsMode: r.HostConfig.UsernsMode}
		c.stateError = redact.String(r.State.Error)
		logs := r.HostConfig.LogConfig
		c.boundedLogs = logs.Type == containerLogDriver &&
			logs.Config["max-size"] == containerLogMaxSize &&
			logs.Config["max-file"] == containerLogMaxFiles
		for _, m := range r.Mounts {
			c.Mounts = append(c.Mounts, Mount{m.Type, m.Source, m.Destination, m.RW, m.Name})
		}
		c.Args = r.Args
		c.Command = r.Config.Cmd
		c.Entrypoint = r.Config.Entrypoint
		for _, kv := range r.Config.Env {
			name, _, _ := strings.Cut(kv, "=")
			c.EnvNames = append(c.EnvNames, name)
		}
		sort.Strings(c.EnvNames)
		for n := range r.NetworkSettings.Networks {
			c.Networks = append(c.Networks, n)
		}
		sort.Strings(c.Networks)
		for _, d := range r.HostConfig.Devices {
			c.Devices = append(c.Devices, d.PathOnHost)
		}
		for cp, bs := range r.HostConfig.PortBindings {
			for _, b := range bs {
				if b.HostPort == "" && c.Labels[LabelRole] == "shared-publish" {
					b.HostPort = "0"
				}
				c.Ports = append(c.Ports, b.HostIP+":"+b.HostPort+"->"+cp)
			}
		}
		for cp, bindings := range r.NetworkSettings.Ports {
			for _, b := range bindings {
				c.AssignedPorts = append(c.AssignedPorts, b.HostIP+":"+b.HostPort+"->"+cp)
			}
		}
		sort.Strings(c.Ports)
		sort.Strings(c.AssignedPorts)
		res = append(res, c)
	}
	return res, nil
}

type observedPort struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

// Expect describes what the supervisor approved for a container.
type Expect struct {
	ImageID      string
	Binds        []Bind
	Volumes      []VolumeMount
	Devices      []string
	Networks     []string
	Ports        []string
	WritableRoot bool
}

// Verify compares an observed container with what was approved and returns
// every mismatch (empty means the boundary was observed as approved).
func Verify(c Container, x Expect) []string {
	var bad []string
	if c.Privileged {
		bad = append(bad, "container is privileged")
	}
	if len(c.CapAdd) > 0 {
		bad = append(bad, "capabilities added: "+strings.Join(c.CapAdd, ","))
	}
	if !hasFold(c.CapDrop, "ALL") {
		bad = append(bad, "capabilities not dropped")
	}
	if !hasPrefix(c.SecurityOpt, "no-new-privileges") {
		bad = append(bad, "privilege escalation not disabled")
	}
	if !x.WritableRoot && !c.ReadonlyRootfs {
		bad = append(bad, "root filesystem is writable")
	}
	for _, m := range []struct{ k, v string }{{"pid", c.PidMode}, {"ipc", c.IpcMode}, {"userns", c.UsernsMode}} {
		if m.v == "host" {
			bad = append(bad, "host "+m.k+" namespace")
		}
	}
	if c.NetworkMode == "host" || strings.HasPrefix(c.NetworkMode, "container:") {
		bad = append(bad, "network mode "+c.NetworkMode)
	}
	if x.ImageID != "" && c.ImageID != x.ImageID {
		bad = append(bad, fmt.Sprintf("image %s, approved %s", c.ImageID, x.ImageID))
	}
	bad = append(bad, VerifyMounts(c, x.Binds, x.Volumes)...)
	if !sameSet(c.Devices, x.Devices) {
		bad = append(bad, fmt.Sprintf("devices %v, approved %v", c.Devices, x.Devices))
	}
	if x.Networks != nil && !sameSet(c.Networks, x.Networks) {
		bad = append(bad, fmt.Sprintf("networks %v, approved %v", c.Networks, x.Networks))
	}
	for _, p := range c.Ports {
		if !strings.HasPrefix(p, "127.0.0.1:") {
			bad = append(bad, "port published beyond loopback: "+p)
		}
	}
	if !sameSet(c.Ports, x.Ports) {
		bad = append(bad, fmt.Sprintf("ports %v, approved %v", c.Ports, x.Ports))
	}
	sort.Strings(bad)
	return bad
}

// VerifyMounts checks declared persistent mounts against a container before
// running its workload. Runtime tmpfs is covered by its create specification.
func VerifyMounts(c Container, binds []Bind, volumes []VolumeMount) []string {
	var bad []string
	want := map[string]Mount{}
	for _, b := range binds {
		want[b.Target] = Mount{Type: "bind", Source: b.Source, Destination: b.Target, RW: !b.ReadOnly}
	}
	for _, v := range volumes {
		want[v.Target] = Mount{Type: "volume", Name: v.Name, Destination: v.Target, RW: !v.ReadOnly}
	}
	for _, m := range c.Mounts {
		if m.Type == "tmpfs" {
			continue
		}
		w, ok := want[m.Destination]
		if !ok {
			bad = append(bad, "unapproved mount at "+m.Destination)
			continue
		}
		delete(want, m.Destination)
		if w.Type != m.Type || (w.Type == "bind" && w.Source != m.Source) || (w.Type == "volume" && w.Name != m.Name) {
			bad = append(bad, "mount at "+m.Destination+" has a different source")
		}
		if m.RW && !w.RW {
			bad = append(bad, "mount at "+m.Destination+" is writable but approved read-only")
		}
	}
	for t := range want {
		bad = append(bad, "approved mount missing at "+t)
	}
	sort.Strings(bad)
	return bad
}

// ImageVolumes describes mount paths the engine would create automatically
// unless supplied explicitly in the create request.
func (e Engine) ImageVolumes(ctx context.Context, ref string) ([]string, error) {
	out, _, err := e.R.Run(ctx, nil, "image", "inspect", "--format", "{{json .Config.Volumes}}", ref)
	if err != nil {
		return nil, err
	}
	var paths map[string]json.RawMessage
	if err := json.Unmarshal(out, &paths); err != nil {
		return nil, err
	}
	volumes := make([]string, 0, len(paths))
	for path := range paths {
		volumes = append(volumes, path)
	}
	sort.Strings(volumes)
	return volumes, nil
}

func hasFold(l []string, s string) bool {
	for _, x := range l {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

func hasPrefix(l []string, p string) bool {
	for _, x := range l {
		if strings.HasPrefix(x, p) {
			return true
		}
	}
	return false
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	m := map[string]int{}
	for _, x := range a {
		m[x]++
	}
	for _, x := range b {
		m[x]--
		if m[x] < 0 {
			return false
		}
	}
	return true
}

// ImageInfo returns the local image ID and size for a reference.
func (e Engine) ImageInfo(ctx context.Context, ref string) (id string, size int64, err error) {
	out, _, err := e.R.Run(ctx, nil, "image", "inspect", "--format", "{{.Id}}|{{.Size}}", ref)
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "no such image") {
		return "", 0, fmt.Errorf("image %s: %w", ref, ErrNotFound)
	}
	if err != nil {
		return "", 0, err
	}
	a, b, _ := strings.Cut(strings.TrimSpace(string(out)), "|")
	size, _ = strconv.ParseInt(b, 10, 64)
	return a, size, nil
}

// RunOnce runs a hardened, auto-removed container to completion (used for
// the helper's checks and typed calls) and returns its output and exit code.
func (e Engine) RunOnce(ctx context.Context, s *Spec) ([]byte, int, error) {
	if e.Ownership != nil {
		return e.runRecordedOnce(ctx, s, "")
	}
	args, err := CreateArgs(s, "")
	if err != nil {
		return nil, -1, err
	}
	args = append([]string{"run", "--rm"}, args[1:]...)
	out, errb, err := e.R.Run(ctx, nil, args...)
	if err != nil {
		if c := exitCode(err); c != 0 {
			return append(out, errb...), c, nil
		}
		return append(out, errb...), -1, err
	}
	return out, 0, nil
}

// RunOfflineOnce observes the exit of a named, network-disabled container.
// Using the created ID keeps cancellation cleanup independent of the Docker
// client process and prevents cleanup from touching another container.
func (e Engine) RunOfflineOnce(ctx context.Context, s *Spec, envFile string) (output []byte, code int, err error) {
	if s.Network != "none" {
		return nil, -1, errors.New("offline command requires an isolated network namespace")
	}
	return e.runRecordedOnce(ctx, s, envFile)
}

func (e Engine) runRecordedOnce(ctx context.Context, s *Spec, envFile string) (output []byte, code int, err error) {
	id, err := e.Create(ctx, s, envFile)
	if err != nil {
		return nil, -1, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), StopObservationWindow+5*time.Second)
		defer cancel()
		state, cleanupErr := e.exactContainer(cleanup, id)
		if cleanupErr == nil && (state.Name != s.Name || state.ImageRef != s.Image || state.Labels[LabelOperation] != s.Labels[LabelOperation]) {
			cleanupErr = errors.New("offline worker identity changed")
		}
		if cleanupErr == nil {
			_, cleanupErr = e.StopAndObserve(cleanup, id)
		}
		if cleanupErr == nil {
			cleanupErr = e.RemoveStopped(cleanup, id)
		}
		if cleanupErr != nil {
			err = errors.Join(err, errors.New("could not verify cleanup of the attached engine worker"))
		}
	}()
	if e.Ownership != nil {
		if err := e.Ownership.CanStart(ctx, id); err != nil {
			return nil, -1, err
		}
	}
	out, stderr, startErr := e.R.Run(ctx, nil, "start", "--attach", id)
	output = append(out, stderr...)
	if ctx.Err() != nil {
		return output, -1, ctx.Err()
	}
	state, err := e.ContainerState(ctx, id)
	if err != nil {
		return output, -1, err
	}
	if state.State != "exited" {
		return output, -1, errors.New("offline command did not complete")
	}
	if state.ExitCode == 0 && startErr != nil {
		return output, -1, startErr
	}
	return output, state.ExitCode, nil
}

// RemoveVolume removes an ATL volume (callers check ownership labels first).
func (e Engine) RemoveVolume(ctx context.Context, name string) error {
	if name == LabOwnerVolume {
		return errors.New("the lab ownership marker requires its dedicated lifecycle path")
	}
	if !strings.HasPrefix(name, "atl_") {
		return fmt.Errorf("volume %q is not an ATL volume", name)
	}
	if e.Ownership == nil {
		_, _, err := e.R.Run(ctx, nil, "volume", "rm", name)
		return err
	}
	v, err := e.InspectVolume(ctx, name)
	if err != nil {
		return err
	}
	if err := e.canChangeOwned(ctx, "volume", name, v.Identity()); err != nil {
		return err
	}
	if _, _, err := e.R.Run(ctx, nil, "volume", "rm", name); err != nil {
		return err
	}
	if _, err := e.InspectVolume(ctx, name); !errors.Is(err, ErrNotFound) {
		return errors.New("volume removal could not be observed")
	}
	return e.observedRemoved(ctx, "volume", name, v.Identity())
}

// VolumeLabels returns a volume's labels (error if it does not exist).
func (e Engine) VolumeLabels(ctx context.Context, name string) (map[string]string, error) {
	out, _, err := e.R.Run(ctx, nil, "volume", "inspect", "--format", "{{json .Labels}}", name)
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	_ = json.Unmarshal([]byte(strings.TrimSpace(string(out))), &m)
	return m, nil
}

// NetworkConnect attaches a container to an ATL network with an alias.
func (e Engine) NetworkConnect(ctx context.Context, network, id string, aliases ...string) error {
	if !strings.HasPrefix(network, "atl_") {
		return fmt.Errorf("network %q is not an ATL network", network)
	}
	a := []string{"network", "connect"}
	for _, al := range aliases {
		a = append(a, "--alias", al)
	}
	_, _, err := e.R.Run(ctx, nil, append(a, network, id)...)
	return err
}

// Logs returns the last lines of a container's output (diagnostics only).
func (e Engine) Logs(ctx context.Context, id string, tail int) (string, error) {
	out, errb, err := e.R.Run(ctx, nil, "logs", "--tail", strconv.Itoa(tail), id)
	return string(out) + string(errb), err
}

// EnvMatches reports whether a container's environment variable equals
// want, comparing in memory only; the value is never returned or logged.
func (e Engine) EnvMatches(ctx context.Context, id, name, want string) (bool, error) {
	out, _, err := e.R.Run(ctx, nil, "container", "inspect", "--format", "{{json .Config.Env}}", id)
	if err != nil {
		return false, err
	}
	var env []string
	if err := json.Unmarshal(out, &env); err != nil {
		return false, err
	}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == name {
			return subtle.ConstantTimeCompare([]byte(v), []byte(want)) == 1, nil
		}
	}
	return false, nil
}

// ContainerIP returns a container's address on a network.
func (e Engine) ContainerIP(ctx context.Context, id, network string) (string, error) {
	out, _, err := e.R.Run(ctx, nil, "container", "inspect", "--format", "{{json .NetworkSettings.Networks}}", id)
	if err != nil {
		return "", err
	}
	var nets map[string]struct {
		IPAddress string `json:"IPAddress"`
	}
	if err := json.Unmarshal(out, &nets); err != nil {
		return "", err
	}
	if n, ok := nets[network]; ok && n.IPAddress != "" {
		return n.IPAddress, nil
	}
	return "", fmt.Errorf("container has no address on %s", network)
}
