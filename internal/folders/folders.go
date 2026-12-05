// Package folders manages stable folder IDs, grants, the effective access
// matrix and file handoffs between apps (spec §7).
package folders

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/config"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// Folder is a supervisor-managed folder.
type Folder struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Zone      string `json:"zone"` // cloud, private
	Path      string `json:"path"`
	Shareable bool   `json:"shareable"`
	AppID     string `json:"app_id,omitempty"`
	Kind      string `json:"kind"` // public_inbox, app_inbox, app_outbox, private_inbox, private_outbox, models, exchange
	Version   int64  `json:"version"`
}

// Manager owns folder state.
type Manager struct {
	S     *store.Store
	Paths config.Paths
}

// EnsureDefaults creates the default folders (spec §7).
func (m *Manager) EnsureDefaults() error {
	defs := []Folder{
		{ID: "public-inbox", Label: "Public Inbox", Zone: "cloud", Path: filepath.Join(m.Paths.Cloud, "Inbox"), Kind: "public_inbox"},
		{ID: "exchange", Label: "Exchange", Zone: "cloud", Path: m.Paths.Exchange, Kind: "exchange"},
		{ID: "models", Label: "Models", Zone: "cloud", Path: m.Paths.Models, Kind: "models"},
		{ID: "private-inbox", Label: "Private Inbox", Zone: "private", Path: filepath.Join(m.Paths.Private, "Inbox"), Kind: "private_inbox"},
		{ID: "private-outbox", Label: "Private Outbox", Zone: "private", Path: filepath.Join(m.Paths.Private, "Outbox"), Kind: "private_outbox"},
	}
	for _, f := range defs {
		f.Shareable = true
		if err := m.upsert(f); err != nil {
			return err
		}
	}
	return nil
}

// EnsureAppFolders creates per-app Inbox/Outbox folders.
func (m *Manager) EnsureAppFolders(appID, profile string) (inbox, outbox Folder, err error) {
	root := m.Paths.Cloud
	if profile == "private" {
		root = m.Paths.Private
	}
	inbox = Folder{ID: appID + "-inbox", Label: appID + " Inbox", Zone: profile, Path: filepath.Join(root, "apps", appID, "Inbox"), Shareable: true, AppID: appID, Kind: "app_inbox"}
	outbox = Folder{ID: appID + "-outbox", Label: appID + " Outbox", Zone: profile, Path: filepath.Join(root, "apps", appID, "Outbox"), Shareable: true, AppID: appID, Kind: "app_outbox"}
	if err = m.upsert(inbox); err == nil {
		err = m.upsert(outbox)
	}
	return
}

func (m *Manager) upsert(f Folder) error {
	if err := m.checkShareablePath(f.Path); err != nil {
		return err
	}
	if err := os.MkdirAll(f.Path, 0o755); err != nil {
		return err
	}
	if f.Zone == "private" {
		_ = os.Chmod(f.Path, 0o700)
	}
	_, _, err := m.S.DB.Exec(`INSERT INTO folder(id,label,zone,path,shareable,app_id,kind) VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(id) DO NOTHING`, f.ID, f.Label, f.Zone, f.Path, f.Shareable, nullable(f.AppID), f.Kind)
	return err
}

// checkShareablePath refuses secrets, auth and supervisor metadata.
func (m *Manager) checkShareablePath(p string) error {
	c := filepath.Clean(p)
	for _, forbidden := range []string{m.Paths.Config, m.Paths.Auth, m.Paths.Run} {
		if within(c, forbidden) || within(forbidden, c) {
			return fmt.Errorf("%s overlaps supervisor-private state and cannot be a shareable folder", p)
		}
	}
	return nil
}

// Get returns a folder by id.
func (m *Manager) Get(id string) (Folder, error) {
	r, err := m.S.DB.QueryRow("SELECT * FROM folder WHERE id=?", id)
	if err != nil {
		return Folder{}, fmt.Errorf("folder %s: %w", id, err)
	}
	return rowFolder(r), nil
}

// List returns all folders.
func (m *Manager) List() ([]Folder, error) {
	rows, err := m.S.DB.Query("SELECT * FROM folder ORDER BY zone, id")
	if err != nil {
		return nil, err
	}
	var out []Folder
	for _, r := range rows {
		out = append(out, rowFolder(r))
	}
	return out, nil
}

// RolePath maps a recipe folder role to a folder for an app instance.
func (m *Manager) RolePath(role, appID string) (Folder, error) {
	switch role {
	case "app_inbox":
		return m.Get(appID + "-inbox")
	case "app_outbox":
		return m.Get(appID + "-outbox")
	case "public_inbox":
		return m.Get("public-inbox")
	case "private_inbox":
		return m.Get("private-inbox")
	case "private_outbox":
		return m.Get("private-outbox")
	case "models":
		return m.Get("models")
	case "exchange":
		return m.Get("exchange")
	}
	return Folder{}, fmt.Errorf("unknown folder role %q", role)
}

func rowFolder(r sqlite.Row) Folder {
	return Folder{ID: r.Str("id"), Label: r.Str("label"), Zone: r.Str("zone"), Path: r.Str("path"), Shareable: r.Int("shareable") == 1,
		AppID: r.Str("app_id"), Kind: r.Str("kind"), Version: r.Int("version")}
}

// Cell is one matrix entry.
type Cell struct {
	State   string   `json:"state"` // none, read, read_write, pending, unmanaged, host_account, explicit_uploads
	Live    bool     `json:"live"`
	Detail  []string `json:"detail,omitempty"`
	Warning string   `json:"warning,omitempty"`
}

// Instance is a matrix column.
type Instance struct {
	AppID   string `json:"app_id"`
	Profile string `json:"profile"`
	Kind    string `json:"kind"` // container, native, web
	Project string `json:"project,omitempty"`
	Running bool   `json:"running"`
	Route   string `json:"route,omitempty"`
}

// Matrix is rows=folders, columns=instances.
type Matrix struct {
	Folders   []Folder                   `json:"folders"`
	Instances []Instance                 `json:"instances"`
	Cells     map[string]map[string]Cell `json:"cells"` // folder id → app id → cell
	Warnings  []string                   `json:"warnings"`
}

// BuildMatrix combines grants (intent) with observed mounts (live state).
// observed maps app id → its containers' observed state; a missing entry
// means the instance is stopped and only intent is shown.
func (m *Manager) BuildMatrix(instances []Instance, observed map[string][]engine.ContainerState, extraManaged ...string) (Matrix, error) {
	fs, err := m.List()
	if err != nil {
		return Matrix{}, err
	}
	mx := Matrix{Folders: fs, Instances: instances, Cells: map[string]map[string]Cell{}}
	grants, err := m.S.DB.Query("SELECT folder_id, app_id, access, state FROM grant_")
	if err != nil {
		return mx, err
	}
	intent := map[string]sqlite.Row{}
	for _, g := range grants {
		intent[g.Str("folder_id")+"|"+g.Str("app_id")] = g
	}
	for _, f := range fs {
		mx.Cells[f.ID] = map[string]Cell{}
		for _, in := range instances {
			c := Cell{State: "none"}
			switch in.Kind {
			case "native":
				c = Cell{State: "host_account", Live: true, Detail: []string{"native app runs as your account and can read all lab data, keys and the private workspace (spec v1.1 §6)"}}
			case "web":
				c = Cell{State: "explicit_uploads", Live: true}
			default:
				if g, ok := intent[f.ID+"|"+in.AppID]; ok && g.Str("state") != "revoked" {
					c.State = g.Str("access")
					if g.Str("state") == "pending" {
						c.State = "pending"
					}
				}
				if obs, ok := observed[in.AppID]; ok && in.Running {
					c = liveCell(f, obs, c)
					if c.Warning != "" {
						mx.Warnings = append(mx.Warnings, in.AppID+": "+c.Warning)
					}
				} else {
					c.Detail = append(c.Detail, "stopped: showing last applied configuration, not live access")
				}
			}
			mx.Cells[f.ID][in.AppID] = c
		}
	}
	// Unmanaged mounts: observed sources outside any lab folder.
	for app, cs := range observed {
		for _, ct := range cs {
			for _, mt := range ct.Mounts {
				if mt.Type != "bind" {
					continue
				}
				if !m.isManagedSource(mt.Source, fs) && !inList(mt.Source, extraManaged) {
					mx.Warnings = append(mx.Warnings, fmt.Sprintf("%s: unmanaged mount %s → %s", app, mt.Source, mt.Destination))
				}
			}
		}
	}
	sort.Strings(mx.Warnings)
	return mx, nil
}

func liveCell(f Folder, obs []engine.ContainerState, intent Cell) Cell {
	c := Cell{State: "none", Live: true}
	for _, ct := range obs {
		for _, mt := range ct.Mounts {
			if mt.Type != "bind" {
				continue
			}
			src := filepath.Clean(mt.Source)
			var effective string
			switch {
			case src == filepath.Clean(f.Path):
				effective = access(mt.RW)
			case within(f.Path, src): // mount covers a parent: broader access than the folder
				effective = access(mt.RW)
				c.Detail = append(c.Detail, fmt.Sprintf("%s mounts parent %s (broader effective access)", ct.Service, src))
			case within(src, f.Path):
				c.Detail = append(c.Detail, fmt.Sprintf("%s mounts subfolder %s", ct.Service, src))
				if c.State == "none" {
					effective = "partial_" + access(mt.RW)
				}
			}
			if effective != "" {
				if rank(effective) > rank(c.State) {
					c.State = effective
				}
				c.Detail = append(c.Detail, fmt.Sprintf("%s → %s (%s)", ct.Service, mt.Destination, access(mt.RW)))
			}
		}
	}
	norm := strings.TrimPrefix(c.State, "partial_")
	if intent.State != "pending" && norm != intent.State && !(norm == "none" && intent.State == "none") {
		c.Warning = fmt.Sprintf("drift on %s: granted %s, observed %s", f.ID, intent.State, c.State)
	}
	return c
}

func (m *Manager) isManagedSource(src string, fs []Folder) bool {
	for _, f := range fs {
		if within(src, f.Path) {
			return true
		}
	}
	return within(src, m.Paths.Auth) || within(src, m.Paths.Run) || within(src, m.Paths.Projects)
}

func inList(s string, xs []string) bool {
	for _, x := range xs {
		if filepath.Clean(x) == filepath.Clean(s) {
			return true
		}
	}
	return false
}

func access(rw bool) string {
	if rw {
		return "read_write"
	}
	return "read"
}

func rank(s string) int {
	switch strings.TrimPrefix(s, "partial_") {
	case "read":
		return 1
	case "read_write":
		return 2
	}
	return 0
}

// SetGrant records intent; the caller recreates the container and then
// calls ConfirmGrant after inspect and an access test agree.
func (m *Manager) SetGrant(folderID, appID, accessLevel, target string, expectVersion int64) error {
	f, err := m.Get(folderID)
	if err != nil {
		return err
	}
	if !f.Shareable {
		return errors.New("folder is not shareable")
	}
	return m.S.DB.Tx(func(tx *sqlite.Tx) error {
		r, err := tx.QueryRow("SELECT version FROM grant_ WHERE folder_id=? AND app_id=?", folderID, appID)
		if errors.Is(err, sqlite.ErrNoRows) {
			if expectVersion > 0 {
				return store.ErrStale
			}
			_, _, err = tx.Exec("INSERT INTO grant_(folder_id,app_id,access,target,state,updated_at) VALUES(?,?,?,?,'pending',?)",
				folderID, appID, accessLevel, target, store.Now())
			return err
		}
		if err != nil {
			return err
		}
		if expectVersion >= 0 && r.Int("version") != expectVersion {
			return store.ErrStale
		}
		state := "pending"
		if accessLevel == "none" {
			state = "pending"
		}
		_, _, err = tx.Exec("UPDATE grant_ SET access=?, target=?, state=?, updated_at=?, version=version+1 WHERE folder_id=? AND app_id=?",
			accessLevel, target, state, store.Now(), folderID, appID)
		return err
	})
}

// ConfirmGrant marks a pending grant applied (or revoked for access none).
func (m *Manager) ConfirmGrant(folderID, appID string) error {
	_, _, err := m.S.DB.Exec(`UPDATE grant_ SET state=CASE access WHEN 'none' THEN 'revoked' ELSE 'applied' END,
		updated_at=?, version=version+1 WHERE folder_id=? AND app_id=? AND state='pending'`, store.Now(), folderID, appID)
	return err
}

func within(child, parent string) bool {
	c, p := filepath.Clean(child), filepath.Clean(parent)
	return c == p || strings.HasPrefix(c, p+string(filepath.Separator))
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
