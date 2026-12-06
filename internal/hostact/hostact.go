// Package hostact implements the narrow native host functions the lab is
// allowed to perform (spec §2): open a folder or URL, launch a registered
// application, verify a publisher signature and install via a curated
// package manager. There is no general remote command listener.
package hostact

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/config"
)

// Host performs native actions.
type Host interface {
	OpenFolder(path string) error
	OpenURL(url string) error
	Launch(target string) error
	VerifySignature(path string, wantType, wantPublisher string) (string, error)
	PackageInstall(ctx context.Context, kind, id string) error
	PackageUninstall(ctx context.Context, kind, id string) error
	PackageInstalled(ctx context.Context, kind, id string) (bool, error)
}

// New returns the host for this platform.
func New() Host {
	switch {
	case config.IsWSL():
		return wslHost{}
	case runtime.GOOS == "darwin":
		return macHost{}
	default:
		return linuxHost{}
	}
}

var idRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)

func run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

func short() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 30*time.Second)
}

func checkURL(u string) error {
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return errors.New("only http(s) URLs can be opened")
	}
	return nil
}

// ---- Linux ----

type linuxHost struct{}

func (linuxHost) OpenFolder(p string) error {
	ctx, c := short()
	defer c()
	_, err := run(ctx, "xdg-open", p)
	return err
}
func (linuxHost) OpenURL(u string) error {
	if err := checkURL(u); err != nil {
		return err
	}
	ctx, c := short()
	defer c()
	_, err := run(ctx, "xdg-open", u)
	return err
}
func (linuxHost) Launch(t string) error {
	if !idRe.MatchString(t) {
		return errors.New("invalid launch target")
	}
	ctx, c := short()
	defer c()
	if strings.Count(t, ".") >= 2 { // flatpak app id
		_, err := run(ctx, "flatpak", "run", t)
		return err
	}
	_, err := run(ctx, "gtk-launch", t)
	return err
}
func (linuxHost) VerifySignature(string, string, string) (string, error) {
	return "", errors.New("Linux native installs use Flathub manifests; direct installer signatures are not verified here")
}
func (linuxHost) PackageInstall(ctx context.Context, kind, id string) error {
	if kind != "flathub" || !idRe.MatchString(id) {
		return fmt.Errorf("unsupported package source %s on Linux", kind)
	}
	_, err := run(ctx, "flatpak", "install", "--user", "--noninteractive", "flathub", id)
	return err
}
func (linuxHost) PackageUninstall(ctx context.Context, kind, id string) error {
	if kind != "flathub" || !idRe.MatchString(id) {
		return fmt.Errorf("unsupported package source %s on Linux", kind)
	}
	_, err := run(ctx, "flatpak", "uninstall", "--user", "--noninteractive", id)
	return err
}
func (linuxHost) PackageInstalled(ctx context.Context, kind, id string) (bool, error) {
	if kind != "flathub" {
		return false, nil
	}
	_, err := run(ctx, "flatpak", "info", "--user", id)
	return err == nil, nil
}

// ---- macOS ----

type macHost struct{}

func (macHost) OpenFolder(p string) error {
	ctx, c := short()
	defer c()
	_, err := run(ctx, "/usr/bin/open", p)
	return err
}
func (macHost) OpenURL(u string) error {
	if err := checkURL(u); err != nil {
		return err
	}
	ctx, c := short()
	defer c()
	_, err := run(ctx, "/usr/bin/open", u)
	return err
}
func (macHost) Launch(t string) error {
	ctx, c := short()
	defer c()
	if !strings.HasSuffix(t, ".app") || strings.Contains(t, "..") {
		return errors.New("launch target must be an .app bundle")
	}
	_, err := run(ctx, "/usr/bin/open", "-a", t)
	return err
}
func (macHost) VerifySignature(p, wantType, wantPublisher string) (string, error) {
	if wantType != "apple_notarized" {
		return "", errors.New("macOS verifies Apple notarisation only")
	}
	ctx, c := short()
	defer c()
	kind := "open"
	if strings.HasSuffix(p, ".pkg") {
		kind = "install"
	}
	out, err := run(ctx, "/usr/sbin/spctl", "--assess", "--type", kind, "-vv", p)
	if err != nil {
		return "", fmt.Errorf("Gatekeeper rejected the download: %w", err)
	}
	pub := ""
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "origin=") {
			pub = strings.TrimPrefix(l, "origin=")
		}
	}
	if wantPublisher != "" && !strings.Contains(pub, wantPublisher) {
		return pub, fmt.Errorf("signed by %q, expected %q", pub, wantPublisher)
	}
	return pub, nil
}
func (macHost) PackageInstall(ctx context.Context, kind, id string) error {
	if kind != "homebrew_cask" || !idRe.MatchString(id) {
		return fmt.Errorf("unsupported package source %s on macOS", kind)
	}
	_, err := run(ctx, "brew", "install", "--cask", id)
	return err
}
func (macHost) PackageUninstall(ctx context.Context, kind, id string) error {
	if kind != "homebrew_cask" || !idRe.MatchString(id) {
		return fmt.Errorf("unsupported package source %s on macOS", kind)
	}
	_, err := run(ctx, "brew", "uninstall", "--cask", id)
	return err
}
func (macHost) PackageInstalled(ctx context.Context, kind, id string) (bool, error) {
	if kind != "homebrew_cask" {
		return false, nil
	}
	_, err := run(ctx, "brew", "list", "--cask", id)
	return err == nil, nil
}

// ---- Windows, reached from the supervisor inside WSL via interop ----

type wslHost struct{}

func winPath(p string) (string, error) {
	ctx, c := short()
	defer c()
	out, err := run(ctx, "wslpath", "-w", p)
	return strings.TrimSpace(out), err
}

func (wslHost) OpenFolder(p string) error {
	wp, err := winPath(p)
	if err != nil {
		return err
	}
	ctx, c := short()
	defer c()
	_, err = run(ctx, "explorer.exe", wp)
	if err != nil && strings.Contains(err.Error(), "exit status 1") {
		return nil // explorer.exe returns 1 even on success
	}
	return err
}
func (wslHost) OpenURL(u string) error {
	if err := checkURL(u); err != nil {
		return err
	}
	ctx, c := short()
	defer c()
	_, err := run(ctx, "rundll32.exe", "url.dll,FileProtocolHandler", u)
	return err
}
func (wslHost) Launch(t string) error {
	if !strings.HasSuffix(strings.ToLower(t), ".exe") || strings.ContainsAny(t, "\"&|<>^") {
		return errors.New("launch target must be a registered .exe path")
	}
	if strings.HasPrefix(t, "/") {
		if found := DetectAny([]string{t}); found != "" {
			t = found
		}
		wp, err := winPath(t)
		if err != nil {
			return err
		}
		t = wp
	}
	ctx, c := short()
	defer c()
	_, err := run(ctx, "explorer.exe", t)
	if err != nil && strings.Contains(err.Error(), "exit status 1") {
		return nil
	}
	return err
}
func (wslHost) VerifySignature(p, wantType, wantPublisher string) (string, error) {
	if wantType != "authenticode" {
		return "", errors.New("Windows verifies Authenticode only")
	}
	wp, err := winPath(p)
	if err != nil {
		return "", err
	}
	ctx, c := short()
	defer c()
	// The path is passed as an argument, not interpolated into the script.
	script := "$s=Get-AuthenticodeSignature -LiteralPath $args[0]; @{status=[string]$s.Status; subject=[string]$s.SignerCertificate.Subject} | ConvertTo-Json -Compress"
	out, err := run(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script, wp)
	if err != nil {
		return "", err
	}
	var r struct {
		Status  string `json:"status"`
		Subject string `json:"subject"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &r); err != nil {
		return "", fmt.Errorf("could not read signature result: %w", err)
	}
	if r.Status != "Valid" {
		return r.Subject, fmt.Errorf("Authenticode status is %s", r.Status)
	}
	if wantPublisher != "" && !strings.Contains(r.Subject, wantPublisher) {
		return r.Subject, fmt.Errorf("signed by %q, expected %q", r.Subject, wantPublisher)
	}
	return r.Subject, nil
}
func (wslHost) PackageInstall(ctx context.Context, kind, id string) error {
	if kind != "winget" || !idRe.MatchString(id) {
		return fmt.Errorf("unsupported package source %s on Windows", kind)
	}
	_, err := run(ctx, "winget.exe", "install", "--id", id, "--exact", "--source", "winget", "--scope", "user",
		"--accept-package-agreements", "--accept-source-agreements", "--disable-interactivity")
	return err
}
func (wslHost) PackageUninstall(ctx context.Context, kind, id string) error {
	if kind != "winget" || !idRe.MatchString(id) {
		return fmt.Errorf("unsupported package source %s on Windows", kind)
	}
	_, err := run(ctx, "winget.exe", "uninstall", "--id", id, "--exact", "--disable-interactivity")
	return err
}
func (wslHost) PackageInstalled(ctx context.Context, kind, id string) (bool, error) {
	if kind != "winget" {
		return false, nil
	}
	out, err := run(ctx, "winget.exe", "list", "--id", id, "--exact", "--disable-interactivity")
	return err == nil && strings.Contains(out, id), nil
}

// DetectAny returns the first existing path among candidates (with ~ and
// %LOCALAPPDATA%-style prefixes resolved by the caller).
func DetectAny(paths []string) string {
	home, _ := os.UserHomeDir()
	for _, p := range paths {
		p = strings.Replace(p, "~", home, 1)
		matches, _ := filepath.Glob(filepath.Clean(p))
		for _, m := range matches {
			if fi, err := os.Stat(m); err == nil && (fi.IsDir() || fi.Mode().IsRegular()) {
				return m
			}
		}
	}
	return ""
}
