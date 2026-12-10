#!/usr/bin/env python3
"""Check the packaged supervisor and optionally its real OpenClaw setup."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import http.client
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import select
import signal
import shutil
import subprocess
import tempfile
from threading import Barrier
import time
from urllib.parse import urlsplit

from atl_test_engine import REQUIRED_ENV, Refused, preflight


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
const fs = require("node:fs");
const { pathToFileURL } = require("node:url");
function claw(...args) {
  const r = spawnSync(process.execPath, ["dist/index.js", ...args], {encoding: "utf8", maxBuffer: 16 << 20, timeout: 90000});
  if (r.status !== 0) { console.error(args.slice(0, 2).join(" ") + " exited " + r.status); process.exit(1); }
  return r.stdout;
}
const batch = process.argv[process.argv.length - 1];
if (batch !== "-") claw("config", "set", "--batch-json", batch);
const plugins = JSON.parse(claw("plugins", "list", "--json")).plugins;
const models = JSON.parse(claw("models", "list", "--all", "--json")).models;
// Use the real agent resolver shipped in the pinned image, without inference.
const { references, localConfig } = JSON.parse(process.argv[process.argv.length - 2]);
(async () => {
  // npm and the image can use different chunk hashes. The pinned image's
  // compiled resolver preserves the upstream source marker and export name.
  const candidates = fs.readdirSync("dist").filter(name => /^model-[\w-]+\.mjs$/.test(name));
  const modules = [];
  for (const name of candidates) {
    const source = fs.readFileSync("dist/" + name, "utf8");
    if (!source.includes("src/agents/embedded-agent-runner/model.ts") ||
        !/\bfunction resolveModelAsync\(/.test(source)) continue;
    const exp = source.match(/\bexport\s*\{[^}]*?\bresolveModelAsync(?:\s+as\s+([\w$]+))?\s*[,}]/);
    if (exp) modules.push({name, exportName: exp[1] || "resolveModelAsync"});
  }
  if (modules.length !== 1) throw Error("expected one pinned agent model resolver, found " + modules.length);
  const {name, exportName} = modules[0];
  const resolvedModule = await import(pathToFileURL(process.cwd() + "/dist/" + name));
  const resolveModelAsync = resolvedModule[exportName];
  const config = JSON.parse(fs.readFileSync(process.env.OPENCLAW_STATE_DIR + "/openclaw.json", "utf8"));
  const resolution = {};
  for (const [route, ref] of Object.entries(references)) {
    const slash = ref.indexOf("/");
    const effective = structuredClone(config);
    if (route === "local") {
      for (const {path, value} of localConfig) {
        const parts = path.split(".");
        const key = parts.pop();
        let target = effective;
        for (const part of parts) target = target[part] ??= {};
        target[key] = value;
      }
    }
    const result = await resolveModelAsync(ref.slice(0, slash), ref.slice(slash + 1), undefined, effective, {
      skipAgentDiscovery: true,
      allowBundledStaticCatalogFallback: true,
      deferProviderDynamicModelPreparation: true,
    });
    if (result.model) {
      resolution[route] = {reference: ref, provider: result.model.provider, model: result.model.id};
    } else if (result.error) {
      resolution[route] = {reference: ref, status: "unqualified"};
    } else {
      throw Error("unexpected resolver result for " + route);
    }
  }
  console.log(JSON.stringify({plugins: plugins.map(p => ({id: p.id, enabled: p.enabled, version: p.version, rootDir: p.rootDir})),
                              refs: models.map(m => m.key), resolution}));
})().catch(e => { console.error("pinned model resolver failed:", e.name, e.code || e.message); process.exitCode = 1; });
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
    examples = {"chatgpt_subscription": "gpt-5.1-codex", "claude_subscription": "claude-sonnet-4-6",
                "openrouter": "openai/gpt-5.1", "local": "atl-native-sample"}
    assert examples.keys() == lock["model_prefix"].keys()
    refs = json.dumps({
        "references": {route: lock["model_prefix"][route] + model for route, model in examples.items()},
        "localConfig": [{"path": entry["path"], "value": entry["value"].replace("{endpoint}", "http://127.0.0.1:9/v1")}
                        for entry in lock["local_provider_config"]],
    })
    if container:
        out = docker(env, "exec", container, "node", "-e", INVENTORY_JS, refs, "-", timeout=180)
    else:
        out = docker(env, "run", "--rm", "--pull=never", "--network=none", "--read-only", "--cap-drop=ALL",
                     "--security-opt=no-new-privileges:true", "--memory=2g",
                     "--tmpfs=/tmp:rw,nosuid,nodev,size=671088640",
                     "--tmpfs=/home/node/.openclaw:rw,nosuid,nodev,uid=1000,gid=1000,mode=0700,size=67108864",
                     *[f"--env={k}={v}" for k, v in lock["env"].items()],
                     "--entrypoint=node", image, "-e", INVENTORY_JS, refs, batch, timeout=240)
    data = json.loads(out.splitlines()[-1])
    assert all(re.fullmatch(r"[a-zA-Z0-9_.-]+", p["id"]) and type(p["enabled"]) is bool for p in data["plugins"])
    refs = set(data["refs"])
    return {
        "enabled": sorted(p["id"] for p in data["plugins"] if p["enabled"]),
        "resolution": data["resolution"],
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


def probe(env, lock, container, tool, token, query="SearXNG documentation"):
    payload = json.dumps({"port": lock["gateway_port"], "tool": tool, "query": query, "count": 3, "token": token})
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
    # Give the unrelated workload a separate, actual internal Docker network.
    # A Docker startup error must never be counted as a successful denial.
    unrelated = docker(env, "network", "create", "--internal", "atl-ci-unrelated-search-client")
    try:
        for network, why in (("atl_app_installer", "a non-peer on the installer network"),
                             ("none", "an isolated container"), (unrelated, "an unrelated workload")):
            r = subprocess.run(["docker", "run", "--rm", "--pull=never", f"--network={network}", "--read-only",
                                "--cap-drop=ALL", "--entrypoint=node", image, "-e", fetch, target],
                               env=env, capture_output=True, text=True, timeout=60)
            assert r.returncode == 3 and r.stdout.startswith("refused "), (
                f"the HTTP refusal probe did not complete as expected for {why} (exit {r.returncode})")
    finally:
        docker(env, "network", "rm", unrelated)
    egress = inspect(env, "atl_search_egress")
    assert set(egress["NetworkSettings"]["Networks"]) == {"atl_app_search", "atl_egress"}
    networks = json.loads(docker(env, "network", "inspect", "atl_app_search", "atl_app_installer", "atl_egress"))
    assert all(not net["EnableIPv6"] for net in networks), "expected IPv6 to be disabled on all search-path networks"
    assert all(net["Internal"] for net in networks if net["Name"] != "atl_egress")
    argv = egress["Config"]["Cmd"]
    allowed = [argv[i + 1] for i, arg in enumerate(argv) if arg == "--allow"]
    assert sorted(allowed) == sorted(infra["searxng"]["destinations"]) and "--allow-internal" not in argv
    for destination in ("outside-atl.invalid:443", "127.0.0.1:443", "[::1]:443"):
        status = docker(env, "run", "--rm", "--pull=never", "--network=atl_app_search",
                        "--read-only", "--cap-drop=ALL", egress["Image"],
                        "proxy-probe", "--target", destination, timeout=30)
        assert status == "403", f"search egress did not explicitly deny {destination}"
    for token, tool, want in (("invalid", "web_search", (401, 403)), ("env", "atl_no_such_tool", (404,))):
        got = probe(env, lock, container, tool, token)
        assert got["status"] in want, f"gateway {tool}/{token} returned {got.get('status')} {got.get('error')}"
    print("PASS: ordinary installer reached the search relay; non-peer, isolated and unrelated probes were denied; gateway refused a bad "
          "token and an unknown tool", flush=True)



GATEWAY_UNAVAILABLE_JS = r"""
const http = require("node:http");
const { spawn } = require("node:child_process");
const server = http.createServer((req, res) => {
  const expected = req.method === "POST" && req.url === "/tools/invoke" &&
                   req.headers.authorization === "Bearer " + process.env.OPENCLAW_GATEWAY_TOKEN;
  const oversized = process.argv[2] === "oversized";
  res.writeHead(expected ? (oversized ? 200 : 503) : 403, {"Content-Type": "application/json"});
  res.end(oversized ? "x".repeat(1000001) : JSON.stringify({error: {type: expected ? "unavailable" : "forbidden"}}));
});
server.listen(0, "127.0.0.1", () => {
  const child = spawn(process.execPath, ["-e", process.argv[1]], {stdio: ["pipe", "inherit", "inherit"]});
  child.stdin.end(JSON.stringify({port: server.address().port, token: "env", tool: "web_search"}));
  child.on("exit", code => { server.close(); process.exitCode = code === 0 ? 0 : 1; });
});
"""


DISCOVERY_PROVIDER_JS = r"""
const http = require("node:http");
const { spawn } = require("node:child_process");
const [wrapper, run, script, basePolicy] = process.argv.slice(1);
const reply = JSON.stringify({schema:"atl.discovery/1",candidates:[]});
let count = 0, refused = false;
const server = http.createServer((req, res) => {
  const input = [];
  req.on("data", chunk => input.push(chunk));
  req.on("end", () => {
    const body = JSON.parse(Buffer.concat(input).toString("utf8"));
    if (req.url !== "/v1/chat/completions" || (body.tools || []).length !== 0) {
      refused = true;
      res.writeHead(400).end();
      return;
    }
    count++;
    res.writeHead(200, {"Content-Type":"text/event-stream"});
    for (const [delta, reason] of [[{role:"assistant",content:reply},null],[{},"stop"]]) {
      const chunk = {id:"atl-test",object:"chat.completion.chunk",created:1,model:"fixture",
                     choices:[{index:0,delta,finish_reason:reason}]};
      res.write("data: " + JSON.stringify(chunk) + "\n\n");
    }
    res.end("data: [DONE]\n\n");
  });
});
server.listen(0, "127.0.0.1", () => {
  const config = JSON.parse(basePolicy);
  config.models = {providers:{"atl-local":{
    baseUrl:"http://127.0.0.1:"+server.address().port+"/v1",
    api:"openai-completions",apiKey:"synthetic-fixture-key",
    models:[{id:"fixture",name:"Fixture",contextWindow:8192,maxTokens:1024}]
  }}};
  const child = spawn(process.execPath, ["-e",wrapper,run,"--isolate-auth",script,"agent","exec",
    "--message-file","-","--cwd","/tmp","--json","--model","atl-local/fixture","--code-mode","direct",
    "--timeout","20","--config-override",JSON.stringify(config)], {stdio:["pipe","inherit","inherit"]});
  child.stdin.end("Return the synthetic fixture JSON.");
  child.on("exit", code => {
    server.close();
    process.exitCode = code === 0 && count > 0 && !refused ? 0 : 1;
  });
});
"""


def check_discovery_cli(env, lock, container):
    cli = docker(env, "exec", container, *lock["cli_argv"], "agent", "exec", "--help", timeout=60)
    assert all(flag in cli for flag in ("--config-override", "--message-file", "--code-mode"))
    wrapper = (Path(__file__).resolve().parent.parent / "internal/installer/discovery_turn.js").read_text()
    run = secrets.token_hex(12)
    base = ["docker", "exec", container, "node", "-e", wrapper, run]
    command = "console.log('native discovery child ready'); setInterval(() => {}, 1000)"
    with subprocess.Popen([*base, "-e", command], env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True) as child:
        try:
            ready, _, _ = select.select([child.stdout], [], [], 15)
            assert ready and child.stdout.readline().strip() == "native discovery child ready"
            docker(env, *base[1:], "--cancel")
            assert child.wait(timeout=10) == 130, "discovery cancellation did not drain the in-container worker"
        finally:
            if child.poll() is None:
                child.kill()
    # Verify the real paid-mode command reaches model resolution with
    # its scratch auth scope and deny-all config. An unknown provider has no
    # inference path. A flag parser/configuration error fails this check.
    override = '{"tools":{"allow":[],"alsoAllow":[],"deny":["*"],"toolSearch":false},"agents":{"defaults":{"model":{"fallbacks":[]}}}}'
    run = secrets.token_hex(12)
    trial = subprocess.run(["docker", "exec", "-i", container, "node", "-e", wrapper, run, "--isolate-auth",
                            *lock["cli_argv"][1:], "agent", "exec", "--message-file", "-", "--cwd", "/tmp",
                            "--json", "--model", "atl-invalid-provider/no-model", "--code-mode", "direct",
                            "--timeout", "10", "--config-override", override], input="Public native check.",
                           env=env, text=True, capture_output=True, timeout=45)
    message = trial.stdout + trial.stderr
    assert trial.returncode != 0 and ("Unknown model" in message or "Unknown provider" in message), (
        "isolated agent exec failed before model resolution or unexpectedly accepted the invalid provider")
    out = docker(env, "exec", container, "node", "-e", DISCOVERY_PROVIDER_JS, wrapper, secrets.token_hex(12),
                 lock["cli_argv"][1], override, timeout=60)
    result = json.loads(out)
    assert result["ok"] and json.loads(result["final"]) == {"schema": "atl.discovery/1", "candidates": []}
    print("PASS P2-05: pinned discovery CLI returned a final from a synthetic loopback provider without exposing any tools",
          flush=True)


def check_gateway_unavailable(env, container):
    out = docker(env, "exec", container, "node", "-e", GATEWAY_UNAVAILABLE_JS, PROBE_JS)
    report = json.loads(out)
    assert report["status"] == 503 and report.get("error") == "unavailable" and not report.get("results")
    out = docker(env, "exec", container, "node", "-e", GATEWAY_UNAVAILABLE_JS, PROBE_JS, "oversized")
    report = json.loads(out)
    assert report["status"] == 200 and report.get("error") == "response_too_large" and not report.get("results")
    print("PASS P1-03: fixed native probe preserved HTTP 503 and refused an oversized HTTP 200 body", flush=True)


def check_live_search_transport(env, lock, container):
    def observations():
        relay = docker(env, "logs", SEARCH_LINK).splitlines()
        proxy = docker(env, "logs", "atl_search_egress").splitlines()
        return relay, proxy

    # Reset the upstream connection pool before measuring the isolated call.
    docker(env, "restart", SEARXNG, timeout=45)
    alias = lock["infrastructure"]["search_relay"]["alias"]
    port = lock["infrastructure"]["search_relay"]["port"]
    health = ("fetch(process.argv[1],{signal:AbortSignal.timeout(3000)})"
              ".then(r=>console.log(r.status)).catch(()=>console.log('unreachable'))")
    deadline = time.monotonic() + 60
    while time.monotonic() < deadline:
        if docker(env, "exec", container, "node", "-e", health, f"http://{alias}:{port}/healthz") == "200":
            break
        time.sleep(1)
    else:
        raise AssertionError("search service did not recover before measuring gateway transport")
    before_relay, before_proxy = observations()
    report = probe(env, lock, container, "web_search", "env", "SearXNG search configuration guide")
    assert report["status"] == 200 and report.get("provider") == "searxng", "gateway did not use SearXNG"
    usable = sum(urlsplit(row["url"]).scheme == "https" and bool(urlsplit(row["url"]).hostname)
                 and bool(row["title"].strip()) and bool(row["snippet"].strip()) for row in report["results"])
    assert usable > 0, "gateway did not return a usable source URL and snippet"
    after_relay, after_proxy = observations()
    relayed = after_relay[len(before_relay):].count("search relay connected")
    destinations = [line.rsplit(" ", 1)[-1] for line in after_proxy[len(before_proxy):]
                    if " allow CONNECT " in line]
    assert relayed > 0, "gateway search produced no observed search-relay connection"
    allowed = lock["infrastructure"]["searxng"]["destinations"]
    assert destinations and set(destinations) <= set(allowed), "gateway search lacked approved upstream CONNECT evidence"
    print(json.dumps({"check": "gateway_search_transport", "source_commit": env["ATL_EXPECT_SHA"],
                      "platform": env["ATL_EXPECT_PLATFORM"], "usable_results": usable,
                      "relay_connections": relayed, "connect_destinations": sorted(set(destinations))}), flush=True)

def openclaw_bootstrap(url, headers, env, lock, *, initial_only=False):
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

    def run_setup(plan, search_on=True, reuse_installer=False, fresh=False):
        approval = {"digest": plan["digest"], "plan_digest": plan["plan_digest"],
                    "acknowledge_unqualified": not plan["lock_qualified"] or plan["digest_source"] != "lock"}
        expect_reject(url, headers, "/bootstrap/approve", {**approval, "plan_digest": "sha256:" + "1" * 64}, "plan_mismatch")
        if fresh:
            expect_reject(url, headers, "/bootstrap/approve",
                          {**approval, "acknowledge_unqualified": False}, "unqualified_lock")
            for kind in ("ps", "volume", "network", "image"):
                args = ("-aq",) if kind == "ps" else ("ls", "-q")
                assert docker(env, kind, *args) == pristine[kind], f"setup changed {kind} before approval"

            barrier = Barrier(2, timeout=10)

            def submit():
                barrier.wait()
                code, _, body = request(url, "POST", "/api/v1/bootstrap/approve", headers,
                                        json.dumps(approval).encode(), timeout=12)
                return code, json.loads(body)

            with ThreadPoolExecutor(max_workers=2) as pool:
                first, second = pool.submit(submit), pool.submit(submit)
                responses = sorted((first.result(), second.result()), key=lambda item: item[0])
            assert [code for code, _ in responses] == [200, 409], "expected exactly one concurrent approval"
            assert responses[1][1].get("code") == "bootstrap_running", "duplicate was refused for the wrong reason"
            result = responses[0][1]
            print("PASS P1-02: no setup effects before approval; stale, unacknowledged and concurrent duplicate approvals refused",
                  flush=True)
        else:
            result = api("/approve", approval)
        deadline = time.monotonic() + 20 * 60
        last_stage = None
        while result["bootstrap"]["state"] == "running" and time.monotonic() < deadline:
            stage = result["bootstrap"].get("stage")
            if stage != last_stage:
                print(f"Setup stage: {stage}", flush=True)
                last_stage = stage
            time.sleep(2)
            try:
                result = api()
            except (TimeoutError, ConnectionError) as error:
                print(f"Waiting for the approved setup status after a transient read failure: {error}", flush=True)
        status = result["bootstrap"]
        want_state = "ready" if search_on else "degraded"
        assert status["state"] == want_state, f"OpenClaw setup failed or timed out (expected {want_state}): {status}"
        steps = "\n".join(status["steps"])
        if reuse_installer:
            assert "reusing the verified running installation assistant" in steps, steps
        else:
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
        assert after["resolution"].keys() == lock["model_prefix"].keys()
        assert after["resolution"] == baseline["resolution"], "search plugin policy changed pinned model resolution"
        print(json.dumps({
            "model_resolution": after["resolution"],
            "check": "openclaw_installer_search_plugin_policy", "source_commit": env["ATL_EXPECT_SHA"],
            "platform": env["ATL_EXPECT_PLATFORM"], "image": image, "search_active": active,
            "plugin": plugin["id"], "version": plugin["version"], "integrity": plugin["integrity"],
            "manifest_digest": manifest_digest(observed["files"], observed["links"]), "links": observed["links"],
            "plugins_enabled_before": baseline["enabled"], "plugins_enabled_after": after["enabled"],
            "plugins_discovered_before": baseline["discovered"], "plugins_discovered_after": after["discovered"],
            "route_catalog_before": baseline["route_catalog"], "route_catalog_after": after["route_catalog"],
            "model_inference_exercised": False,
        }, sort_keys=True), flush=True)

    pristine = {kind: docker(env, kind, *(("-aq",) if kind == "ps" else ("ls", "-q")))
                for kind in ("ps", "volume", "network", "image")}
    initial = api()
    engine_info = initial["engine"]
    assert engine_info["reachable"] and engine_info["local"] and engine_info["os"] == "linux", engine_info["problems"]
    assert initial["bootstrap"]["state"] == "not_started" and initial["record"] is None
    target = "linux/" + engine_info["arch"]
    assert target == env["ATL_EXPECT_PLATFORM"], f"unexpected Docker platform {target}"
    print(f"Docker {engine_info['server_version']} on {target}", flush=True)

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
    result = run_setup(plan, fresh=True)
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

    if initial_only:
        check_live_search_transport(env, lock, container)
        return result["record"]

    # Exercise failure and repair through the same entry points the owner uses.
    running_installer = inspect(env, container)
    existing_helpers = {name: inspect(env, name) for name in (SEARCH_LINK, "atl_search_egress")}
    state_volume = docker(env, "volume", "inspect", "--format", "{{.CreatedAt}}", "atl_installer_state")
    docker(env, "stop", SEARXNG, timeout=45)
    outage = api()["bootstrap"]
    assert outage["state"] == "degraded" and "known official URLs still work" in outage["error"], (
        "a search outage did not leave the known-URL flow available in setup status")
    failed_search = probe(env, lock, container, "web_search", "env")
    assert failed_search["status"] > 0 and failed_search.get("error") and not failed_search.get("results"), (
        "the reachable gateway did not return a search error while SearXNG was down")
    # run_setup requires a successful authenticated gateway search with usable results.
    run_setup(api("/plan", {}), reuse_installer=True)
    repaired_installer = inspect(env, container)
    assert repaired_installer["Id"] == running_installer["Id"], "search repair replaced the running installer"
    assert repaired_installer["State"]["StartedAt"] == running_installer["State"]["StartedAt"], (
        "search repair restarted the running installer")
    assert docker(env, "volume", "inspect", "--format", "{{.CreatedAt}}", "atl_installer_state") == state_volume, (
        "search repair replaced the installer state volume")
    for name, previous in existing_helpers.items():
        current = inspect(env, name)
        assert (current["Id"], current["State"]["StartedAt"]) == (previous["Id"], previous["State"]["StartedAt"]), (
            f"repair replaced or restarted the verified {name}")
    print("PASS: approved repair restored live search without replacing or restarting the installer, relay or egress proxy",
          flush=True)

    healthy = {name: inspect(env, name) for name in (SEARXNG, container, SEARCH_LINK)}
    docker(env, "stop", "atl_search_egress", timeout=45)
    assert api()["bootstrap"]["state"] == "degraded", "stopped upstream proxy did not degrade setup"
    run_setup(api("/plan", {}), reuse_installer=True)
    for name, previous in healthy.items():
        current = inspect(env, name)
        assert (current["Id"], current["State"]["StartedAt"]) == (previous["Id"], previous["State"]["StartedAt"]), (
            f"repair of the upstream proxy replaced or restarted the verified {name}")
    print("PASS P1-05: approved upstream proxy repair preserved every healthy search component", flush=True)

    check_live_search_transport(env, lock, container)
    check_gateway_unavailable(env, container)
    check_discovery_cli(env, lock, container)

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


def assert_no_credentials(content, known, source):
    assert not any(value in content for value in known), f"{source} contains a runtime credential"


def approve_packaged_display(url, headers, source_sha):
    def post(endpoint, payload, timeout):
        code, _, body = request(url, "POST", "/api/v1/display/" + endpoint, headers,
                                json.dumps(payload).encode(), timeout=timeout)
        result = json.loads(body)
        assert code == 200, f"display/{endpoint}: HTTP {code}: {result}"
        return result

    plan = post("plan", {}, 45)
    digest = plan["digest"]
    assert plan["lock_qualified"] is False
    expect_reject(url, headers, "/display/approve", {"digest": "sha256:" + "1" * 64}, "digest_mismatch")
    expect_reject(url, headers, "/display/approve", {"digest": digest}, "lock_unqualified")
    status = post("approve", {"digest": digest, "acknowledge_unqualified": True}, 180)
    ref = plan["reference"] + "@" + digest
    assert status["installed"] is True and status["image"] == ref
    print(json.dumps({"source_sha": source_sha, "browser_artifact": ref, "lock_sha256": plan["lock_sha256"]}),
          flush=True)
    return {"ATL_PACKAGED_BROWSER_REF": ref, "ATL_PACKAGED_BROWSER_LOCK": plan["lock_sha256"]}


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


def check_interrupted_setup(binary, env, lock, root, log):
    # Hold the first approved pull at the engine boundary. All surrounding
    # commands still go to the same disposable Docker engine.
    bindir = root / "interrupted-setup-bin"
    bindir.mkdir()
    marker = bindir / "pull-entered"
    wrapper = bindir / "docker"
    wrapper.write_text("""#!/bin/sh
if [ "$1" = pull ] && [ "$2" = --quiet ] && [ "$3" = "$ATL_HELD_IMAGE" ]; then
    touch "$ATL_HELD_PULL"
    exec sleep 90
fi
exec "$ATL_REAL_DOCKER" "$@"
""", encoding="utf-8")
    wrapper.chmod(0o700)
    real_docker = shutil.which("docker", path=env["PATH"])
    assert real_docker, "could not resolve Docker for interrupted setup"
    ref = lock["image"]["repository"] + "@" + lock["image"]["digests"][env["ATL_EXPECT_PLATFORM"]]
    interrupted = {**env, "PATH": str(bindir) + os.pathsep + env["PATH"], "ATL_HELD_IMAGE": ref,
                   "ATL_HELD_PULL": str(marker), "ATL_REAL_DOCKER": real_docker}
    with log.open("a") as diagnostics:
        child = subprocess.Popen([binary, "supervise"], env=interrupted, stdout=diagnostics, stderr=diagnostics)
        try:
            url = wait_for_supervisor(binary, interrupted, child)
            headers = owner_session(url)
            code, _, body = request(url, "POST", "/api/v1/bootstrap/plan", headers, b"{}", timeout=45)
            assert code == 200, "could not plan interrupted native setup"
            plan = json.loads(body)
            approval = {"digest": plan["digest"], "plan_digest": plan["plan_digest"], "acknowledge_unqualified": True}
            code, _, body = request(url, "POST", "/api/v1/bootstrap/approve", headers, json.dumps(approval).encode())
            assert code == 200 and json.loads(body)["bootstrap"]["state"] == "running"
            deadline = time.monotonic() + 30
            while not marker.is_file() and time.monotonic() < deadline:
                time.sleep(0.1)
            assert marker.is_file(), "setup did not reach the held native image pull"
            expect_reject(url, headers, "/quit", {}, "quit_busy")
            child.send_signal(signal.SIGTERM)
            assert child.wait(timeout=45) == 0, "supervisor did not drain the interrupted setup"
            assert not docker(env, "ps", "-q", "--filter", "label=atl.managed=true"), "interrupted setup left a runtime running"
            assert subprocess.run([binary, "url"], env=interrupted, capture_output=True, timeout=6).returncode != 0
        finally:
            if child.poll() is None:
                child.kill()
                child.wait(timeout=10)
    print("PASS P1-05: Quit refused an active packaged setup and SIGTERM drained the interrupted worker", flush=True)


def installed_cycle(binary, env, log, by_signal, openclaw_lock=None, resume=False, native_check=None):
    infrastructure = openclaw_lock is not None
    foreign_volume = None
    with log.open("a") as diagnostics:
        child = subprocess.Popen([binary, "supervise"], env=env, stdout=diagnostics, stderr=diagnostics)
        foreign = None
        try:
            url = wait_for_supervisor(binary, env, child)
            headers = owner_session(url)
            code, _, body = request(url, "GET", "/api/v1/session", headers)
            assert code == 200 and json.loads(body)["source_sha"] == env["ATL_EXPECT_SHA"]
            if infrastructure and not resume:
                openclaw_bootstrap(url, headers, env, openclaw_lock)
                if native_check is not None:
                    browser = approve_packaged_display(url, headers, env["ATL_EXPECT_SHA"])
                    code, _, body = request(url, "POST", "/api/v1/quit", headers, b'{"mode":"leave_running"}')
                    assert code == 202 and json.loads(body) == {"state": "shutting_down"}, "could not release packaged supervisor lock for the native fixture"
                    assert child.wait(timeout=45) == 0, "leave-running shutdown failed"
                    preflight(env, "checkpoint")
                    subprocess.run(
                        [native_check, "-test.timeout=11m", "-test.run=^TestNativePrivateSearchBoundary$", "-test.v"],
                        cwd=Path(__file__).resolve().parent.parent / "internal/atl",
                        env={**env, **browser, "ATL_NATIVE_PRIVATE_SEARCH": "1",
                             "GITHUB_ACTIONS": os.environ.get("GITHUB_ACTIONS", "")},
                        check=True, timeout=720,
                    )
                    child = subprocess.Popen([binary, "supervise"], env=env, stdout=diagnostics, stderr=diagnostics)
                    url = wait_for_supervisor(binary, env, child)
                    headers = owner_session(url)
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
                search = probe(env, openclaw_lock, "atl_installer_openclaw", "web_search", "env")
                assert search["status"] == 200 and search.get("provider") == "searxng" and any(
                    urlsplit(result["url"]).scheme == "https" and result["title"]
                    for result in search.get("results", [])
                ), "relaunched infrastructure did not return usable results from the locked search service"
                print("PASS: relaunch resumed live search without duplicates or a new approval", flush=True)
            credentials = []
            if infrastructure:
                for name, key in (("atl_installer_openclaw", "OPENCLAW_GATEWAY_TOKEN"), (SEARXNG, "SEARXNG_SECRET")):
                    pairs = inspect(env, name)["Config"]["Env"]
                    value, = [item.partition("=")[2] for item in pairs if item.startswith(key + "=")]
                    assert len(value) >= 24, f"{key} is missing or unexpectedly short"
                    credentials.append(value.encode())
                credentials.extend([
                    headers["Cookie"].partition("=")[2].encode(),
                    headers["X-CSRF-Token"].encode(),
                    urlsplit(url).query.partition("=")[2].encode(),
                ])
                assert all(len(value) >= 16 for value in credentials)
                code, _, snapshot = request(url, "GET", "/api/v1/diagnostics", headers)
                assert code == 200 and json.loads(snapshot)["schema"] == "atl.diagnostics/1"
                assert_no_credentials(snapshot, credentials, "diagnostics export")
                for name in ("atl_installer_openclaw", SEARXNG):
                    result = subprocess.run(["docker", "logs", name], env=env, capture_output=True, timeout=20)
                    assert result.returncode == 0, f"could not read logs for {name}"
                    assert_no_credentials(result.stdout + result.stderr, credentials, f"{name} logs")
                image = inspect(env, "atl_installer_openclaw")["Image"]
                foreign_volume = docker(env, "volume", "create")
                foreign = docker(env, "run", "--detach", "--pull=never", "--network=none", "--read-only",
                                 "--cap-drop=ALL", "--user", "0:0", "--mount", f"type=volume,source={foreign_volume},target=/foreign",
                                 "--entrypoint=node", image, "-e",
                                 "require('node:fs').writeFileSync('/foreign/marker', 'outside ATL'); setInterval(() => {}, 1000)")
                assert docker(env, "exec", foreign, "node", "-e",
                              "console.log(require('node:fs').readFileSync('/foreign/marker', 'utf8'))") == "outside ATL"
            if by_signal:
                child.send_signal(signal.SIGTERM)
            else:
                code, _, body = request(url, "POST", "/api/v1/quit", headers, b"{}")
                assert code == 202 and json.loads(body) == {"state": "shutting_down"}, f"Quit returned HTTP {code}"
            assert child.wait(timeout=45) == 0, "supervisor shutdown failed"
            if infrastructure:
                assert_no_credentials(log.read_bytes(), credentials, "supervisor log")
                running = docker(env, "ps", "--format", "{{.Names}}").splitlines()
                assert not {"atl_installer_openclaw", SEARXNG, SEARCH_LINK} & set(running), f"Quit left infrastructure running: {running}"
                all_names = docker(env, "ps", "-a", "--format", "{{.Names}}").splitlines()
                assert not {SEARCH_LINK, "atl_search_egress", "atl_installer_egress"} & set(all_names), (
                    "Quit left a stateless foundational relay or egress helper")
                assert not docker(env, "ps", "-q", "--filter", "label=atl.managed=true"), "Quit left an ATL container running"
                assert inspect(env, foreign)["State"]["Running"], "Quit stopped an unrelated container"
                assert docker(env, "exec", foreign, "node", "-e",
                              "console.log(require('node:fs').readFileSync('/foreign/marker', 'utf8'))") == "outside ATL", (
                    "Quit changed unrelated volume data")
                print("PASS: Quit stopped ATL infrastructure, removed stateless helpers and left an unrelated container running", flush=True)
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
            if foreign is not None:
                docker(env, "stop", foreign, timeout=30)
                docker(env, "rm", foreign)
            if foreign_volume is not None:
                docker(env, "volume", "rm", foreign_volume)
    return credentials


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("archive", type=Path)
    parser.add_argument("--expect-commit", required=True)
    parser.add_argument("--openclaw-platform", choices=("linux/amd64", "linux/arm64"),
                        help="also run live OpenClaw setup on an empty, disposable Docker engine")
    parser.add_argument("--private-search-boundary", action="store_true",
                        help="test private workloads against the live search service on the disposable engine")
    args = parser.parse_args()
    if args.private_search_boundary and not args.openclaw_platform:
        parser.error("--private-search-boundary requires --openclaw-platform")
    action = "resume" if os.environ.get("ATL_TEST_RESUME") == "1" else "begin"
    admission = preflight(os.environ, action) if args.openclaw_platform else None
    with tempfile.TemporaryDirectory(prefix="ATL installed smoke ", dir=admission) as path:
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
        native_check = None
        if admission is not None:
            # Keep the explicit engine binding and exclude the real home.
            home = root / "home"
            home.mkdir(mode=0o700)
            env = {
                **{key: os.environ[key] for key in REQUIRED_ENV},
                "PATH": os.environ["PATH"], "HOME": str(home), "AILAB_HOME": str(data),
                "ATL_EXPECT_SHA": args.expect_commit, "ATL_EXPECT_PLATFORM": args.openclaw_platform,
            }
            if "TMPDIR" in os.environ:
                env["TMPDIR"] = os.environ["TMPDIR"]
            lock_dir = Path(__file__).resolve().parent.parent / "internal/installer"
            lock = json.loads((lock_dir / "openclaw.lock.json").read_text())
            lock["infrastructure"] = json.loads((lock_dir / "infrastructure.lock.json").read_text())
            if docker(env, "ps", "-aq") or docker(env, "volume", "ls", "-q"):
                raise Refused("live packaged setup requires an engine with no containers or volumes")
            networks = docker(env, "network", "ls", "--format", "{{.Name}}").splitlines()
            if set(networks) - {"bridge", "host", "none"}:
                raise Refused("live packaged setup requires only default networks")
            if docker(env, "image", "ls", "-q", lock["image"]["repository"]):
                raise Refused("OpenClaw image was already cached before packaged setup")
        else:
            # Offline launch/quit smoke must never fall through to the host daemon.
            for key in ("DOCKER_CONTEXT", "DOCKER_TLS", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH"):
                env.pop(key, None)
            env["DOCKER_HOST"] = "unix://" + str(root / "disabled-engine.sock")
        if args.private_search_boundary:
            native_check = root / "native-private-search.test"
            # Compile before starting the supervisor so the exact inventory
            # handed to the native fixture need not survive a cold Go build.
            subprocess.run(
                ["go", "test", "-tags", "nativesearch", "-c", "-o", str(native_check), "./internal/atl"],
                cwd=Path(__file__).resolve().parent.parent, check=True, timeout=180,
            )
        log = root / "supervisor-smoke.log"
        if lock is not None:
            check_interrupted_setup(binary, env, lock, root, log)
        credentials = installed_cycle(binary, env, log, by_signal=False, openclaw_lock=lock,
                                      native_check=native_check)
        db, = data.rglob("atl.db")
        inode = db.stat().st_ino
        credentials += installed_cycle(binary, env, log, by_signal=True, openclaw_lock=lock, resume=lock is not None)
        if credentials:
            assert_no_credentials(log.read_bytes(), credentials, "combined supervisor log")
            for file in package.rglob("*"):
                if file.is_file():
                    assert_no_credentials(file.read_bytes(), credentials, "package member")
            print("PASS: diagnostics and supervisor logs omitted runtime credentials; package members contain none", flush=True)
        assert db.stat().st_ino == inode, "relaunch replaced the database"
        print("PASS: packaged supervisor accepted authenticated Quit, exited, relaunched with its existing database and drained SIGTERM")
        if admission is not None:
            preflight(env, "checkpoint")


if __name__ == "__main__":
    try:
        main()
    except Refused as exc:
        raise SystemExit(f"BLOCKED: disposable-engine preflight: {exc}") from exc
