package ops

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
)

// checkWriterConflicts runs under resMu immediately before Docker create or
// start. This serializes ATL writers, including a create that can populate a
// volume. It cannot lock other software that can write the same host folder.
func (m *Manager) checkWriterConflicts(ctx context.Context, appID string, rt *Runtime) error {
	if len(rt.Binds) == 0 && len(rt.Volumes) == 0 {
		return nil
	}
	ids, err := m.E.ListContainers(ctx, nil)
	if err != nil {
		return fmt.Errorf("writer inventory unavailable: %w", err)
	}
	if len(ids) == 0 {
		return nil
	}
	cs, err := m.E.Inspect(ctx, ids...)
	if err != nil {
		return fmt.Errorf("writer inventory could not be verified: %w", err)
	}
	pending := make(map[string]bool, len(ids))
	for _, id := range ids {
		pending[id] = true
	}
	for _, c := range cs {
		if !pending[c.ID] {
			return fmt.Errorf("writer inventory contained an unexpected or duplicated container identity")
		}
		delete(pending, c.ID)
		if c.ID == rt.ContainerID || !c.Running && (c.State == "created" || c.State == "exited" || c.State == "dead") {
			continue
		}
		for _, mount := range c.Mounts {
			for _, volume := range rt.Volumes {
				if mount.Type == "volume" && mount.Name == volume.Name && (mount.RW || !volume.ReadOnly) {
					return errf(409, "writer_conflict", true, "another container may be using volume %s", volume.Name)
				}
			}
			for _, bind := range rt.Binds {
				if mount.Type == "bind" && (mount.RW || !bind.ReadOnly) && possibleBindOverlap(bind.Source, mount.Source) &&
					!m.explicitlySharedBind(appID, rt, bind, c, mount) {
					return errf(409, "writer_conflict", true, "another container may be writing to an overlapping folder")
				}
			}
		}
	}
	if len(pending) > 0 {
		return fmt.Errorf("writer inventory is incomplete")
	}
	return nil
}

func (m *Manager) explicitlySharedBind(appID string, candidate *Runtime, bind engine.Bind, peer engine.Container, mount engine.Mount) bool {
	peerApp := peer.Labels[engine.LabelApp]
	if peerApp == "" || peerApp == appID || filepath.Clean(bind.Source) != filepath.Clean(mount.Source) {
		return false
	}
	current := m.runtimeOf(peerApp)
	if current == nil || !matchesRuntime(&peer, peerApp, current) {
		return false
	}
	ours, err := m.Reg.Grants(appID, "", "provisional", "committed")
	if err != nil {
		return false
	}
	theirs, err := m.Reg.Grants(peerApp, "", "committed")
	if err != nil {
		return false
	}
	for _, g := range ours {
		if g.Scope != "runtime" || (!bind.ReadOnly && g.Mode != "read_write") ||
			(g.State == "provisional" && g.OperationID != candidate.OperationID) ||
			(g.State == "committed" && (candidate.ContainerID == "" || g.RuntimeIdentity != candidate.ContainerID)) {
			continue
		}
		folder, err := m.Reg.Get(g.ResourceID)
		if err != nil || folder.Kind != "folder" || filepath.Clean(folder.Location) != filepath.Clean(bind.Source) {
			continue
		}
		for _, other := range theirs {
			if other.ResourceID == folder.ID && other.Scope == "runtime" && other.RuntimeIdentity == peer.ID &&
				(!mount.RW || other.Mode == "read_write") {
				return true
			}
		}
	}
	return false
}
