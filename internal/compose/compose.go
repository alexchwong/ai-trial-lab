// Package compose generates Compose projects from validated, approved
// plans. Agents never submit Compose; this generator is the only source.
// Compose accepts JSON, so the output is JSON written deterministically.
package compose

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/recipe"
)

// Input is everything needed to render one app instance.
type Input struct {
	Project     string            // compose project name
	AppID       string
	Profile     string            // cloud or private
	PlanID      string
	Recipe      *recipe.Recipe
	Images      map[int]string    // artifact index → digest-pinned reference
	FolderPaths map[string]string // folder role → host path
	AuthRoot    string            // host dir for auth managed paths
	HostPorts   map[string]int    // "service/containerPort" → loopback host port
	SecretFiles map[string]string // secret ref → host file (owner-only)
	EnvFiles    map[string]string // service → env file holding only that app's key
	UID, GID    int
	// Private relay
	HelperImage string
	RelayPort   int
	RelayToken  string // host path of the relay token file
	RelayAllow  []string
	RelayOrigin string // the private zone's own origin
	AuthOrigin  string // management origin allowed to hand over the relay sign-in
	// Model file to mount read-only for services with ModelTarget.
	ModelPath string
	// Adapter channel for curated master-agent services.
	AdapterSocket, AdapterToken, AgentBinary string
}

// Rendered is the generated project.
type Rendered struct {
	JSON     []byte
	Volumes  []string
	Warnings []string
}

// Render builds the compose document.
func Render(in Input) (Rendered, error) {
	r := in.Recipe
	if r.InstallKind != recipe.KindContainer {
		return Rendered{}, fmt.Errorf("recipe %s is not a container recipe", r.ID)
	}
	private := in.Profile == "private"
	netName := "ailab-" + in.Profile + "-" + in.AppID
	doc := map[string]any{"name": in.Project}
	services := map[string]any{}
	volumes := map[string]any{}
	var vols []string
	labels := map[string]string{"ailab.app": in.AppID, "ailab.profile": in.Profile, "ailab.plan": in.PlanID, "ailab.managed": "true"}

	for _, s := range r.Services {
		img, ok := in.Images[s.Artifact]
		if !ok || !strings.Contains(img, "@sha256:") && !strings.HasPrefix(img, "sha256:") && !strings.HasPrefix(img, "ailab/") {
			return Rendered{}, fmt.Errorf("service %s: image is not digest-pinned (%q)", s.Name, img)
		}
		svc := map[string]any{
			"image":        img,
			"labels":       labels,
			"cap_drop":     []string{"ALL"},
			"security_opt": []string{"no-new-privileges:true"},
			"init":         true,
			"pids_limit":   1024,
			"restart":      "unless-stopped",
			"pull_policy":  "never", // images are staged and verified before create
		}
		exc := map[string]bool{}
		for _, e := range s.HardeningExceptions {
			exc[e] = true
		}
		switch {
		case exc["root_user"]:
		case s.User != "":
			svc["user"] = s.User
		default:
			svc["user"] = fmt.Sprintf("%d:%d", in.UID, in.GID)
		}
		var capAdd []string
		if exc["chown_capability"] {
			capAdd = append(capAdd, "CHOWN")
		}
		if exc["setuid_capability"] {
			capAdd = append(capAdd, "SETUID", "SETGID")
		}
		if len(capAdd) > 0 {
			svc["cap_add"] = capAdd
		}
		ro := !exc["writable_root"]
		if s.ReadOnlyRoot != nil && !*s.ReadOnlyRoot && !exc["writable_root"] {
			return Rendered{}, fmt.Errorf("service %s: writable root requires the declared writable_root exception", s.Name)
		}
		svc["read_only"] = ro
		tmpfs := append([]string{"/tmp"}, s.Tmpfs...)
		svc["tmpfs"] = tmpfs
		if len(s.Command) > 0 {
			svc["command"] = s.Command
		}
		if len(s.Env) > 0 {
			svc["environment"] = s.Env
		}
		if ef, ok := in.EnvFiles[s.Name]; ok {
			svc["env_file"] = []string{ef}
		}
		var binds []any
		for _, m := range r.Mounts {
			if m.Service != "" && m.Service != s.Name {
				continue
			}
			src, ok := in.FolderPaths[m.Folder]
			if !ok {
				return Rendered{}, fmt.Errorf("folder role %s has no path", m.Folder)
			}
			binds = append(binds, map[string]any{"type": "bind", "source": src, "target": m.Target, "read_only": m.Access == "read",
				"bind": map[string]any{"create_host_path": false}})
		}
		if s.ModelTarget != "" {
			if in.ModelPath == "" {
				return Rendered{}, fmt.Errorf("service %s needs a model", s.Name)
			}
			binds = append(binds, map[string]any{"type": "bind", "source": in.ModelPath, "target": s.ModelTarget, "read_only": true,
				"bind": map[string]any{"create_host_path": false}})
		}
		if s.Adapter && !private && in.AdapterSocket != "" {
			for _, b := range [][2]string{{in.AdapterSocket, "/run/ailab/adapter.sock"}, {in.AdapterToken, "/run/ailab/adapter-token"}, {in.AgentBinary, "/run/ailab/ailab-agent"}} {
				binds = append(binds, map[string]any{"type": "bind", "source": b[0], "target": b[1], "read_only": b[1] != "/run/ailab/adapter.sock",
					"bind": map[string]any{"create_host_path": false}})
			}
		}
		for _, mp := range r.ManagedPaths {
			if mp.Service != "" && mp.Service != s.Name {
				continue
			}
			if mp.Kind == "auth" {
				src := filepath.Join(in.AuthRoot, in.AppID, mp.Name)
				binds = append(binds, map[string]any{"type": "bind", "source": src, "target": mp.Target, "read_only": false,
					"bind": map[string]any{"create_host_path": false}})
				continue
			}
			vn := strings.ReplaceAll("ailab_"+in.Profile+"_"+in.AppID+"_"+mp.Name, "-", "_")
			volumes[vn] = map[string]any{"name": vn, "labels": labels}
			vols = append(vols, vn)
			binds = append(binds, map[string]any{"type": "volume", "source": vn, "target": mp.Target})
		}
		if len(binds) > 0 {
			svc["volumes"] = binds
		}
		var secretMounts []any
		for _, sr := range r.Secrets {
			if sr.Service != "" && sr.Service != s.Name || sr.File == "" {
				continue
			}
			if _, ok := in.SecretFiles[sr.Ref]; !ok {
				continue // not granted: the app starts without it
			}
			secretMounts = append(secretMounts, map[string]any{"source": "ailab_" + sr.Ref, "target": sr.File})
		}
		if len(secretMounts) > 0 {
			svc["secrets"] = secretMounts
		}
		if private {
			svc["networks"] = []string{"private_net"}
			// No published ports: the browser reaches private UIs only through the relay.
		} else {
			svc["networks"] = []string{"app_net"}
			var ports []string
			for _, p := range s.Ports {
				hp := in.HostPorts[fmt.Sprintf("%s/%d", s.Name, p.Container)]
				if hp == 0 {
					return Rendered{}, fmt.Errorf("no host port assigned for %s/%d", s.Name, p.Container)
				}
				ports = append(ports, fmt.Sprintf("127.0.0.1:%d:%d", hp, p.Container))
			}
			if len(ports) > 0 {
				svc["ports"] = ports
			}
		}
		services[s.Name] = svc
	}
	secrets := map[string]any{}
	for ref, f := range in.SecretFiles {
		secrets["ailab_"+ref] = map[string]any{"file": f}
	}
	nets := map[string]any{}
	if private {
		nets["private_net"] = map[string]any{"name": netName, "internal": true, "labels": labels}
		if in.RelayPort > 0 {
			if in.HelperImage == "" || in.RelayToken == "" {
				return Rendered{}, fmt.Errorf("private relay needs helper image and token file")
			}
			up := fmt.Sprintf("%s:%d", r.UI.Service, r.UI.Port)
			args := []string{"relay", "--listen", ":8080", "--upstream", up, "--token-file", "/run/ailab/relay-token",
				"--origin", in.RelayOrigin, "--auth-origin", in.AuthOrigin}
			for _, a := range in.RelayAllow {
				args = append(args, "--allow", a)
			}
			services["ailab-relay"] = map[string]any{
				"image": in.HelperImage, "labels": labels, "command": args,
				"cap_drop": []string{"ALL"}, "security_opt": []string{"no-new-privileges:true"},
				"read_only": true, "user": fmt.Sprintf("%d:%d", in.UID, in.GID), "pull_policy": "never",
				"restart": "unless-stopped",
				"networks": []string{"private_net", "relay_edge"},
				"ports":    []string{fmt.Sprintf("127.0.0.1:%d:8080", in.RelayPort)},
				"volumes": []any{map[string]any{"type": "bind", "source": in.RelayToken, "target": "/run/ailab/relay-token", "read_only": true}},
			}
			nets["relay_edge"] = map[string]any{"name": netName + "-edge", "labels": labels}
		}
	} else {
		nets["app_net"] = map[string]any{"name": netName, "labels": labels}
	}
	doc["services"] = services
	doc["networks"] = nets
	if len(volumes) > 0 {
		doc["volumes"] = volumes
	}
	if len(secrets) > 0 {
		doc["secrets"] = secrets
	}
	b, err := json.MarshalIndent(doc, "", "  ") // map keys are sorted: deterministic
	if err != nil {
		return Rendered{}, err
	}
	sort.Strings(vols)
	return Rendered{JSON: b, Volumes: vols}, nil
}

// Audit checks a rendered document against the lab's hard rules. It is run
// on every generated file before use, independently of Render.
func Audit(doc []byte) []string {
	var d struct {
		Services map[string]map[string]any `json:"services"`
		Networks map[string]map[string]any `json:"networks"`
	}
	if err := json.Unmarshal(doc, &d); err != nil {
		return []string{"not valid JSON: " + err.Error()}
	}
	var probs []string
	for name, s := range d.Services {
		if v, _ := s["privileged"].(bool); v {
			probs = append(probs, name+": privileged mode")
		}
		for _, k := range []string{"network_mode", "pid", "ipc", "userns_mode"} {
			if v, ok := s[k].(string); ok && strings.HasPrefix(v, "host") {
				probs = append(probs, name+": "+k+"=host")
			}
		}
		if cd, _ := s["cap_drop"].([]any); len(cd) == 0 || cd[0] != "ALL" {
			probs = append(probs, name+": capabilities not dropped")
		}
		if so, _ := s["security_opt"].([]any); !containsAny(so, "no-new-privileges:true") {
			probs = append(probs, name+": no-new-privileges missing")
		}
		if ps, ok := s["ports"].([]any); ok {
			for _, p := range ps {
				if ps, _ := p.(string); !strings.HasPrefix(ps, "127.0.0.1:") {
					probs = append(probs, name+": port not bound to loopback: "+ps)
				}
			}
		}
		if vs, ok := s["volumes"].([]any); ok {
			for _, v := range vs {
				m, _ := v.(map[string]any)
				src, _ := m["source"].(string)
				if strings.Contains(src, "docker.sock") || src == "/" || src == homeDir() {
					probs = append(probs, name+": forbidden mount source "+src)
				}
			}
		}
	}
	return probs
}

func containsAny(xs []any, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func homeDir() string {
	h, _ := os.UserHomeDir()
	if h == "" {
		return "\x00"
	}
	return h
}
