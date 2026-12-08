package release

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

const helperName = "ailab-helper-linux-amd64"

func binaryFixture(machine uint16) []byte {
	b := make([]byte, 64)
	copy(b, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	binary.LittleEndian.PutUint16(b[16:], 2)
	binary.LittleEndian.PutUint16(b[18:], machine)
	binary.LittleEndian.PutUint32(b[20:], 1)
	binary.LittleEndian.PutUint16(b[52:], 64)
	return b
}

func fileDigest(b []byte) string {
	d := sha256.Sum256(b)
	return hex.EncodeToString(d[:])
}

func fixture(t *testing.T) (string, Identity, manifest) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "Extracted ATL with spaces")
	if err := os.MkdirAll(filepath.Join(dir, "extras"), 0o700); err != nil {
		t.Fatal(err)
	}
	identity := Identity{Version: "0.1.0", Commit: strings.Repeat("e", 40), Target: "linux-amd64", Disposition: "safety_test_only"}
	m := manifest{Schema: "ailab.release/1", Name: "AI Trial Lab", Version: identity.Version,
		Target: identity.Target, Kind: "dev", SafetyDisposition: identity.Disposition, Files: map[string]string{}}
	dirty := true
	m.Source.Dirty, m.Source.Commit = &dirty, identity.Commit
	for name, data := range map[string][]byte{
		"ailab": binaryFixture(62), helperName: binaryFixture(62),
		"Start AI Lab.desktop": []byte("launch"), "Owner_Guide.md.txt": []byte("guide"),
		"extras/reader's notes.txt": []byte("extra payload listed in the manifest"),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
		m.Files[name] = fileDigest(data)
	}
	writeManifest(t, dir, m)
	return dir, identity, m
}

func writeManifest(t *testing.T, dir string, m manifest) {
	t.Helper()
	b, err := json.MarshalIndent(m, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, manifestName), b, 0o600); err != nil {
		t.Fatal(err)
	}
	rows := []string{fileDigest(b) + "  " + manifestName}
	for name, digest := range m.Files {
		rows = append(rows, digest+"  "+name)
	}
	sort.Strings(rows)
	if err := os.WriteFile(filepath.Join(dir, checksumName), []byte(strings.Join(rows, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestManifestIdentityIncludesExactBytes(t *testing.T) {
	root, expected, m := fixture(t)
	exe := filepath.Join(root, "ailab")
	first, err := VerifyNativeLinux(exe, expected)
	if err != nil || first.SourceDirty == nil || !*first.SourceDirty {
		t.Fatalf("dirty development package: %+v, %v", first, err)
	}
	m.Kind = "candidate"
	writeManifest(t, root, m)
	later, err := VerifyNativeLinux(exe, expected)
	if err != nil || later.Commit != first.Commit || later.ManifestDigest == first.ManifestDigest {
		t.Fatalf("different manifest reused the old identity: %+v, %v", later, err)
	}
}

func TestLifecycleCandidateKindCannotChangeByEditingManifest(t *testing.T) {
	root, expected, m := fixture(t)
	const verifier = "atl_test_engine.py"
	payload := []byte("disposable test verifier fixture")
	if err := os.WriteFile(filepath.Join(root, verifier), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	m.Files[verifier] = fileDigest(payload)
	expected.Disposition, expected.Kind = "safety_rollout_candidate", "dev"
	m.SafetyDisposition = expected.Disposition
	writeManifest(t, root, m)
	exe := filepath.Join(root, "ailab")
	if _, err := VerifyNativeLinux(exe, expected); err != nil {
		t.Fatal(err)
	}
	m.Kind = "candidate"
	writeManifest(t, root, m)
	if _, err := VerifyNativeLinux(exe, expected); err == nil {
		t.Fatal("a changed manifest promoted a disposable build to a normal candidate")
	}
	expected.Kind = "candidate"
	if _, err := VerifyNativeLinux(exe, expected); err != nil {
		t.Fatal(err)
	}
}

func TestRejectsCorruptOrAmbiguousPackage(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		mutate       func(*testing.T, string, manifest)
	}{
		{"missing helper", "files are missing", func(t *testing.T, dir string, _ manifest) {
			if err := os.Remove(filepath.Join(dir, helperName)); err != nil {
				t.Fatal(err)
			}
		}},
		{"corrupt helper", "wrong digest", func(t *testing.T, dir string, _ manifest) {
			if err := os.WriteFile(filepath.Join(dir, helperName), []byte("corrupt"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"unexpected payload", "unexpected package entry", func(t *testing.T, dir string, _ manifest) {
			if err := os.WriteFile(filepath.Join(dir, "extra"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"wrong architecture", "wrong architecture", func(t *testing.T, dir string, m manifest) {
			b := binaryFixture(183)
			if err := os.WriteFile(filepath.Join(dir, helperName), b, 0o600); err != nil {
				t.Fatal(err)
			}
			m.Files[helperName] = fileDigest(b)
			writeManifest(t, dir, m)
		}},
		{"path traversal", "invalid manifest file entry", func(t *testing.T, dir string, m manifest) {
			m.Files["../outside"] = fileDigest(nil)
			writeManifest(t, dir, m)
		}},
		{"duplicate manifest key", "duplicate key", func(t *testing.T, dir string, _ manifest) {
			path := filepath.Join(dir, manifestName)
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, append([]byte(`{"schema":"ailab.release/1",`), b[1:]...), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"symlink escape", "not a regular file", func(t *testing.T, dir string, _ manifest) {
			path := filepath.Join(dir, helperName)
			out := filepath.Join(t.TempDir(), "outside")
			if err := os.WriteFile(out, binaryFixture(62), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(out, path); err != nil {
				t.Fatal(err)
			}
		}},
		{"duplicate checksum entry", "duplicate package checksum", func(t *testing.T, dir string, _ manifest) {
			path := filepath.Join(dir, checksumName)
			file, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, append(file, file...), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"disposition mismatch", "does not match", func(t *testing.T, dir string, m manifest) {
			m.SafetyDisposition = "safety_rollout_candidate"
			writeManifest(t, dir, m)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, expected, manifest := fixture(t)
			tc.mutate(t, dir, manifest)
			_, err := VerifyNativeLinux(filepath.Join(dir, "ailab"), expected)
			if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("wanted %q, got %v", tc.reason, err)
			}
		})
	}
}
