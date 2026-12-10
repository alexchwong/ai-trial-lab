package ops

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"

	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

var builtArchiveDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func (m *Manager) publishBuiltArchive(op, digest, source string, original os.FileInfo) error {
	m.resMu.Lock()
	defer m.resMu.Unlock()
	// The active operation holds the archive before a runtime proposal is recorded.
	if err := m.S.SetSetting("build.archive.use:"+op, digest, -1); err != nil {
		return err
	}
	destination := m.builtImagePath(digest)
	if err := store.PublishTemporary(source, destination); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil
		}
		return err
	}
	identity, err := store.ObserveProtectedFile(destination, original)
	if err != nil {
		return err
	}
	body, err := json.Marshal(identity)
	if err != nil {
		return err
	}
	return m.S.SetSetting("build.archive.file:"+digest, string(body), -1)
}

func (m *Manager) observeBuiltArchive(digest string) (Item, store.ProtectedFileIdentity, error) {
	item := Item{Kind: "built_archive", Name: digest, Data: true}
	if !builtArchiveDigest.MatchString(digest) {
		return item, store.ProtectedFileIdentity{}, errors.New("invalid built archive digest")
	}
	observed, err := store.ObserveProtectedFile(m.builtImagePath(digest), nil)
	if err != nil {
		return item, observed, err
	}
	item.Bytes = &observed.Bytes
	raw, _, err := m.S.GetSetting("build.archive.file:" + digest)
	if err != nil {
		return item, observed, err
	}
	var recorded store.ProtectedFileIdentity
	if json.Unmarshal([]byte(raw), &recorded) != nil || observed != recorded {
		return item, observed, errors.New("the archive has no matching creation receipt")
	}
	item.Identity = fmt.Sprintf("%s|%s|%d", recorded.Parent, recorded.File, recorded.Modified)
	return item, recorded, nil
}

// builtArchiveReferenced checks other apps' current and recovery records, and
// active operations that may still need a completed export or runtime proposal.
func (m *Manager) builtArchiveReferenced(appID, digest string) (bool, error) {
	row, err := m.S.DB.QueryRow(`SELECT 1 FROM operation o JOIN settings s ON s.key='build.archive.use:'||o.id
WHERE s.value=? AND o.state IN ('researching','awaiting_approval','applying','verifying','interrupted') LIMIT 1`, digest)
	if err != nil && !errors.Is(err, sqlite.ErrNoRows) {
		return false, err
	}
	if row != nil {
		return true, nil
	}
	proposals, err := m.S.DB.Query(`SELECT p.body FROM operation o JOIN proposal p ON p.operation_id=o.id
WHERE o.state IN ('awaiting_approval','applying','verifying','interrupted') AND p.revision=o.current_revision`)
	if err != nil {
		return false, err
	}
	for _, p := range proposals {
		var proposal struct {
			Archive string `json:"archive_digest"`
		}
		raw, _ := p["body"].([]byte)
		if err := json.Unmarshal(raw, &proposal); err != nil {
			return false, err
		}
		if proposal.Archive == digest {
			return true, nil
		}
	}
	rows, err := m.S.DB.Query("SELECT manifest_json,prior_manifest_json FROM app WHERE id<>? AND state<>'purged'", appID)
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		for _, field := range []string{"manifest_json", "prior_manifest_json"} {
			if body := row.Str(field); body != "" {
				var manifest struct {
					Archive string `json:"archive_digest"`
				}
				if err := json.Unmarshal([]byte(body), &manifest); err != nil {
					return false, err
				}
				if manifest.Archive == digest {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

func (m *Manager) collectBuiltArchives(appID string, deleteData bool, inv *Inventory) error {
	row, err := m.S.DB.QueryRow("SELECT manifest_json,prior_manifest_json FROM app WHERE id=?", appID)
	if err != nil {
		return err
	}
	digests := map[string]bool{}
	for _, field := range []string{"manifest_json", "prior_manifest_json"} {
		if body := row.Str(field); body != "" {
			var manifest struct {
				Archive string `json:"archive_digest"`
			}
			if err := json.Unmarshal([]byte(body), &manifest); err != nil {
				return err
			}
			if manifest.Archive != "" {
				digests[manifest.Archive] = true
			}
		}
	}
	uses, err := m.S.DB.Query(`SELECT DISTINCT s.value FROM settings s JOIN operation o ON s.key='build.archive.use:'||o.id WHERE o.app_id=?`, appID)
	if err != nil {
		return err
	}
	for _, use := range uses {
		digests[use.Str("value")] = true
	}
	for digest := range digests {
		item, _, err := m.observeBuiltArchive(digest)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if !deleteData {
			item.Reason = "retained for exact reinstall or recovery"
			inv.Preserve = append(inv.Preserve, item)
			continue
		}
		if err != nil {
			item.Reason = err.Error()
			inv.Unresolved = append(inv.Unresolved, item)
			continue
		}
		referenced, err := m.builtArchiveReferenced(appID, digest)
		if err != nil {
			return err
		}
		if referenced {
			item.Reason = "another installation, approval or recovery record uses the archive"
			inv.Preserve = append(inv.Preserve, item)
			continue
		}
		inv.Remove = append(inv.Remove, item)
	}
	return nil
}
