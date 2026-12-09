package atl

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/config"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/ownership"
	"github.com/alexchwong/ai-trial-lab/internal/release"
)

func (l *Lab) claimEngine() engine.Engine {
	if l.engineAuthority.R != nil {
		return l.engineAuthority
	}
	return l.Eng
}

// MigrationApproval is the local launcher preflight and typed confirmation.
// It runs under the existing supervisor lock before any writable store open.
func MigrationApproval(ctx context.Context, challenge string) (ownership.MigrationPreview, error) {
	build, err := LocalBuildIdentity()
	if err != nil {
		return ownership.MigrationPreview{}, err
	}
	if build.Disposition != "safety_rollout_candidate" {
		return ownership.MigrationPreview{}, errors.New("this build is for disposable safety testing and cannot approve a normal lifecycle migration")
	}
	if err := checkQualificationPackage(build); err != nil {
		return ownership.MigrationPreview{}, err
	}
	generationLock, err := acquireGenerationLock(build)
	if err != nil {
		return ownership.MigrationPreview{}, err
	}
	if generationLock != nil {
		defer generationLock.Close()
	}
	p, err := config.Resolve()
	if err != nil {
		return ownership.MigrationPreview{}, err
	}
	for _, dir := range []string{p.Config, p.Run} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return ownership.MigrationPreview{}, err
		}
	}
	lock, err := acquireInstanceLock(p.InstanceLockPath())
	if err != nil {
		return ownership.MigrationPreview{}, err
	}
	defer lock.Close()
	if err := checkGenerationAdmission(build, p); err != nil {
		return ownership.MigrationPreview{}, err
	}
	e := engine.Engine{R: engine.CLI{}}
	if !e.Probe(ctx).Reachable {
		return ownership.MigrationPreview{}, errors.New("the requested local engine must be reachable to prepare lifecycle migration")
	}
	if challenge != "" {
		return ownership.MigrationPreview{}, ownership.ConfirmMigration(ctx, e, p.DB, build, challenge)
	}
	return ownership.PreviewMigration(ctx, e, p.DB, build)
}

// A development candidate runs only on the shared test-engine lease. A
// rollout candidate can use that same lease or the local approval path.
func checkQualificationPackage(build release.Identity) error {
	if build.Disposition != "safety_rollout_candidate" {
		return nil
	}
	if build.Kind == "candidate" {
		disposable := false
		for _, key := range []string{"ATL_TEST_ENGINE", "ATL_TEST_ROOT", "ATL_TEST_ENGINE_ID", "ATL_TEST_RUN_ID", "ATL_TEST_RESUME"} {
			if _, present := os.LookupEnv(key); present {
				disposable = true
				break
			}
		}
		if !disposable {
			return nil
		}
	}
	if os.Getenv("AILAB_HOME") == "" {
		return errors.New("a lifecycle qualification package requires a dedicated lab root")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	dir := filepath.Dir(exe)
	if strings.HasPrefix(build.Target, "windows-") {
		dir = filepath.Dir(dir)
	}
	path := filepath.Join(dir, "atl_test_engine.py")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := exec.CommandContext(ctx, "python3", "-I", path, "resume").Run(); err != nil {
		return errors.New("the lifecycle qualification package did not verify its disposable lab root and engine binding")
	}
	return nil
}
