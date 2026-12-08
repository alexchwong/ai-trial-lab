// Package transfer copies files between named folders with Preview →
// Confirm → Copy (spec v1.3 §6). A preview names source, destination, exact
// recipients, bytes and collision resolution, and is bound by a digest over
// content hashes and the recipient set. Confirmation rechecks everything at
// copy time, stages privately and publishes atomically without overwriting.
package transfer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/resources"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// Limits.
const (
	MaxFiles = 1000
	MaxBytes = 4 << 30
	Expiry   = 30 * time.Minute
)

// Item is one file in a preview.
type Item struct {
	Source  string `json:"source"` // relative to the source folder
	Dest    string `json:"dest"`   // relative to the destination folder, after collision resolution
	Bytes   int64  `json:"bytes"`
	SHA256  string `json:"sha256"`
	Renamed bool   `json:"renamed"`
}

// Recipient is an app that can read the destination.
type Recipient struct {
	AppID        string `json:"app_id"`
	Mode         string `json:"mode"`
	CloudCapable bool   `json:"cloud_capable"`
}

// Preview is the reviewed payload.
type Preview struct {
	ID          string      `json:"id"`
	Source      string      `json:"source_resource"`
	SourceLabel string      `json:"source_label"`
	Dest        string      `json:"dest_resource"`
	DestLabel   string      `json:"dest_label"`
	Items       []Item      `json:"items"`
	TotalBytes  int64       `json:"total_bytes"`
	Recipients  []Recipient `json:"recipients"`
	// Private is true for a private source: the copy is permitted only to a
	// private destination whose every recipient is a verified private app.
	Private       bool   `json:"private"`
	Digest        string `json:"digest"`
	ExpiresAt     string `json:"expires_at"`
	CollisionNote string `json:"collision_note"`
}

// Receipt records a completed copy.
type Receipt struct {
	ID         string   `json:"id"`
	PreviewID  string   `json:"preview_id"`
	State      string   `json:"state"`
	Copied     []string `json:"copied"`
	Unverified []string `json:"unverified,omitempty"`
	At         string   `json:"at"`
}

// Manager runs transfers.
type Manager struct {
	S       *store.Store
	Reg     *resources.Registry
	Staging string
	// CloudCapable reports whether an app's runtime is cloud-capable.
	CloudCapable func(appID string) bool
	// PrivateApp reports whether an app is a verified private workload.
	PrivateApp func(appID string) bool
}

// ErrPrivate refuses a copy that would move private content outside the
// private boundary (amendment §3 restriction 1).
var ErrPrivate = fmt.Errorf("%w: private content can be copied only to a private folder whose every recipient is a verified private app; private-to-Cloud copies are refused", resources.ErrPolicy)

// Errors.
var (
	ErrChanged = errors.New("the files, sizes, names or recipients changed since the preview; prepare a fresh preview")
	ErrInvalid = errors.New("the preview is expired, consumed or does not match")
)

// SafeJoin joins a relative path under root, refusing absolute paths,
// traversal and symbolic-link components.
func SafeJoin(root, rel string) (string, error) {
	if rel == "" || filepath.IsAbs(rel) || strings.Contains(rel, "\x00") {
		return "", fmt.Errorf("invalid relative path %q", rel)
	}
	clean := filepath.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes the folder", rel)
	}
	cur := root
	for _, part := range strings.Split(clean, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return "", err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("path %q contains a symbolic link", rel)
		}
	}
	return filepath.Join(root, clean), nil
}

func hashFile(p string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), n, err
}

func (m *Manager) recipients(destID string) ([]Recipient, error) {
	gs, err := m.S.DB.Query("SELECT subject, mode FROM grant_ WHERE resource_id=? AND state IN ('provisional','committed') ORDER BY subject", destID)
	if err != nil {
		return nil, err
	}
	out := []Recipient{}
	for _, g := range gs {
		r := Recipient{AppID: g.Str("subject"), Mode: g.Str("mode")}
		if m.CloudCapable != nil {
			r.CloudCapable = m.CloudCapable(r.AppID)
		}
		out = append(out, r)
	}
	return out, nil
}

// compute builds the preview content deterministically.
func (m *Manager) compute(srcID, destID string, files []string) (*Preview, error) {
	src, err := m.Reg.Get(srcID)
	if err != nil || src.Kind != "folder" {
		return nil, errors.New("source must be a named folder")
	}
	dst, err := m.Reg.Get(destID)
	if err != nil || dst.Kind != "folder" {
		return nil, errors.New("destination must be a named folder")
	}
	if srcID == destID {
		return nil, errors.New("source and destination are the same folder")
	}
	if len(files) == 0 || len(files) > MaxFiles {
		return nil, fmt.Errorf("select between 1 and %d files", MaxFiles)
	}
	p := &Preview{Source: srcID, SourceLabel: src.Label, Dest: destID, DestLabel: dst.Label,
		CollisionNote: "Existing destination files are preserved; colliding copies get a numbered name."}
	taken := map[string]bool{}
	sorted := append([]string(nil), files...)
	sort.Strings(sorted)
	for _, rel := range sorted {
		sp, err := SafeJoin(src.Location, rel)
		if err != nil {
			return nil, err
		}
		fi, err := os.Lstat(sp)
		if err != nil || !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file", rel)
		}
		sum, n, err := hashFile(sp)
		if err != nil {
			return nil, err
		}
		dest, renamed := filepath.Base(rel), false
		for i := 1; ; i++ {
			dp, err := SafeJoin(dst.Location, dest)
			if err != nil {
				return nil, err
			}
			if _, err := os.Lstat(dp); os.IsNotExist(err) && !taken[dest] {
				break
			}
			ext := filepath.Ext(filepath.Base(rel))
			dest, renamed = fmt.Sprintf("%s (%d)%s", strings.TrimSuffix(filepath.Base(rel), ext), i, ext), true
		}
		taken[dest] = true
		p.Items = append(p.Items, Item{Source: rel, Dest: dest, Bytes: n, SHA256: sum, Renamed: renamed})
		p.TotalBytes += n
	}
	if p.TotalBytes > MaxBytes {
		return nil, fmt.Errorf("selection exceeds %d bytes", int64(MaxBytes))
	}
	if p.Recipients, err = m.recipients(destID); err != nil {
		return nil, err
	}
	if src.Sensitivity == "private" {
		p.Private = true
		if dst.Sensitivity != "private" {
			return nil, ErrPrivate
		}
		for _, r := range p.Recipients {
			if r.CloudCapable || m.PrivateApp == nil || !m.PrivateApp(r.AppID) {
				return nil, ErrPrivate
			}
		}
	}
	b, _ := json.Marshal(struct {
		S, D string
		I    []Item
		R    []Recipient
	}{srcID, destID, p.Items, p.Recipients})
	p.Digest = contract.Digest(b)
	return p, nil
}

// NewPreview creates and stores a preview.
func (m *Manager) NewPreview(srcID, destID string, files []string) (*Preview, error) {
	p, err := m.compute(srcID, destID, files)
	if err != nil {
		return nil, err
	}
	p.ID = store.NewID("tp")
	p.ExpiresAt = time.Now().Add(Expiry).UTC().Format(time.RFC3339)
	b, _ := json.Marshal(p)
	_, _, err = m.S.DB.Exec("INSERT INTO transfer_preview(id,source_resource,dest_resource,body,sha256,expires_at,created_at) VALUES(?,?,?,?,?,?,?)",
		p.ID, srcID, destID, b, p.Digest, p.ExpiresAt, store.Now())
	return p, err
}

// Confirm copies exactly the reviewed payload if nothing changed.
func (m *Manager) Confirm(previewID, digest string) (*Receipt, error) {
	return m.ConfirmWith(previewID, digest, nil)
}

// ConfirmWith is Confirm with progress reporting: progress (optional) is
// told the phase entered and the number of files actually published so far
// out of the reviewed total. Staged bytes never count as published.
func (m *Manager) ConfirmWith(previewID, digest string, progress func(stage string, committed, total int)) (*Receipt, error) {
	report := func(string, int, int) {}
	if progress != nil {
		report = progress
	}
	var p Preview
	if err := m.S.DB.Tx(func(tx *sqlite.Tx) error {
		r, err := tx.QueryRow("SELECT * FROM transfer_preview WHERE id=?", previewID)
		if err != nil {
			return ErrInvalid
		}
		b, _ := r["body"].([]byte)
		_ = json.Unmarshal(b, &p)
		exp, _ := time.Parse(time.RFC3339, r.Str("expires_at"))
		if r.Int("consumed") == 1 || time.Now().After(exp) || digest != r.Str("sha256") {
			return ErrInvalid
		}
		_, _, err = tx.Exec("UPDATE transfer_preview SET consumed=1 WHERE id=?", previewID)
		return err
	}); err != nil {
		return nil, err
	}
	files := make([]string, len(p.Items))
	for i, it := range p.Items {
		files[i] = it.Source
	}
	report("checking the reviewed files", 0, len(p.Items))
	cur, err := m.compute(p.Source, p.Dest, files)
	if err != nil || cur.Digest != p.Digest {
		return nil, ErrChanged
	}
	dst, _ := m.Reg.Get(p.Dest)
	src, _ := m.Reg.Get(p.Source)
	rc := &Receipt{ID: store.NewID("tr"), PreviewID: previewID, State: "complete", At: store.Now()}
	now := store.Now()
	if _, _, err := m.S.DB.Exec("INSERT INTO transfer(id,preview_id,state,created_at,updated_at) VALUES(?,?,'copying',?,?)", rc.ID, previewID, now, now); err != nil {
		return nil, err
	}
	for i, it := range p.Items {
		report("copying and publishing files", len(rc.Copied), len(p.Items))
		ok, err := m.copyItem(rc.ID, i, src.Location, dst.Location, it)
		if err != nil {
			return nil, err
		}
		if !ok {
			rc.State = "partial"
			continue
		}
		rc.Copied = append(rc.Copied, it.Dest)
	}
	report("recording the receipt", len(rc.Copied), len(p.Items))
	rj, _ := json.Marshal(rc)
	if _, _, err := m.S.DB.Exec("UPDATE transfer SET state=?, receipt_json=?, updated_at=? WHERE id=?", rc.State, string(rj), store.Now(), rc.ID); err != nil {
		return nil, fmt.Errorf("record transfer receipt: %w", err)
	}
	m.S.Audit("owner", "transfer.copy", rc.ID, map[string]any{"preview": previewID, "files": len(rc.Copied), "private": p.Private})
	return rc, nil
}

func (m *Manager) itemState(id string, seq int, st, e string) error {
	_, changed, err := m.S.DB.Exec("UPDATE transfer_item SET state=?, error=? WHERE transfer_id=? AND seq=?", st, nullable(e), id, seq)
	if err != nil {
		return fmt.Errorf("record transfer item %s: %w", st, err)
	}
	if changed != 1 {
		return errors.New("transfer item journal entry is missing")
	}
	return nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (m *Manager) copyItem(transfer string, seq int, source, destination string, item Item) (ok bool, err error) {
	staged, err := m.S.CreateLocalTemporary(m.Staging, ".transfer-", "transfer_copy", transfer)
	if err != nil {
		return false, err
	}
	defer func() {
		_ = staged.File.Close()
		err = errors.Join(err, staged.Remove())
	}()
	if _, _, err := m.S.DB.Exec("INSERT INTO transfer_item(transfer_id,seq,dest,sha256,staging,state) VALUES(?,?,?,?,?,'pending')", transfer, seq, item.Dest, item.SHA256, staged.Path); err != nil {
		return false, fmt.Errorf("record transfer intent: %w", err)
	}
	sp, err := SafeJoin(source, item.Source)
	if err == nil {
		err = copyHash(sp, staged.File, item.SHA256)
	}
	if err != nil {
		if errors.Is(err, syscall.ENOSPC) {
			return false, err
		}
		return false, m.itemState(transfer, seq, "failed", "file could not be copied and verified")
	}
	if err := m.itemState(transfer, seq, "staged", ""); err != nil {
		return false, err
	}
	dp, err := SafeJoin(destination, item.Dest)
	if err == nil {
		err = m.publish(staged.Path, dp, item.SHA256, transfer)
	}
	if err != nil {
		if errors.Is(err, store.ErrPublicationUnverified) || errors.Is(err, syscall.ENOSPC) {
			return false, err
		}
		return false, m.itemState(transfer, seq, "failed", err.Error())
	}
	return true, m.itemState(transfer, seq, "complete", "")
}

// copyHash writes only to the already recorded, exclusive temporary file.
func copyHash(src string, out *os.File, expected string) error {
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("transfer source is no longer a regular file")
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, h), in); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != expected {
		return ErrChanged
	}
	if err := out.Chmod(0o644); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	return out.Close()
}

// publish places a staged file at dst without overwriting. Only a verified
// cross-device failure permits a second copy into a tracked sibling file.
func (m *Manager) publish(staged, dst, expected, transfer string) (err error) {
	if err := store.PublishTemporary(staged, dst); !errors.Is(err, syscall.EXDEV) || errors.Is(err, store.ErrPublicationUnverified) {
		return err
	}
	local, err := m.S.CreateLocalTemporary(filepath.Dir(dst), ".atl-publish-", "transfer_publish", transfer)
	if err != nil {
		return errors.Join(store.ErrPublicationUnverified, err)
	}
	defer func() {
		_ = local.File.Close()
		if cleanup := local.Remove(); cleanup != nil {
			err = errors.Join(err, store.ErrPublicationUnverified, cleanup)
		}
	}()
	if err := copyHash(staged, local.File, expected); err != nil {
		return err
	}
	return store.PublishTemporary(local.Path, dst)
}

// ReconcileInterrupted runs before transfer admission under the supervisor's
// lifetime lock. Only checked receipts count as copied. A possible completed
// but unrecorded publication is preserved for owner inspection.
func (m *Manager) ReconcileInterrupted() (int, error) {
	attempts, err := m.S.DB.Query(`SELECT id,preview_id FROM transfer WHERE state='copying' ORDER BY created_at,id`)
	if err != nil {
		return 0, err
	}
	for i, attempt := range attempts {
		if err := m.S.DB.Tx(func(tx *sqlite.Tx) error {
			rc := Receipt{ID: attempt.Str("id"), PreviewID: attempt.Str("preview_id"), State: "interrupted", At: store.Now()}
			items, err := tx.Query(`SELECT dest,state FROM transfer_item WHERE transfer_id=? ORDER BY seq`, rc.ID)
			if err != nil {
				return err
			}
			for _, item := range items {
				switch item.Str("state") {
				case "complete":
					rc.Copied = append(rc.Copied, item.Str("dest"))
				case "pending", "staged", "unresolved":
					rc.Unverified = append(rc.Unverified, item.Str("dest"))
				}
			}
			if _, _, err := tx.Exec(`UPDATE transfer_item SET state='unresolved',error='publication requires inspection'
WHERE transfer_id=? AND state IN ('pending','staged')`, rc.ID); err != nil {
				return err
			}
			body, err := json.Marshal(rc)
			if err != nil {
				return err
			}
			_, _, err = tx.Exec(`UPDATE transfer SET state=?,receipt_json=?,updated_at=? WHERE id=? AND state='copying'`, rc.State, string(body), rc.At, rc.ID)
			return err
		}); err != nil {
			return i, err
		}
	}
	return len(attempts), nil
}

// Get returns a receipt.
func (m *Manager) Get(id string) (*Receipt, error) {
	r, err := m.S.DB.QueryRow("SELECT receipt_json FROM transfer WHERE id=?", id)
	if err != nil {
		return nil, err
	}
	var rc Receipt
	return &rc, json.Unmarshal([]byte(r.Str("receipt_json")), &rc)
}
