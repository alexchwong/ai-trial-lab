package ops

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// Amendment §2 (managed lifecycle). The deletion set is computed from the
// stored installation inventory (runtime record, reinstall record and the
// operations this app ran) plus observed engine identity. Labels or a name
// prefix alone never make an object ATL's to delete: an object that carries
// the app's labels but is not in the recorded inventory is preserved and
// reported as ambiguous.

// App lifecycle states added by the amendment.
const (
	AppRetained           = "retained"            // uninstalled; data and reinstall record kept
	AppCleanupIncomplete  = "cleanup_incomplete"  // a removal stopped part-way; Retry cleanup
	AppInspectionRequired = "inspection_required" // legacy record whose ownership cannot be proven
	AppPurged             = "purged"              // uninstalled and data deleted; minimal audit record only
)

// installed reports whether an app state counts as installed (running or stopped).
func installed(state string) bool {
	switch state {
	case "ready", "stopped", "suspended", "failed":
		return true
	}
	return false
}

// Lifecycle actions added by the amendment. remove_keep_data keeps its
// existing API name and is shown as "Uninstall (keep data)".
const (
	ActUninstall     = "uninstall"
	ActDeleteData    = "delete_retained_data"
	ActReinstall     = "reinstall"
	ActRetryCleanup  = "retry_cleanup"
	ActRemoveKeep    = "remove_keep_data"
	ActCleanupFailed = "cleanup_failed_install"
	ActDiscardFailed = "discard_failed_install"
	previewLifetimeM = 15
)

// Item is one engine object or authority in an inventory.
type Item struct {
	Kind     string `json:"kind"` // container, helper, network, image, volume, grant, endpoint, bind
	Name     string `json:"name"`
	Identity string `json:"identity"`
	Bytes    *int64 `json:"bytes"` // logical size when known
	Reason   string `json:"reason,omitempty"`
	Data     bool   `json:"data"` // permanent app data
}

func (i Item) key() string { return i.Kind + "|" + i.Name }

// Inventory is the exact target set of a lifecycle action.
type Inventory struct {
	AppID      string `json:"app_id"`
	Action     string `json:"action"`
	Remove     []Item `json:"remove"`
	Preserve   []Item `json:"preserve"`
	Unresolved []Item `json:"unresolved"`
	// EstimatedReclaimBytes counts removable items of known size; Unknown
	// lists what could not be attributed.
	EstimatedReclaimBytes int64    `json:"estimated_reclaimable_bytes"`
	Unknown               []string `json:"estimate_unknown"`
	Irreversible          []string `json:"irreversible"`
}

// Digest binds a confirmation to the exact target set and identities.
func (inv *Inventory) Digest() string {
	type k struct{ K, N, I, R string }
	var rm, pr, un []k
	for _, x := range inv.Remove {
		rm = append(rm, k{x.Kind, x.Name, x.Identity, ""})
	}
	for _, x := range inv.Preserve {
		pr = append(pr, k{x.Kind, x.Name, x.Identity, x.Reason})
	}
	for _, x := range inv.Unresolved {
		un = append(un, k{x.Kind, x.Name, x.Identity, x.Reason})
	}
	b, _ := json.Marshal(map[string]any{"app": inv.AppID, "action": inv.Action, "remove": rm, "preserve": pr, "unresolved": un})
	return contract.Digest(b)
}

func (inv *Inventory) hasData() bool {
	for _, x := range inv.Remove {
		if x.Data {
			return true
		}
	}
	return false
}

func sortItems(l []Item) {
	order := map[string]int{"grant": 0, "endpoint": 1, "helper": 2, "container": 3, "network": 4, "image": 5, "volume": 6, "bind": 7, "built_archive": 8}
	sort.SliceStable(l, func(i, j int) bool {
		if order[l[i].Kind] != order[l[j].Kind] {
			return order[l[i].Kind] < order[l[j].Kind]
		}
		return l[i].Name < l[j].Name
	})
}

// helperRoles are supervisor-created auxiliary containers of an app.
var helperRoles = map[string]bool{"egress": true, "publish": true, "link": true, "display": true, "research": true, "call": true, sandbox.SearchLinkRole: true}

// appOperations lists every operation ID this app ran (recorded inventory
// of operation-labelled containers).
func (m *Manager) appOperations(appID string) map[string]bool {
	out := map[string]bool{}
	rows, _ := m.S.DB.Query("SELECT id FROM operation WHERE app_id=?", appID)
	for _, r := range rows {
		out[r.Str("id")] = true
	}
	return out
}

func (m *Manager) priorRuntimeOf(app string) *Runtime {
	r, err := m.S.DB.QueryRow("SELECT prior_runtime_json FROM app WHERE id=?", app)
	if err != nil || r.Str("prior_runtime_json") == "" {
		return nil
	}
	var rt Runtime
	if json.Unmarshal([]byte(r.Str("prior_runtime_json")), &rt) != nil {
		return nil
	}
	return &rt
}

// imageShared reports whether an image is needed by anything other than the
// app's own containers being removed: another app's runtime or reinstall
// record, or any other container on the engine.
func (m *Manager) imageShared(ctx context.Context, appID, imageID, ref string, own map[string]bool) (string, error) {
	rows, err := m.S.DB.Query(`SELECT id,runtime_json FROM app
WHERE id<>? AND state NOT IN ('removed','retained','purged')`, appID)
	if err != nil {
		return "", err
	}
	for _, r := range rows {
		var rt Runtime
		if json.Unmarshal([]byte(r.Str("runtime_json")), &rt) == nil && (rt.ImageID == imageID || rt.ImageRef == ref) && rt.ImageID != "" {
			return "used by app " + r.Str("id"), nil
		}
	}
	if m.E.Ownership != nil {
		row, err := m.S.DB.QueryRow(`SELECT 1 FROM owned_object o JOIN owned_object_reference r ON r.object_id=o.id
LEFT JOIN operation op ON op.id=r.owner_id WHERE o.kind='image_ref' AND o.state='present' AND o.observed_identity=?
AND r.state='active' AND r.role IN ('attempt','recovery') AND COALESCE(op.app_id,r.owner_id)<>? LIMIT 1`, imageID, appID)
		if err == nil && row != nil {
			return "reserved by another attempt or recovery record", nil
		}
		if err != nil && !errors.Is(err, sqlite.ErrNoRows) {
			return "", err
		}
	}
	recs, err := m.S.DB.Query(`SELECT r.app_id,r.body FROM reinstall_record r WHERE r.state='current' AND r.app_id<>?
AND EXISTS (SELECT 1 FROM operation o WHERE o.app_id=r.app_id AND o.action='reinstall' AND o.state IN ('applying','verifying','interrupted'))`, appID)
	if err != nil {
		return "", err
	}
	for _, r := range recs {
		b, _ := r["body"].([]byte)
		var rec ReinstallRecord
		if json.Unmarshal(b, &rec) == nil && (rec.ImageID == imageID || rec.ImageRef == ref) {
			return "needed to reinstall app " + r.Str("app_id"), nil
		}
	}
	proposals, err := m.S.DB.Query(`SELECT p.body,o.app_id FROM operation o JOIN proposal p
ON p.operation_id=o.id AND p.revision=o.approved_revision WHERE o.app_id<>? AND o.state IN ('applying','verifying','interrupted')`, appID)
	if err != nil {
		return "", err
	}
	for _, row := range proposals {
		proposal, err := contract.DecodeProposal([]byte(row.Str("body")))
		if err != nil {
			return "", err
		}
		for _, a := range proposal.ResolvedArtifacts {
			if a.Digest != nil && a.Source+"@"+*a.Digest == ref {
				return "reserved by an unfinished operation for " + row.Str("app_id"), nil
			}
		}
	}
	users, err := m.E.ContainersUsingImage(ctx, imageID)
	if err != nil {
		return "", err
	}
	for _, u := range users {
		if !own[u] {
			return "used by another container (" + shortRef(u) + ")", nil
		}
	}
	return "", nil
}

func shortRef(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// recordedVolumes returns the app's recorded volumes: the current runtime,
// the prior runtime and the reinstall record.
func (m *Manager) recordedVolumes(appID string) (map[string]engine.VolumeMount, error) {
	out := map[string]engine.VolumeMount{}
	add := func(vs []engine.VolumeMount) {
		for _, v := range vs {
			if cur, ok := out[v.Name]; !ok || cur.Identity == "" {
				out[v.Name] = v
			}
		}
	}
	if rec := m.reinstallRecord(appID); rec != nil {
		add(rec.Volumes)
	}
	if rt := m.runtimeOf(appID); rt != nil {
		add(rt.Volumes)
	}
	if rt := m.priorRuntimeOf(appID); rt != nil {
		add(rt.Volumes)
	}
	if m.E.Ownership != nil {
		rows, err := m.S.DB.Query(`SELECT locator,observed_identity FROM owned_object WHERE kind='volume'
AND owner_id=? AND state='present' AND provenance IN ('created','legacy_verified')`, appID)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			add([]engine.VolumeMount{{Name: row.Str("locator"), Identity: row.Str("observed_identity")}})
		}
	}
	receipts, err := m.S.DB.Query(`SELECT e.name,e.identity FROM lifecycle_effect e JOIN operation o ON o.id=e.operation_id
WHERE o.app_id=? AND e.effect=? AND e.state='done' ORDER BY e.at,e.seq`, appID, acquireAttemptVolume)
	if err != nil {
		return nil, err
	}
	for _, row := range receipts {
		add([]engine.VolumeMount{{Name: row.Str("name"), Identity: row.Str("identity")}})
	}
	// The isolated display browser's app-exclusive profile volume.
	if v, _, _ := m.S.GetSetting("display.volume:" + appID); v != "" {
		name, id, _ := strings.Cut(v, "|")
		add([]engine.VolumeMount{{Name: name, Identity: id}})
	}

	v, _, err := m.S.GetSetting("display.profiles:" + appID)
	if err != nil {
		return nil, err
	}
	if v != "" {
		var profiles []engine.VolumeMount
		if err := json.Unmarshal([]byte(v), &profiles); err != nil {
			return nil, err
		}
		add(profiles)
	}
	return out, nil
}

// Inventory computes the exact target set for a lifecycle action from the
// recorded inventory and observed engine state. It performs no effect.
func (m *Manager) Inventory(ctx context.Context, appID, action string) (*Inventory, error) {
	a, err := m.S.DB.QueryRow("SELECT * FROM app WHERE id=?", appID)
	if err != nil {
		return nil, errf(404, "not_found", false, "app %s not found", appID)
	}
	failedInstall := action == ActCleanupFailed || action == ActDiscardFailed
	if !failedInstall && a.Str("management_kind") != "managed" {
		return nil, errf(422, "unsupported", false, "external apps and shortcuts can only be unregistered; ATL does not manage their software or data")
	}
	state := a.Str("state")
	switch action {
	case ActCleanupFailed, ActDiscardFailed:
		if a.Str("management_kind") != "pending" {
			return nil, errf(409, "state_conflict", false, "only an incomplete first installation uses this action")
		}
		if _, err := m.S.DB.QueryRow(`SELECT 1 FROM operation WHERE app_id=? AND action='install'
AND state IN ('failed','cancelled','interrupted') LIMIT 1`, appID); err != nil {
			return nil, errf(409, "state_conflict", false, "the first installation has no terminal or interrupted attempt")
		}
	case ActRemoveKeep, ActUninstall:
		if !installed(state) {
			return nil, errf(409, "state_conflict", false, "the app is %s, not installed", state)
		}
	case ActDeleteData:
		if state != AppRetained {
			return nil, errf(409, "state_conflict", false, "only an uninstalled app with retained data can have its data deleted (the app is %s)", state)
		}
	default:
		return nil, errf(400, "malformed", false, "no inventory for action %s", action)
	}
	inv := &Inventory{AppID: appID, Action: action}
	if err := m.collect(ctx, appID, action, inv); err != nil {
		return nil, err
	}
	return inv, nil
}

// collect fills an inventory. data selects whether app-owned volumes are
// removal targets (uninstall, delete retained data) or retained.
func (m *Manager) collect(ctx context.Context, appID, action string, inv *Inventory) error {
	data := action == ActUninstall || action == ActDeleteData || action == ActDiscardFailed
	rt := m.runtimeOf(appID)
	prior := m.priorRuntimeOf(appID)
	opsOf := m.appOperations(appID)

	// Authority first: grants and endpoints are revoked before any effect.
	if gs, err := m.Reg.Grants(appID, "", "committed", "provisional", "proposed"); err == nil {
		for _, g := range gs {
			inv.Remove = append(inv.Remove, Item{Kind: "grant", Name: g.ID, Identity: g.ResourceID})
		}
	}
	if eps, err := m.Reg.List("endpoint"); err == nil {
		for _, e := range eps {
			if e.Owner == appID {
				inv.Remove = append(inv.Remove, Item{Kind: "endpoint", Name: e.ID, Identity: e.Location})
			}
		}
	}

	// Containers: the recorded runtimes, containers of this app's recorded
	// operations, and supervisor helpers run from the ATL helper image.
	own := map[string]bool{}
	ids, err := m.E.ListContainers(ctx, map[string]string{engine.LabelManaged: "true", engine.LabelApp: appID})
	if err != nil {
		return errf(503, "engine_unavailable", true, "the engine could not be inspected: %v", err)
	}
	recorded := map[string]*Runtime{}
	for _, r := range []*Runtime{rt, prior} {
		if r != nil && r.ContainerID != "" {
			recorded[r.ContainerID] = r
		}
	}
	history, err := m.S.DB.Query(`SELECT s.observation_json FROM operation_step s JOIN operation o ON o.id=s.operation_id
WHERE o.app_id=? AND s.action='create_service' AND s.state='done'`, appID)
	if err != nil {
		return err
	}
	for _, row := range history {
		var observed struct{ Runtime *Runtime }
		if json.Unmarshal([]byte(row.Str("observation_json")), &observed) == nil && observed.Runtime != nil && observed.Runtime.ContainerID != "" {
			recorded[observed.Runtime.ContainerID] = observed.Runtime
		}
	}
	for _, id := range ids {
		c, err := m.E.ContainerState(ctx, id)
		if errors.Is(err, engine.ErrNotFound) {
			continue
		}
		if err != nil {
			return errf(503, "engine_unavailable", true, "container %s could not be inspected: %v", shortRef(id), err)
		}
		role := c.Labels[engine.LabelRole]
		switch {
		case recorded[c.ID] != nil && matchesRuntime(c, appID, recorded[c.ID]),
			role == "app" && opsOf[c.Labels[engine.LabelOperation]] && m.E.Ownership != nil && m.E.Ownership.CanStart(ctx, c.ID) == nil:
			own[c.ID] = true
			inv.Remove = append(inv.Remove, Item{Kind: "container", Name: c.Name, Identity: c.ID})
		case helperRoles[role] && strings.HasPrefix(c.Name, "atl_"+appID+"_") && m.helperImage(c.ImageRef) && m.SB.VerifyRecordedHelper(ctx, c) == nil:
			own[c.ID] = true
			inv.Remove = append(inv.Remove, Item{Kind: "helper", Name: c.Name, Identity: c.ID})
		default:
			inv.Unresolved = append(inv.Unresolved, Item{Kind: "container", Name: c.Name, Identity: c.ID,
				Reason: "carries this app's labels but is not in its recorded inventory; preserved"})
		}
	}
	// A link relay serving another app as consumer of this app's endpoint.
	if links, err := m.E.ListContainers(ctx, map[string]string{engine.LabelManaged: "true", engine.LabelRole: "link", LabelProvider: appID}); err == nil {
		for _, id := range links {
			if own[id] {
				continue
			}
			if c, err := m.E.ContainerState(ctx, id); err == nil {
				if m.helperImage(c.ImageRef) && m.SB.VerifyRecordedHelper(ctx, c) == nil {
					own[c.ID] = true
					inv.Remove = append(inv.Remove, Item{Kind: "helper", Name: c.Name, Identity: c.ID})
				} else {
					inv.Unresolved = append(inv.Unresolved, Item{Kind: "helper", Name: c.Name, Identity: c.ID,
						Reason: "relay has no corroborating creation receipt; preserved"})
				}
			}
		}
	}

	// The per-app internal network.
	network := sandbox.AppNetwork(appID)
	if id, err := m.SB.AppNetworkIdentity(ctx, appID); err == nil {
		inv.Remove = append(inv.Remove, Item{Kind: "network", Name: network, Identity: id})
	} else if errors.Is(err, sandbox.ErrUnverifiedNetwork) {
		inv.Unresolved = append(inv.Unresolved, Item{Kind: "network", Name: network, Reason: err.Error()})
	} else if !errors.Is(err, engine.ErrNotFound) {
		return errf(503, "engine_unavailable", true, "the app network could not be inspected: %v", err)
	}

	// The app image, removed only when nothing else needs it.
	img := Item{}
	if rt != nil && rt.ImageRef != "" {
		img = Item{Kind: "image", Name: rt.ImageRef, Identity: rt.ImageID}
	} else if rec := m.reinstallRecord(appID); rec != nil {
		img = Item{Kind: "image", Name: rec.ImageRef, Identity: rec.ImageID}
	}
	images := map[string]Item{}
	if img.Name != "" {
		images[img.Name] = img
	}
	if action == ActCleanupFailed || action == ActDiscardFailed {
		rows, err := m.S.DB.Query(`SELECT s.observation_json FROM operation_step s JOIN operation o ON o.id=s.operation_id
WHERE o.app_id=? AND o.action='install' AND s.action='pull_image' AND s.state='done' ORDER BY o.created_at,o.id,s.seq`, appID)
		if err != nil {
			return err
		}
		for _, row := range rows {
			var pull struct {
				Ref string `json:"ref"`
				ID  string `json:"image_id"`
			}
			if json.Unmarshal([]byte(row.Str("observation_json")), &pull) == nil && pull.Ref != "" && pull.ID != "" {
				images[pull.Ref] = Item{Kind: "image", Name: pull.Ref, Identity: pull.ID}
			}
		}
		if m.E.Ownership != nil {
			selected, err := m.E.ID(ctx)
			if err != nil {
				return err
			}
			rows, err := m.S.DB.Query(`SELECT DISTINCT image.locator,image.observed_identity,image.state
FROM owned_object image JOIN owned_object_reference r ON r.object_id=image.id
JOIN operation o ON o.id=r.owner_id WHERE image.kind='image_ref' AND image.engine_id=? AND image.state<>'absent'
AND r.role='attempt' AND o.app_id=? AND o.action='install'`, selected, appID)
			if err != nil {
				return err
			}
			for _, row := range rows {
				item := Item{Kind: "image", Name: row.Str("locator"), Identity: row.Str("observed_identity")}
				if row.Str("state") != "present" || item.Identity == "" {
					delete(images, item.Name)
					item.Reason = "the acquisition outcome is unverified; the reference is preserved"
					inv.Unresolved = append(inv.Unresolved, item)
					continue
				}
				images[item.Name] = item
			}
		}
	}
	for _, image := range images {
		if err := m.collectImage(ctx, appID, inv, own, image); err != nil {
			return err
		}
	}

	// Volumes: recorded app-owned volumes, by identity.
	vols, err := m.recordedVolumes(appID)
	if err != nil {
		return errf(409, "inventory_unverified", false, "browser profile inventory could not be read")
	}
	attached := map[string]bool{}
	if rt != nil && rt.ContainerID != "" {
		if c, err := m.E.ContainerState(ctx, rt.ContainerID); err == nil && c.Labels[engine.LabelApp] == appID {
			for _, mt := range c.Mounts {
				if mt.Type == "volume" {
					attached[mt.Name] = true
				}
			}
		}
	}
	names := make([]string, 0, len(vols))
	for n := range vols {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		v := vols[n]
		obs, err := m.E.InspectVolume(ctx, n)
		if errors.Is(err, engine.ErrNotFound) {
			if !data {
				inv.Preserve = append(inv.Preserve, Item{Kind: "volume", Name: n, Reason: "recorded but missing on the engine", Data: true})
			}
			continue
		}
		if err != nil {
			return errf(503, "engine_unavailable", true, "volume %s could not be inspected: %v", n, err)
		}
		it := Item{Kind: "volume", Name: n, Identity: obs.Identity(), Data: true}
		switch {
		case obs.Labels[engine.LabelManaged] != "true" || obs.Labels[engine.LabelApp] != appID:
			it.Reason = "not labelled as this app's volume; preserved"
			inv.Unresolved = append(inv.Unresolved, it)
			continue
		case v.Identity != "" && v.Identity != obs.Identity():
			it.Reason = "a volume with this name exists but is a different generation than the recorded one; preserved"
			inv.Unresolved = append(inv.Unresolved, it)
			continue
		case v.Identity == "" && !attached[n]:
			it.Reason = "recorded before ATL kept volume identities and not attached to the verified runtime; ownership cannot be proven"
			inv.Unresolved = append(inv.Unresolved, it)
			continue
		}
		if !data {
			it.Reason = "retained app data"
			inv.Preserve = append(inv.Preserve, it)
			continue
		}
		users, err := m.volumeUsers(ctx, n, own)
		if err != nil {
			return errf(503, "engine_unavailable", true, "volume users could not be checked: %v", err)
		}
		if users != "" {
			it.Reason = users
			inv.Preserve = append(inv.Preserve, it)
			continue
		}
		inv.Remove = append(inv.Remove, it)
		inv.Unknown = append(inv.Unknown, "size of volume "+n)
	}
	// Labelled volumes outside the recorded inventory are reported, never deleted.
	if out, _, err := m.E.R.Run(ctx, nil, "volume", "ls", "-q", "--filter", "label="+engine.LabelApp+"="+appID); err == nil {
		for _, n := range strings.Fields(string(out)) {
			if _, ok := vols[n]; !ok && strings.HasPrefix(n, "atl_") {
				inv.Unresolved = append(inv.Unresolved, Item{Kind: "volume", Name: n, Data: true,
					Reason: "carries this app's label but is not in its recorded inventory; preserved"})
			}
		}
	}

	// Host folders and model files are never removed.
	if rt != nil {
		for _, b := range rt.Binds {
			inv.Preserve = append(inv.Preserve, Item{Kind: "bind", Name: b.Source, Reason: "named folder or model file outside ATL's app storage"})
		}
	}
	if err := m.collectBuiltArchives(appID, data, inv); err != nil {
		return err
	}
	for _, x := range inv.Remove {
		if x.Bytes != nil {
			inv.EstimatedReclaimBytes += *x.Bytes
		}
	}
	if data && inv.hasData() {
		inv.Irreversible = append(inv.Irreversible,
			"Deleted volumes and image archives can only be recovered from an independent backup.")
	}
	sortItems(inv.Remove)
	sortItems(inv.Preserve)
	sortItems(inv.Unresolved)
	return nil
}

func (m *Manager) collectImage(ctx context.Context, appID string, inv *Inventory, own map[string]bool, img Item) error {
	id, size, err := m.E.ImageInfo(ctx, img.Name)
	switch {
	case err != nil && !errors.Is(err, engine.ErrNotFound):
		return errf(503, "engine_unavailable", true, "the app image could not be inspected: %v", err)
	case err != nil: // already absent: nothing to do
	case img.Identity != "" && id != img.Identity:
		img.Reason = "the reference now names a different image; preserved"
		inv.Unresolved = append(inv.Unresolved, img)
	default:
		img.Identity = id
		why, err := m.imageShared(ctx, appID, id, img.Name, own)
		if err != nil {
			return errf(503, "engine_unavailable", true, "image references could not be checked: %v", err)
		}
		created, err := m.isCreatedImage(ctx, img.Name, id)
		if err != nil {
			return errf(503, "engine_unavailable", true, "image creation evidence could not be checked: %v", err)
		}
		if why != "" || !created {
			if why == "" {
				why = "image acquisition provenance could not authorise deletion"
			}
			img.Reason = why
			inv.Preserve = append(inv.Preserve, img)
			inv.Unknown = append(inv.Unknown, "shared image layers")
		} else {
			s := size
			img.Bytes = &s
			inv.Remove = append(inv.Remove, img)
		}
	}
	return nil
}

// volumeUsers reports containers outside the removal set that mount a volume.
func (m *Manager) volumeUsers(ctx context.Context, name string, own map[string]bool) (string, error) {
	out, _, err := m.E.R.Run(ctx, nil, "ps", "-aq", "--no-trunc", "--filter", "volume="+name)
	if err != nil {
		return "", err
	}
	for _, id := range strings.Fields(string(out)) {
		if !own[id] {
			return "mounted by another container (" + shortRef(id) + ")", nil
		}
	}
	return "", nil
}

// helperImage reports whether an observed image reference is ATL's own
// helper (or display browser) image, i.e. an object only ATL creates.
func (m *Manager) helperImage(ref string) bool {
	if strings.HasPrefix(ref, "atl/helper:") || (m.SB != nil && ref == m.SB.HelperImage) {
		return true
	}
	return m.BrowserImage != "" && ref == m.BrowserImage
}

// LabelProvider marks a link relay with the provider app it reaches.
const LabelProvider = engine.LabelProvider

// ---------------------------------------------------------------------
// Previews and admission

// Preview is a single-use confirmation target bound to an inventory digest.
type Preview struct {
	ID        string         `json:"id"`
	AppID     string         `json:"app_id"`
	Action    string         `json:"action"`
	Digest    string         `json:"digest"`
	ExpiresAt string         `json:"expires_at"`
	Inventory *Inventory     `json:"inventory,omitempty"`
	Reinstall *ReinstallPlan `json:"reinstall,omitempty"`
	Privatize *PrivatizePlan `json:"privatize,omitempty"`
	Rollback  *RollbackPlan  `json:"rollback,omitempty"`
	RetrySame *RetrySamePlan `json:"retry_same,omitempty"`
	Note      string         `json:"note"`
}

// PreviewLifecycle prepares a single-use preview for uninstall, retained-data
// deletion, reinstall or the permanent-deletion part of a cleanup retry.
func (m *Manager) PreviewLifecycle(ctx context.Context, appID, action string) (*Preview, error) {
	p := &Preview{ID: store.NewID("lp"), AppID: appID, Action: action,
		ExpiresAt: m.now().Add(previewLifetimeM * 60 * 1e9).UTC().Format("2006-01-02T15:04:05Z")}
	switch action {
	case ActRetrySameVersion:
		plan, err := m.planRetrySame(ctx, appID)
		if err != nil {
			return nil, err
		}
		p.RetrySame, p.Digest = &plan, plan.digest()
		p.Note = "Continue the same approval from the verified candidate. The completed create is reused."
	case ActRollbackSafely:
		plan, _, err := m.planRollback(ctx, appID)
		if err != nil {
			return nil, err
		}
		p.Rollback, p.Digest = &plan, plan.digest()
		p.Note = "Start the exact previous runtime after verifying that the stopped candidate could not write its persistent data."
	case ActUninstall, ActDeleteData, ActRemoveKeep, ActCleanupFailed, ActDiscardFailed:
		inv, err := m.Inventory(ctx, appID, action)
		if err != nil {
			return nil, err
		}
		p.Inventory, p.Digest = inv, inv.Digest()
		p.Note = "Only the targets listed for removal are deleted. Preserved and unresolved items are kept. Confirmation is single-use and expires in 15 minutes."
	case ActRetryCleanup:
		inv, err := m.remainingCleanup(ctx, appID)
		if err != nil {
			return nil, err
		}
		p.Inventory, p.Digest = inv, inv.Digest()
		p.Note = "Remaining items from the interrupted cleanup, reconciled against the engine. Confirm to remove them."
	case ActReinstall:
		plan, err := m.planReinstall(ctx, appID)
		if err != nil {
			return nil, err
		}
		p.Reinstall, p.Digest = plan, plan.Digest()
		p.Note = "Reinstall recreates the app from its recorded digest and attaches its original data. Nothing newer is substituted."
	case ActMakePrivate:
		plan, err := m.planPrivatize(ctx, appID)
		if err != nil {
			return nil, err
		}
		p.Privatize, p.Digest = plan, plan.Digest()
		p.Note = "The service is stopped, its external destinations, credentials, host publication and cloud-capable consumers are revoked, and it is recreated on its internal network. It becomes eligible only after private verification passes."
	default:
		return nil, errf(400, "malformed", false, "no preview for action %s", action)
	}
	body, _ := json.Marshal(p)
	_, _, err := m.S.DB.Exec("INSERT INTO lifecycle_preview(id,app_id,action,body,digest,expires_at,state,created_at) VALUES(?,?,?,?,?,?,'open',?)",
		p.ID, appID, action, body, p.Digest, p.ExpiresAt, store.Now())
	return p, err
}

// CancelPreview invalidates an open preview (owner cancellation).
func (m *Manager) CancelPreview(previewID string) error {
	_, n, err := m.S.DB.Exec("UPDATE lifecycle_preview SET state='cancelled' WHERE id=? AND state='open'", previewID)
	if err == nil && n == 0 {
		return errf(409, "preview_invalid", false, "the preview is not open")
	}
	return err
}

// ConfirmLifecycle admits the mutation and consumes the validated preview in
// one transaction. A duplicate submission with the same idempotency key
// returns the existing operation; a changed inventory, expiry, cancellation
// or prior consumption requires a fresh preview.
func (m *Manager) ConfirmLifecycle(ctx context.Context, previewID, digest, idemKey string) (*Op, error) {
	if strings.TrimSpace(idemKey) == "" {
		return nil, errf(400, "idempotency_key_required", false, "an Idempotency-Key header is required")
	}
	hash := bodyHash([]byte(previewID + "|" + digest))
	if r, err := m.S.DB.QueryRow("SELECT * FROM operation WHERE idempotency_key=?", idemKey); err == nil {
		if r.Str("request_sha256") != hash {
			return nil, &Error{Code: "idempotency_conflict", Reason: "this Idempotency-Key was used with different content", OperationID: r.Str("id"), HTTP: 409}
		}
		return rowOp(r), nil
	}
	if value, _, err := m.S.GetSetting(retryConfirmationKey(idemKey)); err != nil {
		return nil, err
	} else if value != "" {
		var previous retryConfirmation
		if json.Unmarshal([]byte(value), &previous) != nil || previous.Hash != hash {
			return nil, errf(409, "idempotency_conflict", false, "this Idempotency-Key was used with different content")
		}
		return m.Get(previous.Attempt)
	}
	r, err := m.S.DB.QueryRow("SELECT * FROM lifecycle_preview WHERE id=?", previewID)
	if err != nil {
		return nil, errf(404, "preview_invalid", false, "the preview does not exist; prepare a new preview")
	}
	var p Preview
	b, _ := r["body"].([]byte)
	_ = json.Unmarshal(b, &p)
	if r.Str("state") != "open" {
		return nil, errf(409, "preview_invalid", false, "the preview was already %s; prepare a new preview", r.Str("state"))
	}
	if digest != r.Str("digest") {
		return nil, errf(409, "digest_mismatch", false, "the confirmation does not match the preview")
	}
	if exp, _ := parseTime(r.Str("expires_at")); m.now().After(exp) {
		return nil, errf(409, "preview_expired", false, "the preview expired; prepare a new preview")
	}
	if p.Action == ActRetrySameVersion {
		return m.confirmRetrySame(ctx, p, digest, idemKey, hash)
	}
	// Recompute the target set: changed identity or a new reference
	// invalidates the stale approval.
	var cur string
	switch p.Action {
	case ActRollbackSafely:
		plan, _, err := m.planRollback(ctx, p.AppID)
		if err != nil {
			return nil, err
		}
		cur = plan.digest()
	case ActReinstall:
		plan, err := m.planReinstall(ctx, p.AppID)
		if err != nil {
			return nil, err
		}
		if len(plan.Blocked) > 0 {
			return nil, errf(409, "reinstall_blocked", false, "reinstall is blocked: %s", strings.Join(plan.Blocked, "; "))
		}
		cur = plan.Digest()
	case ActRetryCleanup:
		inv, err := m.remainingCleanup(ctx, p.AppID)
		if err != nil {
			return nil, err
		}
		cur = inv.Digest()
	case ActMakePrivate:
		plan, err := m.planPrivatize(ctx, p.AppID)
		if err != nil {
			return nil, err
		}
		if len(plan.Blocked) > 0 {
			return nil, errf(409, "privatize_blocked", false, "%s", strings.Join(plan.Blocked, "; "))
		}
		cur = plan.Digest()
	default:
		inv, err := m.Inventory(ctx, p.AppID, p.Action)
		if err != nil {
			return nil, err
		}
		cur = inv.Digest()
	}
	if cur != p.Digest {
		_, _, _ = m.S.DB.Exec("UPDATE lifecycle_preview SET state='cancelled' WHERE id=? AND state='open'", previewID)
		return nil, errf(409, "preview_changed", false, "the app's resources changed since the preview; prepare a new preview")
	}
	opID := store.NewID("op")
	now := store.Now()
	failedCleanup := p.Action == ActCleanupFailed || p.Action == ActDiscardFailed
	rollback := p.Action == ActRollbackSafely && p.Rollback != nil
	if failedCleanup || rollback {
		m.mu.Lock()
	}
	err = m.S.DB.Tx(func(tx *sqlite.Tx) error {
		pr, err := tx.QueryRow("SELECT state FROM lifecycle_preview WHERE id=?", previewID)
		if err != nil || pr.Str("state") != "open" {
			return errf(409, "preview_invalid", false, "the preview was already used or cancelled; prepare a new preview")
		}
		if failedCleanup {
			attempts, err := tx.Query("SELECT id FROM operation WHERE app_id=? AND action='install'", p.AppID)
			if err != nil {
				return err
			}
			for _, attempt := range attempts {
				if _, busy := m.workers[attempt.Str("id")]; busy {
					return errf(409, "conflict", true, "the installation worker is still settling")
				}
			}
		}
		if rollback {
			if _, busy := m.workers[p.Rollback.Attempt]; busy {
				return errf(409, "conflict", true, "the update worker is still settling")
			}
		}
		if act, err := tx.QueryRow("SELECT id,action,state FROM operation WHERE app_id=? AND state IN ('researching','awaiting_approval','applying','verifying','interrupted')", p.AppID); err == nil {
			allowedRetirement := (failedCleanup && act.Str("action") == "install") || (rollback && act.Str("id") == p.Rollback.Attempt)
			if !allowedRetirement || act.Str("state") != Interrupted {
				return &Error{Code: "conflict", Reason: "another operation is active for this app", OperationID: act.Str("id"), Retryable: true, HTTP: 409}
			}
			if err := m.Reg.RevokeOperation(tx, act.Str("id")); err != nil {
				return err
			}
			if err := setStateTx(tx, act.Str("id"), Cancelled, map[string]any{"current_step": nil}); err != nil {
				return err
			}
		} else if !errors.Is(err, sqlite.ErrNoRows) {
			return err
		}
		rq, _ := json.Marshal(map[string]any{"preview_id": previewID, "digest": digest})
		if _, _, err := tx.Exec(`INSERT INTO operation(id,app_id,action,state,idempotency_key,request_sha256,request_json,current_step,created_at,updated_at)
VALUES(?,?,?,?,?,?,?,'queued',?,?)`, opID, p.AppID, p.Action, Applying, idemKey, hash, "{}", now, now); err != nil {
			return err
		}
		_ = rq
		_, _, err = tx.Exec("UPDATE lifecycle_preview SET state='consumed', operation_id=? WHERE id=?", opID, previewID)
		return err
	})
	if failedCleanup || rollback {
		m.mu.Unlock()
	}
	if err != nil {
		return nil, err
	}
	m.S.Audit("owner", "lifecycle."+p.Action, p.AppID, map[string]any{"operation": opID, "preview": previewID, "digest": digest})
	m.spawn(opID, func(ctx context.Context) { m.runManaged(ctx, opID, &p) })
	return m.Get(opID)
}
