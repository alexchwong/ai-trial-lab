// Package release verifies the identity of a completed extracted ATL package.
package release

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
)

const manifestName = "MANIFEST.json"
const checksumName = "SHA256SUMS"
const maxMetadataBytes = 1 << 20

type Identity struct {
	Version        string `json:"version"`
	Kind           string `json:"kind,omitempty"`
	Commit         string `json:"source_commit"`
	Target         string `json:"target"`
	Disposition    string `json:"safety_disposition"`
	ManifestDigest string `json:"manifest_sha256,omitempty"`
	SourceDirty    *bool  `json:"source_dirty,omitempty"`
}

type manifest struct {
	Schema            string            `json:"schema"`
	Name              string            `json:"name"`
	Version           string            `json:"version"`
	Kind              string            `json:"kind"`
	Target            string            `json:"target"`
	SafetyDisposition string            `json:"safety_disposition"`
	Files             map[string]string `json:"files"`
	Source            struct {
		Commit string  `json:"commit"`
		Dirty  *bool   `json:"dirty"`
		PR     *string `json:"pr"`
		PRHead *string `json:"pr_head"`
	} `json:"source"`
	Provenance struct {
		Ref        *string `json:"ref"`
		Repository *string `json:"repository"`
		RunID      *string `json:"run_id"`
		Workflow   *string `json:"workflow"`
	} `json:"provenance"`
}

var hash = regexp.MustCompile(`^[0-9a-f]{64}$`)
var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// VerifyNativeLinux checks the package containing the caller's resolved
// executable. The result identifies package contents, not publisher trust.
func VerifyNativeLinux(executable string, expected Identity) (Identity, error) {
	real, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return Identity{}, err
	}
	if filepath.Base(real) != "ailab" {
		return Identity{}, errors.New("package supervisor path must end in ailab")
	}
	root, err := os.OpenRoot(filepath.Dir(real))
	if err != nil {
		return Identity{}, err
	}
	defer root.Close()

	body, err := readMetadata(root, manifestName)
	if err != nil {
		return Identity{}, err
	}
	var m manifest
	if err := contract.DecodeJSON(body, &m); err != nil {
		return Identity{}, err
	}
	if m.Schema != "ailab.release/1" || m.Name != "AI Trial Lab" || m.Version != expected.Version ||
		!commitSHA.MatchString(m.Source.Commit) || m.Source.Commit != expected.Commit || m.Target != expected.Target || m.SafetyDisposition != expected.Disposition ||
		m.Source.Dirty == nil || (m.Kind != "dev" && m.Kind != "candidate" && m.Kind != "final") {
		return Identity{}, errors.New("package metadata does not match this supervisor build")
	}
	machine, helper, err := linuxTarget(expected.Target)
	if err != nil {
		return Identity{}, err
	}
	required := []string{"ailab", helper, "Owner_Guide.md.txt", "Start AI Lab.desktop"}
	if expected.Disposition == "safety_rollout_candidate" {
		if m.Kind != expected.Kind || (m.Kind != "dev" && m.Kind != "candidate") {
			return Identity{}, errors.New("native lifecycle candidate kind does not match the executable")
		}
		required = append(required, "atl_test_engine.py")
	}
	for _, name := range required {
		if _, ok := m.Files[name]; !ok {
			return Identity{}, fmt.Errorf("required package file %q is missing", name)
		}
	}
	for name, digest := range m.Files {
		if !validPath(name) || name == manifestName || name == checksumName || !hash.MatchString(digest) {
			return Identity{}, fmt.Errorf("invalid manifest file entry %q", name)
		}
	}
	manifestSum := sha256.Sum256(body)
	expected.ManifestDigest = hex.EncodeToString(manifestSum[:])
	expected.SourceDirty, expected.Kind = m.Source.Dirty, m.Kind
	if err := verifyChecksums(root, m.Files, expected.ManifestDigest); err != nil {
		return Identity{}, err
	}
	if err := verifyFiles(root, m.Files, helper, machine); err != nil {
		return Identity{}, err
	}
	return expected, nil
}

func linuxTarget(target string) (elf.Machine, string, error) {
	switch target {
	case "linux-amd64":
		return elf.EM_X86_64, "ailab-helper-linux-amd64", nil
	case "linux-arm64":
		return elf.EM_AARCH64, "ailab-helper-linux-arm64", nil
	default:
		return elf.EM_NONE, "", errors.New("unsupported native Linux package target")
	}
}

func validPath(name string) bool {
	return name != "." && fs.ValidPath(name) && !strings.ContainsAny(name, "\\\r\n\x00")
}

func readMetadata(root *os.Root, path string) ([]byte, error) {
	f, err := openRegular(root, path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, maxMetadataBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxMetadataBytes {
		return nil, fmt.Errorf("package metadata %q is too large", path)
	}
	return body, nil
}

func openRegular(root *os.Root, name string) (*os.File, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("package file %q is not a regular file", name)
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		f.Close()
		return nil, fmt.Errorf("package file %q changed while being opened", name)
	}
	return f, nil
}

func verifyChecksums(root *os.Root, files map[string]string, manifestDigest string) error {
	body, err := readMetadata(root, checksumName)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	rows := bufio.NewScanner(bytes.NewReader(body))
	for rows.Scan() {
		digest, path, ok := strings.Cut(rows.Text(), "  ")
		if !ok || !validPath(path) || seen[path] || !hash.MatchString(digest) {
			return errors.New("invalid or duplicate package checksum entry")
		}
		want := files[path]
		if path == manifestName {
			want = manifestDigest
		}
		if digest != want {
			return fmt.Errorf("checksum entry for %q does not match the manifest", path)
		}
		seen[path] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(seen) != len(files)+1 || !seen[manifestName] {
		return errors.New("checksum inventory is incomplete")
	}
	return nil
}

func verifyFiles(root *os.Root, files map[string]string, helper string, machine elf.Machine) error {
	count := 0
	err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == manifestName || name == checksumName || entry.IsDir() {
			return nil
		}
		want, listed := files[name]
		if !listed {
			return fmt.Errorf("unexpected package entry %q", name)
		}
		if err := verifyPayload(root, name, want, helper, machine); err != nil {
			return err
		}
		count++
		return nil
	})
	if err != nil {
		return err
	}
	if count != len(files) {
		return errors.New("package files are missing")
	}
	return nil
}

func verifyPayload(root *os.Root, name, want, helper string, machine elf.Machine) error {
	f, err := openRegular(root, name)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != want {
		return fmt.Errorf("package file %q has a wrong digest", name)
	}
	if name == "ailab" || name == helper {
		binary, err := elf.NewFile(f)
		if err != nil || binary.Class != elf.ELFCLASS64 || binary.Data != elf.ELFDATA2LSB || binary.Machine != machine ||
			(binary.Type != elf.ET_EXEC && binary.Type != elf.ET_DYN) {
			return fmt.Errorf("package executable %q has a wrong architecture or format", name)
		}
	}
	return nil
}
