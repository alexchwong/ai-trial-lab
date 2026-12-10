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
