// Package engine drives Docker Engine through fixed argument vectors (never a
// shell). It probes the selected engine, rejects remote contexts, enforces
// the minimum version required for private workloads, and converts typed
// runtime specifications into hardened engine calls (runtime.go).
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// MinPrivateVersion is the first engine release with the CVE-2024-29018
// fix (no external DNS forwarding from internal networks).
var MinPrivateVersion = [3]int{25, 0, 5}

// Runner executes the docker CLI. Tests substitute a fake.
type Runner interface {
	Run(ctx context.Context, stdin []byte, args ...string) (stdout, stderr []byte, err error)
}

// CLI runs the real docker binary.
type CLI struct {
	Binary string // default "docker"
	Env    []string
}

// Run executes docker with a fixed argv.
func (c CLI) Run(ctx context.Context, stdin []byte, args ...string) ([]byte, []byte, error) {
	bin := c.Binary
	if bin == "" {
		bin = "docker"
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append(os.Environ(), c.Env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if err != nil {
		err = fmt.Errorf("docker %s: %w: %s", firstN(args, 3), err, strings.TrimSpace(lastLine(errb.String())))
	}
	return out.Bytes(), errb.Bytes(), err
}

// Streamer is implemented by runners that can attach to a long-running
// engine process (an `exec -i` or `run -i`) as a byte stream.
type Streamer interface {
	Stream(ctx context.Context, args ...string) (stdin io.WriteCloser, stdout io.ReadCloser, wait func() error, err error)
}

// Stream starts docker with a fixed argv and returns its attached stdio.
func (c CLI) Stream(ctx context.Context, args ...string) (io.WriteCloser, io.ReadCloser, func() error, error) {
	bin := c.Binary
	if bin == "" {
		bin = "docker"
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append(os.Environ(), c.Env...)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, nil, err
	}
	return in, out, cmd.Wait, nil
}

// OutputStreamer is implemented by runners that can run a fixed argv with
// stdin closed and expose its stdout and stderr as streams while it runs.
type OutputStreamer interface {
	StreamOutput(ctx context.Context, args ...string) (stdout, stderr io.ReadCloser, wait func() error, err error)
}

// StreamOutput starts docker with a fixed argv, no stdin (EOF) and both
// output streams piped. The caller must drain both streams before wait.
func (c CLI) StreamOutput(ctx context.Context, args ...string) (io.ReadCloser, io.ReadCloser, func() error, error) {
	bin := c.Binary
	if bin == "" {
		bin = "docker"
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append(os.Environ(), c.Env...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	errp, err := cmd.StderrPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, nil, err
	}
	return out, errp, cmd.Wait, nil
}

// ErrNoOutputStream reports a runner without live output streaming.
var ErrNoOutputStream = errors.New("the engine runner cannot stream output")

// ExecOutput runs argv inside a running container (no shell, stdin closed)
// and returns its live stdout and stderr. wait reports the real exit status
// (-1 with an error when the command could not be run or was ended).
func (e Engine) ExecOutput(ctx context.Context, id string, argv []string) (io.ReadCloser, io.ReadCloser, func() (int, error), error) {
	s, ok := e.R.(OutputStreamer)
	if !ok {
		return nil, nil, nil, ErrNoOutputStream
	}
	out, errp, wait, err := s.StreamOutput(ctx, append([]string{"exec", id}, argv...)...)
	if err != nil {
		return nil, nil, nil, err
	}
	return out, errp, func() (int, error) {
		err := wait()
		if err == nil {
			return 0, nil
		}
		if c := exitCode(err); c != 0 && ctx.Err() == nil {
			return c, nil
		}
		return -1, err
	}, nil
}

// ExecStream attaches to argv run inside a running container with stdin
// open (no TTY, no shell): the byte stream of the display bridge.
func (e Engine) ExecStream(ctx context.Context, id string, argv []string) (io.WriteCloser, io.ReadCloser, func() error, error) {
	s, ok := e.R.(Streamer)
	if !ok {
		return nil, nil, nil, errors.New("this engine runner cannot stream")
	}
	return s.Stream(ctx, append([]string{"exec", "-i", id}, argv...)...)
}

// RunStream runs a hardened, auto-removed container with attached stdio
// (the research gateway) and returns its stdio.
func (e Engine) RunStream(ctx context.Context, sp *Spec) (io.WriteCloser, io.ReadCloser, func() error, error) {
	s, ok := e.R.(Streamer)
	if !ok {
		return nil, nil, nil, errors.New("this engine runner cannot stream")
	}
	if e.Ownership != nil {
		copy := *sp
		copy.Interactive = true
		id, err := e.Create(ctx, &copy, "")
		if err != nil {
			return nil, nil, nil, err
		}
		if err := e.Ownership.CanStart(ctx, id); err != nil {
			return nil, nil, nil, err
		}
		return s.Stream(ctx, "start", "--attach", "--interactive", id)
	}
	args, err := CreateArgs(sp, "")
	if err != nil {
		return nil, nil, nil, err
	}
	return s.Stream(ctx, append([]string{"run", "--rm", "-i"}, args[1:]...)...)
}

// Engine is the selected container engine.
type Engine struct {
	R          Runner
	Ownership  ObjectRecorder
	LocalFiles *store.Store
}

// Probe is the result of examining an engine.
type Probe struct {
	Reachable      bool     `json:"reachable"`
	ServerVersion  string   `json:"server_version"`
	Context        string   `json:"context"`
	Endpoint       string   `json:"endpoint"`
	Local          bool     `json:"local"`
	OS             string   `json:"os"`
	Arch           string   `json:"arch"`
	PrivateCapable bool     `json:"private_capable"`
	MountCheck     string   `json:"mount_check"` // passed, failed, skipped
	Problems       []string `json:"problems"`
}

// Probe inspects reachability, version, compose and context locality.
func (e Engine) Probe(ctx context.Context) Probe {
	p := Probe{MountCheck: "skipped"}
	out, _, err := e.R.Run(ctx, nil, "version", "--format", "{{json .}}")
	if err != nil {
		p.Problems = append(p.Problems, "engine not reachable: "+err.Error())
		return p
	}
	var v struct {
		Server *struct {
			Version string `json:"Version"`
			Os      string `json:"Os"`
			Arch    string `json:"Arch"`
		} `json:"Server"`
	}
	if json.Unmarshal(out, &v) != nil || v.Server == nil {
		p.Problems = append(p.Problems, "engine did not report a server version")
		return p
	}
	p.Reachable = true
	p.ServerVersion, p.OS, p.Arch = v.Server.Version, v.Server.Os, v.Server.Arch
	p.PrivateCapable = AtLeast(p.ServerVersion, MinPrivateVersion)
	if !p.PrivateCapable {
		p.Problems = append(p.Problems, fmt.Sprintf("engine %s is older than %d.%d.%d; private workloads are blocked on this engine (CVE-2024-29018)", p.ServerVersion, MinPrivateVersion[0], MinPrivateVersion[1], MinPrivateVersion[2]))
	}
	if out, _, err := e.R.Run(ctx, nil, "context", "inspect", "--format", "{{.Name}}|{{.Endpoints.docker.Host}}"); err == nil {
		name, ep, _ := strings.Cut(strings.TrimSpace(string(out)), "|")
		p.Context, p.Endpoint = name, ep
		p.Local = strings.HasPrefix(ep, "unix://") || strings.HasPrefix(ep, "npipe://")
	} else {
		// Older CLIs without contexts talk to the default local socket.
		p.Local = os.Getenv("DOCKER_HOST") == "" || strings.HasPrefix(os.Getenv("DOCKER_HOST"), "unix://")
		p.Endpoint = os.Getenv("DOCKER_HOST")
	}
	if !p.Local {
		p.Problems = append(p.Problems, "remote Docker contexts are not supported in this release: "+p.Endpoint)
	}
	return p
}

// MountCheck performs a real bind-mount write/read test with a local image.
func (e Engine) MountCheck(ctx context.Context, image, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	token := strconv.FormatInt(time.Now().UnixNano(), 36)
	_, _, err := e.R.Run(ctx, nil, "run", "--rm", "--network", "none", "--cap-drop", "ALL",
		"--security-opt", "no-new-privileges:true", "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"-v", dir+":/probe", image, "write-file", "/probe/probe.txt", token)
	if err != nil {
		return fmt.Errorf("container could not write to a bind mount: %w", err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "probe.txt"))
	if err != nil || strings.TrimSpace(string(b)) != token {
		return errors.New("bind-mount write was not visible on the host")
	}
	return os.Remove(filepath.Join(dir, "probe.txt"))
}

// ImageDigest returns the repo digest of a local image, if any.
func (e Engine) ImageDigest(ctx context.Context, ref string) (string, error) {
	out, _, err := e.R.Run(ctx, nil, "image", "inspect", "--format", "{{json .RepoDigests}}|{{.Id}}|{{.Size}}", ref)
	if err != nil {
		return "", err
	}
	parts := strings.SplitN(strings.TrimSpace(string(out)), "|", 3)
	var rd []string
	_ = json.Unmarshal([]byte(parts[0]), &rd)
	for _, d := range rd {
		if _, dg, ok := strings.Cut(d, "@"); ok {
			return dg, nil
		}
	}
	if len(parts) > 1 {
		return parts[1], nil // local-only image: image id
	}
	return "", errors.New("no digest")
}

// Pull pulls an image by immutable digest. Tags are never pulled at
// install time; plans resolve them first.
func (e Engine) Pull(ctx context.Context, ref string) error {
	if !strings.Contains(ref, "@sha256:") {
		return fmt.Errorf("refusing to pull %q: only digest-pinned references are pulled", ref)
	}
	var receipt ObjectPlanReceipt
	if e.Ownership != nil {
		if existing, _, err := e.ImageInfo(ctx, ref); err == nil {
			return e.RecordExistingImage(ctx, ref, existing)
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		var err error
		receipt, err = e.recordImageUse(ctx, ref, "")
		if err != nil {
			return fmt.Errorf("%w: %v", ErrOwnershipJournal, err)
		}
	}
	if _, _, err := e.R.Run(ctx, nil, "pull", "--quiet", ref); err != nil {
		return err
	}
	if e.Ownership == nil {
		return nil
	}
	id, _, err := e.ImageInfo(ctx, ref)
	if err != nil || id == "" {
		return fmt.Errorf("%w: pulled image identity was not observed", ErrOwnershipJournal)
	}
	return e.observeOwned(ctx, receipt, id)
}

// ImportHelper records ATL's local, content-named helper acquisition.
func (e Engine) ImportHelper(ctx context.Context, archive []byte, ref, digest string) error {
	var receipt ObjectPlanReceipt
	if e.Ownership != nil {
		if id, _, err := e.ImageInfo(ctx, ref); err == nil {
			observed, _, err := e.R.Run(ctx, nil, "image", "inspect", "--format", `{{index .Config.Labels "atl.helper.sha256"}}`, ref)
			if err != nil || strings.TrimSpace(string(observed)) != digest {
				return errors.New("the pre-existing helper does not have the recorded package identity")
			}
			return e.RecordExistingImage(ctx, ref, id)
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		var err error
		receipt, err = e.recordImageUse(ctx, ref, "")
		if err != nil {
			return fmt.Errorf("%w: %v", ErrOwnershipJournal, err)
		}
	}
	if _, _, err := e.R.Run(ctx, archive, "import", "--change", `ENTRYPOINT ["/atl-helper"]`, "--change", "USER 65534:65534",
		"--change", "LABEL atl.managed=true", "--change", "LABEL atl.helper.sha256="+digest, "-", ref); err != nil {
		return err
	}
	if e.Ownership == nil {
		return nil
	}
	id, _, err := e.ImageInfo(ctx, ref)
	if err != nil {
		return fmt.Errorf("%w: imported helper identity was not observed", ErrOwnershipJournal)
	}
	return e.observeOwned(ctx, receipt, id)
}

// DiskUsage returns the engine's per-image accounting (shared vs unique).
type ImageUsage struct {
	Repository string `json:"repository"`
	Tag        string `json:"tag"`
	ID         string `json:"id"`
	Size       int64  `json:"size"`
	SharedSize int64  `json:"shared_size"`
	UniqueSize int64  `json:"unique_size"`
	Containers int    `json:"containers"`
}

// ImageUsage lists images with shared/unique layer sizes.
func (e Engine) ImageUsage(ctx context.Context) ([]ImageUsage, error) {
	out, _, err := e.R.Run(ctx, nil, "system", "df", "-v", "--format", "{{json .Images}}")
	if err != nil {
		return nil, err
	}
	var raw []map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(out), &raw); err != nil {
		return nil, err
	}
	var res []ImageUsage
	for _, r := range raw {
		res = append(res, ImageUsage{Repository: str(r["Repository"]), Tag: str(r["Tag"]), ID: str(r["ID"]),
			Size: humanBytes(r["Size"]), SharedSize: humanBytes(r["SharedSize"]), UniqueSize: humanBytes(r["UniqueSize"]),
			Containers: int(num(r["Containers"]))})
	}
	return res, nil
}

// AtLeast compares a version string like "29.1.3" or "v2.30.1-desktop.1".
func AtLeast(v string, min [3]int) bool {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+ "); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	for i := 0; i < 3; i++ {
		n := 0
		if i < len(parts) {
			n, _ = strconv.Atoi(parts[i])
		}
		if n != min[i] {
			return n > min[i]
		}
	}
	return true
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func num(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	}
	return 0
}

// humanBytes parses docker's "1.23GB" style sizes (or raw numbers).
func humanBytes(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case string:
		s := strings.TrimSpace(x)
		mult := 1.0
		for _, u := range []struct {
			s string
			m float64
		}{{"kB", 1e3}, {"KB", 1e3}, {"MB", 1e6}, {"GB", 1e9}, {"TB", 1e12}, {"B", 1}} {
			if strings.HasSuffix(s, u.s) {
				mult = u.m
				s = strings.TrimSuffix(s, u.s)
				break
			}
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil {
			return -1
		}
		return int64(f * mult)
	}
	return -1
}

func firstN(a []string, n int) string {
	if len(a) > n {
		a = a[:n]
	}
	return strings.Join(a, " ")
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		return s[i+1:]
	}
	return s
}
