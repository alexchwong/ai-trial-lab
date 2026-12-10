#!/usr/bin/env python3
"""Exercise the packaged ATL control plane on a preflighted disposable engine."""
import argparse
import importlib.util
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import secrets
import tempfile
import time
import urllib.request

from atl_test_engine import preflight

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
                "image": "", "source": f"{official}/tree/{commit}/{fixture}", "storage_path": "", "port": 8080,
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


def wait_operation(api, path, active, seconds):
    deadline = time.monotonic() + seconds
    last = None
    while time.monotonic() < deadline:
        current = api(path)
        op = current["operation"]
        progress = (op["state"], op.get("current_step"))
        if progress != last:
            print(f"{path} {progress[0]} {progress[1] or ''}".rstrip(), flush=True)
            last = progress
        if op["state"] not in active or op.get("error"):
            return current
        time.sleep(1)
    op = current["operation"]
    steps = [(s["action"], s["state"], s.get("error")) for s in current.get("steps", [])]
    raise AssertionError(f"{path} timed out in {op['state']} at {op.get('current_step')}. Steps: {steps}")


def install(api, headers, body, run_id, quick=False):
    build_budget = 460 if body["strategy"] == "railpack" else 150
    if quick:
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
    api(path + "/approve", approval)
    if from_source:
        assert proposal["build"]["strategy"] == body["strategy"], proposal
        if body["strategy"] == "railpack":
            assert proposal["build"]["original_plan_digest"] != proposal["build"]["definition_digest"], proposal
        second = wait_operation(api, path, {"applying", "verifying"}, build_budget + 70 if quick else 600)
        op, runtime = second["operation"], second["proposal"]
        assert op["state"] == "awaiting_approval" and op["revision"] > approval["revision"], op.get("error", op["state"])
        assert runtime["phase"] == "runtime" and runtime["archive_digest"].startswith("sha256:"), runtime
        assert runtime["resolved_artifacts"][0]["digest"] == runtime["image_config_digest"], runtime
        api(path + "/approve", approval, expected=409)
        api(path + "/approve", {"revision": op["revision"], "digest": op["digest"], "acknowledge_unknowns": True})
    verified = wait_operation(api, path, {"applying", "verifying"}, 180 if quick else 340)
    assert verified["operation"]["state"] == "succeeded", verified["operation"]
    if body.get("catalogue_id") == "qdrant" and not quick:
        qdrant_storage(api, verified["operation"]["app_id"], run_id)
    print(f"{body['strategy']} acquisition, runtime approval and functional verification passed", flush=True)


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


def connect(url):
    headers = smoke.owner_session(url)

    def api(path, body=None, expected=None):
        reply = smoke.request(url, "POST" if body is not None else "GET", "/api/v1" + path,
                              headers, None if body is None else json.dumps(body).encode(), timeout=60)
        status, _, data = reply
        if (expected is not None and status != expected) or (expected is None and status >= 300):
            raise AssertionError(f"{path} returned {status}: {data[:1000]!r}")
        return json.loads(data)

    return api, headers


def shared_web(api, fresh):
    plan = api("/webspell")
    if fresh:
        assert plan["state"] == "awaiting_approval", plan
        previous = plan["digest"]
        assert api("/webspell/decline", {"digest": previous})["state"] == "declined"
        api("/webspell/approve", {"digest": previous}, expected=409)
        plan = api("/webspell")
        assert plan["state"] == "declined" and plan["digest"] != previous, plan
    if plan["state"] in {"awaiting_approval", "declined"}:
        api("/webspell/approve", {"digest": "sha256:" + "0" * 64}, expected=409)
        assert api("/webspell/approve", {"digest": plan["digest"]})["state"] == "starting"
        api("/webspell/approve", {"digest": plan["digest"]}, expected=409)
    deadline = time.monotonic() + 200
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


def run_cases(api, headers, source_commit, run_id, quick=False, quick_source="dockerfile"):
    cases = list(source_requests(source_commit)) if source_commit else []
    cases.append({"action": "install", "catalogue_id": "qdrant", "official_url": "https://qdrant.tech",
                  "goal": "List collections", "strategy": "image"})
    failures = []
    for body in cases:
        if quick and body["strategy"] not in ({"railpack"} if quick_source == "railpack" else {"image", "dockerfile"}):
            continue
        try:
            install(api, headers, body, run_id, quick)
        except AssertionError as exc:
            print(f"{body['strategy']} failed: {exc}", flush=True)
            failures.append(body["strategy"])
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
    args = parser.parse_args()
    if args.windows_bootstrap_stdin:
        if args.archive is not None or os.environ.get("RUNNER_ENVIRONMENT") != "github-hosted" or os.name != "nt":
            parser.error("Windows-host qualification requires the disposable GitHub-hosted launcher test")
        api, headers = connect(sys.stdin.readline().strip())
        shared_web(api, not args.resume)
        if not args.shared_only:
            failures = run_cases(api, headers, args.source_commit, secrets.token_hex(8))
            assert not failures, f"Acquisition cases failed: {', '.join(failures)}"
        return
    if args.archive is None:
        parser.error("the native route requires an exact package ZIP")
    env = os.environ.copy()
    root = preflight(env, "resume" if args.resume else "begin")
    env["AILAB_HOME"] = str(root / "lab")
    with tempfile.TemporaryDirectory(prefix="package-", dir=root) as bundle:
        subprocess.run(["unzip", "-q", args.archive, "-d", bundle], check=True)
        binary, = Path(bundle).glob("AI-Trial-Lab-*/ailab")
        with (root / "supervisor.log").open("w") as log:
            child = subprocess.Popen([binary, "supervise"], env=env, stdout=log, stderr=log)
            try:
                url = smoke.wait_for_supervisor(binary, env, child)
                api, headers = connect(url)
                shared_web(api, not args.resume)
                assert "atl_installer_openclaw" not in smoke.docker(env, "ps", "-a", "--format", "{{.Names}}")
                run_id = binary.parent.parent.name
                failures = [] if args.shared_only else run_cases(api, headers, args.source_commit, run_id, args.quick, args.quick_source)
                headers["Idempotency-Key"] = "quit-" + run_id
                api("/quit", {}, expected=202)
                assert child.wait(timeout=75) == 0
                assert not failures, f"Acquisition cases failed: {', '.join(failures)}"
            finally:
                if child.poll() is None:
                    child.terminate()
                    child.wait(timeout=90)
                preflight(env, "checkpoint")


if __name__ == "__main__":
    main()
