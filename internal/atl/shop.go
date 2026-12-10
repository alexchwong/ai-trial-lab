package atl

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/catalogue"
	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/host"
	"github.com/alexchwong/ai-trial-lab/internal/ops"
	"github.com/alexchwong/ai-trial-lab/internal/routes"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

const savedCatalogue = "catalogue.saved.v2"

type shopEntry struct {
	catalogue.Entry
	Compatibility      catalogue.Compatibility `json:"compatibility"`
	InstalledID        string                  `json:"installed_id,omitempty"`
	InstalledState     string                  `json:"installed_state,omitempty"`
	InstalledOpen      bool                    `json:"installed_open,omitempty"`
	InstallDisposition string                  `json:"install_disposition,omitempty"`
	InstallRequirement string                  `json:"install_requirement,omitempty"`
}

func (l *Lab) shopEntries() ([]catalogue.Entry, error) {
	raw, _, err := l.S.GetSetting(savedCatalogue)
	if err != nil {
		return nil, err
	}
	var saved []catalogue.Entry
	if raw != "" {
		if err := contract.DecodeJSON([]byte(raw), &saved); err != nil {
			return nil, err
		}
	}
	out := append([]catalogue.Entry{}, l.Cat.Entries...)
	known := map[string]bool{}
	for _, e := range out {
		known[catalogue.PublicURL(e.OfficialURL)] = true
	}
	for _, entry := range saved {
		u := catalogue.PublicURL(entry.OfficialURL)
		if u != "" && !known[u] && entry.Validate() == nil && entry.LinkVerified {
			out = append(out, entry)
			known[u] = true
		}
	}
	return out, nil
}

func (l *Lab) shopAccess() map[string]bool {
	access := map[string]bool{}
	rs, _ := l.Routes.List()
	subOnly, _, _ := l.S.GetSetting("policy.subscription_only")
	for _, r := range rs {
		kind := map[string]string{routes.ChatGPT: "chatgpt_subscription", routes.Claude: "claude_subscription",
			routes.OpenRouter: "openrouter_api", routes.Local: "local_model"}[r.Kind]
		if kind != "" && l.Routes.Check(r.ID, "installer", subOnly != "false", false).OK {
			access[kind] = true
		}
	}
	return access
}

func (l *Lab) shopHost() catalogue.Host {
	caps := host.Detect(l.Paths.Data)
	osName := caps.OS
	if osName == "darwin" {
		osName = "macos"
	}
	out := catalogue.Host{OS: osName, Arch: caps.Arch}
	if caps.RAMMiB > 0 {
		n := caps.RAMMiB << 20
		out.RAM = &n
	}
	if caps.DataFreeMiB > 0 {
		n := caps.DataFreeMiB << 20
		out.Disk = &n
	}
	if caps.GPU == "none" {
		var n int64
		out.GPU = &n
	}
	return out
}

type shopApp struct {
	id, state string
	open      bool
}

func (l *Lab) installedShopApps() (map[string]shopApp, error) {
	rows, err := l.S.DB.Query("SELECT id, target_json, management_kind, state, runtime_json FROM app WHERE management_kind IN ('managed','external','shortcut') AND state NOT IN ('removed','purged','cancelled','assessing','installing') ORDER BY created_at DESC")
	if err != nil {
		return nil, err
	}
	apps := map[string]shopApp{}
	for _, row := range rows {
		var target contract.Target
		_ = json.Unmarshal([]byte(row.Str("target_json")), &target)
		project := ""
		if target.OfficialURL != nil {
			project = *target.OfficialURL
		} else if row.Str("management_kind") == "managed" {
			project = l.legacyInstallSource(row.Str("id"))
		}
		if key := catalogue.ProjectURL(project); key != "" {
			if _, exists := apps[key]; key != "" && !exists {
				open := false
				state, observed := l.launcherState(row.Str("id"), row.Str("management_kind"), row.Str("state"), row.Str("runtime_json"))
				for _, action := range launcherActions(row.Str("management_kind"), state, observed) {
					open = open || action == "launch"
				}
				label := "Installed"
				if row.Str("state") == "retained" {
					label = "Data retained"
				} else if row.Str("management_kind") != "managed" {
					label = "Registered"
				}
				apps[key] = shopApp{row.Str("id"), label, open && l.activeOpFor(row.Str("id")) == ""}
			}
		}
	}
	return apps, nil
}

// Earlier name-only installs kept the first official source on the install
// operation instead of writing it to the target field.
func (l *Lab) legacyInstallSource(id string) string {
	row, err := l.S.DB.QueryRow(`SELECT e.canonical_url FROM evidence_source e
JOIN operation o ON o.id=e.operation_id WHERE o.app_id=? AND o.action='install' AND o.state='succeeded'
ORDER BY o.created_at DESC, e.retrieved_at LIMIT 1`, id)
	if err != nil {
		return ""
	}
	return row.Str("canonical_url")
}

func (l *Lab) shopView(q string) (any, error) {
	entries, err := l.shopEntries()
	if err != nil {
		return nil, err
	}
	apps, err := l.installedShopApps()
	if err != nil {
		return nil, err
	}
	result := []shopEntry{}
	access, host := l.shopAccess(), l.shopHost()
	for _, e := range (&catalogue.Catalogue{Entries: entries}).Search(q) {
		app := apps[catalogue.ProjectURL(e.OfficialURL)]
		result = append(result, classifyShopEntry(e, e.Assess(host, access), app.id, app.state, app.open))
	}
	return map[string]any{"schema": "atl.catalogue/2", "note": l.Cat.Note, "entries": result}, nil
}

func (l *Lab) discoverShop(r *http.Request, request ops.DiscoveryRequest) (any, error) {
	return l.track(r, actSpec{Kind: "app_discovery", Label: "Find an app", Key: "app_discovery", Page: "discover"}, func(ctx context.Context) (any, error) {
		sessionID, ok := l.sessionID(r)
		if !ok {
			return nil, &apiError{Code: "discovery_session", Reason: "Open a current owner session.", HTTP: 403}
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(l.ctx, cancel)
		defer stop()
		l.sessions.mu.Lock()
		s, exists := l.sessions.sessions[sessionID]
		if !exists {
			l.sessions.mu.Unlock()
			return nil, context.Canceled
		}
		s.discovered, s.discoveryCancel = nil, cancel
		l.sessions.sessions[sessionID] = s
		l.sessions.mu.Unlock()
		defer func() {
			l.sessions.mu.Lock()
			if current, ok := l.sessions.sessions[sessionID]; ok {
				current.discoveryCancel = nil
				l.sessions.sessions[sessionID] = current
			}
			l.sessions.mu.Unlock()
		}()
		var result ops.DiscoveryResult
		var err error
		if l.deterministicPackage() {
			stage(ctx, "Searching the public web through webSpell")
			result, err = l.discoverWebSpell(ctx, request)
		} else {
			stage(ctx, "Checking public search, the selected route and official sources")
			result, err = l.Ops.Discover(ctx, request)
		}
		if err != nil || ctx.Err() != nil {
			return nil, errors.Join(err, ctx.Err())
		}
		entries := []shopEntry{}
		apps, _ := l.installedShopApps()
		access, host := l.shopAccess(), l.shopHost()
		for _, entry := range result.Candidates {
			app := apps[catalogue.ProjectURL(entry.OfficialURL)]
			entries = append(entries, classifyShopEntry(entry, entry.Assess(host, access), app.id, app.state, app.open))
		}
		l.sessions.mu.Lock()
		current, exists := l.sessions.sessions[sessionID]
		if !exists || ctx.Err() != nil {
			l.sessions.mu.Unlock()
			return nil, context.Canceled
		}
		current.discovered = nil
		for _, entry := range result.Candidates {
			if entry.LinkVerified {
				current.discovered = append(current.discovered, entry)
			}
		}
		current.discoveryExpiry = time.Now().Add(time.Hour)
		l.sessions.sessions[sessionID] = current
		l.sessions.mu.Unlock()

		return map[string]any{"candidates": entries, "observed_search_results": result.SearchCount, "partial": result.Partial}, nil
	})
}

func classifyShopEntry(e catalogue.Entry, compat catalogue.Compatibility, id, state string, open bool) shopEntry {
	entry := shopEntry{Entry: e, Compatibility: compat, InstalledID: id, InstalledState: state, InstalledOpen: open,
		InstallDisposition: "needs_configuration", InstallRequirement: "Select an official image or pinned source, declare the runtime and storage, and provide a functional check."}
	if _, err := ops.InstallRecipe(e.ID); err == nil {
		entry.InstallDisposition, entry.InstallRequirement = "recipe_available", ""
	}
	return entry
}

func (l *Lab) selectedShopEntry(r *http.Request, id string) (*catalogue.Entry, error) {
	entries, err := l.shopEntries()
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.ID == id {
			return &e, nil
		}
	}
	if s, ok := l.sessionFor(r); ok && time.Now().Before(s.discoveryExpiry) {
		for _, e := range s.discovered {
			if e.ID == id {
				return &e, nil
			}
		}
	}
	return nil, &apiError{Code: "discovery_selection", Reason: "This selection expired. Search again or supply its official URL.", HTTP: 409}
}

func (l *Lab) saveShopEntry(r *http.Request, id string) (*catalogue.Entry, error) {
	entry, err := l.selectedShopEntry(r, id)
	if err != nil {
		return nil, err
	}
	if !entry.LinkVerified {
		return nil, &apiError{Code: "discovery_unverified", Reason: "The official project URL has not been verified.", HTTP: 409}
	}
	for attempt := 0; attempt < 4; attempt++ {
		raw, version, err := l.S.GetSetting(savedCatalogue)
		if err != nil {
			return nil, err
		}
		var saved []catalogue.Entry
		if raw != "" {
			if err := contract.DecodeJSON([]byte(raw), &saved); err != nil {
				return nil, err
			}
		}
		key := catalogue.ProjectURL(entry.OfficialURL)
		for _, set := range [][]catalogue.Entry{l.Cat.Entries, saved} {
			for _, e := range set {
				if key == catalogue.ProjectURL(e.OfficialURL) {
					return &e, nil
				}
			}
		}
		if len(saved) >= 150 {
			return nil, &apiError{Code: "catalogue_limit", Reason: "The saved catalogue is full.", HTTP: 409}
		}
		b, err := json.Marshal(append(saved, *entry))
		if err != nil {
			return nil, err
		}
		if err := l.S.SetSetting(savedCatalogue, string(b), version); !errors.Is(err, store.ErrStale) {
			return entry, err
		}
	}
	return nil, store.ErrStale
}

// launcherState reads the recorded runtime without changing its persistent
// lifecycle state. Actual launch and start still use the existing actions.
func (l *Lab) launcherState(id, kind, current, rawRuntime string) (string, bool) {
	if kind != "managed" || (current != "ready" && current != "stopped") {
		return current, true
	}
	var rt ops.Runtime
	if json.Unmarshal([]byte(rawRuntime), &rt) != nil || rt.ContainerID == "" || rt.ImageID == "" {
		return current, false
	}
	ctx, cancel := context.WithTimeout(l.ctx, 2*time.Second)
	defer cancel()
	c, err := l.Eng.ContainerState(ctx, rt.ContainerID)
	if err != nil || c.ID != rt.ContainerID || c.ImageID != rt.ImageID ||
		c.Labels[engine.LabelApp] != id || c.Labels[engine.LabelManaged] != "true" {
		return current, false
	}
	if !c.Running {
		return "stopped", true
	}
	return "ready", true
}

func launcherActions(kind, state string, observed bool) []string {
	actions := appActions(kind, state)
	if observed {
		return actions
	}
	out := []string{}
	for _, action := range actions {
		if action != "launch" && action != "start" {
			out = append(out, action)
		}
	}
	return out
}

func appShopMetadata(saved, target, legacy string, entries []catalogue.Entry) *catalogue.Entry {
	var meta catalogue.Entry
	if saved != "" && contract.DecodeJSON([]byte(saved), &meta) == nil && meta.Validate() == nil {
		return &meta
	}
	var t contract.Target
	if json.Unmarshal([]byte(target), &t) == nil && t.OfficialURL != nil {
		legacy = *t.OfficialURL
	}
	key := catalogue.ProjectURL(strings.TrimSpace(legacy))
	for _, e := range entries {
		if key != "" && key == catalogue.ProjectURL(e.OfficialURL) {
			return &e
		}
	}
	return nil
}
