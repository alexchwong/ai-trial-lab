package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/alexchwong/ai-trial-lab/internal/atl"
	"github.com/alexchwong/ai-trial-lab/internal/config"
	"github.com/alexchwong/ai-trial-lab/internal/release"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

type preflightReport struct {
	Schema         string           `json:"schema"`
	Build          release.Identity `json:"build"`
	MetadataRoot   string           `json:"metadata_root"`
	DataRoot       string           `json:"data_root"`
	Database       string           `json:"database"`
	InstanceLock   string           `json:"instance_lock"`
	MetadataSchema *int             `json:"metadata_schema,omitempty"`
}

func preflight() error {
	report, err := inspectPreflight()
	if err != nil {
		return err
	}
	if len(os.Args) > 2 {
		if len(os.Args) != 3 || os.Args[2] != "--check-metadata" {
			return errors.New("invalid preflight option")
		}
		version, err := store.MetadataSchema(report.Database)
		if err != nil {
			return err
		}
		if version != 0 && version != store.PriorSafetySchema && version != store.SchemaVersion {
			return errors.New("the candidate cannot open the existing lab metadata")
		}
		if version == 0 {
			if _, err := os.Lstat(report.Database); !errors.Is(err, os.ErrNotExist) {
				return errors.New("the existing lab metadata has no supported schema")
			}
		}
		report.MetadataSchema = &version
	}
	return json.NewEncoder(os.Stdout).Encode(report)
}

func inspectPreflight() (preflightReport, error) {
	build, err := atl.LocalBuildIdentity()
	if err != nil {
		return preflightReport{}, err
	}
	paths, err := config.Resolve()
	if err != nil {
		return preflightReport{}, err
	}
	report := preflightReport{Schema: "ailab.preflight/1", Build: build}
	for _, pair := range []struct {
		source string
		target *string
	}{
		{paths.Config, &report.MetadataRoot},
		{paths.Data, &report.DataRoot},
		{paths.DB, &report.Database},
		{paths.InstanceLockPath(), &report.InstanceLock},
	} {
		*pair.target, err = canonicalPath(pair.source)
		if err != nil {
			return preflightReport{}, err
		}
	}
	return report, nil
}

// canonicalPath resolves existing ancestors and appends any missing suffix.
// A dangling symlink is an error and never creates a directory or file.
func canonicalPath(name string) (string, error) {
	abs, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	if _, err := os.Lstat(abs); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return "", err
		}
		return filepath.EvalSymlinks(abs)
	}
	parent, err := canonicalPath(filepath.Dir(abs))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(abs)), nil
}
