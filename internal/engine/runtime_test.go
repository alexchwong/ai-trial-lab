package engine

import (
	"strings"
	"testing"
)

func spec() *Spec {
	return &Spec{Name: "atl_app1_app", Image: "ghcr.io/x/y@sha256:" + strings.Repeat("a", 64), Network: "atl_app_app1",
		Binds:   []Bind{{Source: "/home/u/in", Target: "/in", ReadOnly: true}},
		Volumes: []VolumeMount{{Name: "atl_app1_data", Target: "/data"}},
		Devices: []Device{{Path: "/dev/dri/renderD128", GroupGID: 992}},
		Publish: []Publish{{HostPort: 41000, ContainerPort: 80}},
		Env:     map[string]string{"A": "secret-value"},
		Labels:  map[string]string{LabelManaged: "true", LabelApp: "app1", LabelRole: "app"}}
}

func TestCreateArgsHardening(t *testing.T) {
	a, err := CreateArgs(spec(), "/run/env")
	if err != nil {
		t.Fatal(err)
	}
	j := strings.Join(a, " ")
	for _, want := range []string{"--cap-drop ALL", "--security-opt no-new-privileges:true", "--read-only", "--network atl_app_app1",
		"readonly", "--device /dev/dri/renderD128:/dev/dri/renderD128:rw", "--group-add 992", "--publish 127.0.0.1:41000:80/tcp", "--env-file /run/env"} {
		if !strings.Contains(j, want) {
			t.Errorf("missing %q in %s", want, j)
		}
	}
	if strings.Contains(j, "secret-value") {
		t.Fatal("environment value leaked into argv")
	}
	for _, bad := range []func(s *Spec){
		func(s *Spec) { s.Image = "ghcr.io/x/y:latest" },
		func(s *Spec) { s.Network = "host" },
		func(s *Spec) { s.Network = "bridge" },
		func(s *Spec) { s.Binds = append(s.Binds, Bind{Source: "/var/run/docker.sock", Target: "/s"}) },
		func(s *Spec) { s.Binds = append(s.Binds, Bind{Source: "/", Target: "/host"}) },
		func(s *Spec) { s.Binds = append(s.Binds, Bind{Source: "/x/../etc", Target: "/e"}) },
		func(s *Spec) { s.Devices = []Device{{Path: "/dev/mem"}} },
		func(s *Spec) { s.Volumes = []VolumeMount{{Name: "other", Target: "/v"}} },
		func(s *Spec) { s.Labels = map[string]string{} },
		func(s *Spec) { s.Binds = append(s.Binds, Bind{Source: "/a", Target: "/in"}) },
	} {
		s := spec()
		bad(s)
		if _, err := CreateArgs(s, ""); err == nil {
			t.Errorf("unsafe spec accepted: %+v", s)
		}
	}
}

func TestVerifyDetectsDrift(t *testing.T) {
	x := Expect{ImageID: "sha256:i", Binds: []Bind{{Source: "/in", Target: "/in", ReadOnly: true}},
		Devices: []string{}, Ports: []string{}, Networks: []string{"atl_app_a"}}
	ok := Container{ImageID: "sha256:i", CapDrop: []string{"ALL"}, SecurityOpt: []string{"no-new-privileges:true"},
		ReadonlyRootfs: true, NetworkMode: "atl_app_a", Networks: []string{"atl_app_a"},
		Mounts: []Mount{{Type: "bind", Source: "/in", Destination: "/in"}, {Type: "tmpfs", Destination: "/tmp", RW: true}}}
	if bad := Verify(ok, x); len(bad) != 0 {
		t.Fatal(bad)
	}
	c := ok
	c.Mounts = []Mount{{Type: "bind", Source: "/in", Destination: "/in", RW: true}, {Type: "bind", Source: "/home", Destination: "/h"}}
	c.Privileged = true
	c.Ports = []string{"0.0.0.0:80->80/tcp"}
	c.ImageID = "sha256:other"
	bad := strings.Join(Verify(c, x), ";")
	for _, want := range []string{"privileged", "writable but approved read-only", "unapproved mount at /h", "beyond loopback", "image sha256:other"} {
		if !strings.Contains(bad, want) {
			t.Errorf("missing %q in %s", want, bad)
		}
	}
}
