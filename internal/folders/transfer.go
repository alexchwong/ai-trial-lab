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
	"strings"
	"syscall"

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
	DestCloud    bool     `json:"dest_reaches_cloud_model"`
	Move         bool     `json:"move"` // default copy, preserving the original
}

// PreviewItem is one file in a transfer.
type PreviewItem struct {
	Source string `json:"source"` // relative path
	Dest   string `json:"dest"`   // relative path in the destination
	Bytes  int64  `json:"bytes"`
	Rename bool   `json:"renamed_on_collision"`
}

// Preview is shown before confirmation.
type Preview struct {
	Items          []PreviewItem `json:"items"`
	TotalBytes     int64         `json:"total_bytes"`
	DestFreeBytes  int64         `json:"dest_free_bytes"`
	Classification string        `json:"classification"` // cloud_to_cloud, private_to_private, private_to_cloud, cloud_to_private
	NeedsHumanApproval bool      `json:"needs_human_approval"`
	ReachesCloud   bool          `json:"contents_can_reach_cloud_model"`
	Problems       []string      `json:"problems"`
}

// Receipt records what was actually transferred.
type Receipt struct {
	ID     string          `json:"id"`
	Files  []ReceiptFile   `json:"files"`
	Failed []ReceiptFailed `json:"failed"`
	State  string          `json:"state"` // complete, partial, failed
}

// ReceiptFile is one completed copy.
type ReceiptFile struct {
	Source string `json:"source"`
	Dest   string `json:"dest"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// ReceiptFailed is one failed file.
type ReceiptFailed struct {
	Source string `json:"source"`
	Error  string `json:"error"`
}

// PreviewTransfer enumerates a stable manifest and checks safety rules.
func (m *Manager) PreviewTransfer(req TransferRequest) (Preview, error) {
	src, err := m.Get(req.SourceFolder)
	if err != nil {
		return Preview{}, err
	}
	dst, err := m.Get(req.DestFolder)
	if err != nil {
		return Preview{}, err
	}
	p := Preview{Classification: src.Zone + "_to_" + dst.Zone}
	p.NeedsHumanApproval = src.Zone == "private" && dst.Zone != "private"
	p.ReachesCloud = dst.Zone == "cloud" && req.DestCloud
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
			p.Items = append(p.Items, PreviewItem{Source: r, Dest: final, Bytes: info.Size(), Rename: renamed})
			p.TotalBytes += info.Size()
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

// ExecuteTransfer copies files after confirmation. The supervisor writes
// the destination even when the receiving app can only read it. Private to
// cloud requires humanApproved.
func (m *Manager) ExecuteTransfer(req TransferRequest, humanApproved bool) (Receipt, error) {
	p, err := m.PreviewTransfer(req)
	if err != nil {
		return Receipt{}, err
	}
	if len(p.Problems) > 0 {
		return Receipt{}, fmt.Errorf("transfer blocked: %s", strings.Join(p.Problems, "; "))
	}
	if p.NeedsHumanApproval && !humanApproved {
		return Receipt{}, errors.New("private → cloud handoff requires explicit human approval of this exact selection")
	}
	src, _ := m.Get(req.SourceFolder)
	dst, _ := m.Get(req.DestFolder)
	rc := Receipt{ID: store.NewID("xfer")}
	for _, it := range p.Items {
		sp := filepath.Join(src.Path, it.Source)
		info, err := os.Lstat(sp)
		if err != nil {
			rc.Failed = append(rc.Failed, ReceiptFailed{it.Source, err.Error()})
			continue
		}
		dp := filepath.Join(dst.Path, it.Dest)
		if info.IsDir() {
			if err := os.MkdirAll(dp, 0o755); err != nil {
				rc.Failed = append(rc.Failed, ReceiptFailed{it.Source, err.Error()})
			}
			continue
		}
		sum, n, err := atomicCopy(sp, dp, info.Size())
		if err != nil {
			rc.Failed = append(rc.Failed, ReceiptFailed{it.Source, err.Error()})
			continue
		}
		if req.Move {
			_ = os.Remove(sp)
		}
		rc.Files = append(rc.Files, ReceiptFile{Source: it.Source, Dest: it.Dest, Bytes: n, SHA256: sum})
	}
	switch {
	case len(rc.Failed) == 0:
		rc.State = "complete"
	case len(rc.Files) > 0:
		rc.State = "partial"
	default:
		rc.State = "failed"
	}
	files, _ := json.Marshal(rc)
	_, _, err = m.S.DB.Exec(`INSERT INTO transfer(id,source_folder,dest_folder,source_app,dest_app,classification,files_json,state,approved_by_human,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?)`, rc.ID, req.SourceFolder, req.DestFolder, req.SourceApp, req.DestApp, p.Classification,
		string(files), rc.State, humanApproved, store.Now())
	return rc, err
}

// atomicCopy stages next to the destination, verifies byte count and
// checksum, then renames. Partial files are removed on failure.
func atomicCopy(src, dst string, want int64) (string, int64, error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", 0, err
	}
	in, err := os.Open(src)
	if err != nil {
		return "", 0, err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".ailab-partial-*")
	if err != nil {
		return "", 0, err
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
		return "", 0, err
	}
	if n != want {
		return "", 0, fmt.Errorf("byte count mismatch: copied %d, expected %d (file changed during copy?)", n, want)
	}
	if err := tmp.Sync(); err != nil {
		return "", 0, err
	}
	if _, err := tmp.Seek(0, 0); err != nil {
		return "", 0, err
	}
	if _, err := io.Copy(hd, tmp); err != nil {
		return "", 0, err
	}
	if !equal(hs.Sum(nil), hd.Sum(nil)) {
		return "", 0, errors.New("checksum mismatch after copy")
	}
	if err := tmp.Close(); err != nil {
		return "", 0, err
	}
	if _, err := os.Lstat(dst); err == nil {
		return "", 0, errors.New("destination appeared during copy; not overwriting")
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return "", 0, err
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return "", 0, err
	}
	ok = true
	return hex.EncodeToString(hs.Sum(nil)), n, nil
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
