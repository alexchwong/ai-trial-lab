// Package catalogue holds ATL's suggestions (spec v1.3 §7): name, category,
// official HTTPS URL, plain-language description and use cases. Entries are
// data only and contain no executable steps. Any app can be assessed.
package catalogue

import (
	_ "embed"
	"fmt"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
)

//go:embed catalogue.json
var raw []byte

// Entry is one suggestion.
type Entry struct {
	ID              string       `json:"id"`
	Name            string       `json:"name"`
	Category        string       `json:"category"`
	OfficialURL     string       `json:"official_url"`
	Description     string       `json:"description"`
	UseCases        []string     `json:"use_cases"`
	LinkVerified    bool         `json:"link_verified"`
	Aliases         []string     `json:"aliases,omitempty"`
	AccessOptions   []Option     `json:"access_options"`
	Processing      string       `json:"processing,omitempty"`
	Requirements    Requirements `json:"requirements"`
	Evidence        Evidence     `json:"evidence"`
	Logo            *Logo        `json:"logo,omitempty"`
	LogoCandidate   string       `json:"logo_candidate_url,omitempty"`
	Limitations     string       `json:"limitations,omitempty"`
	ModelSuggestion bool         `json:"model_suggestion,omitempty"`
}

// Catalogue is the parsed suggestion list.
type Catalogue struct {
	Schema  string  `json:"schema"`
	Note    string  `json:"note"`
	Entries []Entry `json:"entries"`
}

// Load parses the embedded catalogue strictly.
func Load() (*Catalogue, error) { return parse(raw) }

func parse(data []byte) (*Catalogue, error) {
	var c Catalogue
	if err := contract.DecodeJSON(data, &c); err != nil {
		return nil, err
	}
	if c.Schema != "atl.catalogue/1" && c.Schema != "atl.catalogue/2" {
		return nil, fmt.Errorf("invalid catalogue schema")
	}
	ids, urls := map[string]bool{}, map[string]bool{}
	for i := range c.Entries {
		e := &c.Entries[i]
		if c.Schema == "atl.catalogue/1" && e.ID == "" {
			e.ID = Identity(e.Name)
		}
		official := ProjectURL(e.OfficialURL)
		if err := e.Validate(); err != nil {
			return nil, fmt.Errorf("entry %d: %w", i, err)
		}
		if ids[e.ID] || official != "" && urls[official] {
			return nil, fmt.Errorf("duplicate catalogue entry %q", e.ID)
		}
		ids[e.ID], urls[official] = true, true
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
		hay := strings.ToLower(e.Name + " " + e.Category + " " + e.Description + " " + strings.Join(e.UseCases, " ") + " " + strings.Join(e.Aliases, " "))
		if q == "" || strings.Contains(hay, q) {
			out = append(out, e)
		}
	}
	return out
}
