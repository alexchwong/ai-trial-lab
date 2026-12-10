package ops

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/registry"
)

func TestShippedRecipePlansWithoutInstaller(t *testing.T) {
	h := newHarness(t)
	h.m.OC = nil
	cfg := []byte(`{"os":"linux","architecture":"amd64","config":{"Volumes":{"/qdrant/storage":{}}}}`)
	cfgDigest := contract.Digest(cfg)
	manifest := []byte(fmt.Sprintf(`{"config":{"digest":%q},"layers":[]}`, cfgDigest))
	imageDigest := contract.Digest(manifest)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1.16.2"):
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			w.Write(manifest)
		case strings.HasSuffix(r.URL.Path, "/"+cfgDigest):
			w.Write(cfg)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	transport := srv.Client().Transport
	srv.Client().Transport = registryTestTransport{RoundTripper: transport, host: strings.TrimPrefix(srv.URL, "http://")}
	h.m.Registry = registry.Client{HTTP: srv.Client(), Scheme: "http"}
	entry, ok := h.m.Cat.Exact("Qdrant")
	if !ok {
		t.Fatal("missing catalogue entry")
	}
	raw, _ := json.Marshal(CreateBody{CatalogueID: "qdrant", Action: "install", Strategy: "image", Goal: "Run Qdrant", OfficialURL: entry.OfficialURL})
	op, _, err := h.m.CreateWithCatalogue("qdrant-test", raw, &entry)
	if err != nil {
		t.Fatal(err)
	}
	h.m.Wait()
	op, err = h.m.Get(op.ID)
	if err != nil || op.State != AwaitingApproval {
		t.Fatalf("operation = %+v, operation error = %+v, err = %v", op, op.Error, err)
	}
	data, _, _, err := h.m.Proposal(op.ID, op.Revision)
	if err != nil {
		t.Fatal(err)
	}
	p, err := contract.DecodeProposal(data)
	if err != nil {
		t.Fatal(err)
	}
	if p.SchemaVersion != contract.ProposalV2 || p.Phase != "runtime" || p.ImageConfigDigest != cfgDigest ||
		len(p.ResolvedArtifacts) != 1 || *p.ResolvedArtifacts[0].Digest != imageDigest ||
		len(p.Retention.PersistentData) != 1 || p.Retention.PersistentData[0].Target != "/qdrant/storage" {
		t.Fatalf("unexpected proposal: %s", data)
	}
}

type registryTestTransport struct {
	http.RoundTripper
	host string
}

func (t registryTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	cloned := r.Clone(r.Context())
	cloned.URL.Host = t.host
	return t.RoundTripper.RoundTrip(cloned)
}
