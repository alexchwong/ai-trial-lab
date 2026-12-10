#!/usr/bin/env python3
"""Check authenticated Quit and SIGTERM against the installed supervisor."""
import argparse
import http.client
import json
import os
from pathlib import Path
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


def docker(env, *args, timeout=20):
    from atl_test_engine import docker_argv
    return subprocess.check_output(docker_argv(env, *args), env=env, text=True, timeout=timeout).strip()


def wait_for_supervisor(binary, env, child):
    deadline = time.monotonic() + 40
    while time.monotonic() < deadline:
        code = child.poll()
        if code is not None:
            raise RuntimeError(f"supervisor exited during launch (exit {code})")
        response = subprocess.run([binary, "url"], env=env, capture_output=True, text=True, timeout=6)
        if response.returncode == 0:
            return response.stdout.strip()
        time.sleep(0.2)
    raise RuntimeError("supervisor control socket did not become available")


def installed_cycle(binary, env, log, *, by_signal):
    with log.open("a") as diagnostics:
        child = subprocess.Popen([binary, "supervise"], env=env, stdout=diagnostics, stderr=diagnostics)
        try:
            url = wait_for_supervisor(binary, env, child)
            headers = owner_session(url)
            code, _, body = request(url, "GET", "/api/v1/session", headers)
            assert code == 200 and json.loads(body)["source_sha"] == env["ATL_EXPECT_SHA"]
            if by_signal:
                child.send_signal(signal.SIGTERM)
            else:
                code, _, body = request(url, "POST", "/api/v1/quit", headers, b"{}")
                assert code == 202 and json.loads(body) == {"state": "shutting_down"}, f"Quit returned HTTP {code}"
            assert child.wait(timeout=45) == 0, "supervisor shutdown failed"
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
        # The offline test must never fall through to the host Docker daemon.
        for key in ("DOCKER_CONTEXT", "DOCKER_TLS", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH"):
            env.pop(key, None)
        env["DOCKER_HOST"] = "unix://" + str(root / "disabled-engine.sock")
        log = root / "supervisor-smoke.log"
        installed_cycle(binary, env, log, by_signal=False)
        db, = data.rglob("atl.db")
        inode = db.stat().st_ino
        installed_cycle(binary, env, log, by_signal=True)
        assert db.stat().st_ino == inode, "relaunch replaced the database"
        print("PASS: packaged supervisor accepted authenticated Quit, exited, relaunched with its existing database and drained SIGTERM")


if __name__ == "__main__":
    main()
