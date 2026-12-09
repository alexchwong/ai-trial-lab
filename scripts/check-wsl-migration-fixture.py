#!/usr/bin/env python3
"""Reuse the native populated-v2 acceptance fixture inside disposable WSL."""
import json
import os
from pathlib import Path
import runpy
import subprocess
import sys
import time

scripts = Path(__file__).resolve().parent
sys.path.insert(0, str(scripts))
native = runpy.run_path(str(scripts / "check-lifecycle-candidate.py"))
from atl_test_engine import preflight

action, binary, *args = sys.argv[1:]
root = preflight(os.environ, "checkpoint" if action in ("verify", "cycle-cache") else "resume")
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


if action == "seed":
    evidence = native["seed_legacy_app"](root, os.environ, program, manifest, db)
    evidence["content"] = evidence["content"].decode()
    with receipt.open("x") as file:
        json.dump(evidence, file)
elif action == "verify":
    evidence = json.loads(receipt.read_text())
    evidence["content"] = evidence["content"].encode()
    native["verify_legacy_app"](os.environ, db, evidence, read_data=True)
    preflight(os.environ, "checkpoint")
elif action == "interrupt-after-migration":
    # Start only this admitted, exact launch and stop its process after the
    # real schema commit, before the Windows host records startup readiness.
    with (root / "interrupted-migration.log").open("wb") as log:
        supervisor = subprocess.Popen([program, "supervise"], env=os.environ, stdout=log, stderr=log)
        try:
            deadline = time.monotonic() + 30
            while native["schema"](db) != 3:
                if supervisor.poll() is not None or time.monotonic() >= deadline:
                    raise RuntimeError("the exact interrupted supervisor never reached schema 3")
                time.sleep(0.1)
            assert supervisor.poll() is None
        finally:
            if supervisor.poll() is None:
                supervisor.kill()
            supervisor.wait(timeout=15)
    preflight(os.environ, "checkpoint")
    print("PASS A20 killed the exact supervisor after schema 3 committed, before a Windows readiness receipt")
elif action == "init-cache":
    previous, _ = native["helper_ref"](manifest)
    legacy_alias = native["LEGACY_ALIAS"]
    starting_cache = cache_images()
    assert starting_cache.pop(previous, None), "migrated candidate helper is absent"
    assert starting_cache, "the schema-2 package changes did not leave a legacy cache inventory"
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
    images = cache_images()
    starting_cache = saved["starting_cache"]
    assert set(images) == {current, native["LEGACY_ALIAS"], *starting_cache}, images
    assert all(images[ref] == before for ref, before in starting_cache.items()), images
    assert native["volume_identity"](os.environ, "qualification-wsl-foreign-sentinel") == saved["sentinel"]
    assert native["volume_identity"](os.environ, "atl_lab_owner") == saved["claim"]
    assert native["digest_file"](Path(os.environ["AILAB_HOME"]) / "data" / "qualification-retained.txt") == saved["file"]
    assert docker(os.environ, "image", "inspect", "--format", "{{.Id}}", native["LEGACY_ALIAS"]) == saved["legacy"]
    native["verify_legacy_app"](os.environ, db, legacy, read_data=True)
    if cycle == 10:
        protected = native["check_legacy_cache"](root, os.environ, url, headers, saved["legacy"],
                                                  "qualification/foreign:keep-wsl", sorted(starting_cache),
                                                  allow_protected=True)
        images = cache_images()
        assert set(images) == {current} | protected, images
    saved["previous"] = current
    cache.write_text(json.dumps(saved))
    preflight(os.environ, "checkpoint")
    print(f"PASS A26 WSL cycle {cycle}/10 helper {helper}, cache: {', '.join(sorted(images.values()))}")
else:
    raise SystemExit("unknown WSL migration fixture action")
