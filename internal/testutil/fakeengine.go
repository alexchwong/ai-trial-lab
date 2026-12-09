// Package testutil provides a fake docker CLI for orchestration tests. It
// parses the argv ATL generates so verification sees real output, but it is
// not evidence of engine behaviour (DEVEL.md T3).
package testutil

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
)

// ExitError carries a process exit status.
type ExitError struct{ Code int }

func (e ExitError) Error() string { return fmt.Sprintf("exit status %d", e.Code) }

// ExitCode implements the engine's exit-code interface.
func (e ExitError) ExitCode() int { return e.Code }

// FakeContainer is one container's configuration as created.
type FakeContainer struct {
	ID, Name, Image string
	Args            []string
	Labels          map[string]string
	Running         bool
	Exited          bool
	ExitCode        int
	LogDriver       string
	LogOptions      map[string]string
	ReadOnly        bool
	Privileged      bool
	CapAdd          []string
	Networks        []string
	Mounts          []map[string]any
	Devices         []string
	Ports           []string
	Entrypoint      []string
	Cmd             []string // argv after the image
	Env             []string // NAME=value from --env-file
}

// FakeEngine emulates the docker CLI subset ATL uses.
type FakeEngine struct {
	mu           sync.Mutex
	Calls        [][]string
	Images       map[string]string // ref → image ID
	ImageVolumes map[string]map[string]any
	Containers   map[string]*FakeContainer
	Networks     map[string]bool
	// NetLabels records network labels and internal flags; a network set in
	// Networks without an entry here is treated as ATL-owned (test fixtures).
	NetLabels   map[string]map[string]string
	NetInternal map[string]bool
	NetIDs      map[string]string
	Volumes     map[string]map[string]string
	VolumeAt    map[string]string // volume → CreatedAt
	Version     string
	// Fail, when set, is consulted before every call; a non-nil error is
	// returned as the engine's failure (for example a denied removal).
	Fail func(args []string) error
	n    int
	// Exec handles `docker exec`: return output and exit code.
	Exec func(c *FakeContainer, argv []string, stdin []byte) (string, int)
	// Attached handles the foreground command of a created one-shot container.
	Attached func(c *FakeContainer) (string, int)
	// RunOnce handles `docker run --rm` (helper calls).
	RunOnce func(network string, argv []string) (string, int)
	// FailPull makes pulls fail; Tamper mutates a container after create.
	FailPull bool
	Tamper   func(c *FakeContainer)
	Down     bool
	// Before, when set, runs before each call without holding the engine's
	// lock, so a test can hold one call (for example a slow pull) while
	// others proceed.
	Before func(args []string)
	// OutputFn handles stdin-less output streams (`exec` with live stdout
	// and stderr).
	OutputFn func(args []string) (io.ReadCloser, io.ReadCloser, func() error, error)
	// StreamFn handles attached `exec -i` / `run -i` streams.
	StreamFn func(args []string) (io.WriteCloser, io.ReadCloser, func() error, error)
}

// Stream implements engine.Streamer: StreamFn supplies the attached process
// (for example one end of a pipe pair).
func (f *FakeEngine) Stream(_ context.Context, args ...string) (io.WriteCloser, io.ReadCloser, func() error, error) {
	f.mu.Lock()
	f.Calls = append(f.Calls, append([]string(nil), args...))
	fn := f.StreamFn
	f.mu.Unlock()
	if fn == nil {
		return nil, nil, nil, errors.New("fake engine: no stream handler")
	}
	return fn(args)
}

// StreamOutput implements engine.OutputStreamer through OutputFn.
func (f *FakeEngine) StreamOutput(_ context.Context, args ...string) (io.ReadCloser, io.ReadCloser, func() error, error) {
	f.mu.Lock()
	f.Calls = append(f.Calls, append([]string(nil), args...))
	fn := f.OutputFn
	f.mu.Unlock()
	if fn == nil {
		return nil, nil, nil, errors.New("fake engine: no output stream handler")
	}
	return fn(args)
}

// NewFakeEngine returns an empty fake engine.
func NewFakeEngine() *FakeEngine {
	return &FakeEngine{Images: map[string]string{}, Containers: map[string]*FakeContainer{}, Networks: map[string]bool{},
		Volumes: map[string]map[string]string{}, VolumeAt: map[string]string{}, Version: "29.1.0"}
}

func (f *FakeEngine) find(ref string) *FakeContainer {
	if c, ok := f.Containers[ref]; ok {
		return c
	}
	for _, c := range f.Containers {
		if c.Name == ref {
			return c
		}
	}
	return nil
}

// CallsWith counts calls whose argv starts with prefix.
func (f *FakeEngine) CallsWith(prefix ...string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.Calls {
		if len(c) >= len(prefix) && strings.Join(c[:len(prefix)], " ") == strings.Join(prefix, " ") {
			n++
		}
	}
	return n
}

// Run implements engine.Runner.
func (f *FakeEngine) Run(_ context.Context, stdin []byte, args ...string) ([]byte, []byte, error) {
	if f.Before != nil {
		f.Before(args)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, append([]string(nil), args...))
	if f.Down {
		return nil, nil, errors.New("engine not reachable")
	}
	if f.Fail != nil {
		if err := f.Fail(args); err != nil {
			return nil, nil, err
		}
	}
	switch args[0] {
	case "version":
		return []byte(fmt.Sprintf(`{"Server":{"Version":%q,"Os":"linux","Arch":"amd64"}}`, f.Version)), nil, nil
	case "info":
		return []byte("test-engine-id\n"), nil, nil
	case "context":
		return []byte("default|unix:///var/run/docker.sock\n"), nil, nil
	case "pull":
		if f.FailPull {
			return nil, nil, errors.New("pull failed")
		}
		ref := args[len(args)-1]
		f.Images[ref] = "sha256:img" + strings.Split(ref, "@sha256:")[1][:12]
		return nil, nil, nil
	case "import":
		f.Images[args[len(args)-1]] = "sha256:imported"
		return nil, nil, nil
	case "image":
		if args[1] == "ls" {
			if args[len(args)-1] == "atl/helper" {
				var refs []string
				for ref := range f.Images {
					if strings.HasPrefix(ref, "atl/helper:") {
						refs = append(refs, ref)
					}
				}
				return []byte(strings.Join(refs, "\n")), nil, nil
			}
			var repos []string
			for ref := range f.Images {
				repo, _, _ := strings.Cut(ref, "@")
				repos = append(repos, repo)
			}
			return []byte(strings.Join(repos, "\n")), nil, nil
		}
		ref := args[len(args)-1]
		if args[1] == "rm" {
			id, ok := f.Images[ref]
			if !ok {
				return nil, nil, errors.New("Error: No such image: " + ref)
			}
			for _, c := range f.Containers {
				if f.Images[c.Image] == id {
					return nil, nil, errors.New("conflict: unable to remove repository reference (must force) - container is using its referenced image")
				}
			}
			delete(f.Images, ref)
			return nil, nil, nil
		}
		if strings.Contains(strings.Join(args, " "), ".Config.Cmd") {
			for _, id := range f.Images {
				if id == ref {
					return []byte(`{"Cmd":null,"Entrypoint":["/fixture/entrypoint"]}`), nil, nil
				}
			}
		}
		if id, ok := f.Images[ref]; ok {
			if strings.Contains(strings.Join(args, " "), ".RepoTags") {
				var tags, digests []string
				for alias, aliasID := range f.Images {
					if aliasID == id {
						if strings.Contains(alias, "@") {
							digests = append(digests, alias)
						} else {
							tags = append(tags, alias)
						}
					}
				}
				tagJSON, _ := json.Marshal(tags)
				digestJSON, _ := json.Marshal(digests)
				return []byte(string(tagJSON) + "|" + string(digestJSON) + "|" + id), nil, nil
			}
			if strings.Contains(strings.Join(args, " "), ".Config.Volumes") {
				out, err := json.Marshal(f.ImageVolumes[ref])
				return out, nil, err
			}
			return []byte(id + "|1000\n"), nil, nil
		}
		return nil, nil, errors.New("No such image: " + ref)
	case "network":
		if args[1] == "ls" {
			var names []string
			for name := range f.Networks {
				names = append(names, name)
			}
			return []byte(strings.Join(names, "\n")), nil, nil
		}
		n := args[len(args)-1]
		for name, id := range f.NetIDs {
			if id == n && f.Networks[name] {
				n = name
				break
			}
		}
		switch args[1] {
		case "inspect":
			if f.Networks[n] {
				if strings.Contains(strings.Join(args, " "), "IPAM") {
					h := 0
					for _, ch := range args[len(args)-1] {
						h = (h*31 + int(ch)) % 65000
					}
					return []byte(fmt.Sprintf("172.%d.%d.0/24 ", 16+h%15, h%250)), nil, nil
				}
				if strings.Contains(strings.Join(args, " "), "{{json .}}") || strings.Contains(strings.Join(args, " "), ".Labels") {
					l, ok := f.NetLabels[n]
					internal := f.NetInternal[n]
					if !ok {
						l = map[string]string{"atl.managed": "true", "atl.app": strings.TrimPrefix(strings.TrimPrefix(n, "atl_app_"), "atl_")}
						internal = strings.HasPrefix(n, "atl_app_")
					}
					if strings.Contains(strings.Join(args, " "), "{{json .}}") {
						id := f.NetIDs[n]
						if id == "" {
							id = fmt.Sprintf("%x", sha256.Sum256([]byte(n)))
						}
						b, err := json.Marshal(map[string]any{"Id": id, "Name": n, "Scope": "local", "Driver": "bridge", "Internal": internal, "Labels": l})
						return b, nil, err
					}
					b, _ := json.Marshal(l)
					return []byte(fmt.Sprintf("%s|%t", b, internal)), nil, nil
				}
				return []byte(args[len(args)-1]), nil, nil
			}
			return nil, nil, errors.New("Error: No such network: " + args[len(args)-1])
		case "create":
			f.Networks[n] = true
			if f.NetLabels == nil {
				f.NetLabels, f.NetInternal = map[string]map[string]string{}, map[string]bool{}
			}
			if f.NetIDs == nil {
				f.NetIDs = map[string]string{}
			}
			f.n++
			f.NetIDs[n] = fmt.Sprintf("%064x", f.n)
			f.NetLabels[n] = map[string]string{}
			for i, a := range args {
				if a == "--label" && i+1 < len(args) {
					k, v, _ := strings.Cut(args[i+1], "=")
					f.NetLabels[n][k] = v
				}
				if a == "--internal" {
					f.NetInternal[n] = true
				}
			}
		case "rm":
			if !f.Networks[n] {
				return nil, nil, errors.New("Error: No such network: " + n)
			}
			for _, c := range f.Containers {
				for _, cn := range c.Networks {
					if cn == n {
						return nil, nil, errors.New("error while removing network: network " + n + " has active endpoints")
					}
				}
			}
			delete(f.Networks, n)
		case "connect":
			if c := f.find(args[len(args)-1]); c != nil {
				c.Networks = append(c.Networks, args[len(args)-2])
			}
		case "disconnect":
			if c := f.find(args[len(args)-1]); c != nil {
				var keep []string
				for _, n := range c.Networks {
					if n != args[len(args)-2] {
						keep = append(keep, n)
					}
				}
				c.Networks = keep
			}
		}
		return nil, nil, nil
	case "volume":
		name := args[len(args)-1]
		switch args[1] {
		case "ls":
			var names []string
			for n, l := range f.Volumes {
				ok := true
				for i := 2; i < len(args)-1; i++ {
					if args[i] == "--filter" {
						k, v, _ := strings.Cut(strings.TrimPrefix(args[i+1], "label="), "=")
						if l[k] != v {
							ok = false
						}
					}
				}
				if ok {
					names = append(names, n)
				}
			}
			return []byte(strings.Join(names, "\n")), nil, nil
		case "inspect":
			l, ok := f.Volumes[name]
			if !ok {
				return nil, nil, errors.New("Error: No such volume: " + name)
			}
			if strings.Contains(strings.Join(args, " "), "{{json .}}") {
				b, _ := json.Marshal(map[string]any{"Name": name, "CreatedAt": f.VolumeAt[name], "Labels": l, "Driver": "local", "Scope": "local"})
				return b, nil, nil
			}
			if strings.Contains(strings.Join(args, " "), "json .Labels") {
				b, _ := json.Marshal(l)
				return b, nil, nil
			}
			return []byte(name), nil, nil
		case "create":
			l := map[string]string{}
			for i := 2; i < len(args)-1; i++ {
				if args[i] == "--label" {
					k, v, _ := strings.Cut(args[i+1], "=")
					l[k] = v
				}
			}
			f.Volumes[name] = l
			f.n++
			f.VolumeAt[name] = fmt.Sprintf("2026-12-06T00:00:%02dZ", f.n%60)
		case "rm":
			if _, ok := f.Volumes[name]; !ok {
				return nil, nil, errors.New("Error: No such volume: " + name)
			}
			for _, c := range f.Containers {
				for _, m := range c.Mounts {
					if m["Name"] == name {
						return nil, nil, errors.New("volume is in use")
					}
				}
			}
			delete(f.Volumes, name)
			delete(f.VolumeAt, name)
		}
		return nil, nil, nil
	case "create", "run":
		c, image, argv, err := f.parseCreate(args)
		if err != nil {
			return nil, nil, err
		}
		if args[0] == "run" {
			if f.RunOnce == nil {
				return nil, nil, errors.New("no run handler")
			}
			out, code := f.RunOnce(c.Networks[0], argv)
			if code != 0 {
				return []byte(out), nil, ExitError{code}
			}
			return []byte(out), nil, nil
		}
		if _, ok := f.Images[image]; !ok && !strings.HasPrefix(image, "atl/") {
			return nil, nil, errors.New("No such image: " + image)
		}
		if f.find(c.Name) != nil {
			return nil, nil, errors.New("Conflict. The container name is already in use")
		}
		f.n++
		c.ID = fmt.Sprintf("%064x", f.n)
		f.Containers[c.ID] = c
		if f.Tamper != nil {
			f.Tamper(c)
		}
		return []byte(c.ID + "\n"), nil, nil
	case "start", "stop", "kill", "rm":
		c := f.find(args[len(args)-1])
		if c == nil {
			if args[0] == "rm" {
				return nil, nil, nil
			}
			return nil, nil, errors.New("No such container")
		}
		switch args[0] {
		case "start":
			if len(args) == 3 && args[1] == "--attach" {
				c.Exited = true
				if f.Attached != nil {
					out, code := f.Attached(c)
					c.ExitCode = code
					if code != 0 {
						return []byte(out), nil, ExitError{code}
					}
					return []byte(out), nil, nil
				}
				return nil, nil, nil
			}
			c.Running = true
		case "stop", "kill":
			c.Running, c.Exited = false, true
		case "rm":
			if c.Running && args[1] != "--force" {
				return nil, nil, errors.New("cannot remove a running container")
			}
			delete(f.Containers, c.ID)
		}
		return nil, nil, nil
	case "exec":
		i := 1
		if args[1] == "-i" {
			i = 2
		}
		c := f.find(args[i])
		if c == nil || !c.Running {
			return nil, nil, errors.New("container not running")
		}
		if f.Exec == nil {
			return nil, nil, ExitError{127}
		}
		out, code := f.Exec(c, args[i+1:], stdin)
		if code != 0 {
			return []byte(out), nil, ExitError{code}
		}
		return []byte(out), nil, nil
	case "ps":
		var ids []string
		if strings.Contains(args[len(args)-1], ".Label \"atl.managed\"") {
			for id, c := range f.Containers {
				state := "created"
				if c.Running {
					state = "running"
				} else if c.Exited {
					state = "exited"
				}
				ids = append(ids, strings.Join([]string{id, c.Name, c.Labels["atl.managed"], state}, "|"))
			}
			return []byte(strings.Join(ids, "\n")), nil, nil
		}
		var filters []string
		for i := 0; i < len(args); i++ {
			if args[i] == "--filter" {
				filters = append(filters, strings.TrimPrefix(args[i+1], "label="))
			}
		}
		for id, c := range f.Containers {
			ok := true
			for _, fl := range filters {
				if vol, isVol := strings.CutPrefix(fl, "volume="); isVol {
					found := false
					for _, m := range c.Mounts {
						if m["Name"] == vol {
							found = true
						}
					}
					if !found {
						ok = false
					}
					continue
				}
				if anc, isAnc := strings.CutPrefix(fl, "ancestor="); isAnc {
					if f.Images[c.Image] != anc && c.Image != anc {
						ok = false
					}
					continue
				}
				k, v, _ := strings.Cut(fl, "=")
				if c.Labels[k] != v {
					ok = false
				}
			}
			if ok {
				ids = append(ids, id)
			}
		}
		return []byte(strings.Join(ids, "\n")), nil, nil
	case "container":
		if len(args) > 4 && args[2] == "--format" {
			c := f.find(args[4])
			if c == nil {
				return nil, nil, errors.New("Error: No such container: " + args[4])
			}
			if strings.Contains(args[3], "NetworkSettings") {
				nets := map[string]any{}
				for i, n := range c.Networks {
					nets[n] = map[string]string{"IPAddress": fmt.Sprintf("10.%d.0.%d", i+1, len(c.ID))}
				}
				b, _ := json.Marshal(nets)
				return b, nil, nil
			}
			b, _ := json.Marshal(c.Env)
			return b, nil, nil
		}
		var out []map[string]any
		for _, id := range args[2:] {
			c := f.find(id)
			if c == nil {
				return nil, nil, errors.New("No such container: " + id)
			}
			out = append(out, f.inspect(c))
		}
		b, _ := json.Marshal(out)
		return b, nil, nil
	}
	return nil, nil, fmt.Errorf("fake engine: unsupported %v", args)
}

func (f *FakeEngine) parseCreate(args []string) (*FakeContainer, string, []string, error) {
	c := &FakeContainer{Args: args, Labels: map[string]string{}, LogOptions: map[string]string{}}
	i := 1
	if args[0] == "run" {
		i = 2
	}
	for ; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "--") {
			break
		}
		switch a {
		case "--read-only":
			c.ReadOnly = true
			continue
		case "--init":
			continue
		case "--privileged":
			c.Privileged = true
			continue
		}
		v := args[i+1]
		i++
		switch a {
		case "--name":
			c.Name = v
		case "--log-driver":
			c.LogDriver = v
		case "--log-opt":
			k, val, _ := strings.Cut(v, "=")
			c.LogOptions[k] = val
		case "--network":
			c.Networks = append(c.Networks, v)
		case "--label":
			k, val, _ := strings.Cut(v, "=")
			c.Labels[k] = val
		case "--mount":
			m := map[string]any{"RW": true}
			for _, kv := range strings.Split(v, ",") {
				k, val, _ := strings.Cut(kv, "=")
				switch k {
				case "type":
					m["Type"] = val
				case "source":
					m["Source"] = val
					m["Name"] = val
				case "target":
					m["Destination"] = val
				case "readonly":
					m["RW"] = false
				}
			}
			if m["Type"] == "bind" {
				delete(m, "Name")
			} else {
				m["Source"] = "/var/lib/docker/volumes/" + m["Name"].(string)
			}
			c.Mounts = append(c.Mounts, m)
		case "--device":
			c.Devices = append(c.Devices, strings.Split(v, ":")[0])
		case "--publish":
			p := strings.Split(strings.TrimSuffix(v, "/tcp"), ":")
			c.Ports = append(c.Ports, p[0]+":"+p[1]+"->"+p[2]+"/tcp")
		case "--cap-add":
			c.CapAdd = append(c.CapAdd, v)
		case "--env-file":
			if b, err := os.ReadFile(v); err == nil {
				for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
					if l != "" {
						c.Env = append(c.Env, l)
					}
				}
			}
		}
	}
	if i >= len(args) {
		return nil, "", nil, errors.New("no image")
	}
	c.Image = args[i]
	c.Entrypoint = []string{"/fixture/entrypoint"}
	c.Cmd = append([]string{}, args[i+1:]...)
	return c, args[i], args[i+1:], nil
}

func (f *FakeEngine) inspect(c *FakeContainer) map[string]any {
	nets := map[string]any{}
	for _, n := range c.Networks {
		nets[n] = map[string]any{}
	}
	var devs []map[string]any
	for _, d := range c.Devices {
		devs = append(devs, map[string]any{"PathOnHost": d})
	}
	pb := map[string]any{}
	for _, p := range c.Ports {
		hp, cp, _ := strings.Cut(p, "->")
		ip, port, _ := strings.Cut(hp, ":")
		pb[cp] = []map[string]any{{"HostIp": ip, "HostPort": port}}
	}
	status := "created"
	if c.Running {
		status = "running"
	} else if c.Exited {
		status = "exited"
	}
	imageID := f.Images[c.Image]
	if imageID == "" {
		imageID = "sha256:local"
	}
	return map[string]any{"Id": c.ID, "Name": "/" + c.Name, "Image": imageID, "Args": c.Cmd,
		"Config": map[string]any{"Image": c.Image, "Labels": c.Labels, "Env": c.Env, "Cmd": c.Cmd, "Entrypoint": c.Entrypoint},
		"State":  map[string]any{"Status": status, "Running": c.Running, "ExitCode": c.ExitCode},
		"HostConfig": map[string]any{"Privileged": c.Privileged, "CapAdd": c.CapAdd, "CapDrop": []string{"ALL"},
			"SecurityOpt": []string{"no-new-privileges:true"}, "ReadonlyRootfs": c.ReadOnly, "NetworkMode": c.Networks[0],
			"Devices": devs, "PortBindings": pb, "LogConfig": map[string]any{"Type": c.LogDriver, "Config": c.LogOptions}},
		"Mounts": c.Mounts, "NetworkSettings": map[string]any{"Networks": nets}}
}
