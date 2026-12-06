// Development-only browser check for the embedded UI (DEVEL.md: real browser,
// desktop and 375 px, console errors, CSP violations, horizontal overflow).
// No dependencies: drives headless Chrome over the DevTools protocol.
//
//   node scripts/ui-check.mjs <sign-in-url-file> <scenario> <out-dir>
//
// Scenarios run against the uifixture server (internal/atl/uifixture_test.go).
// Screenshots are fixture-backed illustrations, not live evidence.
import { spawn } from "node:child_process";
import { mkdirSync, readFileSync, writeFileSync, existsSync, rmSync } from "node:fs";
import { setTimeout as sleep } from "node:timers/promises";

const [urlFile, scenario, out] = process.argv.slice(2);
mkdirSync(out, { recursive: true });
const chromeBin = process.env.CHROME || "/usr/bin/google-chrome";
const port = 9300 + Math.floor(Math.random() * 500);
const profile = "/tmp/ui-check-profile-" + port;
const chrome = spawn(chromeBin, ["--headless=new", "--no-sandbox", "--disable-gpu", "--remote-debugging-port=" + port, "--user-data-dir=" + profile, "--no-first-run", "about:blank"], { stdio: "ignore" });

let ws, seq = 0;
const pending = new Map(), problems = [], results = [];
async function connect() {
  for (let i = 0; i < 50; i++) {
    try {
      const list = await (await fetch(`http://127.0.0.1:${port}/json/list`)).json();
      const page = list.find(t => t.type === "page");
      if (page) { ws = new WebSocket(page.webSocketDebuggerUrl); await new Promise(r => ws.addEventListener("open", r)); break; }
    } catch (_) { /* not ready */ }
    await sleep(200);
  }
  ws.addEventListener("message", ev => {
    const m = JSON.parse(ev.data);
    if (m.id && pending.has(m.id)) { const { res, rej } = pending.get(m.id); pending.delete(m.id); m.error ? rej(new Error(m.error.message)) : res(m.result); return; }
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

async function runLab() {
  for (const w of [1280, 375]) {
    await viewport(w);
    await signIn();
    const sfx = w === 1280 ? "desktop" : "375";
    await waitFor(`document.querySelectorAll("#app-list .card").length > 3`);
    await shot("apps-" + sfx);
    await overflow("My apps " + sfx);
    await nav("Discover");
    await waitFor(`document.querySelectorAll(".grid .card").length > 0`);
    await overflow("Discover " + sfx);
    await nav("Workspace");
    await waitFor(`!!document.querySelector("main h3")`);
    await shot("workspace-" + sfx);
    await overflow("Workspace " + sfx);
    await nav("Settings");
    await waitFor(`document.querySelectorAll("main section.card").length > 2`);
    await shot("settings-" + sfx);
    await overflow("Settings " + sfx);
    await nav("My apps");
  }
  await viewport(1280);
  // A13 app cards: primary actions per state.
  const cards = await evaluate(`[...document.querySelectorAll("[data-key]")].filter(c => c.querySelector("h3")).map(c => ({ name: c.querySelector("h3").textContent, badge: (c.querySelector(".badge")||{}).textContent,
    primary: [...c.querySelectorAll(":scope > .row button")].map(b => b.textContent), more: [...c.querySelectorAll("details .row button")].map(b => b.textContent) }))`);
  writeFileSync(`${out}/cards.json`, JSON.stringify(cards, null, 2));
  const card = n => cards.find(c => c.name === n) || { primary: [], more: [] };
  check("A13 ready web app: Open primary, Stop visible", card("Whoami").primary[0] === "Open" && card("Whoami").primary.includes("Stop"), card("Whoami"));
  check("A13 ready CLI app: Run primary", card("Toolbox").primary[0] === "Run", card("Toolbox"));
  check("A13 failed app: Repair primary", card("Broken").primary[0] === "Repair…", card("Broken"));
  check("A13 stopped app: Start primary", card("Stopper").primary[0] === "Start", card("Stopper"));
  check("A13 removed app in separate section with Delete retained data", await evaluate(`!!document.querySelector('#removed-list [data-key]') && document.querySelector('#removed-list').textContent.includes("Delete retained data")`));
  check("A13 shortcut labelled not managed", await evaluate(`[...document.querySelectorAll("[data-key]")].some(c => c.textContent.includes("Docs site") && c.textContent.includes("Not managed by ATL"))`));
  check("A13 Configure/Update/Remove in More for ready app", ["Configure…", "Repair…", "Update…", "Remove (keep data)…"].every(x => card("Whoami").more.includes(x)), card("Whoami"));
  check("A13 assessing app shows progress action", card("Chatty").primary.some(x => x.startsWith("Show progress")), card("Chatty"));
  // A13: no automatic run or launch while browsing.
  check("A13 no launch/run call on refresh", (await calls(`/launch|\\/run$/.test(c.u)`)).length === 0);
  // CLI Run explicit.
  await evaluate(`[...document.querySelectorAll("[data-key]")].find(c => c.querySelector("h3") && c.querySelector("h3").textContent==="Toolbox").querySelector(":scope > .row button").click()`);
  await waitFor(`document.body.textContent.includes("toolbox 1.2.0")`);
  check("A13 CLI Run executes verified command once on click", (await calls(`/\\/run$/.test(c.u)`)).length === 1);

  // A10/A07 approval view for the weak-probe plan.
  await click("Show progress");
  await waitFor(`!!document.querySelector(".approval")`);
  await evaluate(`document.querySelectorAll(".approval details").forEach(d => { if (d.dataset.k && d.dataset.k.startsWith("probe-")) d.open = true; })`);
  await shot("approval-desktop");
  await viewport(375); await overflow("Approval view 375"); await shot("approval-375"); await viewport(1280);
  const ap = await evaluate(text(".approval"));
  check("A10 approval shows goal, providers, unknown costs, destinations, retained data", ["I want to ask questions about my PDF files", "ChatGPT", "Estimated app charges", "Unknown", "huggingface.co:443", "Data kept on removal", "Inbox"].every(x => ap.includes(x)));
  check("A07 weak probe: absent body assertion shown beside expected answer", ap.includes("No body assertion") && ap.includes("The app answers that the bicycle is blue"));
  check("A10 unknowns need explicit acknowledgement", await evaluate(`(() => { const b=[...document.querySelectorAll(".approval button")].find(b=>b.textContent.startsWith("Approve")); return !!b && b.disabled; })()`));
  check("A11 Request changes action present (no revise checkbox)", await evaluate(`[...document.querySelectorAll(".op button")].some(b => b.textContent === "Request changes") && !document.querySelector(".op input[type=checkbox]:not([data-k=ack])")`));
  // Draft survives polling.
  await type(".op textarea", "Please check the answer text, not just the status");
  await sleep(3500);
  check("A12 unsent text survives polling", (await evaluate(`document.querySelector(".op textarea").value`)).startsWith("Please check"));
  await click("Request changes", ".msgbox");
  await waitFor(`(window.__calls||[]).some(c => /messages$/.test(c.u))`);
  const msg = (await calls(`/messages$/.test(c.u)`))[0];
  check("A11 Request changes sends revise: true", msg && JSON.parse(msg.b).revise === true, msg);
  await sleep(1500);
  await shot("approval-after-request-changes");

  // A08 maintenance prefill for Whoami (Configure).
  await evaluate(`window.__calls = []`);
  await evaluate(`(() => { const c=[...document.querySelectorAll("[data-key]")].find(c => c.querySelector("h3") && c.querySelector("h3").textContent==="Whoami"); c.querySelector("details").open = true; [...c.querySelectorAll("button")].find(b=>b.textContent==="Repair…").click(); })()`);
  await waitFor(`!!document.querySelector("form.request")`);
  await shot("repair-form");
  await viewport(375); await overflow("Repair form 375"); await viewport(1280);
  const rf = await evaluate(text("form.request"));
  check("A08 repair prefilled goal and saved check", rf.includes("Restore Whoami so its previously verified features work again.") && rf.includes("The page shows the word Hostname"));
  check("A08 privacy shown read-only", rf.includes("Privacy mode (unchanged)") && !(await evaluate(`!!document.querySelector("form.request input[type=checkbox][id]") && [...document.querySelectorAll("form.request label.check")].some(l => l.textContent.includes("Keep this app's processing"))`)));
  check("A08 current resource prechecked", await evaluate(`[...document.querySelectorAll("form.request label.check")].some(l => l.textContent.includes("Inbox") && l.textContent.includes("currently") && l.querySelector("input").checked)`));
  await click("Ask for a repair plan");
  await waitFor(`(window.__calls||[]).some(c => c.m === "POST" && /\\/operations$/.test(c.u))`);
  const rp = (await calls(`c.m === "POST" && /\\/operations$/.test(c.u)`))[0];
  const body = rp && JSON.parse(rp.b);
  check("A08 repair body: app_id, saved checks with null probes, stored privacy, exact limits", body && body.app_id && body.checks.length >= 1 && body.checks.every(c => c.http === null && c.cli === null && c.mandatory)
    && body.private === false && body.limits.memory_max_bytes === 268435456 && body.limits.download_max_bytes === null && body.limits.spend_max_micros === 0 && body.resource_ids.length === 1, body);
  await sleep(1200);
  await shot("repair-progress");

  // A05 install form, ordinary language.
  await nav("Discover");
  await waitFor(`document.querySelectorAll(".grid .card").length > 0`);
  const before = (await evaluate(`document.querySelectorAll(".grid .card").length`));
  await evaluate(`(() => { const s=document.querySelector('select[aria-label=Category]'); s.value="Local inference"; s.dispatchEvent(new Event("change")); })()`);
  await sleep(300);
  const after = await evaluate(`[...document.querySelectorAll(".grid .card .muted")].filter((m,i)=>i%3===0).map(m=>m.textContent)`);
  check("A04 category filter narrows catalogue without new LLM call", after.length > 0 && after.length < before && after.every(x => x === "Local inference") && (await calls(`/catalogue/.test(c.u)`)).length <= 2);
  await evaluate(installRecorder); await evaluate(`window.__calls = []`);
  await click("Assess any app");
  await waitFor(`!!document.querySelector("form.request")`);
  await shot("install-form");
  await click("Start assessment");
  check("A05 blank goal/fixture cannot submit", (await calls(`c.m==="POST"`)).length === 0 && (await evaluate(text("form.request .result"))).includes("Describe what you would like to do"));
  const inputs = `document.querySelectorAll("form.request input[type=text]")`;
  await evaluate(`(() => { const i=${inputs}; i[0].value="PdfChat"; i[0].dispatchEvent(new Event("input")); })()`);
  await type("form.request textarea", "I want to ask questions about my PDF files.");
  await evaluate(`(() => { const f=[...document.querySelectorAll("form.request .check-item input")]; f[0].value="Use a public sample PDF containing the words 'blue bicycle'"; f[1].value="The app answers that the bicycle is blue"; })()`);
  await click("Start assessment");
  await waitFor(`(window.__calls||[]).some(c => c.m === "POST" && /\\/operations$/.test(c.u))`);
  const ip = (await calls(`c.m === "POST" && /\\/operations$/.test(c.u)`))[0];
  const ib = ip && JSON.parse(ip.b);
  check("A05 request keeps concrete mandatory check; technical kind defaulted", ib && ib.checks.length === 1 && ib.checks[0].kind === "interactive" && ib.checks[0].mandatory && ib.checks[0].http === null && ib.checks[0].feature === "Requested task"
    && ib.goal.startsWith("I want") && ib.limits.duration_max_seconds === 1800 && ib.limits.spend_max_micros === 0 && ib.app_route_policy.route_id === null && ib.installer_route_id, ib);
  await sleep(1500);
  await shot("install-progress");

  // A19 idempotency: identical body after uncertain result reuses its key.
  await evaluate(`(async () => { state.idem = {}; const b = JSON.stringify({x:1}); window.__k1 = idemFor("t", b); window.__k2 = idemFor("t", b); window.__k3 = idemFor("t", JSON.stringify({x:2})); })()`);
  check("A19 identical body reuses key; changed body gets fresh key", await evaluate(`window.__k1 === window.__k2 && window.__k1 !== window.__k3`));

  // A15 transfer.
  await nav("Workspace");
  await waitFor(`!!document.querySelector(".files")`);
  await evaluate(`window.__calls = []`);
  const selects = `[...document.querySelectorAll("main select")].filter(s => s.closest("section") && s.closest("section").textContent.includes("Copy files"))`;
  await evaluate(`(() => { const s=${selects}; s[0].value = s[0].options[1].value; s[0].dispatchEvent(new Event("change")); })()`);
  await waitFor(`document.querySelectorAll(".files input").length > 0`);
  check("A15 source listing automatic", (await calls(`/files$/.test(c.u)`)).length === 1);
  await evaluate(`(() => { const s=${selects}; s[1].value = s[1].options[2].value; s[1].dispatchEvent(new Event("change")); document.querySelector(".files input").click(); })()`);
  await sleep(300);
  check("A15 selection alone sends no preview", (await calls(`/preview$/.test(c.u)`)).length === 0);
  await click("Preview copy");
  await waitFor(`[...document.querySelectorAll("button")].some(b => b.textContent === "Copy")`);
  await shot("transfer-preview");
  await viewport(375); await overflow("Transfer preview 375"); await viewport(1280);
  await evaluate(`document.querySelectorAll(".files input")[1].click()`);
  await sleep(200);
  check("A15 selection change discards reviewed preview", !(await evaluate(`[...document.querySelectorAll("button")].some(b => b.textContent === "Copy")`)));
  await click("Preview copy");
  await waitFor(`[...document.querySelectorAll("button")].some(b => b.textContent === "Copy")`);
  await click("Copy");
  await waitFor(`document.body.textContent.includes("Copied.")`);
  check("A15 copy confirmed with preview id and digest", (await calls(`/confirm$/.test(c.u)`)).length === 1);
  check("A14 access matrix uses app names and Change access", await evaluate(`document.body.textContent.includes("Change access") && document.querySelector("table th") !== null`));

  // A02 guided provider: Claude experimental, explicit enable kept separate.
  await nav("Settings");
  await waitFor(`document.querySelectorAll("main section.card").length > 2`);
  await click("Claude");
  await waitFor(`document.body.textContent.includes("Connect Claude")`);
  await shot("provider-connect");
  check("A03 OpenRouter card shows missing cap warning", (await evaluate(`document.body.textContent`)).includes("No provider-enforced spending cap"));
  await evaluate(`(() => { const c=[...document.querySelectorAll("[data-key]")].find(c => c.textContent.includes("OpenRouter")); [...c.querySelectorAll("button")].find(b=>b.textContent==="Continue setup").click(); })()`);
  await sleep(300);
  check("A03 OpenRouter test needs cap first and explicit paid consent", await evaluate(`(() => { const b=[...document.querySelectorAll(".guided button")].find(b=>b.textContent.startsWith("Allow the installation")); return !!b && b.disabled; })()`));
  await shot("provider-openrouter-setup");
  await runProviders();
}

// A02: guided ChatGPT setup with real endpoints and fixture connection outcomes.
async function connectChatGPT(model) {
  await nav("Settings");
  await waitFor(`document.querySelectorAll("main section.card").length > 2`);
  await evaluate(`window.__calls = []`);
  await evaluate(`[...document.querySelectorAll(".choices button")].find(b => b.textContent.startsWith("ChatGPT")).click()`);
  await sleep(200);
  await type(".choices + div input[type=text]", model);
}
async function allowAndTest() {
  await click("I've completed sign-in", ".guided");
  await click("Allow the installation assistant", ".guided");
  await waitFor(`/Done:|Stopped:/.test(document.querySelector(".guided").textContent)`, 15000);
}
async function runProviders() {
  // Test returns normally but fails (HTTP 200 with a failed connection).
  await connectChatGPT("gpt-broken");
  await click("Add ChatGPT");
  await waitFor(`!!document.querySelector(".guided")`);
  await click("Sign in with", ".guided");
  await waitFor(`document.querySelector(".guided").textContent.includes("ABCD-1234")`);
  check("A02 sign-in shows provider instructions and waits for explicit continue", (await calls(`/consumers$|check$/.test(c.u)`)).length === 0);
  await allowAndTest();
  await shot("provider-failed-test");
  let order = (await calls(`c.m === "POST"`)).map(c => c.u.replace(/.*\/routes\/[^/]+/, ""));
  check("A02 failed test: consumer then check, never enable", order.includes("/consumers") && order.includes("/check") && !order.includes("/enable") && (await evaluate(text(".guided"))).includes("Stopped"), order);
  // Needs sign-in.
  await connectChatGPT("gpt-signin");
  await click("Add ChatGPT");
  await waitFor(`!!document.querySelector(".guided")`);
  await allowAndTest();
  order = (await calls(`c.m === "POST"`)).map(c => c.u.replace(/.*\/routes\/[^/]+/, ""));
  check("A02 needs sign-in: not enabled, real state shown", !order.includes("/enable") && (await evaluate(text(".guided"))).includes("Needs sign-in"), order);
  // Lost creation response: resume the persisted route without another create.
  await connectChatGPT("gpt-5b");
  await evaluate(`window.__lose = { m: "POST", u: "/routes$" }`);
  await click("Add ChatGPT");
  await waitFor(`document.body.textContent.includes("could not confirm whether the provider was added")`);
  await shot("provider-lost-response");
  await viewport(375); await overflow("Provider recovery 375"); await viewport(1280);
  check("A02 lost response offers persisted route; Add stays disabled", await evaluate(`document.querySelectorAll("input[name=resume]").length === 1 && [...document.querySelectorAll("button")].find(b => b.textContent === "Add ChatGPT").disabled`));
  await evaluate(`document.querySelector("input[name=resume]").click()`);
  await click("Resume setup of the selected provider");
  await waitFor(`!!document.querySelector(".guided")`);
  await allowAndTest();
  order = (await calls(`c.m === "POST"`)).map(c => c.u.replace(/.*\/routes\/[^/]+/, ""));
  const creates = (await calls(`c.m === "POST" && /[/]routes$/.test(c.u)`)).length;
  check("A02 resumed without second create; check before enable; enabled after verified", creates === 1 && order.indexOf("/consumers") < order.indexOf("/check") && order.indexOf("/check") < order.indexOf("/enable") && (await evaluate(text(".guided"))).includes("turned on"), { creates, order });
  await shot("provider-verified");
  // A18: advanced settings sections stay reachable.
  const adv = await evaluate(`[...document.querySelectorAll("main details > summary")].map(s => s.textContent)`);
  check("A18 policy, diagnostics and qualification reachable under Advanced", ["Advanced: policy and research", "Advanced: diagnostics", "Advanced: qualification"].every(x => adv.includes(x)), adv);
  await evaluate(`[...document.querySelectorAll("main details")].forEach(d => d.open = true)`);
  check("A18 diagnostics export and qualification run present", await evaluate(`[...document.querySelectorAll("button")].some(b => b.textContent === "Export redacted diagnostics") && [...document.querySelectorAll("button")].some(b => b.textContent === "Collect evidence")`));
  // A12: Stop, then the card refreshes from actual server state.
  await nav("My apps");
  await waitFor(`document.querySelectorAll("#app-list .card").length > 3`);
  await evaluate(`window.__calls = []`);
  const cardSel = n => `[...document.querySelectorAll("#app-list [data-key]")].find(c => c.querySelector("h3") && c.querySelector("h3").textContent === ${JSON.stringify(n)})`;
  await evaluate(`[...${cardSel("Whoami")}.querySelectorAll(":scope > .row button")].find(b => b.textContent === "Stop").click()`);
  const stopped = await waitFor(`(${cardSel("Whoami")}.querySelector(":scope > .row button")||{}).textContent === "Start"`, 15000);
  const lc = (await calls(`/lifecycle$/.test(c.u)`))[0];
  check("A12 Stop uses lifecycle with an idempotency key; card refreshes to Start from server state", stopped && lc && lc.h["Idempotency-Key"], lc);
  // A16: delete retained data shows the exact preview before anything is deleted.
  await evaluate(`window.__calls = []`);
  await evaluate(`document.querySelector("#removed-list [data-key] .row button").click()`);
  await waitFor(`document.getElementById("dialog").open`);
  check("A16 delete data: preview only, exact volumes listed, no confirm yet", (await calls(`/delete-data\\/confirm/.test(c.u)`)).length === 0 && (await calls(`/delete-data\\/preview/.test(c.u)`)).length === 1 && (await evaluate(text("#dialog"))).includes("These exact volumes"));
  await shot("delete-data-preview");
  await evaluate(`document.getElementById("dialog").close()`);
  // A17: personal assistant needs an explicit provider choice and consent.
  await evaluate(`window.__calls = []`);
  await click("Add personal assistant");
  await waitFor(`document.getElementById("dialog").open`);
  const btn = `[...document.querySelectorAll("#dialog-actions button")][0]`;
  check("A17 create disabled until a provider is chosen", await evaluate(`${btn}.disabled`));
  await evaluate(`(() => { const s=document.querySelector("#dialog select"); s.value = s.options[1].value; s.dispatchEvent(new Event("change")); })()`);
  check("A17 combined action names the provider; nothing sent before consent", (await evaluate(`${btn}.textContent`)).startsWith("Allow this personal assistant to use") && (await calls(`c.m === "POST"`)).length === 0, await evaluate(`${btn}.textContent`));
  await shot("personal-dialog");
  await evaluate(`document.getElementById("dialog").close()`);
  await runAuditFixes();
}

// ADP FIX AUDIT (PR #3 audit B1, B2, M1–M4): negative cases through the real UI paths.
const cardOf = n => `[...document.querySelectorAll("#app-list [data-key]")].find(c => c.querySelector("h3") && c.querySelector("h3").textContent === ${JSON.stringify(n)})`;
async function openAction(app, labels) {
  const got = await evaluate(`(() => { const c = ${cardOf(app)}; if (!c) return ""; c.querySelector("details").open = true;
    for (const l of ${JSON.stringify(labels)}) { const b = [...c.querySelectorAll("button")].find(b => b.textContent === l); if (b) { b.click(); return l; } } return ""; })()`);
  if (!got) throw new Error("no action " + labels + " on " + app);
  await waitFor(`!!document.querySelector("form.request") || !!document.querySelector(".request .status.bad")`);
  await sleep(300);
  return got;
}
const closeForms = () => evaluate(`document.querySelectorAll(".request.card").forEach(x => x.remove())`);
const formText = () => evaluate(`(document.querySelector(".request.card")||{}).textContent||""`);
async function runAuditFixes() {
  await nav("My apps");
  await waitFor(`document.querySelectorAll("#app-list .card").length > 3`);
  // M3: grants read — malformed success, unexpected shape and HTTP error never become "no access".
  for (const [label, fake] of [["malformed JSON", { status: 200, body: "{not json" }], ["object instead of list", { status: 200, body: '{"x":1}' }], ["HTTP 500", { status: 500, body: '{"code":"internal","reason":"boom"}' }]]) {
    await closeForms();
    await evaluate(`window.__fake = ${JSON.stringify(Object.assign({ m: "GET", u: "/grants\\?" }, fake))}`);
    await openAction("Toolbox", ["Configure…"]);
    await evaluate(`window.__fake = null`);
    await type("form.request textarea", "Add a help command");
    await evaluate(`window.__calls = []`);
    await evaluate(`document.querySelector("form.request button[type=submit]").click()`);
    await sleep(300);
    const t = await formText();
    check("M3 grants " + label + ": fallback shown and submission blocked", t.includes("Current access could not be read") && t.includes("current access is unknown") && (await calls(`c.m === "POST"`)).length === 0, t.slice(0, 300));
  }
  await closeForms();
  await openAction("Toolbox", ["Configure…"]);
  check("M3 valid empty or real grant list is not treated as an error", !(await formText()).includes("Current access could not be read"));
  // M2b: a delayed success after the form was closed does not error or navigate.
  await type("form.request textarea", "Add a help command");
  await evaluate(`window.__calls = []; window.__fake = { m: "POST", u: "/operations$", delay: 1500, once: true }`);
  await evaluate(`document.querySelector("form.request button[type=submit]").click()`);
  await sleep(100);
  await closeForms();
  await sleep(2500);
  const shown = await waitFor(`(document.getElementById("op-panel")||{}).textContent.includes("Configure Toolbox")`, 4000);
  check("M2 delayed success after the form was closed: operation shown, no client error, still on My apps", shown && (await calls(`c.m === "POST" && /operations$/.test(c.u)`)).length === 1
    && (await evaluate(`document.querySelector("main h2").textContent`)) === "My apps" && problems.length === 0, problems);
  // M2a: a delayed success after navigating away never pulls the owner back.
  await nav("Discover");
  await waitFor(`document.querySelectorAll(".grid .card").length > 0`);
  await click("Assess any app");
  await waitFor(`!!document.querySelector("form.request")`);
  await evaluate(`(() => { const i = document.querySelectorAll("form.request input[type=text]"); i[0].value = "LateApp";
    const f = [...document.querySelectorAll("form.request .check-item input")]; f[0].value = "Open the app's main page"; f[1].value = "The main page loads";
    const sel = [...document.querySelectorAll("form.request select")][0]; sel.value = [...sel.options].find(o => o.value && !o.disabled).value; sel.dispatchEvent(new Event("change")); })()`);
  await type("form.request textarea", "I want to try a late app");
  await evaluate(`window.__calls = []; window.__fake = { m: "POST", u: "/operations$", delay: 1500, once: true }`);
  await evaluate(`document.querySelector("form.request button[type=submit]").click()`);
  await sleep(100);
  await nav("Settings");
  await sleep(2500);
  check("M2 delayed success after navigation: owner stays on Settings", (await calls(`c.m === "POST" && /operations$/.test(c.u)`)).length === 1 && (await evaluate(`document.querySelector("main h2").textContent`)) === "Settings" && problems.length === 0, problems);
  // M4: Refresh list recovers from a failed listing and discards a reviewed preview.
  await nav("Workspace");
  await waitFor(`!!document.querySelector(".files")`);
  const sel = `[...document.querySelectorAll("main select")].filter(s => s.closest("section") && s.closest("section").textContent.includes("Copy files"))`;
  await evaluate(`window.__fake = { m: "GET", u: "/files$", status: 500, body: '{"code":"internal","reason":"listing failed"}', once: true }`);
  await evaluate(`(() => { const s=${sel}; s[0].value = s[0].options[1].value; s[0].dispatchEvent(new Event("change")); })()`);
  await waitFor(`document.querySelector(".files").textContent.includes("Could not list files")`);
  let listed = false;
  try { await click("Refresh list"); listed = await waitFor(`document.querySelectorAll(".files input").length > 0`); } catch (e) { listed = false; }
  check("M4 Refresh list recovers after a failed listing", listed);
  if (!listed) { await evaluate(`(() => { const s=${sel}; s[0].value = ""; s[0].dispatchEvent(new Event("change")); s[0].value = s[0].options[1].value; s[0].dispatchEvent(new Event("change")); })()`); await waitFor(`document.querySelectorAll(".files input").length > 0`); }
  await evaluate(`(() => { const s=${sel}; s[1].value = s[1].options[2].value; s[1].dispatchEvent(new Event("change")); document.querySelector(".files input").click(); })()`);
  await click("Preview copy");
  await waitFor(`[...document.querySelectorAll("button")].some(b => b.textContent === "Copy")`);
  let discarded = false;
  try { await click("Refresh list"); await sleep(500); discarded = !(await evaluate(`[...document.querySelectorAll("button")].some(b => b.textContent === "Copy")`)); } catch (e) { discarded = false; }
  check("M4 Refresh list discards the reviewed preview", discarded);
  // B2: maintenance never substitutes a different installation assistant.
  await evaluate(`(async () => { const rs = await (await fetch("/api/v1/routes")).json(); const id = rs.find(r => r.model === "gpt-5").id;
    await fetch("/api/v1/routes/" + id + "/disable", { method: "POST", headers: { "X-CSRF-Token": state.csrf, "Content-Type": "application/json" } }); })()`);
  await nav("My apps");
  await waitFor(`document.querySelectorAll("#app-list .card").length > 3`);
  const eligible = await evaluate(`state.routes.filter(installerEligible).map(r => r.model)`);
  await closeForms();
  await openAction("Whoami", ["Repair…", "Configure…"]);
  const instVal = await evaluate(`[...document.querySelectorAll("form.request select")][0].value`);
  check("B2 prior installer off and exactly one other eligible: nothing preselected, warning shown", eligible.length === 1 && instVal === "" && (await formText()).includes("no longer available for the installation assistant"), { eligible, instVal });
  await type("form.request textarea", "Restore Whoami");
  await evaluate(`window.__calls = []`);
  await evaluate(`document.querySelector("form.request button[type=submit]").click()`);
  await sleep(300);
  check("B2 submission blocked until a provider is chosen", (await calls(`c.m === "POST"`)).length === 0 && (await formText()).includes("Choose the provider for the installation assistant"));
  const chosen = await evaluate(`(() => { const s = [...document.querySelectorAll("form.request select")][0]; s.value = [...s.options].find(o => o.value && !o.disabled).value; s.dispatchEvent(new Event("change")); return s.value; })()`);
  await evaluate(`document.querySelector("form.request button[type=submit]").click()`);
  await waitFor(`(window.__calls||[]).some(c => c.m === "POST" && /operations$/.test(c.u))`);
  const bb = JSON.parse((await calls(`c.m === "POST" && /operations$/.test(c.u)`))[0].b);
  check("B2 submitted body carries only the owner's explicit choice", bb.installer_route_id === chosen, { chosen, sent: bb.installer_route_id });
  await closeForms();
  // B1: the secondary Check connection asks for paid-test consent first.
  await nav("Settings");
  await waitFor(`document.querySelectorAll("main section.card").length > 2`);
  await evaluate(`window.__calls = []`);
  const orCard = `[...document.querySelectorAll("main [data-key]")].find(c => c.textContent.includes("Model: example/model"))`;
  await evaluate(`(() => { const c = ${orCard}; c.querySelector("details:last-of-type").open = true; [...c.querySelectorAll("button")].find(b => b.textContent === "Check connection").click(); })()`);
  await sleep(300);
  const consentText = await evaluate(`(${orCard}.querySelector(".consent")||{}).textContent||""`);
  check("B1 secondary Check connection sends nothing before consent; shows route and cap", (await calls(`/check$/.test(c.u)`)).length === 0 && consentText.includes("OpenRouter (example/model)") && consentText.includes("No provider-enforced spending cap"), consentText);
  check("B1 paid test button disabled until acknowledged", await evaluate(`[...${orCard}.querySelectorAll(".consent button")].find(b => b.textContent === "Run the paid test").disabled`));
  await shot("audit-b1-consent");
  await evaluate(`(() => { const c = ${orCard}; c.querySelector(".consent input[type=checkbox]").click(); [...c.querySelectorAll(".consent button")].find(b => b.textContent === "Run the paid test").click(); })()`);
  await waitFor(`(window.__calls||[]).some(c => /check$/.test(c.u))`);
  check("B1 confirmed consent sends exactly one check", (await calls(`/check$/.test(c.u)`)).length === 1);
  await sleep(1000);
  // M1: check passes, enable fails; Continue setup offers explicit activation.
  await nav("Settings");
  await waitFor(`document.querySelectorAll("main section.card").length > 2`);
  await connectChatGPT("gpt-6");
  await click("Add ChatGPT");
  await waitFor(`!!document.querySelector(".guided")`);
  await evaluate(`window.__fake = { m: "POST", u: "/enable$", status: 500, body: '{"code":"internal","reason":"enable failed (simulated)"}', once: true }`);
  await allowAndTest();
  check("M1 failed enable reported after a passing test", (await evaluate(text(".guided"))).includes("Stopped"));
  await nav("Settings");
  await waitFor(`document.querySelectorAll("main section.card").length > 2`);
  const g6 = `[...document.querySelectorAll("main [data-key]")].find(c => c.textContent.includes("Model: gpt-6"))`;
  await evaluate(`[...${g6}.querySelectorAll("button")].find(b => b.textContent === "Continue setup").click()`);
  await sleep(300);
  const hasOn = await evaluate(`[...${g6}.querySelectorAll(".guided button")].some(b => b.textContent.startsWith("Turn on"))`);
  await shot("audit-m1-continue");
  check("M1 Continue setup offers explicit Turn on for a verified, approved, inactive route", hasOn);
  await evaluate(`window.__calls = []; [...${g6}.querySelectorAll(".guided button")].find(b => b.textContent.startsWith("Turn on")).click()`);
  await waitFor(`${g6}.querySelector(".guided") && [...${g6}.querySelectorAll(".guided button")].some(b => b.textContent === "Finish")`);
  check("M1 Turn on enables the route", (await calls(`/enable$/.test(c.u)`)).length === 1 && (await evaluate(`${g6}.querySelector(".guided").textContent`)).includes("Finish"));
  await viewport(375); await overflow("Settings after audit fixes 375"); await viewport(1280);
}

async function runSetup() {
  for (const w of [1280, 375]) {
    await viewport(w);
    await signIn();
    await waitFor(`document.body.textContent.includes("Set up AI Trial Lab")`);
    await sleep(500);
    const sfx = w === 1280 ? "desktop" : "375";
    check("A01 opening setup sends no plan POST (" + sfx + ")", (await calls(`/bootstrap\\/plan/.test(c.u)`)).length === 0);
    await shot(scenario + "-" + sfx);
    await overflow("Setup " + sfx);
    if (scenario === "setup") {
      await click("Review required download");
      await waitFor(`!!document.querySelector(".result .status")`);
      await sleep(1500);
      check("A01 explicit click sends one plan POST", (await calls(`/bootstrap\\/plan/.test(c.u)`)).length === 1);
      await shot("setup-after-click-" + sfx);
      await overflow("Setup after failed plan " + sfx);
    } else {
      check("A01 stored plan shown; approve disabled until acknowledgement", await evaluate(`(() => { const b=[...document.querySelectorAll("button")].find(b=>b.textContent.startsWith("Approve download")); return !!b && b.disabled; })()`));
      await evaluate(`document.querySelector(".card .card input[type=checkbox]").click()`);
      check("A01 acknowledgement enables approve", await evaluate(`!([...document.querySelectorAll("button")].find(b=>b.textContent.startsWith("Approve download")).disabled)`));
    }
  }
}

try {
  await connect();
  await send("Runtime.enable"); await send("Log.enable"); await send("Page.enable");
  if (scenario === "lab") await runLab(); else await runSetup();
} catch (e) {
  check("scenario completed", false, e.stack);
  try { await shot("error"); } catch (_) { /* ignore */ }
}
check("no console errors, exceptions or CSP violations", problems.length === 0, problems);
writeFileSync(`${out}/results-${scenario}.json`, JSON.stringify({ results, problems }, null, 2));
chrome.kill();
await new Promise(r => { chrome.once("exit", r); setTimeout(r, 3000); });
try { if (existsSync(profile)) rmSync(profile, { recursive: true, force: true }); } catch (_) { /* best effort */ }
process.exit(results.some(r => r.ok === false) ? 1 : 0);
