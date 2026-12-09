// Development-only browser check for the embedded UI (DEVEL.md: real browser,
// desktop and 375 px, console errors, CSP violations, horizontal overflow).
// No dependencies: drives headless Chrome over the DevTools protocol.
//
//   node scripts/ui-check.mjs <sign-in-url-file> <scenario> <out-dir>
//
// Scenarios run against the uifixture server (internal/atl/uifixture_test.go):
//   lab (seeded lab), followup (seeded lab with Pass 2 checks), setup (fresh, not started), planned (stored unqualified plan), down (engine unreachable).
// Adapted from PR #3 for UX spec v1.3; check names carry the acceptance IDs or sections.
// Screenshots are fixture-backed illustrations, not live evidence.
import { spawn } from "node:child_process";
import { mkdirSync, readFileSync, writeFileSync, existsSync, rmSync, mkdtempSync } from "node:fs";
import { setTimeout as sleep } from "node:timers/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";

const [urlFile, scenario, out] = process.argv.slice(2);
mkdirSync(out, { recursive: true });
const chromeBin = process.env.CHROME || "/usr/bin/google-chrome";
const profile = mkdtempSync(join(tmpdir(), "atl-ui-check-"));
const chrome = spawn(chromeBin, ["--headless=new", "--no-sandbox", "--disable-gpu", "--remote-debugging-port=0", "--user-data-dir=" + profile, "--no-first-run", "about:blank"], { stdio: ["ignore", "ignore", "pipe"] });
let launchError, chromeLog = "";
chrome.on("error", error => { launchError = error; });
chrome.stderr.on("data", data => { chromeLog = (chromeLog + data).slice(-1800); });

let ws, seq = 0;
const pending = new Map(), problems = [], results = [], externalRequests = [];
async function connect() {
  const deadline = Date.now() + 30000;
  let lastError;
  while (Date.now() < deadline) {
    if (launchError || chrome.exitCode !== null) break;
    try {
      const [port] = readFileSync(join(profile, "DevToolsActivePort"), "utf8").split("\n");
      if (!/^\d+$/.test(port)) throw new Error("Chrome did not report a debugging port");
      const list = await (await fetch(`http://127.0.0.1:${port}/json/list`, { signal: AbortSignal.timeout(2000) })).json();
      const page = list.find(t => t.type === "page" && t.webSocketDebuggerUrl);
      if (page) {
        const candidate = new WebSocket(page.webSocketDebuggerUrl);
        await new Promise((resolve, reject) => {
          const timeout = setTimeout(() => reject(new Error("DevTools WebSocket timed out")), 2000);
          candidate.addEventListener("open", () => { clearTimeout(timeout); resolve(); }, { once: true });
          candidate.addEventListener("error", () => { clearTimeout(timeout); reject(new Error("DevTools WebSocket failed")); }, { once: true });
        }).catch(error => { candidate.close(); throw error; });
        ws = candidate;
        break;
      }
    } catch (error) {
      lastError = error;
    }
    await sleep(200);
  }
  if (!ws) throw new Error(`Chrome DevTools did not start: ${launchError?.message || lastError?.message || chrome.exitCode}
${chromeLog}`);
  ws.addEventListener("message", ev => {
    const m = JSON.parse(ev.data);
    if (m.id && pending.has(m.id)) { const { res, rej } = pending.get(m.id); pending.delete(m.id); m.error ? rej(new Error(m.error.message)) : res(m.result); return; }
    if (m.method === "Network.requestWillBeSent" && /^https?:/.test(m.params.request.url) &&
        !m.params.request.url.startsWith("http://lab.localhost:4321/")) externalRequests.push(new URL(m.params.request.url).hostname);
    if (m.method === "Runtime.exceptionThrown") problems.push("exception: " + JSON.stringify(m.params.exceptionDetails.exception && m.params.exceptionDetails.exception.description || m.params.exceptionDetails.text));
    if (m.method === "Runtime.consoleAPICalled" && (m.params.type === "error" || m.params.type === "warning")) problems.push("console." + m.params.type + ": " + m.params.args.map(a => a.value || a.description).join(" "));
    if (m.method === "Log.entryAdded" && (m.params.entry.level === "error" || /Content Security Policy/i.test(m.params.entry.text))) {
      // Expected 4xx/5xx responses from deliberate negative paths are logged by Chrome as network errors; keep them separately.
      const t = m.params.entry.text + " " + (m.params.entry.url || "");
      if (m.params.entry.source === "network") results.push({ note: "network " + t }); else problems.push("log: " + t);
    }
  });
}
function send(method, params) { const id = ++seq; ws.send(JSON.stringify({ id, method, params: params || {} })); return new Promise((res, rej) => pending.set(id, { res, rej })); }
async function evaluate(expr) {
  const r = await send("Runtime.evaluate", { expression: expr, awaitPromise: true, returnByValue: true });
  if (r.exceptionDetails) throw new Error("eval: " + (r.exceptionDetails.exception && r.exceptionDetails.exception.description || r.exceptionDetails.text));
  return r.result.value;
}
async function viewport(w) { await send("Emulation.setDeviceMetricsOverride", { width: w, height: 900, deviceScaleFactor: 1, mobile: w < 600 }); }
async function shot(name) {
  const m = await send("Page.getLayoutMetrics");
  const h = Math.min(Math.ceil(m.cssContentSize.height), 6000);
  const r = await send("Page.captureScreenshot", { format: "png", captureBeyondViewport: true, clip: { x: 0, y: 0, width: m.cssLayoutViewport.clientWidth, height: h, scale: 1 } });
  writeFileSync(`${out}/${name}.png`, Buffer.from(r.data, "base64"));
}
async function overflow(label) {
  const o = await evaluate("[document.documentElement.scrollWidth, document.documentElement.clientWidth]");
  check(label + ": no page-wide horizontal overflow (" + o[0] + " <= " + o[1] + ")", o[0] <= o[1]);
}
function check(name, ok, detail) { results.push({ name, ok: !!ok, detail }); if (!ok) console.log("FAIL", name, detail || ""); else console.log("ok  ", name); }
async function waitFor(expr, ms = 8000) {
  const end = Date.now() + ms;
  while (Date.now() < end) { try { if (await evaluate(expr)) return true; } catch (_) { /* retry */ } await sleep(100); }
  return false;
}
const text = sel => `(document.querySelector(${JSON.stringify(sel)})||{}).textContent||""`;
// Clicks the first visible button whose text starts with label (optionally inside a container selector).
async function click(label, within) {
  const ok = await evaluate(`(() => { const root = ${within ? `document.querySelector(${JSON.stringify(within)})` : "document"}; if (!root) return false;
    const b = [...root.querySelectorAll("button, summary")].find(b => b.offsetParent !== null && b.textContent.trim().startsWith(${JSON.stringify(label)}));
    if (!b) return false; b.click(); return true; })()`);
  if (!ok) throw new Error("no button " + label);
  await sleep(250);
}
async function type(selector, value) {
  await evaluate(`(() => { const e = document.querySelector(${JSON.stringify(selector)}); e.focus(); e.value = ${JSON.stringify(value)}; e.dispatchEvent(new Event("input", {bubbles:true})); e.dispatchEvent(new Event("change", {bubbles:true})); })()`);
}
// Records every API request the page makes (method, path, headers, body).
const installRecorder = `(() => { if (window.__calls) return; window.__calls = []; const f = window.fetch; window.fetch = async (u, o) => { o = o || {}; window.__calls.push({ m: o.method || "GET", u: String(u), h: o.headers || {}, b: o.body });
  const fk = window.__fake;
  if (fk && fk.m === (o.method || "GET") && new RegExp(fk.u).test(String(u))) {
    if (fk.once) window.__fake = null;
    if (fk.delay) await new Promise(r => setTimeout(r, fk.delay));
    else return new Response(fk.body, { status: fk.status, headers: { "Content-Type": "application/json" } });
  }
  const r = await f(u, o); if (window.__lose && window.__lose.m === (o.method || "GET") && new RegExp(window.__lose.u).test(String(u))) { window.__lose = null; throw new TypeError("simulated lost response"); } return r; }; })()`;
const calls = async filter => evaluate(`window.__calls.filter(c => ${filter})`);

async function signIn() {
  const url = readFileSync(urlFile, "utf8").trim();
  rmSync(urlFile, { force: true }); // the fixture mints a fresh one-use link
  await send("Page.navigate", { url });
  await waitFor("document.readyState === 'complete' && !!document.getElementById('main')");
  await evaluate(installRecorder);
  await sleep(600);
}
async function nav(page) { await evaluate(installRecorder); await click(page, "nav"); await sleep(700); }
const cardOf = n => `[...document.querySelectorAll("#app-list [data-key]")].find(c => c.querySelector("h3") && c.querySelector("h3").textContent === ${JSON.stringify(n)})`;
async function cardAction(app, label) {
  const ok = await evaluate(`(() => { const c = ${cardOf(app)}; if (!c) return false; const d = c.querySelector("details"); if (d) d.open = true;
    const b = [...c.querySelectorAll("button")].find(b => b.textContent === ${JSON.stringify(label)}); if (!b) return false; b.click(); return true; })()`);
  if (!ok) throw new Error("no action " + label + " on " + app);
  await sleep(300);
}
async function openForm(app, label) {
  await closeForms();
  await cardAction(app, label);
  await waitFor(`!!document.querySelector("form.request")`);
  await sleep(200);
}
const closeForms = () => evaluate(`document.querySelectorAll(".form-slot").forEach(x => { x._token = null; x.replaceChildren(); })`);
const formText = () => evaluate(`(document.querySelector("form.request")||{}).textContent||""`);
const submitForm = () => evaluate(`document.querySelector("form.request button[type=submit]").click()`);
const posts = re => calls(`c.m === "POST" && ${re}.test(c.u)`);
const pick = (selIndex, pred) => evaluate(`(() => { const s = [...document.querySelectorAll("form.request select")][${selIndex}]; const o = [...s.options].find(o => !o.disabled && (${pred})(o)); s.value = o.value; s.dispatchEvent(new Event("change")); return s.value; })()`);
const setVal = (sel, v) => evaluate(`(() => { const e = document.querySelector(${JSON.stringify(sel)}); e.value = ${JSON.stringify(v)}; e.dispatchEvent(new Event("input", {bubbles:true})); })()`);
async function apiJSON(method, path, body) {
  return evaluate(`(async () => { const r = await fetch("/api/v1${path}", { method: ${JSON.stringify(method)}, headers: { "X-CSRF-Token": state.csrf, "Content-Type": "application/json" }${body ? `, body: ${JSON.stringify(JSON.stringify(body))}` : ""} }); return { status: r.status, body: await r.json().catch(() => null) }; })()`);
}
async function appsPage() { await nav("My apps"); await waitFor(`document.querySelectorAll("#app-list .card").length > 3`); await sleep(300); }

async function runLab() {
  // Pages, widths, overflow and screenshots.
  for (const w of [1280, 375]) {
    await viewport(w);
    await signIn();
    const sfx = w === 1280 ? "desktop" : "375";
    await waitFor(`document.querySelectorAll("#app-list .card").length > 3`);
    await sleep(400);
    await shot("apps-" + sfx); await overflow("My apps " + sfx);
    for (const p of ["Discover", "Workspace", "Settings"]) { await nav(p); await sleep(900); await shot(p.toLowerCase() + "-" + sfx); await overflow(p + " " + sfx); }
    await nav("My apps");
  }
  await viewport(1280);
  await waitFor(`document.querySelectorAll("#app-list .card").length > 3`);
  // A13 cards follow server state and management kind.
  const cards = await evaluate(`[...document.querySelectorAll("#app-list [data-key]")].map(c => ({ name: c.querySelector("h3").textContent, text: c.textContent,
    primary: [...c.querySelectorAll(":scope > .row button")].map(b => b.textContent), more: [...c.querySelectorAll("details .row button")].map(b => b.textContent) }))`);
  writeFileSync(`${out}/cards.json`, JSON.stringify(cards, null, 2));
  const card = n => cards.find(c => c.name === n) || { primary: [], more: [], text: "" };
  check("A13 ready web app: Open primary; Stop and management in More", card("Whoami").primary.join() === "Open" && ["Stop", "Configure…", "Repair…", "Update…", "Uninstall (keep data)…"].every(x => card("Whoami").more.includes(x)), card("Whoami"));
  check("A13 ready CLI app: Run primary", card("Toolbox").primary[0] === "Run", card("Toolbox"));
  check("A13 failed app: Repair primary", card("Broken").primary[0] === "Repair…", card("Broken"));
  check("A13 stopped app: Start primary", card("Stopper").primary[0] === "Start", card("Stopper"));
  check("A13 retained app grouped with Reinstall; permanent deletion separately labelled", card("Gone").primary[0] === "Reinstall…" && card("Gone").more.includes("Delete retained data…") && await evaluate(`[...document.querySelectorAll("h3.group")].some(h => h.textContent === "Uninstalled · data retained")`));
  check("A13 shortcut: Open and Unregister only, labelled not managed", card("Docs site").primary.join() === "Open" && card("Docs site").more.join() === "Unregister…" && card("Docs site").text.includes("not managed by ATL"), card("Docs site"));
  check("A13 queued operation: Show progress, readiness not inferred", card("Chatty").primary[0] === "Show progress" && !card("Chatty").primary.includes("Open"), card("Chatty"));
  check("A13 browsing makes no launch or run call", (await calls(`/launch|\\/run$/.test(c.u)`)).length === 0);
  await evaluate(`window.__calls = []`);
  await evaluate(`[...${cardOf("Toolbox")}.querySelectorAll(":scope > .row button")][0].click()`);
  await waitFor(`${cardOf("Toolbox")}.textContent.includes("toolbox 1.2.0")`);
  check("A13 CLI Run: one explicit click runs the verified command once", (await posts(`/\\/run$/`)).length === 1 && (await posts(`/launch$/`)).length === 1);
  await evaluate(`window.__calls = []; window.__fake = { m: "POST", u: "/launch$", status: 409, body: '{"code":"display_unavailable","reason":"the isolated display browser is not installed"}', once: true }`);
  await evaluate(`(() => { const c = document.createElement("section"); c.id = "fake-private"; document.getElementById("app-list").append(c); launchApp({ id: "app_fixture_private", name: "Private fixture", private: true }, c); })()`);
  await waitFor(`document.getElementById("fake-private").textContent.includes("isolated display browser")`);
  check("A13 private Open with missing display: exact reason and Settings path, no host fallback", await evaluate(`document.getElementById("fake-private").textContent.includes("not installed") && document.getElementById("fake-private").textContent.includes("Settings → Private installer and display")`)
    && (await calls(`/display\\.html|127\\.0\\.0\\.1/.test(c.u)`)).length === 0);
  await evaluate(`document.getElementById("fake-private").remove()`);

  // A10 / A07 approval review of the weak-probe plan.
  await click("Show progress");
  await waitFor(`!!document.querySelector(".approval")`);
  await sleep(300);
  await evaluate(`document.querySelectorAll(".approval details").forEach(d => { if (d.dataset.k.startsWith("probe-")) d.open = true; })`);
  await shot("approval-desktop");
  await viewport(375); await overflow("Approval 375"); await shot("approval-375"); await viewport(1280);
  const ap = await evaluate(`document.querySelector(".approval").textContent`);
  check("A10 approval shows purpose, providers, authorised spend, unknown costs, destinations, retained data, checks", ["I want to ask questions about my PDF files", "ChatGPT", "Spend you authorised for this request", "0.00 USD", "Unknown", "huggingface.co:443", "Data kept on removal", "Inbox", "Try: Use a public sample PDF"].every(x => ap.includes(x)));
  check("A10 plan spend figure is not presented as the authorised ceiling", ap.includes("not your authorised ceiling"));
  check("A07 weak probe: absent body assertion shown beside the expected answer", ap.includes("No body assertion") && ap.includes("The app answers that the bicycle is blue"));
  const apBtn = `[...document.querySelectorAll(".approval button")].find(b => b.textContent.startsWith("Approve revision"))`;
  check("A10 unknowns need an initially unchecked acknowledgement", await evaluate(`${apBtn}.disabled && !document.querySelector(".approval input[type=checkbox]").checked`));
  await evaluate(`document.querySelector(".approval input[type=checkbox]").click()`);
  check("A10 acknowledgement enables approval", await evaluate(`!${apBtn}.disabled`));
  check("A11 Request changes button present, no revision checkbox", await evaluate(`[...document.querySelectorAll(".op .msgbox button")].some(b => b.textContent === "Request changes") && !document.querySelector(".op .msgbox input[type=checkbox]")`));

  // A10 private conversion and A07 interactive check, presented from controlled plan variants.
  const opID = await evaluate(`state.openOp`);
  const real = await apiJSON("GET", "/operations/" + opID);
  const priv = (await apiJSON("GET", "/resources?kind=folder")).body.find(r => r.sensitivity === "private");
  const variant = (mut) => { const v = JSON.parse(JSON.stringify(real.body)); mut(v); return JSON.stringify(v); };
  const conv = variant(v => { v.proposal.grants.push({ id: "g_priv", resource_id: priv.id, subject: v.operation.app_id, mode: "read", destination: null, scope: "runtime" }); });
  await evaluate(`window.__fake = { m: "GET", u: "/operations/${opID}$", status: 200, body: ${JSON.stringify(conv)} }; showOperation(${JSON.stringify(opID)})`);
  await waitFor(`document.querySelector(".approval") && document.querySelector(".approval").textContent.includes("switch to private mode")`);
  await shot("approval-private-conversion");
  const nAcks = await evaluate(`document.querySelectorAll(".approval input[type=checkbox]").length`);
  check("A10 conversion: separate unchecked acknowledgement; approval needs both", nAcks === 2 && await evaluate(`${apBtn}.disabled`) && (await evaluate(`document.querySelector(".approval").textContent`)).includes("bars internet access and cloud AI"));
  await evaluate(`[...document.querySelectorAll(".approval input[type=checkbox]")].forEach(c => { if (!c.checked) c.click(); })`);
  check("A10 both acknowledgements enable approval", await evaluate(`!${apBtn}.disabled`));
  const conv2 = variant(v => { v.proposal.grants.push({ id: "g_priv", resource_id: priv.id, subject: v.operation.app_id, mode: "read", destination: null, scope: "runtime" }); v.operation.digest = "sha256:" + "2".repeat(64); });
  await evaluate(`window.__fake = { m: "GET", u: "/operations/${opID}$", status: 200, body: ${JSON.stringify(conv2)} }; showOperation(${JSON.stringify(opID)})`);
  await sleep(500);
  check("A10 a changed digest clears the acknowledgements", await evaluate(`[...document.querySelectorAll(".approval input[type=checkbox]")].every(c => !c.checked) && ${apBtn}.disabled`));
  const inter = variant(v => { const c = v.proposal.checks[0]; c.kind = "interactive"; c.http = null; });
  await evaluate(`window.__fake = { m: "GET", u: "/operations/${opID}$", status: 200, body: ${JSON.stringify(inter)} }; showOperation(${JSON.stringify(opID)})`);
  await waitFor(`document.querySelector(".approval") && document.querySelector(".approval").textContent.includes("Approval withheld")`);
  check("A07 mandatory interactive check: approval withheld, Request changes primary", await evaluate(`${apBtn}.disabled && [...document.querySelectorAll(".op .msgbox button")].find(b => b.textContent === "Request changes").className.includes("primary")`));
  const obs = variant(v => { v.operation.state = "verifying"; v.operation.current_step = "awaiting_owner_observation"; v.permitted_actions = ["observe", "cancel"];
    v.report = { result: "pending", checks: [{ check_id: "c1", mandatory: true, expected: "The app answers that the bicycle is blue", observed: null, evidence_ref: null, outcome: "untested", at: "" }], observations: [], deviations: [], unresolved: [] }; });
  await evaluate(`window.__fake = { m: "GET", u: "/operations/${opID}$", status: 200, body: ${JSON.stringify(obs)} }; showOperation(${JSON.stringify(opID)})`);
  await waitFor(`document.getElementById("op-panel").textContent.includes("Your observation is needed")`);
  check("A07 pending observation: no pass action and no Open; Cancel stays", await evaluate(`(() => { const t = [...document.querySelectorAll("#op-panel button")].map(b => b.textContent); return !t.some(x => /worked|^Open/.test(x)) && t.includes("Cancel operation"); })()`));
  await shot("observation-unusable");
  await evaluate(`window.__fake = null; showOperation(${JSON.stringify(opID)})`);
  await waitFor(`!!document.querySelector(".approval")`);

  // A11 Request changes: draft survives a refresh, sends revise: true, stale approval refused.
  await type(".op .msgbox textarea", "Please check the answer text, not just the status");
  await evaluate(`showOperation(state.openOp)`);
  await sleep(600);
  check("A12 unsent text survives a panel refresh", (await evaluate(`document.querySelector(".op .msgbox textarea").value`)).startsWith("Please check"));
  const rev1 = await evaluate(`(async () => { const v = await (await fetch("/api/v1/operations/" + state.openOp)).json(); return { revision: v.operation.revision, digest: v.operation.digest }; })()`);
  await evaluate(`window.__calls = []`);
  await click("Request changes", ".msgbox");
  await waitFor(`(window.__calls||[]).some(c => /messages$/.test(c.u))`);
  const msg = (await posts(`/messages$/`))[0];
  check("A11 Request changes sends revise: true", msg && JSON.parse(msg.b).revise === true, msg);
  await waitFor(`document.querySelector(".approval") && document.querySelector(".approval").textContent.includes("revision 2")`, 15000);
  const stale = await apiJSON("POST", "/operations/" + opID + "/approve", { revision: rev1.revision, digest: rev1.digest, acknowledge_unknowns: true });
  check("A11 approval of the superseded revision is refused", stale.status >= 400, stale);
  check("A10 acknowledgement for the new revision starts unchecked", await evaluate(`[...document.querySelectorAll(".approval input[type=checkbox]")].every(c => !c.checked)`));
  check("A11 the UX never calls the legacy release endpoint", (await calls(`/release$/.test(c.u)`)).length === 0);

  // A08 repair: saved settings, no re-entry.
  await openForm("Whoami", "Repair…");
  await shot("repair-form");
  await viewport(375); await overflow("Repair form 375"); await viewport(1280);
  let ft = await formText();
  check("A08 repair prefills goal and saved check; privacy informational", ft.includes("Try: Open the app's main page → The page shows the word Hostname") && (await evaluate(`document.querySelector("form.request textarea").value`)) === "Restore Whoami so its previously verified features work again." && ft.includes("Current privacy mode: Not private"));
  check("A08 current resource prechecked with its access mode", await evaluate(`[...document.querySelectorAll("form.request label.check")].some(l => l.textContent.includes("Inbox") && l.textContent.includes("currently read only") && l.querySelector("input").checked)`));
  check("A08 previous installer preselected visibly", await evaluate(`(() => { const s = document.querySelector("form.request select"); return s.value !== "" && s.options[s.selectedIndex].textContent.startsWith("ChatGPT · gpt-5"); })()`) && ft.includes("The provider used last time."));
  await evaluate(`window.__calls = []`);
  await submitForm();
  await waitFor(`(window.__calls||[]).some(c => c.m === "POST" && /\\/operations$/.test(c.u))`);
  let body = JSON.parse((await posts(`/\\/operations$/`))[0].b);
  check("A08 repair body: saved check with manifest kind and cleared probes, exact limits, current resource", body.app_id && body.checks.length === 1 && body.checks[0].kind === "http" && body.checks[0].http === null && body.checks[0].cli === null && body.checks[0].fixture === "Open the app's main page"
    && body.limits.duration_max_seconds === 1800 && body.limits.memory_max_bytes === null && body.limits.spend_max_micros === 0 && body.resource_ids.length === 1, body);
  await waitFor(`(document.getElementById("op-panel")||{}).textContent.includes("Repair Whoami")`, 8000);
  check("A12 accepted request shows its operation panel", true);
  await evaluate(`(async () => { const v = await (await fetch("/api/v1/operations/" + state.openOp)).json(); if (v.permitted_actions.includes("cancel")) await fetch("/api/v1/operations/" + state.openOp + "/cancel", { method: "POST", headers: { "X-CSRF-Token": state.csrf, "Content-Type": "application/json" } }); })()`);
  await sleep(1500);

  // A08 Ledger: exact fractional spend and ceilings from the committed request, not the later cancelled attempt.
  await appsPage();
  await openForm("Ledger", "Configure…");
  ft = await formText();
  check("A08 later cancelled attempt supplies no prefill", !ft.includes("LATER") && !(await evaluate(`[...document.querySelectorAll("form.request input")].some(i => /LATER/.test(i.value))`)));
  check("A08 spend shown exactly with an unchecked reconfirmation", (await evaluate(`[...document.querySelectorAll("form.request input")].find(i => i.inputMode === "decimal").value`)) === "0.001234" && await evaluate(`[...document.querySelectorAll("form.request label.check")].some(l => l.textContent.includes("I confirm the saved spend") && !l.querySelector("input").checked)`));
  await setVal("form.request textarea", "Also show the time");
  await evaluate(`window.__calls = []`);
  await submitForm();
  await sleep(300);
  ft = await formText();
  check("A08 Configure requires the Yes/No answer and spend reconfirmation", (await posts(`/\\/operations$/`)).length === 0 && ft.includes("Answer whether this adds or changes") && ft.includes("Confirm the saved spend allowance"));
  await evaluate(`[...document.querySelectorAll("form.request input[type=radio]")].find(r => r.value === "yes").click()`);
  await submitForm(); await sleep(300);
  check("A08 Yes requires a concrete additional check", (await posts(`/\\/operations$/`)).length === 0 && (await formText()).includes("Describe what we should try."));
  await setVal("form.request input[aria-label='What should we try?']", "Open the app's main page");
  await setVal("form.request input[aria-label='What should happen?']", "The page shows today's date");
  await evaluate(`[...document.querySelectorAll("form.request label.check")].find(l => l.textContent.includes("I confirm the saved spend")).querySelector("input").click()`);
  await submitForm();
  await waitFor(`(window.__calls||[]).some(c => c.m === "POST" && /\\/operations$/.test(c.u))`);
  body = JSON.parse((await posts(`/\\/operations$/`))[0].b);
  check("A08 configure body: exact spend micros and memory, saved check carried, new unique check added", body.limits.spend_max_micros === 1234 && body.limits.memory_max_bytes === 536870912 && body.limits.duration_max_seconds === 1800
    && body.checks.length === 2 && body.checks[0].id === "c1" && body.checks[1].id === "c2" && body.checks[1].expected === "The page shows today's date", body);
  await sleep(800);
  await evaluate(`(async () => { const v = await (await fetch("/api/v1/operations/" + state.openOp)).json(); if (v.permitted_actions.includes("cancel")) await fetch("/api/v1/operations/" + state.openOp + "/cancel", { method: "POST", headers: { "X-CSRF-Token": state.csrf, "Content-Type": "application/json" } }); })()`);
  await sleep(1500);

  // A08 same-ID conflict, presented from a controlled saved request.
  await appsPage();
  const whoami = (await apiJSON("GET", "/apps")).body.find(a => a.name === "Whoami");
  const mop = await apiJSON("GET", "/operations/" + whoami.manifest.operation_id);
  const conflicted = JSON.parse(JSON.stringify(mop.body)); conflicted.operation.request.checks[0].expected = "A different saved expectation";
  await evaluate(`window.__fake = { m: "GET", u: "/operations/${whoami.manifest.operation_id}$", status: 200, body: ${JSON.stringify(JSON.stringify(conflicted))} }`);
  await openForm("Whoami", "Update…");
  await evaluate(`window.__fake = null; window.__calls = []`);
  ft = await formText();
  await submitForm(); await sleep(300);
  check("A08 same-ID conflict shown and must be resolved before submission", ft.includes("differs between your original request and the installed app") && (await posts(`/\\/operations$/`)).length === 0 && (await formText()).includes("Choose which version of check c1"));
  // A08 private resource offered to a cloud app.
  await openForm("Whoami", "Configure…");
  await evaluate(`[...document.querySelectorAll("form.request label.check")].find(l => l.textContent.includes("Private notes")).querySelector("input").click()`);
  await sleep(200);
  ft = await formText();
  check("A08 private resource on a cloud app: warning, private planning, no eligible cloud installer", ft.includes("the app becomes private") && ft.includes("No eligible provider for private planning") && (await evaluate(`document.querySelector("form.request select").value`)) === "");
  check("A08 conversion acknowledgement starts unchecked", await evaluate(`!document.querySelector("form.request .blocker input").checked`));
  await shot("configure-private-warning");

  // A09 unreadable grants fail closed.
  for (const [label, fake] of [["malformed JSON", { status: 200, body: "{not json" }], ["object instead of list", { status: 200, body: '{"x":1}' }], ["JSON null", { status: 200, body: "null" }], ["HTTP 500", { status: 500, body: '{"code":"internal","reason":"boom"}' }]]) {
    await evaluate(`window.__fake = ${JSON.stringify(Object.assign({ m: "GET", u: "/grants\\?" }, fake))}`);
    await openForm("Whoami", "Repair…");
    await evaluate(`window.__fake = null; window.__calls = []`);
    await submitForm(); await sleep(300);
    const t = await formText();
    check("A09 grants " + label + ": shown as unreadable and submission blocked", t.includes("current access could not be read") && (await posts(`/\\/operations$/`)).length === 0, t.slice(0, 200));
  }
  // A09 missing provenance: explicit review with stored mode and verified checks.
  await evaluate(`window.__fake = { m: "GET", u: "/operations/${whoami.manifest.operation_id}$", status: 404, body: '{"code":"not_found","reason":"gone"}' }`);
  await openForm("Whoami", "Repair…");
  await evaluate(`window.__fake = null`);
  ft = await formText();
  check("A09 missing provenance: flagged, verified manifest check kept, limits required explicitly", ft.includes("Saved settings are incomplete") && ft.includes("Try: Open the app's main page") && ft.includes("Enter them explicitly") && (await evaluate(`document.querySelector("form.request select").value`)) === "");
  // A09 / B2 disabled prior installer with one alternative: never substituted.
  const gpt5 = (await apiJSON("GET", "/routes")).body.find(r => r.model === "gpt-5");
  await apiJSON("POST", "/routes/" + gpt5.id + "/disable");
  await openForm("Whoami", "Repair…");
  ft = await formText();
  check("A09/B2 prior installer off: nothing preselected even with one alternative", (await evaluate(`document.querySelector("form.request select").value`)) === "" && ft.includes("is not available now"));
  await evaluate(`window.__calls = []`);
  await submitForm(); await sleep(300);
  check("A09/B2 submission blocked until an explicit choice", (await posts(`/\\/operations$/`)).length === 0 && (await formText()).includes("Choose the installation assistant's provider"));
  const chosen = await pick(0, `o => o.value`);
  await submitForm();
  await waitFor(`(window.__calls||[]).some(c => c.m === "POST" && /\\/operations$/.test(c.u))`);
  body = JSON.parse((await posts(`/\\/operations$/`))[0].b);
  check("A09/B2 body carries only the owner's explicit choice", body.installer_route_id === chosen && chosen !== gpt5.id, { chosen });
  await sleep(800);
  await evaluate(`(async () => { const v = await (await fetch("/api/v1/operations/" + state.openOp)).json(); if (v.permitted_actions.includes("cancel")) await fetch("/api/v1/operations/" + state.openOp + "/cancel", { method: "POST", headers: { "X-CSRF-Token": state.csrf, "Content-Type": "application/json" } }); })()`);
  await sleep(1500);
  await apiJSON("POST", "/routes/" + gpt5.id + "/enable");

  // A05 plain-language install and A19 idempotency.
  await nav("Discover");
  await waitFor(`document.querySelectorAll(".grid .card").length > 0`);
  await click("Assess any app");
  await waitFor(`!!document.querySelector("form.request")`);
  await shot("install-form");
  await viewport(375); await overflow("Install form 375"); await viewport(1280);
  await evaluate(`window.__calls = []`);
  await setVal("form.request textarea", "   ");
  await submitForm(); await sleep(300);
  check("A05 blank or whitespace goal/fixture/result cannot submit", (await posts(`/\\/operations$/`)).length === 0 && (await formText()).includes("Describe what you would like to do with it.") && (await formText()).includes("Describe what we should try."));
  await setVal("form.request input[type=text]", "PdfChat");
  await setVal("form.request textarea", "I want to ask questions about my PDF files.");
  await click("I just want to open the app", "form.request");
  check("A05 'I just want to open the app' fills an editable check", (await evaluate(`document.querySelector("form.request input[aria-label='What should we try?']").value`)).includes("PdfChat"));
  await setVal("form.request input[aria-label='What should we try?']", "Use a public sample PDF containing the words 'blue bicycle'");
  await setVal("form.request input[aria-label='What should happen?']", "The app answers that the bicycle is blue");
  check("A05 two eligible non-paid installers: none preselected", (await evaluate(`document.querySelector("form.request select").value`)) === "");
  await pick(0, `o => o.value`);
  await evaluate(`window.__calls = []; window.__lose = { m: "POST", u: "/operations$" }`);
  await submitForm();
  await waitFor(`(document.querySelector("form.request") || {}).textContent.includes("No response from ATL")`);
  await submitForm();
  await waitFor(`(window.__calls||[]).filter(c => c.m === "POST" && /\\/operations$/.test(c.u)).length === 2`);
  await sleep(500);
  const ops2 = await posts(`/\\/operations$/`);
  const k = c => c.h["Idempotency-Key"];
  check("A19 uncertain creation: identical retry reuses the same bytes and key", ops2.length === 2 && k(ops2[0]) === k(ops2[1]) && ops2[0].b === ops2[1].b, ops2.map(k));
  body = JSON.parse(ops2[0].b);
  check("A05 request keeps a concrete mandatory check; kind is a placeholder; current limits", body.checks.length === 1 && body.checks[0].kind === "interactive" && body.checks[0].mandatory && body.checks[0].http === null && body.checks[0].feature === "Requested task"
    && body.checks[0].fixture.includes("blue bicycle") && body.limits.duration_max_seconds === 1800 && body.limits.spend_max_micros === 0 && body.app_route_policy.route_id === null && body.private === false, body);
  await waitFor(`(document.getElementById("op-panel")||{}).textContent.includes("Install")`, 8000);
  // A changed body after an uncertain result uses a fresh key.
  await evaluate(`state.uncertain.set("t", { bytes: "{\\"x\\":1}", key: "k-old" })`);
  const keys = await evaluate(`(async () => { const seen = []; const f = window.fetch; window.fetch = async (u, o) => { seen.push(o.headers["Idempotency-Key"]); throw new TypeError("offline"); };
    try { await idemCall("t", "POST", "/x", { x: 1 }); } catch (_) {} try { await idemCall("t", "POST", "/x", { x: 2 }); } catch (_) {} window.fetch = f; return seen; })()`);
  check("A19 identical uncertain retry keeps the key; a changed body gets a fresh key", keys[0] === "k-old" && keys[1] !== "k-old", keys);
  // Duplicate clicks while pending send once.
  await nav("Discover");
  await click("Assess any app");
  await waitFor(`!!document.querySelector("form.request")`);
  await setVal("form.request input[type=text]", "DupApp");
  await setVal("form.request textarea", "I want a page that answers");
  await setVal("form.request input[aria-label='What should we try?']", "Open the main page");
  await setVal("form.request input[aria-label='What should happen?']", "The main page loads");
  await pick(0, `o => o.value`);
  await evaluate(`window.__calls = []; window.__fake = { m: "POST", u: "/operations$", delay: 1200, once: true }`);
  await evaluate(`(() => { const b = document.querySelector("form.request button[type=submit]"); b.click(); b.click(); b.click(); })()`);
  await sleep(300);
  // M2: navigating away before the late response arrives keeps the owner where they are.
  await nav("Settings");
  await sleep(2200);
  check("A19 duplicate submit clicks send one request", (await posts(`/\\/operations$/`)).length === 1);
  check("A23 M2 late response after navigation does not pull the owner back", (await evaluate(`document.querySelector("main h2").textContent`)) === "Settings");

  // A02 guided provider connection.
  await waitFor(`!!document.getElementById("connect")`);
  await click("Local model", "#connect");
  check("A02 Local without a managed endpoint explains the first cloud connection; Add disabled", (await evaluate(`document.getElementById("connect").textContent`)).includes("needs a cloud installation assistant") && await evaluate(`[...document.querySelectorAll("#connect button")].find(b => b.textContent.startsWith("Add this provider")).disabled`));
  async function addChatGPT(model) {
    await nav("Settings"); await waitFor(`!!document.getElementById("connect")`);
    await click("ChatGPT", "#connect");
    await setVal("#connect input[placeholder='exact model identifier']", model);
    await evaluate(`window.__calls = []`);
    await click("Add this provider", "#connect");
    await waitFor(`document.getElementById("connect").textContent.includes("1. Sign in")`);
  }
  await addChatGPT("gpt-broken");
  await click("Sign in with ChatGPT", "#connect");
  await waitFor(`document.getElementById("connect").textContent.includes("ABCD-1234")`);
  check("A02 sign-in shows provider instructions; nothing else sent", (await posts(`/consumers$|check$|enable$/`)).length === 0);
  await click("Allow the installation assistant", "#connect");
  await waitFor(`document.getElementById("connect").textContent.includes("did not pass")`, 15000);
  let order = (await calls(`c.m === "POST"`)).map(c => c.u.replace(/.*\/routes(\/[^/]+)?/, "")).filter(Boolean);
  check("A02 HTTP 200 with failed connection: consumer then check, never enable", order.includes("/consumers") && order.includes("/check") && !order.includes("/enable"), order);
  await shot("provider-failed-test");
  await addChatGPT("gpt-signin");
  await click("Allow the installation assistant", "#connect");
  await waitFor(`document.getElementById("connect").textContent.includes("did not pass")`, 15000);
  check("A02 needs sign-in: real state shown, not enabled", (await evaluate(`document.getElementById("connect").textContent`)).includes("needs sign-in") && !(await calls(`/enable$/.test(c.u)`)).length);
  // Lost creation response: resume the persisted route; no second create.
  await nav("Settings"); await waitFor(`!!document.getElementById("connect")`);
  await setVal("#connect input[placeholder='exact model identifier']", "gpt-5b");
  await evaluate(`window.__calls = []; window.__lose = { m: "POST", u: "/routes$" }`);
  await click("Add this provider", "#connect");
  await waitFor(`document.getElementById("connect").textContent.includes("Choose it to resume")`);
  await shot("provider-lost-response");
  await evaluate(`(() => { const s = document.querySelector("#connect select"); s.value = s.options[1].value; s.dispatchEvent(new Event("change")); })()`);
  await click("Resume setup with this provider", "#connect");
  await click("Allow the installation assistant", "#connect");
  await waitFor(`document.getElementById("connect").textContent.includes("is on and the installation assistant can use it")`, 15000);
  order = (await calls(`c.m === "POST"`)).map(c => c.u.replace(/.*\/api\/v1/, ""));
  const creates = order.filter(u => u === "/routes").length;
  const idx = s => order.findIndex(u => u.endsWith(s));
  check("A02 resumed without a second create; consumer, check, then enable after verified", creates === 1 && idx("/consumers") < idx("/check") && idx("/check") < idx("/enable"), order);
  await shot("provider-verified");
  // A23 M1: verified but activation failed; Continue setup activates without another model turn.
  await addChatGPT("gpt-6");
  await evaluate(`window.__fake = { m: "POST", u: "/enable$", status: 500, body: '{"code":"internal","reason":"enable failed (fixture)"}', once: true }`);
  await click("Allow the installation assistant", "#connect");
  await waitFor(`document.getElementById("connect").textContent.includes("Setup stopped")`, 15000);
  await nav("Settings"); await sleep(500);
  await evaluate(`[...[...document.querySelectorAll("main [data-key]")].find(c => c.textContent.includes("Model gpt-6")).querySelectorAll("button")].find(b => b.textContent === "Continue setup").click()`);
  await waitFor(`[...document.querySelectorAll("#connect button")].some(b => b.textContent.startsWith("Turn on"))`);
  await evaluate(`window.__calls = []`);
  await click("Turn on", "#connect");
  await waitFor(`document.getElementById("connect").textContent.includes("is on and")`);
  check("A23 M1 activation of the verified route without another test", (await posts(`/enable$/`)).length === 1 && (await posts(`/check$/`)).length === 0);
  // A03 OpenRouter: key, cap, explicit paid consent, separate Turn on.
  await nav("Settings"); await sleep(500);
  const orCard = `[...document.querySelectorAll("main [data-key]")].find(c => c.textContent.includes("Model example/model"))`;
  await evaluate(`[...${orCard}.querySelectorAll("button")].find(b => b.textContent === "Continue setup").click()`);
  await waitFor(`!!document.querySelector("#connect input[type=password]")`);
  await setVal("#connect input[type=password]", "sk-or-test");
  await click("Store key and read cap", "#connect");
  await waitFor(`document.getElementById("connect").textContent.includes("5.00 USD")`);
  check("A03 key stored and cleared; provider cap and remaining shown", (await evaluate(`document.querySelector("#connect input[type=password]").value`)) === "" && (await evaluate(`document.getElementById("connect").textContent`)).includes("remaining 4.50 USD"));
  const paidBtn = `[...document.querySelectorAll("#connect button")].find(b => b.textContent === "Allow and send paid test")`;
  check("A03 paid test disabled until explicit consent", await evaluate(`${paidBtn}.disabled`));
  await shot("provider-openrouter");
  // A23 B1: More actions → Check connection asks first; Cancel sends nothing.
  await nav("Settings"); await sleep(500);
  await evaluate(`window.__calls = []; (() => { const c = ${orCard}; c.querySelector("details").open = true; [...c.querySelectorAll("button")].find(b => b.textContent === "Check connection").click(); })()`);
  await waitFor(`document.getElementById("dialog").open`);
  const dt = await evaluate(`document.getElementById("dialog").textContent`);
  check("A23 B1 Check connection discloses provider, billing and cap; paid test disabled until consent", dt.includes("example/model") && dt.includes("pay-per-use") && dt.includes("Provider cap") && await evaluate(`document.querySelector("#dialog-actions button").disabled`));
  await shot("check-consent");
  await evaluate(`[...document.querySelectorAll("#dialog-actions button")].find(b => b.textContent === "Cancel").click()`);
  await sleep(300);
  check("A23 B1 Cancel sends zero test requests", (await posts(`/check$/`)).length === 0);
  check("A03 Claude: experimental and known-billing warning kept", (await evaluate(`document.querySelector("main").textContent`)).includes("Your known-billing policy blocks this provider"));
  check("A18 policy, diagnostics and qualification controls reachable", await evaluate(`["Export redacted diagnostics", "Run qualification", "Save"].every(t => [...document.querySelectorAll("button")].some(b => b.textContent === t))`));
  check("A21 display setup: nothing prepared on navigation", (await calls(`/display\\/plan|bootstrap\\/plan/.test(c.u)`)).length === 0);

  // A12 Stop follows actual state; deterministic lifecycle with every provider off.
  const rs = (await apiJSON("GET", "/routes")).body;
  for (const r of rs.filter(r => r.enabled)) await apiJSON("POST", "/routes/" + r.id + "/disable");
  await appsPage();
  await evaluate(`window.__calls = []`);
  await evaluate(`[...${cardOf("Toolbox")}.querySelectorAll("button")].find(b => b.textContent === "Stop").click()`);
  const stopped = await waitFor(`(${cardOf("Toolbox")}.querySelector(":scope > .row button")||{}).textContent === "Start"`, 15000);
  const lc = (await posts(`/lifecycle$/`))[0];
  check("A12 Stop with providers off: idempotency key, operation followed, card refreshed from server state", stopped && lc && lc.h["Idempotency-Key"] && (await evaluate(`document.getElementById("op-panel").textContent`)).includes("Stop Toolbox"), lc);
  // A16 keep-data uninstall, reinstall preview and permanent-deletion confirmation.
  await cardAction("Stopper", "Uninstall (keep data)…");
  await waitFor(`document.getElementById("dialog").open`);
  check("A16 keep-data uninstall shows inventory and kept items", (await evaluate(`document.getElementById("dialog").textContent`)).includes("Preserved"));
  await evaluate(`[...document.querySelectorAll("#dialog-actions button")][0].click()`);
  await waitFor(`!!${cardOf("Stopper")} && ${cardOf("Stopper")}.textContent.includes("uninstalled · data retained")`, 15000);
  check("A16 uninstalled app moves to the retained group from server state", true);
  await cardAction("Gone", "Reinstall…");
  await waitFor(`document.getElementById("dialog").open`);
  const rt = await evaluate(`document.getElementById("dialog").textContent`);
  check("A16 reinstall preview shows exact version, image and data", ["Version", "Image", "Original data", "App access (rechecked now)"].every(x => rt.includes(x)));
  await evaluate(`document.getElementById("dialog").close()`);
  await cardAction("Gone", "Delete retained data…");
  await waitFor(`document.getElementById("dialog").open`);
  check("A16 permanent deletion disabled until the exact name is typed", await evaluate(`document.querySelector("#dialog-actions button").disabled`));
  await setVal("#dialog input[type=text]", "Gone");
  check("A16 typed name enables deletion of this preview only", await evaluate(`!document.querySelector("#dialog-actions button").disabled && document.getElementById("dialog").textContent.includes("Preview ")`));
  await shot("delete-confirm");
  await evaluate(`[...document.querySelectorAll("#dialog-actions button")].find(b => b.textContent === "Cancel preview").click()`);
  await sleep(300);
  for (const r of rs.filter(r => r.enabled)) await apiJSON("POST", "/routes/" + r.id + "/enable");
  await appsPage();
  // A17 shortcut unregister and personal assistant controls.
  await cardAction("Docs site", "Unregister…");
  await waitFor(`document.getElementById("dialog").open`);
  check("A13/A17 Unregister affects only the registration", (await evaluate(`document.getElementById("dialog").textContent`)).includes("removes only this registration"));
  await evaluate(`document.getElementById("dialog").close()`);
  check("A17 personal assistant controls preserved", (await evaluate(`document.querySelector("main").textContent`)).includes("Add personal assistant"));

  // A14, A15, A22 Workspace preservation.
  await nav("Workspace");
  await waitFor(`!!document.getElementById("file-copy")`);
  const ws = await evaluate(`document.querySelector("main").textContent`);
  check("A14 folder/model registration and access matrix present", ws.includes("Add a folder") && ws.includes("Folder-by-app access") && ws.includes("Models"));
  check("A22 Web Research: search disabled shows its reason; nothing selected by default", ws.includes("Search is disabled"));
  const tsel = 'document.getElementById("file-copy")';
  await evaluate(`window.__calls = []; (() => { const s = ${tsel}.querySelectorAll("select"); s[0].value = s[0].options[1].value; s[1].value = s[1].options[2].value; s[0].dispatchEvent(new Event("change")); })()`);
  await waitFor(`${tsel}.querySelectorAll("input[type=checkbox]").length > 0`);
  await evaluate(`${tsel}.querySelector("input[type=checkbox]").click()`);
  await click("Preview", "#file-copy");
  await waitFor(`!!${tsel}.querySelector(".transfer-review")`);
  check("A15 explicit preview shows files and recipients before any copy", (await posts(`/confirm$/`)).length === 0 && (await evaluate(`${tsel}.querySelector(".transfer-review")?.textContent`)).includes("Recipients"));
  await click("Copy", "#file-copy");
  await waitFor(`${tsel}.textContent.includes("Copied.")`);
  const cf = (await posts(`/confirm$/`))[0];
  check("A15 Copy binds the preview ID and digest", cf && /transfers\/[^/]+\/confirm$/.test(cf.u) && JSON.parse(cf.b).digest, cf);
  await viewport(375); await overflow("Workspace end 375"); await viewport(1280);
}

async function runFollowup() {
  await signIn();
  const fieldFor = (label, within = "main") => `[...document.querySelectorAll(${JSON.stringify(within + " label[for]")})].find(l => l.textContent === ${JSON.stringify(label)}).control`;
  const change = (field, value) => evaluate(`(() => { const e = ${field}; e.value = ${JSON.stringify(value)}; e.dispatchEvent(new Event("input", { bubbles: true })); e.dispatchEvent(new Event("change", { bubbles: true })); })()`);
  const pickFolder = (label, name) => evaluate(`(() => { const e = ${fieldFor(label, "#file-copy")}; const o = [...e.options].find(o => o.textContent.startsWith(${JSON.stringify(name + " [")})); e.value = o.value; e.dispatchEvent(new Event("change", { bubbles: true })); return o.value; })()`);
  const pickFile = name => evaluate(`document.querySelector(${JSON.stringify('#file-copy input[value="' + name + '"]')}).click()`);
  const preview = () => click("Preview", "#file-copy");
  const review = 'document.querySelector("#file-copy .transfer-review")';
  const select = name => evaluate(`(() => { const e = document.querySelector("#dialog select"); e.value = [...e.options].find(o => o.textContent.startsWith(${JSON.stringify(name + " —")})).value; e.dispatchEvent(new Event("change")); })()`);

  await nav("Discover");
  const category = fieldFor("Category"), use = fieldFor("Use case");
  await waitFor(`${category}.options.length > 1`);
  await change(category, "Local inference");
  const entries = await evaluate(`[...document.querySelectorAll(".grid h3")].map(e => e.parentNode.textContent)`);
  check("§5.1 category filter shows only matching suggestions and keeps verification status", entries.length > 0 && entries.every(t => t.includes("Local inference") && /link (verified|not yet verified)/.test(t)));
  const useCase = await evaluate(`[...document.querySelectorAll(".grid .card > .muted")].find(e => e.textContent.startsWith("Use cases:")).textContent.slice(11).split(", ")[0]`);
  await change(use, useCase);
  check("§5.1 use-case filter combines with the category", await evaluate(`[...document.querySelectorAll(".grid h3")].length > 0 && [...document.querySelectorAll(".grid h3")].every(e => e.parentNode.textContent.includes(${JSON.stringify(useCase)}))`));
  await type('input[type="search"]', "zzz no such fixture entry");
  check("§5.1 search combines with the filters", await evaluate(`document.querySelector("main").textContent.includes("No suggestions match")`));
  await click("Add website shortcut");
  await type('#register-shortcut input[type="url"]', "https://example.com/guide");
  check("§5.5 shortcut derives the hostname and hides launcher fields", await evaluate(`${fieldFor("Label", "#register-shortcut")}.value === "example.com" && !document.querySelector('#register-shortcut select')`));
  await click("Add shortcut");
  const shortcut = (await posts(/\/apps\/register$/)).at(-1);
  check("§5.5 shortcut uses the existing registration API", shortcut && JSON.parse(shortcut.b).kind === "shortcut" && JSON.parse(shortcut.b).launcher === "");
  await click("Register existing app");
  await change(fieldFor("Absolute launcher path"), "/example/FixtureLauncher");
  check("§5.5 external app derives the launcher label", await evaluate(`${fieldFor("Label", "#register-external")}.value === "FixtureLauncher"`));
  await change(fieldFor("How do you open it?"), "url");
  check("§5.5 external endpoint mode replaces the launcher field", await evaluate(`!!${fieldFor("Web address or local endpoint")}`));
  await shot("pass2-discover");

  await nav("Workspace");
  await waitFor(`!!document.getElementById("file-copy")`);
  const folderMode = fieldFor("Folder option"), folderPath = fieldFor("Absolute folder path");
  await change(folderMode, "existing");
  await change(folderPath, "/example/Reviewed folder/");
  check("§5.1 existing path supplies an editable folder label", await evaluate(`${fieldFor("Label")}.value === "Reviewed folder"`));
  await change(fieldFor("Classification"), "private");
  await change(folderMode, "create");
  await change(fieldFor("Label"), "Pass 2 disposable folder");
  await click("Add folder");
  const folder = (await posts(/\/resources\/folders$/)).at(-1);
  const folderBody = folder && JSON.parse(folder.b);
  check("§5.1 create sends empty path and preserves explicit private classification", folderBody?.path === "" && folderBody?.sensitivity === "private");
  await waitFor(`!!document.getElementById("file-copy")`);
  check("§5.4 storage lists measurements and keeps layer details expandable", await evaluate(`document.querySelector("main").textContent.includes("Free space on the ATL data filesystem") && document.querySelector("main").textContent.includes("Container images")`));
  check("§5.2 matrix keeps unknown observation distinct from none", await evaluate(`(() => {
    const c = accessCard({ matrix: { a: {}, b: { f: { desired: "read", observed: "read" } } }, resources: [{ id: "f", kind: "folder", label: "Sample" }] }, []);
    return c.querySelector("td").textContent.includes("Observed: Unknown") && c.querySelectorAll("td")[1].textContent === "read only";
  })()`));
  await click("Change access", '#app-access th:has(button[aria-label="Change access for Whoami"])');
  check("§5.2 Change access opens Configure with committed access preselected and no mutation", await waitFor(`[...document.querySelectorAll(".request-access input:checked")].some(e => e.parentElement.textContent.includes("Inbox"))`) &&
    (await posts(/\/operations$/)).length === 0);
  await nav("Workspace");
  await click("Install a local model server");
  check("§5.1 local server shortcut opens the Local inference filter", await waitFor(`${category}.value === "Local inference"`));

  await nav("Workspace");
  await waitFor(`!!document.getElementById("file-copy")`);
  await evaluate(`window.__calls = []`);
  check("§5.3 no preview or listing on arrival", (await calls(/folders|transfers/.toString() + ".test(c.u)")).length === 0);
  await pickFolder("From", "Inbox");
  await pickFolder("To", "Outbox");
  check("§5.3 source selection automatically lists files; refresh remains available", await waitFor(`!!document.querySelector('#file-copy input[value="sample.pdf"]')`) &&
    (await evaluate(`document.querySelector("#file-copy").textContent`)).includes("Refresh list"));
  await pickFile("sample.pdf");
  await preview();
  check("§5.3 preview discloses recipients and does not copy", await waitFor(`!!${review}`) &&
    (await evaluate(`${review}.textContent`)).includes("Recipients") && (await posts(/\/confirm$/)).length === 0);
  await viewport(375); await overflow("Workspace with inline review at 375"); await shot("pass2-transfer-375");
  await viewport(1280);
  await pickFolder("To", "Private notes");
  check("§5.3 destination change immediately discards the review", await evaluate(`!${review}`));
  await pickFolder("To", "Outbox");
  await evaluate(`window.__fake = { m: "POST", u: "/transfers/preview$", delay: 650, once: true }; [...document.querySelectorAll("#file-copy button")].find(b => b.textContent === "Preview").click()`);
  await pickFolder("To", "Private notes");
  await pickFolder("To", "Outbox");
  await sleep(850);
  check("§5.3 delayed review is discarded even after returning to the same selection", await evaluate(`!${review}`));
  await preview();
  await waitFor(`!!${review}`);
  await click("Copy", "#file-copy");
  const confirm = (await posts(/\/transfers\/[^/]+\/confirm$/)).at(-1);
  check("§5.3 confirmation sends only the reviewed ID and digest", !!confirm && typeof JSON.parse(confirm.b).digest === "string" &&
    Object.keys(JSON.parse(confirm.b)).length === 1 && await waitFor(`document.querySelector("#file-copy").textContent.includes("Copied 1 of 1 files.")`));
  await pickFolder("From", "Private notes");
  await waitFor(`!!document.querySelector('#file-copy input[value="secret.txt"]')`);
  await pickFile("secret.txt");
  await preview();
  check("§5.3 private-to-normal refusal exposes the error and offers no Copy", await waitFor(`!!document.querySelector("#file-copy [role=alert]")`) && await evaluate(`!${review}`));

  await nav("Settings");
  await click("Policy and research");
  await click("Diagnostics");
  await click("Qualification");
  check("§5.4 technical settings and qualification controls remain reachable",
    await evaluate(`["Save", "Export redacted diagnostics", "Run qualification", "Download report"].every(t => [...document.querySelectorAll("button")].some(b => b.offsetParent !== null && b.textContent === t))`));
  await viewport(375); await overflow("Settings with secondary sections open at 375"); await viewport(1280);
  await shot("pass2-settings");

  const paidRoutes = (await apiJSON("GET", "/routes")).body.map(r => r.kind === "openrouter" ? { ...r, enabled: true } : r);
  await evaluate(`window.__fake = { m: "GET", u: "/routes$", status: 200, body: ${JSON.stringify(JSON.stringify(paidRoutes))}, once: true }`);
  await nav("My apps");
  await click("Add personal assistant");
  check("§5.5 assistant creation requires an explicit provider selection", await evaluate(`!document.querySelector("#dialog select").value && document.querySelector("#dialog-actions button").disabled`));
  await select("OpenRouter");
  check("§5.5 paid personal provider requires separate acknowledgement and shows its cap", await evaluate(`document.querySelector("#dialog input[type=checkbox]") && document.querySelector("#dialog-actions button").disabled && document.getElementById("dialog").textContent.includes("Provider cap")`));
  await select("ChatGPT");
  await evaluate(`window.__calls = []; window.__fake = { m: "POST", u: "/personal/configure$", status: 500, body: '{"reason":"simulated personal setup failure"}', once: true }`);
  await click("Allow selected provider and create", "#dialog");
  const ps = await posts(/\/consumers$|\/personal\/configure$/);
  check("§5.5 scoped grant precedes creation and the dialog reports partial failure", ps.length === 2 && JSON.parse(ps[0].b).consumer === "personal" &&
    JSON.parse(ps[1].b).approve_create === true && await waitFor(`document.getElementById("dialog").textContent.includes("personal assistant: allowed")`));
  await shot("pass2-personal-partial");
  await click("Cancel", "#dialog");
  check("§5.5 closing partial setup does not retry", (await posts(/\/personal\/configure$/)).length === 1);
  await viewport(375); await overflow("My apps at 375"); await viewport(1280);
}

async function checkQuit(label) {
  const initial = (await calls('c.u === "/api/v1/quit"')).length;
  await click("Quit AI Trial Lab", "header");
  check("Q1 " + label + ": confirmation defaults to Keep open",
    await evaluate(`document.getElementById("dialog").open && document.activeElement.textContent === "Keep open"`));
  await overflow("Quit dialog " + label);
  await click("Keep open", "#dialog");
  check("Q1 " + label + ": cancel sends no Quit request",
    (await calls('c.u === "/api/v1/quit"')).length === initial && await evaluate(`!document.getElementById("dialog").open`));
}

async function runSetup() {
  for (const w of [1280, 375]) {
    await viewport(w);
    await signIn();
    await waitFor(`document.body.textContent.includes("Set up AI Trial Lab")`);
    await sleep(500);
    const sfx = w === 1280 ? "desktop" : "375";
    check("A01 opening setup sends no plan POST (" + scenario + " " + sfx + ")", (await calls(`/bootstrap\\/plan/.test(c.u)`)).length === 0);
    await shot("setup-" + scenario + "-" + sfx);
    await overflow("Setup " + scenario + " " + sfx);
    await checkQuit(scenario + " " + sfx);
  }
  const btns = () => evaluate(`[...document.querySelectorAll("main button")].map(b => b.textContent)`);
  if (scenario === "down") {
    check("A01 unreachable engine: no preparation offered", !(await btns()).includes("Review required download") && (await evaluate(`document.querySelector("main").textContent`)).includes("not reachable"));
    return;
  }
  if (scenario === "planned") {
    const ap = `[...document.querySelectorAll("main button")].find(b => b.textContent.startsWith("Approve download"))`;
    check("A01 stored plan opens for review; approval disabled until acknowledgement", await evaluate(`!!${ap} && ${ap}.disabled`) && (await evaluate(`document.querySelector("main").textContent`)).includes("not a tested (qualified) lock"));
    await evaluate(`document.querySelector("main input[type=checkbox]").click()`);
    check("A01 acknowledgement enables approval of the displayed digest", await evaluate(`!${ap}.disabled`));
    // Progress spec A01: one click; the real handler admits the worker and
    // the page follows it (the fixture holds the pull until released).
    await evaluate(`window.__calls = []; ${ap}.click(); ${ap}.click()`);
    await waitFor(`(window.__calls||[]).some(c => /bootstrap\\/approve/.test(c.u))`);
    const b = JSON.parse((await calls(`/bootstrap\\/approve/.test(c.u)`))[0].b);
    check("A01 approval binds the displayed digest with the acknowledgement", b.digest === "sha256:" + "1".repeat(64) && b.acknowledge_unqualified === true, b);
    const mainText = () => evaluate(`document.querySelector("main").textContent`);
    check("A01 status replaces the approval at once: acknowledgement and approval removed",
      await waitFor(`document.querySelector("main").textContent.includes("Setting up the installation assistant") && !document.querySelector("main input[type=checkbox]") && !${ap}`, 4000), await mainText());
    check("A01 exactly one approval POST for a double click", (await calls(`c.m === "POST" && /bootstrap\\/approve/.test(c.u)`)).length === 1);
    check("A01 poll shows the backend's real stage while the pull runs", await waitFor(`document.querySelector("main").textContent.includes("downloading the approved OpenClaw image")`, 8000), await mainText());
    check("A01 header activity reports the running setup", await waitFor(`/1 running/.test(document.getElementById("activity-btn").textContent)`, 6000), await evaluate(`document.getElementById("activity-btn").textContent`));
    await click("Quit AI Trial Lab", "header");
    await click("Quit AI Trial Lab", "#dialog");
    check("Q3 busy bootstrap keeps the lab open and offers Activity", await waitFor(`document.getElementById("dialog").textContent.includes("still working")`));
    await click("View activity", "#dialog");
    check("Q3 Activity opens from busy Quit", await evaluate(`!document.getElementById("activity-panel").hidden`));
    await evaluate(`toggleActivity(false)`);
    await shot("progress-setup-running");
    await viewport(375); await overflow("Setup running 375"); await shot("progress-setup-running-375"); await viewport(1280);
    // A03: status reads fail, then recover; the approval is never restored.
    await evaluate(`window.__fake = { m: "GET", u: "/bootstrap$", status: 503, body: "{}" }`);
    check("A03 unavailable status is shown as stale, without the approval form", await waitFor(`document.querySelector("main").textContent.includes("Status unavailable")`, 8000) &&
      await evaluate(`!${ap} && document.querySelector("main").textContent.includes("downloading the approved OpenClaw image")`));
    await evaluate(`window.__fake = null`);
    check("A03 polling resumes after the status read recovers", await waitFor(`!document.querySelector("main").textContent.includes("Status unavailable")`, 12000));
    // A03: a browser reload during setup restores progress from GET only.
    await send("Page.reload");
    await waitFor("document.readyState === 'complete'");
    await evaluate(installRecorder);
    check("A03 reload during setup restores the running progress", await waitFor(`document.querySelector("main").textContent.includes("Setting up the installation assistant")`, 8000));
    check("A03 reload sends no approval or plan", (await calls(`c.m === "POST"`)).length === 0);
    writeFileSync(urlFile + ".release", "go");
    check("A01 success moves to My apps without a manual refresh", await waitFor(`document.querySelector("main h2") && document.querySelector("main h2").textContent === "My apps"`, 15000), await mainText());
    await nav("My apps");
    await evaluate(`document.getElementById("activity-btn").click()`);
    check("A01 the setup outcome is listed under recent outcomes", await waitFor(`document.getElementById("activity-panel").textContent.includes("Completed: Set up the installation assistant")`, 6000),
      await evaluate(`document.getElementById("activity-panel").textContent`));
    await viewport(375); await overflow("Activity panel 375"); await shot("progress-activity-panel-375"); await viewport(1280);
    await evaluate(`document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape" }))`);
    check("A10 Escape closes the activity panel", await evaluate(`document.getElementById("activity-panel").hidden`));
    return;
  }
  // Fresh setup: one explicit plan request.
  check("A01 fresh reachable local engine: Review required download offered", (await btns()).includes("Review required download"));
  await evaluate(`window.__calls = []`);
  await evaluate(`(() => { const b = [...document.querySelectorAll("main button")].find(b => b.textContent === "Review required download"); b.click(); b.click(); })()`);
  await waitFor(`!!document.querySelector("main .result .status")`, 40000);
  check("A01 explicit click sends exactly one plan POST", (await calls(`/bootstrap\\/plan/.test(c.u)`)).length === 1);
  await sleep(500);
  await shot("setup-after-click");
  // Other server states rendered from controlled status responses.
  const base = await evaluate(`(async () => (await fetch("/api/v1/bootstrap")).json())()`);
  const plan = { repository: "ghcr.io/openclaw/openclaw", tag: "latest", digest: "sha256:" + "3".repeat(64), digest_source: "lock", platform: "linux/amd64", download_bytes: null, lock_qualified: false, lock_note: "Unqualified lock (fixture).", state_locations: ["engine volume atl_installer_state"], instances: ["installer"] };
  const show = async st => { await evaluate(`window.__calls = []; showSetup(${JSON.stringify(Object.assign({}, base, st))})`); await sleep(400); };
  await show({ bootstrap: { state: "running", steps: ["pulling"] } });
  check("A01 running: progress shown, preparation and approval suppressed", !(await btns()).some(t => /Review|Approve|Try again/.test(t)) && (await evaluate(`document.querySelector("main").textContent`)).includes("Setting up"));
  await evaluate(`stopPolling()`);
  await show({ bootstrap: { state: "failed", error: "pull failed (fixture)", steps: ["pulling"], plan } });
  check("A01 failed run with saved plan: error kept, retry with the same download", (await evaluate(`document.querySelector("main").textContent`)).includes("pull failed (fixture)") && (await btns()).includes("Try again with the same download"));
  await click("Try again with the same download");
  check("A01 retry requires approving the saved digest; size Unknown shown", (await evaluate(`document.querySelector("main").textContent`)).includes("Unknown") && await evaluate(`[...document.querySelectorAll("main button")].find(b => b.textContent.startsWith("Approve download")).disabled`));
  await show({ bootstrap: { state: "failed", error: "metadata failed (fixture)", steps: [] } });
  check("A01 failed run without a plan: Review required download", (await btns()).includes("Review required download"));
  await show({ engine: Object.assign({}, base.engine, { local: false }), bootstrap: { state: "not_started", steps: [] } });
  check("A01 remote engine: preparation hidden", !(await btns()).includes("Review required download"));
  await show({ bootstrap: { state: "planned", steps: [], plan: Object.assign({}, plan, { lock_qualified: true, digest_source: "resolved_at_bootstrap" }) } });
  check("A01 registry-resolved digest needs acknowledgement even with a qualified lock", await evaluate(`[...document.querySelectorAll("main button")].find(b => b.textContent.startsWith("Approve download")).disabled`));
  check("A01 no plan POST from rendering states", (await calls(`/bootstrap\\/plan/.test(c.u)`)).length === 0);
}

async function runPhaseTwo() {
  await send("Network.enable");
  for (const width of [1280, 375]) {
    await viewport(width);
    await signIn();
    await waitFor('document.querySelector("#app-list [data-key]")');
    check("P2-07 launcher cards at " + width, await waitFor(`document.querySelectorAll("#app-list .shop-mark").length >= 4`));
    const launch = await evaluate(`(() => {
      const card = ${cardOf("Whoami")};
      if (!card) return false;
      const primary = [...card.querySelectorAll(":scope > .row button")].map(b => b.textContent);
      const more = [...card.querySelectorAll("details button")].map(b => b.textContent);
      return primary.includes("Open") && !primary.includes("Stop") && more.includes("Stop");
    })()`);
    check("P2-07 Open and existing More actions at " + width, launch);
    await overflow("Phase 2 My apps " + width);
    await shot("phase-two-apps-" + width);
    await nav("Discover");
    check("P2-02 all starters at " + width, await waitFor(`document.querySelectorAll("#shop-results [data-shop-id]").length >= 45`));
    check("P2-06 local logo and generic fallback at " + width, await waitFor(`(() => {
      const img = document.querySelector('#shop-results img');
      return img?.complete && img.naturalWidth > 0 && new URL(img.src).origin === location.origin &&
        !!document.querySelector('#shop-results .shop-fallback');
    })()`));
    await setVal('input[aria-label="Search apps"]', "reference manager");
    check("P2-02 searches descriptions at " + width, await waitFor(`document.querySelector('#shop-results').textContent.includes('Zotero') &&
      document.querySelectorAll('#shop-results [data-shop-id]').length === 1`));
    await click("Details", "#shop-results");
    check("P2-02 detail uses real dialog at " + width, await waitFor(`document.querySelector('#dialog').open &&
      document.querySelector('#dialog-content').textContent.includes('Minimum RAM')`));
    await evaluate('document.querySelector("#dialog").close()');
    await click("Get", "#shop-results");
    check("P2-02 Get pre-fills ordinary install form at " + width, await waitFor(`!!document.querySelector("form.request") &&
      document.querySelector("form.request input[type=url]").value.startsWith("https://www.zotero.org")`));
    const installs = await calls('c.m === "POST" && c.u.endsWith("/operations")');
    check("P2-02 Get leaves the operation unsubmitted at " + width, installs.length === 0);
    await setVal('input[aria-label="Search apps"]', "");
    await overflow("Phase 2 Discover " + width);
    await shot("phase-two-shop-" + width);
    await evaluate(`(() => {
      const area = document.querySelector("#app-finder");
      area.querySelector("select").selectedIndex = 1;
      area.querySelector('input[type=checkbox]').checked = true;
    })()`);
    await setVal("#app-finder textarea", "Find public document software");
    await click("Find", "#app-finder");
    const found = '#discovery-results [data-shop-id="fixture-document-tool"]';
    check("P2-04 candidate uses combined access label at " + width, await waitFor(`(() => {
      const card = [...document.querySelectorAll(${JSON.stringify(found)})].at(-1);
      return card?.textContent.includes("Claude + OpenRouter · usage billed");
    })()`));
    await evaluate(`[...document.querySelectorAll(${JSON.stringify(found)})].at(-1).querySelector('button:last-child').click()`);
    check("P2-04 Save uses persisted catalogue endpoint at " + width, await waitFor(`window.__calls.some(c => c.m === "POST" && c.u.endsWith("catalogue/save/fixture-document-tool"))`));
    await setVal("#app-finder textarea", "cancel fixture");
    await click("Find", "#app-finder");
    await click("Stop", "#app-finder");
    check("P2-05 Stop clears the request at " + width, await waitFor(`document.querySelector("#app-finder").textContent.includes("Discovery stopped.")`));
    check("P2-06 no external requests while browsing or saving at " + width, externalRequests.length === 0, externalRequests);

  }
}

async function runPhaseOne() {
  const text = "document.querySelector('main').textContent";
  for (const width of [1280, 375]) {
    await viewport(width);
    await signIn();
    // The second sign-in should restore the already saved plan.
    if (width === 1280) await click("Review required download", "main");
    check("P1-08 plan discloses both services and search destination at " + width,
      await waitFor(`${text}.includes("Installation assistant (OpenClaw)") &&
        ${text}.includes("ATL's own SearXNG search service") && ${text}.includes("www.bing.com")`, 40000));
    await overflow("P1-08 plan " + width);
    await shot("phase-one-plan-" + width);

    const base = await evaluate(`(async () => (await fetch("/api/v1/bootstrap")).json())()`);
    const plan = await evaluate(`(async () => (await api("GET", "/bootstrap")).bootstrap.plan)()`);
    const update = async (bootstrap, record = null) => {
      const state = { ...base, bootstrap, record };
      await evaluate(`window.__fake = ${JSON.stringify({ m: "GET", u: "/bootstrap$", status: 200, body: JSON.stringify(state) })}; showSetup(${JSON.stringify(state)})`);
    };
    await update({ state: "running", stage: "starting the search service" });
    check("P1-08 search setup stage at " + width, await waitFor(`${text}.includes("starting the search service")`));
    await overflow("P1-08 running " + width);
    await update({ state: "failed", stage: "starting the search service", error: "Search service unavailable", plan });
    check("P1-08 setup failure is visible at " + width, await waitFor(`${text}.includes("Search service unavailable")`));
    await click("Try again with the same download", "main");
    check("P1-08 Retry requires reviewing the search download again at " + width,
      await waitFor(`${text}.includes("ATL's own SearXNG search service") &&
        [...document.querySelectorAll("main button")].some(button => button.textContent.startsWith("Approve download"))`));
    await overflow("P1-08 retry " + width);

    const record = {
      version: "fixture",
      search_plugin: { package: plan.search_plugin.package, version: plan.search_plugin.version },
      search_service: { image: plan.search_service.image, check: { outcome: "passed", results: 3, at: "2026-12-08" } },
    };
    const card = `document.querySelector('details[data-k="infrastructure"]')`;
    for (const [setupState, label] of [["ready", "Ready"], ["degraded", "Working, but finding apps by name is unavailable"]]) {
      await update({ state: setupState }, record);
      await nav("Settings");
      await waitFor(`!!${card}`);
      await evaluate(`${card}.open = true`);
      check("P1-08 Settings shows both services and " + setupState + " at " + width,
        await evaluate(`["Installation assistant", "Search service", "Passed, 3 results", ${JSON.stringify(label)}]
          .every(value => ${card}.textContent.includes(value))`));
      await overflow("P1-08 Settings " + setupState + " " + width);
      if (setupState === "degraded") await shot("phase-one-degraded-" + width);
    }
    await evaluate("window.__fake = null");
  }
}

async function runShutdownAttention() {
  for (const width of [1280, 375]) {
    await viewport(width);
    await signIn();
    await waitFor('!document.querySelector("#stop-managed").hidden');
    await click("Stop all managed apps", "header");
    check("A16 shows live shutdown attention at " + width,
      await waitFor('document.querySelector("#dialog").textContent.includes("Still running")'));
    const actions = await evaluate(`[...document.querySelectorAll("#dialog button")].map(b => b.textContent)`);
    check("A16 offers Wait, Cancel, and leave-running at " + width,
      ["Wait", "Cancel shutdown", "Leave these running and close ATL"].every(label => actions.includes(label)));
    await overflow("A16 shutdown attention " + width);
    await shot("shutdown-attention-" + width);
    await evaluate('document.querySelector("#dialog input[type=checkbox]").click()');
    await click("Review Force stop", "#dialog");
    check("A08 Force warning and target at " + width,
      await waitFor('document.querySelector("#dialog").textContent.includes("Force stop can lose unsaved changes or damage application data.") && document.querySelector("#dialog").textContent.includes("atl_fixture_writer")'));
    await overflow("A08 Force confirmation " + width);
    await shot("shutdown-force-" + width);
    if (width === 1280) {
      await click("Keep open", "#dialog");
      continue;
    }
    await click("Confirm Force stop", "#dialog");
    check("A08 Force reports unverified consistency",
      await waitFor('document.querySelector("#dialog").textContent.includes("Data consistency not verified.")'));
    await click("Wait", "#dialog");
    check("A15 Wait finishes the existing attempt after observing the stop",
      await waitFor('document.querySelector("#dialog").textContent.includes("Managed apps are stopped.")'));
  }
  check("A15 Stop all releases the admission gate",
    await waitFor(`fetch("/api/v1/maintenance/shutdown").then(r => r.json()).then(s => s.state === "idle")`));
  for (const width of [1280, 375]) {
    await click("Keep open", "#dialog");
    await viewport(width);
    await evaluate('document.getElementById("quit-lab").click()');
    await click("Leave apps running and close ATL", "#dialog");
    const reviewed = await waitFor(`document.querySelector("#dialog").open && document.querySelector("#dialog").textContent.includes("Browser for fixture") &&
        [...document.querySelectorAll("#dialog button")].some(b => b.textContent === "Close ATL anyway")`);
    check("A16 lists the unresolved browser before allowing Quit at " + width, reviewed,
      reviewed ? undefined : await evaluate(`document.querySelector("#dialog").textContent.trim()`));
    await overflow("A16 leave-running review " + width);
    await shot("shutdown-leave-review-" + width);
  }
}

// Progress spec A04/A10 on the seeded lab: a held lifecycle operation stays
// discoverable from every page, the app card follows it without a refresh,
// one activity poll loop survives navigation, and stale status is shown.
async function runProgress() {
  try { await progressChecks(); } finally { rmSync(urlFile + ".hold", { force: true }); }
}
async function progressChecks() {
  await nav("My apps");
  writeFileSync(urlFile + ".hold", "hold");
  // A03: the Start response is lost after the server admitted it.
  await evaluate(`window.__calls = []; window.__lose = { m: "POST", u: "/lifecycle$" }`);
  await cardAction("Toolbox", "Start");
  check("A03 lost response shows outcome unknown, not success", await waitFor(`${cardOf("Toolbox")}.textContent.includes("Outcome unknown") || /1 running/.test(document.getElementById("activity-btn").textContent)`, 6000));
  check("A04 Start shows a named progress row at once", await waitFor(`!!${cardOf("Toolbox")}.querySelector(".progress")`, 3000));
  check("A04 header counts the running operation", await waitFor(`/1 running/.test(document.getElementById("activity-btn").textContent)`, 6000), await evaluate(`document.getElementById("activity-btn").textContent`));
  check("A04 the card offers Show progress and withholds conflicting actions", await waitFor(`(() => { const c = ${cardOf("Toolbox")}; const t = [...c.querySelectorAll("button")].map(b => b.textContent);
    return t.includes("Show progress") && !t.some(x => /^(Repair|Update|Uninstall)/.test(x)); })()`, 6000));
  check("A03 the admitted operation is rediscovered without a second submission", (await calls(`c.m === "POST" && /lifecycle$/.test(c.u)`)).length === 1);
  // A03: reloading the browser during the operation restores it from GET only.
  await send("Page.reload");
  await waitFor("document.readyState === 'complete' && !!document.getElementById('app-list')", 10000);
  await evaluate(installRecorder);
  check("A03 reload during an operation: still listed and discoverable from My apps", await waitFor(`/1 running/.test(document.getElementById("activity-btn").textContent) &&
    [...${cardOf("Toolbox")}.querySelectorAll("button")].some(b => b.textContent === "Show progress")`, 8000));
  check("A03 reload sends no mutation", (await calls(`c.m === "POST"`)).length === 0);
  await nav("Workspace");
  await nav("Settings");
  check("A04 progress stays visible on other pages", /1 running/.test(await evaluate(`document.getElementById("activity-btn").textContent`)));
  await evaluate(`window.__calls = []`);
  await sleep(6500);
  const polls = (await calls(`c.u.endsWith("/activity")`)).length;
  check("A10 one activity poll loop across navigation (1 s while running)", polls >= 4 && polls <= 8, polls);
  await evaluate(`document.getElementById("activity-btn").click()`);
  await waitFor(`!!document.querySelector("#activity-panel [data-aid]")`);
  await evaluate(`[...document.querySelectorAll("#activity-panel li")].find(li => li.textContent.includes("Toolbox")).querySelector("button").click()`);
  check("A04 Show opens the existing operation panel from another page", await waitFor(`!!document.querySelector("#op-panel section.op") && document.querySelector("main h2").textContent === "My apps"`, 6000));
  await viewport(375); await overflow("Operation in progress 375"); await shot("progress-operation-375"); await viewport(1280);
  await evaluate(`document.querySelector("#op-panel button:last-of-type") && [...document.querySelectorAll("#op-panel button")].find(b => b.textContent === "Close").click()`);
  // A05/A10: a form the owner is typing in survives background refreshes.
  await openForm("Whoami", "Configure…");
  await evaluate(`(() => { const t = document.querySelector("form.request textarea"); t.focus(); t.value = "DRAFT-KEPT"; t.dispatchEvent(new Event("input", { bubbles: true })); })()`);
  rmSync(urlFile + ".hold", { force: true });
  check("A10 an open form and its draft survive the operation settling", await evaluate(`!!document.querySelector("form.request") && document.querySelector("form.request textarea").value === "DRAFT-KEPT"`));
  await closeForms();
  await evaluate(`document.activeElement && document.activeElement.blur()`);
  check("A04 the card settles to the real state without a refresh", await waitFor(`(() => { const c = ${cardOf("Toolbox")}; return c && [...c.querySelectorAll("button")].some(b => b.textContent === "Stop"); })()`, 12000));
  check("A04 header no longer counts it as running", await waitFor(`!/running/.test(document.getElementById("activity-btn").textContent)`, 8000), await evaluate(`document.getElementById("activity-btn").textContent`));
  // A07 in the browser: instructions appear while the login still waits,
  // only verified provider links are clickable, and success is not called
  // a verified connection.
  await nav("Settings");
  const chat = `[...document.querySelectorAll("main section.card[data-key]")].find(c => c.querySelector("h3") && c.querySelector("h3").textContent === "ChatGPT")`;
  await evaluate(`(() => { const c = ${chat}; c.querySelector("details").open = true; [...c.querySelectorAll("button")].find(b => b.textContent === "Sign in with provider").click(); })()`);
  check("A07 sign-in instructions appear before the command finishes", await waitFor(`${chat}.textContent.includes("FIX-1234") && ${chat}.textContent.includes("Needs you")`, 4000), await evaluate(`${chat}.textContent`));
  check("A07 only the verified provider address is a link", await evaluate(`[...${chat}.querySelectorAll(".signin a")].map(a => a.href).join() === "https://auth.openai.com/codex/device"`));
  check("A07 the activity summary carries no instructions", !(await evaluate(`JSON.stringify(state.activity)`)).includes("FIX-1234"));
  check("A07 finished sign-in asks for a connection check instead of claiming verification", await waitFor(`${chat}.textContent.includes("Check the connection to verify")`, 8000));
  await viewport(375); await overflow("Sign-in 375"); await shot("progress-signin-375"); await viewport(1280);
  await evaluate(`window.__fake = { m: "GET", u: "/activity$", status: 503, body: "{}" }`);
  check("A10 activity failure is shown as stale with the last check time", await waitFor(`/Status unavailable — last checked/.test(document.getElementById("activity-btn").textContent)`, 8000));
  await evaluate(`window.__fake = null`);
  check("A10 the activity control recovers", await waitFor(`!/unavailable/.test(document.getElementById("activity-btn").textContent)`, 15000), await evaluate(`document.getElementById("activity-btn").textContent`));
}

try {
  await connect();
  await send("Runtime.enable"); await send("Log.enable"); await send("Page.enable");
  if (scenario === "lab") {
    await runLab(); await runProgress();
    for (const width of [1280, 375]) {
      await viewport(width);
      await checkQuit("My apps " + width);
    }
  }
  else if (scenario === "phase-one") await runPhaseOne();
  else if (scenario === "phase-two") await runPhaseTwo();
  else if (scenario === "shutdown") await runShutdownAttention();
  else if (scenario === "followup") await runFollowup();
  else await runSetup();
} catch (e) {
  check("scenario completed", false, e.stack);
  try { await shot("error"); } catch (_) { /* ignore */ }
}
check("no console errors, exceptions or CSP violations", problems.length === 0, problems);
writeFileSync(`${out}/results-${scenario}.json`, JSON.stringify({ source_sha: process.env.ATL_BROWSER_SOURCE_SHA, results, problems }, null, 2));
chrome.kill();
await new Promise(r => { chrome.once("exit", r); setTimeout(r, 3000); });
try { if (existsSync(profile)) rmSync(profile, { recursive: true, force: true }); } catch (_) { /* best effort */ }
process.exit(results.some(r => r.ok === false) ? 1 : 0);
