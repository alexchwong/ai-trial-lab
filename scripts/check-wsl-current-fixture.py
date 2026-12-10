#!/usr/bin/env python3
"""Exercise continuity, interruption and cache retention on disposable WSL."""
import hashlib
import json
import os
from pathlib import Path
import runpy
import shutil
import signal
import sqlite3
import subprocess
import sys
import time

scripts = Path(__file__).resolve().parent
sys.path.insert(0, str(scripts))
native = runpy.run_path(str(scripts / "check-lifecycle-candidate.py"))
from atl_test_engine import describe_engine, preflight
from wsl_phase import start_phase

action, binary, *args = sys.argv[1:]
if action == "cycle-cache":
    inventory_ready = start_phase("cycle-preflight-inventory", int(args[0]))
root = preflight(os.environ, "checkpoint" if action in ("verify", "cycle-cache") else "resume")
if action == "cycle-cache":
    inventory_ready()
program = Path(binary)
manifest = json.loads((program.parent.parent / "MANIFEST.json").read_text())
if not manifest["target"].startswith("windows-"):
    raise SystemExit("expected a verified Windows supervisor generation")
manifest["target"] = "linux-" + manifest["target"].split("-", 1)[1]
manifest["files"] = {name.removeprefix("linux/"): digest for name, digest in manifest["files"].items()}
db = Path(os.environ["AILAB_HOME"]) / "config" / "atl.db"
receipt = root / ".wsldata-receipt.json"
cache = root / ".wsl-cache-receipt.json"
interrupted = root / ".wsl-cache-interrupted.json"
docker = native["installed"].docker


def cache_images():
    rows = docker(os.environ, "image", "ls", "--format", "{{.Repository}}:{{.Tag}} {{.ID}} {{.Size}}", "atl/helper")
    return {line.split()[0]: line for line in rows.splitlines()}


def approve_packaged_display(url, headers, source_sha):
    def post(endpoint, payload, timeout, expected=200):
        code, _, body = native["installed"].request(
            url, "POST", "/api/v1/display/" + endpoint, headers, json.dumps(payload).encode(), timeout=timeout)
        result = json.loads(body)
        assert code == expected, f"display/{endpoint}: expected HTTP {expected}, got {code}: {result}"
        return result

    plan = post("plan", {}, 45)
    digest = plan["digest"]
    assert plan["lock_qualified"] is False
    wrong = post("approve", {"digest": "sha256:" + "1" * 64}, 12, expected=409)
    assert wrong.get("code") == "digest_mismatch", wrong
    unacknowledged = post("approve", {"digest": digest}, 12, expected=409)
    assert unacknowledged.get("code") == "lock_unqualified", unacknowledged
    status = post("approve", {"digest": digest, "acknowledge_unqualified": True}, 180)
    ref = plan["reference"] + "@" + digest
    assert status["installed"] is True and status["image"] == ref
    print(json.dumps({"source_sha": source_sha, "browser_artifact": ref, "lock_sha256": plan["lock_sha256"]}),
          flush=True)


def check_session_recovery():
    seeded = start_phase("session-fixture-setup")
    installed = native["installed"]
    env = os.environ
    app = "wsl-session-display"
    network = "atl_app_" + app
    image, _ = native["helper_ref"](manifest)
    status = "{{.Id}}|{{.State.Status}}|{{.State.StartedAt}}"
    legacy = json.loads(receipt.read_text())
    stopped = docker(env, "inspect", "--format", status, legacy["writer"])
    assert "|exited|" in stopped
    lab = docker(env, "volume", "inspect", "--format", '{{index .Labels "atl.lab"}}', "atl_lab_owner")
    assert lab
    token = "wsl-qualification-display-network"
    network_id = docker(env, "network", "create", "--internal", "--label", "atl.app=" + app,
                        "--label", "atl.managed=true", "--label", "atl.lab=" + lab,
                        "--label", "atl.created=" + token, network)
    observed = json.loads(docker(env, "network", "inspect", "--format", "{{json .}}", network_id))
    assert (observed["Id"], observed["Name"], observed["Driver"], observed["Scope"], observed["Internal"]) == (
        network_id, network, "bridge", "local", True)
    assert observed["Labels"]["atl.created"] == token and observed["Labels"]["atl.lab"] == lab
    writer = docker(env, "run", "-d", "--pull=never", "--init", "--read-only", "--cap-drop=ALL",
                    "--security-opt", "no-new-privileges:true", "--network", network, "--network-alias", app + "-web",
                    "--label", "atl.managed=true", "--label", "atl.role=app", "--label", "atl.app=" + app,
                    "--name", "atl_" + app + "_web", image, "fake-app")
    runtime = {
        "service_id": "web", "container_id": writer, "container_name": "atl_" + app + "_web",
        "image_ref": image, "image_id": docker(env, "image", "inspect", "--format", "{{.Id}}", image),
        "network": network, "ports": [{"name": "http", "container_port": 8080}], "private": True,
    }
    recorded_manifest = {
        "schema_version": "atl.manifest/1", "app_id": app, "name": "Disposable display fixture",
        "revision": 1, "management_kind": "managed", "interface_kind": "web", "operation_id": None,
        "observed_version": None, "provider_route": {"observed": "none", "route_id": None},
        "runtime_ids": [writer], "resources": [], "persistent_data": [], "health_checks": [],
        "lifecycle_actions": [], "launch": {"kind": "service", "service_id": "web", "port_name": "http",
                                             "target": "/", "argv": None},
    }
    ordinary = docker(env, "run", "-d", "--pull=never", "--init", "--read-only", "--cap-drop=ALL",
                      "--security-opt", "no-new-privileges:true", "--network=none",
                      "--label", "atl.managed=true", "--label", "atl.role=app", "--label", "atl.app=wsl-ordinary",
                      "--name", "atl_wsl-ordinary_web", image, "fake-app")
    ordinary_runtime = dict(runtime, container_id=ordinary, container_name="atl_wsl-ordinary_web",
                            network="none", ports=[], private=False)
    with sqlite3.connect(db) as sql:
        # The packaged schema-3 display may attach only to a recorded network.
        # Record this disposable app's exact observed boundary before launch.
        config_digest = hashlib.sha256(b'{"driver":"bridge","internal":true}').hexdigest()
        sql.execute("""INSERT INTO owned_object(id,lab_id,engine_id,kind,locator,creation_token,observed_identity,
                      provenance,state,owner_scope,owner_id,expected_config_digest,created_at,updated_at)
                      VALUES(?,?,?,'network',?,?,?,'created','present','app',?,?,datetime('now'),datetime('now'))""",
                    (token, lab, env["ATL_TEST_ENGINE_ID"], network, token, network_id, app, config_digest))
        sql.execute("""INSERT INTO app(id,name,target_json,management_kind,interface_kind,state,private,manifest_json,
                        runtime_json,created_at,updated_at)
                       VALUES(?,'Disposable display','{}','managed','web','ready',1,?,?,datetime('now'),datetime('now'))""",
                    (app, json.dumps(recorded_manifest), json.dumps(runtime)))
        sql.execute("""INSERT INTO app(id,name,target_json,management_kind,interface_kind,state,private,
                        runtime_json,created_at,updated_at)
                       VALUES('wsl-ordinary','Ordinary fixture','{}','managed','web','ready',0,?,datetime('now'),datetime('now'))""",
                    (json.dumps(ordinary_runtime),))
    preflight(env, "checkpoint")
    running = docker(env, "inspect", "--format", status, ordinary)
    assert "|running|" in running
    starting = docker(env, "inspect", "--format", status, writer)
    seeded()
    launch = "/api/v1/apps/" + app + "/launch"

    def display(url, headers):
        code, _, body = installed.request(url, "POST", launch, headers, b"{}", timeout=100)
        parsed = json.loads(body)
        assert code == 200 and parsed.get("kind") == "display", (code, parsed.get("code"), parsed.get("reason"))
        return "/api/v1/display/" + parsed["instance"] + "/ws?ticket=" + parsed["ticket"]

    def refused(url, headers, path):
        code, _, body = installed.request(url, "GET", path, headers)
        assert code == 403 and json.loads(body)["code"] == "display_refused", f"display refusal returned {code}"

    def stop(child, signum):
        start = time.monotonic()
        child.send_signal(signum)
        assert child.wait(timeout=60) == 0, "packaged WSL supervisor failed to drain SIGTERM"
        display_name = "atl_" + app + "_display"
        remaining = docker(env, "ps", "-q", "--filter", "name=" + display_name)
        if remaining:
            with sqlite3.connect(db.as_uri() + "?mode=ro", uri=True) as connection:
                item = connection.execute("SELECT value FROM settings WHERE key=?", ("display.writer:" + app,)).fetchone()
            stopping = bool(item and item[0] and json.loads(item[0]).get("stopping"))
            raise AssertionError(f"display survived SIGTERM after {time.monotonic() - start:.1f}s; "
                                 f"durable stop intent={stopping}; exact display state={docker(env, 'inspect', '--format', '{{.State.Status}}', remaining)}")

    with (root / "session-recovery.log").open("wb") as log:
        ready = start_phase("session-supervisor-start")
        child = subprocess.Popen([program, "supervise"], env=env, stdout=log, stderr=log)
        try:
            url = installed.wait_for_supervisor(program, env, child)
            headers = installed.owner_session(url)
            ready()
            approved = start_phase("session-display-image-approval")
            approve_packaged_display(url, headers, manifest["source"]["commit"])
            approved()
            launched = start_phase("session-display-launch")
            ticket = display(url, headers)
            launched()
            expired = start_phase("session-ticket-expiry")
            time.sleep(122)  # Production tickets expire after two minutes.
            refused(url, headers, ticket)
            expired()
            drained = start_phase("session-refresh-and-sigterm")
            fresh = display(url, headers)
            assert fresh != ticket, "reopen reused the expired private display ticket"
            stop(child, signal.SIGTERM)
            assert docker(env, "inspect", "--format", status, ordinary) == running
            assert docker(env, "inspect", "--format", status, writer) == starting
            assert docker(env, "inspect", "--format", status, legacy["writer"]) == stopped
            drained()
            reopened = start_phase("session-reopen-and-verify")
            preflight(env, "checkpoint")
            child = subprocess.Popen([program, "supervise"], env=env, stdout=log, stderr=log)
            url = installed.wait_for_supervisor(program, env, child)
            new_headers = installed.owner_session(url)
            assert headers["Cookie"] != new_headers["Cookie"], "reopen reused owner authentication"
            refused(url, new_headers, fresh)
            try:
                assert display(url, new_headers) != fresh, "the reopened lab did not mint a new display ticket"
            except AssertionError:
                with sqlite3.connect(db.as_uri() + "?mode=ro", uri=True) as connection:
                    connection.execute("PRAGMA query_only=ON")
                    state = connection.execute(
                        "SELECT state, management_kind, private FROM app WHERE id=?", (app,)).fetchone()
                    reason = connection.execute("SELECT value FROM settings WHERE key=?", ("drift:" + app,)).fetchone()
                    audit = connection.execute(
                        "SELECT max(at) FROM audit_event WHERE action='app.suspended' AND subject=?", (app,)).fetchone()
                    print("ATL_WSL_REOPEN " + json.dumps({
                        "app_state_kind_private": state, "drift_reason": reason, "suspended_at": audit[0],
                    }), flush=True)
                raise
            assert docker(env, "inspect", "--format", status, ordinary) == running
            assert docker(env, "inspect", "--format", status, writer) == starting
            assert docker(env, "inspect", "--format", status, legacy["writer"]) == stopped
            stop(child, signal.SIGTERM)
            reopened()
        finally:
            if child.poll() is None:
                child.kill()
                child.wait(timeout=15)
    preflight(env, "checkpoint")


if action == "seed":
    evidence = native["seed_current_app"](root, os.environ, program, manifest, db)
    evidence["content"] = evidence["content"].decode()
    with receipt.open("x") as file:
        json.dump(evidence, file)
elif action == "verify":
    evidence = json.loads(receipt.read_text())
    evidence["content"] = evidence["content"].encode()
    native["verify_current_app"](os.environ, db, evidence, read_data=True)
    preflight(os.environ, "checkpoint")
elif action == "refuse-unsupported":
    assert not db.exists(), "refusal controls must run before claiming the disposable lab"
    before = describe_engine(os.environ)
    other = root / "unselected-lab"
    result = native["command"](program, dict(os.environ, AILAB_HOME=str(other)), "supervise")
    assert result.returncode != 0 and not other.exists()
    for kind in ("empty", "corrupt", 0, 2, 4):
        if isinstance(kind, int):
            with sqlite3.connect(db) as trial:
                trial.execute("CREATE TABLE sentinel (observed TEXT)")
                trial.execute(f"PRAGMA user_version={kind:d}")
        else:
            db.write_bytes(b"" if kind == "empty" else b"Unrecognized metadata")
        original = db.read_bytes()
        result = native["command"](program, os.environ, "supervise")
        assert result.returncode != 0 and b"metadata_unsupported:" in result.stderr
        assert db.read_bytes() == original and describe_engine(os.environ) == before
        db.unlink()  # remove only the synthetic negative fixture just checked
    preflight(os.environ, "resume")
    print("Preserved empty, corrupt, schema-zero, older and newer metadata without engine mutations.")
elif action == "refuse-missing":
    before = describe_engine(os.environ)
    preserved = db.with_name("atl.db.disposable-verification")
    assert not preserved.exists() and db.is_file()
    db.rename(preserved)
    try:
        result = native["command"](program, os.environ, "supervise")
        assert result.returncode != 0 and b"metadata_unsupported:" in result.stderr
        assert not db.exists() and describe_engine(os.environ) == before
    finally:
        if not db.exists():
            preserved.rename(db)
    preflight(os.environ, "resume")
    print("Preserved an existing claim with missing database and refused to create another lab.")
elif action == "interrupt-after-write":
    # Interrupt the real process after a current-schema write and after the
    # selected daemon created the claim, but before the effect returned.
    wrapper = root / "claim-interruption-bin"
    wrapper.mkdir(mode=0o700)
    if path_script := os.environ.get("ATL_TEST_WSL_DOCKER_PATH"):
        policy = runpy.run_path(path_script)
        docker_path, _ = policy["resolve"]("docker", os.environ["PATH"], Path("/proc/self/mountinfo").read_text())
    else:
        docker_path = shutil.which("docker")
    assert docker_path
    (wrapper / "docker").write_text("""#!/bin/sh
if [ "$1" = volume ] && [ "$2" = create ]; then
    for last do :; done
    if [ "$last" = atl_lab_owner ]; then
        "$ATL_FIXTURE_DOCKER" "$@" || exit "$?"
        touch "$ATL_FIXTURE_BOUNDARY"
        exec sleep 30
    fi
fi
exec "$ATL_FIXTURE_DOCKER" "$@"
""")
    (wrapper / "docker").chmod(0o700)
    reached = root / "claim-made"
    env = dict(os.environ, PATH=str(wrapper) + os.pathsep + os.environ["PATH"],
               ATL_FIXTURE_DOCKER=docker_path, ATL_FIXTURE_BOUNDARY=str(reached))
    before = describe_engine(os.environ)["inventory"]
    with (root / "interrupted-write.log").open("wb") as log:
        supervisor = subprocess.Popen([program, "supervise"], env=env, stdout=log, stderr=log)
        try:
            native["await_file"](reached, supervisor)
            with sqlite3.connect(db.as_uri() + "?mode=ro", uri=True) as sql:
                assert sql.execute("PRAGMA user_version").fetchone()[0] == 4
                binding = json.loads(sql.execute("SELECT value FROM settings WHERE key='lifecycle.lab_binding'").fetchone()[0])
                assert binding["state"] == "claim_intent"
        finally:
            if supervisor.poll() is None:
                supervisor.kill()
            supervisor.wait(timeout=15)
    after = describe_engine(os.environ)["inventory"]
    assert [x[0] for x in after["volumes"]] == ["atl_lab_owner"]
    assert all(after[key] == before[key] for key in ("containers", "networks", "images"))
    preflight(os.environ, "checkpoint")
    print("Interrupted the exact supervisor after a current-schema write and actual claim creation before receipt.")
elif action == "init-cache":
    previous, _ = native["helper_ref"](manifest)
    legacy_alias = native["LEGACY_ALIAS"]
    starting_cache = cache_images()
    assert starting_cache.pop(previous, None), "exact candidate helper is absent"
    docker(os.environ, "image", "tag", previous, legacy_alias)
    sentinel = docker(os.environ, "volume", "create", "qualification-wsl-foreign-sentinel")
    retained = Path(os.environ["AILAB_HOME"]) / "data" / "qualification-retained.txt"
    retained.write_bytes(b"Retained disposable test data across WSL package changes.\n")
    with cache.open("x") as file:
        json.dump({
            "previous": previous,
            "claim": native["volume_identity"](os.environ, "atl_lab_owner"),
            "legacy": docker(os.environ, "image", "inspect", "--format", "{{.Id}}", legacy_alias),
            "starting_cache": starting_cache,
            "sentinel": native["volume_identity"](os.environ, sentinel),
            "file": native["digest_file"](retained),
        }, file)
    preflight(os.environ, "checkpoint")
elif action == "interrupt-cache":
    saved = json.loads(cache.read_text())
    env, reached = native["hold_removal"](root, os.environ, saved["previous"])
    with (root / "interrupted-cache.log").open("wb") as log:
        supervisor = subprocess.Popen([program, "supervise"], env=env, stdout=log, stderr=log)
        try:
            url = native["installed"].wait_for_supervisor(program, env, supervisor)
            headers = native["installed"].owner_session(url)
            path = native["MAINTENANCE"] + "/cleanup_unused"
            owner = native["owner_request"]
            plan = owner(url, headers, "POST", path + "/preview", 200, {})
            assert [target["Locator"] for target in plan["preview"]] == [saved["previous"]]
            owner(url, headers, "POST", path + "/confirm", 202, {"id": plan["id"], "digest": plan["digest"]},
                  "wsl-cache-interrupted")
            native["await_file"](reached, supervisor)
            with interrupted.open("x") as file:
                json.dump(plan["id"], file)
        finally:
            if supervisor.poll() is None:
                supervisor.kill()
            supervisor.wait(timeout=15)
    preflight(os.environ, "checkpoint")
    print("PASS A27 process interrupted after the daemon removed the exact approved cache reference")
elif action == "cycle-cache":
    cycle = int(args[0])
    cleanup = start_phase("cycle-helper-cache-cleanup", cycle)
    saved = json.loads(cache.read_text())
    legacy = json.loads(receipt.read_text())
    legacy["content"] = legacy["content"].encode()
    owner = native["owner_request"]
    current, helper = native["helper_ref"](manifest)
    url = subprocess.check_output([program, "url"], text=True, timeout=20).strip()
    headers = native["installed"].owner_session(url)
    path = native["MAINTENANCE"] + "/cleanup_unused"
    if cycle == 2:
        native["verify_cache"](url, headers, json.loads(interrupted.read_text()), True)
        print("PASS A27 cache removal recovered by observation without replay")
    else:
        plan = owner(url, headers, "POST", path + "/preview", 200, {})
        assert [target["Locator"] for target in plan["preview"]] == [saved["previous"]]
        owner(url, headers, "POST", path + "/confirm", 202, {"id": plan["id"], "digest": plan["digest"]},
              f"wsl-cache-cycle-{cycle}")
        native["verify_cache"](url, headers, plan["id"], False)
    cleanup()
    retained = start_phase("cycle-verify-retained-data", cycle)
    images = cache_images()
    starting_cache = saved["starting_cache"]
    assert set(images) == {current, native["LEGACY_ALIAS"], *starting_cache}, images
    assert all(images[ref] == before for ref, before in starting_cache.items()), images
    assert native["volume_identity"](os.environ, "qualification-wsl-foreign-sentinel") == saved["sentinel"]
    assert native["volume_identity"](os.environ, "atl_lab_owner") == saved["claim"]
    assert native["digest_file"](Path(os.environ["AILAB_HOME"]) / "data" / "qualification-retained.txt") == saved["file"]
    assert docker(os.environ, "image", "inspect", "--format", "{{.Id}}", native["LEGACY_ALIAS"]) == saved["legacy"]
    native["verify_current_app"](os.environ, db, legacy, read_data=True)
    retained()
    if cycle == 10:
        foreign = start_phase("cycle-verify-foreign-cache", cycle)
        protected = native["check_legacy_cache"](root, os.environ, url, headers, saved["legacy"],
                                                  "qualification/foreign:keep-wsl", sorted(starting_cache),
                                                  allow_protected=True)
        images = cache_images()
        assert set(images) == {current} | protected, images
        foreign()
    saved["previous"] = current
    cache.write_text(json.dumps(saved))
    inventory = start_phase("cycle-checkpoint-inventory", cycle)
    preflight(os.environ, "checkpoint")
    inventory()
    print(f"PASS A26 WSL cycle {cycle}/10 helper {helper}, cache: {', '.join(sorted(images.values()))}")
elif action == "session-recovery":
    check_session_recovery()
else:
    raise SystemExit("unknown WSL migration fixture action")
