// Package release verifies the identity of a completed extracted ATL package.
package release

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"debug/pe"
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

// VerifyDependency binds a dependency beside the running supervisor to the
// package manifest verified on admission.
func VerifyDependency(name, manifestDigest string) (string, error) {
	if filepath.Base(name) != name || !validPath(name) || !hash.MatchString(manifestDigest) {
		return "", errors.New("invalid verified dependency identity")
	}
	executable, err := os.Executable()
	if err != nil {
		return "", err
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return "", err
	}
	directory := filepath.Dir(executable)
	entry := "dependencies/" + name
	if filepath.Base(directory) == "linux" {
		directory = filepath.Dir(directory)
		entry = "linux/" + entry
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return "", err
	}
	defer root.Close()
	body, err := readMetadata(root, manifestName)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(body)
	var m manifest
	if hex.EncodeToString(sum[:]) != manifestDigest || contract.DecodeJSON(body, &m) != nil {
		return "", errors.New("the admitted package manifest changed")
	}
	want := m.Files[entry]
	if !hash.MatchString(want) {
		return "", fmt.Errorf("the verified package does not include %s", name)
	}
	if err := verifyPayload(root, entry, want, 0, 0); err != nil {
		return "", err
	}
	return filepath.Join(directory, filepath.FromSlash(entry)), nil
}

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
	helperMachine, helper, err := linuxTarget(expected.Target)
	if err != nil {
		return Identity{}, err
	}
	required := []string{"ailab", helper, "Owner_Guide.md.txt", "Start AI Lab.desktop"}
	if expected.Disposition == "safety_rollout_candidate" {
		required = append(required, "atl_test_engine.py")
	}
	return verifyPackage(filepath.Dir(real), expected, required, map[string]elf.Machine{"ailab": helperMachine, helper: helperMachine}, 0)
}

// VerifyWindows checks the complete extracted package, including the WSL payload.
func VerifyWindows(executable string, expected Identity) (Identity, error) {
	if !strings.EqualFold(filepath.Base(executable), "Start AI Lab.exe") {
		return Identity{}, errors.New("unexpected Windows package launcher name")
	}
	var launcherMachine uint16
	switch expected.Target {
	case "windows-amd64":
		launcherMachine = pe.IMAGE_FILE_MACHINE_AMD64
	case "windows-arm64":
		launcherMachine = pe.IMAGE_FILE_MACHINE_ARM64
	default:
		return Identity{}, errors.New("unsupported Windows package target")
	}
	machine, helper, err := linuxTarget("linux-" + strings.TrimPrefix(expected.Target, "windows-"))
	if err != nil {
		return Identity{}, err
	}
	helper = "linux/" + helper
	required := []string{"Start AI Lab.exe", "linux/ailab", helper, "Owner_Guide.md.txt"}
	if expected.Disposition == "safety_rollout_candidate" {
		required = append(required, "atl_test_engine.py")
	}
	return verifyPackage(filepath.Dir(executable), expected, required, map[string]elf.Machine{"linux/ailab": machine, helper: machine}, launcherMachine)
}

func verifyPackage(dir string, expected Identity, required []string, elfFiles map[string]elf.Machine, launcherMachine uint16) (Identity, error) {
	root, err := os.OpenRoot(dir)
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
	if expected.Disposition == "safety_rollout_candidate" && (m.Kind != expected.Kind || (m.Kind != "dev" && m.Kind != "candidate")) {
		return Identity{}, errors.New("lifecycle candidate kind does not match the executable")
	}
	for _, name := range required {
		if _, ok := m.Files[name]; !ok {
			return Identity{}, fmt.Errorf("required package file %q is missing", name)
		}
	}
	seenWindows := map[string]bool{"manifest.json": true, "sha256sums": true}
	for name, digest := range m.Files {
		if !validPath(name) || name == manifestName || name == checksumName || !hash.MatchString(digest) {
			return Identity{}, fmt.Errorf("invalid manifest file entry %q", name)
		}
		if launcherMachine != 0 {
			normalized := strings.ToLower(name)
			if !validWindowsPath(name) || seenWindows[normalized] {
				return Identity{}, fmt.Errorf("ambiguous Windows package entry %q", name)
			}
			seenWindows[normalized] = true
		}
	}
	manifestSum := sha256.Sum256(body)
	expected.ManifestDigest = hex.EncodeToString(manifestSum[:])
	expected.SourceDirty, expected.Kind = m.Source.Dirty, m.Kind
	if err := verifyChecksums(root, m.Files, expected.ManifestDigest); err != nil {
		return Identity{}, err
	}
	if err := verifyFiles(root, m.Files, elfFiles, launcherMachine); err != nil {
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

func validWindowsPath(name string) bool {
	for _, component := range strings.Split(name, "/") {
		if strings.ContainsAny(component, `:<>"|?*`) || strings.TrimRight(component, " .") != component ||
			!filepath.IsLocal(component) || windowsDevice.MatchString(component) {
			return false
		}
		for _, r := range component {
			if r < 32 {
				return false
			}
		}
	}
	return true
}

var windowsDevice = regexp.MustCompile(`(?i)^(CON|PRN|AUX|NUL|CONIN\$|CONOUT\$|COM[1-9¹²³]|LPT[1-9¹²³]) *(\.|$)`)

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
	if !info.Mode().IsRegular() || isReparsePoint(info) {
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

func verifyFiles(root *os.Root, files map[string]string, elfFiles map[string]elf.Machine, launcherMachine uint16) error {
	count := 0
	err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if launcherMachine != 0 {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if info.Mode()&fs.ModeSymlink != 0 || isReparsePoint(info) {
				return fmt.Errorf("linked Windows package entry %q", name)
			}
		}
		if name == manifestName || name == checksumName || entry.IsDir() {
			return nil
		}
		want, listed := files[name]
		if !listed {
			return fmt.Errorf("unexpected package entry %q", name)
		}
		if err := verifyPayload(root, name, want, elfFiles[name], launcherMachine); err != nil {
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

func verifyPayload(root *os.Root, name, want string, machine elf.Machine, launcherMachine uint16) error {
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
	if machine != 0 {
		binary, err := elf.NewFile(f)
		if err != nil || binary.Class != elf.ELFCLASS64 || binary.Data != elf.ELFDATA2LSB || binary.Machine != machine ||
			(binary.Type != elf.ET_EXEC && binary.Type != elf.ET_DYN) {
			return fmt.Errorf("package executable %q has a wrong architecture or format", name)
		}
	}
	if name == "Start AI Lab.exe" && launcherMachine != 0 {
		binary, err := pe.NewFile(f)
		if err != nil || binary.Machine != launcherMachine || binary.Characteristics&pe.IMAGE_FILE_EXECUTABLE_IMAGE == 0 ||
			binary.Characteristics&pe.IMAGE_FILE_DLL != 0 {
			return fmt.Errorf("package executable %q has a wrong architecture or format", name)
		}
		if _, ok := binary.OptionalHeader.(*pe.OptionalHeader64); !ok {
			return fmt.Errorf("package executable %q is not PE32+", name)
		}
	}
	return nil
}
