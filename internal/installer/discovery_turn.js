// Run the pinned one-shot CLI inside the ordinary installer. The
// supervisor may signal this run using its unique, empty cancellation file.
const fs = require("node:fs");
const { spawn } = require("node:child_process");
const [run, ...args] = process.argv.slice(1);
if (!/^[A-Za-z0-9]{20,40}$/.test(run)) process.exit(2);
const cancellation = "/tmp/atl-discovery-" + run;
if (args.length === 1 && args[0] === "--cancel") {
  fs.writeFileSync(cancellation, "", { mode: 0o600 });
  process.exit(0);
}
if (args.length === 1 && args[0] === "--clear") {
  fs.rmSync(cancellation, { force: true });
  process.exit(0);
}
if (fs.existsSync(cancellation)) {
  fs.rmSync(cancellation, { force: true });
  process.exit(130);
}
const scratch = fs.mkdtempSync("/tmp/atl-discovery-state-");
const env = { ...process.env, TMPDIR: scratch };
// The one-shot model runner does not need the ordinary gateway authority.
delete env.OPENCLAW_GATEWAY_TOKEN;
delete env.OPENCLAW_GATEWAY_PASSWORD;
if (args[0] === "--isolate-auth") {
  // Paid runs use the verified injected key and no ambient auth profiles.
  // The pinned CLI refuses --auth-env-only together with --config-override.
  args.shift();
  for (const name of ["HOME", "OPENCLAW_STATE_DIR", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"]) env[name] = scratch;
  delete env.OPENCLAW_CONFIG_PATH;
  delete env.OPENCLAW_WORKSPACE_DIR;
}
const child = spawn(process.execPath, args, { stdio: "inherit", detached: true, env });
let force;
function signal(name) {
  if (!child.pid) return;
  try { process.kill(-child.pid, name); }
  catch (error) { if (error.code !== "ESRCH") throw error; }
}
function terminate() {
  if (force) return;
  signal("SIGTERM");
  force = setTimeout(() => signal("SIGKILL"), 4500);
}
const poll = setInterval(() => {
  if (fs.existsSync(cancellation)) terminate();
}, 100);
const bound = setTimeout(terminate, 85000);
function cleanup(code) {
  clearInterval(poll);
  clearTimeout(bound);
  if (force) signal("SIGKILL");
  clearTimeout(force);
  fs.rmSync(scratch, { recursive: true, force: true });
  fs.rmSync(cancellation, { force: true });
  process.exitCode = code;
}
child.on("exit", code => cleanup(code ?? 130));
child.on("error", () => cleanup(1));
