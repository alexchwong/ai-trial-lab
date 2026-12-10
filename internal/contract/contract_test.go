package contract

import (
	"encoding/json"
	"strings"
	"testing"
)

const digestA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func validRequest() string {
	return `{"schema_version":"atl.request/1","request_id":"req_1","action":"install",
"target":{"name":"whoami","official_url":"https://example.org/whoami","app_id":null},
"goal":"try it","environment_id":"env_local","installer_route_id":"route_local",
"app_route_policy":{"route_id":null,"require_known_billing":true},"resource_ids":[],
"limits":{"memory_max_bytes":null,"cpu_max_millis":null,"duration_max_seconds":600,"download_max_bytes":null,"writable_max_bytes":null,"spend_max_micros":0,"currency":"USD"},
"checks":[{"id":"c1","feature":"echo","mandatory":true,"kind":"http","fixture":"GET /","expected":"200 with Hostname","http":null,"cli":null}]}`
}

// ProposalFixture returns a valid proposal for the CPU app trial (also used
// by other packages' tests through testdata in their own files).
func validProposal() map[string]any {
	var p map[string]any
	_ = json.Unmarshal([]byte(`{"schema_version":"atl.proposal/1","request_id":"req_1","revision":1,
"evidence":[{"source_id":"src_1","url":"https://example.org/whoami","retrieved_at":"2026-12-05T10:00:00Z","claim":"official image"}],
"resolved_artifacts":[{"id":"img","kind":"image","source":"ghcr.io/example/whoami","digest":"`+digestA+`","commit":null,"size_bytes":null}],
"steps":[
 {"id":"pull","action":"pull_image","params":{"artifact_id":"img"},"depends_on":[]},
 {"id":"svc","action":"create_service","params":{"service_id":"app","image_id":"img","argv":null,
   "env":[{"name":"MODE","value":"x","credential_ref":null}],
   "mounts":[{"resource_id":"new-volume:data","target":"/data","mode":"read_write"},{"resource_id":"res_in","target":"/in","mode":"read"}],
   "network_grant_ids":[],"device_grant_ids":[],"ports":[{"name":"web","protocol":"tcp","container_port":80}],
   "limits":{"memory_max_bytes":268435456,"cpu_max_millis":1000,"pids_max":256}},"depends_on":["pull"]},
 {"id":"start","action":"start_service","params":{"service_id":"app"},"depends_on":["svc"]},
 {"id":"check","action":"check_feature","params":{"check_id":"c1","service_id":"app"},"depends_on":["start"]}],
"grants":[{"id":"g_data","resource_id":"new-volume:data","subject":"app_1","mode":"read_write","destination":null,"scope":"runtime"},
          {"id":"g_in","resource_id":"res_in","subject":"app_1","mode":"read","destination":null,"scope":"runtime"}],
"limits":{"memory_max_bytes":268435456,"cpu_max_millis":1000,"duration_max_seconds":600,"download_max_bytes":null,"writable_max_bytes":null,"spend_max_micros":0,"currency":"USD"},
"estimates":{"download_bytes":null,"installed_bytes":null,"writable_bytes":null,"app_cost_micros":0,"installer_cost_micros":null,"currency":"USD"},
"checks":[{"id":"c1","feature":"echo","mandatory":true,"kind":"http","fixture":"GET /","expected":"200 with Hostname",
  "http":{"method":"GET","port_name":"web","path":"/","content_type":null,"body":null,"expect_status":200,"expect_body_contains":"Hostname"},"cli":null}],
"retention":{"keep_data_on_remove":true,"persistent_data":[{"volume":"data","target":"/data","purpose":"state"}]},
"recovery":{"rollback":"remove_new","irreversible_migration":false,"backup_resource_id":null},
"launch":{"interface":"web","service_id":"app","port_name":"web","path":"/","argv":null}}`), &p)
	return p
}

func ctx(t *testing.T) Context {
	r, err := DecodeRequest([]byte(validRequest()))
	if err != nil {
		t.Fatal(err)
	}
	return Context{Request: r, AppID: "app_1", Sources: map[string]bool{"src_1": true},
		Resource: func(id string) (ResourceInfo, bool) {
			switch id {
			case "res_in":
				return ResourceInfo{Kind: "folder", Sensitivity: "normal", Owner: "owner"}, true
			case "res_secret":
				return ResourceInfo{Kind: "folder", Sensitivity: "secret", Owner: "owner"}, true
			case "res_other_vol":
				return ResourceInfo{Kind: "volume", Sensitivity: "private", Owner: "app_2"}, true
			case "res_egress":
				return ResourceInfo{Kind: "destination", Sensitivity: "public", Owner: "atl"}, true
			case "res_gpu":
				return ResourceInfo{Kind: "device", Sensitivity: "normal", Owner: "atl"}, true
			}
			return ResourceInfo{}, false
		}}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

func check(t *testing.T, mutate func(p map[string]any), want string) {
	t.Helper()
	p := validProposal()
	if mutate != nil {
		mutate(p)
	}
	dp, err := DecodeProposal(mustJSON(p))
	if err == nil {
		err = ValidateProposal(dp, ctx(t))
	}
	if want == "" {
		if err != nil {
			t.Fatalf("valid proposal rejected: %v", err)
		}
		return
	}
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("want error containing %q, got %v", want, err)
	}
}

func steps(p map[string]any) []any                { return p["steps"].([]any) }
func step(p map[string]any, i int) map[string]any { return steps(p)[i].(map[string]any) }
func params(p map[string]any, i int) map[string]any {
	return step(p, i)["params"].(map[string]any)
}

func TestProposalValidation(t *testing.T) {
	check(t, nil, "")
	check(t, func(p map[string]any) { p["extra"] = 1 }, "unknown field")
	check(t, func(p map[string]any) { delete(p, "recovery") }, `missing required field "recovery"`)
	check(t, func(p map[string]any) { p["schema_version"] = "atl.proposal/3" }, "must be atl.proposal/1")
	check(t, func(p map[string]any) { p["schema_version"] = "atl.proposal/2" }, `missing required field "phase"`)
	check(t, func(p map[string]any) { p["limits"].(map[string]any)["download_max_bytes"] = -1 }, "must be >= 0")
	check(t, func(p map[string]any) { step(p, 0)["action"] = "run_shell" }, "unsupported value")
	check(t, func(p map[string]any) { step(p, 1)["depends_on"] = []any{"nope"} }, `unknown step "nope"`)
	check(t, func(p map[string]any) { step(p, 0)["depends_on"] = []any{"check"} }, "cycle")
	check(t, func(p map[string]any) {
		p["resolved_artifacts"].([]any)[0].(map[string]any)["digest"] = nil
	}, "pinned by sha256 digest")
	check(t, func(p map[string]any) {
		p["resolved_artifacts"].([]any)[0].(map[string]any)["source"] = "ghcr.io/example/whoami:latest"
	}, "without tag")
	check(t, func(p map[string]any) { params(p, 1)["mounts"].([]any)[1].(map[string]any)["mode"] = "read_write" }, "no runtime-scoped read_write grant")
	check(t, func(p map[string]any) { params(p, 1)["mounts"].([]any)[1].(map[string]any)["target"] = "/etc/x" }, "reserved")
	check(t, func(p map[string]any) { params(p, 1)["privileged"] = true }, "unknown field")
	check(t, func(p map[string]any) {
		p["grants"].([]any)[1].(map[string]any)["resource_id"] = "res_secret"
	}, "secret resources cannot be granted")
	check(t, func(p map[string]any) {
		p["grants"].([]any)[1].(map[string]any)["resource_id"] = "res_other_vol"
	}, "another app's private state")
	check(t, func(p map[string]any) { p["grants"].([]any)[1].(map[string]any)["resource_id"] = "res_unknown" }, "unknown resource")
	check(t, func(p map[string]any) { p["evidence"] = []any{} }, "cite at least one")
	check(t, func(p map[string]any) {
		p["evidence"].([]any)[0].(map[string]any)["source_id"] = "src_x"
	}, "was not retrieved")
	check(t, func(p map[string]any) {
		s := map[string]any{}
		_ = json.Unmarshal(mustJSON(step(p, 1)), &s)
		s["id"] = "svc2"
		s["params"].(map[string]any)["service_id"] = "app2"
		p["steps"] = append(steps(p), s)
	}, "exactly one app service")
	check(t, func(p map[string]any) {
		p["steps"] = append(steps(p), map[string]any{"id": "b", "action": "run_build", "params": map[string]any{}, "depends_on": []any{}})
	}, "source builds are not supported")
	check(t, func(p map[string]any) {
		params(p, 1)["env"] = []any{map[string]any{"name": "API_KEY", "value": "x", "credential_ref": nil}}
	}, "must use a credential reference")
	check(t, func(p map[string]any) { p["checks"].([]any)[0].(map[string]any)["mandatory"] = false }, "made optional")
	check(t, func(p map[string]any) { p["checks"] = []any{} }, `requested check "c1" is missing`)
	check(t, func(p map[string]any) {
		p["grants"] = append(p["grants"].([]any), map[string]any{"id": "g_net", "resource_id": "res_egress", "subject": "app_1", "mode": "connect", "destination": "10.0.0.1:443", "scope": "runtime"})
	}, "public DNS name")
	check(t, func(p map[string]any) {
		p["grants"] = append(p["grants"].([]any), map[string]any{"id": "g_gpu", "resource_id": "res_gpu", "subject": "app_1", "mode": "read_write", "destination": nil, "scope": "runtime"})
	}, "not valid for a device")
	check(t, func(p map[string]any) {
		p["recovery"].(map[string]any)["irreversible_migration"] = true
	}, "irreversible data migrations are blocked")
	check(t, func(p map[string]any) {
		p["recovery"].(map[string]any)["backup_resource_id"] = "res_in"
	}, "backup resources are not supported")
	// Audit: an operation-scoped grant cannot back a persistent mount.
	check(t, func(p map[string]any) {
		p["grants"].([]any)[1].(map[string]any)["scope"] = "operation"
	}, "runtime-scoped read grant")
	// Audit: a plan with no mandatory functional check never validates.
	check(t, func(p map[string]any) {
		p["checks"].([]any)[0].(map[string]any)["mandatory"] = false
	}, "made optional")
	check(t, func(p map[string]any) { params(p, 3)["check_id"] = "zz" }, "unknown check")
	check(t, func(p map[string]any) { p["limits"].(map[string]any)["duration_max_seconds"] = 9999 }, "must keep the requested ceiling")
	// v1.4 §4: declared launch target, exercised by a check.
	check(t, func(p map[string]any) { delete(p, "launch") }, `missing required field "launch"`)
	check(t, func(p map[string]any) { p["launch"].(map[string]any)["port_name"] = "admin" }, "not declared by the service")
	check(t, func(p map[string]any) { p["launch"].(map[string]any)["path"] = "/ui" }, "no http check in the plan exercises")
	check(t, func(p map[string]any) { p["launch"].(map[string]any)["service_id"] = "other" }, "must name the plan's service")
	check(t, func(p map[string]any) {
		p["launch"] = map[string]any{"interface": "cli", "service_id": "app", "port_name": nil, "path": nil, "argv": []any{"tool", "--help"}}
	}, "no cli check in the plan runs the declared argv")
	check(t, func(p map[string]any) {
		p["launch"] = map[string]any{"interface": "api", "service_id": "app", "port_name": "web", "path": nil, "argv": nil}
	}, "")
	// Audit 6a39fbb L1: an api launch path must be the checked path; a web
	// launch needs a GET check (what a browser does).
	check(t, func(p map[string]any) {
		p["launch"] = map[string]any{"interface": "api", "service_id": "app", "port_name": "web", "path": "/v1/models", "argv": nil}
	}, "no http check in the plan exercises")
	check(t, func(p map[string]any) {
		p["checks"].([]any)[0].(map[string]any)["http"].(map[string]any)["method"] = "POST"
	}, "no http check in the plan exercises")
	check(t, func(p map[string]any) { p["limits"].(map[string]any)["spend_max_micros"] = 5 }, "exceeds the authorised allowance")
}

// Audit regression: a request with no mandatory functional check is refused,
// and a report with no mandatory check can never be "pass".
func TestFunctionalCheckRequired(t *testing.T) {
	r := strings.Replace(validRequest(), `"mandatory":true`, `"mandatory":false`, 1)
	if _, err := DecodeRequest([]byte(r)); err == nil || !strings.Contains(err.Error(), "at least one mandatory functional check") {
		t.Fatalf("request without a mandatory check accepted: %v", err)
	}
	empty := Report{Checks: []CheckResult{}}
	if empty.Overall() != "blocked" {
		t.Fatal("a report with no mandatory check passed")
	}
	opt := Report{Checks: []CheckResult{{CheckID: "c", Mandatory: false, Outcome: "pass"}}}
	if opt.Overall() != "blocked" {
		t.Fatal("an optional-only report passed")
	}
}

func TestStrictSyntax(t *testing.T) {
	if _, err := DecodeRequest([]byte(`{"schema_version":"atl.request/1","schema_version":"atl.request/1"}`)); err == nil || !strings.Contains(err.Error(), "duplicate key") {
		t.Fatalf("duplicate key accepted: %v", err)
	}
	if _, err := DecodeRequest([]byte(validRequest() + "{}")); err == nil {
		t.Fatal("trailing data accepted")
	}
	if _, err := DecodeRequest([]byte("\xff")); err == nil {
		t.Fatal("invalid UTF-8 accepted")
	}
	r := strings.Replace(validRequest(), `"action":"install"`, `"action":"configure"`, 1)
	if _, err := DecodeRequest([]byte(r)); err == nil || !strings.Contains(err.Error(), "only the server-issued app_id") {
		t.Fatalf("configure with name accepted: %v", err)
	}
	r = strings.Replace(validRequest(), `https://example.org/whoami`, `http://example.org/whoami`, 1)
	if _, err := DecodeRequest([]byte(r)); err == nil {
		t.Fatal("http URL accepted")
	}
}

func TestEncodeIsStableAndDigestBinds(t *testing.T) {
	dp, err := DecodeProposal(mustJSON(validProposal()))
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateProposal(dp, ctx(t)); err != nil {
		t.Fatal(err)
	}
	a, _ := Encode(dp)
	again, err := DecodeProposal(a)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Encode(again)
	if string(a) != string(b) || Digest(a) != Digest(b) {
		t.Fatal("encoding is not stable")
	}
	again.Steps[0].DependsOn = []string{"x"}
	c, _ := Encode(again)
	if Digest(c) == Digest(a) {
		t.Fatal("digest does not bind the steps")
	}
}

func TestReportOverallAndSchemas(t *testing.T) {
	r := Report{SchemaVersion: VerificationV1, OperationID: "op", Revision: 1, Result: "pass",
		Checks: []CheckResult{{CheckID: "c", Mandatory: true, Expected: "x", Outcome: "untested", At: "2026-12-05T00:00:00Z"}}}
	b, _ := Encode(&r)
	if _, err := DecodeReport(b); err == nil {
		t.Fatal("pass with an untested mandatory check accepted")
	}
	r.Result = r.Overall()
	if r.Result != "blocked" {
		t.Fatal(r.Result)
	}
	b, _ = Encode(&r)
	if _, err := DecodeReport(b); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"request", "proposal", "manifest", "verification_report", "step_params"} {
		if b, err := SchemaFile(n); err != nil || !json.Valid(b) {
			t.Fatalf("schema %s: %v", n, err)
		}
	}
}

func TestOrderBreaksTiesByProposalOrder(t *testing.T) {
	s := []Step{{ID: "c", DependsOn: []string{"a"}}, {ID: "b"}, {ID: "a"}}
	o, err := Order(s)
	if err != nil {
		t.Fatal(err)
	}
	got := o[0].ID + o[1].ID + o[2].ID
	if got != "bac" {
		t.Fatal(got)
	}
}

func TestBuildProposalOmitsRuntimeAuthority(t *testing.T) {
	p := &Proposal{
		SchemaVersion: ProposalV2, Phase: "build", RequestID: "req_1", Revision: 1,
		Limits: Limits{Currency: "USD"}, Estimates: Estimates{Currency: "USD"},
		Build: &BuildPlan{
			Source: BuildSource{URL: "https://example.org/source.tar.gz", ArchiveDigest: digestA,
				Bases: []string{}, Destinations: []string{}},
			Strategy: "dockerfile", Worker: "worker@" + digestA, Frontend: "frontend@" + digestA, Platform: "linux/amd64",
			ContextDigest: digestA, DefinitionDigest: digestA, Images: []BuildImage{},
		},
	}
	body, err := Encode(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeProposal(body); err != nil {
		t.Fatal(err)
	}
	extended := *p.Build
	extended.Source.BuildTimeoutSeconds = 5400
	p.Build = &extended
	extendedBody, err := Encode(p)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeProposal(extendedBody)
	if err != nil || decoded.Build.Source.BuildTimeoutSeconds != 5400 || Digest(extendedBody) == Digest(body) {
		t.Fatalf("explicit worker budget was not bound to the approval: %v", err)
	}
	extended.Source.BuildTimeoutSeconds = 7201
	oversizedBody, err := Encode(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeProposal(oversizedBody); err == nil {
		t.Fatal("accepted a worker budget beyond two hours")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields["launch"] != nil || fields["recovery"] != nil {
		t.Fatalf("build proposal carries runtime fields: %s", body)
	}
	fields["launch"] = json.RawMessage(`{"interface":"api","service_id":"app","port_name":null,"path":null,"argv":null}`)
	body, _ = json.Marshal(fields)
	if _, err := DecodeProposal(body); err == nil {
		t.Fatal("decoded launch authority in a build proposal")
	}
}
