package engine

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
)

// ImageArchive verifies the metadata of a single tagless Docker archive.
// The caller keeps custody of file through inspection and import.
func ImageArchive(file *os.File, platform string) (string, string, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", "", err
	}
	hash := sha256.New()
	contents := io.TeeReader(file, hash)
	tr := tar.NewReader(contents)
	metadata := map[string][]byte{}
	files := map[string]bool{}
	var metadataBytes int64
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", "", err
		}
		name := strings.TrimSuffix(h.Name, "/")
		if name == "" || path.Clean(name) != name || path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") || files[name] || len(files) >= 8192 {
			return "", "", errors.New("invalid or duplicate entry in the image archive")
		}
		files[name] = true
		if h.Typeflag == tar.TypeDir {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return "", "", errors.New("image archive contains a non-regular entry")
		}
		if name == "repositories" {
			return "", "", errors.New("image archive carries legacy repository names")
		}
		if name == "manifest.json" || name == "index.json" || (h.Size <= 1<<20 && (strings.HasSuffix(name, ".json") || strings.HasPrefix(name, "blobs/sha256/"))) {
			metadataBytes += h.Size
			if h.Size > 1<<20 || metadataBytes > 32<<20 {
				return "", "", errors.New("image archive metadata exceeds its byte limit")
			}
			body, err := io.ReadAll(tr)
			if err != nil {
				return "", "", err
			}
			metadata[name] = body
		}
	}
	if _, err := io.Copy(io.Discard, contents); err != nil {
		return "", "", err
	}
	var manifest []struct {
		Config   string
		RepoTags []string
		Layers   []string
	}
	if err := json.Unmarshal(metadata["manifest.json"], &manifest); err != nil ||
		len(manifest) != 1 || len(manifest[0].RepoTags) != 0 {
		return "", "", errors.New("image archive must contain one tagless Docker manifest")
	}
	entry := manifest[0]
	config := metadata[entry.Config]
	configDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(config))
	var cfg struct{ OS, Architecture string }
	if err := json.Unmarshal(config, &cfg); err != nil || cfg.OS+"/"+cfg.Architecture != platform {
		return "", "", errors.New("image archive configuration has the wrong platform")
	}
	for _, layer := range entry.Layers {
		if !files[layer] {
			return "", "", errors.New("image archive is missing a referenced layer")
		}
	}
	if raw := metadata["index.json"]; len(raw) != 0 {
		var index struct {
			Manifests []struct {
				Digest      string
				Annotations map[string]string
			}
		}
		if err := json.Unmarshal(raw, &index); err != nil || len(index.Manifests) != 1 ||
			index.Manifests[0].Annotations["org.opencontainers.image.ref.name"] != "" ||
			index.Manifests[0].Annotations["io.containerd.image.name"] != "" {
			return "", "", errors.New("image archive must contain one untagged OCI manifest")
		}
		digest := index.Manifests[0].Digest
		blob := metadata["blobs/sha256/"+strings.TrimPrefix(digest, "sha256:")]
		var oci struct{ Config struct{ Digest string } }
		if digest != fmt.Sprintf("sha256:%x", sha256.Sum256(blob)) ||
			json.Unmarshal(blob, &oci) != nil || oci.Config.Digest != configDigest {
			return "", "", errors.New("OCI and Docker image archive identities differ")
		}
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), configDigest, nil
}

// ImportImageArchive loads an exact immutable image from a verified tagless
// archive staged under the supervisor's protected root.
func (e Engine) ImportImageArchive(ctx context.Context, path, id string) error {
	current, _, err := e.ImageInfo(ctx, id)
	if err == nil {
		if current != id {
			return errors.New("cached image identity differs from the approved configuration")
		}
		return e.RecordExistingImage(ctx, id, id)
	}
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	var receipt ObjectPlanReceipt
	if e.Ownership != nil {
		receipt, err = e.recordImageUse(ctx, id, "")
		if err != nil {
			return fmt.Errorf("%w: %v", ErrOwnershipJournal, err)
		}
	}
	if _, _, err := e.R.Run(ctx, nil, "load", "--quiet", "--input", path); err != nil {
		return err
	}
	current, _, err = e.ImageInfo(ctx, id)
	if err != nil || current != id {
		return errors.New("the imported image did not match its approved configuration ID")
	}
	return e.observeOwned(ctx, receipt, id)
}
