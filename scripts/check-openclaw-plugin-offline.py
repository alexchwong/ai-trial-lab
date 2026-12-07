#!/usr/bin/env python3
"""Exercise the pinned local-archive installer on a disposable native runner."""

import json
import os
from pathlib import Path
import runpy
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parent
WORKER = r"""
const fs = require("node:fs");
const path = require("node:path");
const { createHash } = require("node:crypto");
const { spawnSync } = require("node:child_process");
function claw(...args) {
  const result = spawnSync(process.execPath, ["dist/index.js", ...args], {
    encoding: "utf8", maxBuffer: 4 * 1024 * 1024, timeout: 60000
  });
  if (result.status !== 0) {
    const reason = /ENETUNREACH|EAI_AGAIN|ENOTCACHED/i.test(result.stderr ?? "") ?
      "registry access required" : "local CLI command failed";
    throw Error(args.slice(0, 2).join(" ") + ": " + reason);
  }
  return result.stdout;
}
const archive = "/atl-stage/searxng.tgz";
claw("plugins", "install", archive, "--force", "--no-enable");
const inventory = JSON.parse(claw("plugins", "list", "--json"));
const matching = inventory.plugins.filter(p => p.id === "searxng" && p.version === "2026.12.4");
const state = fs.realpathSync(process.env.OPENCLAW_STATE_DIR) + path.sep;
const installed = matching.map(p => p.rootDir).filter(p => typeof p === "string")
  .map(p => fs.realpathSync(p)).filter(p => p.startsWith(state));
if (installed.length !== 1) throw Error("expected one state-owned SearXNG installation");
const files = {};
let bytes = 0;
function inspect(root, rel = "") {
  for (const entry of fs.readdirSync(path.join(root, rel), {withFileTypes: true})) {
    const key = path.join(rel, entry.name);
    const file = path.join(root, key);
    if (entry.isDirectory()) { inspect(root, key); continue; }
    if (!entry.isFile()) throw Error("unexpected installed archive entry");
    bytes += fs.statSync(file).size;
    if (Object.keys(files).length >= 64 || bytes > 1024 * 1024) {
      throw Error("installed plugin exceeds reviewed file limits");
    }
    files[key] = createHash("sha256").update(fs.readFileSync(file)).digest("hex");
  }
}
inspect(installed[0]);
console.log(JSON.stringify({id: "searxng", version: "2026.12.4", files}));
"""


def main(platform, sha):
    checks = runpy.run_path(str(ROOT / "check-search-artifacts.py"))
    archive = checks["get"](checks["PLUGIN_URL"])
    expected = checks["inspect_plugin"](archive)
    lock = json.loads((ROOT.parent / "internal/installer/openclaw.lock.json").read_text())
    image = f'{lock["image"]["repository"]}@{lock["image"]["digests"][platform]}'
    env = {"PATH": os.environ["PATH"]}
    with tempfile.TemporaryDirectory(prefix="atl-search-plugin-") as scratch:
        stage = Path(scratch) / "stage"
        stage.mkdir(mode=0o755)
        artifact = stage / "searxng.tgz"
        artifact.write_bytes(archive)
        artifact.chmod(0o444)
        result = subprocess.run([
            "docker", "run", "--rm", "--pull=never", "--network=none", "--read-only",
            "--cap-drop=ALL", "--security-opt=no-new-privileges:true", "--memory=2g",
            "--pids-limit=128", "--tmpfs=/tmp:rw,nosuid,nodev,size=33554432",
            "--tmpfs=/home/node/.openclaw:rw,nosuid,nodev,uid=1000,gid=1000,mode=0700,size=67108864",
            "--env=HOME=/home/node", "--env=OPENCLAW_STATE_DIR=/home/node/.openclaw",
            "--env=XDG_CACHE_HOME=/home/node/.openclaw/.cache", "--env=npm_config_offline=true",
            "--mount", f"type=bind,source={stage},target=/atl-stage,readonly",
            "--entrypoint=node", image, "-e", WORKER,
        ], env=env, capture_output=True, text=True, timeout=165)
    if result.returncode:
        category = next((message for message in (
            "registry access required", "local CLI command failed",
            "expected one state-owned SearXNG installation", "installed plugin exceeds reviewed file limits",
        ) if message in result.stderr), "container or pinned CLI failed")
        raise RuntimeError(f"offline plugin probe failed (exit {result.returncode}): {category}")
    observed = json.loads(result.stdout)
    if (observed["id"], observed["version"], observed["files"]) != (
        expected["id"], expected["version"], expected["archive_files_sha256"]
    ):
        raise RuntimeError("offline installation differs from the verified archive file manifest")
    print(json.dumps({
        "check": "openclaw_plugin_offline_install",
        "source_commit": sha, "platform": platform, "image": image,
        "plugin": observed["id"], "version": observed["version"], "integrity": expected["integrity"],
        "files": observed["files"],
    }, sort_keys=True))


if __name__ == "__main__":
    main(*sys.argv[1:])
