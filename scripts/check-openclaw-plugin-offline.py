#!/usr/bin/env python3
"""Exercise the pinned local-archive installer on a disposable native runner."""

import json
import os
from pathlib import Path
import re
import runpy
import subprocess
import sys
import tempfile

from atl_test_engine import REQUIRED_ENV, preflight

ROOT = Path(__file__).resolve().parent
WORKER = r"""
const fs = require("node:fs");
const path = require("node:path");
const { createHash } = require("node:crypto");
const { spawnSync } = require("node:child_process");
function fail(step, reason, result) {
  const tail = s => String(s ?? "").slice(-4096);
  console.error("ATL_PROBE_FAILURE " + JSON.stringify({
    step, reason, status: result?.status ?? null, signal: result?.signal ?? null,
    error: result?.error ? String(result.error.code ?? result.error.name) : null,
    stderr: tail(result?.stderr), stdout: tail(result?.stdout),
  }));
  process.exit(1);
}
function claw(step, ...args) {
  const result = spawnSync(process.execPath, ["dist/index.js", ...args], {
    encoding: "utf8", maxBuffer: 4 * 1024 * 1024, timeout: 60000
  });
  if (result.status !== 0) {
    fail(step, /ENETUNREACH|EAI_AGAIN|ENOTCACHED/i.test(result.stderr ?? "") ?
      "registry access required" : "local CLI command failed", result);
  }
  return result;
}
const archive = "/atl-stage/searxng.tgz";
// The supervisor accepts capabilities only after checking the verified
// archive declares the reviewed search-only surface.
claw("plugins install", "plugins", "install", archive, "--force", "--no-enable", "--accept-capabilities");
const listed = claw("plugins list", "plugins", "list", "--json");
let inventory;
try { inventory = JSON.parse(listed.stdout); } catch { fail("plugins list", "unparseable JSON", listed); }
const matching = inventory.plugins.filter(p => p.id === "searxng" && p.version === "2026.12.4");
const state = fs.realpathSync(process.env.OPENCLAW_STATE_DIR) + path.sep;
const installed = matching.map(p => p.rootDir).filter(p => typeof p === "string")
  .map(p => fs.realpathSync(p)).filter(p => p.startsWith(state));
if (installed.length !== 1) fail("plugins list", "expected one state-owned SearXNG installation", listed);
const files = {};
const links = {};
let bytes = 0;
function inspect(root, rel = "") {
  for (const entry of fs.readdirSync(path.join(root, rel), {withFileTypes: true})) {
    const key = path.join(rel, entry.name);
    const file = path.join(root, key);
    if (entry.isDirectory()) { inspect(root, key); continue; }
    if (Object.keys(files).length + Object.keys(links).length >= 64) {
      fail("manifest", "installed plugin exceeds reviewed file limits");
    }
    // Links are recorded by resolved target, never followed; Python accepts only the reviewed set.
    if (entry.isSymbolicLink()) { links[key] = fs.realpathSync(file); continue; }
    if (!entry.isFile()) fail("manifest", "unexpected installed entry type at " + key);
    bytes += fs.statSync(file).size;
    if (bytes > 1024 * 1024) fail("manifest", "installed plugin exceeds reviewed file limits");
    files[key] = createHash("sha256").update(fs.readFileSync(file)).digest("hex");
  }
}
inspect(installed[0]);
console.log(JSON.stringify({id: "searxng", version: "2026.12.4", files, links}));
"""


# The pinned CLI links the plugin's optional `openclaw` peer to the image's own
# OpenClaw at /app. That is the only non-archive entry the installation may hold.
EXPECTED_LINKS = json.loads((ROOT.parent / "internal/installer/infrastructure.lock.json").read_text())[
    "search_plugin"]["installed_links"]
REPORT_LINES = 30
REPORT_CHARS = 2000
SECRET_PATTERNS = (
    (re.compile(r"(?i)\b(bearer|basic)\s+[^\s\"',;]+"), r"\1 [REDACTED]"),
    (re.compile(r"(?i)(authorization|token|secret|password|passwd|api[_-]?key|cookie)"
                r"(\"?\s*[:=]\s*\"?|\s+)[^\s\"',;]+"), r"\1\2[REDACTED]"),
    (re.compile(r"(?i)\b([a-z][a-z0-9+.-]*://)[^/\s:@]+:[^/\s@]+@"), r"\1[REDACTED]@"),
    (re.compile(r"\b(?:sk|ghp|gho|ghs|github_pat|xox[a-z])[-_][A-Za-z0-9_-]{8,}"), "[REDACTED]"),
    (re.compile(r"(?i)\b[0-9a-f]{32,}\b|[A-Za-z0-9+/_-]{40,}={0,2}"), "[REDACTED]"),
)
CONTROL = re.compile(r"\x1b\[[0-9;?]*[ -/]*[@-~]|[\x00-\x08\x0b-\x1f\x7f]")


def redact(text):
    """Bound and redact CLI output: last lines only, no escapes, no secret-like values."""
    text = CONTROL.sub("", text or "")
    for pattern, replacement in SECRET_PATTERNS:
        text = pattern.sub(replacement, text)
    lines = [line.rstrip() for line in text.splitlines() if line.strip()][-REPORT_LINES:]
    return "\n".join(lines)[-REPORT_CHARS:]


def failure_report(stderr):
    """Identify the failed worker step and keep a bounded, redacted copy of its output."""
    for line in reversed((stderr or "").splitlines()):
        if line.startswith("ATL_PROBE_FAILURE "):
            try:
                detail = json.loads(line[len("ATL_PROBE_FAILURE "):])
            except ValueError:
                break
            return {
                "step": str(detail.get("step"))[:40], "reason": str(detail.get("reason"))[:80],
                "cli_exit": detail.get("status"), "cli_signal": detail.get("signal"),
                "spawn_error": detail.get("error"),
                "stderr_tail": redact(detail.get("stderr")), "stdout_tail": redact(detail.get("stdout")),
            }
    known = ("expected one state-owned SearXNG installation", "installed plugin exceeds reviewed file limits")
    reason = next((m for m in known if m in (stderr or "")), "container or pinned CLI failed")
    step = "manifest" if reason in known else "container"
    return {"step": step, "reason": reason, "stderr_tail": redact(stderr)}


def main(platform, sha):
    root = preflight(os.environ, "resume")
    checks = runpy.run_path(str(ROOT / "check-search-artifacts.py"))
    archive = checks["get"](checks["PLUGIN_URL"])
    expected = checks["inspect_plugin"](archive)
    lock = json.loads((ROOT.parent / "internal/installer/openclaw.lock.json").read_text())
    image = f'{lock["image"]["repository"]}@{lock["image"]["digests"][platform]}'
    env = {**{key: os.environ[key] for key in REQUIRED_ENV}, "PATH": os.environ["PATH"]}
    with tempfile.TemporaryDirectory(prefix="atl-search-plugin-", dir=root) as scratch:
        stage = Path(scratch) / "stage"
        stage.mkdir(mode=0o755)
        artifact = stage / "searxng.tgz"
        artifact.write_bytes(archive)
        artifact.chmod(0o444)
        result = subprocess.run([
            "docker", "run", "--rm", "--pull=never", "--network=none", "--read-only",
            "--cap-drop=ALL", "--security-opt=no-new-privileges:true", "--memory=2g",
            # The pinned CLI refuses plugin source capture with under 512 MiB free in /tmp.
            "--pids-limit=128", "--tmpfs=/tmp:rw,nosuid,nodev,size=671088640",
            "--tmpfs=/home/node/.openclaw:rw,nosuid,nodev,uid=1000,gid=1000,mode=0700,size=67108864",
            "--env=HOME=/home/node", "--env=OPENCLAW_STATE_DIR=/home/node/.openclaw",
            "--env=XDG_CACHE_HOME=/home/node/.openclaw/.cache", "--env=npm_config_offline=true",
            "--mount", f"type=bind,source={stage},target=/atl-stage,readonly",
            "--entrypoint=node", image, "-e", WORKER,
        ], env=env, capture_output=True, text=True, timeout=165)
    if result.returncode:
        report = failure_report(result.stderr)
        print(json.dumps({"check": "openclaw_plugin_offline_install", "source_commit": sha,
                          "platform": platform, "outcome": "failed", **report}, sort_keys=True),
              file=sys.stderr)
        raise RuntimeError(
            f"offline plugin probe failed (exit {result.returncode}): {report['step']}: {report['reason']}")
    observed = json.loads(result.stdout)
    want, got = expected["archive_files_sha256"], observed["files"]
    if (observed["id"], observed["version"], got, observed["links"]) != (
        expected["id"], expected["version"], want, EXPECTED_LINKS
    ):
        differences = {
            "missing": sorted(set(want) - set(got))[:10], "extra": sorted(set(got) - set(want))[:10],
            "changed": sorted(k for k in set(want) & set(got) if want[k] != got[k])[:10],
            "links": dict(sorted(observed["links"].items())[:10]),
        }
        raise RuntimeError("offline installation differs from the verified archive file manifest: "
                           + json.dumps(differences, sort_keys=True))
    print(json.dumps({
        "check": "openclaw_plugin_offline_install",
        "source_commit": sha, "platform": platform, "image": image,
        "plugin": observed["id"], "version": observed["version"], "integrity": expected["integrity"],
        "accepted_surface": expected["declared_surface"],
        "files": observed["files"], "links": observed["links"],
    }, sort_keys=True))


if __name__ == "__main__":
    main(*sys.argv[1:])
