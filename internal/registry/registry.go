// Package registry resolves OCI references to immutable digests and reads
// architecture-specific layer sizes for size previews, using the anonymous
// distribution API.
package registry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Ref is a parsed image reference.
type Ref struct {
	Registry string // e.g. registry-1.docker.io, ghcr.io
	Repo     string // e.g. library/busybox
	Tag      string
	Digest   string
}

// Parse parses "ghcr.io/org/app:tag" or "name@sha256:...".
func Parse(s string) (Ref, error) {
	r := Ref{}
	if at := strings.Index(s, "@"); at >= 0 {
		r.Digest = s[at+1:]
		s = s[:at]
	}
	if i := strings.LastIndex(s, ":"); i > strings.LastIndex(s, "/") {
		r.Tag = s[i+1:]
		s = s[:i]
	}
	parts := strings.SplitN(s, "/", 2)
	if len(parts) == 2 && (strings.ContainsAny(parts[0], ".:") || parts[0] == "localhost") {
		r.Registry, r.Repo = parts[0], parts[1]
	} else {
		r.Registry, r.Repo = "registry-1.docker.io", s
		if !strings.Contains(s, "/") {
			r.Repo = "library/" + s
		}
	}
	if r.Registry == "docker.io" || r.Registry == "index.docker.io" || r.Registry == "registry-1.docker.io" {
		r.Registry = "registry-1.docker.io"
		if r.Repo != "" && !strings.Contains(r.Repo, "/") {
			r.Repo = "library/" + r.Repo
		}
	}
	if r.Repo == "" {
		return r, errors.New("empty repository")
	}
	if r.Tag == "" && r.Digest == "" {
		r.Tag = "latest"
	}
	return r, nil
}

// Name returns registry/repo as docker expects it.
func (r Ref) Name() string {
	if r.Registry == "registry-1.docker.io" {
		return strings.TrimPrefix(r.Repo, "library/")
	}
	return r.Registry + "/" + r.Repo
}

// Pinned returns name@digest.
func (r Ref) Pinned() string { return r.Name() + "@" + r.Digest }

// Client talks to registries.
type Client struct {
	HTTP   *http.Client
	Scheme string // https, or http for tests
}

// Resolution is the result of resolving a reference for a platform.
type Resolution struct {
	IndexDigest     string   `json:"index_digest"` // what gets pinned
	PlatformDigest  string   `json:"platform_digest"`
	CompressedBytes int64    `json:"compressed_bytes"` // sum of layer sizes for the platform
	Layers          []string `json:"layers"`
	Platforms       []string `json:"platforms"`
	ConfigDigest    string   `json:"config_digest"`
}

// ImageConfig is the subset of the image config used for assessment.
type ImageConfig struct {
	OS           string            `json:"os"`
	Architecture string            `json:"architecture"`
	Variant      string            `json:"variant,omitempty"`
	ExposedPorts []int             `json:"exposed_ports"`
	User         string            `json:"user"`
	Labels       map[string]string `json:"labels"`
	Volumes      []string          `json:"volumes"`
}

// Config fetches and parses an image config blob.
func (c Client) Config(ctx context.Context, ref Ref, digest string) (ImageConfig, error) {
	var ic ImageConfig
	if !validDigest(digest) {
		return ic, errors.New("invalid image config digest")
	}
	body, _, _, err := c.get(ctx, ref, "blobs/"+digest)
	if err != nil {
		return ic, err
	}
	if contentDigest(body) != digest {
		return ic, errors.New("registry image config does not match its digest")
	}
	var raw struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
		Variant      string `json:"variant"`
		Config       struct {
			ExposedPorts map[string]any    `json:"ExposedPorts"`
			User         string            `json:"User"`
			Labels       map[string]string `json:"Labels"`
			Volumes      map[string]any    `json:"Volumes"`
		} `json:"config"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return ic, err
	}
	for p := range raw.Config.ExposedPorts {
		var n int
		if _, err := fmt.Sscanf(p, "%d/", &n); err == nil && n > 0 {
			ic.ExposedPorts = append(ic.ExposedPorts, n)
		}
	}
	for v := range raw.Config.Volumes {
		ic.Volumes = append(ic.Volumes, v)
	}
	ic.User, ic.Labels = raw.Config.User, raw.Config.Labels
	ic.OS, ic.Architecture, ic.Variant = raw.OS, raw.Architecture, raw.Variant
	return ic, nil
}

const (
	ociIndex       = "application/vnd.oci.image.index.v1+json"
	dockerIndex    = "application/vnd.docker.distribution.manifest.list.v2+json"
	ociManifest    = "application/vnd.oci.image.manifest.v1+json"
	dockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
	accept         = ociIndex + ", " + dockerIndex + ", " + ociManifest + ", " + dockerManifest
)

// ErrManifestUnknown is returned only for an explicit absence reported by the registry.
var ErrManifestUnknown = errors.New("registry manifest is unknown")

func contentDigest(body []byte) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(body))
}

func validDigest(digest string) bool {
	value, ok := strings.CutPrefix(digest, "sha256:")
	if !ok || len(value) != sha256.Size*2 || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func platformVariant(arch, variant string) string {
	if variant == "" {
		switch arch {
		case "amd64":
			return "v1"
		case "arm64":
			return "v8"
		}
	}
	return variant
}

// Resolve finds the digest and platform layer sizes for os/arch.
func (c Client) Resolve(ctx context.Context, ref Ref, osName, arch string) (Resolution, error) {
	var res Resolution
	ident := ref.Tag
	if ref.Digest != "" {
		if !validDigest(ref.Digest) {
			return res, errors.New("invalid pinned manifest digest")
		}
		ident = ref.Digest
	}
	body, digest, mt, err := c.get(ctx, ref, "manifests/"+ident)
	if err != nil {
		return res, err
	}
	res.IndexDigest = contentDigest(body)
	if digest != "" && digest != res.IndexDigest || ref.Digest != "" && ref.Digest != res.IndexDigest {
		return res, errors.New("registry response does not match the manifest digest")
	}
	mediaType, _, _ := mime.ParseMediaType(mt)
	if mediaType == ociIndex || mediaType == dockerIndex {
		var idx struct {
			Manifests []struct {
				Digest   string `json:"digest"`
				Platform struct {
					OS           string `json:"os"`
					Architecture string `json:"architecture"`
					Variant      string `json:"variant"`
				} `json:"platform"`
			} `json:"manifests"`
		}
		if err := json.Unmarshal(body, &idx); err != nil {
			return res, err
		}
		for _, m := range idx.Manifests {
			p := m.Platform.OS + "/" + m.Platform.Architecture
			if p != "unknown/unknown" {
				res.Platforms = append(res.Platforms, p)
			}
			if m.Platform.OS == osName && m.Platform.Architecture == arch &&
				platformVariant(arch, m.Platform.Variant) == platformVariant(arch, "") && res.PlatformDigest == "" {
				res.PlatformDigest = m.Digest
			}
		}
		if res.PlatformDigest == "" {
			return res, fmt.Errorf("no %s/%s image in %s", osName, arch, ref.Name())
		}
		if !validDigest(res.PlatformDigest) {
			return res, errors.New("invalid platform manifest digest in registry index")
		}
		body, digest, mt, err = c.get(ctx, ref, "manifests/"+res.PlatformDigest)
		if err != nil {
			return res, fmt.Errorf("could not retrieve the manifest advertised by the index: %v", err)
		}
		if contentDigest(body) != res.PlatformDigest || digest != "" && digest != res.PlatformDigest {
			return res, errors.New("registry response does not match the selected platform manifest digest")
		}
		mediaType, _, _ = mime.ParseMediaType(mt)
	} else {
		res.PlatformDigest = res.IndexDigest
	}
	if mediaType != ociManifest && mediaType != dockerManifest {
		return res, fmt.Errorf("unsupported registry manifest media type %q", mt)
	}
	var man struct {
		Config struct {
			Digest string `json:"digest"`
		} `json:"config"`
		Layers []struct {
			Size   int64  `json:"size"`
			Digest string `json:"digest"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(body, &man); err != nil {
		return res, err
	}
	res.ConfigDigest = man.Config.Digest
	cfg, err := c.Config(ctx, ref, res.ConfigDigest)
	if err != nil {
		return res, err
	}
	if cfg.OS != osName || cfg.Architecture != arch || platformVariant(arch, cfg.Variant) != platformVariant(arch, "") {
		return res, fmt.Errorf("image config platform %s/%s (variant %q) does not match %s/%s", cfg.OS, cfg.Architecture, cfg.Variant, osName, arch)
	}
	if len(res.Platforms) == 0 {
		res.Platforms = []string{cfg.OS + "/" + cfg.Architecture}
	}
	for _, l := range man.Layers {
		res.CompressedBytes += l.Size
		res.Layers = append(res.Layers, l.Digest)
	}
	return res, nil
}

func (c Client) get(ctx context.Context, ref Ref, path string) ([]byte, string, string, error) {
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	scheme := c.Scheme
	if scheme == "" {
		scheme = "https"
	}
	u := fmt.Sprintf("%s://%s/v2/%s/%s", scheme, ref.Registry, ref.Repo, path)
	do := func(token string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", accept)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := hc.Do(req)
		return resp, stripRequestURL(err)
	}
	resp, err := do("")
	if err != nil {
		return nil, "", "", err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		ch := resp.Header.Get("WWW-Authenticate")
		resp.Body.Close()
		tok, err := c.token(ctx, hc, scheme, ch)
		if err != nil {
			return nil, "", "", err
		}
		if resp, err = do(tok); err != nil {
			return nil, "", "", err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusNotFound && strings.HasPrefix(path, "manifests/") {
			var failure struct {
				Errors []struct{ Code string }
			}
			if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&failure) == nil &&
				len(failure.Errors) == 1 && failure.Errors[0].Code == "MANIFEST_UNKNOWN" {
				return nil, "", "", ErrManifestUnknown
			}
		}
		return nil, "", "", fmt.Errorf("registry %s: %s", u, resp.Status)
	}
	const maxMetadata = 8 << 20
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadata+1))
	if len(b) > maxMetadata {
		return nil, "", "", errors.New("registry metadata exceeds the response limit")
	}
	return b, resp.Header.Get("Docker-Content-Digest"), resp.Header.Get("Content-Type"), err
}

func (c Client) token(ctx context.Context, hc *http.Client, scheme, challenge string) (string, error) {
	if !strings.HasPrefix(challenge, "Bearer ") {
		return "", fmt.Errorf("unsupported registry auth: %q", challenge)
	}
	params := map[string]string{}
	for _, kv := range strings.Split(challenge[len("Bearer "):], ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(kv), "=")
		if ok {
			params[k] = strings.Trim(v, `"`)
		}
	}
	realm, err := url.Parse(params["realm"])
	if err != nil || realm.Scheme != scheme || realm.Hostname() == "" || realm.User != nil || realm.Fragment != "" {
		return "", errors.New("invalid registry token realm")
	}
	q := realm.Query()
	if params["service"] != "" {
		q.Set("service", params["service"])
	}
	if params["scope"] != "" {
		q.Set("scope", params["scope"])
	}
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return "", err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", stripRequestURL(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("registry token request failed: %s", resp.Status)
	}
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&t); err != nil {
		return "", err
	}
	if t.Token != "" {
		return t.Token, nil
	}
	if t.AccessToken == "" {
		return "", errors.New("registry token response contained no token")
	}
	return t.AccessToken, nil
}

// Strip signed redirect queries from transport errors before they reach an
// operation record or an owner-facing diagnostic.
func stripRequestURL(err error) error {
	var request *url.Error
	if !errors.As(err, &request) {
		return err
	}
	u, parseErr := url.Parse(request.URL)
	if parseErr != nil {
		return request.Err
	}
	return fmt.Errorf("%s %s://%s: %w", request.Op, u.Scheme, u.Host, request.Err)
}
