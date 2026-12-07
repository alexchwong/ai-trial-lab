// Fixed ATL verifier for the installed OpenClaw search plugin. It runs inside
// the pinned OpenClaw image (offline worker or the ordinary installer),
// reads only OpenClaw's state directory and, in "full" mode, the pinned CLI's
// plugin inventory. It prints one JSON line and never follows links.
// argv: mode (files|full), plugin id, version, installed root (relative to
// state) and, in full mode, the exact expected search policy as JSON entries.
const fs = require("node:fs");
const path = require("node:path");
const { createHash } = require("node:crypto");
const { spawnSync } = require("node:child_process");
const argv = process.argv.slice(1);
const [mode, id, version, relRoot, expectedJSON] = argv;
function done(result) {
  console.log(JSON.stringify({ atl_plugin_verify: 1, ...result }));
  process.exit(0);
}
function fail(step, reason) { done({ ok: false, step, reason: String(reason).slice(0, 300) }); }
let state;
try { state = fs.realpathSync(process.env.OPENCLAW_STATE_DIR); } catch { fail("state", "state directory missing"); }
const root = path.join(state, relRoot);
let realRoot;
try { realRoot = fs.realpathSync(root); } catch { fail("files", "plugin is not installed"); }
if (realRoot !== root) fail("files", "plugin root is not a plain directory in OpenClaw state");
const files = {};
const links = {};
let bytes = 0;
function walk(rel) {
  for (const entry of fs.readdirSync(path.join(root, rel), { withFileTypes: true })) {
    const key = rel ? rel + "/" + entry.name : entry.name;
    const file = path.join(root, key);
    if (Object.keys(files).length + Object.keys(links).length >= 64) fail("files", "too many installed entries");
    if (entry.isDirectory()) { walk(key); continue; }
    if (entry.isSymbolicLink()) {
      try { links[key] = fs.realpathSync(file); } catch { links[key] = "unresolved"; }
      continue;
    }
    if (!entry.isFile()) fail("files", "unexpected entry type at " + key);
    bytes += fs.statSync(file).size;
    if (bytes > 1024 * 1024) fail("files", "installed plugin exceeds 1 MiB");
    files[key] = createHash("sha256").update(fs.readFileSync(file)).digest("hex");
  }
}
try { walk(""); } catch (e) { fail("files", e && e.code ? e.code : "unreadable plugin files"); }
const result = { ok: true, root: relRoot, files, links };
if (mode === "full") {
  const listed = spawnSync(process.execPath, ["dist/index.js", "plugins", "list", "--json"], {
    encoding: "utf8", maxBuffer: 8 * 1024 * 1024, timeout: 60000,
  });
  if (listed.status !== 0) {
    if (/is undergoing offline maintenance by sqlite-maintenance process/.test(listed.stderr || "")) fail("inventory", "state maintenance in progress");
    fail("inventory", "plugins list exited " + listed.status);
  }
  let inventory;
  try { inventory = JSON.parse(listed.stdout); } catch { fail("inventory", "plugins list returned no JSON"); }
  if (!Array.isArray(inventory.plugins)) fail("inventory", "unexpected plugin inventory schema");
  const match = inventory.plugins.filter(p => p && p.id === id);
  if (match.length !== 1) fail("inventory", "expected exactly one " + id + " plugin record, found " + match.length);
  if (match[0].version !== version) fail("inventory", "installed " + id + " version differs from the lock");
  let listedRoot = "";
  try { listedRoot = fs.realpathSync(String(match[0].rootDir)); } catch { /* reported below */ }
  if (listedRoot !== root) fail("inventory", "inventory loads " + id + " from an unexpected directory");
  result.enabled = inventory.plugins.filter(p => p && p.enabled === true).map(p => String(p.id)).sort();
  result.discovered = inventory.plugins.length;
}
if (expectedJSON) {
  let expected;
  try { expected = JSON.parse(expectedJSON); } catch { fail("config", "expected policy unreadable"); }
  let cfg = null;
  try { cfg = JSON.parse(fs.readFileSync(path.join(state, "openclaw.json"), "utf8")); } catch { cfg = null; }
  const get = p => {
    if (cfg) return p.split(".").reduce((o, k) => (o && typeof o === "object" && k in o ? o[k] : undefined), cfg);
    const r = spawnSync(process.execPath, ["dist/index.js", "config", "get", p, "--json"], { encoding: "utf8", timeout: 30000 });
    if (r.status !== 0) return undefined;
    try { return JSON.parse(r.stdout); } catch { return undefined; }
  };
  const canon = v => JSON.stringify(v === undefined ? null : v);
  for (const e of expected) {
    if (canon(get(e.path)) !== canon(e.value)) fail("config", "effective " + e.path + " differs from the approved search policy");
  }
  result.config_checked = expected.length;
}
done(result);
