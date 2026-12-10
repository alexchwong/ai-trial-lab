package installer

import (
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

func TestInstallerConfigurationUsesSeparatePrivatePolicy(t *testing.T) {
	lock, err := LoadLock()
	if err != nil {
		t.Fatal(err)
	}
	const pluginPath = "plugins.enabled"
	lock.InstallerConfig = []ConfigEntry{{Path: pluginPath, Value: true}}
	ordinary := lock.InstallerConfig
	if err != nil || len(ordinary) != 1 || ordinary[0].Value != true {
		t.Fatalf("ordinary installer did not use its own configuration: %v", err)
	}
	private := lock.PrivateInstallerConfig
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
