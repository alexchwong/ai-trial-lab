package engine

import (
	"context"
	"errors"
	"slices"
	"testing"
)

type imageStoreFixture struct {
	store    string
	expected string
	loaded   bool
}

func (f *imageStoreFixture) Run(_ context.Context, _ []byte, args ...string) ([]byte, []byte, error) {
	switch {
	case slices.Equal(args, []string{"info", "--format", "{{json .DriverStatus}}"}):
		return []byte(f.store), nil, nil
	case len(args) == 5 && slices.Equal(args[:2], []string{"image", "inspect"}):
		if f.loaded && args[4] == f.expected {
			return []byte(f.expected + "|123"), nil, nil
		}
		return nil, nil, errors.New("no such image")
	case slices.Equal(args, []string{"load", "--quiet", "--input", "/protected/archive.tar"}):
		f.loaded = true
		return nil, nil, nil
	default:
		return nil, nil, errors.New("unexpected engine request")
	}
}

func TestTaglessImportUsesTheImmutableIDOfTheSelectedImageStore(t *testing.T) {
	image := ArchiveImage{ConfigID: "config", ManifestID: "manifest"}
	for _, fixture := range []imageStoreFixture{
		{store: "null", expected: image.ConfigID},
		{store: `[["driver-type","io.containerd.snapshotter.v1"]]`, expected: image.ManifestID},
	} {
		e := Engine{R: &fixture}
		id, err := e.ImportImageArchive(t.Context(), "/protected/archive.tar", image)
		if err != nil || id != fixture.expected || !fixture.loaded {
			t.Errorf("store %s: observed %q, error %v", fixture.store, id, err)
		}
	}
}

func TestWorkerShapeAcceptsDockerCapabilityNamesAndConsumedSystemPaths(t *testing.T) {
	c := Container{
		Labels:   map[string]string{LabelApp: "build_test", LabelOperation: "test", LabelRole: BuildWorkerRole},
		ImageRef: BuildWorkerImage("arm64"),
		User:     "1000:1000", NetworkMode: "atl_app_build_test", Networks: []string{"atl_app_build_test"},
		Entrypoint: []string{"rootlesskit", "buildkitd"}, Command: []string{"--oci-worker-snapshotter=native"},
		SecurityOpt: []string{"seccomp=unconfined", "apparmor=unconfined"},
		CapDrop:     []string{"ALL"}, MemoryBytes: 4 << 30, NanoCPUs: 2_000_000_000, PidsLimit: 256,
		boundedLogs: true,
	}
	c.Mounts = append(c.Mounts, Mount{Type: "volume", Destination: BuildWorkerState, RW: true})
	for _, name := range workerCapabilities {
		c.CapAdd = append(c.CapAdd, "CAP_"+name)
	}
	native, err := ObservedContainerOwnership(c)
	if err != nil || !MatchEstablishedContainerOwnership(c, native) {
		t.Fatalf("the native worker no longer matches its ownership record: %v", err)
	}
	c.Command = []string{"--oci-worker-snapshotter=overlayfs"}
	overlay, err := ObservedContainerOwnership(c)
	if err != nil || !MatchEstablishedContainerOwnership(c, overlay) || MatchEstablishedContainerOwnership(c, native) {
		t.Fatalf("the OverlayFS profile must have a distinct ownership identity: %v", err)
	}
	c.Command = []string{"--oci-worker-snapshotter=fuse-overlayfs"}
	if _, err := ObservedContainerOwnership(c); err == nil {
		t.Fatal("the worker accepted an unapproved snapshotter")
	}
	c.Command = []string{"--oci-worker-snapshotter=overlayfs"}
	c.CapAdd = append(c.CapAdd, "CAP_SYS_ADMIN")
	if _, err := verifyWorkerShape(c); err == nil {
		t.Fatal("worker profile accepted an extra capability")
	}
}
