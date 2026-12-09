#!/usr/bin/env python3
"""Probe the live supervisor installed by the exact Windows launcher."""
import hashlib
import io
import json
import os
import runpy
from pathlib import Path
import sqlite3
import subprocess
import sys
import tarfile

sys.path.insert(0, str(Path(__file__).resolve().parent))
from atl_test_engine import dedicated_root, inventory, preflight

installed = runpy.run_path(str(Path(__file__).with_name("check-installed-shutdown.py")))
docker = installed["docker"]
container = "atl_installer_openclaw"
volume = "atl_installer_state"
config_key = "messages.ackReaction"
reaction = "🔬"


def app_config(env, target):
    content = subprocess.check_output(["docker", "cp", f"{container}:{target}/openclaw.json", "-"],
                                      env=env, timeout=20, stderr=subprocess.PIPE)
    with tarfile.open(fileobj=io.BytesIO(content)) as archive:
        record = json.load(archive.extractfile("openclaw.json"))
    assert record["messages"]["ackReaction"] == reaction, "OpenClaw's saved test setting changed"
    return hashlib.sha256(json.dumps(record, sort_keys=True).encode()).hexdigest()


def identity(env, target):
    data = Path(env["AILAB_HOME"]) / "config"
    assert not list(data.glob("*.snapshot"))
    with sqlite3.connect((data / "atl.db").as_uri() + "?mode=ro", uri=True) as sql:
        assert sql.execute("PRAGMA user_version").fetchone()[0] == 3
        binding = json.loads(sql.execute("SELECT value FROM settings WHERE key='lifecycle.lab_binding'").fetchone()[0])
        assert binding["state"] == "established"
    names = docker(env, "volume", "ls", "--format", "{{.Name}}").splitlines()
    assert names.count("atl_lab_owner") == 1 and names.count(volume) == 1
    return {
        "claim": hashlib.sha256(docker(env, "volume", "inspect", "atl_lab_owner").encode()).hexdigest(),
        "app_volume": hashlib.sha256(docker(env, "volume", "inspect", volume).encode()).hexdigest(),
        "app": docker(env, "inspect", "--format", "{{.Id}}", container),
        "lab": binding["identity_sha256"],
        "config": app_config(env, target),
    }


def check_setup_inventory(env, lock, before):
    after = inventory(env)
    allowed = {container, installed["SEARXNG"], installed["SEARCH_LINK"], "atl_search_egress",
               "atl_installer_egress"}
    required = allowed - {"atl_installer_egress"}
    names = set(docker(env, "ps", "-a", "--format", "{{.Names}}").splitlines())
    assert required <= names <= allowed, "unexpected Docker container change during OpenClaw setup"
    ids = {name: docker(env, "inspect", "--format", "{{.Id}}", name) for name in names}
    assert set(after["containers"]) == set(ids.values())
    assert dict(before["volumes"]).items() <= dict(after["volumes"]).items()
    assert set(dict(after["volumes"])) - set(dict(before["volumes"])) == {volume}
    previous_networks = {n["Name"]: n for n in before["networks"]}
    next_networks = {n["Name"]: n for n in after["networks"]}
    assert previous_networks.items() <= next_networks.items()
    assert next_networks.keys() - previous_networks.keys() == {"atl_app_search", "atl_app_installer", "atl_egress"}
    assert set(before["images"]) <= set(after["images"])
    changes = set(after["images"]) - set(before["images"])
    # Docker can display a Docker Hub reference without its docker.io prefix.
    # Compare actual image IDs obtained from the two approved immutable refs.
    expected = {}
    for image in (lock["image"], lock["infrastructure"]["searxng"]):
        repository = image["repository"]
        digest = image["digests"][env["ATL_EXPECT_PLATFORM"]]
        ref = repository + "@" + digest
        image_id = docker(env, "image", "inspect", "--format", "{{.Id}}", ref)
        expected[image_id] = (repository.removeprefix("docker.io/"), digest)
    assert {line.split()[0] for line in changes} == expected.keys(), "unexpected image IDs after locked setup"
    observed = set()
    for row in changes:
        image_id, tagged, digest = row.split()
        repository, tag = tagged.rsplit(":", 1)
        reference = (repository.removeprefix("docker.io/"), digest)
        if reference == ("<none>", "<none>") and tag == "<none>":
            continue  # Docker can also list a nameless row for an inspected image ID.
        assert tag == "<none>" and reference == expected[image_id], "unexpected alias appeared on a locked image"
        observed.add(image_id)
    assert observed == expected.keys(), "locked digest reference missing from the observed inventory"
    return after


def check_quit_inventory(env, before):
    # Current-schema Quit observes signals to the recorded workloads. The
    # containers, networks and volumes stay available for explicit reuse.
    assert inventory(env) == before, "Quit changed the recorded OpenClaw or unrelated inventory"


def main():
    action, binary, commit, digest = sys.argv[1:]
    env = {**os.environ, "ATL_EXPECT_SHA": commit, "ATL_EXPECT_PLATFORM": "linux/amd64"}
    root = dedicated_root(env) if action == "after-quit" else preflight(env, "resume")
    manifest = Path(binary).parent.parent / "MANIFEST.json"
    assert hashlib.sha256(manifest.read_bytes()).hexdigest() == digest
    assert json.loads(manifest.read_text())["source"]["commit"] == commit
    lock_dir = Path(__file__).resolve().parent.parent / "internal/installer"
    lock = json.loads((lock_dir / "openclaw.lock.json").read_text())
    lock["infrastructure"] = json.loads((lock_dir / "infrastructure.lock.json").read_text())
    snapshot = root / ".openclaw-state.json"
    if action == "smoke":
        assert not docker(env, "image", "ls", "-q", lock["image"]["repository"]), "pre-cached OpenClaw image"
        url = subprocess.check_output([binary, "url"], env=env, timeout=20, text=True).strip()
        headers = installed["owner_session"](url)
        before = inventory(env)
        installed["openclaw_bootstrap"](url, headers, env, lock, initial_only=True)
        docker(env, "exec", container, *lock["cli_argv"], "config", "set", config_key, reaction, timeout=60)
        observed = docker(env, "exec", container, *lock["cli_argv"], "config", "get", config_key, "--json", timeout=60)
        assert json.loads(observed) == reaction
        observed = check_setup_inventory(env, lock, before)
        with snapshot.open("x") as receipt:
            json.dump({"identity": identity(env, lock["state_target"]), "inventory": observed}, receipt)
        preflight(env, "checkpoint")
        print("Verified locked OpenClaw and live search, then saved an OpenClaw setting through its CLI.", flush=True)
    elif action in ("after-quit", "reopened"):
        saved = json.loads(snapshot.read_text())
        assert identity(env, lock["state_target"]) == saved["identity"], "lab or persisted OpenClaw state differs"
        assert not docker(env, "ps", "-q", "--filter", "label=atl.managed=true"), "an ATL component remained running"
        if action == "reopened":
            url = subprocess.check_output([binary, "url"], env=env, timeout=20, text=True).strip()
            code, _, body = installed["request"](url, "GET", "/api/v1/bootstrap", installed["owner_session"](url))
            record = json.loads(body)["record"]
            assert code == 200 and record["digest"] == lock["image"]["digests"][env["ATL_EXPECT_PLATFORM"]]
        if action == "after-quit":
            check_quit_inventory(env, saved["inventory"])
            preflight(env, "checkpoint")
        print(f"Verified stopped OpenClaw and retained application and lab identities ({action}).", flush=True)
    else:
        raise ValueError("unknown packaged OpenClaw check")


if __name__ == "__main__":
    main()
