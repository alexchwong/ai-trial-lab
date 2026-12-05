package assess

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/compat"
	"github.com/alexchwong/ai-trial-lab/internal/host"
	"github.com/alexchwong/ai-trial-lab/internal/registry"
)

func TestAssessRegistryImageProducesValidCandidate(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/manifests/2.0"):
			w.Header().Set("Content-Type", "application/vnd.oci.image.index.v1+json")
			w.Header().Set("Docker-Content-Digest", "sha256:"+strings.Repeat("1", 64))
			w.Write([]byte(`{"manifests":[{"digest":"sha256:` + strings.Repeat("2", 64) + `","platform":{"os":"linux","architecture":"amd64"}}]}`))
		case strings.Contains(r.URL.Path, "/manifests/sha256:"):
			w.Write([]byte(`{"config":{"digest":"sha256:c"},"layers":[{"size":5000000,"digest":"sha256:l"}]}`))
		case strings.HasSuffix(r.URL.Path, "/blobs/sha256:c"):
			w.Write([]byte(`{"config":{"ExposedPorts":{"3000/tcp":{}},"User":"1000","Labels":{"org.opencontainers.image.source":"https://github.com/acme/notes"}}}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	host_ := strings.TrimPrefix(srv.URL, "http://")
	a := &Assessor{Registry: registry.Client{Scheme: "http"}, CacheDir: t.TempDir()}
	caps := host.Capabilities{OS: "windows", Arch: "amd64", RAMMiB: 16000}
	as, err := a.Assess(context.Background(), host_+"/acme/notes:2.0", caps, compat.DefaultPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if as.Candidate == nil || len(as.Validation) > 0 {
		t.Fatalf("candidate invalid: %v", as.Validation)
	}
	c := as.Candidate
	if c.Provenance.GeneratedBy != "assessor" || c.Provenance.Reviewed || c.UI.Port != 3000 || c.Artifacts[0].Digest != "sha256:"+strings.Repeat("1", 64) {
		t.Fatal(c)
	}
	if as.Compat.Overall != compat.Compatible {
		t.Fatalf("compat %v", as.Compat)
	}
	if len(as.Missing) == 0 {
		t.Fatal("unknowns not reported")
	}
	// Cached, offline: still answers.
	a.Offline = true
	as2, err := a.Assess(context.Background(), host_+"/acme/notes:2.0", caps, compat.DefaultPolicy())
	if err != nil || !as2.Cached || as2.Candidate == nil {
		t.Fatal("offline cache not used", err)
	}
}

func TestAssessGitHubWithoutImageIsUnknownNotIncompatible(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/tool":
			w.Write([]byte(`{"full_name":"acme/tool","description":"A tool","license":{"spdx_id":"MIT"}}`))
		case "/repos/acme/tool/releases/latest":
			w.Write([]byte(`{"tag_name":"v1.2.3","html_url":"https://github.com/acme/tool/releases/v1.2.3","assets":[{"name":"tool.exe","browser_download_url":"https://github.com/acme/tool/releases/download/v1.2.3/tool.exe","size":10}]}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer api.Close()
	reg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) }))
	defer reg.Close()
	a := &Assessor{GitHubAPI: api.URL, Registry: registry.Client{Scheme: "http", HTTP: &http.Client{Transport: rewrite{reg.URL}}}}
	as, err := a.Assess(context.Background(), "https://github.com/acme/tool", host.Capabilities{OS: "linux", Arch: "amd64"}, compat.DefaultPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if as.Version != "v1.2.3" || as.Candidate != nil || len(as.Unsupported) == 0 {
		t.Fatalf("%+v", as)
	}
	if as.Compat != nil && as.Compat.Overall == compat.Incompatible {
		t.Fatal("missing recipe produced an incompatibility verdict")
	}
}

type rewrite struct{ base string }

func (r rewrite) RoundTrip(req *http.Request) (*http.Response, error) {
	u := *req.URL
	u.Host = strings.TrimPrefix(r.base, "http://")
	req2 := req.Clone(req.Context())
	req2.URL = &u
	return http.DefaultTransport.RoundTrip(req2)
}
