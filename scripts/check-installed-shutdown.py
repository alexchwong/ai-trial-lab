#!/usr/bin/env python3
"""Check the packaged supervisor and optionally its real OpenClaw setup."""
import argparse
import http.client
import json
import os
from pathlib import Path
import re
import signal
import subprocess
import tempfile
import time
from urllib.parse import urlsplit


def request(url, method, path, headers=None, body=None, timeout=5):
    parsed = urlsplit(url)
    connection = http.client.HTTPConnection("127.0.0.1", parsed.port, timeout=timeout)
    try:
        connection.request(method, path, body, {"Host": parsed.netloc, **(headers or {})})
        response = connection.getresponse()
        return response.status, response.headers, response.read()
    finally:
        connection.close()


def owner_session(url):
    parsed = urlsplit(url)
    assert parsed.scheme == "http" and parsed.hostname == "lab.localhost"
    code, headers, _ = request(url, "GET", parsed.path + "?" + parsed.query)
    assert code == 303, f"bootstrap redemption returned HTTP {code}"
    cookie = headers["Set-Cookie"].split(";", 1)[0]
    code, _, body = request(url, "GET", "/api/v1/session", {"Cookie": cookie})
    assert code == 200, f"session read returned HTTP {code}"
    return {
        "Cookie": cookie,
        "Origin": f"http://{parsed.netloc}",
        "X-CSRF-Token": json.loads(body)["csrf"],
        "Content-Type": "application/json",
    }


def docker(env, *args):
    return subprocess.check_output(["docker", *args], env=env, text=True, timeout=20).strip()


def openclaw_policy_baseline(env, container, lock):
    """Record the credential-free catalog before enabling installer plugins."""
    cli = ("exec", container, *lock["cli_argv"])
    inventory = json.loads(docker(env, *cli, "plugins", "list", "--json"))
    catalog = json.loads(docker(env, *cli, "models", "list", "--all", "--json"))
    plugins = inventory["plugins"]
    models = catalog["models"]
    assert isinstance(plugins, list) and isinstance(models, list), "unexpected OpenClaw inventory schema"
    assert all(type(row["enabled"]) is bool and re.fullmatch(r"[a-zA-Z0-9_.-]+", row["id"]) for row in plugins), (
        "unexpected OpenClaw plugin record"
    )
    enabled = sorted(row["id"] for row in plugins if row["enabled"])
    assert not enabled, "baseline unexpectedly lists enabled installer plugins"
    refs = {row["key"] for row in models}
    assert all(isinstance(ref, str) and "/" in ref for ref in refs), "unexpected model catalog key"
    route_catalog = {
        route: {"model_prefix": prefix, "catalog_matches": sum(ref.startswith(prefix) for ref in refs)}
        for route, prefix in sorted(lock["model_prefix"].items())
    }
    print(json.dumps({
        "check": "openclaw_installer_policy_baseline",
        "source_commit": env["ATL_EXPECT_SHA"],
        "platform": env["ATL_EXPECT_PLATFORM"],
        "image": lock["image"]["repository"] + "@" + lock["image"]["digests"][env["ATL_EXPECT_PLATFORM"]],
        "plugins_enabled_in_inventory": enabled,
        "plugins_discovered": len(plugins),
        "route_catalog": route_catalog,
        "model_inference_exercised": False,
    }, sort_keys=True), flush=True)


def openclaw_bootstrap(url, headers, env, lock):
    def api(path="", payload=None):
        method = "GET" if payload is None else "POST"
        body = None if payload is None else json.dumps(payload).encode()
        timeout = 45 if path == "/plan" else 12
        code, _, response = request(url, method, "/api/v1/bootstrap" + path, headers, body, timeout=timeout)
        result = json.loads(response)
        assert code == 200, f"bootstrap {method} {path}: HTTP {code}: {result}"
        return result

    initial = api()
    probe = initial["engine"]
    assert probe["reachable"] and probe["local"] and probe["os"] == "linux", probe["problems"]
    assert initial["bootstrap"]["state"] == "not_started" and initial["record"] is None
    target = "linux/" + probe["arch"]
    assert target == env["ATL_EXPECT_PLATFORM"], f"unexpected Docker platform {target}"
    print(f"Docker {probe['server_version']} on {target}", flush=True)

    plan = api("/plan", {})
    digest = plan["digest"]
    repository = plan["repository"]
    assert repository == "ghcr.io/openclaw/openclaw", repository
    assert plan["platform"] == target and re.fullmatch(r"sha256:[0-9a-f]{64}", digest), plan
    pinned = lock["image"]["digests"].get(target)
    if pinned:
        assert digest == pinned and plan["digest_source"] == "lock"
    image = f"{repository}@{digest}"
    print(f"Approving {image} ({plan['digest_source']}, qualified={plan['lock_qualified']})", flush=True)
    result = api("/approve", {
        "digest": digest,
        "acknowledge_unqualified": not plan["lock_qualified"] or plan["digest_source"] != "lock",
    })
    deadline = time.monotonic() + 20 * 60
    last_stage = None
    while result["bootstrap"]["state"] == "running" and time.monotonic() < deadline:
        stage = result["bootstrap"].get("stage")
        if stage != last_stage:
            print(f"Setup stage: {stage}", flush=True)
            last_stage = stage
        time.sleep(2)
        result = api()

    status = result["bootstrap"]
    assert status["state"] == "ready", f"OpenClaw setup failed or timed out: {status}"
    assert any("downloading the approved OpenClaw image" in step for step in status["steps"])
    record = result["record"]
    assert record["image"] == image and record["digest"] == digest, record
    assert record["version"] not in ("", "unknown"), record
    if lock["image"]["version"]:
        assert record["version"] == lock["image"]["version"], record

    container = "atl_installer_openclaw"
    assert docker(env, "inspect", "--format", "{{.State.Running}} {{.Image}}", container) == (
        "true " + docker(env, "image", "inspect", "--format", "{{.Id}}", image)
    ), "installer gateway is stopped or is running a different image"
    for entry in lock["installer_config"]:
        value = docker(env, "exec", container, *lock["cli_argv"], "config", "get", entry["path"], "--json")
        assert json.loads(value) == entry["value"], f"wrong installer configuration at {entry['path']}"
    openclaw_policy_baseline(env, container, lock)
    # Re-read via ATL so Ready performs a fresh live gateway health probe.
    assert api()["bootstrap"]["state"] == "ready", "gateway failed its post-configuration health check"
    assert "atl_personal_openclaw" not in docker(env, "ps", "-a", "--format", "{{.Names}}").splitlines()
    print(f"PASS: packaged ATL downloaded {image}, configured OpenClaw {record['version']} and observed a healthy gateway")


def installed_cycle(binary, env, log, by_signal, openclaw_lock=None):
    with log.open("a") as diagnostics:
        child = subprocess.Popen([binary, "supervise"], env=env, stdout=diagnostics, stderr=diagnostics)
        try:
            deadline = time.monotonic() + 40
            while time.monotonic() < deadline:
                code = child.poll()
                if code is not None:
                    raise RuntimeError(f"supervisor exited during launch (exit {code}):\n{log.read_text()}")
                response = subprocess.run([binary, "url"], env=env, capture_output=True, text=True, timeout=6)
                if response.returncode == 0:
                    url = response.stdout.strip()
                    break
                time.sleep(0.2)
            else:
                raise RuntimeError(f"supervisor control socket did not become available:\n{log.read_text()}")

            headers = owner_session(url)
            code, _, body = request(url, "GET", "/api/v1/session", headers)
            assert code == 200 and json.loads(body)["source_sha"] == env["ATL_EXPECT_SHA"]
            if openclaw_lock is not None:
                openclaw_bootstrap(url, headers, env, openclaw_lock)
            if by_signal:
                child.send_signal(signal.SIGTERM)
            else:
                code, _, body = request(url, "POST", "/api/v1/quit", headers, b"{}")
                assert code == 202 and json.loads(body) == {"state": "shutting_down"}, f"Quit returned HTTP {code}"
            assert child.wait(timeout=35) == 0, f"supervisor shutdown failed:\n{log.read_text()}"
            assert subprocess.run([binary, "url"], env=env, capture_output=True, timeout=6).returncode != 0
            try:
                request(url, "GET", "/api/v1/session")
            except ConnectionRefusedError:
                pass
            else:
                raise AssertionError("management listener is still reachable")
        finally:
            if child.poll() is None:
                child.kill()
                child.wait(timeout=10)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("archive", type=Path)
    parser.add_argument("--expect-commit", required=True)
    parser.add_argument("--openclaw-platform", choices=("linux/amd64", "linux/arm64"),
                        help="also run live OpenClaw setup on an empty, disposable Docker engine")
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="ATL installed smoke ") as path:
        root = Path(path)
        subprocess.run(["unzip", "-q", args.archive, "-d", root], check=True)
        package, = root.glob("AI-Trial-Lab-*")
        binary = package / "ailab"
        if not binary.is_file():
            binary = package / "Start AI Lab.app" / "Contents" / "MacOS" / "ailab"
        else:
            assert b"statically linked" in subprocess.check_output(["file", binary])
        data = root / "lab data"
        env = {**os.environ, "AILAB_HOME": str(data), "ATL_EXPECT_SHA": args.expect_commit}
        lock = None
        if args.openclaw_platform:
            # An empty home and allowlisted environment exclude owner secrets
            # and force both ATL and this test to use the local Docker default.
            home = root / "home"
            home.mkdir(mode=0o700)
            env = {
                "PATH": os.environ["PATH"], "HOME": str(home), "AILAB_HOME": str(data),
                "ATL_EXPECT_SHA": args.expect_commit, "ATL_EXPECT_PLATFORM": args.openclaw_platform,
            }
            lock_path = Path(__file__).resolve().parent.parent / "internal/installer/openclaw.lock.json"
            lock = json.loads(lock_path.read_text())
            assert not docker(env, "ps", "-aq"), "live OpenClaw test requires a disposable engine with no containers"
            assert not docker(env, "volume", "ls", "-q"), "live OpenClaw test requires an engine with no volumes"
            networks = docker(env, "network", "ls", "--format", "{{.Name}}").splitlines()
            assert set(networks) <= {"bridge", "host", "none"}, "live OpenClaw test requires fresh Docker networks"
            assert not docker(env, "image", "ls", "-q", lock["image"]["repository"]), "OpenClaw image already cached"
        log = root / "supervisor-smoke.log"
        installed_cycle(binary, env, log, by_signal=False, openclaw_lock=lock)
        db, = data.rglob("atl.db")
        inode = db.stat().st_ino
        installed_cycle(binary, env, log, by_signal=True)
        assert db.stat().st_ino == inode, "relaunch replaced the database"
        print("PASS: packaged supervisor accepted authenticated Quit, exited, relaunched with its existing database and drained SIGTERM")


if __name__ == "__main__":
    main()
