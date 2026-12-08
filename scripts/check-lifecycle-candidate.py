#!/usr/bin/env python3
"""Exercise an exact native Linux lifecycle candidate with isolated v2 metadata."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import tempfile
import time
import zipfile

from atl_test_engine import preflight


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
    with sqlite3.connect(db.as_uri() + "?mode=ro", uri=True) as connection:
        return connection.execute("PRAGMA user_version").fetchone()[0]


def claim_absent(env):
    p = subprocess.run(["docker", "--host", env["DOCKER_HOST"], "volume", "inspect", "atl_lab_owner"],
                       env=env, capture_output=True, text=True, timeout=20)
    return p.returncode != 0 and "no such volume" in p.stderr.lower()


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("test_only", type=Path)
    ap.add_argument("candidate", type=Path)
    args = ap.parse_args()
    action = "resume" if os.environ.get("ATL_TEST_RESUME") == "1" else "begin"
    parent = preflight(os.environ, action)
    with tempfile.TemporaryDirectory(prefix="qualification-", dir=parent) as directory:
        root = Path(directory)
        lab = root / "lab"
        lab.mkdir(mode=0o700)
        env = dict(os.environ, AILAB_HOME=str(lab))
        preflight(env, "resume")
        old, original = extract(args.test_only, root / "old", "safety_test_only")
        candidate, new = extract(args.candidate, root / "new", "safety_rollout_candidate")
        assert original["source"]["commit"] == new["source"]["commit"]
        assert original["target"] == new["target"]
        db = lab / "config" / "atl.db"
        offline = dict(env, DOCKER_HOST="unix://" + str(root / "unavailable.sock"))
        try:
            assert claim_absent(env)
            verify_supervisor(old, offline, lambda: db.exists() and schema(db) == 2)
            initial = hashlib.sha256(db.read_bytes()).hexdigest()
            require(command(old, env, "lifecycle-migration", "preview"), False)
            require(command(candidate, dict(env, AILAB_HOME=str(parent)), "lifecycle-migration", "preview"), False)
            require(command(candidate, env, "supervise"), False)
            assert hashlib.sha256(db.read_bytes()).hexdigest() == initial and claim_absent(env)
            preview = json.loads(require(command(candidate, env, "lifecycle-migration", "preview"), True).stdout)
            assert preview["snapshot"]["schema"] == 2
            require(command(candidate, env, "lifecycle-migration", "approve", "stale-challenge"), False)
            assert schema(db) == 2 and claim_absent(env)
            require(command(candidate, env, "lifecycle-migration", "approve", preview["challenge"]), True)
            assert schema(db) == 2 and claim_absent(env)
            verify_supervisor(candidate, env, lambda: schema(db) == 3 and not claim_absent(env))
            preflight(env, "checkpoint")
            assert schema(db) == 3
            assert schema(Path(preview["snapshot"]["path"])) == 2
            assert Path(preview["identity_path"]).stat().st_mode & 0o777 == 0o600
            require(command(old, env, "supervise"), False)
            verify_supervisor(candidate, env, lambda: schema(db) == 3 and not claim_absent(env))
            print(f"PASS A31 {new['target']} {new['source']['commit']} {preview['build']['manifest_sha256']}: exact v2 snapshot and approved claim survived reopen")
        finally:
            preflight(env, "checkpoint")


if __name__ == "__main__":
    main()
