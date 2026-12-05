// Package secrets stores provider keys in a dedicated secrets.env under the
// supervisor's config directory (spec §3). The file is plaintext protected
// only by OS permissions; see the v1.1 threat model. Values are parsed as
// data and never sourced by a shell.
package secrets

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

var keyRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,127}$`)

// Store is the secrets.env file.
type Store struct {
	Path string
	mu   sync.Mutex
}

// EntryName is the per-app key name, e.g. OPENROUTER__HERMES_AGENT.
func EntryName(ref, appID string) string {
	n := strings.ToUpper(ref) + "__" + strings.ToUpper(strings.ReplaceAll(appID, "-", "_"))
	return n
}

// Get returns one value.
func (s *Store) Get(name string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.read()
	if err != nil {
		return "", false, err
	}
	v, ok := m[name]
	return v, ok, nil
}

// Names lists entry names (never values).
func (s *Store) Names() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.read()
	if err != nil {
		return nil, err
	}
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}

// Set writes or replaces one entry atomically.
func (s *Store) Set(name, value string) error {
	if !keyRe.MatchString(name) {
		return fmt.Errorf("invalid secret name %q", name)
	}
	if strings.ContainsAny(value, "\r\n\x00") || strings.TrimSpace(value) != value || value == "" {
		return errors.New("secret value must be a single non-empty line without surrounding spaces")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.read()
	if err != nil {
		return err
	}
	m[name] = value
	return s.write(m)
}

// Delete removes one entry.
func (s *Store) Delete(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.read()
	if err != nil {
		return err
	}
	delete(m, name)
	return s.write(m)
}

// WriteGrantFile writes one value to an owner-only file for mounting into
// exactly one app (file-secret mechanism), or an env file with one key.
func (s *Store) WriteGrantFile(name, path string, asEnv string) error {
	v, ok, err := s.Get(name)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("secret %s is not set", name)
	}
	content := v
	if asEnv != "" {
		if !keyRe.MatchString(asEnv) {
			return fmt.Errorf("invalid env name %q", asEnv)
		}
		content = asEnv + "=" + v + "\n"
	}
	return atomicWrite(path, []byte(content))
}

func (s *Store) read() (map[string]string, error) {
	m := map[string]string{}
	f, err := os.Open(s.Path)
	if os.IsNotExist(err) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s is readable by other accounts (mode %o); refusing to use it", s.Path, fi.Mode().Perm())
	}
	sc := bufio.NewScanner(f)
	for line := 1; sc.Scan(); line++ {
		t := sc.Text()
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		k, v, ok := strings.Cut(t, "=")
		if !ok || !keyRe.MatchString(k) {
			return nil, fmt.Errorf("%s line %d is malformed", filepath.Base(s.Path), line)
		}
		m[k] = v // literal: no quotes, expansion or escapes
	}
	return m, sc.Err()
}

func (s *Store) write(m map[string]string) error {
	var b strings.Builder
	b.WriteString("# AI Trial Lab secrets. Plaintext protected by file permissions only. Do not copy, commit or back up.\n")
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		b.WriteString(k + "=" + m[k] + "\n")
	}
	return atomicWrite(s.Path, []byte(b.String()))
}

// atomicWrite writes with owner-only permissions on file and parent.
func atomicWrite(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".secret-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
