//go:build linux

package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/wsldocker"
)

func TestExistingWSLDockerSubprocesses(t *testing.T) {
	dir := t.TempDir()
	guest := filepath.Join(dir, "guest bin")
	if err := os.Mkdir(guest, 0700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(guest, "docker")
	if err := os.WriteFile(bin, []byte(`#!/bin/sh
if [ "$1" = input ]; then IFS= read -r line; fi
printf '%s\n' "$0" "$PATH" "$DOCKER_HOST" "$DOCKER_CONTEXT" "$2" "$line"
docker-credential-fixture
`), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(guest, "docker-credential-fixture"), []byte("#!/bin/sh\nprintf 'guest helper\\n'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	parentPath := "relative::" + guest + ":."
	t.Setenv("PATH", parentPath)
	t.Setenv(wsldocker.ExistingEnv, "1")
	t.Setenv("DOCKER_HOST", "unix:///fixture.sock")
	t.Setenv("DOCKER_CONTEXT", "fixture")
	c := CLI{}
	ctx := context.Background()
	expected := func(path, line string) string {
		return fmt.Sprintf("%s\n%s\nunix:///fixture.sock\nfixture\nargument with spaces\n%s\nguest helper\n", bin, path, line)
	}

	out, stderr, err := c.Run(ctx, nil, "sync", "argument with spaces")
	if err != nil || string(out) != expected(guest, "") {
		t.Fatalf("sync: %q %q %v", out, stderr, err)
	}
	t.Logf("resolved Docker executable %s", bin)

	in, stdout, wait, err := c.Stream(ctx, "input", "argument with spaces")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(in, "from stdin\n"); err != nil {
		t.Fatal(err)
	}
	in.Close()
	out, err = io.ReadAll(stdout)
	if waitErr := wait(); err != nil || waitErr != nil || string(out) != expected(guest, "from stdin") {
		t.Fatalf("input stream: %q %v %v", out, err, waitErr)
	}

	stdout, errout, wait, err := c.StreamOutput(ctx, "output", "argument with spaces")
	if err != nil {
		t.Fatal(err)
	}
	out, err = io.ReadAll(stdout)
	stderr, readErr := io.ReadAll(errout)
	if waitErr := wait(); err != nil || readErr != nil || waitErr != nil || string(out) != expected(guest, "") || len(stderr) != 0 {
		t.Fatalf("output stream: %q %q %v %v %v", out, stderr, err, readErr, waitErr)
	}

	if out, err := exec.Command("/bin/sh", "-c", `printf '%s' "$PATH"`).Output(); err != nil || string(out) != parentPath || os.Getenv("PATH") != parentPath {
		t.Fatalf("non-Docker PATH: %q %v", out, err)
	}
	if _, _, err := (CLI{Binary: "missing-docker"}).Run(ctx, nil, "info"); err == nil || !strings.Contains(err.Error(), "add its Linux directory to PATH") {
		t.Fatalf("missing Docker: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := c.Run(canceled, nil, "info"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Docker cancellation: %v", err)
	}

	t.Setenv(wsldocker.ExistingEnv, "")
	// Native and dedicated launches use the unfiltered command environment.
	out, stderr, err = c.Run(ctx, nil, "sync", "argument with spaces")
	if err != nil || string(out) != expected(parentPath, "") {
		t.Fatalf("default route: %q %q %v", out, stderr, err)
	}
}
