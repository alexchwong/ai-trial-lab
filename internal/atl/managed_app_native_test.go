//go:build nativesearch

package atl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/ops"
	"github.com/alexchwong/ai-trial-lab/internal/routes"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// The proposal fixture replaces model planning only. Approval, application,
// verification and uninstall use the same authenticated handlers as ATL.
func checkNativeManagedApp(t *testing.T, ctx context.Context, l *Lab, owner *client) {
	t.Helper()
	const source = "https://github.com/traefik/whoami/tree/v1.11.0"
	const repository = "docker.io/traefik/whoami"
	// Platform manifests under v1.11.0 index sha256:200689790a0a0ea48ca45992e0450bc26ccab5307375b41c84dfc4f2475937ab.
	platform := map[string]string{
		"amd64": "sha256:4f90b33ddca9c4d4f06527070d6e503b16d71016edea036842be2a84e60c91cb",
		"arm64": "sha256:c2c89736959e8830c3db090e2f54500499ceb0460267f91dce494728d7327770",
	}
	image := platform[runtime.GOARCH]
	if image == "" {
		t.Fatal("managed-app fixture requires a native platform digest")
	}
	app, operation, requestID, evidence := store.NewID("app"), store.NewID("op"), store.NewID("req"), store.NewID("src")
	planRoute, err := l.Routes.Create(routes.ChatGPT, "Native acceptance planning fixture", "gpt-5.1-codex", "")
	if err != nil {
		t.Fatal(err)
	}
	const name = "Traefik Whoami fixture"
	now := store.Now()
	proposal := []byte(fmt.Sprintf(`{"schema_version":"atl.proposal/1","request_id":%q,"revision":1,
 "evidence":[{"source_id":%q,"url":%q,"retrieved_at":%q,"claim":"official Traefik Whoami image"}],
 "resolved_artifacts":[{"id":"img","kind":"image","source":%q,"digest":%q,"commit":null,"size_bytes":null}],
 "steps":[{"id":"pull","action":"pull_image","params":{"artifact_id":"img"},"depends_on":[]},
 {"id":"svc","action":"create_service","params":{"service_id":"whoami","image_id":"img","argv":null,"env":[],"mounts":[],
   "network_grant_ids":[],"device_grant_ids":[],"ports":[{"name":"web","protocol":"tcp","container_port":80}],
   "limits":{"memory_max_bytes":67108864,"cpu_max_millis":1000,"pids_max":64}},"depends_on":["pull"]},
 {"id":"start","action":"start_service","params":{"service_id":"whoami"},"depends_on":["svc"]},
 {"id":"inspect","action":"inspect_service","params":{"service_id":"whoami"},"depends_on":["start"]},
 {"id":"check","action":"check_feature","params":{"check_id":"c1","service_id":"whoami"},"depends_on":["inspect"]}],
 "grants":[],
 "limits":{"memory_max_bytes":67108864,"cpu_max_millis":1000,"duration_max_seconds":120,"download_max_bytes":null,"writable_max_bytes":null,"spend_max_micros":0,"currency":"USD"},
 "estimates":{"download_bytes":null,"installed_bytes":null,"writable_bytes":0,"app_cost_micros":0,"installer_cost_micros":0,"currency":"USD"},
 "checks":[{"id":"c1","feature":"Whoami HTTP endpoint","mandatory":true,"kind":"http","fixture":"GET /","expected":"HTTP 200 containing Hostname:",
 "http":{"method":"GET","port_name":"web","path":"/","content_type":null,"body":null,"expect_status":200,"expect_body_contains":"Hostname:"},"cli":null}],
 "retention":{"keep_data_on_remove":true,"persistent_data":[]},
 "recovery":{"rollback":"remove_new","irreversible_migration":false,"backup_resource_id":null},
 "launch":{"interface":"web","service_id":"whoami","port_name":"web","path":"/","argv":null}}`, requestID, evidence, source, now, repository, image))
	decoded, err := contract.DecodeProposal(proposal)
	if err != nil {
		t.Fatal(err)
	}
	request, err := contract.Encode(&contract.Request{SchemaVersion: "atl.request/1", RequestID: requestID, Action: "install", Target: contract.Target{
		Name: namePointer(name), OfficialURL: namePointer(source)}, Goal: "Exercise a real CPU-only HTTP workload", InstallerRouteID: planRoute.ID,
		EnvironmentID: l.Ops.EnvironmentID, Limits: decoded.Limits, Checks: decoded.Checks, ResourceIDs: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	digest := contract.Digest(proposal)
	if err := l.S.DB.Tx(func(tx *sqlite.Tx) error {
		if _, _, err := tx.Exec(`INSERT INTO app(id,name,target_json,management_kind,state,created_at,updated_at)
VALUES(?,?,'{}','pending','assessed',?,?)`, app, name, now, now); err != nil {
			return err
		}
		if _, _, err := tx.Exec(`INSERT INTO operation(id,app_id,action,state,request_sha256,request_json,installer_route_id,
current_revision,current_digest,created_at,updated_at) VALUES(?,?,'install','awaiting_approval',?,?,?,1,?,?,?)`, operation,
			app, contract.Digest(request), string(request), planRoute.ID, digest, now, now); err != nil {
			return err
		}
		if _, _, err := tx.Exec(`INSERT INTO proposal(operation_id,revision,body,sha256,status,created_at) VALUES(?,1,?,?,'current',?)`,
			operation, proposal, digest, now); err != nil {
			return err
		}
		_, _, err := tx.Exec(`INSERT INTO evidence_source(id,operation_id,requested_url,canonical_url,status,retrieved_at,bytes,text_sha256,text)
VALUES(?,?,?,?,200,?,0,?,'Pinned public registry manifest')`, evidence, operation, source, source, now, image)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var response struct{ Operation ops.Op }
	if code := owner.do("POST", "/api/v1/operations/"+operation+"/approve", ops.ApproveBody{Revision: 1, Digest: digest,
		AcknowledgeUnknowns: true}, nil, &response); code != 200 {
		t.Fatalf("normal app approval returned %d", code)
	}
	waitNativeManagedOperation(t, ctx, l, operation)
	var runtimeRecord ops.Runtime
	row, err := l.S.DB.QueryRow("SELECT runtime_json FROM app WHERE id=? AND state='ready'", app)
	if err != nil || json.Unmarshal([]byte(row.Str("runtime_json")), &runtimeRecord) != nil || runtimeRecord.ImageRef != repository+"@"+image {
		t.Fatalf("approved runtime provenance could not be verified: %v", err)
	}
	var preview ops.Preview
	if code := owner.do("POST", "/api/v1/apps/"+app+"/lifecycle/preview", map[string]string{"action": ops.ActUninstall}, nil, &preview); code != 200 {
		t.Fatalf("normal uninstall preview returned %d", code)
	}
	var removal struct {
		ID string `json:"operation_id"`
	}
	if code := owner.do("POST", "/api/v1/lifecycle/previews/"+preview.ID+"/confirm", map[string]string{"digest": preview.Digest},
		map[string]string{"Idempotency-Key": "native-whoami-uninstall"}, &removal); code != 202 {
		t.Fatalf("normal uninstall confirmation returned %d", code)
	}
	waitNativeManagedOperation(t, ctx, l, removal.ID)
	if _, err := l.Eng.ContainerState(ctx, runtimeRecord.ContainerID); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("approved runtime removal could not be observed: %v", err)
	}
	t.Logf("PASS A14 Traefik Whoami v1.11.0 %s installed, verified a real HTTP response, and uninstalled through the owner API", image)
}

func waitNativeManagedOperation(t *testing.T, ctx context.Context, l *Lab, id string) {
	t.Helper()
	wait, stop := context.WithTimeout(ctx, 150*time.Second)
	defer stop()
	for wait.Err() == nil {
		op, err := l.Ops.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if op.State == ops.Succeeded {
			return
		}
		if !ops.Active(op.State) || op.Error != nil {
			t.Fatalf("native managed operation %s: %s %+v", id, op.State, op.Error)
		}
		select {
		case <-wait.Done():
		case <-time.After(200 * time.Millisecond):
		}
	}
	t.Fatalf("native managed operation was not observed to finish: %v", wait.Err())
}

func namePointer(s string) *string { return &s }
