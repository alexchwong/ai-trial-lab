package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// parseExec interprets a Desktop Entry Exec value the way the
// specification defines it: the string-value escape rule first, then
// argument quoting, then field codes (%k → the entry's path, %% → %). It is
// an independent reader used to check what desktop environments run.
func parseExec(t *testing.T, value, entryPath string) []string {
	t.Helper()
	var s strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] == '\\' && i+1 < len(value) {
			i++
			switch value[i] {
			case 's':
				s.WriteByte(' ')
			case 'n':
				s.WriteByte('\n')
			case 't':
				s.WriteByte('\t')
			case 'r':
				s.WriteByte('\r')
			case '\\':
				s.WriteByte('\\')
			default:
				t.Fatalf("invalid string escape \\%c in %q", value[i], value)
			}
			continue
		}
		s.WriteByte(value[i])
	}
	v := s.String()
	var args []string
	var cur strings.Builder
	quoted, inArg := false, false
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case quoted && c == '\\':
			i++
			if i >= len(v) || !strings.ContainsRune("\"`$\\", rune(v[i])) {
				t.Fatalf("invalid quoted escape in %q", v)
			}
			cur.WriteByte(v[i])
		case quoted && c == '"':
			quoted = false
		case quoted && c == '%':
			if i+1 >= len(v) || v[i+1] != '%' {
				t.Fatalf("field code inside a quoted argument in %q", v)
			}
			cur.WriteByte('%')
			i++
		case quoted:
			cur.WriteByte(c)
		case c == '"':
			quoted, inArg = true, true
		case c == ' ':
			if inArg {
				args = append(args, cur.String())
				cur.Reset()
				inArg = false
			}
		case strings.ContainsRune("\\`$<>~|&;*?#()'", rune(c)):
			t.Fatalf("reserved character %q outside quotes in %q", c, v)
		case c == '%':
			if i+1 < len(v) && v[i+1] == 'k' && !inArg && (i+2 == len(v) || v[i+2] == ' ') {
				args = append(args, entryPath)
				i++
				continue
			}
			t.Fatalf("unexpected field code in %q", v)
		default:
			cur.WriteByte(c)
			inArg = true
		}
	}
	if quoted {
		t.Fatalf("unterminated quote in %q", v)
	}
	if inArg {
		args = append(args, cur.String())
	}
	return args
}

func execValue(t *testing.T, entry string) string {
	t.Helper()
	for _, ln := range strings.Split(entry, "\n") {
		if strings.HasPrefix(ln, "Exec=") {
			return strings.TrimPrefix(ln, "Exec=")
		}
	}
	t.Fatal("no Exec line")
	return ""
}

// hostileDir is a relocated extraction folder with spaces, shell
// metacharacters, quotes and a literal field code in its name.
func hostileDir(t *testing.T) string {
	d := filepath.Join(t.TempDir(), "AI Lab $(touch PWNED); x & 'q' %k \"dq\" `bt` \\")
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	return d
}

// A11: the packaged launcher runs exactly <its folder>/ailab start, for any
// local folder name, without interpreting the path; an unknown location or
// an unsupported URI is refused instead of assuming the working directory.
func TestPackagedLinuxLauncher(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh launcher")
	}
	b, err := os.ReadFile(filepath.Join("..", "..", "packaging", "linux", "Start AI Lab.desktop"))
	if err != nil {
		t.Fatal(err)
	}
	entry := string(b)
	if !strings.Contains(entry, "\nTerminal=false\n") {
		t.Fatal("launcher must not open a terminal")
	}
	dir := hostileDir(t)
	out := filepath.Join(t.TempDir(), "argv")
	fake := "#!/bin/sh\nprintf '%s\\n' \"$0\" \"$@\" > \"$ATL_TEST_OUT\"\n"
	if err := os.WriteFile(filepath.Join(dir, "ailab"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(path string) (string, error) {
		argv := parseExec(t, execValue(t, entry), path)
		if len(argv) != 5 || argv[0] != "sh" || argv[1] != "-c" || argv[3] != "atl-launch" || argv[4] != path {
			t.Fatalf("parsed argv: %q", argv)
		}
		os.Remove(out)
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Dir = t.TempDir() // never the launcher's folder
		cmd.Env = append(os.Environ(), "ATL_TEST_OUT="+out)
		msg, err := cmd.CombinedOutput()
		got, _ := os.ReadFile(out)
		if err != nil {
			return string(msg), err
		}
		return string(got), nil
	}
	desk := filepath.Join(dir, "Start AI Lab.desktop")
	got, err := run(desk)
	if err != nil || got != filepath.Join(dir, "ailab")+"\nstart\n" {
		t.Fatalf("local path: %v %q", err, got)
	}
	if _, err := os.Stat(filepath.Join(dir, "..", "PWNED")); err == nil {
		t.Fatal("the folder name was executed")
	}
	plain := filepath.Join(filepath.Dir(dir), "plain")
	os.MkdirAll(plain, 0o755)
	os.WriteFile(filepath.Join(plain, "ailab"), []byte(fake), 0o755)
	if got, err := run("file://" + filepath.Join(plain, "Start AI Lab.desktop")); err != nil || got != filepath.Join(plain, "ailab")+"\nstart\n" {
		t.Fatalf("file URI: %v %q", err, got)
	}
	for _, bad := range []string{"", "relative/Start AI Lab.desktop", "file:///tmp/AI%20Lab/x.desktop", "https://example.com/x.desktop"} {
		if msg, err := run(bad); err == nil || !strings.Contains(msg, "atl-launch:") {
			t.Fatalf("%q was not refused: %v %q", bad, err, msg)
		}
	}
}

// A11: the app-menu entry quotes the real executable path by the Desktop
// Entry rules (spaces, percent, quotes, $, backquote, backslash).
func TestMenuEntryExecQuoting(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh launcher")
	}
	dir := hostileDir(t)
	exe := filepath.Join(dir, "ailab")
	out := filepath.Join(t.TempDir(), "argv")
	os.WriteFile(exe, []byte("#!/bin/sh\nprintf '%s\\n' \"$0\" \"$@\" > \"$ATL_TEST_OUT\"\n"), 0o755)
	argv := parseExec(t, execValue(t, desktopEntry(exe)), "/unused")
	if len(argv) != 5 || argv[0] != "sh" || argv[3] != "atl-launch" || argv[4] != exe {
		t.Fatalf("menu entry argv %q", argv)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), "ATL_TEST_OUT="+out)
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, msg)
	}
	if got, _ := os.ReadFile(out); string(got) != exe+"\nstart\n" {
		t.Fatalf("ran %q", got)
	}
}
