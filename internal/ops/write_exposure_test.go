package ops

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
)

func TestOverlapsPriorDataChecksWritableBindsAndNamedVolumes(t *testing.T) {
	parent := t.TempDir()
	child := filepath.Join(parent, "child")
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(child, alias); err != nil {
		t.Fatal(err)
	}
	prior := &Runtime{Binds: []engine.Bind{{Source: parent, ReadOnly: true}}, Volumes: []engine.VolumeMount{{Name: "shared"}}}
	for _, tc := range []struct {
		name string
		rt   Runtime
		want bool
	}{
		{"child", Runtime{Binds: []engine.Bind{{Source: child}}}, true},
		{"symlink", Runtime{Binds: []engine.Bind{{Source: alias}}}, true},
		{"unknown identity", Runtime{Binds: []engine.Bind{{Source: filepath.Join(t.TempDir(), "missing")}}}, true},
		{"unrelated", Runtime{Binds: []engine.Bind{{Source: t.TempDir()}}}, false},
		{"readonly", Runtime{Binds: []engine.Bind{{Source: child, ReadOnly: true}}}, false},
		{"volume", Runtime{Volumes: []engine.VolumeMount{{Name: "shared"}}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := overlapsPriorData(prior, &tc.rt); got != tc.want {
				t.Fatalf("overlap = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestForeignWriterBlocksOverlappingBind(t *testing.T) {
	h := newHarness(t)
	app := h.installApp("incumbent")
	h.m.Wait()
	runtime := h.m.runtimeOf(app)
	peer := h.fe.Containers[runtime.ContainerID]
	peer.Mounts = append(peer.Mounts, map[string]any{
		"Type": "bind", "Source": h.inbox.Location, "Destination": "/foreign", "RW": true,
	})
	candidate := &Runtime{Binds: []engine.Bind{{Source: h.inbox.Location}}}
	signals, removals := h.fe.CallsWith("kill"), h.fe.CallsWith("rm")
	if err := h.m.checkWriterConflicts(t.Context(), app, candidate); err == nil {
		t.Fatal("same app's existing writer admitted")
	}
	peer.Labels = nil
	if err := h.m.checkWriterConflicts(t.Context(), "other", candidate); err == nil {
		t.Fatal("foreign writer admitted")
	}
	if !peer.Running || h.fe.CallsWith("kill") != signals || h.fe.CallsWith("rm") != removals {
		t.Fatal("writer admission tried to stop or remove a competitor")
	}
}

func TestApprovedDifferentAppCanShareExactWritableFolder(t *testing.T) {
	h := newHarness(t)
	app := h.installApp("incumbent")
	h.m.Wait()
	runtime := h.m.runtimeOf(app)
	peer := h.fe.Containers[runtime.ContainerID]
	for _, mount := range peer.Mounts {
		if mount["Source"] == h.inbox.Location {
			mount["RW"] = true
		}
	}
	if _, _, err := h.m.S.DB.Exec("UPDATE grant_ SET mode='read_write' WHERE subject=? AND resource_id=? AND state='committed'", app, h.inbox.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.m.S.DB.Exec(`INSERT INTO grant_(id,resource_id,subject,mode,scope,operation_id,state,created_at,updated_at)
VALUES('sharing-approval',?,'other','read_write','runtime','candidate','provisional','now','now')`, h.inbox.ID); err != nil {
		t.Fatal(err)
	}
	candidate := &Runtime{OperationID: "candidate", Binds: []engine.Bind{{Source: h.inbox.Location}}}
	if err := h.m.checkWriterConflicts(t.Context(), "other", candidate); err != nil {
		t.Fatalf("explicit shared grant was refused: %v", err)
	}
	if _, _, err := h.m.S.DB.Exec("UPDATE grant_ SET state='revoked' WHERE id='sharing-approval'"); err != nil {
		t.Fatal(err)
	}
	if err := h.m.checkWriterConflicts(t.Context(), "other", candidate); err == nil {
		t.Fatal("a revoked grant admitted a concurrent writer")
	}
}
