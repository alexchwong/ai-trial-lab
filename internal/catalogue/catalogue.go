// Package catalogue holds ATL's suggestions (spec v1.3 §7): name, category,
// official HTTPS URL, plain-language description and use cases. Entries are
// data only and contain no executable steps. Any app can be assessed.
package catalogue

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"strings"
)

//go:embed catalogue.json
var raw []byte

// Entry is one suggestion.
type Entry struct {
	Name         string   `json:"name"`
	Category     string   `json:"category"`
	OfficialURL  string   `json:"official_url"`
	Description  string   `json:"description"`
	UseCases     []string `json:"use_cases"`
	LinkVerified bool     `json:"link_verified"`
}

// Catalogue is the parsed suggestion list.
type Catalogue struct {
	Schema  string  `json:"schema"`
	Note    string  `json:"note"`
	Entries []Entry `json:"entries"`
}

// Load parses the embedded catalogue strictly.
func Load() (*Catalogue, error) {
	var c Catalogue
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, err
	}
	return &c, nil
}

// Exact returns the entry whose name matches exactly (case-insensitive).
func (c *Catalogue) Exact(name string) (Entry, bool) {
	for _, e := range c.Entries {
		if strings.EqualFold(strings.TrimSpace(name), e.Name) {
			return e, true
		}
	}
	return Entry{}, false
}

// Search returns entries matching a query in name, category, description or use cases.
func (c *Catalogue) Search(q string) []Entry {
	q = strings.ToLower(strings.TrimSpace(q))
	out := []Entry{}
	for _, e := range c.Entries {
		hay := strings.ToLower(e.Name + " " + e.Category + " " + e.Description + " " + strings.Join(e.UseCases, " "))
		if q == "" || strings.Contains(hay, q) {
			out = append(out, e)
		}
	}
	return out
}
