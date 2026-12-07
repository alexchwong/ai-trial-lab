#!/usr/bin/env python3
"""Check the packaged supervisor and optionally its real OpenClaw setup."""
import argparse
import http.client
import hashlib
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


def docker(env, *args, timeout=20):
    return subprocess.check_output(["docker", *args], env=env, text=True, timeout=timeout).strip()


INVENTORY_JS = r"""
const { spawnSync } = require("node:child_process");
function claw(...args) {
  const r = spawnSync(process.execPath, ["dist/index.js", ...args], {encoding: "utf8", maxBuffer: 16 << 20, timeout: 90000});
  if (r.status !== 0) { console.error(args.slice(0, 2).join(" ") + " exited " + r.status); process.exit(1); }
  return r.stdout;
}
const batch = process.argv[process.argv.length - 1];
if (batch !== "-") claw("config", "set", "--batch-json", batch);
const plugins = JSON.parse(claw("plugins", "list", "--json")).plugins;
const models = JSON.parse(claw("models", "list", "--all", "--json")).models;
console.log(JSON.stringify({plugins: plugins.map(p => ({id: p.id, enabled: p.enabled, version: p.version, rootDir: p.rootDir})),
                            refs: models.map(m => m.key)}));
"""

MANIFEST_JS = r"""
const fs = require("node:fs"), path = require("node:path"), { createHash } = require("node:crypto");
const root = path.join(fs.realpathSync(process.env.OPENCLAW_STATE_DIR), process.argv[process.argv.length - 1]);
const files = {}, links = {};
(function walk(rel) {
  for (const e of fs.readdirSync(path.join(root, rel), {withFileTypes: true})) {
    const key = rel ? rel + "/" + e.name : e.name, full = path.join(root, key);
    if (e.isDirectory()) walk(key);
    else if (e.isSymbolicLink()) links[key] = fs.realpathSync(full);
    else if (e.isFile()) files[key] = createHash("sha256").update(fs.readFileSync(full)).digest("hex");
    else throw Error("unexpected entry " + key);
  }
})("");
console.log(JSON.stringify({files, links}));
"""


def manifest_digest(files, links):
    """Independent re-implementation of installer.ManifestDigest."""
    rows = sorted([f"f\0{k}\0{v}" for k, v in files.items()] + [f"l\0{k}\0{v}" for k, v in links.items()])
    return "sha256:" + hashlib.sha256("\n".join(rows).encode()).hexdigest()


def merged(base, overlay):
    out = {entry["path"]: entry["value"] for entry in base}
    out.update({entry["path"]: entry["value"] for entry in overlay})
    return out


def inventory(env, lock, *, container=None, image=None, batch="-"):
    """Credential-free plugin inventory and model catalog, never inference."""
    if container:
        out = docker(env, "exec", container, "node", "-e", INVENTORY_JS, "-", timeout=180)
    else:
        out = docker(env, "run", "--rm", "--pull=never", "--network=none", "--read-only", "--cap-drop=ALL",
                     "--security-opt=no-new-privileges:true", "--memory=2g",
                     "--tmpfs=/tmp:rw,nosuid,nodev,size=671088640",
                     "--tmpfs=/home/node/.openclaw:rw,nosuid,nodev,uid=1000,gid=1000,mode=0700,size=67108864",
                     *[f"--env={k}={v}" for k, v in lock["env"].items()],
                     "--entrypoint=node", image, "-e", INVENTORY_JS, batch, timeout=240)
    data = json.loads(out.splitlines()[-1])
    assert all(re.fullmatch(r"[a-zA-Z0-9_.-]+", p["id"]) and type(p["enabled"]) is bool for p in data["plugins"])
    refs = set(data["refs"])
    return {
        "enabled": sorted(p["id"] for p in data["plugins"] if p["enabled"]),
        "discovered": len(data["plugins"]),
        "plugins": {p["id"]: p for p in data["plugins"]},
        "route_catalog": {route: sum(ref.startswith(prefix) for ref in refs)
                          for route, prefix in sorted(lock["model_prefix"].items())},
    }


def expect_reject(url, headers, path, payload, code_name):
    code, _, body = request(url, "POST", "/api/v1" + path, headers, json.dumps(payload).encode(), timeout=12)
    result = json.loads(body)
    assert code == 409 and result.get("code") == code_name, f"{path} was not refused as {code_name}: {code} {result}"


SEARCH_LINK = "atl_installer_search-link_search"
SEARXNG = "atl_search_searxng"
PROBE_JS = (Path(__file__).resolve().parent.parent / "internal/installer/search_probe.js").read_text()


def inspect(env, name):
    return json.loads(docker(env, "inspect", name))[0]


def probe(env, lock, container, tool, token):
    payload = json.dumps({"port": lock["gateway_port"], "tool": tool, "query": "SearXNG documentation", "count": 3, "token": token})
    out = subprocess.run(["docker", "exec", "-i", container, "node", "-e", PROBE_JS], input=payload, env=env,
                         capture_output=True, text=True, timeout=90).stdout
    return json.loads([line for line in out.splitlines() if line.startswith('{"atl_search_probe"')][-1])


def check_search_topology(env, lock, container, image):
    """P1-03/P1-04 boundary evidence on the real engine; never prints env values."""
    infra = lock["infrastructure"]
    alias = infra["search_relay"]["alias"]
    port = infra["search_relay"]["port"]
    xng = inspect(env, SEARXNG)
    assert sorted(xng["NetworkSettings"]["Networks"]) == ["atl_app_search"], "search service is multi-homed"
    assert xng["Config"]["User"] == infra["searxng"]["user"] and xng["HostConfig"]["ReadonlyRootfs"], "search service runs as root or writable"
    assert not xng["HostConfig"]["PortBindings"] and not xng["HostConfig"]["Privileged"], "search service publishes ports or is privileged"
    assert not any(e.startswith("SEARXNG_SECRET=") and len(e) < 40 for e in xng["Config"]["Env"]), "weak search service secret"
    link = inspect(env, SEARCH_LINK)
    assert sorted(link["NetworkSettings"]["Networks"]) == ["atl_app_installer", "atl_app_search"], "relay networks differ"
    inst = inspect(env, container)
    assert sorted(inst["NetworkSettings"]["Networks"]) == ["atl_app_installer"], "installer reaches the search network directly"
    envs = dict(e.split("=", 1) for e in inst["Config"]["Env"])
    assert envs.get("NO_PROXY") == alias and envs.get("no_proxy") == alias, "installer proxy exemption is not exactly the search alias"
    # Positive control from the installer itself, then refusals.
    fetch = ("fetch(process.argv[1],{signal:AbortSignal.timeout(6000)})"
             ".then(r=>{console.log('status',r.status)}).catch(e=>{console.log('refused',e.cause?.code||e.name);process.exit(3)})")
    target = f"http://{alias}:{port}/healthz"
    ok = docker(env, "exec", container, "node", "-e", fetch, target, timeout=30)
    assert ok.startswith("status 200"), f"installer cannot reach its search relay: {ok}"
    for network, why in (("atl_app_installer", "a non-peer on the installer network"), ("none", "an isolated container")):
        r = subprocess.run(["docker", "run", "--rm", "--pull=never", f"--network={network}", "--read-only", "--cap-drop=ALL",
                            "--entrypoint=node", image, "-e", fetch, target], env=env, capture_output=True, text=True, timeout=60)
        assert r.returncode != 0 and "status" not in r.stdout, f"{why} reached the search service: {r.stdout}"
    for token, tool, want in (("invalid", "web_search", (401, 403)), ("env", "atl_no_such_tool", (404,))):
        got = probe(env, lock, container, tool, token)
        assert got["status"] in want, f"gateway {tool}/{token} returned {got.get('status')} {got.get('error')}"
    print("PASS: search relay reachable only from the ordinary installer; service isolated; gateway refused a bad "
          "token and an unknown tool", flush=True)


def openclaw_bootstrap(url, headers, env, lock):
    infra = lock["infrastructure"]
    plugin = infra["search_plugin"]
    xng = infra["searxng"]
    relay = infra["search_relay"]
    expected_digest = manifest_digest(plugin["archive_files_sha256"], plugin["installed_links"])

    def api(path="", payload=None, prefix="/api/v1/bootstrap"):
        method = "GET" if payload is None else "POST"
        body = None if payload is None else json.dumps(payload).encode()
        timeout = 45 if path == "/plan" else 12
        code, _, response = request(url, method, prefix + path, headers, body, timeout=timeout)
        result = json.loads(response)
        assert code == 200, f"{prefix}{path}: HTTP {code}: {result}"
        return result

    def run_setup(plan, search_on=True):
        approval = {"digest": plan["digest"], "plan_digest": plan["plan_digest"],
                    "acknowledge_unqualified": not plan["lock_qualified"] or plan["digest_source"] != "lock"}
        expect_reject(url, headers, "/bootstrap/approve", {**approval, "plan_digest": "sha256:" + "1" * 64}, "plan_mismatch")
        result = api("/approve", approval)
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
        want_state = "ready" if search_on else "degraded"
        assert status["state"] == want_state, f"OpenClaw setup failed or timed out (expected {want_state}): {status}"
        steps = "\n".join(status["steps"])
        assert "obtaining the approved search plugin" in steps and "installing the search plugin offline" in steps, steps
        record = result["record"]
        assert record["plan_digest"] == plan["plan_digest"] and record["config_revision"] == plan["config_revision"]
        sp = record["search_plugin"]
        assert (sp["package"], sp["version"], sp["integrity"], sp["manifest_digest"]) == (
            plugin["package"], plugin["version"], plugin["integrity"], expected_digest), sp
        assert result["search_plugin"]["state"] == "installed", result["search_plugin"]
        svc = record["search_service"]
        assert svc["image"] == plan["search_service"]["image"] and svc["config_hash"] == plan["search_service"]["config_hash"], svc
        check = svc["check"]
        if search_on:
            assert check["outcome"] == "passed" and check["results"] > 0, check
            print(json.dumps({"check": "openclaw_gateway_web_search", "source_commit": env["ATL_EXPECT_SHA"],
                              "platform": env["ATL_EXPECT_PLATFORM"], "outcome": check["outcome"],
                              "results": check["results"], "usable_by_engine": check.get("usable_by_engine"),
                              "unresponsive_engines": check.get("unresponsive_engines"),
                              "credentials_used": False}, sort_keys=True), flush=True)
            assert any(n > 0 for e, n in (check.get("usable_by_engine") or {}).items() if e in xng["engines"]), (
                "no locked engine returned usable results in the same-profile diagnostic")
        else:
            assert check["outcome"] == "skipped_search_off", check
        return result

    def check_installer(active, baseline):
        # Effective configuration: base policy plus the lock's search overlay.
        overlay = infra["installer_search_config" if active else "installer_search_off_config"]
        for path, value in merged(lock["installer_config"], overlay).items():
            got = json.loads(docker(env, "exec", container, *lock["cli_argv"], "config", "get", path, "--json", timeout=60))
            assert got == value, f"wrong effective installer configuration at {path}: {got!r}"
        # Installed bytes, checked independently of ATL's verifier.
        observed = json.loads(docker(env, "exec", container, "node", "-e", MANIFEST_JS, plugin["installed_root"]))
        assert observed["files"] == plugin["archive_files_sha256"] and observed["links"] == plugin["installed_links"], (
            "installed plugin differs from the locked file manifest")
        after = inventory(env, lock, container=container)
        want = [plugin["id"]] if active else []
        assert after["enabled"] == want, f"effective plugin activation {after['enabled']}, expected {want}"
        assert after["plugins"][plugin["id"]]["version"] == plugin["version"]
        # R8: no regression or unintended activation in route model resolution.
        assert after["route_catalog"] == baseline["route_catalog"], (
            f"route catalog changed: before {baseline['route_catalog']}, after {after['route_catalog']}")
        print(json.dumps({
            "check": "openclaw_installer_search_plugin_policy", "source_commit": env["ATL_EXPECT_SHA"],
            "platform": env["ATL_EXPECT_PLATFORM"], "image": image, "search_active": active,
            "plugin": plugin["id"], "version": plugin["version"], "integrity": plugin["integrity"],
            "manifest_digest": manifest_digest(observed["files"], observed["links"]), "links": observed["links"],
            "plugins_enabled_before": baseline["enabled"], "plugins_enabled_after": after["enabled"],
            "plugins_discovered_before": baseline["discovered"], "plugins_discovered_after": after["discovered"],
            "route_catalog_before": baseline["route_catalog"], "route_catalog_after": after["route_catalog"],
            "model_inference_exercised": False,
        }, sort_keys=True), flush=True)

    initial = api()
    probe = initial["engine"]
    assert probe["reachable"] and probe["local"] and probe["os"] == "linux", probe["problems"]
    assert initial["bootstrap"]["state"] == "not_started" and initial["record"] is None
    target = "linux/" + probe["arch"]
    assert target == env["ATL_EXPECT_PLATFORM"], f"unexpected Docker platform {target}"
    print(f"Docker {probe['server_version']} on {target}", flush=True)

    # Fresh default: search is reported on before the first setup, and setup
    # must activate it and pass a live search without any opt-in.
    code, _, body = request(url, "GET", "/api/v1/settings", headers, timeout=12)
    assert code == 200 and json.loads(body)["search.enabled"] == "true", "search is not on by default for a fresh setup"
    plan = api("/plan", {})
    digest = plan["digest"]
    repository = plan["repository"]
    assert repository == "ghcr.io/openclaw/openclaw", repository
    assert plan["platform"] == target and re.fullmatch(r"sha256:[0-9a-f]{64}", digest), plan
    pinned = lock["image"]["digests"].get(target)
    if pinned:
        assert digest == pinned and plan["digest_source"] == "lock"
    pp = plan["search_plugin"]
    assert (pp["package"], pp["version"], pp["tarball"], pp["integrity"], pp["archive_bytes"], pp["manifest_digest"],
            pp["accepted_surface"]) == (plugin["package"], plugin["version"], plugin["tarball"], plugin["integrity"],
                                        plugin["archive_bytes"], expected_digest, plugin["declared_surface"]), pp
    assert re.fullmatch(r"sha256:[0-9a-f]{64}", plan["plan_digest"]) and plan["config_revision"].startswith("sha256:")
    assert not plan["lock_qualified"], "an unqualified infrastructure lock was presented as qualified"
    ps = plan["search_service"]
    assert ps["image"] == xng["repository"] + "@" + xng["digests"][target] and ps["engines"] == xng["engines"] and (
        ps["destinations"] == xng["destinations"]) and ps["config_hash"].startswith("sha256:"), ps
    image = f"{repository}@{digest}"
    print(f"Approving {image} and {pp['package']}@{pp['version']} ({plan['digest_source']})", flush=True)
    result = run_setup(plan)
    record = result["record"]
    assert record["image"] == image and record["digest"] == digest, record
    assert record["version"] not in ("", "unknown"), record
    if lock["image"]["version"]:
        assert record["version"] == lock["image"]["version"], record
    assert any("downloading the approved OpenClaw image" in step for step in result["bootstrap"]["steps"])
    stage = Path(env["AILAB_HOME"]).rglob(plugin["stage_file"])
    staged, = list(stage)
    assert staged.stat().st_mode & 0o777 == 0o444, "staged plugin archive is writable"

    container = "atl_installer_openclaw"
    assert docker(env, "inspect", "--format", "{{.State.Running}} {{.Image}}", container) == (
        "true " + docker(env, "image", "inspect", "--format", "{{.Id}}", image)
    ), "installer gateway is stopped or is running a different image"
    # Pre-activation baseline: same pinned image, base installer policy,
    # throwaway offline state. Measured live, not copied from an older run.
    baseline = inventory(env, lock, image=image, batch=json.dumps(lock["installer_config"]))
    assert baseline["enabled"] == [], f"baseline enables plugins: {baseline['enabled']}"
    check_installer(True, baseline)
    check_search_topology(env, lock, container, image)
    # Re-read via ATL so Ready performs a fresh live gateway health probe and drift check.
    assert api()["bootstrap"]["state"] == "ready", "gateway failed its post-configuration health check"
    names = docker(env, "ps", "-a", "--format", "{{.Names}}").splitlines()
    assert "atl_personal_openclaw" not in names and "atl_privinstaller_openclaw" not in names, names

    # Drift fails closed, and only a freshly approved plan repairs it.
    docker(env, "exec", container, "node", "-e",
           "require('fs').appendFileSync(process.env.OPENCLAW_STATE_DIR+'/" + plugin["installed_root"] + "/README.md','x')")
    drift = api()["bootstrap"]
    assert drift["state"] == "failed" and "differ from the approved version" in drift["error"], drift
    print("PASS: modified search plugin files blocked the installation assistant", flush=True)
    # Opt-out revokes the relay at once; the assistant stays usable.
    api("", {"search.enabled": "false"}, prefix="/api/v1/settings")
    assert SEARCH_LINK not in docker(env, "ps", "-a", "--format", "{{.Names}}").splitlines(), "opt-out left the search relay"
    repair = api("/plan", {})
    run_setup(repair, search_on=False)
    check_installer(False, baseline)
    assert SEARCH_LINK not in docker(env, "ps", "-a", "--format", "{{.Names}}").splitlines()
    print("PASS: turning search off removed the relay at once and a repaired setup kept it off", flush=True)
    # Re-enable: without a new live check the setup must not report ready.
    api("", {"search.enabled": "true"}, prefix="/api/v1/settings")
    reenabled = api()["bootstrap"]
    assert reenabled["state"] == "degraded", f"search re-enabled without a passed live check reports {reenabled['state']}"
    run_setup(api("/plan", {}))
    assert api()["bootstrap"]["state"] == "ready"
    print(f"PASS: packaged ATL downloaded {image}, installed {pp['package']}@{pp['version']} offline, "
          f"verified its files and policy, blocked drift and repaired it through a fresh approved plan")


def installed_cycle(binary, env, log, by_signal, openclaw_lock=None, infrastructure=False, resume=False):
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
            if resume:
                deadline = time.monotonic() + 240
                while time.monotonic() < deadline:
                    code, _, body = request(url, "GET", "/api/v1/bootstrap", headers, timeout=15)
                    if code == 200 and json.loads(body)["bootstrap"]["state"] == "ready":
                        break
                    time.sleep(3)
                else:
                    raise AssertionError(f"relaunch did not resume a ready setup: {json.loads(body)['bootstrap']}")
                names = docker(env, "ps", "-a", "--format", "{{.Names}}").splitlines()
                for name in ("atl_installer_openclaw", SEARXNG, SEARCH_LINK):
                    assert names.count(name) == 1, f"{name} missing or duplicated after relaunch: {names}"
                print("PASS: relaunch resumed the approved infrastructure without duplicates or a new approval", flush=True)
            if by_signal:
                child.send_signal(signal.SIGTERM)
            else:
                code, _, body = request(url, "POST", "/api/v1/quit", headers, b"{}")
                assert code == 202 and json.loads(body) == {"state": "shutting_down"}, f"Quit returned HTTP {code}"
            assert child.wait(timeout=45) == 0, f"supervisor shutdown failed:\n{log.read_text()}"
            if infrastructure:
                running = docker(env, "ps", "--format", "{{.Names}}").splitlines()
                assert not {"atl_installer_openclaw", SEARXNG, SEARCH_LINK} & set(running), f"Quit left infrastructure running: {running}"
                print("PASS: Quit stopped the installer, its search relay and the search service", flush=True)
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
            lock_dir = Path(__file__).resolve().parent.parent / "internal/installer"
            lock = json.loads((lock_dir / "openclaw.lock.json").read_text())
            lock["infrastructure"] = json.loads((lock_dir / "infrastructure.lock.json").read_text())
            assert not docker(env, "ps", "-aq"), "live OpenClaw test requires a disposable engine with no containers"
            assert not docker(env, "volume", "ls", "-q"), "live OpenClaw test requires an engine with no volumes"
            networks = docker(env, "network", "ls", "--format", "{{.Name}}").splitlines()
            assert set(networks) <= {"bridge", "host", "none"}, "live OpenClaw test requires fresh Docker networks"
            assert not docker(env, "image", "ls", "-q", lock["image"]["repository"]), "OpenClaw image already cached"
        log = root / "supervisor-smoke.log"
        installed_cycle(binary, env, log, by_signal=False, openclaw_lock=lock, infrastructure=lock is not None)
        db, = data.rglob("atl.db")
        inode = db.stat().st_ino
        installed_cycle(binary, env, log, by_signal=True, infrastructure=lock is not None, resume=lock is not None)
        assert db.stat().st_ino == inode, "relaunch replaced the database"
        print("PASS: packaged supervisor accepted authenticated Quit, exited, relaunched with its existing database and drained SIGTERM")


if __name__ == "__main__":
    main()
