package atl

import (
	"context"
	"errors"
	"os"

	"github.com/alexchwong/ai-trial-lab/internal/config"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/ownership"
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
	e := engine.Engine{R: engine.CLI{}}
	if !e.Probe(ctx).Reachable {
		return ownership.MigrationPreview{}, errors.New("the requested local engine must be reachable to prepare lifecycle migration")
	}
	if challenge != "" {
		return ownership.MigrationPreview{}, ownership.ConfirmMigration(ctx, e, p.DB, build, challenge)
	}
	return ownership.PreviewMigration(ctx, e, p.DB, build)
}
