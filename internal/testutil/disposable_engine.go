package testutil

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// CheckDisposableEngine uses the same admission verifier as the packaged
// smoke tests. The command is development-only and never invoked by ATL.
func CheckDisposableEngine(action string) error {
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	for {
		script := filepath.Join(dir, "scripts", "atl_test_engine.py")
		if info, err := os.Stat(script); err == nil && info.Mode().IsRegular() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			out, err := exec.CommandContext(ctx, "python3", script, action).CombinedOutput()
			if err != nil {
				return fmt.Errorf("disposable-engine admission: %w: %s", err, out)
			}
			return nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return fmt.Errorf("could not locate the disposable-engine admission verifier")
		}
		dir = parent
	}
}
