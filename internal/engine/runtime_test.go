package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func spec() *Spec {
	return &Spec{Name: "atl_app1_app", Image: "ghcr.io/x/y@sha256:" + strings.Repeat("a", 64), Network: "atl_app_app1",
		Binds:   []Bind{{Source: "/home/u/in", Target: "/in", ReadOnly: true}},
		Volumes: []VolumeMount{{Name: "atl_app1_data", Target: "/data"}},
		Devices: []Device{{Path: "/dev/dri/renderD129", GroupGID: 44}},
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
		"--log-driver json-file", "--log-opt max-size=10m", "--log-opt max-file=3",
		"readonly", "--device /dev/dri/renderD129:/dev/dri/renderD129:rw", "--group-add 44", "--publish 127.0.0.1:41000:80/tcp", "--env-file /run/env"} {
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

type loggingRunner struct {
	calls       []string
	inspect     string
	startStderr string
	startErr    error
}

func (r *loggingRunner) Run(_ context.Context, _ []byte, args ...string) ([]byte, []byte, error) {
	r.calls = append(r.calls, args[0])
	switch args[0] {
	case "create":
		return []byte("new-id"), nil, nil
	case "container":
		return []byte(r.inspect), nil, nil
	case "start":
		return nil, []byte(r.startStderr), r.startErr
	default:
		return nil, nil, nil
	}
}

func TestStartPreservesDaemonErrorAndObservedContainer(t *testing.T) {
	failed := errors.New("failed to start containers: failed-id")
	r := &loggingRunner{
		startErr:    failed,
		startStderr: "Error response from daemon: listen failed: address already in use\nfailed to start containers: failed-id\n",
		inspect: `[{
			"Id":"failed-id",
			"Config":{"Labels":{"atl.managed":"true","atl.role":"publish"}},
			"State":{"Error":"socket unavailable for token=privateValue123"},
			"HostConfig":{"PortBindings":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"41000"}]}}
		}]`,
	}
	err := (Engine{R: r}).Start(context.Background(), "failed-id")
	if !errors.Is(err, failed) || strings.Join(r.calls, ",") != "start,container" {
		t.Fatalf("start returned %v after %q", err, r.calls)
	}
	for _, want := range []string{"address already in use", `role="publish"`, `ports="127.0.0.1:41000->8080/tcp"`, `state_error="socket unavailable for token=[REDACTED]"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "privateValue123") {
		t.Fatal("start error contained an unredacted credential")
	}
}

func TestCreateChecksObservedLogPolicyBeforeAddingNetworks(t *testing.T) {
	for _, tc := range []struct {
		name, inspect, calls string
		ok                   bool
	}{
		{"matching", `[{"Id":"new-id","HostConfig":{"LogConfig":{"Type":"json-file","Config":{"max-file":"3","max-size":"10m"}}}}]`, "create,container,network", true},
		{"unbounded", `[{"Id":"new-id","HostConfig":{"LogConfig":{"Type":"json-file","Config":{}}}}]`, "create,container", false},
		{"different target", `[{"Id":"other-id","HostConfig":{"LogConfig":{"Type":"json-file","Config":{"max-file":"3","max-size":"10m"}}}}]`, "create,container", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &loggingRunner{inspect: tc.inspect}
			s := spec()
			s.Env = nil
			s.ExtraNetworks = []string{"atl_additional"}
			id, err := (Engine{R: r}).Create(context.Background(), s, "")
			if id != "new-id" || (err == nil) != tc.ok || strings.Join(r.calls, ",") != tc.calls {
				t.Fatalf("got ID %q, error %v, calls %v", id, err, r.calls)
			}
		})
	}
}
