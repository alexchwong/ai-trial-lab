package engine

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// LabOwnerVolume is reserved for the lab ownership claim. It is never an
// application mount or a target for ordinary volume cleanup.
const LabOwnerVolume = "atl_lab_owner"

const (
	labelLabID      = "atl.lab"
	labelClaimToken = "atl.claim"
	labelClaimRoot  = "atl.root"
)

var engineIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_:-]+$`)

func (e Engine) ID(ctx context.Context) (string, error) {
	out, _, err := e.R.Run(ctx, nil, "info", "--format", "{{.ID}}")
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(out))
	if !engineIDPattern.MatchString(id) {
		return "", errors.New("engine did not report one valid identity")
	}
	return id, nil
}

// VerifyLabClaim compares the marker's root, lab and secret token as well as
// its volume driver. The creation timestamp is observational evidence only.
func (e Engine) VerifyLabClaim(ctx context.Context, lab, token, root string) (VolumeInfo, error) {
	marker, err := e.InspectVolume(ctx, LabOwnerVolume)
	if err != nil {
		return VolumeInfo{}, err
	}
	if lab == "" || token == "" || root == "" || marker.Name != LabOwnerVolume ||
		marker.Driver != "local" || marker.Scope != "local" || len(marker.Options) != 0 ||
		marker.Labels[labelLabID] != lab || marker.Labels[labelClaimRoot] != root ||
		subtle.ConstantTimeCompare([]byte(marker.Labels[labelClaimToken]), []byte(token)) != 1 {
		return VolumeInfo{}, errors.New("lab_engine_conflict: existing marker does not match this lab")
	}
	// Never expose the claim token through the returned diagnostic record.
	delete(marker.Labels, labelClaimToken)
	return marker, nil
}

// CreateLabClaim can only be used after durable identity and intent. Docker
// may accept a create of an existing name, so the returned name is not proof.
func (e Engine) CreateLabClaim(ctx context.Context, expectedEngine, lab, token, root string) (VolumeInfo, error) {
	id, err := e.ID(ctx)
	if err != nil || id != expectedEngine {
		return VolumeInfo{}, errors.New("lab_engine_conflict: engine identity changed before claim creation")
	}
	if lab == "" || token == "" || root == "" {
		return VolumeInfo{}, errors.New("incomplete lab claim identity")
	}
	if _, _, err := e.R.Run(ctx, nil, "volume", "create", "--driver", "local",
		"--label", labelLabID+"="+lab, "--label", labelClaimToken+"="+token,
		"--label", labelClaimRoot+"="+root, LabOwnerVolume); err != nil {
		// Docker errors may echo arguments. The preceding intent and actual
		// engine state are the recovery evidence, not the command text.
		return VolumeInfo{}, errors.New("lab claim creation outcome is unknown")
	}
	marker, err := e.VerifyLabClaim(ctx, lab, token, root)
	if err != nil {
		return VolumeInfo{}, err
	}
	id, err = e.ID(ctx)
	if err != nil || id != expectedEngine {
		return VolumeInfo{}, errors.New("lab_engine_conflict: engine identity changed after claim creation")
	}
	return marker, nil
}

// RemoveLabClaim removes only the last, independently verified marker after
// the caller has committed retirement and its exact removal intent.
func (e Engine) RemoveLabClaim(ctx context.Context, expectedEngine, lab, token, root, createdAt string) error {
	id, err := e.ID(ctx)
	if err != nil || id != expectedEngine {
		return errors.New("lab engine changed before marker retirement")
	}
	observed, err := e.VerifyLabClaim(ctx, lab, token, root)
	if err != nil || observed.CreatedAt != createdAt {
		return errors.New("recorded lab marker could not be verified for retirement")
	}
	users, _, err := e.R.Run(ctx, nil, "ps", "-aq", "--no-trunc", "--filter", "volume="+LabOwnerVolume)
	if err != nil || strings.TrimSpace(string(users)) != "" {
		return errors.New("lab marker attachments could not be verified absent")
	}
	_, _, removeErr := e.R.Run(ctx, nil, "volume", "rm", LabOwnerVolume)
	if _, err := e.InspectVolume(ctx, LabOwnerVolume); !errors.Is(err, ErrNotFound) {
		return errors.Join(removeErr, errors.New("marker removal could not be observed"))
	}
	if id, err := e.ID(ctx); err != nil || id != expectedEngine {
		return errors.New("lab engine changed while observing marker retirement")
	}
	return nil
}

// RequireUnclaimedEngine checks for legacy ATL resources before a fresh lab
// attempts to claim. Reconnect and legacy adoption have a separate authority.
func (e Engine) RequireUnclaimedEngine(ctx context.Context) error {
	managed, err := e.ListContainers(ctx, map[string]string{LabelManaged: "true"})
	if err != nil {
		return fmt.Errorf("inspect existing managed containers: %w", err)
	}
	if len(managed) > 0 {
		return errors.New("lab_engine_conflict: pre-existing ATL containers require reconciliation")
	}
	for _, query := range []struct {
		args   []string
		prefix string
	}{
		{[]string{"ps", "-a", "--format", "{{.Names}}"}, "atl_"},
		{[]string{"network", "ls", "--format", "{{.Name}}"}, "atl_"},
		{[]string{"volume", "ls", "--format", "{{.Name}}"}, "atl_"},
		{[]string{"image", "ls", "--all", "--format", "{{.Repository}}"}, "atl/"},
	} {
		out, _, err := e.R.Run(ctx, nil, query.args...)
		if err != nil {
			return fmt.Errorf("inspect existing %s: %w", query.args[0], err)
		}
		for _, entry := range strings.Fields(string(out)) {
			if strings.HasPrefix(entry, query.prefix) {
				return errors.New("lab_engine_conflict: pre-existing ATL resources require reconciliation")
			}
		}
	}
	return nil
}
