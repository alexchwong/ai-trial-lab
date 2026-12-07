package installer

import (
	"context"
	"errors"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"strings"
	"testing"
)

func TestLockLoads(t *testing.T) {
	l, err := LoadLock()
	if err != nil {
		t.Fatal(err)
	}
	if l.Qualified {
		t.Fatal("lock marked qualified without Gate A evidence")
	}
	for _, k := range []string{"chatgpt_subscription", "claude_subscription", "openrouter", "local"} {
		if _, ok := l.ModelPrefix[k]; !ok {
			t.Errorf("no model prefix for %s", k)
		}
	}
	joined := strings.Join(l.AgentArgv, " ")
	if !strings.Contains(joined, "--json") || !strings.Contains(joined, "{session}") || strings.Contains(joined, "--deliver") {
		t.Fatalf("agent argv %q", joined)
	}
}

func TestParseAgentOutput(t *testing.T) {
	gw := `{"result":{"payloads":[{"text":"hello"},{"text":"world"}],"meta":{"durationMs":3}}}`
	r, err := ParseAgentOutput([]byte("log line\n" + gw))
	if err != nil || r.Text != "hello\nworld" {
		t.Fatalf("%v %+v", err, r)
	}
	local := `{"payloads":[{"text":"x"}],"meta":{"durationMs":1}}`
	if r, err := ParseAgentOutput([]byte(local)); err != nil || r.Text != "x" {
		t.Fatal(err)
	}
	if _, err := ParseAgentOutput([]byte(`{"ok":false,"error":{"type":"cli_error","message":"auth required"}}`)); err == nil || !strings.Contains(err.Error(), "auth required") {
		t.Fatal(err)
	}
	if _, err := ParseAgentOutput([]byte(`not json`)); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestParseReply(t *testing.T) {
	r, err := ParseReply("Sure:\n```json\n{\"type\":\"clarification\",\"question\":\"Which edition?\"}\n```")
	if err != nil || r.Question != "Which edition?" {
		t.Fatal(err)
	}
	for _, bad := range []string{`{"type":"proposal"}`, `{"type":"run_shell","cmd":"rm -rf /"}`, `{"type":"clarification","question":"x","extra":1}`, `no json`} {
		if _, err := ParseReply(bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

// drainLines must read to EOF even past overlong lines (never leaving a
// stream undrained, which would deadlock the child), truncating them.
func TestDrainLinesTruncatesAndDrains(t *testing.T) {
	in := strings.Repeat("x", 10000) + "\nshort\r\nlast"
	var got []string
	drainLines(strings.NewReader(in), 64, func(s string) { got = append(got, s) })
	if len(got) != 3 || len(got[0]) != 64 || got[1] != "short" || got[2] != "last" {
		t.Fatalf("%d lines: %q", len(got), got)
	}
}

type stoppedGateway struct {
	t *testing.T
}

func (g stoppedGateway) Run(_ context.Context, _ []byte, args ...string) ([]byte, []byte, error) {
	g.t.Helper()
	if args[len(args)-1] != "exact-container-id" {
		g.t.Fatalf("used name or different identity: %q", args)
	}
	switch args[0] {
	case "container":
		return []byte(`[{"Id":"exact-container-id","State":{"Status":"exited","ExitCode":78}}]`), nil, nil
	case "logs":
		return []byte("Missing config. Sensitive value sample-private-payload"), nil, nil
	default:
		g.t.Fatalf("unexpected engine command after observing exit: %q", args)
		return nil, nil, nil
	}
}

func TestWaitHealthyDiagnosesExitWithoutDisclosingLogs(t *testing.T) {
	lock, err := LoadLock()
	if err != nil {
		t.Fatal(err)
	}
	a := Adapter{E: engine.Engine{R: stoppedGateway{t}}, Lock: lock, Image: "test-image"}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var startup *StartupError
	err = a.waitHealthy(ctx, "exact-container-id")
	if !errors.As(err, &startup) || !strings.Contains(startup.Reason, "configuration is missing") ||
		!strings.Contains(startup.Detail, "exit 78") || strings.Contains(startup.Detail, "sample-private-payload") {
		t.Fatalf("unexpected diagnosis: %#v / %v", startup, err)
	}
}

func TestInstallerConfigurationUsesSeparatePrivatePolicy(t *testing.T) {
	lock, err := LoadLock()
	if err != nil {
		t.Fatal(err)
	}
	const pluginPath = "plugins.enabled"
	lock.InstallerConfig = []ConfigEntry{{Path: pluginPath, Value: true}}
	ordinary, err := lock.instanceConfig(Installer)
	if err != nil || len(ordinary) != 1 || ordinary[0].Value != true {
		t.Fatalf("ordinary installer did not use its own configuration: %v", err)
	}
	private, err := lock.instanceConfig(PrivateInstaller)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range private {
		if c.Path == pluginPath {
			if c.Value != false {
				t.Fatal("ordinary installer plugin policy reached the private installer")
			}
			return
		}
	}
	t.Fatal("private installer lacks an explicit plugin denial")
}
