// Package redact removes credentials, auth URLs and private paths from text
// before it is logged, audited or exported in diagnostics.
package redact

import (
	"regexp"
	"strings"
)

var patterns = []struct {
	re  *regexp.Regexp
	rep string
}{
	{regexp.MustCompile(`sk-or-v1-[A-Za-z0-9]{8,}`), "[REDACTED_OPENROUTER_KEY]"},
	{regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]{8,}`), "[REDACTED_ANTHROPIC_KEY]"},
	{regexp.MustCompile(`sk-(proj-)?[A-Za-z0-9_-]{16,}`), "[REDACTED_KEY]"},
	{regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}`), "[REDACTED_GITHUB_TOKEN]"},
	{regexp.MustCompile(`(?i)(authorization|bearer|token|api[_-]?key|secret|password|cookie|session)(["']?\s*[:=]\s*["']?|\s+)[A-Za-z0-9._~+/=-]{8,}`), "$1$2[REDACTED]"},
	{regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`), "[REDACTED_JWT]"},
	{regexp.MustCompile(`(?i)([?&](code|state|token|access_token|refresh_token|id_token|t)=)[^&\s"']+`), "$1[REDACTED]"},
	{regexp.MustCompile(`(?i)https?://[^\s"']*(oauth|authorize|login|callback)[^\s"']*`), "[REDACTED_AUTH_URL]"},
}

// Redactor also replaces configured private path prefixes.
type Redactor struct {
	Paths map[string]string // prefix → placeholder, e.g. /home/u/.local/share/ailab/private → <private>
}

// String redacts s.
func (r Redactor) String(s string) string {
	for _, p := range patterns {
		s = p.re.ReplaceAllString(s, p.rep)
	}
	for prefix, ph := range r.Paths {
		if prefix != "" {
			s = strings.ReplaceAll(s, prefix, ph)
		}
	}
	return s
}

// String redacts with no path rules.
func String(s string) string { return Redactor{}.String(s) }
