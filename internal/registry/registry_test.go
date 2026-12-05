package registry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// FakeRegistry serves one multi-arch image with bearer-token auth.
func FakeRegistry(t *testing.T) *httptest.Server {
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
		case strings.HasSuffix(r.URL.Path, "/manifests/1.0"), strings.HasSuffix(r.URL.Path, "/manifests/sha256:"+strings.Repeat("1", 64)):
			w.Header().Set("Content-Type", "application/vnd.oci.image.index.v1+json")
			w.Header().Set("Docker-Content-Digest", "sha256:"+strings.Repeat("1", 64))
			w.Write([]byte(`{"manifests":[{"digest":"sha256:` + strings.Repeat("2", 64) + `","platform":{"os":"linux","architecture":"amd64"}},{"digest":"sha256:` + strings.Repeat("3", 64) + `","platform":{"os":"linux","architecture":"arm64"}}]}`))
		case strings.HasSuffix(r.URL.Path, "/manifests/sha256:"+strings.Repeat("2", 64)):
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			w.Write([]byte(`{"config":{"digest":"sha256:cfg"},"layers":[{"size":1000,"digest":"sha256:l1"},{"size":2000,"digest":"sha256:l2"}]}`))
		case strings.HasSuffix(r.URL.Path, "/blobs/sha256:cfg"):
			w.Write([]byte(`{"config":{"ExposedPorts":{"8080/tcp":{}},"User":"1000","Labels":{"org.opencontainers.image.version":"1.0","org.opencontainers.image.source":"https://github.com/org/app"},"Volumes":{"/data":{}}}}`))
		default:
			w.WriteHeader(404)
		}
	}))
	return srv
}

func TestResolve(t *testing.T) {
	srv := FakeRegistry(t)
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	ref, _ := Parse(host + "/org/app:1.0")
	c := Client{Scheme: "http"}
	res, err := c.Resolve(context.Background(), ref, "linux", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if res.IndexDigest != "sha256:"+strings.Repeat("1", 64) || res.CompressedBytes != 3000 || len(res.Platforms) != 2 {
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

func TestParse(t *testing.T) {
	for in, want := range map[string]string{"busybox": "busybox", "nodered/node-red:4": "nodered/node-red", "ghcr.io/o/a:t": "ghcr.io/o/a"} {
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
