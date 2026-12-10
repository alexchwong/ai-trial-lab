package atl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/routes"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
)

// ServiceRecord is the search service identity and live check saved with a setup.
type ServiceRecord struct {
	Image       string       `json:"image"`
	ConfigHash  string       `json:"config_hash"`
	ContainerID string       `json:"container_id"`
	NetworkID   string       `json:"network_id"`
	SizeBytes   *int64       `json:"size_bytes"`
	Check       *SearchCheck `json:"check,omitempty"`
}

// SearchCheck is the content-free outcome of the setup's live search.
type SearchCheck struct {
	At             string         `json:"at"`
	Outcome        string         `json:"outcome"` // passed, skipped_search_off
	Results        int            `json:"results"`
	UsableByEngine map[string]int `json:"usable_by_engine,omitempty"`
	Unresponsive   []string       `json:"unresponsive_engines,omitempty"`
}

// PluginRecord is the verified plugin identity saved with a setup.
type PluginRecord struct {
	Package        string `json:"package"`
	ID             string `json:"id"`
	Version        string `json:"version"`
	Integrity      string `json:"integrity"`
	ManifestDigest string `json:"manifest_digest"`
	InstalledAt    string `json:"installed_at"`
}

// BootRecord is persisted after a successful bootstrap.
type BootRecord struct {
	Image         string `json:"image"`
	Digest        string `json:"digest"`
	Version       string `json:"version"`
	LockQualified bool   `json:"lock_qualified"`
	At            string `json:"at"`
	// Fields below are absent from legacy records, which therefore do not
	// evidence the foundational search setup.
	SizeBytes      *int64         `json:"size_bytes,omitempty"`
	SearchPlugin   *PluginRecord  `json:"search_plugin,omitempty"`
	SearchService  *ServiceRecord `json:"search_service,omitempty"`
	ConfigRevision string         `json:"config_revision,omitempty"`
	PlanDigest     string         `json:"plan_digest,omitempty"`
}

func (l *Lab) bootRecord() *BootRecord {
	v, _, _ := l.S.GetSetting("bootstrap")
	if v == "" {
		return nil
	}
	var r BootRecord
	if json.Unmarshal([]byte(v), &r) != nil {
		return nil
	}
	return &r
}

// BootStatus reports management readiness and the historical installer receipt, if present.
func (l *Lab) BootStatus() map[string]any {
	return map[string]any{"engine": l.Probe(), "bootstrap": map[string]string{"state": "ready"}, "deterministic_setup": true,
		"data_location": l.Paths.Data, "config_location": l.Paths.Config, "record": l.bootRecord()}
}

func (l *Lab) observeBootstrap(ctx context.Context, rec *BootRecord) (state, reason string) {
	if rec == nil {
		return "not_started", "The installation assistant has not been set up."
	}
	inst := installer.InstanceFor(installer.Installer)
	c, err := l.OC.ObserveImage(ctx, inst, rec.Image)
	switch {
	case errors.Is(err, engine.ErrNotFound) || (err == nil && !c.Running):
		return "stopped", "The installation assistant is stopped. Review setup to start it again."
	case err != nil:
		return "unknown", "AI Trial Lab could not verify the installation assistant. Check the container engine."
	case rec.Version == "" || rec.Version == "unknown" || !l.OC.Ready(ctx, c):
		return "unknown", "AI Trial Lab could not confirm the installation assistant's health and version."
	}
	if rec.SearchPlugin != nil {
		if !l.OC.SearchApproved() {
			return "failed", "The approved search plugin differs from the version this build ships. Review setup to update it."
		}
		if _, err := l.OC.VerifySearchPlugin(ctx, c.ID, false); err != nil {
			if errors.Is(err, installer.ErrSearchPolicyPending) {
				return "degraded", "The new search setting is applied the next time the installation assistant is used, or review setup."
			}
			if errors.Is(err, installer.ErrPluginDrift) {
				return "failed", "The search plugin's files differ from the approved version, so the installation assistant is blocked. Review setup to repair it."
			}
			return "unknown", "AI Trial Lab could not verify the installation assistant's search plugin."
		}
	}
	// Combined readiness needs the approved search service and its relay.
	// Without them the assistant still works with known official URLs.
	switch on, _, _ := l.S.GetSetting("search.enabled"); {
	case rec.SearchPlugin == nil || rec.SearchService == nil:
		return "degraded", "This setup predates ATL's search service, so name lookup is unavailable. Review setup to add it."
	case on != "true":
		return "degraded", "Search is turned off in Settings, so name lookup is unavailable. Known official URLs still work."
	}
	if err := l.OC.SearchServiceRunning(ctx); err != nil {
		return "degraded", "ATL's search service is unavailable (" + err.Error() + "). Name lookup is unavailable; known official URLs still work. Review setup to repair it."
	}
	if err := l.OC.SearchLinkReady(ctx); err != nil {
		return "degraded", "The installation assistant is not connected to ATL's search service yet. It reconnects the next time it is used, or review setup."
	}
	// Ready only after a passed live search for exactly this approved
	// service, configuration and identity, with its health re-verified.
	svc := rec.SearchService
	switch {
	case svc.Check == nil || svc.Check.Outcome != "passed":
		return "degraded", "Search has not passed a live check since it was turned on. Review setup to run the check."
	case svc.ConfigHash != l.OC.Search.ConfigHash() || svc.Image != l.OC.SearchImage:
		return "degraded", "ATL's search service differs from the approved version. Review setup to repair it."
	}
	sc, err := l.Eng.ContainerState(ctx, installer.SearchContainer())
	if err != nil || sc.ID != svc.ContainerID {
		return "degraded", "ATL's search service is not the one recorded by setup. Review setup to repair it."
	}
	if netID, err := l.Eng.NetworkID(ctx, sandbox.AppNetwork(installer.SearchSubject)); err != nil || netID != svc.NetworkID {
		return "degraded", "ATL's search network is not the one recorded by setup. Review setup to repair it."
	}
	if err := l.searchHealth(ctx, sc.ID); err != nil {
		return "degraded", "ATL's search service failed its health or policy check (" + clip(err.Error(), 160) + "). Review setup to repair it."
	}
	return "ready", ""
}

// searchHealth caches only the live health result for 30 s per container.
// The config and proxy policy are observed for every status read.
func (l *Lab) searchHealth(ctx context.Context, id string) error {
	l.mu.RLock()
	fresh := l.healthID == id && time.Since(l.healthAt) < 30*time.Second
	l.mu.RUnlock()
	if fresh {
		return l.OC.Search.VerifyPolicy(ctx)
	}
	if err := l.OC.Search.Verify(ctx); err != nil {
		return err
	}
	l.mu.Lock()
	l.healthID, l.healthAt = id, time.Now()
	l.mu.Unlock()
	return nil
}

// CheckRoute refreshes provider metadata that ATL can verify directly.
func (l *Lab) CheckRoute(ctx context.Context, id string) (routes.Route, error) {
	r, err := l.Routes.Get(id)
	if err != nil {
		return r, err
	}
	if r.Kind != routes.OpenRouter {
		return r, &apiError{Code: "installer_retired", Reason: "check the provider connection in the app that uses it", HTTP: 409}
	}
	stage(ctx, "checking the spending cap")
	key, ok, err := l.Secrets.Get(r.SecretName)
	if err != nil {
		return r, err
	}
	if !ok {
		return r, &apiError{Code: "missing_key", Reason: "store the OpenRouter key first", HTTP: 409}
	}
	cap, err := l.Routes.CheckOpenRouterKey(ctx, key)
	if err != nil {
		l.Routes.Record(id, "cap", "fail", err.Error(), routes.Failed)
		return l.Routes.Get(id)
	}
	if _, err := l.Routes.SetCap(id, cap); err != nil {
		return r, err
	}
	if !cap.Verified {
		l.Routes.Record(id, "cap", "fail", routes.ErrUncapped.Error(), routes.Failed)
	}
	return l.Routes.Get(id)
}

// DisableRoute blocks model work on a route immediately, stops affected
// consumers and reconfigures them without the route's access.
func (l *Lab) DisableRoute(ctx context.Context, id string) (map[string]any, error) {
	r, err := l.Routes.Enable(id, false)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"route": r}
	stage(ctx, "removing this provider's access from the assistants")
	for _, name := range []string{installer.Installer, installer.PrivateInstaller, installer.Personal} {
		cur, _, _ := l.S.GetSetting("instance." + name + ".route")
		if strings.HasPrefix(cur, id+"@") {
			unlock := l.Ops.LockInstaller()
			current, err := l.OC.Observe(ctx, installer.InstanceFor(name))
			if err == nil && current.Running {
				_, err = l.Eng.StopAndObserve(ctx, current.ID)
			}
			unlock()
			if err == nil || errors.Is(err, engine.ErrNotFound) {
				err = l.S.SetSetting("instance."+name+".route", "", -1)
			}
			out[name+"_local_access_removed"] = err == nil
		}
	}
	stage(ctx, "stopping apps that use this provider")
	affected := []string{}
	apps, _ := l.S.DB.Query("SELECT id FROM app WHERE management_kind='managed' AND state='ready'")
	for _, a := range apps {
		gs, _ := l.Reg.Grants(a.Str("id"), "", "committed")
		for _, g := range gs {
			if g.ResourceID == "res_cred_"+id {
				if _, err := l.Ops.Lifecycle(a.Str("id"), "stop", "route-disable-"+id+"-"+a.Str("id")+"-"+fmt.Sprint(time.Now().UnixNano())); err == nil {
					affected = append(affected, a.Str("id"))
				}
				_, _ = l.Reg.RevokeGrant(g.ID)
			}
		}
	}
	out["stopped_apps"] = affected
	out["provider_side_revocation"] = "not confirmed: revoke the key or sign out at the provider to be certain"
	if r.Kind == routes.OpenRouter && r.SecretName != "" {
		_ = l.Secrets.Delete(r.SecretName)
		out["local_key_deleted"] = true
	}
	return out, nil
}

// PersonalStatus reports whether the opt-in personal instance exists.
//
// A personal instance left by an earlier build (which created it at
// bootstrap) is recognised as already created, without starting it
// (audit 6a39fbb L7).
func (l *Lab) PersonalStatus(ctx context.Context) map[string]any {
	v, _, _ := l.S.GetSetting("instance.personal.created")
	if v != "true" {
		inst := installer.InstanceFor(installer.Personal)
		if cs, err := l.Eng.Inspect(ctx, inst.Container); err == nil && len(cs) == 1 {
			v = "true"
		}
	}
	route, _, _ := l.S.GetSetting("instance.personal.route")
	return map[string]any{"created": v == "true", "route": strings.SplitN(route, "@", 2)[0],
		"creates": []string{"engine volume atl_personal_state", "network atl_app_personal", "a loopback-only web UI"}}
}

// ConfigurePersonal opens the existing legacy app on its recorded route.
func (l *Lab) ConfigurePersonal(ctx context.Context, routeID string, approveCreate bool) (string, error) {
	if approveCreate || l.PersonalStatus(ctx)["created"] != true {
		return "", &apiError{Code: "personal_setup_retired", Reason: "Use the OpenClaw catalogue entry to prepare a new installation.", HTTP: 409}
	}
	recorded, _, err := l.S.GetSetting("instance.personal.route")
	if err != nil {
		return "", err
	}
	if routeID == "" || routeID != strings.SplitN(recorded, "@", 2)[0] {
		return "", &apiError{Code: "personal_setup_retired", Reason: "This existing OpenClaw instance can only open with its recorded settings.", HTTP: 409}
	}
	port, err := l.personalPort()
	if err != nil {
		return "", err
	}
	return l.personalBrowserHandoff(ctx, port)
}

func (l *Lab) personalPort() (int, error) {
	v, rev, err := l.S.GetSetting("port:personal:web")
	if err != nil {
		return 0, err
	}
	if rev > 0 {
		hp, err := strconv.Atoi(v)
		if err != nil || hp < 1 || hp > 65535 {
			return 0, errors.New("personal OpenClaw has an invalid loopback publication port")
		}
		return hp, nil
	}
	return installer.PersonalPort, l.S.SetSetting("port:personal:web", strconv.Itoa(installer.PersonalPort), 0)
}

// personalBrowserHandoff delivers the pinned CLI's one-time owner bootstrap
// exclusively to the authenticated caller. Its JSON may contain credentials.
func (l *Lab) personalBrowserHandoff(ctx context.Context, hostPort int) (string, error) {
	c, err := l.OC.Observe(ctx, installer.InstanceFor(installer.Personal))
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	argv := append(append([]string{}, l.OC.Lock.CLIArgv...), "dashboard", "--json")
	out, exit, err := l.Eng.Exec(ctx, c.ID, argv, nil)
	if err != nil || exit != 0 {
		return "", errors.New("OpenClaw did not issue a one-time browser link")
	}
	return parsePersonalBrowserHandoff(out, l.OC.Lock.GatewayPort, hostPort)
}

func parsePersonalBrowserHandoff(out []byte, gatewayPort, hostPort int) (string, error) {
	invalid := errors.New("OpenClaw returned an invalid one-time browser link")
	var handoff struct {
		OK         bool
		BrowserURL string `json:"browserUrl"`
		Expires    int64  `json:"browserBootstrapExpiresAtMs"`
	}
	if json.Unmarshal(out, &handoff) != nil || !handoff.OK || handoff.Expires <= time.Now().UnixMilli() {
		return "", invalid
	}
	internal := net.JoinHostPort("127.0.0.1", strconv.Itoa(gatewayPort))
	browser, err := url.Parse(handoff.BrowserURL)
	if err != nil || browser.Scheme != "http" || browser.Host != internal || browser.User != nil ||
		(browser.EscapedPath() != "/" && browser.EscapedPath() != "") || browser.RawQuery != "" || browser.ForceQuery {
		return "", invalid
	}
	fragment, err := url.ParseQuery(browser.Fragment)
	if err != nil || len(fragment) != 3 || len(fragment["bootstrapToken"]) != 1 || fragment.Get("bootstrapToken") == "" ||
		len(fragment["bootstrapProfile"]) != 1 || fragment.Get("bootstrapProfile") != "owner" ||
		len(fragment["gatewayUrl"]) != 1 || (fragment.Get("gatewayUrl") != "ws://"+internal && fragment.Get("gatewayUrl") != "ws://"+internal+"/") {
		return "", invalid
	}
	browser.Host = net.JoinHostPort("127.0.0.1", strconv.Itoa(hostPort))
	browser.Path = "/"
	fragment.Set("gatewayUrl", "ws://"+browser.Host)
	browser.Fragment, browser.RawFragment = fragment.Encode(), ""
	return browser.String(), nil
}

var _ = sandbox.AppNetwork

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
