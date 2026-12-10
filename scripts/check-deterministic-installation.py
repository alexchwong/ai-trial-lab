#!/usr/bin/env python3
"""Exercise the packaged ATL control plane on a preflighted disposable engine."""
import argparse
import importlib.util
import hashlib
import json
import os
import re
from pathlib import Path
import subprocess
import sys
import secrets
import tempfile
import time
import urllib.request
from urllib.parse import urlencode, urlsplit

from atl_test_engine import preflight
from wsl_phase import start_phase

BASE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("installed_smoke", BASE / "check-installed-shutdown.py")
smoke = importlib.util.module_from_spec(spec)
spec.loader.exec_module(smoke)

REGISTRY_DESTINATIONS = [
    "registry-1.docker.io:443", "auth.docker.io:443", "production.cloudflare.docker.com:443",
    "production.cloudfront.docker.com:443", "docker-images-prod.s3.dualstack.us-east-1.amazonaws.com:443",
    "docker-images-prod.6aa30f8b08e16409b46e0173d6de2f56.r2.cloudflarestorage.com:443",
    "deb.debian.org:80",
]
RAILPACK_DESTINATIONS = [
    "ghcr.io:443", "pkg-containers.githubusercontent.com:443", "mise-versions.jdx.dev:443",
    "nodejs.org:443", "registry.npmjs.org:443",
]


def source_requests(commit):
    official = "https://github.com/alexchwong/ai-trial-lab"
    source = f"https://codeload.github.com/alexchwong/ai-trial-lab/tar.gz/{commit}"
    with urllib.request.urlopen(source, timeout=30) as response:
        data = response.read((32 << 20) + 1)
    if len(data) > 32 << 20:
        raise ValueError("qualification source archive exceeds 32 MiB")
    digest = "sha256:" + hashlib.sha256(data).hexdigest()
    for strategy, path, result in (("dockerfile", "/double/21", "42"), ("railpack", "/is-number/42", '"isNumber":true')):
        fixture = f"scripts/qualification-fixtures/{strategy}"
        yield {
            "action": "install", "goal": "Verify the packaged source-build workflow", "strategy": strategy,
            "recipe": {
                "schema_version": "atl.recipe/1", "id": "check-" + strategy, "version": commit[:12],
                "name": "ATL " + strategy + " qualification", "official_url": official,
                "image": "", "source": f"{official}/tree/{commit}/{fixture}",
                "storage_path": "/state" if strategy == "dockerfile" else "", "port": 8080,
                "build": {"url": source, "archive_digest": digest,
                          "subdirectory": f"ai-trial-lab-{commit}/{fixture}",
                          "dockerfile": "Dockerfile" if strategy == "dockerfile" else "", "target": "",
                          "bases": ["docker.io/library/python:3.12-slim"] if strategy == "dockerfile" else [],
                          "destinations": REGISTRY_DESTINATIONS + (RAILPACK_DESTINATIONS if strategy == "railpack" else [])},
                "check": {"id": "feature", "feature": "Verify the public API arithmetic fixture", "mandatory": True,
                          "kind": "http", "fixture": "GET " + path, "expected": result, "cli": None,
                          "http": {"method": "GET", "port_name": "http", "path": path, "content_type": None,
                                   "body": None, "expect_status": 200, "expect_body_contains": result}},
            },
        }


def wait_operation(api, path, active, seconds, mark=None):
    deadline = time.monotonic() + seconds
    last = None
    while time.monotonic() < deadline:
        current = api(path)
        op = current["operation"]
        progress = (op["state"], op.get("current_step"))
        if progress != last:
            print(f"{path} {progress[0]} {progress[1] or ''}".rstrip(), flush=True)
            if mark:
                mark("operation", state=progress[0], step=progress[1])
            last = progress
        if op["state"] not in active or op.get("error"):
            return current
        time.sleep(1)
    op = current["operation"]
    steps = [(s["action"], s["state"], s.get("error")) for s in current.get("steps", [])]
    raise AssertionError(f"{path} timed out in {op['state']} at {op.get('current_step')}. Steps: {steps}")


def install(api, headers, body, run_id, quick=False, engine_env=None, mark=None, feasibility=None, expected_snapshotter=None):
    hosted_railpack = os.name == "nt" and body["strategy"] == "railpack" and not quick
    build_budget = 90 * 60 if hosted_railpack else 460 if body["strategy"] == "railpack" else 150
    if hosted_railpack:
        body = {**body, "recipe": {**body["recipe"], "build": {
            **body["recipe"]["build"], "build_timeout_seconds": build_budget}}}
    if quick or hosted_railpack:
        body = {**body, "limits": {"memory_max_bytes": None, "cpu_max_millis": None,
                                  "duration_max_seconds": build_budget, "download_max_bytes": None,
                                  "writable_max_bytes": None, "spend_max_micros": 0, "currency": "USD"}}
    headers["Idempotency-Key"] = f"qualification-{run_id}-{body['strategy']}"
    operation = api("/operations", body)
    path = "/operations/" + operation["operation_id"]
    first = wait_operation(api, path, {"researching"}, 240)
    op = first["operation"]
    assert op["state"] == "awaiting_approval", op.get("error", op["state"])
    proposal = first["proposal"]
    from_source = body["strategy"] in {"dockerfile", "railpack"}
    approval = {"revision": op["revision"], "digest": op["digest"], "acknowledge_unknowns": True}
    assert proposal["phase"] == ("build" if from_source else "runtime"), proposal
    if from_source and expected_snapshotter:
        assert proposal["build"].get("worker_snapshotter", "native") == expected_snapshotter, "unexpected worker profile"
    if mark:
        mark("build_approval", operation=path.rsplit("/", 1)[-1], original_plan=proposal["build"]["original_plan_digest"],
             effective_plan=proposal["build"]["definition_digest"], approval_digest=approval["digest"],
             source_archive=proposal["build"]["context_digest"],
             worker=proposal["build"]["worker"], expected_snapshotter=proposal["build"].get("worker_snapshotter", "native"))
    if feasibility:
        feasibility.begin(path, proposal["build"])
        api = feasibility.call
    api(path + "/approve", approval)
    if from_source:
        assert proposal["build"]["strategy"] == body["strategy"], proposal
        if body["strategy"] == "railpack":
            assert proposal["build"]["original_plan_digest"] != proposal["build"]["definition_digest"], proposal
        cleanup_wait = 4 * 60 + 15 if body["strategy"] == "railpack" else 70
        build_wait = build_budget + cleanup_wait if quick else 600
        if not quick and body["strategy"] == "railpack":
            build_wait = 12 * 60
        if hosted_railpack:
            assert proposal["build"]["source"]["build_timeout_seconds"] == build_budget, proposal
            assert proposal["limits"]["duration_max_seconds"] == build_budget, proposal
            build_wait = build_budget + cleanup_wait
        second = wait_operation(api, path, {"applying", "verifying"}, build_wait, mark=mark)
        op, runtime = second["operation"], second["proposal"]
        assert op["state"] == "awaiting_approval" and op["revision"] > approval["revision"], op.get("error", op["state"])
        assert runtime["phase"] == "runtime" and runtime["archive_digest"].startswith("sha256:"), runtime
        assert runtime["resolved_artifacts"][0]["digest"] == runtime["image_config_digest"], runtime
        api(path + "/approve", approval, expected=409)
        if mark:
            mark("runtime_approval", approval_digest=op["digest"], archive=runtime["archive_digest"],
                 image_id=runtime["image_config_digest"], stale_approval_status=409)
        api(path + "/approve", {"revision": op["revision"], "digest": op["digest"], "acknowledge_unknowns": True})
    verified = wait_operation(api, path, {"applying", "verifying"}, 180 if quick else 340, mark=mark)
    if verified["operation"]["state"] != "succeeded":
        if os.environ.get("ATL_WINDOWS_SQLITE_CHECKPOINTS") == "1":
            observe_failed_windows_publish(verified["operation"].get("error") or {})
        raise AssertionError(verified["operation"])
    if body["strategy"] == "dockerfile" and engine_env is not None:
        exact_reinstall(api, headers, verified["operation"]["app_id"], runtime["archive_digest"], engine_env, run_id)
    if body.get("catalogue_id") == "qdrant" and not quick:
        qdrant_storage(api, verified["operation"]["app_id"], run_id)
    if mark:
        app = verified["operation"]["app_id"]
        record = api(f"/apps/{app}/lifecycle")["reinstall_record"]
        installed, = [item["manifest"] for item in api("/apps") if item["id"] == app]
        operation_id = verified["operation"]["id"]
        assert (installed["archive_digest"] == runtime["archive_digest"]
                and installed["image_config_digest"] == runtime["image_config_digest"]
                and installed["artifact_ref"] == record["image_id"]
                and record["verified_operation"] == installed["operation_id"] == operation_id), (
            "installed image or retained archive identity differs from its approved import")
        mark("installed_identity", archive=installed["archive_digest"],
             config=installed["image_config_digest"], engine_image=record["image_id"])
    if os.name == "nt" and from_source:
        check_windows_feature(api, verified["operation"]["app_id"], body, mark, feasibility)
    print(f"{body['strategy']} acquisition, runtime approval and functional verification passed", flush=True)


def check_windows_feature(api, app_id, body, mark, feasibility=None):
    launch = api(f"/apps/{app_id}/launch", {})
    endpoint = launch.get("url") or launch.get("endpoint", "")
    check = body["recipe"]["check"]["http"]
    address = urlsplit(endpoint)
    assert (address.scheme == "http" and address.hostname == "127.0.0.1" and address.port
            and address.username is None and not address.query and not address.fragment
            and address.path in ("", "/", check["path"])), "app is not published on Windows loopback"
    for attempt in range(4):
        try:
            timeout = min(5, feasibility.remaining()) if feasibility else 5
            status, _, response = smoke.request(endpoint, "GET", check["path"], timeout=timeout)
            break
        except (ConnectionError, TimeoutError):
            if attempt == 3:
                raise
            time.sleep(2 ** attempt)
    assert status == 200, status
    if body["strategy"] == "railpack":
        result = json.loads(response)
        assert result.get("isNumber") is True and result.get("dependencyVersion") == "7.0.0", (
            "Windows returned the wrong Railpack feature result or package version")
    else:
        assert check["expect_body_contains"].encode() in response, "Windows returned the wrong Dockerfile feature result"
    if feasibility:
        feasibility.remaining()
    if mark:
        mark("windows_feature_pass", status=status, isNumber=True, locked_dependency="is-number@7.0.0")


def qdrant_storage(api, app_id, run_id):
    launch = api(f"/apps/{app_id}/launch", {})
    endpoint = launch["url"]
    assert endpoint.startswith("http://127.0.0.1:"), endpoint
    fixture = "/collections/atl_qualification_" + hashlib.sha256(run_id.encode()).hexdigest()[:12]
    payload = json.dumps({"vectors": {"size": 3, "distance": "Cosine"}}).encode()
    code, _, response = smoke.request(endpoint, "PUT", fixture, {"Content-Type": "application/json"}, payload)
    assert code == 200 and json.loads(response)["result"] is True, (code, response)
    code, _, response = smoke.request(endpoint, "GET", fixture)
    assert code == 200 and json.loads(response)["result"]["config"]["params"]["vectors"]["size"] == 3, (code, response)
    code, _, response = smoke.request(endpoint, "DELETE", fixture)
    assert code == 200 and json.loads(response)["result"] is True, (code, response)
    print("Qdrant collection create, read and delete passed", flush=True)


def exact_reinstall(api, headers, app_id, digest, env, run_id):
    app_path = f"/apps/{app_id}"
    lab_file = Path(env["AILAB_HOME"]) / "data" / ".staging" / f"image-{digest.removeprefix('sha256:')}.tar"
    assert lab_file.is_file(), digest
    record = api(app_path + "/lifecycle")["reinstall_record"]
    assert re.fullmatch(r"sha256:[0-9a-f]{64}", record["image_id"]), record
    assert len(record["volumes"]) == 1 and record["volumes"][0]["identity"], record
    endpoint = api(app_path + "/launch", {})["url"]
    fixture = b"retained on exact reinstall"
    assert smoke.request(endpoint, "PUT", "/fixture", body=fixture)[0] == 204

    def preview(action):
        return api(app_path + "/lifecycle/preview", {"action": action})

    def apply(plan):
        headers["Idempotency-Key"] = f"qualification-{run_id}-{plan['action']}-{plan['id']}"
        result = api(f"/lifecycle/previews/{plan['id']}/confirm", {"digest": plan["digest"]}, expected=202)
        final = wait_operation(api, "/operations/" + result["operation_id"], {"applying", "verifying"}, 180)
        assert final["operation"]["state"] == "succeeded", final["operation"]

    keep = preview("remove_keep_data")
    retained_archive, = [a for a in keep["inventory"]["preserve"] if a["kind"] == "built_archive"]
    assert retained_archive["name"] == digest and retained_archive["bytes"] > 0, retained_archive
    apply(keep)
    images = smoke.docker(env, "image", "ls", "--quiet", "--no-trunc", "--all").splitlines()
    if record["image_id"] in images:
        smoke.docker(env, "image", "rm", record["image_id"], timeout=60)
    reinstall = preview("reinstall")
    plan = reinstall["reinstall"]
    assert plan["restore_archive"] and not plan["download_required"] and plan["archive_digest"] == digest, plan
    apply(reinstall)
    after = api(app_path + "/lifecycle")["reinstall_record"]
    assert after["image_id"] == record["image_id"] and after["volumes"] == record["volumes"], after
    endpoint = api(app_path + "/launch", {})["url"]
    code, _, response = smoke.request(endpoint, "GET", "/fixture")
    assert code == 200 and response == fixture, (code, response)
    apply(preview("remove_keep_data"))
    discard = preview("delete_retained_data")
    archived, = [a for a in discard["inventory"]["remove"] if a["kind"] == "built_archive"]
    assert archived["name"] == digest, archived
    apply(discard)
    assert not lab_file.exists(), "the final archive was not released after the last installation reference was deleted"
    print("Exact archive reinstall, retained volume data and final archive cleanup passed", flush=True)


def connect(url):
    headers = smoke.owner_session(url)

    def api(path, body=None, expected=None, *, remaining=None, request_timeout=60):
        method = "POST" if body is not None else "GET"
        payload = None if body is None else json.dumps(body).encode()
        attempts = 4 if os.name == "nt" and method == "GET" else 1
        for attempt in range(attempts):
            try:
                timeout = min(request_timeout, remaining()) if remaining else request_timeout
                reply = smoke.request(url, method, "/api/v1" + path, headers, payload, timeout=timeout)
                break
            except (ConnectionError, TimeoutError) as exc:
                if attempt + 1 >= attempts:
                    raise
                print(f"Transient Windows loopback read failure ({type(exc).__name__}); checking again", flush=True)
                time.sleep(min(2 ** attempt, remaining()) if remaining else 2 ** attempt)
        status, _, data = reply
        accepted = expected if isinstance(expected, tuple) else (expected,)
        if (expected is not None and status not in accepted) or (expected is None and status >= 300):
            raise AssertionError(f"{path} returned {status}: {data[:1000]!r}")
        return json.loads(data)

    return api, headers


def quit_packaged(api, leave=False):
    deadline = time.monotonic() + 20
    payload = {"mode": "leave_running"} if leave else {}
    while time.monotonic() < deadline:
        result = api("/quit", payload, expected=(200, 202, 409))
        if result.get("code") == "quit_busy":
            time.sleep(1)
            continue
        assert result.get("code") is None, result
        if not leave:
            return []
        assert result["state"] == "attention_required" and result["shared_web"]["action"] == "stop", result
        targets = result["shared_web"]["targets"]
        assert targets, result
        accepted = api("/quit", {**payload, "review": result["review"]}, expected=202)
        assert accepted["state"] == "shutting_down", accepted
        return [target["identity"] for target in targets]
    raise AssertionError("the supervisor remained busy after the final operation settled")


def shared_web(api, fresh, env=None):
    plan = api("/webspell")
    if fresh:
        assert plan["state"] == "awaiting_approval", plan
        previous = plan["digest"]
        inventory = None
        if env is not None:
            inventory = (smoke.docker(env, "ps", "--all", "--quiet"), smoke.docker(env, "image", "ls", "--all", "--quiet"))
        assert api("/webspell/decline", {"digest": previous})["state"] == "declined"
        api("/webspell/approve", {"digest": previous}, expected=409)
        plan = api("/webspell")
        assert plan["state"] == "declined" and plan["digest"] != previous, plan
        if inventory is not None:
            after = (smoke.docker(env, "ps", "--all", "--quiet"), smoke.docker(env, "image", "ls", "--all", "--quiet"))
            assert inventory == after, "shared service decline changed the container or image inventory"
    if plan["state"] in {"awaiting_approval", "declined"}:
        api("/webspell/approve", {"digest": "sha256:" + "0" * 64}, expected=409)
        assert api("/webspell/approve", {"digest": plan["digest"]})["state"] == "starting"
        api("/webspell/approve", {"digest": plan["digest"]}, expected=409)
    deadline = time.monotonic() + 380
    while time.monotonic() < deadline:
        current = api("/webspell")
        if current["state"] not in {"starting", "windows_verification_pending"}:
            break
        time.sleep(1)
    assert current["state"] == "ready", current
    assert current["mcp_url"].startswith("http://127.0.0.1:")
    assert current["mcp_url"].endswith("/mcp")
    assert current["searxng_url"].startswith("http://127.0.0.1:")
    assert current["mcp_url"].removesuffix("/mcp") != current["searxng_url"]
    print("Shared webSpell, relay and SearXNG host readiness passed", flush=True)
    return current


def check_public_web_functions(shared):
    def mcp_call(name, arguments):
        body = json.dumps({"jsonrpc": "2.0", "id": 1, "method": "tools/call",
                           "params": {"name": name, "arguments": arguments}}).encode()
        headers = {"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
        status, reply_headers, response = smoke.request(shared["mcp_url"], "POST", "/mcp", headers, body, timeout=35)
        assert status == 200, (name, status)
        if reply_headers.get("Content-Type", "").startswith("text/event-stream"):
            response = next((line[5:].strip() for line in response.splitlines() if line.startswith(b"data:")), b"")
        result = json.loads(response)
        assert "error" not in result and "structuredContent" in result.get("result", {}), name
        return result["result"]["structuredContent"]

    for url, phrase in (
        ("https://www.iana.org/help/example-domains", "illustrative examples"),
        ("https://www.w3.org/WAI/ER/tests/xhtml/testfiles/resources/pdf/dummy.pdf", "dummy pdf file"),
    ):
        result = mcp_call("web_page_text", {"url": url, "max_chars": 4000})
        assert result.get("status") == "complete" and phrase in result.get("text", "").lower(), (
            url, result.get("status"), result.get("reason"), result.get("error"))
    print("webSpell fetched and extracted real public HTML and PDF text", flush=True)

    query = "IANA example domain names"
    result = mcp_call("web_search_results", {"query": query})
    sources = result.get("sources", [])
    if sources:
        assert all(entry.get("url", "").startswith(("http://", "https://")) for entry in sources), "invalid webSpell search URL"
        print(f"webSpell returned {len(sources)} real search sources", flush=True)
    else:
        assert result.get("status") in {"ok", "partial", "failed"}, result.get("status")
        print(f"webSpell search returned no sources ({result.get('status')}, {result.get('reason', 'no reason')})", flush=True)

    search_path = "/search?" + urlencode({"q": query, "format": "json"})
    status, _, body = smoke.request(shared["searxng_url"], "GET", search_path, timeout=35)
    if status in (429, 502, 503, 504):
        print(f"Direct SearXNG search reported upstream or availability failure (HTTP {status})", flush=True)
        return
    assert status == 200, ("SearXNG JSON search", status)
    search = json.loads(body)
    assert isinstance(search.get("results"), list), "SearXNG response omitted its results"
    print(f"Direct SearXNG JSON search returned {len(search['results'])} results "
          f"with {len(search.get('unresponsive_engines', []))} unresponsive upstream engines", flush=True)


def observe_failed_windows_publish(error):
    """Check the requested socket on our disposable distro after a bind failure."""
    reason = error.get("reason", "")
    if not re.search(r"address already in use|port is already allocated", reason, re.I):
        return
    port = re.search(r' role="publish" ports="127\.0\.0\.1:(\d{1,5})->\d+/tcp"', reason)
    distro = os.environ.get("ATL_WINDOWS_DIAGNOSTIC_DISTRO", "")
    if not port or not 0 < int(port[1]) < 65536 or distro != "ailab":
        return
    try:
        result = subprocess.run(["wsl.exe", "-d", distro, "-u", "root", "--exec", "/usr/bin/ss",
                                 "-Htnap", "sport", "=", ":" + port[1]],
                                capture_output=True, text=True, errors="replace", timeout=5)
        observation = result.stdout.strip()[:1500] or "no socket observed"
        print(f"Docker publish port {port[1]} observation (ss exit {result.returncode}) {observation}", flush=True)
    except (OSError, subprocess.TimeoutExpired):
        print(f"Docker publish port {port[1]} observation unavailable", flush=True)


def run_cases(api, headers, source_commit, run_id, quick=False, quick_source="dockerfile", engine_env=None, sqlite_probe=None, expected_snapshotter=None):
    cases = list(source_requests(source_commit)) if source_commit else []
    cases.append({"action": "install", "catalogue_id": "qdrant", "official_url": "https://qdrant.tech",
                  "goal": "List collections", "strategy": "image"})
    failures = []
    for body in cases:
        if quick and body["strategy"] not in ({"railpack"} if quick_source == "railpack" else {"image", "dockerfile"}):
            continue
        try:
            install(api, headers, body, run_id, quick, engine_env,
                    expected_snapshotter=expected_snapshotter)
        except (AssertionError, ConnectionError, TimeoutError) as exc:
            if sqlite_probe:
                reason = str(exc)
                if "database disk image is malformed" in reason:
                    first_error = "sqlite_malformed"
                elif "timed out in" in reason or isinstance(exc, TimeoutError):
                    first_error = "timeout"
                else:
                    first_error = "acquisition_failed"
                sqlite_probe(f"{body['strategy']}-first-error", first_error)
                raise
            if not isinstance(exc, AssertionError):
                raise
            print(f"{body['strategy']} failed: {exc}", flush=True)
            failures.append(body["strategy"])
        else:
            if sqlite_probe:
                stage = f"after-{body['strategy']}"
                assert sqlite_probe(stage) == "ok", f"SQLite integrity check failed at {stage}"
    return failures


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("archive", type=Path, nargs="?")
    parser.add_argument("--windows-bootstrap-stdin", action="store_true")
    parser.add_argument("--resume", action="store_true")
    parser.add_argument("--shared-only", action="store_true")
    parser.add_argument("--quick", action="store_true", help="time-boxed Linux diagnosis of a selected acquisition path")
    parser.add_argument("--quick-source", choices=("dockerfile", "railpack"), default="dockerfile")
    parser.add_argument("--source-commit")
    parser.add_argument("--windows-railpack-diagnostic", type=Path)
    parser.add_argument("--overlayfs-feasibility", action="store_true")
    args = parser.parse_args()
    if args.overlayfs_feasibility and not args.windows_railpack_diagnostic:
        parser.error("OverlayFS feasibility requires the Windows Railpack diagnostic")
    if args.windows_railpack_diagnostic and (not args.windows_bootstrap_stdin or args.resume or args.shared_only
                                             or args.quick or not re.fullmatch(r"[a-f0-9]{40}", args.source_commit or "")):
        parser.error("Railpack diagnostics require a fresh, exact Windows candidate")
    if args.windows_bootstrap_stdin:
        if args.archive is not None or os.environ.get("RUNNER_ENVIRONMENT") != "github-hosted" or os.name != "nt":
            parser.error("Windows-host qualification requires the disposable GitHub-hosted launcher test")
        api, headers = connect(sys.stdin.readline().strip())
        expected_snapshotter = os.environ.get("ATL_WINDOWS_EXPECTED_SNAPSHOTTER")
        shared_ready = start_phase("shared-services-reopened" if args.resume else "shared-services-initial-readiness")
        shared_web(api, not args.resume)
        shared_ready()
        if args.windows_railpack_diagnostic:
            from wsl_railpack_evidence import Feasibility, run_diagnostic
            body = next(body for body in source_requests(args.source_commit) if body["strategy"] == "railpack")
            def acquire(mark):
                if not args.overlayfs_feasibility:
                    install(api, headers, body, secrets.token_hex(8), mark=mark, expected_snapshotter=expected_snapshotter)
                    return
                feasibility = Feasibility(api, mark)
                try:
                    install(api, headers, body, secrets.token_hex(8), mark=mark, feasibility=feasibility)
                except Exception:
                    feasibility.cancel()
                    raise

            run_diagnostic(args.windows_railpack_diagnostic, acquire)
        elif not args.shared_only:
            sqlite_probe = None
            if os.environ.get("ATL_WINDOWS_SQLITE_CHECKPOINTS") == "1":
                from wsl_sqlite_evidence import checkpoint
                def sqlite_probe(stage, first_error=None):
                    return checkpoint(os.environ["ATL_WINDOWS_DIAGNOSTIC_DISTRO"], stage, first_error)
                assert sqlite_probe("before-acquisition") == "ok", "SQLite integrity failed before acquisition"
            failures = run_cases(api, headers, args.source_commit, secrets.token_hex(8),
                                 sqlite_probe=sqlite_probe, expected_snapshotter=expected_snapshotter)
            assert not failures, f"Acquisition cases failed: {', '.join(failures)}"
        return
    if args.archive is None:
        parser.error("the native route requires an exact package ZIP")
    env = os.environ.copy()
    admission = "resume" if args.resume or env.get("ATL_TEST_RESUME") == "1" else "begin"
    root = preflight(env, admission)
    env["AILAB_HOME"] = str(root / "lab")
    with tempfile.TemporaryDirectory(prefix="package-", dir=root) as bundle:
        subprocess.run(["unzip", "-q", args.archive, "-d", bundle], check=True)
        binary, = Path(bundle).glob("AI-Trial-Lab-*/ailab")
        with (root / "supervisor.log").open("w") as log:
            child = subprocess.Popen([binary, "supervise"], env=env, stdout=log, stderr=log)
            try:
                url = smoke.wait_for_supervisor(binary, env, child)
                api, headers = connect(url)
                shared = shared_web(api, not args.resume, env)
                if not args.shared_only and (not args.quick or args.quick_source == "dockerfile"):
                    check_public_web_functions(shared)
                assert "atl_installer_openclaw" not in smoke.docker(env, "ps", "-a", "--format", "{{.Names}}")
                run_id = binary.parent.parent.name
                failures = [] if args.shared_only else run_cases(api, headers, args.source_commit, run_id, args.quick, args.quick_source, env)
                headers["Idempotency-Key"] = "quit-" + run_id
                leave = args.quick and args.quick_source == "dockerfile" and not failures
                stopped = quit_packaged(api, leave)
                assert child.wait(timeout=75) == 0
                if stopped:
                    running = set(smoke.docker(env, "ps", "--quiet", "--no-trunc").splitlines())
                    assert not running.intersection(stopped), "shared web services were still running after Quit"
                    assert smoke.docker(env, "ps", "--quiet", "--filter", "label=atl.role=app"), "no app remained running"
                    print("Leave apps running preserved the app and stopped its unused shared services", flush=True)
                assert not failures, f"Acquisition cases failed: {', '.join(failures)}"
            finally:
                if child.poll() is None:
                    child.terminate()
                    child.wait(timeout=90)
                preflight(env, "checkpoint")


if __name__ == "__main__":
    main()
