#!/usr/bin/env python3
"""Development-only admission for destructive ATL acceptance fixtures."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import sys
import tempfile

BINDING = ".atl-engine-test.json"
REQUIRED_ENV = ("ATL_TEST_ENGINE", "ATL_TEST_ENGINE_ID", "ATL_TEST_RUN_ID", "ATL_TEST_ROOT", "DOCKER_HOST")
BUILTIN_NETWORKS = {"bridge": "bridge", "host": "host", "none": "null"}


class Refused(RuntimeError):
    pass


def dedicated_root(env):
    if env.get("ATL_TEST_ENGINE") != "disposable":
        raise Refused("explicit disposable-engine opt-in is required")
    if not re.fullmatch(r"[a-f0-9]{32}", env.get("ATL_TEST_RUN_ID", "")):
        raise Refused("a unique 32-character hex test-run ID is required")
    raw = env.get("ATL_TEST_ROOT", "")
    if not raw:
        raise Refused("a dedicated test root is required")
    root = Path(raw)
    if not root.is_absolute() or root.resolve(strict=True) != root:
        raise Refused("test root must be its canonical absolute path")
    info = root.stat()
    temp = Path(tempfile.gettempdir()).resolve()
    if not root.is_relative_to(temp) or root == temp or info.st_uid != os.getuid() or stat.S_IMODE(info.st_mode) != 0o700 or not root.is_dir():
        raise Refused("test root must be a private, owned subdirectory of the system temporary directory")
    if home := env.get("AILAB_HOME"):
        lab = Path(home).resolve()
        if lab == root or not lab.is_relative_to(root):
            raise Refused("AILAB_HOME must be inside the dedicated test root")
        for child in ("config", "config/run", "config/logs", "data", "data/.staging"):
            if not (lab / child).resolve().is_relative_to(lab):
                raise Refused("lab directories must stay inside the dedicated lab root")
    return root


def docker_argv(env, *args):
    if script := env.get("ATL_TEST_WSL_DOCKER_PATH"):
        return ["/usr/bin/python3", "-I", script, "docker", *args]
    return ["docker", *args]


def docker(env, *args):
    try:
        return subprocess.check_output(docker_argv(env, "--host", env["DOCKER_HOST"], *args),
                                       env=env, text=True, stderr=subprocess.PIPE, timeout=20).strip()
    except (OSError, subprocess.SubprocessError) as exc:
        raise Refused(f"Docker inspection failed for {' '.join(args[:2])}") from exc


def socket_identity(env):
    endpoint = env.get("DOCKER_HOST", "")
    if not endpoint.startswith("unix:///") or any(env.get(k) for k in ("DOCKER_CONTEXT", "DOCKER_TLS", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH")):
        raise Refused("an explicit, unambiguous local Unix Docker endpoint is required")
    socket = Path(endpoint.removeprefix("unix://")).resolve(strict=True)
    info = socket.stat()
    if not stat.S_ISSOCK(info.st_mode):
        raise Refused("explicit Docker endpoint is not a Unix socket")
    return [str(socket), info.st_dev, info.st_ino]


def inventory(env):
    containers = sorted(docker(env, "ps", "-aq", "--no-trunc").splitlines())
    network_rows = (json.loads(line) for line in docker(
        env, "network", "ls", "--no-trunc", "--format", "{{json .}}").splitlines())
    # Docker's formatted label string is not ordered. The immutable network
    # ID and exact locator identify the resource across both observations.
    networks = sorted(({key: row[key] for key in ("ID", "Name", "Driver", "Scope")}
                       for row in network_rows), key=lambda item: item["ID"])
    names = docker(env, "volume", "ls", "--format", "{{.Name}}").splitlines()
    volumes = []
    for name in sorted(names):
        v = json.loads(docker(env, "volume", "inspect", "--format", "{{json .}}", "--", name))
        if v["Name"] != name:
            raise Refused("volume identity did not match inventory")
        # Store a digest rather than raw driver settings, which may contain secrets.
        encoded = json.dumps(v, sort_keys=True).encode()
        volumes.append([name, hashlib.sha256(encoded).hexdigest()])
    images = sorted(docker(env, "image", "ls", "--all", "--no-trunc",
                           "--format", "{{.ID}} {{.Repository}}:{{.Tag}} {{.Digest}}", "--digests").splitlines())
    return {"containers": containers, "networks": networks, "volumes": volumes, "images": images}


def describe_engine(env):
    socket = socket_identity(env)
    expected = env.get("ATL_TEST_ENGINE_ID", "")
    actual = docker(env, "info", "--format", "{{.ID}}")
    if not expected or expected in ("<no value>", "<nil>") or not re.fullmatch(r"[\w:-]+", expected) or actual != expected:
        raise Refused("Docker engine ID is missing or differs from the expected disposable engine")
    contents = inventory(env)
    if socket_identity(env) != socket or docker(env, "info", "--format", "{{.ID}}") != actual:
        raise Refused("Docker endpoint changed during preflight")
    return {"engine": actual, "socket": socket, "run": env["ATL_TEST_RUN_ID"], "inventory": contents}


def checked_json(path):
    metadata = path.lstat()
    if not stat.S_ISREG(metadata.st_mode) or stat.S_IMODE(metadata.st_mode) != 0o600 or metadata.st_uid != os.getuid():
        raise Refused("test-engine record is not a private, owned file")
    return json.loads(path.read_text())


def preflight(env, action="begin"):
    root = dedicated_root(env)
    binding = root / BINDING
    if action == "begin" and any(root.iterdir()):
        raise Refused("initial test root must be empty")
    latest = describe_engine(env)
    lease_key = hashlib.sha256(latest["engine"].encode()).hexdigest()
    lease = Path(tempfile.gettempdir()) / f".atl-test-engine-{lease_key}.json"
    proof = {key: latest[key] for key in ("engine", "socket", "run")}
    proof["root"] = str(root)
    if action == "begin":
        observed = latest["inventory"]
        if observed["containers"] or observed["volumes"]:
            raise Refused("disposable engine has a pre-existing container, claim or volume")
        for n in observed["networks"]:
            if BUILTIN_NETWORKS.get(n["Name"]) != n["Driver"] or n["Scope"] != "local":
                raise Refused("disposable engine has a pre-existing non-default network")
        if any(ref.split()[1].startswith("atl/") for ref in observed["images"]):
            raise Refused("disposable engine has a pre-existing ATL image reference")
        # A daemon can only be bound to one run. The lease persists until the
        # disposable daemon is discarded. A new root alone cannot reset it.
        flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL
        try:
            with os.fdopen(os.open(lease, flags, 0o600), "w") as stream:
                json.dump(proof, stream)
        except FileExistsError as exc:
            raise Refused("this disposable engine has already been bound to a test run") from exc
        with os.fdopen(os.open(binding, flags, 0o600), "w") as stream:
            json.dump(latest, stream)
    else:
        previous = checked_json(binding)
        if checked_json(lease) != proof or any(previous[key] != latest[key] for key in ("engine", "socket", "run")):
            raise Refused("continuation does not match the recorded test-engine binding")
        if action == "resume":
            before, after = previous["inventory"], latest["inventory"]
            changed = [f"{kind} ({len(before[kind])} to {len(after[kind])})"
                       for kind in before if before[kind] != after[kind]]
            if changed:
                raise Refused("engine inventory changed outside the recorded test-run checkpoint: " + ", ".join(changed))
        if action == "checkpoint":
            with tempfile.NamedTemporaryFile(mode="w", dir=root, delete=False) as stream:
                temp = Path(stream.name)
                json.dump(latest, stream)
            try:
                temp.replace(binding)
            finally:
                temp.unlink(missing_ok=True)
    return root


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("begin", "resume", "checkpoint"))
    args = parser.parse_args()
    try:
        preflight(os.environ, args.action)
    except (OSError, ValueError, KeyError, Refused) as exc:
        parser.exit(2, f"BLOCKED: disposable-engine preflight: {exc}\n")


if __name__ == "__main__":
    main()
