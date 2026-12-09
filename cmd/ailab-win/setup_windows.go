package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"github.com/alexchwong/ai-trial-lab/internal/release"
)

type setupOptions struct {
	unattended bool
	prepare    bool
	engine     string
	distro     string
	resultFile string
}

func parseSetup(args []string) (setupOptions, error) {
	var opt setupOptions
	if len(args) == 0 {
		return opt, nil
	}
	seen := make(map[string]bool)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if seen[arg] {
			return opt, errors.New("duplicate setup option")
		}
		seen[arg] = true
		switch arg {
		case "--unattended":
			opt.unattended = true
		case "--prepare-only":
			opt.prepare = true
		case "--engine", "--distro", "--result-file":
			if i+1 == len(args) || strings.HasPrefix(args[i+1], "--") || args[i+1] == "" {
				return opt, errors.New("missing setup option value")
			}
			i++
			switch arg {
			case "--engine":
				opt.engine = args[i]
			case "--distro":
				opt.distro = args[i]
			case "--result-file":
				opt.resultFile = args[i]
			}
		default:
			return opt, errors.New("unknown setup option")
		}
	}
	if !opt.unattended || opt.resultFile == "" ||
		(opt.engine != "" && opt.engine != "dedicated" && opt.engine != "existing") ||
		(opt.engine == "existing") != (opt.distro != "") ||
		strings.ContainsAny(opt.distro, "\r\n\x00") {
		return opt, errors.New("expected --unattended, --result-file, and an optional dedicated or existing distro selection")
	}
	return opt, nil
}

func (o setupOptions) selection() string {
	if o.engine == "existing" {
		return "existing:" + o.distro
	}
	return o.engine
}

type setupResult struct {
	Schema             string `json:"schema"`
	Attempt            string `json:"attempt_id"`
	Status             string `json:"status"`
	Stage              string `json:"stage"`
	Code               string `json:"code"`
	Commit             string `json:"source_commit,omitempty"`
	Manifest           string `json:"manifest_sha256,omitempty"`
	Route              string `json:"route,omitempty"`
	Distro             string `json:"distro,omitempty"`
	User               string `json:"supervisor_user,omitempty"`
	Disposition        string `json:"disposition,omitempty"`
	SupervisorIdentity string `json:"supervisor_identity,omitempty"`
}

type setupReport struct {
	path   string
	result setupResult
	sent   bool
}

func newSetupReport(path string) (*setupReport, error) {
	if err := validateResultPath(path); err != nil {
		return nil, err
	}
	// Reserve a same-directory temporary file to check that the caller's
	// destination is writable before provisioning. Publication rechecks it.
	f, err := os.CreateTemp(filepath.Dir(path), ".atl-setup-")
	if err != nil {
		return nil, err
	}
	if err := errors.Join(f.Close(), os.Remove(f.Name())); err != nil {
		return nil, err
	}
	return &setupReport{path: path, result: setupResult{
		Schema: "atl.windows.setup/1", Attempt: rand.Text(), Stage: "verify_package",
	}}, nil
}

func validateResultPath(path string) error {
	volume := filepath.VolumeName(path)
	if !filepath.IsAbs(path) || len(volume) != 2 || volume[1] != ':' ||
		filepath.Clean(path) != path || strings.ContainsAny(path[len(volume):], ":*?<>|") {
		return errors.New("result_file_invalid: use an absolute local file path")
	}
	for _, part := range strings.FieldsFunc(path[len(volume):], func(r rune) bool { return r == '/' || r == '\\' }) {
		if strings.TrimRight(part, " .") != part || !filepath.IsLocal(part) {
			return errors.New("result_file_invalid: unsafe Windows result path component")
		}
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return errors.New("result_file_invalid: the result filename must be new and accessible")
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		name, err := syscall.UTF16PtrFromString(dir)
		if err != nil {
			return err
		}
		attr, err := syscall.GetFileAttributes(name)
		if err != nil || attr&syscall.FILE_ATTRIBUTE_DIRECTORY == 0 || attr&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return errors.New("result_file_invalid: use an existing directory without reparse points")
		}
		if filepath.Dir(dir) == dir {
			return nil
		}
	}
}

func (r *setupReport) publish(status, code string) error {
	if r == nil {
		return nil
	}
	r.result.Status, r.result.Code = status, code
	if err := validateResultPath(r.path); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(r.path), ".atl-setup-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	writeErr := json.NewEncoder(f).Encode(r.result)
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := validateResultPath(r.path); err != nil {
		return err
	}
	from, err := syscall.UTF16PtrFromString(f.Name())
	if err != nil {
		return err
	}
	to, err := syscall.UTF16PtrFromString(r.path)
	if err != nil {
		return err
	}
	const writeThrough = 8
	ok, _, moveErr := pMoveFileEx.Call(uintptr(unsafe.Pointer(from)), uintptr(unsafe.Pointer(to)), writeThrough)
	if ok == 0 {
		return fmt.Errorf("could not publish the setup result: %w", moveErr)
	}
	r.sent = true
	return nil
}

func (r *setupReport) ready(st *state, g generation, launch release.WindowsLaunch, disposition string) error {
	if r != nil && packageBuild.Disposition != "safety_rollout_candidate" {
		return errors.New("metadata_unsupported: this package cannot establish a current-schema installation")
	}
	if packageBuild.Disposition == "safety_rollout_candidate" && launch.Admission != "established" {
		switch launch.Admission {
		case "retired_lab", "metadata_unsupported", "lab_engine_conflict", "engine_unavailable":
			return fmt.Errorf("%s: open AI Trial Lab to inspect the preserved installation", launch.Admission)
		default:
			return errors.New("lab_engine_conflict: the supervisor has not verified the lab claim")
		}
	}
	if err := saveGenerationReady(st, g); err != nil {
		return err
	}
	if r == nil {
		return nil
	}
	r.result.Stage = "authenticated_readiness"
	r.result.SupervisorIdentity = launch.Identity
	r.result.Disposition = disposition
	return r.publish("ready", "ready")
}

func reportSetupFailure(report *setupReport, err error) int {
	if err == nil {
		return 0
	}
	status, code, exit := "failed", "setup_failed", 1
	switch {
	case errors.Is(err, errBootstrapCorrupt):
		status, code, exit = "blocked", "bootstrap_state_corrupt", 2
	default:
		for _, refusal := range []string{
			"prerequisite_required", "installation_selection_conflict", "installation_selection_required",
			"distro_ownership_unverified", "metadata_unsupported", "retired_lab", "lab_engine_conflict",
			"update_blocked_running", "another_build_started", "update_recovery_required", "generation_superseded",
			"engine_unavailable",
		} {
			if strings.Contains(err.Error(), refusal+":") {
				status, code, exit = "blocked", refusal, 2
				break
			}
		}
		if strings.HasPrefix(err.Error(), "package_integrity_failed:") {
			code = "package_integrity_failed"
		}
	}
	fmt.Fprintln(os.Stderr, err)
	if report != nil && !report.sent {
		if err := report.publish(status, code); err != nil {
			fmt.Fprintln(os.Stderr, "Could not publish the setup result:", err)
			return 1
		}
	}
	return exit
}

// startupDiagnostic keeps bounded process diagnostics in memory for the
// readiness refusal. The result file receives only a known error code.
type startupDiagnostic struct {
	tail []byte
}

func (d *startupDiagnostic) Write(p []byte) (int, error) {
	const limit = 16 << 10
	n := len(p)
	if n > limit {
		p = p[n-limit:]
	}
	if evict := len(d.tail) + len(p) - limit; evict > 0 {
		d.tail = append(d.tail[:0], d.tail[evict:]...)
	}
	d.tail = append(d.tail, p...)
	return n, nil
}

func (d *startupDiagnostic) failure(err error) error {
	for _, code := range []string{"metadata_unsupported", "lab_engine_conflict", "generation_superseded", "update_recovery_required", "engine_unavailable"} {
		if strings.Contains(string(d.tail), code+":") {
			return fmt.Errorf("%s: review the launcher log before reopening this same package", code)
		}
	}
	return fmt.Errorf("the lab supervisor exited during startup: %v", err)
}
