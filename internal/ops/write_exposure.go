package ops

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
)

const candidateWriteExposure = "candidate_write_exposure"
const candidateWriteExclusion = "candidate_write_excluded"

type writeExposureEvidence struct {
	Possible         bool                 `json:"persistent_write_possible"`
	Candidate        string               `json:"candidate"`
	Volumes          []engine.VolumeMount `json:"volumes"`
	Binds            []engine.Bind        `json:"binds"`
	PriorBindIDs     map[string]string    `json:"prior_bind_identities"`
	CandidateBindIDs map[string]string    `json:"candidate_bind_identities"`
}

// recordWriteExposure persists the old runtime exclusion before Docker can
// initialize a writable volume or expose a writable bind to the candidate.
func (m *Manager) recordWriteExposure(op *Op, prior, candidate *Runtime) error {
	if prior == nil {
		return nil
	}
	seq, err := m.nextEffectSeq(op.ID)
	if err != nil {
		return err
	}
	item := Item{Kind: "container", Name: prior.ContainerName, Identity: prior.ContainerID}
	evidence := writeExposureEvidence{Possible: overlapsPriorData(prior, candidate), Candidate: candidate.ContainerName,
		Volumes: candidate.Volumes, Binds: candidate.Binds, PriorBindIDs: map[string]string{}, CandidateBindIDs: map[string]string{}}
	for _, bind := range prior.Binds {
		identity, err := recoveryBindIdentity(bind.Source)
		if err != nil {
			evidence.Possible = true
			continue
		}
		evidence.PriorBindIDs[bind.Source] = identity
	}
	for _, bind := range candidate.Binds {
		identity, err := recoveryBindIdentity(bind.Source)
		if err != nil {
			evidence.Possible = true
			continue
		}
		evidence.CandidateBindIDs[bind.Source] = identity
	}
	detail, err := json.Marshal(evidence)
	if err != nil {
		return fmt.Errorf("%w: encode persistent write exposure: %v", errJournalUnavailable, err)
	}
	if evidence.Possible {
		return m.journalEffect(op.ID, seq, item, candidateWriteExposure, effIntent, string(detail))
	}
	if err := m.journalEffect(op.ID, seq, item, candidateWriteExclusion, effIntent, string(detail)); err != nil {
		return err
	}
	return m.journalEffect(op.ID, seq, item, candidateWriteExclusion, effDone, string(detail))
}

func recoveryBindIdentity(path string) (string, error) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil || real != path {
		return "", errors.New("bind directory or file no longer has its canonical identity")
	}
	info, err := os.Lstat(real)
	if err != nil || (!info.IsDir() && !info.Mode().IsRegular()) {
		return "", errors.New("bind directory or file could not be inspected")
	}
	stat := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino), nil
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
