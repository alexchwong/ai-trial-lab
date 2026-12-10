package registry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestResolveDistinguishesManifestAbsence(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		absent bool
	}{
		{404, `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`, true},
		{404, `{"errors":[{"code":"DENIED"}]}`, false},
		{503, `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			fmt.Fprint(w, tc.body)
		}))
		ref, _ := Parse(strings.TrimPrefix(srv.URL, "http://") + "/org/app:missing")
		_, err := (Client{Scheme: "http"}).Resolve(t.Context(), ref, "linux", "amd64")
		srv.Close()
		if err == nil || errors.Is(err, ErrManifestUnknown) != tc.absent {
			t.Fatalf("registry penalty %d/%s returned %v", tc.status, tc.body, err)
		}
	}
}

// fakeRegistry serves an image with bearer-token auth, including an index and
// a direct manifest reference.
func fakeRegistry(t *testing.T, arch, variant string, corrupt bool) (*httptest.Server, string) {
	t.Helper()
	config := fmt.Sprintf(`{"os":"linux","architecture":%q,"variant":%q,"config":{"ExposedPorts":{"8080/tcp":{}},"User":"1000","Volumes":{"/data":{}}}}`, arch, variant)
	configDigest := contentDigest([]byte(config))
	manifest := fmt.Sprintf(`{"config":{"digest":%q},"layers":[{"size":1000,"digest":"sha256:l1"},{"size":2000,"digest":"sha256:l2"}]}`, configDigest)
	manifestDigest := contentDigest([]byte(manifest))
	index := fmt.Sprintf(`{"manifests":[{"digest":%q,"platform":{"os":"linux","architecture":"amd64"}},{"digest":%q,"platform":{"os":"linux","architecture":"arm64"}}]}`, manifestDigest, manifestDigest)
	indexDigest := contentDigest([]byte(index))
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Write([]byte(`{"token":"T"}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer T" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+srv.URL+`/token",service="fake",scope="repository:org/app:pull"`)
			w.WriteHeader(401)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/manifests/1.0"), strings.HasSuffix(r.URL.Path, "/manifests/"+indexDigest):
			w.Header().Set("Content-Type", ociIndex)
			w.Header().Set("Docker-Content-Digest", indexDigest)
			w.Write([]byte(index))
		case strings.HasSuffix(r.URL.Path, "/manifests/"+manifestDigest), strings.HasSuffix(r.URL.Path, "/manifests/single"):
			w.Header().Set("Content-Type", ociManifest)
			w.Write([]byte(manifest))
		case strings.HasSuffix(r.URL.Path, "/blobs/"+configDigest):
			w.Write([]byte(config))
			if corrupt {
				w.Write([]byte(" "))
			}
		default:
			w.WriteHeader(404)
		}
	}))
	return srv, indexDigest
}

func TestResolve(t *testing.T) {
	srv, indexDigest := fakeRegistry(t, "amd64", "", false)
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	ref, _ := Parse(host + "/org/app:1.0")
	c := Client{Scheme: "http"}
	res, err := c.Resolve(context.Background(), ref, "linux", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if res.IndexDigest != indexDigest || res.PlatformDigest == indexDigest || res.CompressedBytes != 3000 || len(res.Platforms) != 2 {
		t.Fatal(res)
	}
	ic, err := c.Config(context.Background(), ref, res.ConfigDigest)
	if err != nil || len(ic.ExposedPorts) != 1 || ic.ExposedPorts[0] != 8080 || ic.User != "1000" {
		t.Fatal(ic, err)
	}
	if _, err := c.Resolve(context.Background(), ref, "linux", "s390x"); err == nil {
		t.Fatal("missing platform not reported")
	}
}

func TestResolveVerifiesImageConfig(t *testing.T) {
	for _, tc := range []struct {
		name, arch, variant, tag, wantError string
		corrupt                             bool
	}{
		{name: "matching single manifest", arch: "amd64", tag: "single"},
		{name: "wrong architecture", arch: "arm64", tag: "single", wantError: "does not match linux/amd64"},
		{name: "wrong variant", arch: "amd64", variant: "v3", tag: "single", wantError: "does not match linux/amd64"},
		{name: "wrong platform in index child", arch: "arm64", tag: "1.0", wantError: "does not match linux/amd64"},
		{name: "config bytes differ", arch: "amd64", tag: "single", corrupt: true, wantError: "config does not match its digest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := fakeRegistry(t, tc.arch, tc.variant, tc.corrupt)
			defer srv.Close()
			host := strings.TrimPrefix(srv.URL, "http://")
			ref, _ := Parse(host + "/org/app:" + tc.tag)
			result, err := (Client{Scheme: "http"}).Resolve(t.Context(), ref, "linux", "amd64")
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("got %v, want error containing %q", err, tc.wantError)
				}
			} else if err != nil || result.PlatformDigest == "" || result.PlatformDigest != result.IndexDigest {
				t.Fatalf("resolution = %+v, error = %v", result, err)
			}
		})
	}
}

func TestParse(t *testing.T) {
	for in, want := range map[string]string{"busybox": "busybox", "docker.io/busybox": "busybox", "nodered/node-red:4": "nodered/node-red", "ghcr.io/o/a:t": "ghcr.io/o/a"} {
		r, _ := Parse(in)
		if r.Name() != want {
			t.Errorf("%s → %s", in, r.Name())
		}
	}
	r, _ := Parse("busybox")
	if r.Repo != "library/busybox" || r.Tag != "latest" {
		t.Fatal(r)
	}
}

func TestResolveRefusesMalformedTokenRealm(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="http://[invalid"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	ref, _ := Parse(strings.TrimPrefix(srv.URL, "http://") + "/org/app:1.0")
	_, err := (Client{Scheme: "http"}).Resolve(t.Context(), ref, "linux", "amd64")
	if err == nil || !strings.Contains(err.Error(), "invalid registry token realm") {
		t.Fatalf("wanted invalid token realm, got %v", err)
	}
}
