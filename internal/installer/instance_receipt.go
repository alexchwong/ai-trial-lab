package installer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
)

const instanceReceiptPrefix = "openclaw.runtime:"

type instanceReceipt struct {
	Engine, Container, Operation, Image, ImageID, VolumeIdentity string
}

func (a *Adapter) expectedInstanceVolume(inst Instance) (string, bool, error) {
	if a.E.LocalFiles == nil {
		return "", false, nil
	}
	raw, _, err := a.E.LocalFiles.GetSetting(instanceReceiptPrefix + inst.Name)
	if err != nil {
		return "", false, err
	}
	if raw != "" {
		var receipt instanceReceipt
		if json.Unmarshal([]byte(raw), &receipt) != nil || receipt.VolumeIdentity == "" {
			return "", false, errors.New("recorded OpenClaw state identity is incomplete")
		}
		return receipt.VolumeIdentity, true, nil
	}
	var setting string
	switch inst.Name {
	case Installer:
		setting = "bootstrap"
	case PrivateInstaller:
		setting = "instance.privinstaller.route"
	case Personal:
		setting = "instance.personal.created"
	}
	if setting == "" {
		return "", false, nil
	}
	legacy, _, err := a.E.LocalFiles.GetSetting(setting)
	return "", legacy != "", err
}

func (a *Adapter) recordInstance(ctx context.Context, inst Instance, id string, v engine.VolumeInfo) error {
	if a.E.LocalFiles == nil {
		return nil
	}
	selected, err := a.E.ID(ctx)
	if err != nil {
		return fmt.Errorf("%w: OpenClaw engine identity could not be recorded", engine.ErrOwnershipJournal)
	}
	c, err := a.Observe(ctx, inst)
	if err != nil || c.ID != id {
		return fmt.Errorf("%w: OpenClaw runtime identity could not be recorded", engine.ErrOwnershipJournal)
	}
	data, err := json.Marshal(instanceReceipt{selected, id, c.Labels[engine.LabelOperation], c.ImageRef, c.ImageID, v.Identity()})
	if err == nil {
		err = a.E.LocalFiles.SetSetting(instanceReceiptPrefix+inst.Name, string(data), -1)
	}
	if err != nil {
		return fmt.Errorf("%w: OpenClaw runtime receipt could not be saved", engine.ErrOwnershipJournal)
	}
	return nil
}

// ObserveRecordedInstance corroborates a historical OpenClaw instance and its
// exact exclusive state volume on the selected engine without replacing either.
func (a *Adapter) ObserveRecordedInstance(ctx context.Context, inst Instance) (*engine.Container, engine.VolumeInfo, error) {
	var volume engine.VolumeInfo
	if a.E.LocalFiles == nil {
		return nil, volume, errors.New("instance metadata is unavailable")
	}
	raw, _, err := a.E.LocalFiles.GetSetting(instanceReceiptPrefix + inst.Name)
	if err != nil {
		return nil, volume, err
	}
	if raw == "" {
		if _, err := a.E.ContainerState(ctx, inst.Container); errors.Is(err, engine.ErrNotFound) {
			return nil, volume, err
		}
		return nil, volume, errors.New("instance has no historical runtime receipt")
	}
	var receipt instanceReceipt
	if json.Unmarshal([]byte(raw), &receipt) != nil || receipt.Operation == "" || receipt.ImageID == "" || receipt.VolumeIdentity == "" {
		return nil, volume, errors.New("instance runtime receipt is incomplete")
	}
	selected, err := a.E.ID(ctx)
	if err != nil || selected != receipt.Engine {
		return nil, volume, errors.New("the selected engine differs from the saved instance receipt")
	}
	c, err := a.ObserveImage(ctx, inst, receipt.Image)
	if err != nil || c.ID != receipt.Container || c.ImageID != receipt.ImageID || c.Labels[engine.LabelOperation] != receipt.Operation {
		return nil, volume, errors.New("the observed gateway differs from the saved instance receipt")
	}
	volume, err = a.E.InspectVolume(ctx, inst.Volume)
	if err != nil || volume.Name != inst.Volume || volume.Identity() != receipt.VolumeIdentity ||
		volume.Labels[engine.LabelCreated] == "" || !hasInstanceLabels(volume.Labels, inst) {
		return nil, volume, errors.New("the observed volume differs from the saved instance receipt")
	}
	users, _, err := a.E.R.Run(ctx, nil, "ps", "-aq", "--no-trunc", "--filter", "volume="+inst.Volume)
	if err != nil || strings.TrimSpace(string(users)) != receipt.Container {
		return nil, volume, errors.New("the instance has an unverified state-volume attachment")
	}
	return c, volume, nil
}
