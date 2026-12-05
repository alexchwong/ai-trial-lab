// Package testutil provides a fake docker CLI for executor and API tests.
package testutil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
)

// FakeDocker emulates the subset of the docker CLI the lab uses. On
// "compose up" it reads the generated project file and creates containers
// whose mounts match it, so mount verification exercises real output.
type FakeDocker struct {
	mu         sync.Mutex
	Calls      [][]string
	Images     map[string]string // ref → digest
	Containers map[string][]FakeContainer
	Volumes    map[string]map[string]string // name → labels
	Version    string
	FailPull   bool
	FailUp     bool
	FailExec   bool // compose exec (functional checks) fails
	Tamper     func(project string, cs []FakeContainer) []FakeContainer
}

// FakeContainer is one container.
type FakeContainer struct {
	ID, Service, Project, Image, State string
	Privileged                         bool
	Mounts                             []map[string]any
}

// NewFakeDocker returns a fake engine with a server version.
func NewFakeDocker() *FakeDocker {
	return &FakeDocker{Images: map[string]string{}, Containers: map[string][]FakeContainer{}, Volumes: map[string]map[string]string{}, Version: "29.1.0"}
}

// Run implements engine.Runner.
func (f *FakeDocker) Run(_ context.Context, stdin []byte, args ...string) ([]byte, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, args)
	j := strings.Join(args, " ")
	switch {
	case args[0] == "version":
		return []byte(fmt.Sprintf(`{"Server":{"Version":%q,"Os":"linux","Arch":"amd64"}}`, f.Version)), nil, nil
	case j == "compose version --short":
		return []byte("2.30.0\n"), nil, nil
	case args[0] == "context":
		return []byte("default|unix:///var/run/docker.sock\n"), nil, nil
	case args[0] == "image" && args[1] == "inspect":
		ref := args[len(args)-1]
		if d, ok := f.Images[ref]; ok {
			return []byte(fmt.Sprintf(`["x@%s"]|%s|1`, d, d)), nil, nil
		}
		for r, d := range f.Images {
			if strings.HasSuffix(ref, "@"+d) && strings.HasPrefix(ref, strings.Split(r, ":")[0]) {
				return []byte(fmt.Sprintf(`["x@%s"]|%s|1`, d, d)), nil, nil
			}
		}
		return nil, nil, errors.New("No such image")
	case args[0] == "pull":
		if f.FailPull {
			return nil, nil, errors.New("pull failed")
		}
		ref := args[len(args)-1]
		_, d, _ := strings.Cut(ref, "@")
		f.Images[ref] = d
		return nil, nil, nil
	case args[0] == "import":
		f.Images[args[len(args)-1]] = "sha256:helper"
		return nil, nil, nil
	case args[0] == "compose":
		return f.compose(args)
	case args[0] == "ps":
		project := strings.TrimPrefix(args[len(args)-1], "label=com.docker.compose.project=")
		var ids []string
		for _, c := range f.Containers[project] {
			ids = append(ids, c.ID)
		}
		return []byte(strings.Join(ids, "\n")), nil, nil
	case args[0] == "inspect":
		var out []map[string]any
		for _, cs := range f.Containers {
			for _, c := range cs {
				for _, id := range args[1:] {
					if id == c.ID {
						out = append(out, map[string]any{"Id": c.ID, "Name": "/" + c.ID, "Config": map[string]any{"Image": c.Image, "Labels": map[string]string{"com.docker.compose.service": c.Service, "com.docker.compose.project": c.Project}},
							"State": map[string]any{"Status": c.State}, "HostConfig": map[string]any{"Privileged": c.Privileged, "NetworkMode": "bridge", "ReadonlyRootfs": true}, "Mounts": c.Mounts})
					}
				}
			}
		}
		b, _ := json.Marshal(out)
		return b, nil, nil
	case args[0] == "volume" && args[1] == "ls":
		label := strings.TrimPrefix(args[len(args)-1], "label=ailab.app=")
		var vs []string
		for v, l := range f.Volumes {
			if l["ailab.app"] == label {
				vs = append(vs, v)
			}
		}
		return []byte(strings.Join(vs, "\n")), nil, nil
	case args[0] == "volume" && args[1] == "rm":
		delete(f.Volumes, args[2])
		return nil, nil, nil
	case args[0] == "run":
		return []byte(`{"ok":true}`), nil, nil
	case args[0] == "system":
		return []byte(`[]`), nil, nil
	case args[0] == "network":
		return nil, nil, nil
	}
	return nil, nil, fmt.Errorf("fake docker: unsupported %q", j)
}

func (f *FakeDocker) compose(args []string) ([]byte, []byte, error) {
	project, file := "", ""
	var rest []string
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--project-name":
			project = args[i+1]
			i++
		case "--file":
			file = args[i+1]
			i++
		default:
			rest = append(rest, args[i])
		}
	}
	switch rest[0] {
	case "up":
		if f.FailUp {
			return nil, nil, errors.New("compose up failed")
		}
		b, err := os.ReadFile(file)
		if err != nil {
			return nil, nil, err
		}
		var d struct {
			Services map[string]map[string]any `json:"services"`
			Volumes  map[string]map[string]any `json:"volumes"`
		}
		if err := json.Unmarshal(b, &d); err != nil {
			return nil, nil, err
		}
		var cs []FakeContainer
		for name, s := range d.Services {
			c := FakeContainer{ID: project + "-" + name, Service: name, Project: project, Image: fmt.Sprint(s["image"]), State: "running"}
			if v, _ := s["privileged"].(bool); v {
				c.Privileged = true
			}
			vols, _ := s["volumes"].([]any)
			for _, v := range vols {
				m := v.(map[string]any)
				ro, _ := m["read_only"].(bool)
				c.Mounts = append(c.Mounts, map[string]any{"Type": m["type"], "Source": m["source"], "Destination": m["target"], "RW": !ro})
			}
			cs = append(cs, c)
		}
		for vn, v := range d.Volumes {
			labels := map[string]string{}
			if l, ok := v["labels"].(map[string]any); ok {
				for k, x := range l {
					labels[k] = fmt.Sprint(x)
				}
			}
			f.Volumes[vn] = labels
		}
		if f.Tamper != nil {
			cs = f.Tamper(project, cs)
		}
		f.Containers[project] = cs
	case "down":
		delete(f.Containers, project)
	case "stop":
		for i := range f.Containers[project] {
			f.Containers[project][i].State = "exited"
		}
	case "start":
		for i := range f.Containers[project] {
			f.Containers[project][i].State = "running"
		}
	case "exec":
		if f.FailExec {
			return nil, nil, errors.New("exec failed")
		}
		return []byte("ok"), nil, nil
	}
	return nil, nil, nil
}

// Called reports whether any call starts with the given args.
func (f *FakeDocker) Called(prefix ...string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.Calls {
		if len(c) >= len(prefix) && strings.Join(c[:len(prefix)], " ") == strings.Join(prefix, " ") {
			return true
		}
	}
	return false
}
