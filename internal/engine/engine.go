// Package engine drives Docker Engine and Compose v2 through fixed argument
// vectors (never a shell). It probes the selected engine, rejects remote
// contexts, and enforces the minimum version required for Private.
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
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

// Engine is the selected container engine.
type Engine struct {
	R Runner
}

// Probe is the result of examining an engine.
type Probe struct {
	Reachable      bool     `json:"reachable"`
	ServerVersion  string   `json:"server_version"`
	ComposeVersion string   `json:"compose_version"`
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
		p.Problems = append(p.Problems, fmt.Sprintf("engine %s is older than %d.%d.%d; Private is blocked on this engine (CVE-2024-29018)", p.ServerVersion, MinPrivateVersion[0], MinPrivateVersion[1], MinPrivateVersion[2]))
	}
	if out, _, err := e.R.Run(ctx, nil, "compose", "version", "--short"); err == nil {
		p.ComposeVersion = strings.TrimSpace(string(out))
		if !strings.HasPrefix(strings.TrimPrefix(p.ComposeVersion, "v"), "2") && !AtLeast(p.ComposeVersion, [3]int{2, 0, 0}) {
			p.Problems = append(p.Problems, "Compose v2 or later is required")
		}
	} else {
		p.Problems = append(p.Problems, "Compose v2 plugin not found")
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

// Compose runs docker compose against a generated project file.
func (e Engine) Compose(ctx context.Context, project, file string, args ...string) ([]byte, error) {
	full := append([]string{"compose", "--project-name", project, "--file", file}, args...)
	out, _, err := e.R.Run(ctx, nil, full...)
	return out, err
}

// ContainerState is a running container's observed state.
type ContainerState struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	Service string  `json:"service"`
	Project string  `json:"project"`
	State   string  `json:"state"`
	Health  string  `json:"health"`
	Image   string  `json:"image"`
	Mounts  []Mount `json:"mounts"`
	Privileged  bool     `json:"privileged"`
	CapAdd      []string `json:"cap_add"`
	NetworkMode string   `json:"network_mode"`
	Networks    []string `json:"networks"`
	ReadonlyRootfs bool  `json:"readonly_rootfs"`
}

// Mount is an observed container mount.
type Mount struct {
	Type        string `json:"type"`
	Source      string `json:"source"`
	Destination string `json:"destination"`
	RW          bool   `json:"rw"`
	Name        string `json:"name,omitempty"`
}

// InspectProject returns the observed containers of a compose project.
func (e Engine) InspectProject(ctx context.Context, project string) ([]ContainerState, error) {
	out, _, err := e.R.Run(ctx, nil, "ps", "-aq", "--filter", "label=com.docker.compose.project="+project)
	if err != nil {
		return nil, err
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return nil, nil
	}
	return e.Inspect(ctx, ids...)
}

// Inspect returns observed state for container ids.
func (e Engine) Inspect(ctx context.Context, ids ...string) ([]ContainerState, error) {
	out, _, err := e.R.Run(ctx, nil, append([]string{"inspect"}, ids...)...)
	if err != nil {
		return nil, err
	}
	var raw []struct {
		ID     string `json:"Id"`
		Name   string `json:"Name"`
		Config struct {
			Image  string            `json:"Image"`
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
		State struct {
			Status string `json:"Status"`
			Health *struct {
				Status string `json:"Status"`
			} `json:"Health"`
		} `json:"State"`
		HostConfig struct {
			Privileged     bool     `json:"Privileged"`
			CapAdd         []string `json:"CapAdd"`
			NetworkMode    string   `json:"NetworkMode"`
			ReadonlyRootfs bool     `json:"ReadonlyRootfs"`
		} `json:"HostConfig"`
		Mounts []struct {
			Type        string `json:"Type"`
			Source      string `json:"Source"`
			Destination string `json:"Destination"`
			RW          bool   `json:"RW"`
			Name        string `json:"Name"`
		} `json:"Mounts"`
		NetworkSettings struct {
			Networks map[string]any `json:"Networks"`
		} `json:"NetworkSettings"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, err
	}
	var res []ContainerState
	for _, r := range raw {
		cs := ContainerState{ID: r.ID, Name: strings.TrimPrefix(r.Name, "/"), Service: r.Config.Labels["com.docker.compose.service"],
			Project: r.Config.Labels["com.docker.compose.project"], State: r.State.Status, Image: r.Config.Image,
			Privileged: r.HostConfig.Privileged, CapAdd: r.HostConfig.CapAdd, NetworkMode: r.HostConfig.NetworkMode,
			ReadonlyRootfs: r.HostConfig.ReadonlyRootfs}
		if r.State.Health != nil {
			cs.Health = r.State.Health.Status
		}
		for _, m := range r.Mounts {
			cs.Mounts = append(cs.Mounts, Mount{m.Type, m.Source, m.Destination, m.RW, m.Name})
		}
		for n := range r.NetworkSettings.Networks {
			cs.Networks = append(cs.Networks, n)
		}
		res = append(res, cs)
	}
	return res, nil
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
	_, _, err := e.R.Run(ctx, nil, "pull", "--quiet", ref)
	return err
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
