package atl

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/release"
)

// LocalBuildIdentity verifies the native Linux extraction before startup or
// reconnect. The flat Windows installation keeps its existing admission
// behavior until its generation activation work is enabled.
func LocalBuildIdentity() (release.Identity, error) {
	identity := release.Identity{Version: Version, Commit: SourceSHA, Target: PackageTarget, Disposition: SafetyDisposition}
	if SafetyDisposition == "safety_rollout_candidate" {
		identity.Kind = SafetyCandidateKind
		if identity.Kind != "dev" && identity.Kind != "candidate" {
			return release.Identity{}, errors.New("invalid native lifecycle candidate kind")
		}
	}
	if SafetyDisposition == "" {
		identity.Target = runtime.GOOS + "-" + runtime.GOARCH
		identity.Disposition = "source_dev"
		return identity, nil
	}
	if SafetyDisposition != "safety_test_only" && SafetyDisposition != "safety_rollout_candidate" {
		return release.Identity{}, errors.New("package_integrity_failed: unsupported safety disposition for this build")
	}
	windows := strings.HasPrefix(PackageTarget, "windows-")
	if !windows && !strings.HasPrefix(PackageTarget, "linux-") {
		if SafetyDisposition != "safety_test_only" {
			return release.Identity{}, errors.New("package_integrity_failed: this platform has no approved lifecycle rollout path")
		}
		if (&Lab{}).candidateIdentity("")["manifest_safety_disposition"] != SafetyDisposition {
			return release.Identity{}, errors.New("package_integrity_failed: package safety disposition does not match the compiled supervisor")
		}
		return identity, nil
	}
	if PackageTarget != runtime.GOOS+"-"+runtime.GOARCH && !(runtime.GOOS == "linux" && PackageTarget == "windows-"+runtime.GOARCH) {
		return release.Identity{}, errors.New("package_integrity_failed: compiled supervisor target does not match the package target")
	}
	exe, err := os.Executable()
	if err != nil {
		return release.Identity{}, err
	}
	running, err := os.Stat("/proc/self/exe")
	if err != nil {
		return release.Identity{}, fmt.Errorf("package_integrity_failed: observe executing file: %w", err)
	}
	selected, err := os.Stat(exe)
	if err != nil || !os.SameFile(running, selected) {
		return release.Identity{}, errors.New("package_integrity_failed: executable path differs from the running file")
	}
	var verified release.Identity
	if windows {
		real, resolveErr := filepath.EvalSymlinks(exe)
		if resolveErr != nil || filepath.Base(real) != "ailab" || filepath.Base(filepath.Dir(real)) != "linux" {
			return release.Identity{}, errors.New("package_integrity_failed: use a complete Windows generation installed by the launcher")
		}
		verified, err = release.VerifyWindows(filepath.Join(filepath.Dir(filepath.Dir(real)), "Start AI Lab.exe"), identity)
	} else {
		verified, err = release.VerifyNativeLinux(exe, identity)
	}
	if err != nil {
		return release.Identity{}, fmt.Errorf("package_integrity_failed: %w", err)
	}
	selectedAfter, err := os.Stat(exe)
	if err != nil || !os.SameFile(running, selectedAfter) {
		return release.Identity{}, errors.New("package_integrity_failed: executable changed during package verification")
	}
	return verified, nil
}

// ControlIdentity retains the two-field source and flat-package protocol.
// Native Linux packages bind the control handshake to their manifest digest.
func ControlIdentity(manifestDigest string) string {
	identity := Version + " " + SourceSHA
	if manifestDigest != "" {
		identity += " " + manifestDigest
	}
	return identity
}
