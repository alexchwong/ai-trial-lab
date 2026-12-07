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
