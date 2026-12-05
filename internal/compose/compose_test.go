package compose

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/recipe"
)

func rc(profile string) *recipe.Recipe {
	return &recipe.Recipe{ID: "app", InstallKind: recipe.KindContainer, Profiles: []string{profile},
		UI:        recipe.UI{Type: "browser", Service: "web", Port: 80},
		Artifacts: []recipe.Artifact{{Kind: "oci", Ref: "x"}},
		Services:  []recipe.Service{{Name: "web", Artifact: 0, Ports: []recipe.Port{{Container: 80}}}},
		Mounts:    []recipe.Mount{{Folder: "app_inbox", Target: "/in", Access: "read"}, {Folder: "app_outbox", Target: "/out", Access: "read_write"}},
		ManagedPaths: []recipe.ManagedPath{{Name: "data", Target: "/data", Kind: "app_data"}}}
}

func input(profile string) Input {
	return Input{Project: "ailab-app", AppID: "app", Profile: profile, PlanID: "p", Recipe: rc(profile),
		Images: map[int]string{0: "x@sha256:" + strings.Repeat("a", 64)}, FolderPaths: map[string]string{"app_inbox": "/l/in", "app_outbox": "/l/out"},
		HostPorts: map[string]int{"web/80": 40001}, UID: 1000, GID: 1000, AuthRoot: "/auth",
		HelperImage: "ailab/helper:t", RelayPort: 40002, RelayToken: "/run/tok", RelayOrigin: "http://private.localhost:40002", AuthOrigin: "http://lab.localhost:1"}
}

func TestCloudHardening(t *testing.T) {
	r, err := Render(input("cloud"))
	if err != nil {
		t.Fatal(err)
	}
	if p := Audit(r.JSON); len(p) > 0 {
		t.Fatal(p)
	}
	var d map[string]any
	_ = json.Unmarshal(r.JSON, &d)
	web := d["services"].(map[string]any)["web"].(map[string]any)
	if web["read_only"] != true || web["user"] != "1000:1000" || web["ports"].([]any)[0] != "127.0.0.1:40001:80" {
		t.Fatalf("hardening missing: %v", web)
	}
	vols := web["volumes"].([]any)
	if vols[0].(map[string]any)["read_only"] != true || vols[1].(map[string]any)["read_only"] != false {
		t.Fatal("mount access not applied")
	}
	if len(r.Volumes) != 1 {
		t.Fatal(r.Volumes)
	}
}

func TestRejectsTagOnlyImage(t *testing.T) {
	in := input("cloud")
	in.Images[0] = "nginx:latest"
	if _, err := Render(in); err == nil {
		t.Fatal("tag-only image accepted")
	}
}

func TestPrivateInternalNetworkAndRelay(t *testing.T) {
	r, err := Render(input("private"))
	if err != nil {
		t.Fatal(err)
	}
	var d map[string]any
	_ = json.Unmarshal(r.JSON, &d)
	nets := d["networks"].(map[string]any)
	if nets["private_net"].(map[string]any)["internal"] != true {
		t.Fatal("private network not internal")
	}
	svcs := d["services"].(map[string]any)
	if _, ok := svcs["web"].(map[string]any)["ports"]; ok {
		t.Fatal("private service publishes ports")
	}
	relay := svcs["ailab-relay"].(map[string]any)
	if relay["ports"].([]any)[0] != "127.0.0.1:40002:8080" {
		t.Fatal("relay not loopback-bound")
	}
	cmd := strings.Join(toStrings(relay["command"].([]any)), " ")
	if !strings.Contains(cmd, "--upstream web:80") || !strings.Contains(cmd, "--auth-origin http://lab.localhost:1") {
		t.Fatal(cmd)
	}
	if p := Audit(r.JSON); len(p) > 0 {
		t.Fatal(p)
	}
}

func TestAuditCatchesViolations(t *testing.T) {
	bad := `{"services":{"a":{"privileged":true,"network_mode":"host","ports":["0.0.0.0:80:80"],"cap_drop":["ALL"],"security_opt":["no-new-privileges:true"],
	"volumes":[{"type":"bind","source":"/var/run/docker.sock","target":"/s"}]}}}`
	p := strings.Join(Audit([]byte(bad)), ";")
	for _, w := range []string{"privileged", "network_mode=host", "loopback", "docker.sock"} {
		if !strings.Contains(p, w) {
			t.Errorf("audit missed %s: %s", w, p)
		}
	}
}

func toStrings(a []any) []string {
	var s []string
	for _, x := range a {
		s = append(s, x.(string))
	}
	return s
}
