package ops

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	if _, err := h.m.Cancel(op.ID); err != nil {
		t.Fatal(err)
	}
	retry, err := h.m.Retry(op.ID, "qdrant-test-retry")
	if err != nil {
		t.Fatal(err)
	}
	h.m.Wait()
	retry, err = h.m.Get(retry.ID)
	if err != nil || retry.State != AwaitingApproval || retry.AttemptOf != op.ID {
		t.Fatalf("deterministic retry did not reach a new approval: %+v, %v", retry, err)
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

func TestBuildHandoffUsesTheChangedStepCount(t *testing.T) {
	h := newHarness(t)
	recipe, err := InstallRecipe("qdrant")
	if err != nil {
		t.Fatal(err)
	}
	const app, operation, approval = "app_handoff", "op_handoff", "approved-build"
	const schema = "atl.build/1"
	image := contract.Digest([]byte("configuration"))
	archive := contract.Digest([]byte("archive"))
	op := &Op{ID: operation, AppID: app, Action: "install", Digest: approval, Request: &contract.Request{
		SchemaVersion: contract.RequestV2, RequestID: "req_handoff", Recipe: recipe, Limits: defaultLimits(),
		Checks: []contract.Check{recipe.Check},
	}}
	now := "2026-12-01T00:00:00Z"
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO app(id,name,target_json,management_kind,state,created_at,updated_at) VALUES(?,?, '{}','pending','new',?,?)`, []any{app, recipe.Name, now, now}},
		{`INSERT INTO operation(id,app_id,action,state,request_sha256,request_json,current_revision,approved_revision,approved_digest,created_at,updated_at) VALUES(?,?,'install','applying','request','{}',1,1,?,?,?)`, []any{operation, app, approval, now, now}},
		{`INSERT INTO operation_step(rowid,operation_id,revision,step_id,seq,action,ownership_label,state,started_at) VALUES(19,?,1,'build',1,'build_source',?,'intent',?)`, []any{operation, approval, now}},
	} {
		if _, _, err := h.m.S.DB.Exec(statement.query, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	p, err := h.m.runtimeProposal(op, contract.Artifact{ID: "image", Kind: "local_image", Source: image, Digest: &image}, image, archive)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := contract.Encode(p)
	if err != nil {
		t.Fatal(err)
	}
	receipt := &buildReceipt{Schema: schema, Operation: operation, App: app, Proposal: approval, Archive: archive, Image: image}
	if err := h.m.saveProposal(op, raw, receipt); err != nil {
		t.Fatal(err)
	}
	row, err := h.m.S.DB.QueryRow(`SELECT operation.state, operation.current_revision, step.state AS build_state FROM operation
JOIN operation_step step ON step.operation_id=operation.id WHERE operation.id=?`, operation)
	if err != nil || row.Str("state") != AwaitingApproval || row.Int("current_revision") != 2 || row.Str("build_state") != "done" {
		t.Fatalf("incomplete build handoff: %v, %v", row, err)
	}
}

func TestRailpackProxyOnlyPrefixesBuildCommands(t *testing.T) {
	const command = `sh -c 'printf "%s" "one argument"'`
	raw, err := json.Marshal(map[string]any{
		"steps": []any{map[string]any{
			"secrets":  []string{"*"},
			"commands": []any{map[string]string{"cmd": command}, map[string]string{"path": "/source"}},
		}},
		"deploy": map[string]string{"startCommand": command},
	})
	if err != nil {
		t.Fatal(err)
	}
	effective, _, err := railpackEffectivePlan(raw, "172.20.0.5")
	if err != nil {
		t.Fatal(err)
	}
	var plan struct {
		Steps []struct {
			Secrets  []string
			Commands []map[string]string
		}
		Deploy map[string]string
	}
	if err := json.Unmarshal(effective, &plan); err != nil {
		t.Fatal(err)
	}
	const prefix = "env HTTP_PROXY=http://172.20.0.5:3128 HTTPS_PROXY=http://172.20.0.5:3128 http_proxy=http://172.20.0.5:3128 https_proxy=http://172.20.0.5:3128 "
	step := plan.Steps[0]
	if len(step.Secrets) != 0 || step.Commands[0]["cmd"] != prefix+command ||
		len(step.Commands[1]) != 1 || step.Commands[1]["path"] != "/source" ||
		plan.Deploy["startCommand"] != command {
		t.Fatalf("unexpected Railpack build transformation: %s", effective)
	}
	if _, _, err := railpackEffectivePlan(raw, "192.0.2.5"); err == nil {
		t.Fatal("Railpack accepted a proxy address outside the private network range")
	}
}

func TestBuiltArchiveRemovalRequiresLastReferenceAndExactFile(t *testing.T) {
	h := newHarness(t)
	const owner, other, operation = "archive_owner", "archive_other", "archive_build"
	for _, app := range []string{owner, other} {
		if _, _, err := h.m.S.DB.Exec(`INSERT INTO app(id,name,target_json,management_kind,state,created_at,updated_at)
VALUES(?,?, '{}','managed','retained','now','now')`, app, app); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := h.m.S.DB.Exec(`INSERT INTO operation(id,app_id,action,state,request_sha256,request_json,created_at,updated_at)
VALUES(?,?,'install','applying','request','{}','now','now')`, operation, other); err != nil {
		t.Fatal(err)
	}
	payload := []byte("exact retained archive")
	digest := contract.Digest(payload)
	source := filepath.Join(h.m.Paths.Staging, "export.tar")
	if err := os.WriteFile(source, payload, 0600); err != nil {
		t.Fatal(err)
	}
	original, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.m.publishBuiltArchive(operation, digest, source, original); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	item, _, err := h.m.observeBuiltArchive(digest)
	if err != nil || item.Bytes == nil || *item.Bytes != int64(len(payload)) {
		t.Fatalf("archive inventory = %+v, %v", item, err)
	}
	if result, _ := h.m.removeOne(t.Context(), owner, item); result != effUnresolved {
		t.Fatalf("the active build reference was ignored: %s", result)
	}
	if _, _, err := h.m.S.DB.Exec("UPDATE operation SET state='succeeded' WHERE id=?", operation); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]string{"archive_digest": digest})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.m.S.DB.Exec("UPDATE app SET prior_manifest_json=? WHERE id=?", string(body), other); err != nil {
		t.Fatal(err)
	}
	if result, _ := h.m.removeOne(t.Context(), owner, item); result != effUnresolved {
		t.Fatalf("the recovery reference was ignored: %s", result)
	}
	if _, _, err := h.m.S.DB.Exec("UPDATE app SET prior_manifest_json=NULL WHERE id=?", other); err != nil {
		t.Fatal(err)
	}
	if result, reason := h.m.removeOne(t.Context(), owner, item); result != effDone {
		t.Fatalf("last-reference deletion = %s, %s", result, reason)
	}
	if err := os.WriteFile(h.m.builtImagePath(digest), payload, 0600); err != nil {
		t.Fatal(err)
	}
	if result, _ := h.m.removeOne(t.Context(), owner, item); result != effUnresolved {
		t.Fatalf("a replacement without the creation receipt was removed: %s", result)
	}
}

func TestWorkerProfileObservation(t *testing.T) {
	const actual = "ID: 0123\n" +
		"org.mobyproject.buildkit.worker.executor: oci\n" +
		"org.mobyproject.buildkit.worker.oci.process-mode: sandbox\n" +
		"org.mobyproject.buildkit.worker.snapshotter: overlayfs\n"
	if !workerReportsProfile(actual, "overlayfs") {
		t.Fatal("the exact sandboxed OCI OverlayFS worker was refused")
	}
	for _, candidate := range []string{
		"", actual + "ID: 4567\n", actual + "org.mobyproject.buildkit.worker.snapshotter: native\n",
		strings.Replace(actual, ": sandbox", ": no-sandbox", 1),
		strings.Replace(actual, ": oci", ": containerd", 1),
	} {
		if workerReportsProfile(candidate, "overlayfs") {
			t.Fatalf("accepted wrong or ambiguous worker observation %q", candidate)
		}
	}
	if workerReportsProfile(actual, "native") {
		t.Fatal("an OverlayFS worker was accepted for a native approval")
	}
}
