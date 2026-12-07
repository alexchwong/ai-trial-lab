package installer

// Fixed foundational infrastructure (spec v1.1 §3.2 R3): the official
// OpenClaw SearXNG plugin is acquired by the supervisor as one exact,
// integrity-checked npm archive, installed by the existing offline
// configuration worker from a read-only stage, and verified byte for byte
// on every Ensure, reuse and status observation. Only the ordinary installer
// ever receives it; the private installer and the personal instance never do.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

//go:embed infrastructure.lock.json
var infraJSON []byte

//go:embed plugin_verify.js
var pluginVerifyJS string

// SearchPlugin is the reviewed identity of the official search plugin.
type SearchPlugin struct {
	Package             string            `json:"package"`
	ID                  string            `json:"id"`
	Version             string            `json:"version"`
	Tarball             string            `json:"tarball"`
	Integrity           string            `json:"integrity"`
	ArchiveBytes        int64             `json:"archive_bytes"`
	ArchiveFiles        map[string]string `json:"archive_files_sha256"`
	RuntimeDependencies []string          `json:"runtime_dependencies"`
	HostPeer            string            `json:"host_peer"`
	InstalledRoot       string            `json:"installed_root"`
	InstalledLinks      map[string]string `json:"installed_links"`
	DeclaredSurface     []string          `json:"declared_surface"`
	ReviewedKeys        []string          `json:"reviewed_manifest_keys"`
	StageTarget         string            `json:"stage_target"`
	StageFile           string            `json:"stage_file"`
	InstallArgv         []string          `json:"install_argv"`
}

// InfraLock is the fixed infrastructure lock shipped with the build.
type InfraLock struct {
	Schema       string       `json:"schema"`
	Qualified    bool         `json:"qualified"`
	Note         string       `json:"note"`
	SearchPlugin SearchPlugin `json:"search_plugin"`
	SearXNG      SearXNGLock  `json:"searxng"`
	SearchRelay  struct {
		Alias string `json:"alias"`
		Port  int    `json:"port"`
	} `json:"search_relay"`
	InstallerSearchConfig    []ConfigEntry `json:"installer_search_config"`
	InstallerSearchOffConfig []ConfigEntry `json:"installer_search_off_config"`
}

// LoadInfraLock parses and checks the embedded infrastructure lock.
func LoadInfraLock() (*InfraLock, error) {
	var l InfraLock
	dec := json.NewDecoder(bytes.NewReader(infraJSON))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&l); err != nil {
		return nil, fmt.Errorf("infrastructure lock: %w", err)
	}
	p := l.SearchPlugin
	u, err := url.Parse(p.Tarball)
	switch {
	case l.Schema != "atl.infrastructure-lock/1":
		return nil, errors.New("infrastructure lock: unsupported schema")
	case err != nil || u.Scheme != "https" || u.Host != "registry.npmjs.org" || u.User != nil || u.RawQuery != "":
		return nil, errors.New("infrastructure lock: plugin tarball must be an exact npm registry URL")
	case !strings.HasPrefix(p.Integrity, "sha512-") || p.ArchiveBytes <= 0 || p.ArchiveBytes > 1<<20:
		return nil, errors.New("infrastructure lock: plugin integrity or size is not pinned")
	case len(p.ArchiveFiles) == 0 || len(p.ArchiveFiles) > 64 || len(p.RuntimeDependencies) != 0:
		return nil, errors.New("infrastructure lock: plugin file manifest or dependency closure is unsupported")
	case p.ID == "" || p.Version == "" || !safeRelative(p.InstalledRoot) || !path.IsAbs(p.StageTarget) ||
		p.StageFile == "" || strings.ContainsAny(p.StageFile, "/\\,") || !containsExactly(p.InstallArgv, "{archive}"):
		return nil, errors.New("infrastructure lock: plugin installation contract is incomplete")
	case len(l.InstallerSearchConfig) == 0 || len(l.InstallerSearchOffConfig) == 0:
		return nil, errors.New("infrastructure lock: search policy is incomplete")
	case l.SearchRelay.Alias == "" || l.SearchRelay.Port != l.SearXNG.Port || l.SearXNG.Port <= 0:
		return nil, errors.New("infrastructure lock: search relay is incomplete")
	case len(l.SearXNG.Engines) == 0 || len(l.SearXNG.Destinations) == 0 || l.SearXNG.ProbeQuery == "" ||
		!strings.HasPrefix(l.SearXNG.IndexDigest, "sha256:") || len(l.SearXNG.Digests) == 0:
		return nil, errors.New("infrastructure lock: search service is not pinned")
	}
	for _, d := range l.SearXNG.Destinations {
		if h, p, ok := strings.Cut(d, ":"); !ok || h == "" || p != "443" || strings.ContainsAny(h, "*/ ") {
			return nil, fmt.Errorf("infrastructure lock: search destination %q is not an exact public host:443", d)
		}
	}
	want := "http://" + l.SearchRelay.Alias + ":" + fmt.Sprint(l.SearchRelay.Port)
	found := false
	for _, c := range l.InstallerSearchConfig {
		if c.Path == "plugins.entries.searxng.config.webSearch.baseUrl" {
			found = c.Value == want
		}
	}
	if !found {
		return nil, errors.New("infrastructure lock: the search plugin base URL is not the fixed relay alias")
	}
	for _, c := range append(append([]ConfigEntry{}, l.InstallerSearchConfig...), l.InstallerSearchOffConfig...) {
		if !strings.HasPrefix(c.Path, "plugins.") && !strings.HasPrefix(c.Path, "tools.") {
			return nil, fmt.Errorf("infrastructure lock: search policy may not set %s", c.Path)
		}
	}
	return &l, nil
}

func safeRelative(p string) bool {
	return p != "" && !path.IsAbs(p) && path.Clean(p) == p && !strings.HasPrefix(p, "..")
}

func containsExactly(xs []string, want string) bool {
	n := 0
	for _, x := range xs {
		if x == want {
			n++
		}
	}
	return n == 1
}

// ManifestDigest is the canonical digest of an installed file manifest:
// every regular file's SHA-256 and every link's resolved target.
func ManifestDigest(files, links map[string]string) string {
	var keys []string
	for k := range files {
		keys = append(keys, "f\x00"+k+"\x00"+files[k])
	}
	for k := range links {
		keys = append(keys, "l\x00"+k+"\x00"+links[k])
	}
	sort.Strings(keys)
	h := sha256.Sum256([]byte(strings.Join(keys, "\n")))
	return "sha256:" + hex.EncodeToString(h[:])
}

// ExpectedManifestDigest is the digest a verified installation must have.
func (p *SearchPlugin) ExpectedManifestDigest() string {
	return ManifestDigest(p.ArchiveFiles, p.InstalledLinks)
}

// VerifyArchive checks the exact archive bytes against the lock: registry
// integrity, member shape, package identity, no dependency closure, the
// reviewed search-only capability surface and every file digest.
func (p *SearchPlugin) VerifyArchive(data []byte) error {
	sum := sha512.Sum512(data)
	if "sha512-"+base64.StdEncoding.EncodeToString(sum[:]) != p.Integrity {
		return errors.New("the search plugin archive does not match its pinned registry integrity")
	}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return errors.New("the search plugin archive is not a gzip archive")
	}
	tr := tar.NewReader(gz)
	files := map[string]string{}
	meta := map[string][]byte{}
	var total int64
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return errors.New("the search plugin archive is malformed")
		}
		name, ok := strings.CutPrefix(h.Name, "package/")
		if !ok || h.Typeflag != tar.TypeReg || !safeRelative(name) || strings.Contains(name, "\\") || files[name] != "" {
			return fmt.Errorf("unexpected member %q in the search plugin archive", h.Name)
		}
		total += h.Size
		if len(files) >= 64 || total > 1<<20 {
			return errors.New("the search plugin archive exceeds its reviewed limits")
		}
		body, err := io.ReadAll(io.LimitReader(tr, h.Size+1))
		if err != nil || int64(len(body)) != h.Size {
			return errors.New("the search plugin archive is truncated")
		}
		s := sha256.Sum256(body)
		files[name] = hex.EncodeToString(s[:])
		if name == "package.json" || name == "openclaw.plugin.json" {
			meta[name] = body
		}
	}
	var pkg struct {
		Name    string                     `json:"name"`
		Version string                     `json:"version"`
		Deps    map[string]json.RawMessage `json:"dependencies"`
		Opt     map[string]json.RawMessage `json:"optionalDependencies"`
		Bundled []string                   `json:"bundledDependencies"`
		Peers   map[string]string          `json:"peerDependencies"`
	}
	var manifest map[string]json.RawMessage
	if json.Unmarshal(meta["package.json"], &pkg) != nil || json.Unmarshal(meta["openclaw.plugin.json"], &manifest) != nil {
		return errors.New("the search plugin archive lacks readable package metadata")
	}
	var id string
	_ = json.Unmarshal(manifest["id"], &id)
	if pkg.Name != p.Package || pkg.Version != p.Version || id != p.ID {
		return errors.New("the search plugin package name, version or plugin ID differs from the lock")
	}
	if len(pkg.Deps) != 0 || len(pkg.Opt) != 0 || len(pkg.Bundled) != 0 ||
		len(pkg.Peers) != 1 || pkg.Peers["openclaw"] != p.HostPeer {
		return errors.New("the search plugin requires artifacts beyond the reviewed closure")
	}
	reviewed := map[string]bool{}
	for _, k := range p.ReviewedKeys {
		reviewed[k] = true
	}
	for k := range manifest {
		if !reviewed[k] {
			return fmt.Errorf("the search plugin declares an unreviewed manifest field %q", k)
		}
	}
	var contracts map[string][]string
	if json.Unmarshal(manifest["contracts"], &contracts) != nil {
		return errors.New("the search plugin capability contracts are unreadable")
	}
	var surface []string
	for k, ids := range contracts {
		for _, v := range ids {
			surface = append(surface, k+": "+v)
		}
	}
	sort.Strings(surface)
	want := append([]string{}, p.DeclaredSurface...)
	sort.Strings(want)
	if strings.Join(surface, "\n") != strings.Join(want, "\n") {
		return errors.New("the search plugin declares capabilities beyond the reviewed search provider")
	}
	if !sameMap(files, p.ArchiveFiles) {
		return errors.New("the search plugin archive files differ from the reviewed manifest")
	}
	return nil
}

func sameMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// Acquire returns a read-only stage directory holding the verified archive.
// An already staged archive is reused only if it verifies; otherwise the
// exact registry tarball is downloaded once, without redirects.
func (p *SearchPlugin) Acquire(ctx context.Context, client *http.Client, dir string) error {
	target := filepath.Join(dir, p.StageFile)
	if data, err := os.ReadFile(target); err == nil && int64(len(data)) <= p.ArchiveBytes && p.VerifyArchive(data) == nil {
		return os.Chmod(target, 0o444)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// The offline worker runs as an unprivileged image user; it reads the
	// stage through a read-only bind of this directory only.
	if err := os.Chmod(dir, 0o755); err != nil {
		return err
	}
	if client == nil {
		client = &http.Client{}
	}
	c := *client
	c.Timeout = 60 * time.Second
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.Tarball, nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return errors.New("the search plugin archive could not be downloaded from the npm registry")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the npm registry answered HTTP %d for the pinned search plugin archive", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, p.ArchiveBytes+1))
	if err != nil {
		return errors.New("the search plugin archive download was interrupted")
	}
	if int64(len(data)) != p.ArchiveBytes {
		return errors.New("the search plugin archive size differs from the lock")
	}
	if err := p.VerifyArchive(data); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".stage-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o444); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), target)
}

// PluginReport is the verifier's observation of an installed plugin.
type PluginReport struct {
	OK         bool              `json:"ok"`
	Step       string            `json:"step"`
	Reason     string            `json:"reason"`
	Root       string            `json:"root"`
	Files      map[string]string `json:"files"`
	Links      map[string]string `json:"links"`
	Enabled    []string          `json:"enabled"`
	Discovered int               `json:"discovered"`
}

// ErrPluginDrift marks an installed plugin that differs from its approved
// identity. Use is refused until an approved setup plan repairs it.
var ErrPluginDrift = errors.New("the search plugin differs from its approved version")

func (p *SearchPlugin) verifyArgv(mode string, policy []ConfigEntry) []string {
	argv := []string{"node", "-e", pluginVerifyJS, mode, p.ID, p.Version, p.InstalledRoot}
	if mode == "full" && len(policy) > 0 {
		b, _ := json.Marshal(policy)
		argv = append(argv, string(b))
	}
	return argv
}

// checkReport compares a verifier report with the lock. wantEnabled, when
// non-nil, is the exact effective set of enabled plugins required.
func (p *SearchPlugin) checkReport(out []byte, wantEnabled []string) (*PluginReport, error) {
	var r *PluginReport
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, `{"atl_plugin_verify":1`) {
			var x PluginReport
			if json.Unmarshal([]byte(line), &x) == nil {
				r = &x
			}
		}
	}
	if r == nil {
		return nil, errors.New("the search plugin verifier returned no result")
	}
	if !r.OK {
		return r, fmt.Errorf("%w (%s: %s)", ErrPluginDrift, r.Step, clip(r.Reason, 160))
	}
	if !sameMap(r.Files, p.ArchiveFiles) || !sameMap(r.Links, p.InstalledLinks) {
		return r, fmt.Errorf("%w (installed files %s)", ErrPluginDrift, ManifestDigest(r.Files, r.Links))
	}
	if wantEnabled != nil {
		got := append([]string{}, r.Enabled...)
		want := append([]string{}, wantEnabled...)
		sort.Strings(got)
		sort.Strings(want)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			return r, fmt.Errorf("OpenClaw enabled plugins [%s], expected exactly [%s]", strings.Join(got, ", "), strings.Join(want, ", "))
		}
	}
	return r, nil
}
