package atl

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestPersonalBrowserHandoffUsesExactLoopbackRelay(t *testing.T) {
	base := "http://127.0.0.1:18789/#bootstrapToken=single-use&bootstrapProfile=owner&gatewayUrl=ws%3A%2F%2F127.0.0.1%3A18789"
	report := func(raw string) []byte {
		t.Helper()
		body, err := json.Marshal(map[string]any{"ok": true, "browserUrl": raw, "browserBootstrapExpiresAtMs": time.Now().Add(time.Minute).UnixMilli(), "url": "http://127.0.0.1:18789/#token=shared-secret"})
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	out, err := parsePersonalBrowserHandoff(report(base), 18789, 40900)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(out)
	if err != nil || u.Host != "127.0.0.1:40900" || strings.Contains(out, "shared-secret") {
		t.Fatal("dashboard handoff used an incorrect host or secret")
	}
	fragment, err := url.ParseQuery(u.Fragment)
	if err != nil || fragment.Get("gatewayUrl") != "ws://127.0.0.1:40900" || fragment.Get("bootstrapToken") != "single-use" {
		t.Fatal("dashboard handoff missing the pinned browser bootstrap")
	}
	for _, changed := range []string{
		strings.Replace(base, "http://127.0.0.1:", "http://example.org:", 1),
		strings.Replace(base, "127.0.0.1%3A18789", "127.0.0.1%3A8080", 1),
		base + "&token=shared-secret",
		base + "&bootstrapToken=duplicate",
	} {
		if _, err := parsePersonalBrowserHandoff(report(changed), 18789, 40900); err == nil {
			t.Fatal("unverified personal browser handoff was accepted")
		}
	}
}
