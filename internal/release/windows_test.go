package release

import (
	"debug/pe"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func peFixture(t *testing.T, machine uint16) []byte {
	t.Helper()
	// A PE signature followed by a COFF file header and PE32+ optional header.
	data := make([]byte, 64+4+20+binary.Size(pe.OptionalHeader64{}))
	copy(data, "MZ")
	binary.LittleEndian.PutUint32(data[60:], 64)
	copy(data[64:], "PE\x00\x00")
	header := data[68:]
	binary.LittleEndian.PutUint16(header, machine)
	binary.LittleEndian.PutUint16(header[16:], uint16(binary.Size(pe.OptionalHeader64{})))
	binary.LittleEndian.PutUint16(header[18:], pe.IMAGE_FILE_EXECUTABLE_IMAGE)
	binary.LittleEndian.PutUint16(header[20:], 0x20b)
	binary.LittleEndian.PutUint32(header[20+108:], 16)
	return data
}

func TestVerifyWindowsPackage(t *testing.T) {
	dir, expected, m := fixture(t)
	expected.Target = "windows-amd64"
	m.Target = expected.Target
	if err := os.Mkdir(filepath.Join(dir, "linux"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ailab", helperName} {
		if err := os.Rename(filepath.Join(dir, name), filepath.Join(dir, "linux", name)); err != nil {
			t.Fatal(err)
		}
		m.Files["linux/"+name] = m.Files[name]
		delete(m.Files, name)
	}
	if err := os.Remove(filepath.Join(dir, "Start AI Lab.desktop")); err != nil {
		t.Fatal(err)
	}
	delete(m.Files, "Start AI Lab.desktop")
	const launcher = "Start AI Lab.exe"
	executable := filepath.Join(dir, launcher)
	setLauncher := func(machine uint16) {
		t.Helper()
		body := peFixture(t, machine)
		if err := os.WriteFile(executable, body, 0o700); err != nil {
			t.Fatal(err)
		}
		m.Files[launcher] = fileDigest(body)
		writeManifest(t, dir, m)
	}
	setLauncher(pe.IMAGE_FILE_MACHINE_AMD64)
	first, err := VerifyWindows(executable, expected)
	if err != nil || first.ManifestDigest == "" || first.SourceDirty == nil || !*first.SourceDirty {
		t.Fatalf("complete dirty development package rejected: %+v %v", first, err)
	}
	dirty := false
	m.Source.Dirty = &dirty
	writeManifest(t, dir, m)
	second, err := VerifyWindows(executable, expected)
	if err != nil || second.ManifestDigest == first.ManifestDigest || second.SourceDirty == nil || *second.SourceDirty {
		t.Fatalf("clean manifest did not produce a distinct identity: %+v %v", second, err)
	}
	setLauncher(pe.IMAGE_FILE_MACHINE_ARM64)
	if _, err := VerifyWindows(executable, expected); err == nil {
		t.Fatal("wrong launcher architecture was accepted")
	}
	setLauncher(pe.IMAGE_FILE_MACHINE_AMD64)
	m.Files["start ai lab.exe"] = m.Files[launcher]
	writeManifest(t, dir, m)
	if _, err := VerifyWindows(executable, expected); err == nil {
		t.Fatal("case-insensitive manifest collision was accepted")
	}
	delete(m.Files, "start ai lab.exe")
	writeManifest(t, dir, m)
	if err := os.Remove(filepath.Join(dir, "linux", helperName)); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyWindows(executable, expected); err == nil {
		t.Fatal("missing WSL helper was accepted")
	}
}
