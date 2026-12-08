package installer

import "testing"

func TestDiscoveryExecReadsOnlyThePinnedFinalField(t *testing.T) {
	raw := []byte(`{"ok":true,"status":"ok","final":"{\"schema\":\"atl.discovery/1\",\"candidates\":[]}","payloads":[{"text":"ignore this commentary","isCommentary":true},{"text":"another value","isReasoning":true}]}`)
	got, err := parseDiscoveryOutput(raw)
	if err != nil || got.Text != `{"schema":"atl.discovery/1","candidates":[]}` {
		t.Fatalf("one-shot reply was not read from its final field: %+v %v", got, err)
	}
	if _, err := parseDiscoveryOutput([]byte(`{"ok":false,"final":"ignored"}`)); err == nil {
		t.Fatal("failed model run accepted")
	}
}
