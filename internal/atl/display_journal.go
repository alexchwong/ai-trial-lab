package atl

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
)

const displayJournalPrefix = "display.writer:"

func (l *Lab) recordedDisplayProfile(appID, name string) (string, error) {
	raw, _, err := l.S.GetSetting("display.profiles:" + appID)
	if err != nil {
		return "", err
	}
	var profiles []engine.VolumeMount
	if err := json.Unmarshal([]byte(raw), &profiles); err != nil {
		return "", err
	}
	for _, profile := range profiles {
		if profile.Name == name && profile.Identity != "" {
			return profile.Identity, nil
		}
	}
	return "", errors.New("the display profile has no recorded identity")
}

type displayWriter struct {
	EngineID  string        `json:"engine_id"`
	Claim     string        `json:"claim"`
	Container string        `json:"container_id,omitempty"`
	Boundary  engine.Expect `json:"boundary"`
	Stopping  bool          `json:"stopping,omitempty"`
}

func (l *Lab) readDisplayWriter(appID string) (displayWriter, int64, error) {
	raw, rev, err := l.S.GetSetting(displayJournalPrefix + appID)
	if err != nil || raw == "" {
		return displayWriter{}, rev, err
	}
	var writer displayWriter
	if err := json.Unmarshal([]byte(raw), &writer); err != nil {
		return displayWriter{}, rev, err
	}
	if writer.EngineID == "" || writer.Claim == "" || writer.Boundary.ImageID == "" || len(writer.Boundary.Volumes) != 1 ||
		len(writer.Boundary.Networks) != 1 || writer.Boundary.Networks[0] != sandbox.AppNetwork(appID) {
		return displayWriter{}, rev, errors.New("recorded display writer is incomplete")
	}
	return writer, rev, nil
}

func (l *Lab) saveDisplayWriter(appID string, rev int64, writer displayWriter) error {
	body, err := json.Marshal(writer)
	if err != nil {
		return err
	}
	return l.S.SetSetting(displayJournalPrefix+appID, string(body), rev)
}

func (w displayWriter) matches(c *engine.Container, appID string) bool {
	return ownsDisplay(c, appID) && c.Name == sandbox.ContainerName(appID, "display") &&
		c.Labels[engine.LabelCreated] == w.Claim && (w.Container == "" || w.Container == c.ID) &&
		len(engine.Verify(*c, w.Boundary)) == 0
}

func (l *Lab) verifyDisplayProfile(ctx context.Context, writer displayWriter) bool {
	expected := writer.Boundary.Volumes[0]
	observed, err := l.Eng.InspectVolume(ctx, expected.Name)
	return err == nil && expected.Identity != "" && expected.Identity == observed.Identity()
}

// recoverDisplayWriter accepts an exact launch receipt or a matching recorded
// creation claim on the same daemon. A stop intent may already have dispatched
// a signal, so recovery only observes that writer and never signals it again.
func (l *Lab) recoverDisplayWriter(ctx context.Context, appID string) error {
	writer, rev, err := l.readDisplayWriter(appID)
	if err != nil || writer.Claim == "" {
		return err
	}
	id, err := l.Eng.ID(ctx)
	if err != nil || id != writer.EngineID {
		return errors.New("display writer engine could not be verified")
	}
	locator := writer.Container
	if locator == "" {
		locator = sandbox.ContainerName(appID, "display")
	}
	c, err := l.Eng.ContainerState(ctx, locator)
	if errors.Is(err, engine.ErrNotFound) && writer.Container != "" {
		return l.S.SetSetting(displayJournalPrefix+appID, "", rev)
	}
	if err != nil || !writer.matches(c, appID) {
		return errors.New("display writer creation or identity could not be confirmed")
	}
	if writer.Container == "" {
		writer.Container = c.ID
		if err := l.saveDisplayWriter(appID, rev, writer); err != nil {
			return err
		}
	}
	d := &display{AppID: appID, Container: c.ID, boundary: writer.Boundary, claim: writer.Claim}
	return l.cleanupDisplay(ctx, d, !writer.Stopping)
}

func (l *Lab) recoverDisplayWriters(ctx context.Context) []string {
	rows, err := l.S.DB.Query("SELECT key FROM settings WHERE key LIKE 'display.writer:%' AND value <> '' ORDER BY key")
	if err != nil {
		return []string{"previous display browser records could not be read"}
	}
	var notes []string
	for _, row := range rows {
		appID := row.Str("key")[len(displayJournalPrefix):]
		if err := l.recoverDisplayWriter(ctx, appID); err != nil {
			notes = append(notes, "display browser for "+appID+" was preserved because its stop could not be verified")
		}
	}
	return notes
}
