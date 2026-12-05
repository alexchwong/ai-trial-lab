package redact

import (
	"strings"
	"testing"
)

func TestRedact(t *testing.T) {
	r := Redactor{Paths: map[string]string{"/home/u/.local/share/ailab/private": "<private>"}}
	in := `key sk-or-v1-abcdef0123456789abcdef Authorization: Bearer abcdefghijklmnop0123 https://auth.openai.com/oauth/authorize?code=xyz&state=abc
	/home/u/.local/share/ailab/private/Inbox/report.pdf api_key=SECRETSECRET123 eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.abcdefghijklmnop`
	out := r.String(in)
	for _, leak := range []string{"abcdef0123456789abcdef", "abcdefghijklmnop0123", "code=xyz", "/home/u/.local/share/ailab/private", "SECRETSECRET123", "eyJhbGci"} {
		if strings.Contains(out, leak) {
			t.Errorf("leaked %q in %s", leak, out)
		}
	}
	if !strings.Contains(out, "<private>/Inbox") {
		t.Fatal(out)
	}
}
