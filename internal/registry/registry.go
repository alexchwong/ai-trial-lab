// Package registry resolves OCI references to immutable digests and reads
// architecture-specific layer sizes for size previews, using the anonymous
// distribution API.
package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	ExposedPorts []int             `json:"exposed_ports"`
	User         string            `json:"user"`
	Labels       map[string]string `json:"labels"`
	Volumes      []string          `json:"volumes"`
}

// Config fetches and parses an image config blob.
func (c Client) Config(ctx context.Context, ref Ref, digest string) (ImageConfig, error) {
	var ic ImageConfig
	body, _, _, err := c.get(ctx, ref, "blobs/"+digest)
	if err != nil {
		return ic, err
	}
	var raw struct {
		Config struct {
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
	return ic, nil
}

const accept = "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"

// Resolve finds the digest and platform layer sizes for os/arch.
func (c Client) Resolve(ctx context.Context, ref Ref, osName, arch string) (Resolution, error) {
	var res Resolution
	ident := ref.Tag
	if ref.Digest != "" {
		ident = ref.Digest
	}
	body, digest, mt, err := c.get(ctx, ref, "manifests/"+ident)
	if err != nil {
		return res, err
	}
	res.IndexDigest = digest
	if ref.Digest != "" && digest != "" && digest != ref.Digest {
		return res, fmt.Errorf("registry returned digest %s for pinned %s", digest, ref.Digest)
	}
	if res.IndexDigest == "" {
		res.IndexDigest = ref.Digest
	}
	if strings.Contains(mt, "index") || strings.Contains(mt, "manifest.list") {
		var idx struct {
			Manifests []struct {
				Digest   string `json:"digest"`
				Platform struct {
					OS           string `json:"os"`
					Architecture string `json:"architecture"`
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
			if m.Platform.OS == osName && m.Platform.Architecture == arch && res.PlatformDigest == "" {
				res.PlatformDigest = m.Digest
			}
		}
		if res.PlatformDigest == "" {
			return res, fmt.Errorf("no %s/%s image in %s", osName, arch, ref.Name())
		}
		body, _, _, err = c.get(ctx, ref, "manifests/"+res.PlatformDigest)
		if err != nil {
			return res, err
		}
	} else {
		res.PlatformDigest = res.IndexDigest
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
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		req.Header.Set("Accept", accept)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		return hc.Do(req)
	}
	resp, err := do("")
	if err != nil {
		return nil, "", "", err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		ch := resp.Header.Get("WWW-Authenticate")
		resp.Body.Close()
		tok, err := c.token(ctx, hc, ch)
		if err != nil {
			return nil, "", "", err
		}
		if resp, err = do(tok); err != nil {
			return nil, "", "", err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", "", fmt.Errorf("registry %s: %s", u, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	return b, resp.Header.Get("Docker-Content-Digest"), resp.Header.Get("Content-Type"), err
}

func (c Client) token(ctx context.Context, hc *http.Client, challenge string) (string, error) {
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
	q := url.Values{}
	if params["service"] != "" {
		q.Set("service", params["service"])
	}
	if params["scope"] != "" {
		q.Set("scope", params["scope"])
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, params["realm"]+"?"+q.Encode(), nil)
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&t); err != nil {
		return "", err
	}
	if t.Token != "" {
		return t.Token, nil
	}
	return t.AccessToken, nil
}
