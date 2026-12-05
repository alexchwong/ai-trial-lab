// Package diag exports one redacted diagnostics report (spec §9): versions,
// routes, operation steps, exit status, error text and checks. Prompts,
// file bodies, credentials, auth URLs and private paths are excluded.
package diag

import (
	"bytes"
	"encoding/json"
	"runtime"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/redact"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// Report is the export.
type Report struct {
	Generated  string           `json:"generated"`
	LabVersion string           `json:"lab_version"`
	Platform   string           `json:"platform"`
	Engine     any              `json:"engine"`
	Apps       []map[string]any `json:"apps"`
	Routes     []map[string]any `json:"routes"`
	Operations []map[string]any `json:"operations"`
	Checks     any              `json:"checks,omitempty"`
	Excluded   []string         `json:"excluded"`
}

// Build assembles a report from the store.
func Build(s *store.Store, r redact.Redactor, version string, engine any, checks any) ([]byte, error) {
	rep := Report{Generated: time.Now().UTC().Format(time.RFC3339), LabVersion: version, Platform: runtime.GOOS + "/" + runtime.GOARCH,
		Engine: engine, Checks: checks,
		Excluded: []string{"prompts", "file contents", "credentials and secret values", "authentication URLs", "private paths", "conversation histories"}}
	apps, err := s.DB.Query("SELECT id, profile, recipe_id, install_kind, state, installed_version, updated_at FROM app ORDER BY id")
	if err != nil {
		return nil, err
	}
	for _, a := range apps {
		rep.Apps = append(rep.Apps, map[string]any(a))
	}
	routes, _ := s.DB.Query("SELECT id, app_id, provider, kind, state, experimental, enabled FROM provider_route ORDER BY id")
	for _, x := range routes {
		rep.Routes = append(rep.Routes, map[string]any(x)) // secret_ref and cap values deliberately omitted
	}
	ops, _ := s.DB.Query("SELECT id, app_id, profile, kind, state, error, created_at, updated_at FROM operation ORDER BY created_at DESC LIMIT 50")
	for _, o := range ops {
		m := map[string]any(o)
		if e, ok := m["error"].(string); ok {
			m["error"] = r.String(e)
		}
		steps, _ := s.DB.Query("SELECT seq, name, state, detail, started_at, finished_at FROM operation_step WHERE operation_id=? ORDER BY seq", o.Str("id"))
		var ss []map[string]any
		for _, st := range steps {
			sm := map[string]any(st)
			if d, ok := sm["detail"].(string); ok {
				sm["detail"] = r.String(d)
			}
			ss = append(ss, sm)
		}
		m["steps"] = ss
		rep.Operations = append(rep.Operations, m)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(rep); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	// Final pass over the whole document.
	return []byte(r.String(string(b))), nil
}
