// Package models keeps the content-addressed model inventory (spec §6):
// path, checksum, size, format, architecture/quantisation, provenance and
// references. External originals are referenced read-only and never removed.
package models

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// Info is header metadata read from a GGUF file.
type Info struct {
	Version      uint32 `json:"version"`
	Tensors      uint64 `json:"tensors"`
	Architecture string `json:"architecture"`
	Name         string `json:"name,omitempty"`
	FileType     int64  `json:"file_type"`
	Quantisation string `json:"quantisation"`
	ContextLen   int64  `json:"context_length,omitempty"`
}

var fileTypes = map[int64]string{0: "F32", 1: "F16", 2: "Q4_0", 3: "Q4_1", 7: "Q8_0", 8: "Q5_0", 9: "Q5_1", 10: "Q2_K", 11: "Q3_K_S",
	12: "Q3_K_M", 13: "Q3_K_L", 14: "Q4_K_S", 15: "Q4_K_M", 16: "Q5_K_S", 17: "Q5_K_M", 18: "Q6_K", 19: "IQ2_XXS", 20: "IQ2_XS",
	21: "Q2_K_S", 22: "IQ3_XS", 23: "IQ3_XXS", 24: "IQ1_S", 25: "IQ4_NL", 26: "IQ3_S", 27: "IQ3_M", 28: "IQ2_S", 29: "IQ2_M",
	30: "IQ4_XS", 31: "IQ1_M", 32: "BF16"}

// ReadGGUF parses the GGUF header and key/value metadata.
func ReadGGUF(path string) (Info, error) {
	f, err := os.Open(path)
	if err != nil {
		return Info{}, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<16)
	var magic [4]byte
	if _, err := io.ReadFull(r, magic[:]); err != nil || string(magic[:]) != "GGUF" {
		return Info{}, errors.New("not a GGUF file")
	}
	var in Info
	if err := binary.Read(r, binary.LittleEndian, &in.Version); err != nil {
		return in, err
	}
	if in.Version < 2 || in.Version > 3 {
		return in, fmt.Errorf("unsupported GGUF version %d", in.Version)
	}
	var nkv uint64
	if err := binary.Read(r, binary.LittleEndian, &in.Tensors); err != nil {
		return in, err
	}
	if err := binary.Read(r, binary.LittleEndian, &nkv); err != nil {
		return in, err
	}
	if nkv > 1<<20 {
		return in, errors.New("implausible metadata count")
	}
	in.FileType = -1
	for i := uint64(0); i < nkv; i++ {
		key, err := readStr(r)
		if err != nil {
			return in, err
		}
		var t uint32
		if err := binary.Read(r, binary.LittleEndian, &t); err != nil {
			return in, err
		}
		v, err := readVal(r, t, 0)
		if err != nil {
			return in, fmt.Errorf("key %s: %w", key, err)
		}
		switch {
		case key == "general.architecture":
			in.Architecture, _ = v.(string)
		case key == "general.name":
			in.Name, _ = v.(string)
		case key == "general.file_type":
			in.FileType = toInt(v)
		case strings.HasSuffix(key, ".context_length"):
			in.ContextLen = toInt(v)
		}
	}
	in.Quantisation = fileTypes[in.FileType]
	if in.Quantisation == "" {
		in.Quantisation = "unknown"
	}
	return in, nil
}

func readStr(r io.Reader) (string, error) {
	var n uint64
	if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
		return "", err
	}
	if n > 1<<24 {
		return "", errors.New("string too long")
	}
	b := make([]byte, n)
	_, err := io.ReadFull(r, b)
	return string(b), err
}

func readVal(r io.Reader, t uint32, depth int) (any, error) {
	if depth > 2 {
		return nil, errors.New("nested arrays too deep")
	}
	sizes := map[uint32]int{0: 1, 1: 1, 2: 2, 3: 2, 4: 4, 5: 4, 6: 4, 7: 1, 10: 8, 11: 8, 12: 8}
	switch t {
	case 8:
		return readStr(r)
	case 9:
		var et uint32
		var n uint64
		if err := binary.Read(r, binary.LittleEndian, &et); err != nil {
			return nil, err
		}
		if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
			return nil, err
		}
		if n > 1<<26 {
			return nil, errors.New("array too long")
		}
		for i := uint64(0); i < n; i++ {
			if _, err := readVal(r, et, depth+1); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	sz, ok := sizes[t]
	if !ok {
		return nil, fmt.Errorf("unknown value type %d", t)
	}
	b := make([]byte, sz)
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, err
	}
	switch t {
	case 4:
		return int64(binary.LittleEndian.Uint32(b)), nil
	case 5:
		return int64(int32(binary.LittleEndian.Uint32(b))), nil
	case 10, 11:
		return int64(binary.LittleEndian.Uint64(b)), nil
	case 0, 1, 7:
		return int64(b[0]), nil
	case 2, 3:
		return int64(binary.LittleEndian.Uint16(b)), nil
	}
	return nil, nil
}

func toInt(v any) int64 {
	if i, ok := v.(int64); ok {
		return i
	}
	return -1
}

// Inventory manages model artifacts.
type Inventory struct {
	S          *store.Store
	ManagedDir string
}

// Entry is an inventory row.
type Entry struct {
	Digest       string   `json:"digest"`
	Path         string   `json:"path"`
	SizeBytes    int64    `json:"size_bytes"`
	Format       string   `json:"format"`
	Architecture string   `json:"architecture"`
	Quantisation string   `json:"quantisation"`
	Provenance   string   `json:"provenance"`
	External     bool     `json:"external"`
	References   []string `json:"references"`
	// Reused is set on an import result when the same model (by digest)
	// was already in the inventory, so nothing new was copied or added.
	Reused bool `json:"reused,omitempty"`
}

// ImportPreview is shown before an import that copies a file.
type ImportPreview struct {
	Source      string `json:"source"`
	Copy        bool   `json:"copy"`
	Destination string `json:"destination"`
	SizeBytes   int64  `json:"size_bytes"`
	ExtraBytes  int64  `json:"extra_bytes"`
	Note        string `json:"note"`
}

// PreviewImport describes what Import will do without reading the model.
func (inv *Inventory) PreviewImport(src string, copyIt bool) (ImportPreview, error) {
	fi, err := os.Lstat(src)
	if err != nil {
		return ImportPreview{}, err
	}
	if !fi.Mode().IsRegular() {
		return ImportPreview{}, errors.New("model must be a regular file (symbolic links are not followed)")
	}
	p := ImportPreview{Source: src, Copy: copyIt, SizeBytes: fi.Size()}
	if copyIt {
		p.Destination = filepath.Join(inv.ManagedDir, "<checksum>-"+filepath.Base(src))
		p.ExtraBytes = fi.Size()
		p.Note = "The file is on a Windows drive, which is slow to read from the lab, so it is copied into the lab's Models folder and verified. Your original is not changed. If the same model is already in the lab, it is reused and nothing is copied."
	} else {
		p.Destination = src
		p.Note = "Your original is referenced read-only; nothing is copied. If the same model is already in the lab, it is reused."
	}
	return p, nil
}

// ImportOptions control an import.
type ImportOptions struct {
	Copy       bool   // copy into the managed dir (required for Windows-drive sources in WSL)
	Provenance string // e.g. "imported from LM Studio models folder"
}

// NeedsCopy reports whether a source should be copied rather than
// referenced: inside WSL, files on a Windows drive (/mnt/<x>/) are slow to
// read through the file bridge (spec v1.1 §6).
func NeedsCopy(src string, wsl bool) bool {
	return wsl && len(src) > 6 && strings.HasPrefix(src, "/mnt/") && src[6] == '/'
}

// Import hashes and registers a GGUF. With Copy it stages a copy in the
// managed directory; otherwise the original is referenced read-only.
func (inv *Inventory) Import(ctx context.Context, src string, opt ImportOptions) (Entry, error) {
	fi, err := os.Lstat(src)
	if err != nil {
		return Entry{}, err
	}
	if !fi.Mode().IsRegular() {
		return Entry{}, errors.New("model must be a regular file (symbolic links are not followed)")
	}
	info, err := ReadGGUF(src)
	if err != nil {
		return Entry{}, err
	}
	digest, err := hashFile(ctx, src)
	if err != nil {
		return Entry{}, err
	}
	e := Entry{Digest: digest, Path: src, SizeBytes: fi.Size(), Format: "gguf", Architecture: info.Architecture,
		Quantisation: info.Quantisation, Provenance: opt.Provenance, External: !opt.Copy}
	if existing, err := inv.Get(digest); err == nil {
		existing.Reused = true
		return existing, nil // already known: single managed copy preferred
	} else if !errors.Is(err, sqlite.ErrNoRows) {
		return Entry{}, err
	}
	if opt.Copy {
		dst := filepath.Join(inv.ManagedDir, strings.TrimPrefix(digest, "sha256:")[:16]+"-"+filepath.Base(src))
		if err := inv.copyVerify(ctx, src, dst, digest); err != nil {
			return Entry{}, err
		}
		e.Path = dst
	}
	_, _, err = inv.S.DB.Exec(`INSERT INTO artifact(digest,kind,path,size_bytes,format,architecture,quantisation,provenance,external,verification,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`, e.Digest, "model", e.Path, e.SizeBytes, e.Format, e.Architecture, e.Quantisation, e.Provenance,
		e.External, "sha256 computed at import", store.Now())
	return e, err
}

// Get returns an entry by digest.
func (inv *Inventory) Get(digest string) (Entry, error) {
	r, err := inv.S.DB.QueryRow("SELECT * FROM artifact WHERE digest=? AND kind='model'", digest)
	if err != nil {
		return Entry{}, err
	}
	e := rowEntry(r)
	refs, _ := inv.S.DB.Query("SELECT app_id, role FROM artifact_reference WHERE digest=?", digest)
	for _, x := range refs {
		e.References = append(e.References, x.Str("app_id")+":"+x.Str("role"))
	}
	return e, nil
}

// List returns all models.
func (inv *Inventory) List() ([]Entry, error) {
	rows, err := inv.S.DB.Query("SELECT digest FROM artifact WHERE kind='model' ORDER BY created_at")
	if err != nil {
		return nil, err
	}
	var out []Entry
	for _, r := range rows {
		e, err := inv.Get(r.Str("digest"))
		if err == nil {
			out = append(out, e)
		}
	}
	return out, nil
}

// Reference records that an app uses a model.
func (inv *Inventory) Reference(digest, appID, role string) error {
	_, _, err := inv.S.DB.Exec("INSERT OR IGNORE INTO artifact_reference(digest,app_id,role) VALUES(?,?,?)", digest, appID, role)
	return err
}

// Unreference removes an app's references.
func (inv *Inventory) Unreference(appID string) error {
	_, _, err := inv.S.DB.Exec("DELETE FROM artifact_reference WHERE app_id=?", appID)
	return err
}

// RemoveUnreferenced deletes a managed copy with no references. External
// originals are only forgotten, never deleted.
func (inv *Inventory) RemoveUnreferenced(digest string) (deletedFile bool, err error) {
	e, err := inv.Get(digest)
	if err != nil {
		return false, err
	}
	if len(e.References) > 0 {
		return false, fmt.Errorf("model is still used by %s", strings.Join(e.References, ", "))
	}
	err = inv.S.DB.Tx(func(tx *sqlite.Tx) error {
		_, _, err := tx.Exec("DELETE FROM artifact WHERE digest=?", digest)
		return err
	})
	if err != nil {
		return false, err
	}
	if !e.External && strings.HasPrefix(e.Path, inv.ManagedDir+string(filepath.Separator)) {
		return true, os.Remove(e.Path)
	}
	return false, nil
}

func rowEntry(r sqlite.Row) Entry {
	return Entry{Digest: r.Str("digest"), Path: r.Str("path"), SizeBytes: r.Int("size_bytes"), Format: r.Str("format"),
		Architecture: r.Str("architecture"), Quantisation: r.Str("quantisation"), Provenance: r.Str("provenance"), External: r.Int("external") == 1}
}

func hashFile(ctx context.Context, p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, ctxReader{ctx, f}); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func (inv *Inventory) copyVerify(ctx context.Context, src, dst, digest string) (err error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	stage, err := inv.S.CreateLocalTemporary(filepath.Dir(dst), ".model-partial-", "model_copy", digest)
	if err != nil {
		return err
	}
	tmp := stage.File
	defer func() {
		_ = tmp.Close()
		err = errors.Join(err, stage.Remove())
	}()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), ctxReader{ctx, in}); err != nil {
		return err
	}
	if "sha256:"+hex.EncodeToString(h.Sum(nil)) != digest {
		return errors.New("model changed while copying")
	}
	if err := tmp.Chmod(0o444); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return store.PublishTemporary(stage.Path, dst)
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
