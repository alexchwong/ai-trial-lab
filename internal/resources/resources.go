// Package resources is ATL's resource registry and grant store (spec v1.3
// §6). Every resource has an owner, kind, canonical host location or
// endpoint, sensitivity and grants. The supervisor derives every mount,
// device and network binding from this registry; proposals may only name
// registered resource IDs.
package resources

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// Built-in resource IDs.
const (
	Egress       = "res_egress" // the supervisor-controlled egress path (destination grants)
	SharedSearch = "res_shared_search"
	Loopback     = "res_loopback" // loopback publication of a service port
)

// Resource is one registry entry.
type Resource struct {
	ID          string         `json:"id"`
	Owner       string         `json:"owner"`
	Kind        string         `json:"kind"`
	Label       string         `json:"label"`
	Location    string         `json:"location"`
	Sensitivity string         `json:"sensitivity"`
	Detail      map[string]any `json:"detail,omitempty"`
	Version     int64          `json:"version"`
}

// Grant is a stored grant.
type Grant struct {
	ID              string  `json:"id"`
	ResourceID      string  `json:"resource_id"`
	Subject         string  `json:"subject"`
	Mode            string  `json:"mode"`
	Destination     *string `json:"destination"`
	Scope           string  `json:"scope"`
	OperationID     string  `json:"operation_id"`
	State           string  `json:"state"`
	RuntimeIdentity string  `json:"runtime_identity"`
	Version         int64   `json:"version"`
}

// Registry wraps the store.
type Registry struct {
	S *store.Store
	// Protected are paths no folder may overlap (config, secrets, run, staging).
	Protected []string
}

// Errors.
var (
	ErrNotFound = errors.New("resource not found")
	ErrPath     = errors.New("path refused")
	ErrPolicy   = errors.New("policy denial")
)

// EnsureBuiltins registers the egress path, loopback publication and
// detected GPU device nodes.
func (r *Registry) EnsureBuiltins(devices []Device) error {
	if err := r.put(Resource{ID: Egress, Owner: "atl", Kind: "destination", Label: "Internet egress (allowlisted destinations)", Location: "supervisor-egress", Sensitivity: "public"}); err != nil {
		return err
	}
	if err := r.put(Resource{ID: Loopback, Owner: "atl", Kind: "port", Label: "Publish on this computer only (127.0.0.1)", Location: "127.0.0.1", Sensitivity: "normal"}); err != nil {
		return err
	}
	if err := r.put(Resource{ID: SharedSearch, Owner: "atl", Kind: "endpoint", Label: "Shared SearXNG (public Bing search)", Location: "atl-search:8080", Sensitivity: "public"}); err != nil {
		return err
	}
	for _, d := range devices {
		id := "res_dev_" + strings.NewReplacer("/", "_", ".", "_").Replace(strings.TrimPrefix(d.Path, "/dev/"))
		if err := r.put(Resource{ID: id, Owner: "atl", Kind: "device", Label: d.Label, Location: d.Path, Sensitivity: "normal",
			Detail: map[string]any{"gid": d.GID}}); err != nil {
			return err
		}
	}
	return nil
}

// Device is a detected host device node.
type Device struct {
	Path  string
	GID   int
	Label string
}

// DetectGPUDevices lists render nodes and /dev/kfd (Linux).
func DetectGPUDevices() []Device {
	var out []Device
	matches, _ := filepath.Glob("/dev/dri/renderD*")
	sort.Strings(matches)
	for _, m := range matches {
		out = append(out, Device{Path: m, GID: gidOf(m), Label: "GPU render node " + filepath.Base(m)})
	}
	if _, err := os.Stat("/dev/kfd"); err == nil {
		out = append(out, Device{Path: "/dev/kfd", GID: gidOf("/dev/kfd"), Label: "AMD compute interface (/dev/kfd)"})
	}
	return out
}

func gidOf(p string) int {
	fi, err := os.Stat(p)
	if err != nil {
		return 0
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int(st.Gid)
	}
	return 0
}

func (r *Registry) put(res Resource) error {
	return putResource(r.S.DB, res)
}

type resourceDB interface {
	Exec(string, ...any) (int64, int64, error)
	QueryRow(string, ...any) (sqlite.Row, error)
}

func putResource(db resourceDB, res Resource) error {
	d, err := json.Marshal(res.Detail)
	if err != nil {
		return err
	}
	_, _, err = db.Exec(`INSERT INTO resource(id,owner,kind,label,location,sensitivity,detail_json,created_at) VALUES(?,?,?,?,?,?,?,?)
ON CONFLICT(id) DO UPDATE SET label=excluded.label, location=excluded.location, detail_json=excluded.detail_json,
  sensitivity=excluded.sensitivity,
  version=version + CASE WHEN sensitivity<>excluded.sensitivity OR location<>excluded.location THEN 1 ELSE 0 END`,
		res.ID, res.Owner, res.Kind, res.Label, res.Location, res.Sensitivity, string(d), store.Now())
	return err
}

// CanonicalDir validates a host directory: absolute, existing, a directory,
// not the root or home directory and not overlapping protected paths. It
// returns the fully resolved real path, which is what ATL stores and mounts;
// execution re-resolves it and refuses if the location now resolves
// elsewhere (a swapped symbolic link), so bind sources never follow links.
func (r *Registry) CanonicalDir(p string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("%w: use an absolute path", ErrPath)
	}
	clean := filepath.Clean(p)
	real, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(real)
	if err != nil || !fi.IsDir() {
		return "", fmt.Errorf("%w: not a directory", ErrPath)
	}
	if real == "/" {
		return "", fmt.Errorf("%w: the filesystem root cannot be shared", ErrPath)
	}
	if home, _ := os.UserHomeDir(); home != "" && (real == filepath.Clean(home) || real == evalOr(home)) {
		return "", fmt.Errorf("%w: the whole home directory cannot be shared", ErrPath)
	}
	for _, pr := range r.Protected {
		if Overlaps(real, pr) || Overlaps(real, evalOr(pr)) {
			return "", fmt.Errorf("%w: overlaps ATL's protected state", ErrPath)
		}
	}
	return real, nil
}

// Overlaps reports whether either path contains the other.
func Overlaps(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	return a == b || strings.HasPrefix(a, b+string(filepath.Separator)) || strings.HasPrefix(b, a+string(filepath.Separator))
}

// RegisterFolder registers a named folder.
func (r *Registry) RegisterFolder(label, path, sensitivity, owner string) (Resource, error) {
	if sensitivity != "normal" && sensitivity != "private" && sensitivity != "public" {
		return Resource{}, fmt.Errorf("%w: sensitivity must be public, normal or private", ErrPolicy)
	}
	real, err := r.CanonicalDir(path)
	if err != nil {
		return Resource{}, err
	}
	all, err := r.List("folder")
	if err != nil {
		return Resource{}, err
	}
	for _, f := range all {
		if Overlaps(f.Location, real) && f.Location != real {
			// Nested folders with different sensitivity would expose one through the other.
			if f.Sensitivity != sensitivity || f.Owner != owner {
				return Resource{}, fmt.Errorf("%w: overlaps folder %q with different sensitivity or owner", ErrPath, f.Label)
			}
		}
		if f.Location == real {
			return f, nil
		}
	}
	res := Resource{ID: store.NewID("res"), Owner: owner, Kind: "folder", Label: label, Location: real, Sensitivity: sensitivity}
	return res, r.put(res)
}

// RegisterModel registers a model file (granted read-only).
func (r *Registry) RegisterModel(label, path, digest string, size int64) (Resource, error) {
	all, _ := r.List("model")
	for _, m := range all {
		if m.Location == path {
			return m, nil
		}
	}
	res := Resource{ID: store.NewID("res"), Owner: "owner", Kind: "model", Label: label, Location: path, Sensitivity: "normal",
		Detail: map[string]any{"digest": digest, "size_bytes": size}}
	return res, r.put(res)
}

// RegisterCredential registers a route credential (never mountable).
func (r *Registry) RegisterCredential(routeID, secretName string) (Resource, error) {
	res := Resource{ID: "res_cred_" + routeID, Owner: "atl", Kind: "credential", Label: "Credential of route " + routeID, Location: secretName, Sensitivity: "secret"}
	return res, r.put(res)
}

// RegisterEndpoint registers a managed service endpoint another app may
// consume (for example a local inference server).
//
// The endpoint is identified by app, service and declared port name, and its
// location uses the app's unique network alias. Re-registration updates the
// sensitivity and bumps the resource version when authority changes;
// becamePrivate reports a normal → private transition so callers can
// reconcile existing consumers.
func (r *Registry) RegisterEndpoint(appID, service, portName string, port int, private bool) (res Resource, becamePrivate bool, err error) {
	return registerEndpoint(r.S.DB, appID, service, portName, port, private)
}

// RegisterEndpointTx records API reachability in the same transaction as
// the app and operation states that make the endpoint visible to owners.
func (r *Registry) RegisterEndpointTx(tx *sqlite.Tx, appID, service, portName string, port int, private bool) (Resource, bool, error) {
	return registerEndpoint(tx, appID, service, portName, port, private)
}

func registerEndpoint(db resourceDB, appID, service, portName string, port int, private bool) (res Resource, becamePrivate bool, err error) {
	sens := "normal"
	if private {
		sens = "private"
	}
	id := "res_ep_" + appID + "_" + service + "_" + portName
	prev, err := db.QueryRow("SELECT sensitivity FROM resource WHERE id=?", id)
	if err != nil && !errors.Is(err, sqlite.ErrNoRows) {
		return Resource{}, false, err
	}
	existed := err == nil
	res = Resource{ID: id, Owner: appID, Kind: "endpoint", Label: fmt.Sprintf("%s service %s port %s (%d)", appID, service, portName, port),
		Location: fmt.Sprintf("%s:%d", UniqueAlias(appID, service), port), Sensitivity: sens,
		Detail: map[string]any{"app_id": appID, "service": service, "port_name": portName, "port": port}}
	if err = putResource(db, res); err != nil {
		return res, false, err
	}
	return res, existed && prev.Str("sensitivity") != "private" && private, nil
}

// UniqueAlias is an app service's network alias that is unique across apps.
func UniqueAlias(appID, service string) string {
	return strings.ReplaceAll(strings.ToLower(appID), "_", "-") + "-" + strings.ToLower(service)
}

// Get returns a resource.
func (r *Registry) Get(id string) (Resource, error) {
	row, err := r.S.DB.QueryRow("SELECT * FROM resource WHERE id=?", id)
	if errors.Is(err, sqlite.ErrNoRows) {
		return Resource{}, ErrNotFound
	}
	if err != nil {
		return Resource{}, err
	}
	return rowRes(row), nil
}

// List returns resources, optionally filtered by kind.
func (r *Registry) List(kind string) ([]Resource, error) {
	q, args := "SELECT * FROM resource ORDER BY kind, label", []any{}
	if kind != "" {
		q, args = "SELECT * FROM resource WHERE kind=? ORDER BY label", []any{kind}
	}
	rows, err := r.S.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	out := []Resource{}
	for _, row := range rows {
		out = append(out, rowRes(row))
	}
	return out, nil
}

// Remove deletes a resource that has no live grants.
func (r *Registry) Remove(id string) error {
	return r.S.DB.Tx(func(tx *sqlite.Tx) error {
		rows, err := tx.Query("SELECT id FROM grant_ WHERE resource_id=? AND state IN ('provisional','committed')", id)
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			return fmt.Errorf("%w: the resource is still granted", ErrPolicy)
		}
		_, _, err = tx.Exec("DELETE FROM grant_ WHERE resource_id=?", id)
		if err == nil {
			_, _, err = tx.Exec("DELETE FROM resource WHERE id=?", id)
		}
		return err
	})
}

func rowRes(row sqlite.Row) Resource {
	res := Resource{ID: row.Str("id"), Owner: row.Str("owner"), Kind: row.Str("kind"), Label: row.Str("label"),
		Location: row.Str("location"), Sensitivity: row.Str("sensitivity"), Version: row.Int("version")}
	if d := row.Str("detail_json"); d != "" && d != "null" {
		_ = json.Unmarshal([]byte(d), &res.Detail)
	}
	return res
}

// Info adapts the registry for contract validation.
func (r *Registry) Info(id string) (contract.ResourceInfo, bool) {
	res, err := r.Get(id)
	if err != nil {
		return contract.ResourceInfo{}, false
	}
	return contract.ResourceInfo{Kind: res.Kind, Sensitivity: res.Sensitivity, Owner: res.Owner}, true
}

// GID returns a device resource's group ID.
func (res Resource) GID() int {
	if v, ok := res.Detail["gid"].(float64); ok {
		return int(v)
	}
	if v, ok := res.Detail["gid"].(string); ok {
		n, _ := strconv.Atoi(v)
		return n
	}
	return 0
}

// --- grants ---

// RecordProposed stores a proposal's grants (state proposed) for an operation
// revision, replacing earlier proposed grants of that operation.
func (r *Registry) RecordProposed(tx *sqlite.Tx, opID string, rev int, gs []contract.Grant) error {
	if _, _, err := tx.Exec("DELETE FROM grant_ WHERE operation_id=? AND state='proposed'", opID); err != nil {
		return err
	}
	now := store.Now()
	for _, g := range gs {
		var dest any
		if g.Destination != nil {
			dest = *g.Destination
		}
		if _, _, err := tx.Exec(`INSERT INTO grant_(id,resource_id,subject,mode,destination,scope,operation_id,state,created_at,updated_at)
VALUES(?,?,?,?,?,?,?,'proposed',?,?)`, GrantID(opID, rev, g.ID), g.ResourceID, g.Subject, g.Mode, dest, g.Scope, opID, now, now); err != nil {
			return err
		}
	}
	return nil
}

// GrantID is the stored ID of a proposal grant.
func GrantID(opID string, rev int, id string) string { return fmt.Sprintf("%s/r%d/%s", opID, rev, id) }

// Activate makes an operation's approved grants provisional (bound to the
// approved operation and its named runtime) when execution starts.
func (r *Registry) Activate(tx *sqlite.Tx, opID, runtimeIdentity string) error {
	_, _, err := tx.Exec("UPDATE grant_ SET state='provisional', runtime_identity=?, updated_at=?, version=version+1 WHERE operation_id=? AND state='proposed'",
		runtimeIdentity, store.Now(), opID)
	return err
}

// Commit turns runtime grants of a successful operation into committed
// grants, ends operation-scope grants, and revokes the app's older runtime
// grants that the new manifest replaces.
func (r *Registry) Commit(tx *sqlite.Tx, opID, appID, runtimeIdentity string) error {
	now := store.Now()
	if _, _, err := tx.Exec("UPDATE grant_ SET state='revoked', updated_at=?, version=version+1 WHERE subject=? AND state='committed' AND operation_id<>?", now, appID, opID); err != nil {
		return err
	}
	if _, _, err := tx.Exec("UPDATE grant_ SET state='committed', runtime_identity=?, updated_at=?, version=version+1 WHERE operation_id=? AND state='provisional' AND scope='runtime'", runtimeIdentity, now, opID); err != nil {
		return err
	}
	_, _, err := tx.Exec("UPDATE grant_ SET state='revoked', updated_at=?, version=version+1 WHERE operation_id=? AND state IN ('proposed','provisional')", now, opID)
	return err
}

// RevokeOperation revokes an operation's proposed and provisional grants
// (cancellation, failure, superseded approval).
func (r *Registry) RevokeOperation(tx *sqlite.Tx, opID string) error {
	_, _, err := tx.Exec("UPDATE grant_ SET state='revoked', updated_at=?, version=version+1 WHERE operation_id=? AND state IN ('proposed','provisional')", store.Now(), opID)
	return err
}

// RevokeApp revokes every live grant held by an app (removal).
func (r *Registry) RevokeApp(tx *sqlite.Tx, appID string) error {
	_, _, err := tx.Exec("UPDATE grant_ SET state='revoked', updated_at=?, version=version+1 WHERE subject=? AND state IN ('proposed','provisional','committed')", store.Now(), appID)
	return err
}

// RevokeGrant revokes a single committed grant by the owner.
func (r *Registry) RevokeGrant(id string) (Grant, error) {
	var g Grant
	err := r.S.DB.Tx(func(tx *sqlite.Tx) error {
		row, err := tx.QueryRow("SELECT * FROM grant_ WHERE id=?", id)
		if err != nil {
			return ErrNotFound
		}
		g = rowGrant(row)
		_, _, err = tx.Exec("UPDATE grant_ SET state='revoked', updated_at=?, version=version+1 WHERE id=?", store.Now(), id)
		return err
	})
	return g, err
}

// Grants returns grants filtered by subject and/or operation and states.
func (r *Registry) Grants(subject, opID string, states ...string) ([]Grant, error) {
	q := "SELECT * FROM grant_ WHERE 1=1"
	var args []any
	if subject != "" {
		q += " AND subject=?"
		args = append(args, subject)
	}
	if opID != "" {
		q += " AND operation_id=?"
		args = append(args, opID)
	}
	if len(states) > 0 {
		q += " AND state IN (" + strings.TrimSuffix(strings.Repeat("?,", len(states)), ",") + ")"
		for _, s := range states {
			args = append(args, s)
		}
	}
	rows, err := r.S.DB.Query(q+" ORDER BY id", args...)
	if err != nil {
		return nil, err
	}
	out := []Grant{}
	for _, row := range rows {
		out = append(out, rowGrant(row))
	}
	return out, nil
}

func rowGrant(row sqlite.Row) Grant {
	g := Grant{ID: row.Str("id"), ResourceID: row.Str("resource_id"), Subject: row.Str("subject"), Mode: row.Str("mode"),
		Scope: row.Str("scope"), OperationID: row.Str("operation_id"), State: row.Str("state"),
		RuntimeIdentity: row.Str("runtime_identity"), Version: row.Int("version")}
	if d := row.Str("destination"); d != "" {
		g.Destination = &d
	}
	return g
}

// --- policy ---

// CloudCapable reports whether a set of grants makes a runtime
// cloud-capable: any external egress or cloud credential.
func CloudCapable(gs []contract.Grant, kindOf func(string) string) bool {
	for _, g := range gs {
		if g.ResourceID == SharedSearch {
			return true
		}
		switch kindOf(g.ResourceID) {
		case "destination", "credential":
			return true
		}
	}
	return false
}

// CheckPrivacy enforces the private/cloud-capable separation for a set of
// grants to one subject: private folders, models, volumes or endpoints may
// not be reachable by a cloud-capable runtime, and private runtimes have no
// internet egress or cloud credentials.
func (r *Registry) CheckPrivacy(gs []contract.Grant, private bool) error {
	kind := func(id string) string {
		if strings.HasPrefix(id, contract.NewVolumePrefix) {
			return "volume"
		}
		res, err := r.Get(id)
		if err != nil {
			return ""
		}
		return res.Kind
	}
	cloud := CloudCapable(gs, kind)
	if private && cloud {
		return fmt.Errorf("%w: private runtimes have no internet egress or cloud credentials", ErrPolicy)
	}
	if private {
		for _, g := range gs {
			if kind(g.ResourceID) == "port" {
				return fmt.Errorf("%w: private workloads cannot be published on the host; use ATL's private view", ErrPolicy)
			}
		}
	}
	if !cloud {
		return nil
	}
	for _, g := range gs {
		if strings.HasPrefix(g.ResourceID, contract.NewVolumePrefix) {
			continue
		}
		res, err := r.Get(g.ResourceID)
		if err != nil {
			continue
		}
		if res.Sensitivity == "private" {
			return fmt.Errorf("%w: %s is private and cannot be reachable by a cloud-capable runtime; use a reviewed copy", ErrPolicy, res.Label)
		}
	}
	return nil
}

func evalOr(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}
