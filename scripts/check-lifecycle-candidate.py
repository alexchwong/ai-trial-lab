#!/usr/bin/env python3
"""Exercise an exact native Linux lifecycle candidate with isolated current-schema metadata."""
import argparse
from contextlib import closing
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import secrets
import shutil
import sqlite3
import subprocess
import tarfile
import tempfile
import time
import zipfile

from atl_test_engine import docker_argv, preflight

spec = importlib.util.spec_from_file_location("installed_fixture", Path(__file__).with_name("check-installed-shutdown.py"))
installed = importlib.util.module_from_spec(spec)
spec.loader.exec_module(installed)

MAINTENANCE = "/api/v1/maintenance/lab"
LEGACY_ALIAS = "atl/helper:legacy-qualification"


def extract(archive, folder, disposition):
    with zipfile.ZipFile(archive) as package:
        manifest_path, = [n for n in package.namelist() if n.endswith("/MANIFEST.json")]
        manifest = json.loads(package.read(manifest_path))
        assert manifest["safety_disposition"] == disposition
        package.extractall(folder)
    binary = folder / Path(manifest_path).parent / "ailab"
    binary.chmod(0o755)
    return binary, manifest


def command(binary, env, *args):
    return subprocess.run([binary, *args], env=env, check=False, capture_output=True, timeout=65)


def require(command_result, expected):
    if bool(command_result.returncode == 0) != expected:
        raise RuntimeError("unexpected launcher status: " + command_result.stderr.decode(errors="replace")[:500])
    return command_result


def verify_supervisor(binary, env, ready):
    with tempfile.TemporaryFile() as log, subprocess.Popen([binary, "supervise"], env=env, stdout=log, stderr=log) as process:
        try:
            deadline = time.monotonic() + 90
            while time.monotonic() < deadline:
                if process.poll() is not None:
                    break
                if command(binary, env, "running-identity").returncode == 0 and ready():
                    return
                time.sleep(0.3)
            log.seek(0)
            raise RuntimeError("supervisor did not reach the expected state: " + log.read(1500).decode(errors="replace"))
        finally:
            if process.poll() is None:
                process.terminate()
                if process.wait(timeout=65) != 0:
                    raise RuntimeError("fixture supervisor did not close cleanly")


def schema(db):
    with closing(sqlite3.connect(db.as_uri() + "?mode=ro", uri=True)) as connection:
        return connection.execute("PRAGMA user_version").fetchone()[0]


def claim_absent(env):
    p = subprocess.run(docker_argv(env, "--host", env["DOCKER_HOST"], "volume", "inspect", "atl_lab_owner"),
                       env=env, capture_output=True, text=True, timeout=20)
    return p.returncode != 0 and "no such volume" in p.stderr.lower()


def owner_request(url, headers, method, path, expected, body=None, key=None):
    if key:
        headers = {**headers, "Idempotency-Key": key}
    status, _, data = installed.request(url, method, path, headers,
                                        None if body is None else json.dumps(body), timeout=25)
    assert status == expected, f"{path}: expected HTTP {expected}, got {status} ({data[:400]!r})"
    return json.loads(data)


def await_file(marker, child, timeout=30):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline and child.poll() is None:
        if marker.exists():
            return
        time.sleep(0.1)
    raise RuntimeError("Docker removal did not reach the interruption boundary")


def hold_removal(root, env, exact_ref, kind="image"):
    bindir = root / f"{kind}-interruption-bin"
    bindir.mkdir(exist_ok=True)
    marker = bindir / "target-removed"
    assert not marker.exists(), "an earlier fixture already reached this interruption boundary"
    wrapper = bindir / "docker"
    wrapper.write_text('''#!/bin/sh
if [ "$ATL_FIXTURE_REMOVE_KIND" = marker ] && [ "$#" = 3 ] && [ "$1" = volume ] && [ "$2" = rm ] && [ "$3" = "$ATL_FIXTURE_REMOVED_REF" ]; then
    touch "$ATL_FIXTURE_REMOVE_MARKER"
    exec sleep 15
fi
if { [ "$ATL_FIXTURE_REMOVE_KIND" = image ] && [ "$#" = 4 ] && [ "$1" = image ] && [ "$2" = rm ] && [ "$3" = --no-prune ] && [ "$4" = "$ATL_FIXTURE_REMOVED_REF" ]; } ||
   { [ "$ATL_FIXTURE_REMOVE_KIND" = container ] && [ "$#" = 2 ] && [ "$1" = rm ] && [ "$2" = "$ATL_FIXTURE_REMOVED_REF" ]; }; then
    "$ATL_FIXTURE_REAL_DOCKER" "$@" || exit "$?"
    touch "$ATL_FIXTURE_REMOVE_MARKER"
    exec sleep 15
fi
exec "$ATL_FIXTURE_REAL_DOCKER" "$@"
''', encoding="utf-8")
    wrapper.chmod(0o700)
    real_docker = shutil.which("docker", path=env["PATH"])
    assert real_docker, "Docker unavailable for removal interruption"
    return {**env, "PATH": str(bindir) + os.pathsep + env["PATH"],
            "ATL_FIXTURE_REAL_DOCKER": real_docker, "ATL_FIXTURE_REMOVED_REF": exact_ref,
            "ATL_FIXTURE_REMOVE_MARKER": str(marker), "ATL_FIXTURE_REMOVE_KIND": kind}, marker


def digest_file(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def helper_ref(manifest):
    digest = manifest["files"]["ailab-helper-" + manifest["target"]]
    return f"atl/helper:{manifest['version']}-{digest[:16]}", digest


def volume_identity(env, name):
    return hashlib.sha256(installed.docker(env, "volume", "inspect", name).encode()).hexdigest()


def verify_cache(url, headers, attempt, interrupted):
    path = MAINTENANCE + "/status/" + attempt
    deadline = time.monotonic() + 25
    while time.monotonic() < deadline:
        response = owner_request(url, headers, "GET", path, 200)
        if response["state"] != "running":
            assert response["state"] == "succeeded", response
            result, = response["result"]
            assert result["outcome"] == "absent", response
            if interrupted:
                assert result["reason"] == "observed absent after interruption", response
            return
        time.sleep(0.2)
    raise RuntimeError("cache cleanup did not finish")


def check_legacy_cache(root, env, url, headers, legacy_identity, foreign_alias, extra_references=(),
                       allow_protected=False):
    unique = "atl/helper:unique-qualification"
    installed.docker(env, "image", "tag", LEGACY_ALIAS, foreign_alias)
    marker = root / "legacy-cache-fixture.txt"
    marker.write_text("An isolated, uniquely tagged cache fixture.\n", encoding="utf-8")
    archive = root / "legacy-cache-fixture.tar"
    with tarfile.open(archive, "w") as image:
        image.add(marker, arcname="qualification-marker")
    installed.docker(env, "import", str(archive), unique)
    stopped = installed.docker(env, "create", "--pull=never", "--network=none", "--read-only", "--cap-drop=ALL", LEGACY_ALIAS)
    path = MAINTENANCE + "/cleanup_legacy_cache"
    selection = {"legacy_image_references": [LEGACY_ALIAS, unique, *extra_references]}
    expected = set(selection["legacy_image_references"])
    try:
        images = owner_request(url, headers, "GET", MAINTENANCE + "/legacy-cache", 200)
        alias, = [image for image in images if image["reference"] == LEGACY_ALIAS]
        assert alias["disposition"] == "preserved" and foreign_alias in alias["aliases"], alias
        owner_request(url, headers, "POST", path + "/preview", 409, selection)
        assert installed.docker(env, "container", "inspect", "--format", "{{.Id}}", stopped) == stopped
    finally:
        installed.docker(env, "container", "rm", stopped)

    observations = {image["reference"]: image for image in
                    owner_request(url, headers, "GET", MAINTENANCE + "/legacy-cache", 200)}
    assert expected <= observations.keys(), observations
    protected = {ref: observations[ref] for ref in expected if observations[ref]["disposition"] == "preserved"}
    if protected:
        # Engines can report immutable digest aliases even for locally
        # imported images. Removing their tag may also remove that alias.
        assert allow_protected, protected
        for ref, image in protected.items():
            assert image["reason"] in {
                "Docker could remove another reference together with this reference.",
                "The ownership or recovery ledger protects this image.",
            }, image
            owner_request(url, headers, "POST", path + "/preview", 409, {"legacy_image_references": [ref]})
            print(f"PASS A26 legacy reference preserved {ref} {image['identity']}: {image['reason']}", flush=True)
    eligible = expected - protected.keys()
    if eligible:
        plan = owner_request(url, headers, "POST", path + "/preview", 200, {"legacy_image_references": sorted(eligible)})
        selected = {image["reference"]: image for image in plan["preview"]["Images"]}
        assert set(selected) == eligible
        if unique in eligible:
            assert selected[unique]["possible_loss"] and selected[unique]["redownload"] == "unavailable"
        checked = {"id": plan["id"], "digest": plan["digest"]}
        loss = sorted(ref for ref, image in selected.items() if image["possible_loss"])
        if loss:
            owner_request(url, headers, "POST", path + "/confirm", 409, checked, "legacy-no-loss-consent")
        checked["acknowledged_loss"] = loss
        owner_request(url, headers, "POST", path + "/confirm", 202, checked, "legacy-confirmed")
        deadline = time.monotonic() + 20
        while time.monotonic() < deadline:
            status = owner_request(url, headers, "GET", MAINTENANCE + "/status/" + plan["id"], 200)
            if status["state"] != "running":
                assert status["state"] == "succeeded", status
                assert {item["Locator"] for item in status["result"] if item["Outcome"] == "absent"} == eligible
                break
            time.sleep(0.2)
        else:
            raise RuntimeError("legacy cache cleanup did not finish")
        print(f"PASS A26 removed {len(eligible)} exact legacy refs with explicit consent for {len(loss)} unique images", flush=True)
    retained = {image["reference"]: image for image in
                owner_request(url, headers, "GET", MAINTENANCE + "/legacy-cache", 200)}
    assert all(retained.get(ref) == observed for ref, observed in protected.items()), retained
    assert installed.docker(env, "image", "inspect", "--format", "{{.Id}}", foreign_alias) == legacy_identity
    print("PASS A26 preserved the foreign alias and refused a stopped consumer", flush=True)
    return set(protected)


def approval(url, headers, action, body, key):
    path = MAINTENANCE + "/" + action
    plan = owner_request(url, headers, "POST", path + "/preview", 200, body)
    owner_request(url, headers, "POST", path + "/confirm", 202, {"id": plan["id"], "digest": plan["digest"]}, key + "-" + plan["id"])
    return plan["id"]


def cleanup_receipt(url, headers, id):
    deadline = time.monotonic() + 35
    while time.monotonic() < deadline:
        status = owner_request(url, headers, "GET", f"{MAINTENANCE}/status/{id}", 200)
        if status["state"] != "running":
            return status
        time.sleep(0.2)
    raise RuntimeError("lab maintenance did not settle")


def read_retained_volume(env, foreign_image, volume):
    verifier = installed.docker(env, "run", "--detach", "--pull=never", "--network=none", "--read-only",
                                "--mount", f"type=volume,source={volume},target=/data,readonly", foreign_image, "fake-app")
    try:
        contents = subprocess.check_output(docker_argv(env, "cp", verifier + ":/data/marker", "-"), env=env, timeout=20)
        with tarfile.open(fileobj=io.BytesIO(contents)) as archive:
            return archive.extractfile("marker").read()
    finally:
        installed.docker(env, "kill", "--signal", "TERM", verifier)
        installed.docker(env, "wait", verifier)
        installed.docker(env, "rm", verifier)


def seed_current_app(root, env, binary, manifest, db):
    # Fixture construction only, after guarded fresh claim admission. Record
    # the independently observed current-schema identities of a stopped app.
    suffix = hashlib.sha256(str(root).encode()).hexdigest()[:12]
    image = "qualification/current:stopped-" + suffix
    helper = binary.with_name("ailab-helper-" + manifest["target"])
    with tempfile.NamedTemporaryFile(dir=root, suffix=".tar") as archive_file:
        with tarfile.open(archive_file.name, "w") as archive:
            entry = archive.gettarinfo(str(helper), arcname="atl-helper")
            entry.mode = 0o755
            with helper.open("rb") as contents:
                archive.addfile(entry, contents)
        installed.docker(env, "import", "--change", 'ENTRYPOINT ["/atl-helper"]', archive_file.name, image)
    app, operation = "current-app-" + suffix, "current-install-" + suffix
    volume, name = "atl_current_data_" + suffix, "atl_current_app_" + suffix
    content = b"Application bytes from the current-schema volume.\n"
    installed.docker(env, "volume", "create", "--label", "atl.managed=true", "--label", f"atl.app={app}",
                     "--label", f"atl.created={operation}", volume)
    installed.docker(env, "run", "--rm", "--pull=never", "--network=none", "--read-only",
                     "--mount", f"type=volume,source={volume},target=/data", image, "write-file", "/data/marker", content.decode().strip())
    writer = installed.docker(env, "create", "--pull=never", "--network=none", "--init", "--read-only", "--cap-drop=ALL",
                              "--security-opt", "no-new-privileges:true", "--name", name, "--label", "atl.managed=true",
                              "--label", f"atl.app={app}", "--label", "atl.role=app", "--label", f"atl.operation={operation}",
                              "--mount", f"type=volume,source={volume},target=/data", image, "fake-app")
    installed.docker(env, "start", writer)
    installed.docker(env, "kill", "--signal", "TERM", writer)
    installed.docker(env, "wait", writer)
    last_start = installed.docker(env, "container", "inspect", "--format", "{{.State.StartedAt}}", writer)
    recorded = {"operation_id": operation, "revision": 1, "container_name": name, "container_id": writer,
                "image_ref": image, "image_id": installed.docker(env, "image", "inspect", "--format", "{{.Id}}", image),
                "network": "none", "volumes": [{"name": volume, "target": "/data", "identity":
                    installed.docker(env, "volume", "inspect", "--format", "{{.CreatedAt}}", volume) + "|" + operation}]}
    with closing(sqlite3.connect(db)) as sql, sql:
        sql.execute("""INSERT INTO app(id,name,target_json,management_kind,state,runtime_json,created_at,updated_at)
VALUES(?,'Stopped current-schema fixture','{}','managed','stopped',?,datetime('now'),datetime('now'))""", (app, json.dumps(recorded)))
        sql.execute("""INSERT INTO operation(id,app_id,action,state,request_sha256,request_json,created_at,updated_at)
VALUES(?,?,'install','succeeded','current-schema-fixture','{}',datetime('now'),datetime('now'))""", (operation, app))
        lab = installed.docker(env, "volume", "inspect", "--format", '{{index .Labels "atl.lab"}}', "atl_lab_owner")
        assert schema(db) == 4 and lab
        for kind, locator, observed, provenance, token in (
            ("container", name, writer, "created", operation),
            ("volume", volume, recorded["volumes"][0]["identity"], "created", operation),
            ("image_ref", image, recorded["image_id"], "borrowed", ""),
        ):
            sql.execute("""INSERT INTO owned_object(id,lab_id,engine_id,kind,locator,creation_token,observed_identity,
                provenance,state,owner_scope,owner_id,source_operation_id,expected_config_digest,created_at,updated_at)
                VALUES(?,?,?,?,?,?,?,?,'present','app',?,?,?,datetime('now'),datetime('now'))""",
                        (operation + "-" + kind, lab, env["ATL_TEST_ENGINE_ID"], kind, locator, token, observed,
                         provenance, app, operation, hashlib.sha256(observed.encode()).hexdigest()))
    credential = db.with_name("secrets.env")
    with credential.open("x") as file:
        file.write("ATL_DISPOSABLE_CREDENTIAL=synthetic-current-state\n")
    credential.chmod(0o600)
    with closing(sqlite3.connect(db)) as sql, sql:
        sql.execute("INSERT INTO settings(key,value,version) VALUES('qualification.continuity','saved-current-setting',1)")
    preflight(env, "checkpoint")
    return {"db_inode": db.stat().st_ino, "credential_sha256": digest_file(credential),
            "writer": writer, "name": name, "volume": volume, "identity": volume_identity(env, volume),
            "image": image, "image_id": recorded["image_id"], "content": content, "last_start": last_start}


def verify_current_app(env, db, legacy, read_data=False):
    status = installed.docker(env, "container", "inspect", "--format", "{{.State.Status}}|{{.State.StartedAt}}", legacy["writer"])
    assert status == "exited|" + legacy["last_start"], status
    assert volume_identity(env, legacy["volume"]) == legacy["identity"]
    assert db.stat().st_ino == legacy["db_inode"]
    assert digest_file(db.with_name("secrets.env")) == legacy["credential_sha256"]
    with closing(sqlite3.connect(db.as_uri() + "?mode=ro", uri=True)) as sql:
        assert sql.execute("SELECT value,version FROM settings WHERE key='qualification.continuity'").fetchone() == (
            "saved-current-setting", 1)
        found = sql.execute("""SELECT kind,provenance,observed_identity FROM owned_object
WHERE locator IN (?,?,?) AND state='present' ORDER BY kind""", (legacy["name"], legacy["volume"], legacy["image"])).fetchall()
        assert [(kind, provenance) for kind, provenance, _ in found] == [
            ("container", "created"), ("image_ref", "borrowed"), ("volume", "created")], found
        assert found[0][2] == legacy["writer"] and found[1][2] == legacy["image_id"], found
    if read_data:
        assert read_retained_volume(env, legacy["image"], legacy["volume"]) == legacy["content"]


def check_packaged_stop_all(url, headers, env, owned, foreign, key):
    path = "/api/v1/maintenance/shutdown"
    attempt = owner_request(url, headers, "POST", path, 202, {}, key)
    deadline = time.monotonic() + 40
    while time.monotonic() < deadline:
        status = owner_request(url, headers, "GET", path + "/" + attempt["id"], 200)
        if status["state"] != "running":
            assert status["state"] == "succeeded", status
            observed = {target["identity"]: target["observed"]["outcome"] for target in status["result"]["targets"]}
            assert all(observed.get(cid) == "stopped" for cid in owned), observed
            assert installed.docker(env, "container", "inspect", "--format", "{{.State.Running}}", foreign) == "true"
            for cid in owned:
                assert installed.docker(env, "container", "inspect", "--format", "{{.State.Status}}", cid) == "exited"
            print("PASS A15 packaged Stop all observed the app and every optional role stopped and preserved the foreign service", flush=True)
            return
        time.sleep(0.2)
    raise RuntimeError("Stop all did not settle on the disposable engine")


def check_packaged_leave_running(root, env, binary, db, writer, foreign):
    verify_supervisor(binary, env, lambda: installed.docker(env, "container", "inspect", "--format",
                                                            "{{.State.Running}}", writer) == "true")
    with closing(sqlite3.connect(db.as_uri() + "?mode=ro", uri=True)) as sql:
        receipt, = sql.execute("SELECT value FROM settings WHERE key='shutdown.receipt'").fetchone()
    signaled = json.loads(receipt)
    assert signaled["mode"] == "os_signal" and not signaled["stopped_all"]
    assert signaled["engine_observation"] == "observed" and writer in {item["identity"] for item in signaled["survivors"]}
    assert installed.docker(env, "container", "inspect", "--format", "{{.State.Running}}", writer) == "true"
    preflight(env, "resume")
    with (root / "leave-running.log").open("w") as log:
        child = subprocess.Popen([binary, "supervise"], env=env, stdout=log, stderr=log)
        try:
            url = installed.wait_for_supervisor(binary, env, child)
            owner_request(url, installed.owner_session(url), "POST", "/api/v1/quit", 202, {"mode": "leave_running"})
            assert child.wait(timeout=50) == 0
        finally:
            if child.poll() is None:
                child.terminate()
                child.wait(timeout=65)
    with closing(sqlite3.connect(db.as_uri() + "?mode=ro", uri=True)) as sql:
        receipt, = sql.execute("SELECT value FROM settings WHERE key='shutdown.receipt'").fetchone()
    saved = json.loads(receipt)
    survivors = {item["identity"] for item in saved["survivors"]}
    assert saved["engine_observation"] == "observed" and saved["state"] == "closed" and not saved["stopped_all"]
    assert writer in survivors and foreign not in survivors
    for cid in (writer, foreign):
        assert installed.docker(env, "container", "inspect", "--format", "{{.State.Running}}", cid) == "true"
    preflight(env, "resume")
    print("PASS A17 packaged SIGTERM and explicit leave-running preserved the ordinary writer with an observed survivor receipt", flush=True)


def check_lab_cleanup(root, env, binary, manifest, foreign, foreign_identity, foreign_image, legacy=None):
    # Seed one already-recorded application boundary while the supervisor is closed.
    image, _ = helper_ref(manifest)
    lab = installed.docker(env, "volume", "inspect", "--format", '{{index .Labels "atl.lab"}}', "atl_lab_owner")
    marker_identity = volume_identity(env, "atl_lab_owner")
    db = Path(env["AILAB_HOME"]) / "config" / "atl.db"
    suffix = hashlib.sha256(str(root).encode()).hexdigest()[:12]
    name, volume = "atl_qualification_writer_" + suffix, "atl_qualification_data_" + suffix
    app, volume_object = "qualification-writer-" + suffix, "qualification-volume-" + suffix
    content = b"Verified retained data from a real Docker volume.\n"
    with closing(sqlite3.connect(db.as_uri() + "?mode=ro", uri=True)) as sql:
        recorded = sql.execute("SELECT observed_identity FROM owned_object WHERE id=? AND lab_id=? AND state='present'",
                               (app, lab)).fetchone()
    if recorded is not None:
        writer = recorded[0]
        observed = installed.docker(env, "container", "inspect", "--format",
                                    '{{.Id}}|{{.Name}}|{{index .Config.Labels "atl.step"}}', writer)
        assert observed == f"{writer}|/{name}|{app}"
        original_data = volume_identity(env, volume)
    else:
        installed.docker(env, "volume", "create", "--label", "atl.created=" + volume_object, volume)
        boundary = json.loads(installed.docker(env, "volume", "inspect", "--format", "{{json .}}", volume))
        original_data = volume_identity(env, volume)
        installed.docker(env, "run", "--rm", "--pull=never", "--network=none", "--read-only", "--user", "0:0",
                         "--mount", f"type=volume,source={volume},target=/data", image, "write-file", "/data/marker", content.decode().strip())
        writer = installed.docker(env, "run", "--detach", "--pull=never", "--init", "--network=none", "--read-only",
                                  "--name", name, "--label", "atl.managed=true", "--label", f"atl.app={app}",
                                  "--label", "atl.role=app", "--label", "atl.step=" + app,
                                  "--mount", f"type=volume,source={volume},target=/data", image, "fake-app")
        with closing(sqlite3.connect(db)) as sql, sql:
            sql.executemany("""INSERT INTO owned_object(id,lab_id,engine_id,kind,locator,creation_token,observed_identity,
    provenance,state,owner_scope,owner_id,expected_config_digest,created_at,updated_at)
    VALUES(?,?,?,?,?,?,?,'created','present','app',?,'qualification-fixture',datetime('now'),datetime('now'))""", [
                (app, lab, env["ATL_TEST_ENGINE_ID"], "container", name, app, writer, app),
                (volume_object, lab, env["ATL_TEST_ENGINE_ID"], "volume", volume, volume_object,
                 boundary["CreatedAt"] + "|" + boundary["Labels"]["atl.created"], app),
            ])
            sql.executemany("""INSERT INTO owned_object_reference(object_id,owner_type,owner_id,role,state,created_at,updated_at)
    VALUES(?,?,?,?,'active',datetime('now'),datetime('now'))""", [
                (volume_object, "app", app, "data"),
                (volume_object, "container", app, "runtime"),
            ])
    roles = [("installer", "openclaw"), ("privinstaller", "openclaw"), ("personal", "openclaw"),
             ("search", "searxng"), (app, "display"), (app, "publish")]
    optional = []
    for subject, role in roles:
        token = f"qualification-{subject}-{role}-{suffix}"
        service_name = f"atl_qualification_{subject}_{role}_{suffix}"
        with closing(sqlite3.connect(db.as_uri() + "?mode=ro", uri=True)) as sql:
            prior = sql.execute("SELECT observed_identity FROM owned_object WHERE id=? AND lab_id=? AND state='present'",
                                (token, lab)).fetchone()
        if prior is None:
            cid = installed.docker(env, "run", "--detach", "--pull=never", "--init", "--network=none", "--read-only",
                                   "--name", service_name, "--label", "atl.managed=true", "--label", f"atl.app={subject}",
                                   "--label", f"atl.role={role}", "--label", f"atl.step={token}", image, "fake-app")
            with closing(sqlite3.connect(db)) as sql, sql:
                sql.execute("""INSERT INTO owned_object(id,lab_id,engine_id,kind,locator,creation_token,observed_identity,
provenance,state,owner_scope,owner_id,expected_config_digest,created_at,updated_at)
VALUES(?,?,?,'container',?,?,?,'created','present','app',?,'qualification-fixture',datetime('now'),datetime('now'))""",
                            (token, lab, env["ATL_TEST_ENGINE_ID"], service_name, token, cid, subject))
        else:
            cid = prior[0]
            observed = installed.docker(env, "container", "inspect", "--format", '{{.Id}}|{{.Name}}|{{index .Config.Labels "atl.step"}}', cid)
            assert observed == f"{cid}|/{service_name}|{token}"
        optional.append(cid)
    alien = installed.docker(env, "run", "--detach", "--pull=never", "--init", "--network=none", "--read-only",
                             "--name", "qualification-foreign-" + suffix, "--label", "atl.managed=false", foreign_image, "fake-app")
    targets = [writer, *optional]
    launch_env, marker = hold_removal(root, env, writer, "container")
    final_env, before_marker = hold_removal(root, env, "atl_lab_owner", "marker")
    preflight(env, "checkpoint")
    with (root / "whole-lab-cleanup.log").open("w") as log:
        child = None
        try:
            check_packaged_leave_running(root, env, binary, db, writer, alien)
            child = subprocess.Popen([binary, "supervise"], env=launch_env, stdout=log, stderr=log)
            url = installed.wait_for_supervisor(binary, launch_env, child)
            headers = installed.owner_session(url)
            check_packaged_stop_all(url, headers, env, targets, alien, "stop-managed-" + secrets.token_hex(8))
            for target in targets:
                installed.docker(env, "start", target)
            keep = approval(url, headers, "remove_lab", {}, "keep-lab-data")
            await_file(marker, child, timeout=60)
            child.kill()
            child.wait(timeout=15)
            preflight(env, "checkpoint")
            child = subprocess.Popen([binary, "supervise"], env=final_env, stdout=log, stderr=log)
            url = installed.wait_for_supervisor(binary, final_env, child)
            headers = installed.owner_session(url)
            result = cleanup_receipt(url, headers, keep)
            assert result["state"] == "attention_required", result
            assert any(item["Locator"] == name and item["Outcome"] == "absent" for item in result["result"]["targets"]), result
            assert volume_identity(env, volume) == original_data and read_retained_volume(env, foreign_image, volume) == content
            assert volume_identity(env, "atl_lab_owner") == marker_identity
            keep = approval(url, headers, "remove_lab", {"parent": keep}, "keep-confirmed-remaining")
            kept = cleanup_receipt(url, headers, keep)
            assert kept["state"] == "succeeded" and not kept["result"]["retired"], kept
            assert volume_identity(env, volume) == original_data and read_retained_volume(env, foreign_image, volume) == content
            purge = approval(url, headers, "remove_lab", {"delete_data": True}, "discard-managed-data")
            await_file(before_marker, child)
            assert volume_identity(env, "atl_lab_owner") == marker_identity
            assert volume not in installed.docker(env, "volume", "ls", "--format", "{{.Name}}").splitlines()
            child.kill()
            child.wait(timeout=15)
            preflight(env, "checkpoint")
            child = subprocess.Popen([binary, "supervise"], env=env, stdout=log, stderr=log)
            url = installed.wait_for_supervisor(binary, env, child)
            headers = installed.owner_session(url)
            pending = cleanup_receipt(url, headers, purge)
            assert pending["state"] == "attention_required" and pending["result"]["retirement_pending"], pending
            assert volume_identity(env, "atl_lab_owner") == marker_identity
            retry = approval(url, headers, "retry_retirement", {"parent": purge}, "explicit-marker-retry")
            assert cleanup_receipt(url, headers, retry)["state"] == "succeeded"
            removed = cleanup_receipt(url, headers, purge)
            assert removed["state"] == "succeeded" and removed["result"]["retired"] and claim_absent(env), removed
            assert volume not in installed.docker(env, "volume", "ls", "--format", "{{.Name}}").splitlines()
            if legacy:
                assert legacy["volume"] not in installed.docker(env, "volume", "ls", "--format", "{{.Name}}").splitlines()
                assert installed.docker(env, "image", "inspect", "--format", "{{.Id}}", legacy["image"]) == legacy["image_id"]
            assert volume_identity(env, foreign) == foreign_identity
            fresh = approval(url, headers, "start_new_lab", {}, "explicit-new-lab")
            assert cleanup_receipt(url, headers, fresh)["state"] == "succeeded"
            assert volume_identity(env, "atl_lab_owner") != marker_identity
            assert volume_identity(env, foreign) == foreign_identity
            assert installed.docker(env, "container", "inspect", "--format", "{{.State.Running}}", alien) == "true"
            owner_request(url, headers, "POST", "/api/v1/quit", 202, {}, "quit-fresh-lab-" + suffix)
            assert child.wait(timeout=50) == 0
            with closing(sqlite3.connect(db.as_uri() + "?mode=ro", uri=True)) as sql:
                order = sql.execute("SELECT name FROM lifecycle_effect WHERE maintenance_id=? ORDER BY seq", (purge,)).fetchall()
                assert order[-1] == ("atl_lab_owner",) and (volume,) in order[:-1], order
            print("PASS A25 real lab cleanup recovered interrupted writer removal, retained and discarded the exact volume, and retried the last marker removal only after fresh confirmation", flush=True)
        finally:
            if child is not None and child.poll() is None:
                child.terminate()
                child.wait(timeout=65)
            assert installed.docker(env, "container", "inspect", "--format", "{{.Name}}", alien) == "/qualification-foreign-" + suffix
            installed.docker(env, "kill", "--signal", "TERM", alien)
            installed.docker(env, "wait", alien)
            installed.docker(env, "rm", alien)
    preflight(env, "checkpoint")


def check_build_cycles(root, env, candidates, sidecar, legacy):
    claim = volume_identity(env, "atl_lab_owner")
    sidecar_digest = digest_file(sidecar)
    retained = Path(env["AILAB_HOME"]) / "data" / "folders" / "qualification-retained.txt"
    retained.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    retained.write_text("Retained owner data for Linux build changes.\n", encoding="utf-8")
    retained_digest = digest_file(retained)
    run = env["ATL_TEST_RUN_ID"]
    suffix = hashlib.sha256(str(root).encode()).hexdigest()[:12]
    foreign = installed.docker(env, "volume", "create", "--label", f"atl.fixture.run={run}",
                               f"qualification-sentinel-{suffix}")
    foreign_image = "qualification/foreign:keep-" + suffix
    foreign_identity = volume_identity(env, foreign)
    previous, _ = helper_ref(candidates[0][1])
    installed.docker(env, "image", "tag", previous, LEGACY_ALIAS)
    legacy_identity = installed.docker(env, "image", "inspect", "--format", "{{.Id}}", LEGACY_ALIAS)
    preflight(env, "checkpoint")

    for cycle in range(1, 11):
        binary, manifest = candidates[cycle % len(candidates)]
        current, helper_digest = helper_ref(manifest)
        if cycle == 4:
            saved_db = digest_file(Path(env["AILAB_HOME"]) / "config" / "atl.db")
            partial = root / "incomplete-extraction"
            shutil.copytree(binary.parent, partial, ignore=shutil.ignore_patterns("ailab-helper-" + manifest["target"]))
            require(command(partial / binary.name, env, "supervise"), False)
            preflight(env, "resume")
            assert digest_file(Path(env["AILAB_HOME"]) / "config" / "atl.db") == saved_db
            print("PASS A27 incomplete extraction refused before lab metadata or daemon changes", flush=True)
        launch_env, marker = (hold_removal(root, env, previous) if cycle == 2 else (env, None))
        with (root / f"cycle-{cycle}.log").open("w") as log:
            child = subprocess.Popen([binary, "supervise"], env=launch_env, stdout=log, stderr=log)
            try:
                url = installed.wait_for_supervisor(binary, launch_env, child)
                headers = installed.owner_session(url)
                observed = installed.docker(env, "image", "inspect", "--format",
                                            '{{index .Config.Labels "atl.helper.sha256"}}', current)
                assert observed == helper_digest
                plan = owner_request(url, headers, "POST", MAINTENANCE + "/cleanup_unused/preview", 200, {})
                targets = [entry["Locator"] for entry in plan["preview"]]
                assert targets == [previous], targets
                approved = owner_request(url, headers, "POST", MAINTENANCE + "/cleanup_unused/confirm", 202,
                                         {"id": plan["id"], "digest": plan["digest"]}, f"cache-cycle-{cycle}")
                if marker is not None:
                    await_file(marker, child)
                    child.kill()
                    child.wait(timeout=15)
                    preflight(env, "checkpoint")
                    child = subprocess.Popen([binary, "supervise"], env=env, stdout=log, stderr=log)
                    url = installed.wait_for_supervisor(binary, env, child)
                    headers = installed.owner_session(url)
                verify_cache(url, headers, approved["id"], marker is not None)
                image_lines = installed.docker(env, "image", "ls", "--format",
                                               "{{.Repository}}:{{.Tag}} {{.ID}} {{.Size}}", "atl/helper").splitlines()
                assert {line.split()[0] for line in image_lines} == {current, LEGACY_ALIAS}, image_lines
                assert installed.docker(env, "image", "inspect", "--format", "{{.Id}}", LEGACY_ALIAS) == legacy_identity
                assert volume_identity(env, foreign) == foreign_identity
                assert volume_identity(env, "atl_lab_owner") == claim
                assert digest_file(sidecar) == sidecar_digest
                assert digest_file(retained) == retained_digest
                if cycle == 10:
                    check_legacy_cache(root, env, url, headers, legacy_identity, foreign_image)
                owner_request(url, headers, "POST", "/api/v1/quit", 202, {"mode": "stop_all"}, f"quit-cycle-{cycle}")
                assert child.wait(timeout=50) == 0, "packaged Quit failed"
                require(command(binary, env, "running-identity"), False)
                if legacy:
                    verify_current_app(env, Path(env["AILAB_HOME"]) / "config" / "atl.db", legacy, read_data=cycle == 10)
                preflight(env, "checkpoint")
                print(f"PASS A26 {manifest['target']} cycle {cycle}/10 helper {helper_digest}: {', '.join(sorted(image_lines))}", flush=True)
                if marker is not None:
                    print("PASS A27 cache removal interrupted after daemon deletion: old receipt observed absent on restart", flush=True)
            finally:
                if child.poll() is None:
                    child.terminate()
                    child.wait(timeout=65)
        previous = current
    check_lab_cleanup(root, env, binary, manifest, foreign, foreign_identity, foreign_image, legacy)


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("test_only", type=Path)
    ap.add_argument("candidate", type=Path)
    ap.add_argument("--variant", type=Path, action="append", default=[])
    args = ap.parse_args()
    action = "resume" if os.environ.get("ATL_TEST_RESUME") == "1" else "begin"
    parent = preflight(os.environ, action)
    root = Path(tempfile.mkdtemp(prefix="qualification-", dir=parent))
    try:
        lab = root / "lab"
        lab.mkdir(mode=0o700)
        env = dict(os.environ, AILAB_HOME=str(lab))
        preflight(env, "resume")
        old, original = extract(args.test_only, root / "old", "safety_test_only")
        candidate, new = extract(args.candidate, root / "new", "safety_rollout_candidate")
        candidates = [(candidate, new)]
        for index, archive in enumerate(args.variant, 2):
            candidates.append(extract(archive, root / f"variant-{index}", "safety_rollout_candidate"))
        if args.variant:
            assert len({helper_ref(manifest) for _, manifest in candidates}) == len(candidates) == 3
        for _, manifest in candidates:
            assert original["source"]["commit"] == manifest["source"]["commit"]
            assert original["target"] == manifest["target"]
        db = lab / "config" / "atl.db"
        old_env = dict(env, AILAB_HOME=str(root / "unsupported"),
                       DOCKER_HOST="unix://" + str(root / "unavailable.sock"))
        old_db = Path(old_env["AILAB_HOME"]) / "config" / "atl.db"
        try:
            assert claim_absent(env)
            verify_supervisor(old, old_env, old_db.exists)
            assert schema(old_db) == 2
            initial = digest_file(old_db)
            require(command(candidate, dict(env, AILAB_HOME=old_env["AILAB_HOME"]), "supervise"), False)
            assert digest_file(old_db) == initial and claim_absent(env)
            assert not db.exists()
            verify_supervisor(candidate, env, lambda: not claim_absent(env))
            assert schema(db) == 4
            sidecar = db.with_name("lab-identity.json")
            assert sidecar.stat().st_mode & 0o777 == 0o600
            assert not list(db.parent.glob("*.snapshot"))
            preflight(env, "checkpoint")
            claim = volume_identity(env, "atl_lab_owner")
            require(command(old, env, "supervise"), False)
            verify_supervisor(candidate, env, lambda: not claim_absent(env))
            assert schema(db) == 4 and volume_identity(env, "atl_lab_owner") == claim
            preflight(env, "checkpoint")
            print(f"PASS A01/A31 {new['target']} {new['source']['commit']}: fresh and current claim admitted; old state preserved")
            app = seed_current_app(root, env, candidate, new, db) if args.variant else None
            if app:
                verify_current_app(env, db, app, read_data=True)
                check_build_cycles(root, env, candidates, sidecar, app)
        finally:
            preflight(env, "checkpoint")
    finally:
        print(f"Disposable qualification fixture retained at {root}", flush=True)


if __name__ == "__main__":
    main()
