package ops

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
)

const candidateWriteExposure = "candidate_write_exposure"

// recordWriteExposure persists the old runtime exclusion before Docker can
// initialize a writable volume or expose a writable bind to the candidate.
func (m *Manager) recordWriteExposure(op *Op, prior, candidate *Runtime) error {
	if prior == nil || !overlapsPriorData(prior, candidate) {
		return nil
	}
	seq, err := m.nextEffectSeq(op.ID)
	if err != nil {
		return err
	}
	item := Item{Kind: "container", Name: prior.ContainerName, Identity: prior.ContainerID}
	return m.journalEffect(op.ID, seq, item, candidateWriteExposure, effIntent, "")
}

func (m *Manager) requireSafeRuntimeStart(appID, containerID string) error {
	_, err := m.S.DB.QueryRow(`SELECT 1 FROM lifecycle_effect e JOIN operation o ON o.id=e.operation_id
WHERE e.effect=? AND e.identity=? AND o.app_id=? LIMIT 1`, candidateWriteExposure, containerID, appID)
	if errors.Is(err, sqlite.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: read prior runtime exclusion: %v", errJournalUnavailable, err)
	}
	return errf(409, "runtime_data_unverified", false, "a candidate may have changed this runtime's persistent data; the prior runtime requires recovery review")
}

func overlapsPriorData(prior, candidate *Runtime) bool {
	for _, current := range candidate.Volumes {
		if current.ReadOnly {
			continue
		}
		for _, previous := range prior.Volumes {
			if current.Name == previous.Name {
				return true
			}
		}
	}
	for _, current := range candidate.Binds {
		if current.ReadOnly {
			continue
		}
		for _, previous := range prior.Binds {
			if possibleBindOverlap(current.Source, previous.Source) {
				return true
			}
		}
	}
	return false
}

func possibleBindOverlap(first, second string) bool {
	if pathsOverlap(first, second) {
		return true
	}
	one, err1 := filepath.EvalSymlinks(first)
	two, err2 := filepath.EvalSymlinks(second)
	return err1 != nil || err2 != nil || pathsOverlap(one, two)
}

func pathsOverlap(first, second string) bool {
	return pathWithin(first, second) || pathWithin(second, first)
}

func pathWithin(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}
