package folders

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// TransferRequest is a handoff of selected files to a destination folder.
type TransferRequest struct {
	SourceFolder string   `json:"source_folder"`
	Files        []string `json:"files"` // relative to the source folder; directories allowed
	DestFolder   string   `json:"dest_folder"`
	DestName     string   `json:"dest_name,omitempty"` // only for a single file
	SourceApp    string   `json:"source_app,omitempty"`
	DestApp      string   `json:"dest_app,omitempty"`
	Move         bool     `json:"move"` // default copy, preserving the original; never allowed for bound commits
}

// PreviewItem is one file in a transfer.
type PreviewItem struct {
	Source string `json:"source"` // relative path
	Dest   string `json:"dest"`   // relative path in the destination
	Bytes  int64  `json:"bytes"`
	Dir    bool   `json:"dir,omitempty"`
	Rename bool   `json:"renamed_on_collision"`
	SHA256 string `json:"sha256,omitempty"` // bound previews only: digest taken at preview
}

// Recipient is an app that can read a destination folder.
type Recipient struct {
	AppID string `json:"app_id"`
	Name  string `json:"name"`
	// Basis: owner (app-owned folder), grant (remembered permission),
	// observed_mount (live inspection), host_account (native software).
	Basis string `json:"basis"`
	// Route is the app's confirmed or last-approved model route; empty
	// when no plan records it (legacy).
	Route string `json:"route,omitempty"`
	// Exposure: configured (declared cloud route), possible (internet
	// access without a declared cloud route) or unknown.
	Exposure string `json:"exposure"`
}

// RecipientScope lists who can read a folder, and how complete that is.
type RecipientScope struct {
	OwnerApp string      `json:"owner_app,omitempty"`
	Apps     []Recipient `json:"apps"`
	Complete bool        `json:"complete"`
	Gaps     []string    `json:"gaps,omitempty"`
}

// Exposure summarises whether contents can reach a cloud model. Configured
// means a recipient has a declared cloud route; it does not assert that an
// upload happens.
func (r RecipientScope) Exposure(destZone string) string {
	any := func(e string) bool {
		for _, a := range r.Apps {
			if a.Exposure == e {
				return true
			}
		}
		return false
	}
	switch {
	case any("configured"):
		return "configured"
	case !r.Complete || any("unknown"):
		return "unknown"
	case any("possible") || destZone == "cloud":
		return "possible"
	}
	return "none"
}

// Preview is shown before confirmation.
type Preview struct {
	Items              []PreviewItem  `json:"items"`
	TotalBytes         int64          `json:"total_bytes"`
	TotalFiles         int            `json:"total_files"`
	DestFreeBytes      int64          `json:"dest_free_bytes"`
	SourceFolder       string         `json:"source_folder"`
	SourceZone         string         `json:"source_zone"`
	DestFolder         string         `json:"dest_folder"`
	DestZone           string         `json:"dest_zone"`
	Classification     string         `json:"classification"` // cloud_to_cloud, private_to_private, private_to_cloud, cloud_to_private
	NeedsHumanApproval bool           `json:"needs_human_approval"`
	Recipients         RecipientScope `json:"recipients"`
	Exposure           string         `json:"exposure"` // configured, possible, unknown, none
	PreviewRef         string         `json:"preview_ref,omitempty"`
	ExpiresAt          string         `json:"preview_expires_at,omitempty"`
	Problems           []string       `json:"problems"`
}

// Receipt records what was actually transferred.
type Receipt struct {
	ID         string          `json:"id"`
	PreviewRef string          `json:"preview_ref,omitempty"`
	Files      []ReceiptFile   `json:"files"`
	Failed     []ReceiptFailed `json:"failed"`
	// State: pending, complete, partial, failed, unresolved (owner review needed).
	State string `json:"state"`
}

// ReceiptFile is one completed copy.
type ReceiptFile struct {
	Source string `json:"source"`
	Dest   string `json:"dest"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// ReceiptFailed is one file that was not published, or whose publication
// could not be established.
type ReceiptFailed struct {
	Source string `json:"source"`
	Error  string `json:"error"`
	// State: failed, needs_review (changed since review), unresolved.
	State string `json:"state,omitempty"`
}

// Errors the API maps to distinct responses.
var (
	ErrPreviewRequired = errors.New("private → cloud handoff requires a server-issued preview and explicit human approval of this exact selection; preview it first")
	ErrReviewChanged   = errors.New("the transfer changed since it was reviewed; preview it again")
	ErrBoundMove       = errors.New("move is not available for a reviewed private → cloud handoff; it always copies")
	ErrInProgress      = errors.New("this reviewed transfer is already being copied")
)

// PreviewTTL bounds how long a bound preview can be committed.
const PreviewTTL = 30 * time.Minute

// PreviewTransfer enumerates a stable manifest, the destination's known
// recipients and safety problems. A private → cloud preview is persisted
// and returned with a reference that a commit must present.
func (m *Manager) PreviewTransfer(req TransferRequest) (Preview, error) {
	p, err := m.preview(req, false)
	if err != nil || p.Classification != "private_to_cloud" || len(p.Problems) > 0 {
		return p, err
	}
	p, err = m.preview(req, true)
	if err != nil || len(p.Problems) > 0 {
		return p, err
	}
	b := bindingOf(req, p)
	raw, _ := json.Marshal(b)
	sum := sha256.Sum256(raw)
	p.PreviewRef = store.NewID("xprev")
	p.ExpiresAt = time.Now().UTC().Add(PreviewTTL).Format(time.RFC3339Nano)
	_, _, err = m.S.DB.Exec("INSERT INTO transfer_preview(id,binding_json,binding_digest,created_at,expires_at) VALUES(?,?,?,?,?)",
		p.PreviewRef, string(raw), hex.EncodeToString(sum[:]), store.Now(), p.ExpiresAt)
	return p, err
}

func (m *Manager) preview(req TransferRequest, hash bool) (Preview, error) {
	src, err := m.Get(req.SourceFolder)
	if err != nil {
		return Preview{}, err
	}
	dst, err := m.Get(req.DestFolder)
	if err != nil {
		return Preview{}, err
	}
	if src.ID == dst.ID {
		return Preview{}, errors.New("choose a different destination folder")
	}
	p := Preview{Classification: src.Zone + "_to_" + dst.Zone, SourceFolder: src.ID, SourceZone: src.Zone, DestFolder: dst.ID, DestZone: dst.Zone}
	p.NeedsHumanApproval = src.Zone == "private" && dst.Zone != "private"
	p.Recipients = m.recipients(dst)
	p.Exposure = p.Recipients.Exposure(dst.Zone)
	if len(req.Files) == 0 {
		return p, errors.New("no files selected")
	}
	taken := map[string]bool{}
	for _, rel := range req.Files {
		abs, err := safeJoin(src.Path, rel)
		if err != nil {
			p.Problems = append(p.Problems, err.Error())
			continue
		}
		err = walkNoFollow(abs, func(path string, info fs.FileInfo) error {
			r, _ := filepath.Rel(src.Path, path)
			destRel := r
			if req.DestName != "" && len(req.Files) == 1 && !info.IsDir() && path == abs {
				destRel = filepath.Base(req.DestName)
			}
			final, renamed := freeName(dst.Path, destRel, taken)
			taken[final] = true
			it := PreviewItem{Source: r, Dest: final, Bytes: info.Size(), Dir: info.IsDir(), Rename: renamed}
			if info.IsDir() {
				it.Bytes = 0
			} else {
				p.TotalFiles++
				p.TotalBytes += info.Size()
				if hash {
					sum, err := hashFile(path)
					if err != nil {
						return err
					}
					it.SHA256 = sum
				}
			}
			p.Items = append(p.Items, it)
			return nil
		})
		if err != nil {
			p.Problems = append(p.Problems, err.Error())
		}
	}
	p.DestFreeBytes = freeBytes(dst.Path)
	if p.DestFreeBytes > 0 && p.TotalBytes > p.DestFreeBytes-(64<<20) {
		p.Problems = append(p.Problems, fmt.Sprintf("not enough space: need %d bytes plus headroom, %d free", p.TotalBytes, p.DestFreeBytes))
	}
	return p, nil
}

func (m *Manager) recipients(dst Folder) RecipientScope {
	if m.Recipients != nil {
		return m.Recipients(dst)
	}
	rs := RecipientScope{OwnerApp: dst.AppID, Complete: false, Gaps: []string{"recipient inspection is not available"}}
	if dst.AppID != "" {
		rs.Apps = append(rs.Apps, Recipient{AppID: dst.AppID, Name: dst.AppID, Basis: "owner", Exposure: "unknown"})
	}
	return rs
}

// binding is what a private → cloud approval binds.
type binding struct {
	Action     string          `json:"action"`
	Request    TransferRequest `json:"request"`
	SourceZone string          `json:"source_zone"`
	DestZone   string          `json:"dest_zone"`
	Items      []PreviewItem   `json:"items"`
	Recipients []string        `json:"recipients"`
	Complete   bool            `json:"recipient_scope_complete"`
	Exposure   string          `json:"exposure"`
}

func bindingOf(req TransferRequest, p Preview) binding {
	b := binding{Action: "copy", Request: req, SourceZone: p.SourceZone, DestZone: p.DestZone, Items: p.Items,
		Complete: p.Recipients.Complete, Exposure: p.Exposure}
	b.Request.Move = false
	for _, a := range p.Recipients.Apps {
		b.Recipients = append(b.Recipients, a.AppID+":"+a.Basis+":"+a.Exposure)
	}
	sort.Strings(b.Recipients)
	return b
}

// sameExceptContent compares two bindings, ignoring per-file digests
// (content is checked file by file while staging the actual bytes).
func sameExceptContent(a, b binding) []string {
	var diff []string
	strip := func(xs []PreviewItem) string {
		var parts []string
		for _, x := range xs {
			parts = append(parts, fmt.Sprintf("%s>%s:%d:%v:%v", x.Source, x.Dest, x.Bytes, x.Dir, x.Rename))
		}
		return strings.Join(parts, "|")
	}
	if strip(a.Items) != strip(b.Items) {
		diff = append(diff, "the files, sizes or destination names changed (including collision renames)")
	}
	if strings.Join(a.Recipients, ",") != strings.Join(b.Recipients, ",") || a.Complete != b.Complete {
		diff = append(diff, "the apps that can read the destination changed")
	}
	if a.Exposure != b.Exposure {
		diff = append(diff, "cloud-model exposure changed from "+a.Exposure+" to "+b.Exposure)
	}
	if a.SourceZone != b.SourceZone || a.DestZone != b.DestZone {
		diff = append(diff, "a folder zone changed")
	}
	return diff
}

var refLocks sync.Map // preview ref → *sync.Mutex

// ExecuteTransfer copies files after confirmation. The supervisor writes
// the destination even when the receiving app can only read it. A
// private → cloud copy needs a bound preview (see CommitBound); without one
// this returns ErrPreviewRequired. Other zone pairs keep the unbound
// behaviour, including Move.
func (m *Manager) ExecuteTransfer(req TransferRequest, humanApproved bool) (Receipt, error) {
	p, err := m.preview(req, false)
	if err != nil {
		return Receipt{}, err
	}
	if p.NeedsHumanApproval {
		return Receipt{}, ErrPreviewRequired
	}
	if len(p.Problems) > 0 {
		return Receipt{}, fmt.Errorf("transfer blocked: %s", strings.Join(p.Problems, "; "))
	}
	src, _ := m.Get(req.SourceFolder)
	dst, _ := m.Get(req.DestFolder)
	rc := Receipt{ID: store.NewID("xfer")}
	for _, it := range p.Items {
		sp := filepath.Join(src.Path, it.Source)
		info, err := os.Lstat(sp)
		if err != nil {
			rc.Failed = append(rc.Failed, ReceiptFailed{Source: it.Source, Error: err.Error(), State: "failed"})
			continue
		}
		dp := filepath.Join(dst.Path, it.Dest)
		if info.IsDir() {
			if err := os.MkdirAll(dp, 0o755); err != nil {
				rc.Failed = append(rc.Failed, ReceiptFailed{Source: it.Source, Error: err.Error(), State: "failed"})
			}
			continue
		}
		tmp, sum, n, err := stageCopy(sp, dp, info.Size())
		if err == nil {
			err = publish(tmp, dp)
		}
		if err != nil {
			rc.Failed = append(rc.Failed, ReceiptFailed{Source: it.Source, Error: err.Error(), State: "failed"})
			continue
		}
		if req.Move {
			_ = os.Remove(sp)
		}
		rc.Files = append(rc.Files, ReceiptFile{Source: it.Source, Dest: it.Dest, Bytes: n, SHA256: sum})
	}
	rc.State = outcome(len(rc.Files), rc.Failed)
	files, _ := json.Marshal(rc)
	now := store.Now()
	_, _, err = m.S.DB.Exec(`INSERT INTO transfer(id,source_folder,dest_folder,source_app,dest_app,classification,files_json,state,approved_by_human,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`, rc.ID, req.SourceFolder, req.DestFolder, req.SourceApp, req.DestApp, p.Classification,
		string(files), rc.State, humanApproved, now, now)
	return rc, err
}

// CommitBound copies exactly what a private → cloud preview showed, after
// explicit human approval. It revalidates the manifest, recipients and
// exposure, checks each file's bytes against the preview digest before
// publishing it, persists intent before copying and each outcome after,
// and returns the existing receipt when the same preview is committed again.
func (m *Manager) CommitBound(ref string, move, humanApproved bool) (Receipt, error) {
	if move {
		return Receipt{}, ErrBoundMove
	}
	if !humanApproved {
		return Receipt{}, errors.New("explicit human approval of these private files is required before copying")
	}
	lk, _ := refLocks.LoadOrStore(ref, &sync.Mutex{})
	mu := lk.(*sync.Mutex)
	if !mu.TryLock() {
		return Receipt{}, ErrInProgress
	}
	defer mu.Unlock()

	if rc, ok, err := m.receiptByRef(ref); ok || err != nil {
		if err == nil && rc.State == "pending" {
			// A previous commit stopped part-way (crash): settle it first.
			if err := m.reconcileTransfer(rc.ID); err != nil {
				return rc, err
			}
			rc, _, err = m.receiptByRef(ref)
		}
		return rc, err
	}
	pr, err := m.S.DB.QueryRow("SELECT binding_json, expires_at FROM transfer_preview WHERE id=?", ref)
	if errors.Is(err, sqlite.ErrNoRows) {
		return Receipt{}, errors.New("unknown preview reference; preview the transfer again")
	}
	if err != nil {
		return Receipt{}, err
	}
	if exp, err := time.Parse(time.RFC3339Nano, pr.Str("expires_at")); err == nil && time.Now().After(exp) {
		return Receipt{}, fmt.Errorf("%w (the preview expired)", ErrReviewChanged)
	}
	var b binding
	if err := json.Unmarshal([]byte(pr.Str("binding_json")), &b); err != nil {
		return Receipt{}, err
	}
	now, err := m.preview(b.Request, false)
	if err != nil {
		return Receipt{}, fmt.Errorf("%w: %v", ErrReviewChanged, err)
	}
	if len(now.Problems) > 0 {
		return Receipt{}, fmt.Errorf("%w: %s", ErrReviewChanged, strings.Join(now.Problems, "; "))
	}
	if d := sameExceptContent(b, bindingOf(b.Request, now)); len(d) > 0 {
		return Receipt{}, fmt.Errorf("%w: %s", ErrReviewChanged, strings.Join(d, "; "))
	}
	src, _ := m.Get(b.Request.SourceFolder)
	dst, _ := m.Get(b.Request.DestFolder)
	rc := Receipt{ID: store.NewID("xfer"), PreviewRef: ref, State: "pending"}
	err = m.S.DB.Tx(func(tx *sqlite.Tx) error {
		ts := store.Now()
		if _, _, err := tx.Exec(`INSERT INTO transfer(id,source_folder,dest_folder,source_app,dest_app,classification,files_json,state,approved_by_human,created_at,updated_at,preview_ref)
			VALUES(?,?,?,?,?,?,?,'pending',1,?,?,?)`, rc.ID, src.ID, dst.ID, b.Request.SourceApp, b.Request.DestApp, now.Classification, "{}", ts, ts, ref); err != nil {
			return err
		}
		for i, it := range b.Items {
			if _, _, err := tx.Exec(`INSERT INTO transfer_item(transfer_id,seq,source,dest,dir,bytes,preview_sha256,state,updated_at) VALUES(?,?,?,?,?,?,?,'pending',?)`,
				rc.ID, i, it.Source, it.Dest, it.Dir, it.Bytes, nullable(it.SHA256), ts); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return Receipt{}, ErrInProgress
		}
		return Receipt{}, err
	}
	for i, it := range b.Items {
		m.commitItem(rc.ID, i, it, src, dst)
	}
	return m.finalize(rc.ID)
}

func (m *Manager) setItem(id string, seq int, state, staging, sum, msg string) {
	_, _, _ = m.S.DB.Exec("UPDATE transfer_item SET state=?, staging=?, sha256=?, error=?, updated_at=? WHERE transfer_id=? AND seq=?",
		state, nullable(staging), nullable(sum), nullable(msg), store.Now(), id, seq)
}

func (m *Manager) commitItem(id string, seq int, it PreviewItem, src, dst Folder) {
	sp := filepath.Join(src.Path, it.Source)
	dp := filepath.Join(dst.Path, it.Dest)
	info, err := os.Lstat(sp)
	if err != nil {
		m.setItem(id, seq, "failed", "", "", err.Error())
		return
	}
	if it.Dir {
		if !info.IsDir() {
			m.setItem(id, seq, "needs_review", "", "", "this entry is no longer a folder; review again")
			return
		}
		if err := os.MkdirAll(dp, 0o755); err != nil {
			m.setItem(id, seq, "failed", "", "", err.Error())
			return
		}
		m.setItem(id, seq, "complete", "", "", "")
		return
	}
	tmp, sum, _, err := stageCopy(sp, dp, it.Bytes)
	if err != nil {
		state := "failed"
		if strings.Contains(err.Error(), "byte count") {
			state = "needs_review"
		}
		m.setItem(id, seq, state, "", "", err.Error())
		return
	}
	if sum != strings.TrimPrefix(it.SHA256, "sha256:") {
		_ = os.Remove(tmp)
		m.setItem(id, seq, "needs_review", "", "", "the file's content changed since it was reviewed; not copied. Review it again.")
		return
	}
	// Record the staged file before publishing so a crash between the two
	// can be reconciled from the evidence.
	m.setItem(id, seq, "staged", tmp, sum, "")
	if crashHook != nil && crashHook("before_publish", seq) {
		panic(errSimulatedCrash)
	}
	if err := publish(tmp, dp); err != nil {
		_ = os.Remove(tmp)
		state := "failed"
		if errors.Is(err, os.ErrExist) {
			state = "needs_review"
		}
		m.setItem(id, seq, state, "", "", err.Error())
		return
	}
	if crashHook != nil && crashHook("after_publish", seq) {
		panic(errSimulatedCrash)
	}
	m.setItem(id, seq, "complete", "", sum, "")
}

// crashHook lets tests stop a commit at a per-file publication boundary,
// as a supervisor crash would.
var crashHook func(stage string, seq int) bool

var errSimulatedCrash = errors.New("simulated crash")

func (m *Manager) finalize(id string) (Receipt, error) {
	rc, err := m.receiptFromItems(id)
	if err != nil {
		return rc, err
	}
	b, _ := json.Marshal(rc)
	_, _, err = m.S.DB.Exec("UPDATE transfer SET state=?, files_json=?, updated_at=? WHERE id=?", rc.State, string(b), store.Now(), id)
	return rc, err
}

func (m *Manager) receiptFromItems(id string) (Receipt, error) {
	t, err := m.S.DB.QueryRow("SELECT preview_ref, state FROM transfer WHERE id=?", id)
	if err != nil {
		return Receipt{}, err
	}
	rc := Receipt{ID: id, PreviewRef: t.Str("preview_ref")}
	items, err := m.S.DB.Query("SELECT * FROM transfer_item WHERE transfer_id=? ORDER BY seq", id)
	if err != nil {
		return rc, err
	}
	pending, unresolved, files := false, false, 0
	for _, r := range items {
		switch r.Str("state") {
		case "complete":
			if r.Int("dir") == 0 {
				files++
				rc.Files = append(rc.Files, ReceiptFile{Source: r.Str("source"), Dest: r.Str("dest"), Bytes: r.Int("bytes"), SHA256: r.Str("sha256")})
			}
		case "pending", "staged":
			pending = true
		case "unresolved":
			unresolved = true
			rc.Failed = append(rc.Failed, ReceiptFailed{Source: r.Str("source"), Error: r.Str("error"), State: "unresolved"})
		default:
			rc.Failed = append(rc.Failed, ReceiptFailed{Source: r.Str("source"), Error: r.Str("error"), State: r.Str("state")})
		}
	}
	switch {
	case pending:
		rc.State = "pending"
	case unresolved:
		rc.State = "unresolved"
	default:
		rc.State = outcome(files, rc.Failed)
		if len(items) > 0 && files == 0 && len(rc.Failed) == 0 {
			rc.State = "complete" // folders only
		}
	}
	return rc, nil
}

func (m *Manager) receiptByRef(ref string) (Receipt, bool, error) {
	r, err := m.S.DB.QueryRow("SELECT id FROM transfer WHERE preview_ref=?", ref)
	if errors.Is(err, sqlite.ErrNoRows) {
		return Receipt{}, false, nil
	}
	if err != nil {
		return Receipt{}, false, err
	}
	rc, err := m.receiptFromItems(r.Str("id"))
	return rc, true, err
}

// GetReceipt returns a stored receipt (bound or unbound).
func (m *Manager) GetReceipt(id string) (map[string]any, error) {
	r, err := m.S.DB.QueryRow("SELECT * FROM transfer WHERE id=?", id)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"id": id, "source_folder": r.Str("source_folder"), "dest_folder": r.Str("dest_folder"),
		"classification": r.Str("classification"), "state": r.Str("state"), "approved_by_human": r.Int("approved_by_human") == 1,
		"created_at": r.Str("created_at"), "updated_at": r.Str("updated_at"), "bound": r.Str("preview_ref") != ""}
	if r.Str("preview_ref") != "" {
		rc, err := m.receiptFromItems(id)
		if err != nil {
			return nil, err
		}
		out["receipt"] = rc
		out["state"] = rc.State
		return out, nil
	}
	var rc Receipt
	_ = json.Unmarshal([]byte(r.Str("files_json")), &rc)
	if rc.ID == "" {
		rc.ID, rc.State = id, r.Str("state")
	}
	out["receipt"] = rc
	return out, nil
}

// ReconcileTransfers settles bound transfers interrupted by a crash. A file
// is recorded complete only when its published bytes match the reviewed
// digest; an unpublished staged copy is discarded; anything that cannot be
// established safely is left unresolved for the owner. Completed files are
// never overwritten or copied again.
func (m *Manager) ReconcileTransfers() ([]string, error) {
	rows, err := m.S.DB.Query("SELECT id, preview_ref FROM transfer WHERE state='pending' AND preview_ref IS NOT NULL")
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, r := range rows {
		lk, _ := refLocks.LoadOrStore(r.Str("preview_ref"), &sync.Mutex{})
		mu := lk.(*sync.Mutex)
		if !mu.TryLock() {
			continue // a commit is running in this process
		}
		err := m.reconcileTransfer(r.Str("id"))
		mu.Unlock()
		if err != nil {
			return ids, err
		}
		ids = append(ids, r.Str("id"))
	}
	return ids, nil
}

func (m *Manager) reconcileTransfer(id string) error {
	t, err := m.S.DB.QueryRow("SELECT dest_folder FROM transfer WHERE id=?", id)
	if err != nil {
		return err
	}
	dst, err := m.Get(t.Str("dest_folder"))
	if err != nil {
		return err
	}
	items, err := m.S.DB.Query("SELECT * FROM transfer_item WHERE transfer_id=? AND state IN ('pending','staged')", id)
	if err != nil {
		return err
	}
	for _, it := range items {
		seq := int(it.Int("seq"))
		dp := filepath.Join(dst.Path, it.Str("dest"))
		want := strings.TrimPrefix(it.Str("preview_sha256"), "sha256:")
		if it.Str("state") == "pending" {
			// Intent only: nothing was published under this entry.
			m.setItem(id, seq, "failed", "", "", "interrupted before copying; not published. Review and copy again if still needed.")
			continue
		}
		staging := it.Str("staging")
		got, herr := hashFile(dp)
		_, serr := os.Lstat(staging)
		switch {
		case herr == nil && got == want && os.IsNotExist(serr):
			// Published (the staged file became the destination).
			m.setItem(id, seq, "complete", "", got, "")
		case herr != nil && os.IsNotExist(herr) && serr == nil:
			_ = os.Remove(staging)
			m.setItem(id, seq, "failed", "", "", "interrupted before publication; the staged copy was discarded. Review and copy again if still needed.")
		case herr == nil && got == want && serr == nil:
			// Linked but the staging name was not removed yet.
			_ = os.Remove(staging)
			m.setItem(id, seq, "complete", "", got, "")
		default:
			msg := "publication could not be established after an interruption; check " + it.Str("dest") + " before relying on it"
			m.setItem(id, seq, "unresolved", staging, "", msg)
		}
	}
	_, err = m.finalize(id)
	return err
}

func outcome(files int, failed []ReceiptFailed) string {
	switch {
	case len(failed) == 0:
		return "complete"
	case files > 0:
		return "partial"
	}
	return "failed"
}

// stageCopy copies src next to dst into a hidden staging file, verifies
// byte count and checksum, and returns the staging path. The caller
// publishes it with publish.
func stageCopy(src, dst string, want int64) (string, string, int64, error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", "", 0, err
	}
	in, err := os.Open(src)
	if err != nil {
		return "", "", 0, err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".ailab-partial-*")
	if err != nil {
		return "", "", 0, err
	}
	ok := false
	defer func() {
		if !ok {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	hs, hd := sha256.New(), sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, hs), in)
	if err != nil {
		return "", "", 0, err
	}
	if n != want {
		return "", "", 0, fmt.Errorf("byte count mismatch: copied %d, expected %d (file changed during copy?)", n, want)
	}
	if err := tmp.Sync(); err != nil {
		return "", "", 0, err
	}
	if _, err := tmp.Seek(0, 0); err != nil {
		return "", "", 0, err
	}
	if _, err := io.Copy(hd, tmp); err != nil {
		return "", "", 0, err
	}
	if !equal(hs.Sum(nil), hd.Sum(nil)) {
		return "", "", 0, errors.New("checksum mismatch after copy")
	}
	if err := tmp.Close(); err != nil {
		return "", "", 0, err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return "", "", 0, err
	}
	ok = true
	return tmp.Name(), hex.EncodeToString(hs.Sum(nil)), n, nil
}

// publish moves a staged file to its destination without ever overwriting
// an existing file: a hard link fails if the name exists.
func publish(tmp, dst string) error {
	if err := os.Link(tmp, dst); err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("destination appeared during copy; not overwriting: %w", os.ErrExist)
		}
		// Filesystems without hard links: check, then rename.
		if _, lerr := os.Lstat(dst); lerr == nil {
			return fmt.Errorf("destination appeared during copy; not overwriting: %w", os.ErrExist)
		}
		if rerr := os.Rename(tmp, dst); rerr != nil {
			return rerr
		}
		return nil
	}
	_ = os.Remove(tmp)
	return nil
}

func hashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// safeJoin rejects absolute paths, traversal and symlinked components.
func safeJoin(root, rel string) (string, error) {
	if rel == "" || filepath.IsAbs(rel) || strings.Contains(rel, "\x00") {
		return "", fmt.Errorf("invalid path %q", rel)
	}
	clean := filepath.Clean(rel)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("path %q escapes the folder", rel)
	}
	cur := root
	for _, part := range strings.Split(clean, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			return "", err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%q is a symbolic link; links are not followed", rel)
		}
	}
	return cur, nil
}

// walkNoFollow walks files without following symlinks; symlinks and
// special files are reported as errors and skipped.
func walkNoFollow(root string, fn func(string, fs.FileInfo) error) error {
	var skipped []string
	err := filepath.Walk(root, func(path string, info fs.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if strings.HasPrefix(info.Name(), ".ailab-partial") {
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			skipped = append(skipped, path+" (symbolic link)")
			return nil
		}
		if !info.Mode().IsRegular() && !info.IsDir() {
			skipped = append(skipped, path+" (special file)")
			return nil
		}
		return fn(path, info)
	})
	if err == nil && len(skipped) > 0 {
		return fmt.Errorf("skipped: %s", strings.Join(skipped, ", "))
	}
	return err
}

func freeName(dir, rel string, taken map[string]bool) (string, bool) {
	try := rel
	ext := filepath.Ext(rel)
	base := strings.TrimSuffix(rel, ext)
	for i := 1; ; i++ {
		if _, err := os.Lstat(filepath.Join(dir, try)); os.IsNotExist(err) && !taken[try] {
			return try, i > 1
		}
		try = fmt.Sprintf("%s (%d)%s", base, i+1, ext)
	}
}

func freeBytes(path string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0
	}
	return int64(st.Bavail) * int64(st.Bsize)
}

func equal(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
