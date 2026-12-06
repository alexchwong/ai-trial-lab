// AI Trial Lab UI. No framework, no build step. All content is inserted as
// text nodes (never innerHTML), so app- or model-supplied text cannot run.
// The UI only presents server state and calls existing endpoints; the
// server remains the authority for every validation and permission.
"use strict";

const state = {
  csrf: "", page: "", gen: 0, timers: {}, routes: [], resources: [], apps: [], policy: null,
  openOp: null, opSig: "", opState: "", drafts: {}, ack: {}, idem: {}, pending: null, discover: null,
};

// ---------- DOM helpers ----------
function el(tag, attrs, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "class") e.className = v;
    else if (k.startsWith("on")) e.addEventListener(k.slice(2), v);
    else if (v === true) e.setAttribute(k, "");
    else e.setAttribute(k, String(v));
  }
  for (const k of kids.flat(Infinity)) {
    if (k === null || k === undefined || k === false) continue;
    e.append(k instanceof Node ? k : document.createTextNode(String(k)));
  }
  return e;
}
const main = () => document.getElementById("main");
function announce(msg) { document.getElementById("live").textContent = msg; }
function status(msg, kind) { return el("div", { class: "status " + (kind || ""), role: kind === "bad" ? "alert" : null }, msg); }
function badge(text, kind) { return el("span", { class: "badge " + (kind || "") }, text); }
function details(summary, key, open, ...kids) { return el("details", { "data-k": key || null, open: !!open }, el("summary", {}, summary), ...kids); }
function kv(pairs) { return el("dl", { class: "kv" }, pairs.filter(Boolean).map(([k, v]) => [el("dt", {}, k), el("dd", {}, v)])); }
function bytes(n) {
  if (n === null || n === undefined) return "Unknown";
  const u = ["B", "KB", "MB", "GB", "TB"]; let i = 0; let x = Number(n);
  while (x >= 1000 && i < u.length - 1) { x /= 1000; i++; }
  return x.toFixed(i ? 1 : 0) + " " + u[i];
}
// Exact money display: integer micros, no rounding, at least two decimals.
function money(n, cur) {
  if (n === null || n === undefined) return "Unknown";
  const s = String(Math.abs(n)).padStart(7, "0");
  let frac = s.slice(-6).replace(/0+$/, "");
  if (frac.length < 2) frac = frac.padEnd(2, "0");
  return (n < 0 ? "-" : "") + s.slice(0, -6) + "." + frac + " " + (cur || "USD");
}
// Exact decimal → integer micros; null when not representable.
function toMicros(str) {
  const m = /^\s*(\d{1,9})(?:\.(\d{0,6}))?\s*$/.exec(String(str));
  if (!m) return null;
  return Number(m[1]) * 1000000 + Number((m[2] || "").padEnd(6, "0"));
}
function field(label, input, hint) {
  const id = "f" + Math.random().toString(36).slice(2);
  input.id = id;
  const h = hint ? el("div", { class: "muted", id: id + "-h" }, hint) : null;
  if (h) input.setAttribute("aria-describedby", id + "-h");
  return el("div", { class: "field" }, el("label", { for: id }, label), input, h);
}
function newKey() { return crypto.randomUUID ? crypto.randomUUID() : String(Date.now()) + Math.random(); }
// Idempotency: an identical body retried after an uncertain result reuses
// its key; any changed body, or a new operation after success, gets a new one.
function idemFor(scope, body) {
  const p = state.idem[scope];
  if (p && p.body === body) return p.key;
  state.idem[scope] = { body, key: newKey() };
  return state.idem[scope].key;
}
function timer(name, fn, ms) { clearTimeout(state.timers[name]); state.timers[name] = setTimeout(fn, ms); }
function stopTimers() { for (const k of Object.keys(state.timers)) clearTimeout(state.timers[k]); state.timers = {}; }
const current = gen => gen === state.gen;

// ---------- API ----------
async function api(method, path, body, extraHeaders, raw) {
  const h = { "Accept": "application/json" };
  if (method !== "GET") { h["Content-Type"] = "application/json"; h["X-CSRF-Token"] = state.csrf; }
  Object.assign(h, extraHeaders || {});
  let r;
  try {
    r = await fetch("/api/v1" + path, { method, headers: h, body: raw !== undefined ? raw : (body === undefined ? undefined : JSON.stringify(body)), credentials: "same-origin" });
  } catch (err) {
    const e = new Error("ATL did not answer (" + err.message + ")");
    e.uncertain = true;
    throw e;
  }
  let data = null, unreadable = false;
  try { data = await r.json(); } catch (_) { data = null; unreadable = true; }
  if (r.ok && unreadable) {
    // A success status with an unreadable body: the effect, if any, is unknown.
    const e = new Error("ATL sent an unreadable response");
    e.uncertain = true; e.status = r.status;
    throw e;
  }
  if (!r.ok) {
    const e = new Error((data && data.reason) || ("HTTP " + r.status));
    e.code = data && data.code; e.op = data && data.operation_id; e.status = r.status;
    e.uncertain = r.status >= 500;
    throw e;
  }
  return data;
}
// The server always sends lists as arrays (empty as []); anything else is malformed.
async function apiList(path) {
  const x = await api("GET", path);
  if (!Array.isArray(x)) throw new Error("ATL sent an unexpected response for " + path.split("?")[0]);
  return x;
}
function normRoute(r) { r.consumers = r.consumers || []; r.evidence = r.evidence || []; return r; }
async function getRoutes() { return (await apiList("/routes")).map(normRoute); }

// Runs fn with its button disabled, shows progress and the actual outcome.
async function act(target, fn, okMsg, btn) {
  if (btn && btn.disabled) return null;
  const slot = target.querySelector(":scope > .result") || target.appendChild(el("div", { class: "result", "aria-live": "polite" }));
  slot.replaceChildren(status("Working…"));
  if (btn) { btn.disabled = true; btn.setAttribute("aria-busy", "true"); }
  try {
    const r = await fn();
    slot.replaceChildren(okMsg ? status(okMsg, "ok") : "");
    if (okMsg) announce(okMsg);
    return r;
  } catch (e) {
    slot.replaceChildren(status(e.message + (e.op ? " (operation " + e.op + ")" : ""), "bad"));
    announce("Error: " + e.message);
    return null;
  } finally {
    if (btn) { btn.disabled = false; btn.removeAttribute("aria-busy"); }
  }
}

// ---------- dialog ----------
function dialog(title, content, actions) {
  const d = document.getElementById("dialog");
  const opener = document.activeElement;
  document.getElementById("dialog-title").textContent = title;
  document.getElementById("dialog-content").replaceChildren(...[].concat(content));
  const bar = document.getElementById("dialog-actions");
  bar.replaceChildren();
  for (const a of actions) {
    const b = el("button", { type: "button", class: a.kind || "" }, a.label);
    if (a.init) a.init(b);
    b.addEventListener("click", async () => {
      if (b.disabled) return;
      if (a.run) { b.disabled = true; let keep; try { keep = await a.run(); } finally { b.disabled = false; if (a.init) a.init(b); } if (keep === true) return; }
      d.close();
    });
    bar.append(b);
  }
  bar.append(el("button", { type: "button", onclick: () => d.close() }, "Close"));
  d.addEventListener("close", () => { if (opener && opener.focus) opener.focus(); }, { once: true });
  d.showModal();
}

// ---------- vocabulary ----------
const PROVIDER = { chatgpt_subscription: "ChatGPT", claude_subscription: "Claude", openrouter: "OpenRouter", local: "Local model" };
const routeName = r => r.label || PROVIDER[r.kind] || r.kind;
const routeById = id => state.routes.find(r => r.id === id);
const installerEligible = r => r.enabled && r.connection === "verified" && (r.consumers || []).includes("installer");
const CONNECTION = { verified: "Connection works", failed: "Connection failed", needs_sign_in: "Needs sign-in", not_checked: "Not tested yet" };
const ACTION = { install: "Install", configure: "Configure", repair: "Repair", update: "Update", start: "Start", stop: "Stop", remove_keep_data: "Remove" };
const APP_STATE = { ready: ["Ready", "ok"], registered: ["Registered", "ok"], failed: ["Failed", "bad"], suspended: ["Suspended", "bad"], stopped: ["Stopped", "warn"],
  removed: ["Removed (data kept)", ""], assessing: ["Being assessed", ""], installing: ["Installing", ""], assessed: ["Assessed: not installed", "warn"], pending: ["Pending", ""] };
const ACTIVE = s => ["researching", "awaiting_approval", "applying", "verifying", "interrupted"].includes(s);
const TERMINAL = s => ["succeeded", "failed", "blocked", "cancelled"].includes(s);
function opStateText(op) {
  const s = op.state, c = op.current_step;
  switch (s) {
    case "researching": return c === "awaiting_owner" ? "Waiting for your reply" : c === "awaiting_release" ? "Waiting for you to review outbound text" : c === "revising" ? "Preparing a revised plan" : "Researching";
    case "awaiting_approval": return "Waiting for your approval";
    case "applying": return c === "paused_for_revision" ? "Paused for your requested changes" : "Installing";
    case "verifying": return c === "awaiting_owner_observation" ? "Waiting for your observation" : "Checking that it works";
    case "succeeded": return "Completed";
    case "failed": return "Failed";
    case "blocked": return "Blocked";
    case "cancelled": return "Cancelled";
    case "interrupted": return "Interrupted: your decision is needed";
  }
  return s;
}
const opKind = s => ({ succeeded: "ok", failed: "bad", blocked: "warn", interrupted: "warn", awaiting_approval: "warn" }[s] || "");
const MODE = { read: "Can read", read_write: "Can read and change", none: "No access", unknown: "Unknown", use: "Can use", connect: "Can connect", inject: "Receives credential", publish: "Published" };
const SENSITIVITY = {
  normal: "Normal: apps you choose can use it, including apps that can reach the internet or a cloud AI provider.",
  private: "Private: ATL never gives it to an app that can reach the internet or a cloud AI provider; share a reviewed copy instead.",
  public: "Public: a label for material you are content to share. ATL applies the same access rules as Normal.",
};

// ---------- navigation ----------
function go(page) {
  state.page = page; state.gen++;
  stopTimers();
  for (const b of document.querySelectorAll("nav button")) b.setAttribute("aria-current", b.dataset.page === page ? "page" : "false");
  ({ apps: pageApps, discover: pageDiscover, workspace: pageWorkspace, settings: pageSettings })[page]();
  main().focus();
}

async function boot() {
  try {
    const s = await api("GET", "/session");
    state.csrf = s.csrf;
    document.getElementById("version").textContent = "v" + s.version + " · " + s.platform;
  } catch (e) {
    main().replaceChildren(status("Not signed in. Double-click Start AI Trial Lab to open the lab.", "bad"));
    return;
  }
  for (const b of document.querySelectorAll("nav button")) b.addEventListener("click", () => go(b.dataset.page));
  const bs = await api("GET", "/bootstrap").catch(() => null);
  if (bs && bs.bootstrap.state === "ready") { go("apps"); return; }
  pageSetup(bs);
}

// ---------- first launch ----------
// Opening or refreshing this page only reads status. Preparing the plan and
// approving the download are separate explicit actions.
function pageSetup(bs) {
  state.page = "setup";
  const gen = ++state.gen;
  stopTimers();
  for (const b of document.querySelectorAll("nav button")) b.setAttribute("aria-current", "false");
  const m = main();
  const box = el("section", { class: "card" });
  m.replaceChildren(el("h2", {}, "Set up AI Trial Lab"), box);
  const reload = async () => { const b = await api("GET", "/bootstrap").catch(() => null); if (current(gen)) pageSetup(b); };
  if (!bs) { box.append(status("Could not read the setup status.", "bad"), el("button", { type: "button", onclick: reload }, "Try again")); return; }
  const st = bs.bootstrap || {};
  if (st.state === "ready") { go("apps"); return; }
  const eng = bs.engine || {};
  const engineOK = eng.reachable && eng.local;
  box.append(el("h3", {}, "Container engine"),
    engineOK ? status("Docker Engine " + eng.server_version + " is ready on this computer.", "ok")
      : eng.reachable ? status("Docker Engine is reachable but not on this computer. A remote engine is not supported.", "bad")
        : status("Docker Engine is not reachable. Start Docker, then reload this page." + ((eng.problems || []).length ? " (" + eng.problems.join("; ") + ")" : ""), "bad"));
  box.append(el("h3", {}, "Installation assistant"),
    el("p", {}, "ATL downloads OpenClaw once and runs it in its own container as your installation assistant. It researches apps and proposes plans; it cannot run, approve or change anything by itself."),
    el("p", {}, "No personal assistant is created during setup. You can add one later if you want."),
    details("Where ATL keeps its state", "", false, kv([["Settings and records", bs.config_location || "Unknown"], ["Data folders", bs.data_location || "Unknown"]]),
      el("p", { class: "muted" }, "Earlier lab versions' state is left untouched.")));
  const slot = el("div");
  box.append(slot);
  if (st.state === "running") {
    slot.append(status("Setting up the installation assistant…"), el("pre", {}, (st.steps || []).join("\n") || "Starting"));
    timer("setup", reload, 1000);
    return;
  }
  if (st.state === "failed") slot.append(status("Setup failed: " + st.error + ". You can try again; completed work is reused.", "bad"), details("What happened", "", false, el("pre", {}, (st.steps || []).join("\n"))));
  if (!engineOK) return;
  if ((st.state === "planned" || st.state === "failed") && st.plan) { slot.append(planView(st.plan, gen)); return; }
  const out = el("div");
  const btn = el("button", { class: "primary", type: "button" }, "Review required download");
  btn.addEventListener("click", async () => {
    const p = await act(out, () => api("POST", "/bootstrap/plan"), "", btn);
    if (!p) { btn.textContent = "Try again"; return; }
    if (!current(gen)) return;
    btn.hidden = true;
    out.replaceChildren(planView(p, gen));
  });
  slot.append(el("p", {}, "Nothing is downloaded until you approve it."), btn, out);
}

function planView(p, gen) {
  const box = el("div", { class: "card" }, el("h3", {}, "Required download"));
  const needAck = !p.lock_qualified || p.digest_source !== "lock";
  box.append(kv([["Assistant", "OpenClaw " + (p.tag || "")], ["Download size", bytes(p.download_bytes)], ["Runs as", (p.instances || []).join("; ")]]));
  if (!p.lock_qualified) box.append(status("Not yet qualified: this OpenClaw version has not been tested with this ATL release. " + (p.lock_note || ""), "warn"));
  if (p.digest_source !== "lock") box.append(status("The image identity was looked up from the registry now, not taken from the list shipped with this release.", "warn"));
  box.append(details("Technical details", "", false, kv([["Image", p.repository + "@" + p.digest], ["Identity source", p.digest_source], ["Platform", p.platform || ""],
    ["State locations", (p.state_locations || []).join("; ")]])),
  el("p", { class: "muted" }, "No AI provider is contacted during setup. Afterwards you connect one in Settings; no paid provider is turned on."));
  const ack = needAck ? el("input", { type: "checkbox" }) : null;
  const ap = el("button", { class: "primary", type: "button", disabled: needAck }, "Approve download and start OpenClaw");
  if (ack) {
    ack.addEventListener("change", () => { ap.disabled = !ack.checked; });
    box.append(el("label", { class: "check" }, ack, "I understand this OpenClaw version is not the tested lock, and qualification cannot pass until it is"));
  }
  ap.addEventListener("click", async () => {
    const r = await act(box, () => api("POST", "/bootstrap/approve", { digest: p.digest, acknowledge_unqualified: ack ? ack.checked : false }), "Setup started.", ap);
    if (r && current(gen)) pageSetup(await api("GET", "/bootstrap").catch(() => null));
    else if (ack) ap.disabled = !ack.checked;
  });
  box.append(ap);
  return box;
}

// ---------- My apps ----------
async function pageApps() {
  const gen = state.gen;
  const m = main();
  m.replaceChildren(el("h2", {}, "My apps"), status("Loading…"));
  let apps, routes, personal;
  try { [apps, routes, state.resources, personal] = await Promise.all([apiList("/apps"), getRoutes(), apiList("/resources"), api("GET", "/personal")]); } catch (e) {
    if (current(gen)) m.replaceChildren(el("h2", {}, "My apps"), status("Could not read app state: " + e.message, "bad"), el("button", { type: "button", onclick: () => go("apps") }, "Refresh"));
    return;
  }
  if (!current(gen)) return;
  state.routes = routes; state.apps = apps;
  m.replaceChildren(el("div", { class: "row spread" }, el("h2", {}, "My apps"), el("button", { type: "button", onclick: () => refreshAppList() }, "Refresh")),
    el("div", { id: "apps-notices" }), el("div", { id: "app-list" }), el("div", { id: "op-panel" }), el("div", { id: "removed-list" }), el("div", { id: "personal-slot" }));
  renderAppList(apps, routes, personal);
  if (state.openOp) showOperation(state.openOp, { force: true });
  if (state.pending) {
    const p = state.pending; state.pending = null;
    const card = document.querySelector('#app-list [data-key="' + CSS.escape(p.appId) + '"]');
    const a = apps.find(x => x.id === p.appId);
    if (a && card) { openRequest(card, a, p.action); card.scrollIntoView({ block: "start" }); }
  }
}

// Re-renders the app cards from server state. Cards holding an open form
// are kept as they are, so unsent input is never lost.
function renderAppList(apps, routes, personal) {
  const notices = document.getElementById("apps-notices"), list = document.getElementById("app-list"), removed = document.getElementById("removed-list");
  if (!list) return;
  notices.replaceChildren();
  if (!routes.some(installerEligible)) {
    notices.append(el("section", { class: "card" }, el("h3", {}, "Connect an AI provider"),
      el("p", {}, "The installation assistant needs an AI provider before it can assess or install apps."),
      el("button", { type: "button", class: "primary", onclick: () => go("settings") }, "Connect AI provider")));
  }
  const keep = new Map([...list.children, ...removed.querySelectorAll("[data-key]")].filter(c => c.querySelector("form")).map(c => [c.dataset.key, c]));
  const active = apps.filter(a => a.state !== "removed"), gone = apps.filter(a => a.state === "removed");
  list.replaceChildren(...active.map(a => keep.get(a.id) || appCard(a)));
  if (!active.length) list.append(el("div", { class: "card" }, el("p", {}, "No apps yet."), el("button", { type: "button", class: "primary", onclick: () => go("discover") }, "Find an app to try")));
  removed.replaceChildren(gone.length ? el("section", {}, el("h2", {}, "Removed apps"), el("p", { class: "muted" }, "These apps are uninstalled. Their data is kept until you delete it."), gone.map(a => keep.get(a.id) || appCard(a))) : "");
  const ps = document.getElementById("personal-slot");
  if (ps && personal) ps.replaceChildren(personalEntry(routes, personal));
}

async function refreshAppList() {
  const gen = state.gen;
  if (state.page !== "apps") return;
  try {
    const [apps, routes, personal] = await Promise.all([apiList("/apps"), getRoutes(), api("GET", "/personal")]);
    if (!current(gen)) return;
    state.apps = apps; state.routes = routes;
    renderAppList(apps, routes, personal);
  } catch (e) {
    const n = document.getElementById("apps-notices");
    if (n && current(gen)) n.replaceChildren(status("Could not refresh app state: " + e.message, "bad"), el("button", { type: "button", onclick: () => refreshAppList() }, "Refresh"));
  }
}

// Polls a lifecycle operation until it settles, then refreshes the cards.
function watchOp(id) {
  const gen = state.gen;
  const tick = async () => {
    if (!current(gen)) return;
    let v = null;
    try { v = await api("GET", "/operations/" + id); } catch (_) { v = null; }
    if (!current(gen)) return;
    if (v && ACTIVE(v.operation.state) && v.operation.state !== "interrupted") { timer("watch:" + id, tick, 1000); return; }
    refreshAppList();
  };
  timer("watch:" + id, tick, 500);
}

function personalEntry(routes, personal) {
  if (!personal.created) {
    return el("div", { class: "row muted small-entry" }, "Personal assistant: not added. It is optional and separate from the installation assistant.",
      el("button", { type: "button", onclick: () => personalDialog(routes, personal) }, "Add personal assistant…"));
  }
  const c = el("section", { class: "card" }, el("div", { class: "row" }, el("h3", {}, "Personal assistant (OpenClaw)"), badge("separate from installer")),
    el("p", { class: "muted" }, "Your own assistant with its own state, network and web page on this computer. It has no installer authority."));
  const enabled = routes.filter(r => r.enabled);
  const rec = personal.route && routeById(personal.route);
  const sel = el("select", {}, el("option", { value: "" }, "Choose a provider"), enabled.map(r => el("option", { value: r.id, selected: r.id === personal.route }, routeName(r) + " · " + r.model)));
  const note = el("div");
  const sync = () => {
    const r = routeById(sel.value);
    note.replaceChildren(r ? el("div", { class: "muted" }, "Billing: " + r.billing_basis) : "", r && !(r.consumers || []).includes("personal") ? status("This provider is not yet allowed for the personal assistant.", "warn") : "");
  };
  sel.addEventListener("change", sync); sync();
  const startBtn = el("button", { type: "button", class: "primary" }, "Start and open");
  startBtn.addEventListener("click", async () => {
    if (!sel.value) { c.append(status("Choose a provider first.", "bad")); return; }
    const r = await act(c, () => api("POST", "/personal/configure", { route_id: sel.value, approve_create: false }), "Personal assistant is running on this computer only.", startBtn);
    if (r) window.open(r.url, "_blank", "noopener");
  });
  const allow = el("button", { type: "button" }, "Allow this provider for the personal assistant");
  allow.addEventListener("click", async () => {
    if (!sel.value) return;
    if (await act(c, () => api("POST", "/routes/" + sel.value + "/consumers", { consumer: "personal", approve: true }), "Allowed.", allow)) { state.routes = await getRoutes().catch(() => state.routes); sync(); }
  });
  c.append(rec ? el("p", {}, "Currently uses: " + routeName(rec)) : status("Its recorded provider is not available; choose one explicitly.", "warn"), field("AI provider", sel), note, el("div", { class: "row" }, startBtn, allow));
  return c;
}

function personalDialog(routes, personal) {
  const enabled = routes.filter(r => r.enabled);
  const sel = el("select", {}, el("option", { value: "" }, enabled.length ? "Choose a provider" : "No active provider: connect one in Settings first"), enabled.map(r => el("option", { value: r.id }, routeName(r) + " · " + r.model)));
  const info = el("div"), result = el("div", { class: "result", "aria-live": "polite" });
  const ack = el("input", { type: "checkbox" });
  let actionBtn = null;
  const sync = () => {
    const r = routeById(sel.value);
    ack.checked = false;
    info.replaceChildren();
    if (r) {
      info.append(el("p", {}, "Billing: " + r.billing_basis));
      if (r.kind === "openrouter") info.append(status("Pay-per-use. Charges are limited only by the key's provider-enforced cap, which is shared by everything using this key; it is not a per-conversation budget.", "warn"),
        el("label", { class: "check" }, ack, "I accept pay-per-use charges for my personal assistant on this key"));
      if (r.experimental) info.append(status("Experimental provider: its billing basis is unknown.", "warn"));
    }
    if (actionBtn) label(actionBtn);
  };
  const label = b => {
    const r = routeById(sel.value);
    b.textContent = r && !(r.consumers || []).includes("personal") ? "Allow this personal assistant to use " + routeName(r) + " and create it" : "Create and open";
    b.disabled = !r || (r.kind === "openrouter" && !ack.checked);
  };
  sel.addEventListener("change", sync); ack.addEventListener("change", () => actionBtn && label(actionBtn));
  sync();
  dialog("Add your personal assistant?", [
    el("p", {}, "Optional. ATL will create, separately from the installation assistant:"), el("ul", {}, (personal.creates || []).map(x => el("li", {}, x))),
    el("p", { class: "muted" }, "It does not receive installer authority, and nothing is granted to the installer or other apps."),
    field("AI provider", sel), info, result],
  [{ label: "Create and open", kind: "primary", init: b => { actionBtn = b; label(b); }, run: async () => {
    const r = routeById(sel.value);
    if (!r) return true;
    const steps = [];
    try {
      if (!(r.consumers || []).includes("personal")) {
        await api("POST", "/routes/" + r.id + "/consumers", { consumer: "personal", approve: true });
        steps.push("allowed " + routeName(r) + " for the personal assistant");
      }
      const out = await api("POST", "/personal/configure", { route_id: r.id, approve_create: true });
      window.open(out.url, "_blank", "noopener");
      refreshAppList();
      return false;
    } catch (e) {
      result.replaceChildren(status((steps.length ? "Done: " + steps.join("; ") + ". " : "") + "Not created: " + e.message, "bad"));
      state.routes = await getRoutes().catch(() => state.routes);
      sync();
      return true;
    }
  } }]);
}

function appCard(a) {
  const c = el("section", { class: "card", "data-key": a.id });
  const man = a.manifest || {};
  const managed = a.management_kind === "managed";
  const [st, sk] = APP_STATE[a.state] || [a.state, ""];
  c.append(el("div", { class: "row" }, el("h3", {}, a.name), badge(st, sk), a.private ? badge("kept on this computer", "ok") : null, a.cloud_capable ? badge("can reach the internet or cloud AI", "warn") : null));
  if (managed && man.provider_route) {
    const rid = man.provider_route.route_id;
    const r = rid && routeById(rid);
    c.append(el("div", { class: "muted" }, "AI used by this app: " + (rid ? (r ? routeName(r) + " · " + r.model : "a provider that no longer exists") : "None")));
  }
  if (a.private) c.append(el("div", { class: "muted" }, "Private workload: no internet and no cloud credentials; you use it through ATL's own view. ATL 0.1.0 is not fully private."));
  if (!managed && a.management_kind !== "pending") c.append(status("Not managed by ATL: ATL does not isolate, uninstall or revoke provider access for it, and it keeps its own credentials. Removing it only unregisters it.", "warn"));
  if (a.drift) c.append(status("Action required: what is running differs from what you approved (" + a.drift.join("; ") + "). Start is suspended until a repair plan is approved.", "bad"));
  if (a.assessment) c.append(status("Assessment: " + a.assessment.reason + (a.assessment.supported ? "" : " (not supported by this release)"), "warn"));
  const op = a.latest_operation;
  if ((a.state === "failed" || a.state === "suspended") && op && op.error) c.append(status("What happened: " + op.error.reason, "bad"));
  const acts = a.actions || [];
  const primary = [];
  if (acts.includes("launch")) primary.push("launch");
  if (a.state === "stopped" && acts.includes("start")) primary.push("start");
  if ((a.state === "failed" || a.state === "suspended") && acts.includes("repair")) primary.push("repair");
  if (acts.includes("stop")) primary.push("stop");
  if (acts.includes("delete_data")) primary.push("delete_data");
  const row = el("div", { class: "row" });
  for (const x of primary) row.append(actionButton(a, x, c, x === primary[0]));
  if (op && ACTIVE(op.state)) row.append(el("button", { type: "button", class: op.state === "awaiting_approval" || op.current_step === "awaiting_owner" ? "primary" : "", onclick: () => showOperation(op.id, { force: true, scroll: true }) }, "Show progress: " + opStateText(op)));
  c.append(row);
  const rest = acts.filter(x => !primary.includes(x));
  const more = el("div", { class: "row" }, rest.map(x => actionButton(a, x, c, false)),
    op && !ACTIVE(op.state) ? el("button", { type: "button", onclick: () => showOperation(op.id, { force: true, scroll: true }) }, "Last activity: " + (ACTION[op.action] || op.action) + ", " + opStateText(op).toLowerCase()) : null);
  c.append(details("More", "", false, more, kv([["Version", a.observed_version || "Unknown"], ["Managed by ATL", managed ? "Yes" : a.management_kind], ["Interface", a.interface_kind || "Unknown"], ["App ID", a.id]])));
  return c;
}

function launchLabel(a) {
  if (a.private) return "Open private view";
  if (a.interface_kind === "cli") return "Run";
  if (a.interface_kind === "api") return "Connection details";
  return "Open";
}

function actionButton(a, action, card, isPrimary) {
  const labels = { launch: launchLabel(a), start: "Start", stop: "Stop", configure: "Configure…", repair: "Repair…", update: "Update…", remove_keep_data: a.management_kind === "managed" ? "Remove (keep data)…" : "Unregister…", delete_data: "Delete retained data…" };
  const b = el("button", { type: "button", class: action === "delete_data" ? "danger" : isPrimary ? "primary" : "" }, labels[action] || action);
  const lifecycle = async () => {
    const scope = "life:" + a.id + ":" + action, body = JSON.stringify({ action });
    const r = await act(card, () => api("POST", "/apps/" + a.id + "/lifecycle", undefined, { "Idempotency-Key": idemFor(scope, body) }, body), (ACTION[action] || action) + " requested.", b);
    if (r) { delete state.idem[scope]; watchOp(r.operation_id); }
  };
  b.addEventListener("click", async () => {
    if (action === "start" || action === "stop") return lifecycle();
    if (action === "remove_keep_data") {
      const managed = a.management_kind === "managed";
      dialog((managed ? "Remove " : "Unregister ") + a.name + "?", managed
        ? [el("p", {}, "Removes the app's containers, network and access."), el("p", {}, "Kept: its data, outputs, shared model files and named folders. You can delete retained data separately later.")]
        : [el("p", {}, "ATL forgets this registration. The app itself is not uninstalled and keeps its own data and credentials.")],
      [{ label: managed ? "Remove" : "Unregister", kind: "danger", run: lifecycle }]);
      return;
    }
    if (action === "delete_data") {
      const p = await act(card, () => api("POST", "/apps/" + a.id + "/delete-data/preview"), "", b);
      if (!p) return;
      dialog("Delete retained data of " + a.name + "?", [el("p", {}, "These exact volumes will be deleted:"), el("ul", {}, p.volumes.length ? p.volumes.map(v => el("li", {}, v)) : el("li", {}, "none")), el("p", { class: "muted" }, p.note)],
        [{ label: "Delete", kind: "danger", run: async () => { if (await act(card, () => api("POST", "/apps/" + a.id + "/delete-data/confirm", { preview_id: p.id, digest: p.digest }), "Deleted.")) refreshAppList(); } }]);
      return;
    }
    if (action === "launch") return launch(a, card, b);
    openRequest(card, a, action);
  });
  return b;
}

async function launch(a, card, b) {
  if (a.private) { privateView(a); return; }
  const r = await act(card, () => api("POST", "/apps/" + a.id + "/launch"), "", b);
  if (!r) return;
  const res = card.querySelector(":scope > .result");
  if (r.kind === "url" && r.url) { window.open(r.url, "_blank", "noopener"); res.replaceChildren(r.note ? status(r.note, "warn") : ""); }
  else if (r.kind === "api") res.replaceChildren(el("div", {}, el("p", {}, "This app is an API for other programs, not a web page:"), el("pre", {}, r.endpoint), el("p", { class: "muted" }, "Reachable: " + r.exposure)));
  else if (r.kind === "cli") {
    // The Run click itself is the owner's explicit request to execute the verified command.
    const out = el("pre", {}, "Running " + r.argv.join(" ") + " …");
    res.replaceChildren(el("div", {}, el("p", { class: "muted" }, r.note), out));
    const x = await act(res, () => api("POST", "/apps/" + a.id + "/run"), "", b);
    out.textContent = x ? "$ " + r.argv.join(" ") + "\nexit " + x.exit + (x.truncated ? " (output truncated)" : "") + "\n" + x.output : "Not run.";
  } else if (r.kind === "launcher") res.replaceChildren(status(r.launched ? "Asked your computer to start the app." : "The app could not be started.", r.launched ? "ok" : "bad"));
  else res.replaceChildren(status((r.endpoint || r.note || "No browser launch for this app.") + (r.exposure ? " · " + r.exposure : ""), "warn"));
}

// Private work: ATL-owned view and typed local calls. Only operations the
// app's verification demonstrated are offered. Output is text only.
async function privateView(a) {
  let caps = [];
  try { caps = await api("GET", "/apps/" + a.id + "/private/capabilities"); } catch (e) { caps = []; }
  const intro = el("p", { class: "muted" }, "Runs through ATL's own view on the app's private network. No app page, script, frame or remote asset is loaded.");
  if (!caps.length) {
    dialog("Private view: " + a.name, [intro, status("No private action is available: this app's verification did not demonstrate a supported operation (for example an OpenAI-compatible chat endpoint).", "warn")], []);
    return;
  }
  const cap = el("select", {}, caps.map((c, i) => el("option", { value: String(i) }, "Chat (" + c.port_name + " " + c.path + ")")));
  const model = el("input", { type: "text", value: caps[0].model || "" });
  cap.addEventListener("change", () => { model.value = caps[Number(cap.value)].model || ""; });
  const prompt = el("textarea", {});
  const out = el("div", { class: "private-output", "aria-live": "polite" });
  const meta = el("div", { class: "muted" });
  const run = el("button", { type: "button", class: "primary" }, "Run");
  run.addEventListener("click", async () => {
    const c = caps[Number(cap.value)];
    out.textContent = "Running locally…";
    run.disabled = true;
    try {
      const r = await api("POST", "/apps/" + a.id + "/private/chat", { port_name: c.port_name, model: model.value, prompt: prompt.value, max_tokens: 256 });
      out.textContent = r.text;
      meta.textContent = "Model " + (r.model || "?") + " · " + r.elapsed_ms + " ms";
    } catch (e) { out.textContent = "Error: " + e.message; } finally { run.disabled = false; }
  });
  dialog("Private view: " + a.name, [intro, field("Verified operation", cap), field("Model name sent to the server", model), field("Prompt", prompt), run, el("h3", {}, "Output"), out, meta], []);
}

// ---------- operation panel ----------
async function showOperation(id, opts) {
  opts = opts || {};
  if (state.openOp !== id) { state.opSig = ""; state.opState = ""; }
  state.openOp = id;
  const gen = state.gen;
  const panel = document.getElementById("op-panel");
  if (!panel) return;
  let v;
  try { v = await api("GET", "/operations/" + id); } catch (e) {
    if (current(gen) && state.openOp === id) panel.replaceChildren(el("section", { class: "card" }, status("Could not read progress: " + e.message, "bad"), el("button", { type: "button", onclick: () => showOperation(id, { force: true }) }, "Refresh")));
    return;
  }
  if (!current(gen) || state.openOp !== id) return;
  for (const k of ["messages", "sources", "steps", "permitted_actions", "unknowns", "installer_charges"]) v[k] = v[k] || [];
  const op = v.operation;
  const sig = [op.id, op.version, op.state, op.current_step, v.messages.length, (v.steps || []).map(s => s.state).join(), v.report ? v.report.result : "", v.pending_release ? v.pending_release.digest : "", (v.permitted_actions || []).join()].join("|");
  const prev = state.opState;
  state.opState = op.state;
  if (opts.force || sig !== state.opSig || !panel.firstChild) {
    state.opSig = sig;
    const open = new Map([...panel.querySelectorAll("details[data-k]")].map(d => [d.dataset.k, d.open]));
    const fk = document.activeElement && panel.contains(document.activeElement) ? document.activeElement.dataset.k : null;
    const sec = renderOperation(op, v, id);
    for (const d of sec.querySelectorAll("details[data-k]")) if (open.has(d.dataset.k)) d.open = open.get(d.dataset.k);
    panel.replaceChildren(sec);
    if (fk) { const f = sec.querySelector('[data-k="' + CSS.escape(fk) + '"]'); if (f) f.focus(); }
    if (opts.scroll) panel.scrollIntoView({ block: "start" });
  }
  if (prev && prev !== op.state && (TERMINAL(op.state) || op.state === "interrupted")) refreshAppList();
  if (ACTIVE(op.state) && op.state !== "interrupted") {
    const waiting = op.state === "awaiting_approval" || op.current_step === "awaiting_owner" || op.current_step === "awaiting_release" || op.current_step === "awaiting_owner_observation";
    timer("op", () => { if (current(gen) && state.openOp === id) showOperation(id); }, waiting ? 3000 : (v.poll_interval_ms || 1000));
  }
}

function renderOperation(op, v, id) {
  const acts = v.permitted_actions || [];
  const app = state.apps.find(a => a.id === op.app_id);
  const target = (op.request && op.request.target) || {};
  const name = app ? app.name : target.name || target.official_url || "app";
  const sec = el("section", { class: "card op", "aria-labelledby": "op-h" });
  const head = el("div", { class: "row" }, el("h3", { id: "op-h" }, (ACTION[op.action] || op.action) + " " + name), badge(opStateText(op), opKind(op.state)));
  if (acts.includes("cancel")) head.append(opButton(sec, id, "cancel", "Cancel", "danger"));
  head.append(el("button", { type: "button", onclick: () => { state.openOp = null; clearTimeout(state.timers.op); document.getElementById("op-panel").replaceChildren(); } }, "Close"));
  sec.append(head);
  if (op.current_step && ACTIVE(op.state) && !/^awaiting/.test(op.current_step)) sec.append(el("div", { class: "muted" }, "Current step: " + op.current_step.replace(/_/g, " ")));
  if (op.error) sec.append(status(op.error.reason, op.state === "blocked" ? "warn" : "bad"));
  if (op.error && op.error.code === "needs_official_url") sec.append(el("p", {}, "Reply with the app's official https address, or start a new request that includes it."));
  if (op.state === "succeeded") sec.append(status("Completed. Your app list has been refreshed; use the app's own buttons above.", "ok"));
  if (op.recovery && op.recovery.reason) sec.append(status("Recovery: " + op.recovery.reason, "warn"));
  if (acts.includes("release") && v.pending_release) sec.append(releaseView(sec, id, v.pending_release));
  if (v.proposal && (op.state === "awaiting_approval" || op.approved_revision)) sec.append(approvalView(op, v, sec));
  if (acts.includes("observe") && v.report) sec.append(observeView(sec, id, v));
  if (acts.includes("message")) sec.append(messageView(op, id));
  const needInput = op.current_step === "awaiting_owner";
  sec.append(details("Conversation with the installation assistant (" + v.messages.length + ")", "conv", needInput,
    v.messages.map(msg => el("div", { class: "msg " + msg.role }, el("div", { class: "who" }, (msg.role === "owner" ? "You" : msg.role === "installer" ? "Installation assistant" : "ATL") + " · " + msg.at), el("pre", {}, msg.body)))));
  if (v.sources && v.sources.length) sec.append(details("Evidence sources (" + v.sources.length + ")", "src", false, el("ul", {}, v.sources.map(s => el("li", {}, s.canonical_url + " (" + s.status + ", " + s.retrieved_at + ", " + bytes(s.bytes) + ")")))));
  if (v.steps && v.steps.length) {
    const t = el("table", {}, el("tr", {}, el("th", {}, "Step"), el("th", {}, "Action"), el("th", {}, "State"), el("th", {}, "Detail")));
    for (const s of v.steps) t.append(el("tr", {}, el("td", {}, s.id), el("td", {}, s.action), el("td", {}, s.state), el("td", {}, (s.error || "") + (s.output ? " " + s.output.slice(0, 300) : "") + (s.truncated ? " [truncated]" : ""))));
    sec.append(details("Execution steps", "steps", false, el("div", { class: "table-wrap" }, t)));
  }
  if (v.report) sec.append(details("Verification report: " + v.report.result, "report", false, el("pre", {}, JSON.stringify(v.report, null, 2))));
  if (v.installer_charges && v.installer_charges.length) sec.append(el("p", { class: "muted" }, "Installation assistant charges (separate from the app's billing): " + v.installer_charges.map(c => c.amount_micros === null ? "unknown (" + c.basis + ")" : money(c.amount_micros, c.currency)).join(", ")));
  const bar = el("div", { class: "row" });
  const map = { resume: ["Resume", ""], cleanup: ["Clean up", "danger"], retry: ["Try again", ""] };
  for (const a of acts) if (map[a]) bar.append(opButton(sec, id, a, map[a][0], map[a][1]));
  sec.append(bar);
  return sec;
}

function opButton(sec, id, action, label, kind) {
  const b = el("button", { type: "button", class: kind || "" }, label);
  b.addEventListener("click", async () => {
    const scope = action + ":" + id;
    const hdr = action === "retry" ? { "Idempotency-Key": idemFor(scope, "") } : undefined;
    const r = await act(sec, () => api("POST", "/operations/" + id + "/" + action, undefined, hdr), label + " requested.", b);
    if (!r) return;
    delete state.idem[scope];
    showOperation(r.operation ? r.operation.id : id, { force: true });
  });
  return b;
}

function releaseView(sec, id, pr) {
  const rel = el("button", { type: "button", class: "primary" }, "Release exactly this content");
  rel.addEventListener("click", async () => { if (await act(sec, () => api("POST", "/operations/" + id + "/release", { digest: pr.digest }), "Released; sending in a fresh session.", rel)) showOperation(id, { force: true }); });
  return el("div", { class: "card" }, el("h3", {}, "Review outbound text (private workload)"),
    status("Nothing has been sent. This exact text would go to " + pr.recipient + ". To remove anything private, send revised text below instead, or cancel.", "warn"),
    details("Exact outbound content (" + pr.payload.length + " characters, " + pr.digest + ")", "release", true, el("pre", {}, pr.payload)), rel);
}

// The message box states its effect: replying, revising text held for
// release, or requesting a changed plan (revise: true). A message never
// releases content or approves a plan.
function messageView(op, id) {
  const t = el("textarea", { "data-k": "msg", maxlength: "8000" });
  t.value = state.drafts[id] || "";
  t.addEventListener("input", () => { state.drafts[id] = t.value; });
  let heading = "Message the installation assistant", label = "Send", revise = false, hint = "";
  if (op.state === "awaiting_approval") { heading = "Request changes"; label = "Request changes"; revise = true; hint = "Describe what should be different. The current plan is withdrawn and a revised plan comes back for your approval."; }
  else if (op.state === "researching" && op.current_step === "awaiting_release") { heading = "Send revised text"; label = "Send revised text"; hint = "Write a version without private details. Sending it does not release the text above."; }
  else if (op.state === "researching") { heading = "Reply to the installation assistant"; label = "Send reply"; }
  else if (op.state === "applying") { heading = "Request changes"; label = "Request changes (may interrupt installation)"; revise = true; hint = "ATL stops before its next step and asks for a revised plan. Steps already done are not undone automatically."; }
  const box = el("div", { class: "msgbox" }, el("h3", {}, heading), hint ? el("p", { class: "muted" }, hint) : null,
    el("p", { class: "muted" }, "Don't include passwords, keys or private file contents."), field("Your message", t));
  const send = el("button", { type: "button", class: revise ? "" : "primary" }, label);
  send.addEventListener("click", async () => {
    if (!t.value.trim()) { box.append(status("Write a message first.", "bad")); return; }
    if (await act(box, () => api("POST", "/operations/" + id + "/messages", { body: t.value, revise }), revise ? "Changes requested." : "Sent.", send)) { delete state.drafts[id]; showOperation(id, { force: true }); }
  });
  box.append(send);
  return box;
}

function observeView(sec, id, v) {
  const box = el("div", { class: "card" }, el("h3", {}, "Your observation is needed"));
  const checks = (v.proposal && v.proposal.checks) || [];
  for (const c of v.report.checks.filter(c => c.outcome === "untested")) {
    const pc = checks.find(x => x.id === c.check_id) || {};
    const note = el("input", { type: "text", "data-k": "obs-" + c.check_id });
    const send = outcome => async ev => { if (await act(box, () => api("POST", "/operations/" + id + "/observe", { check_id: c.check_id, outcome, note: note.value }), "Recorded.", ev.currentTarget)) showOperation(id, { force: true }); };
    box.append(el("div", { class: "check-item" }, el("strong", {}, pc.feature || c.check_id),
      kv([["Try", pc.fixture || "(not stated)"], ["Expected", pc.expected || c.expected]]), field("What you observed (optional)", note),
      el("div", { class: "row" }, el("button", { type: "button", onclick: send("pass") }, "It worked"), el("button", { type: "button", class: "danger", onclick: send("fail") }, "It did not work"))));
  }
  return box;
}

function grantText(g) {
  const r = state.resources.find(x => x.id === g.resource_id);
  if (g.resource_id.startsWith("new-volume:")) return "New storage for this app's data: " + g.resource_id.slice(11) + " (" + (MODE[g.mode] || g.mode) + ")";
  if (r && r.kind === "destination") return "Internet access to " + (g.destination || "Unknown destination");
  if (r && r.kind === "port") return "Opens on this computer only (port " + (g.destination || "Unknown") + ")";
  if (r && r.kind === "credential") return "Receives the AI provider credential (" + r.label + ")";
  if (!r) return "Unknown resource " + g.resource_id + (g.destination ? " → " + g.destination : "");
  return r.label + " [" + r.kind + ", " + r.sensitivity + "]: " + (MODE[g.mode] || g.mode) + (g.destination ? " → " + g.destination : "");
}

function probeView(c) {
  if (c.kind === "http" && c.http) {
    const h = c.http;
    return [kv([["Request", h.method + " " + h.path + " on port " + h.port_name], ["Payload", h.body === null ? "none" : (h.content_type ? h.content_type + ": " : "") + h.body], ["Expected status", String(h.expect_status)],
      ["Body must contain", h.expect_body_contains === null ? "(no body assertion)" : h.expect_body_contains]]),
    h.expect_body_contains === null ? status("No body assertion: only the HTTP status is checked, not the expected result above.", "warn") : null];
  }
  if (c.kind === "cli" && c.cli) {
    const x = c.cli;
    return [kv([["Command", JSON.stringify(x.argv)], ["Time limit", x.timeout_seconds + " s"], ["Expected exit", String(x.expect_exit)], ["Output must contain", x.expect_output_contains === null ? "(no output assertion)" : x.expect_output_contains]]),
      x.expect_output_contains === null ? status("No output assertion: only the exit status is checked, not the expected result above.", "warn") : null];
  }
  if (c.kind === "interactive") return el("p", {}, "No automated probe: you will observe this yourself and record the result.");
  return status("The probe for this check is missing.", "bad");
}

// Deterministic presentation of the exact server proposal: no model summary.
function approvalView(op, v, sec) {
  const p = v.proposal;
  const req = op.request || {};
  const awaiting = op.state === "awaiting_approval";
  const box = el("div", { class: "card approval" }, el("h3", {}, "Plan revision " + p.revision + (awaiting ? ": waiting for your approval" : "")));
  const app = state.apps.find(a => a.id === op.app_id);
  const inst = routeById(op.installer_route_id);
  const arid = req.app_route_policy && req.app_route_policy.route_id;
  const ar = arid && routeById(arid);
  const est = p.estimates, lim = p.limits;
  box.append(el("h4", {}, "1. What this does"), kv([["App", app ? app.name : (req.target && (req.target.name || req.target.official_url)) || op.app_id], ["Action", ACTION[op.action] || op.action], ["Your goal", req.goal || ""]]));
  box.append(el("h4", {}, "2. AI providers and costs"), kv([
    ["Installation assistant", inst ? routeName(inst) + " · " + inst.billing_basis : op.installer_route_id],
    ["AI used by the app", arid ? (ar ? routeName(ar) + " · " + ar.billing_basis : arid) : "None (no credentials)"],
    ["Estimated app charges", money(est.app_cost_micros, est.currency)], ["Estimated installer charges", money(est.installer_cost_micros, est.currency)],
    ["Spend allowance (enforced)", money(lim.spend_max_micros, lim.currency)]]));
  box.append(el("h4", {}, "3. Space and limits"), kv([
    ["Download (estimate)", bytes(est.download_bytes)], ["Installed size (estimate)", bytes(est.installed_bytes)], ["Writable data (estimate)", bytes(est.writable_bytes)],
    ["Free space measured now", bytes(v.free_bytes && v.free_bytes.guest_free_bytes)],
    ["Enforced limits", "memory " + bytes(lim.memory_max_bytes).replace("Unknown", "no ceiling") + ", CPU " + (lim.cpu_max_millis === null ? "no ceiling" : lim.cpu_max_millis / 1000 + " cores") + ", duration " + (lim.duration_max_seconds === null ? "no ceiling" : lim.duration_max_seconds + " s") + ", download " + (lim.download_max_bytes === null ? "no ceiling" : bytes(lim.download_max_bytes))]]));
  box.append(el("h4", {}, "4. Access it gets"), el("ul", {}, p.grants.length ? p.grants.map(g => el("li", {}, grantText(g), details("Exact record", "g-" + g.id, false, kv([["Grant", g.id], ["Resource", g.resource_id], ["Subject", g.subject], ["Mode", g.mode], ["Destination", g.destination || "none"], ["Lifetime", g.scope]])))) : el("li", {}, "No folders, models, devices, network or credentials.")));
  const man = app && app.manifest;
  if (op.action !== "install" && man && man.resources) {
    const key = g => g.resource_id + "|" + g.mode + "|" + (g.destination || "");
    const before = new Set(man.resources.map(key)), after = new Set(p.grants.filter(g => g.scope === "runtime").map(key));
    const added = p.grants.filter(g => g.scope === "runtime" && !before.has(key(g))), removed = man.resources.filter(g => !after.has(key(g)));
    box.append(added.length || removed.length ? status("Changes from the installed version. Added: " + (added.map(grantText).join("; ") || "none") + ". Removed: " + (removed.map(grantText).join("; ") || "none") + ".", "warn")
      : el("p", { class: "muted" }, "Same access as the installed version."));
  }
  box.append(el("h4", {}, "5. Data, recovery and checks"), kv([
    ["Data kept on removal", p.retention.keep_data_on_remove ? "Yes" : "No"], ["Stored data", p.retention.persistent_data.map(d => d.volume + " (" + d.purpose + ")").join("; ") || "none"],
    ["If it fails", { restore_prior: "The previous version is restored", remove_new: "The new installation is removed", none_needed: "Nothing needs undoing" }[p.recovery.rollback] || p.recovery.rollback], ["Irreversible data migration", p.recovery.irreversible_migration ? "Yes: rollback cannot undo it" : "No"]]));
  if (v.unknowns && v.unknowns.length) box.append(status("Unknown: " + v.unknowns.join("; "), "warn"));
  const obs = {};
  for (const r of (v.report && v.report.checks) || []) obs[r.check_id] = r;
  box.append(el("div", {}, p.checks.map(c => el("div", { class: "check-item" }, el("strong", {}, (c.mandatory ? "Required: " : "Optional: ") + c.feature),
    kv([["Try", c.fixture], ["Expected", c.expected], ["How", c.kind === "interactive" ? "You check this yourself" : "Checked automatically (" + c.kind + ")"],
      obs[c.id] ? ["Result", obs[c.id].outcome + (obs[c.id].observed ? ": " + obs[c.id].observed : "")] : null]),
    details("How it is checked", "probe-" + c.id, false, probeView(c))))));
  box.append(details("Technical details", "tech", false, kv([["Digest", op.digest || ""], ["Request", p.request_id], ["Images", p.resolved_artifacts.map(a => a.source + "@" + (a.digest || a.commit)).join("; ")]]),
    el("ul", {}, p.evidence.map(e => el("li", {}, e.claim + " — " + e.url))), details("Raw plan", "raw", false, el("pre", {}, JSON.stringify(p, null, 2)))));
  if (!awaiting) return box;
  let ack = null;
  const ap = el("button", { type: "button", class: "primary" }, "Approve revision " + p.revision);
  if (v.unknowns && v.unknowns.length) {
    ack = el("input", { type: "checkbox", "data-k": "ack" });
    ack.checked = state.ack[op.digest] === true;
    ack.addEventListener("change", () => { state.ack = { [op.digest]: ack.checked }; ap.disabled = !ack.checked; });
    box.append(el("label", { class: "check" }, ack, "I accept the unknowns listed above for this revision"));
    ap.disabled = !ack.checked;
  }
  ap.addEventListener("click", async () => {
    if (await act(box, () => api("POST", "/operations/" + op.id + "/approve", { revision: op.revision, digest: op.digest, acknowledge_unknowns: ack ? ack.checked : false }), "Approved; installing.", ap)) showOperation(op.id, { force: true });
    if (ack) ap.disabled = !ack.checked;
  });
  const acts = v.permitted_actions || [];
  box.append(el("div", { class: "row" }, ap, acts.includes("reject") ? opButton(sec, op.id, "reject", "Reject plan", "danger") : null),
    el("p", { class: "muted" }, "To change the plan, use Request changes below. Approval covers this revision only."));
  return box;
}

// ---------- request form (Discover and app actions) ----------
function openRequest(card, a, action) {
  for (const f of card.querySelectorAll(".request")) f.remove();
  requestForm(card, { action, app: a });
}

// Reads the committed configuration for maintenance: the current manifest's
// operation and approved revision, the request it carried and the app's
// committed grants. Anything that cannot be established is reported, never guessed.
async function loadMaintenance(a) {
  const out = { problems: [], privateMode: typeof a.private === "boolean" ? a.private : null, grants: null, checks: [], conflicts: [], request: null, limits: null };
  try { out.grants = (await apiList("/grants?subject=" + encodeURIComponent(a.id))).filter(g => g.state === "committed"); } catch (e) { out.problems.push("Current access could not be read: " + e.message); }
  const man = a.manifest;
  out.appRouteId = man && man.provider_route ? man.provider_route.route_id : undefined;
  if (!man || !man.operation_id) { out.problems.push("No committed installation record was found."); return out; }
  let v, pr;
  try { v = await api("GET", "/operations/" + encodeURIComponent(man.operation_id)); } catch (e) { out.problems.push("The operation that installed the current version could not be read: " + e.message); return out; }
  const op = v.operation;
  if (op.app_id !== a.id) { out.problems.push("The installation record belongs to a different app."); return out; }
  if (op.approved_revision !== man.revision) { out.problems.push("The installed revision does not match the approved plan."); return out; }
  try { pr = await api("GET", "/operations/" + encodeURIComponent(op.id) + "/proposal/" + man.revision); } catch (e) { out.problems.push("The approved plan could not be read: " + e.message); return out; }
  if (!op.request || !pr.proposal || pr.proposal.request_id !== op.request.request_id) { out.problems.push("The approved plan does not match its request."); return out; }
  out.request = op.request; out.limits = pr.proposal.limits;
  const byId = new Map();
  for (const c of [...(op.request.checks || []), ...(man.health_checks || [])].filter(c => c.mandatory)) {
    const k = { id: c.id, feature: c.feature, mandatory: true, kind: c.kind, fixture: c.fixture, expected: c.expected, http: null, cli: null };
    const list = byId.get(c.id) || [];
    if (!list.some(x => x.fixture === k.fixture && x.expected === k.expected)) list.push(k);
    byId.set(c.id, list);
  }
  for (const [id, list] of byId) { if (list.length === 1) out.checks.push(list[0]); else out.conflicts.push({ id, versions: list }); }
  if (!out.checks.length && !out.conflicts.length) out.problems.push("No saved checks were found.");
  return out;
}

async function requestForm(container, opts) {
  const gen = state.gen;
  const action = opts.action || "install", install = action === "install", a = opts.app;
  const holder = el("div", { class: "card request" }, status("Loading…"));
  container.append(holder);
  let routes, res, settings, mt = null;
  try {
    [routes, res, settings] = await Promise.all([getRoutes(), apiList("/resources"), api("GET", "/settings").catch(() => null)]);
    if (!install) mt = await loadMaintenance(a);
  } catch (e) {
    holder.replaceChildren(status("Could not load the form: " + e.message, "bad"), el("button", { type: "button", onclick: () => { holder.remove(); requestForm(container, opts); } }, "Try again"));
    return;
  }
  if (!current(gen) || !holder.isConnected) return;
  state.routes = routes; state.resources = res; state.policy = settings;
  holder.replaceChildren(buildRequest(opts, routes, res, settings, mt));
  const first = holder.querySelector("input:not([type=checkbox]), textarea");
  if (first) first.focus();
}

function buildRequest(opts, routes, res, settings, mt) {
  const action = opts.action || "install", install = action === "install", a = opts.app;
  const fallback = !install && (mt.problems.length > 0);
  const form = el("form", { class: "request", novalidate: true });
  const msgs = el("div", { class: "result", "aria-live": "polite" });
  const errs = [];
  form.append(el("div", { class: "row spread" }, el("h3", {}, install ? (opts.name ? "Install " + opts.name : "Assess an app") : (ACTION[action] + " " + a.name)),
    el("button", { type: "button", onclick: () => form.closest(".request.card") ? form.closest(".request.card").remove() : form.remove() }, "Close")));
  if (fallback) form.append(status("ATL could not establish this app's saved settings, so nothing is prefilled: " + mt.problems.join(" ") + " Review every choice below.", "warn"));

  // Target
  const name = el("input", { type: "text", value: opts.name || "", maxlength: "200" });
  const url = el("input", { type: "url", value: opts.url || "", placeholder: "https://", maxlength: "2000" });
  if (install) form.append(field("App name", name), field("Official website (optional)", url, opts.url ? "From the catalogue." : "If ATL cannot identify the official source it will ask you for it."));

  // Goal
  const goalText = { repair: a ? "Restore " + a.name + " so its previously verified features work again." : "", update: a ? "Update " + a.name + " while keeping its existing data and functionality." : "" }[action] || "";
  const goal = el("textarea", { maxlength: "4000", placeholder: install ? "For example: I want to ask questions about my PDF files." : action === "configure" ? "Describe what you want to change." : "" }, goalText);
  if (!install && mt.request) form.append(el("p", { class: "muted" }, "Previously requested: " + mt.request.goal));
  form.append(field(install ? "What would you like to do with it?" : action === "configure" ? "What would you like to change?" : "What should this do?", goal));

  // Checks
  const checkBox = el("fieldset", {}, el("legend", {}, "Check that it works"));
  form.append(checkBox);
  const newChecks = [];
  const usedIds = new Set(((mt && mt.checks) || []).map(c => c.id).concat(((mt && mt.conflicts) || []).map(c => c.id)));
  const addCheck = (required, intro) => {
    let n = 1; while (usedIds.has("c" + n)) n++;
    const id = "c" + n; usedIds.add(id);
    const fx = el("input", { type: "text", maxlength: "4000", placeholder: "For example: Use a public sample PDF containing the words 'blue bicycle'" });
    const ex = el("input", { type: "text", maxlength: "4000", placeholder: "For example: The app answers that the bicycle is blue" });
    const c = { id, fx, ex, required };
    newChecks.push(c);
    const wrap = el("div", { class: "check-item" }, intro ? el("p", { class: "muted" }, intro) : null, field("What should we try?", fx), field("What should happen?", ex));
    if (!required) wrap.append(el("button", { type: "button", onclick: () => { newChecks.splice(newChecks.indexOf(c), 1); wrap.remove(); } }, "Remove this check"));
    return wrap;
  };
  const savedChoice = {};
  if (!install && !fallback) {
    checkBox.append(el("p", {}, "These saved checks will be repeated:"), el("ul", {}, mt.checks.map(c => el("li", {}, c.feature + ": try " + c.fixture + " → expect " + c.expected))));
    for (const cf of mt.conflicts) {
      const grp = el("fieldset", {}, el("legend", {}, "Saved check " + cf.id + " has two different versions: choose one"));
      cf.versions.forEach((ver, i) => { const r = el("input", { type: "radio", name: "cf-" + cf.id, value: String(i) }); r.addEventListener("change", () => { savedChoice[cf.id] = ver; }); grp.append(el("label", { class: "check" }, r, "Try " + ver.fixture + " → expect " + ver.expected)); });
      checkBox.append(status("Two saved versions of the same check disagree. ATL will not pick one for you.", "warn"), grp);
    }
  } else {
    checkBox.append(el("p", { class: "muted" }, "Describe one simple test in everyday words. Use only public or sample material; no real private document is needed."), addCheck(true, null));
    const starter = el("button", { type: "button" }, "My only goal is to open the app: use a starter check");
    starter.addEventListener("click", () => { newChecks[0].fx.value = "Open the app's main page"; newChecks[0].ex.value = "The app's main page loads and shows the app's name"; });
    if (install) checkBox.append(starter, el("p", { class: "muted" }, "Chat example: try “Ask ‘What is 2 + 2?’ using a sample conversation” and expect “The app returns an answer of 4”."));
  }
  const extra = el("div");
  const changes = el("input", { type: "checkbox" });
  if (action === "configure" && !fallback) {
    changes.addEventListener("change", () => { if (changes.checked && !newChecks.length) extra.append(addCheck(true, "Describe a test for the new or changed behaviour.")); if (!changes.checked) { newChecks.length = 0; extra.replaceChildren(); } });
    checkBox.append(el("label", { class: "check" }, changes, "This changes what the app should do (add a test for it)"));
  }
  checkBox.append(extra);
  if (!install) checkBox.append(el("button", { type: "button", onclick: () => extra.append(addCheck(false, "Additional check")) }, "Add a check"));

  // Providers
  const eligible = routes.filter(installerEligible);
  const knownOnly = !settings || settings["policy.subscription_only"] !== "false";
  const instSel = el("select", {}, el("option", { value: "" }, eligible.length ? "Choose a provider" : "No provider is ready: connect one in Settings"),
    eligible.map(r => el("option", { value: r.id }, routeName(r) + " · " + r.model + (r.experimental ? " · experimental" : ""))),
    routes.filter(r => r.enabled && !installerEligible(r)).map(r => el("option", { value: r.id, disabled: true }, routeName(r) + " · not available: " + (r.connection !== "verified" ? CONNECTION[r.connection] || r.connection : "not allowed for the installation assistant"))));
  const prevInst = mt && mt.request && eligible.find(r => r.id === mt.request.installer_route_id);
  if (prevInst) instSel.value = prevInst.id;
  else if (install && eligible.length === 1 && eligible[0].kind !== "openrouter") instSel.value = eligible[0].id;
  const instHint = el("div");
  form.append(field("Installation assistant uses", instSel, "It stays fixed for this request and never switches to another provider."), instHint);
  if (mt && mt.request && !prevInst) form.append(status("The provider used last time is no longer available for the installation assistant; choose one.", "warn"));
  const appSel = el("select", {}, el("option", { value: "" }, "None (no AI credentials)"), routes.filter(r => r.enabled).map(r => el("option", { value: r.id }, routeName(r) + " · " + r.model)));
  let appBlocked = false;
  if (mt && mt.appRouteId !== undefined && !fallback) {
    if (mt.appRouteId === null) appSel.value = "";
    else if (routes.some(r => r.enabled && r.id === mt.appRouteId)) appSel.value = mt.appRouteId;
    else { appBlocked = true; appSel.prepend(el("option", { value: "__unset" }, "Choose: the previous provider is disabled or missing")); appSel.value = "__unset"; }
  } else if (fallback) { appSel.prepend(el("option", { value: "__unset" }, "Choose explicitly")); appSel.value = "__unset"; }
  form.append(field("AI used by this app", appSel, "Separate from the installation assistant. Only the selected provider's credential is given to the app, and only if the plan asks for it."));
  if (appBlocked) form.append(status("This app used a provider that is now disabled or missing. Choose how it should continue; ATL will not substitute one.", "bad"));

  // Privacy
  const priv = el("input", { type: "checkbox" });
  if (install) {
    form.append(el("label", { class: "check" }, priv, "Keep this app's processing on this computer (limitations apply)"),
      details("What this means", "", false, el("p", {}, "The app gets no internet access and no cloud AI credentials, and you use it through ATL's own view. The installation assistant may still use a cloud provider to research and plan, and ATL shows you any private text before it is sent."), el("p", {}, "ATL 0.1.0 is not fully private.")));
  } else {
    form.append(mt.privateMode === null ? status("The app's privacy mode could not be read, so this request cannot be sent.", "bad")
      : el("p", {}, "Privacy mode (unchanged): " + (mt.privateMode ? "kept on this computer" : "may use the internet and cloud AI") + ". ATL 0.1.0 is not fully private."));
  }

  // Resources
  const curGrants = new Map(((mt && mt.grants) || []).map(g => [g.resource_id, g]));
  const offerable = res.filter(r => ["folder", "model", "device", "endpoint"].includes(r.kind));
  const resBoxes = offerable.map(r => {
    const g = curGrants.get(r.id);
    const cb = el("input", { type: "checkbox", value: r.id, checked: !!g && !fallback });
    cb.addEventListener("change", syncPrivateWarn);
    return el("label", { class: "check" }, cb, r.label + " (" + r.kind + ", " + r.sensitivity + ")" + (g ? " · currently: " + (MODE[g.mode] || g.mode) : ""));
  });
  const privWarn = el("div");
  const missing = [];
  if (mt && mt.grants) for (const g of mt.grants) if (!g.resource_id.startsWith("new-volume:") && !offerable.some(r => r.id === g.resource_id) && !res.some(r => r.id === g.resource_id)) missing.push(g.resource_id);
  if (mt && mt.request) for (const id of mt.request.resource_ids || []) if (!res.some(r => r.id === id) && !missing.includes(id)) missing.push(id);
  form.append(el("fieldset", {}, el("legend", {}, "Files and models it may use"),
    resBoxes.length ? resBoxes : el("p", { class: "muted" }, "No folders or models registered yet (Workspace)."),
    missing.length ? status("Previously offered but no longer available, so not offered again: " + missing.join(", "), "warn") : null,
    el("p", { class: "muted" }, "Ticking a box only offers it. The plan states what it actually wants, and you approve that separately."), privWarn));
  syncPrivateWarn();
  function syncPrivateWarn() {
    const sel = resBoxes.map(l => l.querySelector("input")).filter(c => c.checked).map(c => res.find(r => r.id === c.value));
    privWarn.replaceChildren(sel.some(r => r && r.sensitivity === "private") ? status("A private item is selected. Apps that can reach the internet or a cloud AI provider cannot receive it, and any private text sent to the installation assistant is shown to you for exact release first.", "warn") : "");
  }

  // Limits
  const L = mt && !fallback ? mt.limits : null;
  const cur = (L && L.currency) || "USD";
  const num = (attrs, raw, conv) => { const i = el("input", Object.assign({ type: "text", inputmode: "decimal" }, attrs)); if (L) i.value = raw === null || raw === undefined ? "" : conv(raw); i.addEventListener("input", () => { i.dataset.edited = "1"; }); return i; };
  const mem = num({ placeholder: "optional" }, L && L.memory_max_bytes, x => String(x / 1048576));
  const cpu = num({ placeholder: "optional" }, L && L.cpu_max_millis, x => String(x / 1000));
  const dur = num({}, L && L.duration_max_seconds, String);
  if (!L) dur.value = "1800";
  const dl = num({ placeholder: "optional" }, L && L.download_max_bytes, x => String(x / 1e6));
  const spend = num({}, L ? L.spend_max_micros : 0, x => money(x, "").trim());
  if (!L) spend.value = "0";
  const spendAck = el("input", { type: "checkbox" });
  const spendAckLabel = el("span");
  const spendAckWrap = el("label", { class: "check" }, spendAck, spendAckLabel);
  const syncSpend = () => {
    const m = toMicros(spend.value);
    spendAckWrap.hidden = !(m > 0);
    spendAckLabel.textContent = m > 0 ? "I allow spending up to exactly " + money(m, cur) + " for this request" : "";
  };
  spend.addEventListener("input", () => { spendAck.checked = false; syncSpend(); });
  syncSpend();
  const spendField = el("div", {}, field("Spend allowance (" + cur + ")", spend, "Zero blocks pay-per-use providers. A pay-per-use key is usable only if its provider-enforced remaining cap is no larger than this allowance."), spendAckWrap);
  const spendHome = el("div"), spendPaid = el("div");
  const feature = el("input", { type: "text", value: "Requested task", maxlength: "200" });
  const kind = el("select", {}, [["interactive", "Let the installation assistant choose (recommended)"], ["http", "Web request (http)"], ["cli", "Command (cli)"]].map(([k, t]) => el("option", { value: k }, t)));
  const adv = details("Advanced limits and technical check settings", "", false,
    (install || fallback) ? el("div", {}, field("Feature name", feature), field("Check kind", kind, "The installation assistant constructs the actual test and may choose another supported kind; your test description and expected result stay unchanged.")) : null,
    field("Memory ceiling (MiB)", mem), field("CPU ceiling (cores)", cpu, "Enforced by the container engine."), field("Time limit for the operation (seconds)", dur), field("Download ceiling (MB)", dl, "Enforced, or the plan is refused."),
    el("p", { class: "muted" }, "A hard limit on stored data is not offered: this engine cannot enforce one on app volumes, so estimates are shown instead."), spendHome);
  form.append(spendPaid, adv);
  const syncPaid = () => {
    const ir = routeById(instSel.value), ar = routeById(appSel.value);
    const paid = (ir && ir.kind === "openrouter") || (ar && ar.kind === "openrouter");
    (paid ? spendPaid : spendHome).append(spendField);
    instHint.replaceChildren();
    if (ir && ir.experimental) instHint.append(status("Experimental provider: billing basis unknown." + (knownOnly ? " Your known-billing policy blocks it for the installation assistant." : ""), "warn"));
    if (ir && ir.kind === "openrouter") instHint.append(status("Pay-per-use: with a zero spend allowance this provider is blocked." + (ir.cap ? " Provider cap " + money(ir.cap.limit_micros, ir.cap.currency) + ", remaining " + money(ir.cap.remaining_micros, ir.cap.currency) + " (" + ir.quota_state + ")." : ""), "warn"));
  };
  instSel.addEventListener("change", syncPaid); appSel.addEventListener("change", syncPaid); syncPaid();

  const review = el("input", { type: "checkbox" });
  if (fallback) form.append(el("label", { class: "check" }, review, "I have reviewed the provider, files and models, limits and checks above"));
  form.append(el("p", { class: "muted" }, "Use only public or sample test material. Don't enter passwords, keys or private file contents here."));
  const submit = el("button", { type: "submit", class: "primary" }, install ? "Start assessment" : "Ask for a " + action + " plan");
  form.append(submit, msgs);

  form.addEventListener("submit", async ev => {
    ev.preventDefault();
    errs.length = 0;
    const g = goal.value.trim();
    if (!g) errs.push(install ? "Describe what you would like to do with the app." : "Describe what this request should do.");
    if (install && !name.value.trim() && !url.value.trim()) errs.push("Enter the app's name or official website.");
    for (const c of newChecks) if (c.required || c.fx.value.trim() || c.ex.value.trim()) if (!c.fx.value.trim() || !c.ex.value.trim()) errs.push("Describe both what to try and what should happen.");
    if (!install && !fallback) for (const cf of mt.conflicts) if (!savedChoice[cf.id]) errs.push("Choose a version for saved check " + cf.id + ".");
    if (!instSel.value) errs.push("Choose the provider for the installation assistant.");
    if (appSel.value === "__unset") errs.push("Choose the AI used by this app.");
    if (!install && mt.privateMode === null) errs.push("The app's privacy mode is unknown; refresh and try again.");
    if (!install && mt.grants === null) errs.push("The app's current access is unknown; refresh and try again.");
    if (fallback && !review.checked) errs.push("Confirm that you reviewed every choice.");
    const conv = (input, raw, f, label) => {
      if (L && !input.dataset.edited) return raw;
      const s = input.value.trim();
      if (!s) return null;
      const x = Number(s);
      if (!Number.isFinite(x) || x <= 0) { errs.push(label + " must be a positive number."); return null; }
      return f(x);
    };
    const limits = {
      memory_max_bytes: conv(mem, L && L.memory_max_bytes, x => Math.round(x * 1048576), "Memory ceiling"),
      cpu_max_millis: conv(cpu, L && L.cpu_max_millis, x => Math.round(x * 1000), "CPU ceiling"),
      duration_max_seconds: conv(dur, L && L.duration_max_seconds, x => Math.round(x), "Time limit"),
      download_max_bytes: conv(dl, L && L.download_max_bytes, x => Math.round(x * 1e6), "Download ceiling"),
      writable_max_bytes: L ? L.writable_max_bytes : null,
      spend_max_micros: L && !spend.dataset.edited ? L.spend_max_micros : toMicros(spend.value),
      currency: cur,
    };
    if (limits.spend_max_micros === null) errs.push("Spend allowance must be an amount with at most six decimal places.");
    else if (limits.spend_max_micros > 0 && !spendAck.checked) errs.push("Confirm the exact spend allowance.");
    if (!L && limits.duration_max_seconds === null) errs.push("Enter a time limit.");
    if (errs.length) { msgs.replaceChildren(status(errs.join(" "), "bad")); announce(errs[0]); return; }
    let checks;
    if (install || fallback) {
      checks = newChecks.filter(c => c.fx.value.trim()).map((c, i) => ({ id: c.id, feature: i === 0 ? (feature.value.trim() || "Requested task") : "Requested change", mandatory: true, kind: i === 0 ? kind.value : "interactive", fixture: c.fx.value.trim(), expected: c.ex.value.trim(), http: null, cli: null }));
    } else {
      checks = mt.checks.concat(mt.conflicts.map(cf => savedChoice[cf.id])).concat(newChecks.filter(c => c.fx.value.trim()).map(c => ({ id: c.id, feature: "Requested change", mandatory: true, kind: "interactive", fixture: c.fx.value.trim(), expected: c.ex.value.trim(), http: null, cli: null })));
    }
    const body = { action, goal: g, installer_route_id: instSel.value,
      app_route_policy: { route_id: appSel.value || null, require_known_billing: true },
      resource_ids: resBoxes.map(l => l.querySelector("input")).filter(c => c.checked).map(c => c.value),
      checks, limits, private: install ? priv.checked : mt.privateMode };
    if (install) { body.name = name.value.trim(); body.official_url = url.value.trim(); } else { body.app_id = a.id; }
    const raw = JSON.stringify(body);
    const scope = "create:" + (install ? "install" : a.id + ":" + action);
    const gen = state.gen;
    try {
      submit.disabled = true;
      msgs.replaceChildren(status("Sending…"));
      const r = await api("POST", "/operations", undefined, { "Idempotency-Key": idemFor(scope, raw) }, raw);
      delete state.idem[scope];
      announce("Request recorded.");
      if (!current(gen)) return; // the owner has moved on; never pull them back
      state.openOp = r.operation_id;
      const holder = form.closest(".request.card");
      if (holder) holder.remove();
      if (state.page === "apps") { refreshAppList(); showOperation(r.operation_id, { force: true, scroll: true }); } else go("apps");
    } catch (e) {
      msgs.replaceChildren(status(e.uncertain ? "ATL could not confirm whether the request was recorded (" + e.message + "). Sending the same form again is safe: it reuses the same request. Changing anything creates a new request." : e.message, "bad"),
        e.op ? el("button", { type: "button", onclick: () => { state.openOp = e.op; go("apps"); } }, "Show that operation") : null);
    } finally { submit.disabled = false; }
  });
  return form;
}

// ---------- Discover ----------
async function pageDiscover() {
  const gen = state.gen;
  const m = main();
  const pre = state.discover || {}; state.discover = null;
  const q = el("input", { type: "search", "aria-label": "Search suggestions", placeholder: "Search by name or use", value: pre.q || "" });
  const cat = el("select", { "aria-label": "Category" }, el("option", { value: "" }, "All categories"));
  const use = el("select", { "aria-label": "Use case" }, el("option", { value: "" }, "All uses"));
  const results = el("div", { class: "grid" });
  const formSlot = el("div");
  m.replaceChildren(el("h2", {}, "Discover"),
    el("p", { class: "muted" }, "Suggestions are a starting point. Being listed does not mean ATL can install an app; the assessment finds out."),
    el("div", { class: "row" }, el("button", { type: "button", class: "primary", onclick: () => { formSlot.replaceChildren(); requestForm(formSlot, {}); } }, "Assess any app")), formSlot,
    el("div", { class: "row filters" }, q, cat, use), results, registerCard());
  let all;
  try { all = (await api("GET", "/catalogue?q=")).entries || []; } catch (e) { if (current(gen)) results.replaceChildren(status("Could not load suggestions: " + e.message, "bad")); return; }
  if (!current(gen)) return;
  for (const c of [...new Set(all.map(e => e.category))].sort()) cat.append(el("option", { value: c, selected: c === pre.category }, c));
  for (const u of [...new Set(all.flatMap(e => e.use_cases))].sort()) use.append(el("option", { value: u }, u));
  let seq = 0;
  async function search() {
    const n = ++seq;
    let entries = all;
    if (q.value.trim()) { try { entries = (await api("GET", "/catalogue?q=" + encodeURIComponent(q.value))).entries || []; } catch (e) { if (n === seq && current(gen)) results.replaceChildren(status(e.message, "bad")); return; } }
    if (n !== seq || !current(gen)) return;
    entries = entries.filter(e => (!cat.value || e.category === cat.value) && (!use.value || e.use_cases.includes(use.value)));
    results.replaceChildren(...entries.map(e => el("div", { class: "card" }, el("h3", {}, e.name), el("div", { class: "muted" }, e.category), el("p", {}, e.description),
      el("div", { class: "muted" }, "Good for: " + e.use_cases.join(", ")), el("div", { class: "muted url" }, e.official_url + (e.link_verified ? "" : " (link not yet verified)")),
      el("button", { type: "button", onclick: () => { formSlot.replaceChildren(); requestForm(formSlot, { name: e.name, url: e.official_url }); formSlot.scrollIntoView({ block: "start" }); } }, "Assess and install…"))));
    if (!entries.length) results.append(el("p", { class: "muted" }, "No suggestions match. You can still assess any app by name or website."));
  }
  q.addEventListener("input", () => timer("search", search, 200));
  cat.addEventListener("change", search); use.addEventListener("change", search);
  search();
}

function registerCard() {
  const box = el("details", { class: "card" }, el("summary", {}, "Add a website shortcut or an app you already have"));
  const slot = el("div");
  const show = kind => {
    const name = el("input", { type: "text", maxlength: "200" });
    const url = el("input", { type: "url", placeholder: kind === "shortcut" ? "https://" : "optional: http://127.0.0.1:port" });
    const launcher = el("input", { type: "text", placeholder: "/path/to/the/app's launcher" });
    const derive = () => {
      if (name.dataset.edited) return;
      let n = "";
      try { if (url.value) n = new URL(url.value).hostname; } catch (_) { n = ""; }
      if (kind === "external" && launcher.value.trim()) n = launcher.value.trim().split(/[\\/]/).filter(Boolean).pop() || n;
      name.value = n;
    };
    name.addEventListener("input", () => { name.dataset.edited = "1"; });
    url.addEventListener("input", derive); launcher.addEventListener("input", derive);
    const b = el("button", { type: "button", class: "primary" }, kind === "shortcut" ? "Add shortcut" : "Register app");
    const f = el("div", { class: "card" });
    b.addEventListener("click", () => act(f, () => api("POST", "/apps/register", { kind, name: name.value.trim(), url: url.value.trim(), launcher: kind === "external" ? launcher.value.trim() : "" }), "Registered. It appears in My apps as not managed by ATL.", b));
    f.append(kind === "shortcut" ? field("Website address", url) : field("Launcher (absolute path)", launcher, "The program or script you already use to start it."),
      kind === "external" ? field("Local address (optional)", url) : null, field("Name", name, "Filled in for you; you can change it."), b);
    slot.replaceChildren(f);
  };
  box.append(el("p", { class: "muted" }, "ATL does not isolate, uninstall or revoke provider access for these. Removing one only unregisters it."),
    el("div", { class: "row" }, el("button", { type: "button", onclick: () => show("shortcut") }, "Add website shortcut"), el("button", { type: "button", onclick: () => show("external") }, "Register existing app")), slot);
  return box;
}

// ---------- Workspace ----------
async function pageWorkspace() {
  const gen = state.gen;
  const m = main();
  m.replaceChildren(el("h2", {}, "Workspace"), status("Loading…"));
  let w, apps;
  try { [w, apps] = await Promise.all([api("GET", "/workspace"), apiList("/apps")]); } catch (e) { if (current(gen)) m.replaceChildren(el("h2", {}, "Workspace"), status(e.message, "bad")); return; }
  if (!current(gen)) return;
  state.resources = w.resources; state.apps = apps;
  const eng = w.engine || {};
  const folders = w.resources.filter(r => r.kind === "folder");
  const modelRes = w.resources.filter(r => r.kind === "model");
  const cap = w.capacity || {};
  const storage = el("section", { class: "card" }, el("h3", {}, "Storage"),
    kv([["Free space", bytes(cap.guest_free_bytes) + " (measured inside the container engine's storage)" + (cap.host_note ? ". " + cap.host_note : "")],
      ["Model files", modelRes.length ? modelRes.map(r => { const g = (w.models || []).find(x => x.path === r.location); return r.label + " " + bytes(g ? g.size_bytes : r.detail && r.detail.size_bytes); }).join("; ") : "none registered"]]),
    w.image_usage_error ? status("Container image sizes could not be read: " + w.image_usage_error, "warn")
      : el("div", {}, el("strong", {}, "Container images"), el("ul", {}, (w.image_usage || []).map(i => el("li", {}, i.repository + ":" + i.tag + " · " + bytes(i.size)))),
        el("p", { class: "muted" }, "Images share layers, so their sizes are not added together. " + w.note),
        details("Shared and unique layers", "", false, el("div", { class: "table-wrap" }, el("table", {}, el("tr", {}, el("th", {}, "Image"), el("th", {}, "Size"), el("th", {}, "Shared"), el("th", {}, "Unique")),
          (w.image_usage || []).map(i => el("tr", {}, el("td", {}, i.repository + ":" + i.tag), el("td", {}, bytes(i.size)), el("td", {}, bytes(i.shared_size)), el("td", {}, bytes(i.unique_size)))))))),
    details("Engine and hardware", "", false, eng.reachable ? kv([["Engine", "Docker Engine " + eng.server_version], ["Platform", eng.os + "/" + eng.arch], ["Location", eng.local ? "this computer" : "remote"]]) : status("Engine not reachable", "bad"),
      el("ul", {}, w.resources.filter(r => r.kind === "device").map(r => el("li", {}, r.label + " (" + r.location + ")")))));
  m.replaceChildren(el("h2", {}, "Workspace"), storage, folderCard(folders), modelCard(modelRes, w.models || []), accessCard(w, apps), transferCard(folders));
}

function folderCard(folders) {
  const c = el("section", { class: "card" }, el("h3", {}, "Folders"));
  c.append(folders.length ? el("ul", {}, folders.map(f => el("li", {}, f.label + " · " + f.sensitivity, details("Location", "", false, el("code", {}, f.location))))) : el("p", { class: "muted" }, "No folders yet."));
  const slot = el("div");
  const form = existing => {
    const lab = el("input", { type: "text", maxlength: "200" });
    const path = el("input", { type: "text", placeholder: "/home/you/Documents/project" });
    const sens = el("select", {}, ["normal", "private", "public"].map(s => el("option", { value: s }, s[0].toUpperCase() + s.slice(1))));
    const sensHint = el("div", { class: "muted" }, SENSITIVITY.normal);
    sens.addEventListener("change", () => { sensHint.textContent = SENSITIVITY[sens.value]; });
    path.addEventListener("input", () => { if (!lab.dataset.edited) lab.value = path.value.trim().split(/[\\/]/).filter(Boolean).pop() || ""; });
    lab.addEventListener("input", () => { lab.dataset.edited = "1"; });
    const b = el("button", { type: "button", class: "primary" }, existing ? "Use this folder" : "Create folder");
    const f = el("div", { class: "card" });
    b.addEventListener("click", async () => {
      if (existing && !path.value.trim()) { f.append(status("Enter the folder's full path.", "bad")); return; }
      if (!lab.value.trim()) { f.append(status("Enter a name.", "bad")); return; }
      if (await act(f, () => api("POST", "/resources/folders", { label: lab.value.trim(), path: existing ? path.value.trim() : "", sensitivity: sens.value }), "Folder added.", b)) pageWorkspace();
    });
    f.append(existing ? field("Full path of the folder", path, "In your file manager, open the folder and copy its location (for example from the address bar or the folder's properties).") : el("p", { class: "muted" }, "ATL creates an empty folder in its data folder."),
      field("Name", lab, existing ? "Filled in from the path; you can change it." : null), field("How sensitive is it?", sens), sensHint, b);
    slot.replaceChildren(f);
  };
  c.append(el("div", { class: "row" }, el("button", { type: "button", onclick: () => form(false) }, "Create a new folder"), el("button", { type: "button", onclick: () => form(true) }, "Use an existing folder")), slot);
  return c;
}

function modelCard(models, gguf) {
  const c = el("section", { class: "card" }, el("h3", {}, "Models"));
  c.append(models.length ? el("ul", {}, models.map(r => { const g = gguf.find(x => x.path === r.location); return el("li", {}, r.label + " · " + bytes(g ? g.size_bytes : r.detail && r.detail.size_bytes) + (g ? " · " + (g.architecture || "") + " " + (g.quantisation || "") : ""), details("Location", "", false, el("code", {}, r.location))); }))
    : el("p", { class: "muted" }, "No model files registered."));
  const mp = el("input", { type: "text", placeholder: "/home/you/models/model.gguf" });
  const b = el("button", { type: "button" }, "Add existing model file (no copy)");
  b.addEventListener("click", async () => { if (!mp.value.trim()) { c.append(status("Enter the model file's full path.", "bad")); return; } if (await act(c, () => api("POST", "/models/import", { path: mp.value.trim(), copy: false }), "Model registered.", b)) pageWorkspace(); });
  c.append(field("Full path of a model file you already have", mp, "Copy the file's location from your file manager. ATL registers it read-only where it is; it is not copied or downloaded. GGUF details are read when present."), b,
    el("p", {}, "Next step: to use a model, install a local model server, then connect it in Settings as a Local model provider."),
    el("button", { type: "button", onclick: () => { state.discover = { category: "Local inference" }; go("discover"); } }, "Install a local model server"));
  return c;
}

function accessCard(w, apps) {
  const ids = Object.keys(w.matrix);
  const c = el("section", { class: "card" }, el("h3", {}, "Which apps can use each folder and model"));
  if (!ids.length) { c.append(el("p", { class: "muted" }, "No managed apps.")); return c; }
  const appOf = id => apps.find(a => a.id === id);
  const head = el("tr", {}, el("th", {}, "Folder / model"), ids.map(id => {
    const a = appOf(id);
    const can = a && a.state === "ready" && (a.actions || []).includes("configure");
    return el("th", {}, a ? a.name : id, can ? el("div", {}, el("button", { type: "button", class: "link", onclick: () => { state.pending = { appId: id, action: "configure" }; go("apps"); } }, "Change access")) : null);
  }));
  const t = el("table", {}, head);
  for (const r of w.resources.filter(r => r.kind === "folder" || r.kind === "model")) {
    t.append(el("tr", {}, el("td", {}, r.label + " (" + r.sensitivity + ")"), ids.map(a => {
      const cell = w.matrix[a][r.id] || { desired: "none", observed: "unknown" };
      if (cell.desired === cell.observed) return el("td", {}, MODE[cell.desired] || cell.desired);
      return el("td", {}, "Approved: " + (MODE[cell.desired] || cell.desired), el("br"), "Actual: " + (MODE[cell.observed] || cell.observed),
        cell.drift ? badge("differs from approval", "bad") : cell.observed === "unknown" ? badge("not observed", "warn") : badge("differs", "warn"));
    })));
  }
  c.append(el("div", { class: "table-wrap" }, t), el("p", { class: "muted" }, "Access changes go through a Configure plan that you approve."));
  return c;
}

// Source listing is automatic; Preview and Copy are explicit. Any selection
// change discards the reviewed preview, and late responses are ignored.
function transferCard(folders) {
  const gen = state.gen;
  const box = el("section", { class: "card" }, el("h3", {}, "Copy files between folders"), el("p", { class: "muted" }, "Copying never deletes the original and never overwrites a file in the destination."));
  const opt = () => [el("option", { value: "" }, "Choose a folder"), folders.map(f => el("option", { value: f.id }, f.label + " (" + f.sensitivity + ")"))];
  const src = el("select", {}, opt()), dst = el("select", {}, opt());
  const files = el("div", { class: "files" });
  const prevBtn = el("button", { type: "button", class: "primary", disabled: true }, "Preview copy");
  const review = el("div", { "aria-live": "polite" });
  let listSeq = 0, prevSeq = 0, pending = false;
  const selected = () => [...files.querySelectorAll("input:checked")].map(c => c.value);
  const sync = () => { prevBtn.disabled = pending || !src.value || !dst.value || src.value === dst.value || !selected().length; };
  const invalidate = () => { prevSeq++; pending = false; review.replaceChildren(); clearTimeout(state.timers.expiry); sync(); };
  const list = async () => {
    const n = ++listSeq;
    invalidate();
    if (!src.value) { files.replaceChildren(); return; }
    files.replaceChildren(status("Listing files…"));
    try {
      const fs = await apiList("/folders/" + src.value + "/files");
      if (n !== listSeq || !current(gen)) return;
      files.replaceChildren(...(fs.length ? fs.map(f => el("label", { class: "check" }, el("input", { type: "checkbox", value: f.path, onchange: invalidate }), f.path + " (" + bytes(f.bytes) + ")")) : [el("p", { class: "muted" }, "This folder has no files.")]));
    } catch (e) { if (n === listSeq && current(gen)) files.replaceChildren(status("Could not list files: " + e.message, "bad")); }
    sync();
  };
  src.addEventListener("change", list);
  dst.addEventListener("change", invalidate);
  const refresh = el("button", { type: "button" }, "Refresh list");
  refresh.addEventListener("click", list);
  prevBtn.addEventListener("click", async () => {
    const n = ++prevSeq;
    pending = true; sync();
    review.replaceChildren(status("Preparing preview…"));
    let p;
    try { p = await api("POST", "/transfers/preview", { source_resource: src.value, dest_resource: dst.value, files: selected() }); } catch (e) {
      if (n === prevSeq) { pending = false; review.replaceChildren(status("Preview failed: " + e.message, "bad")); sync(); }
      return;
    }
    if (n !== prevSeq || !current(gen)) return;
    pending = false; sync();
    const copy = el("button", { type: "button", class: "primary" }, "Copy");
    const exp = Date.parse(p.expires_at);
    const expire = () => { copy.disabled = true; review.append(status("This preview has expired. Preview again.", "warn")); };
    if (exp && exp > Date.now()) timer("expiry", expire, exp - Date.now()); else if (exp) setTimeout(expire);
    copy.addEventListener("click", async () => {
      if (n !== prevSeq || (exp && Date.now() > exp)) { copy.disabled = true; return; }
      const r = await act(review, () => api("POST", "/transfers/" + p.id + "/confirm", { digest: p.digest }), "Copied.", copy);
      if (r) { copy.disabled = true; list(); }
      else copy.disabled = true; // a rejected copy needs a fresh preview
    });
    review.replaceChildren(el("div", { class: "card" }, el("h4", {}, "Copy " + p.items.length + " file(s) from " + p.source_label + " to " + p.dest_label + "?"),
      p.disclosure ? status("Disclosure: the source is private and an app that can reach the internet or cloud AI can read the destination. Only this exact copy is released.", "warn") : null,
      el("ul", {}, p.items.map(i => el("li", {}, i.source + " → " + i.dest + " (" + bytes(i.bytes) + ")" + (i.renamed ? ": renamed, the existing file is kept" : "")))),
      kv([["Total", bytes(p.total_bytes)], ["Apps that can read the destination", p.recipients.length ? p.recipients.map(r => (state.apps.find(a => a.id === r.app_id) || { name: r.app_id }).name + " (" + (MODE[r.mode] || r.mode) + (r.cloud_capable ? ", can reach the internet or cloud AI" : "") + ")").join(", ") : "none"], ["Preview expires", p.expires_at]]),
      el("p", { class: "muted" }, "If the files or the apps that can read them change, ATL refuses the copy and you preview again."), copy));
  });
  box.append(field("From", src), el("div", { class: "row" }, refresh), files, field("To", dst), prevBtn, review);
  return box;
}

// ---------- Settings ----------
async function pageSettings() {
  const gen = state.gen;
  const m = main();
  m.replaceChildren(el("h2", {}, "Settings"), status("Loading…"));
  let routes, s, eps;
  try { [routes, s, eps] = await Promise.all([getRoutes(), api("GET", "/settings"), apiList("/resources?kind=endpoint").catch(() => [])]); } catch (e) { if (current(gen)) m.replaceChildren(el("h2", {}, "Settings"), status(e.message, "bad")); return; }
  if (!current(gen)) return;
  state.routes = routes; state.policy = s;
  const qual = await evidenceCard(routes);
  if (!current(gen)) return;
  m.replaceChildren(el("h2", {}, "Settings"), el("h3", {}, "AI providers"),
    el("p", { class: "muted" }, "The installation assistant and each app use providers you choose. ATL never switches to another provider if one fails. Turning a provider off stops AI work at once; Stop and Remove keep working."),
    ...routes.map(providerCard), connectCard(eps, routes),
    el("details", { class: "card" }, el("summary", {}, "Advanced: policy and research"), policyCard(s)),
    el("details", { class: "card" }, el("summary", {}, "Advanced: diagnostics"), el("p", { class: "muted" }, "A redacted report for troubleshooting. Credentials are removed."),
      el("button", { type: "button", onclick: () => window.open("/api/v1/diagnostics", "_blank", "noopener") }, "Export redacted diagnostics")),
    el("details", { class: "card" }, el("summary", {}, "Advanced: qualification"), qual));
}

// Explicit consent before a test that may be charged (OpenRouter). Shows the
// route and its current cap; onConfirm runs only after the owner confirms.
function paidTestConsent(r, onConfirm) {
  const box = el("div", { class: "card consent" });
  const ack = el("input", { type: "checkbox" });
  const go = el("button", { type: "button", class: "primary", disabled: true }, "Run the paid test");
  ack.addEventListener("change", () => { go.disabled = !ack.checked; });
  go.addEventListener("click", async () => { go.disabled = true; ack.disabled = true; await onConfirm(go); box.remove(); });
  box.append(el("p", {}, "The connection test sends a short paid request to " + routeName(r) + " (" + r.model + ")."), capView(r),
    el("label", { class: "check" }, ack, "I accept that the test is a paid request charged to this key"),
    el("div", { class: "row" }, go, el("button", { type: "button", onclick: () => box.remove() }, "Cancel")));
  return box;
}

function capView(r) {
  if (!r.cap) return status("No provider-enforced spending cap has been read yet. A pay-per-use key is unusable without one.", "warn");
  return status("Provider-enforced cap " + money(r.cap.limit_micros, r.cap.currency) + " · remaining " + (r.cap.remaining_micros === null ? "Unknown" : money(r.cap.remaining_micros, r.cap.currency)) + " · reading " + r.quota_state + ". The cap is shared by everything using this key; it is not a per-operation budget.", r.quota_state === "known" ? "" : "warn");
}

function providerCard(r) {
  const c = el("section", { class: "card", "data-key": r.id });
  c.append(el("div", { class: "row" }, el("h3", {}, routeName(r)), badge(PROVIDER[r.kind] || r.kind), badge(r.enabled ? "active" : "not active", r.enabled ? "ok" : ""),
    badge(CONNECTION[r.connection] || r.connection, r.connection === "verified" ? "ok" : "warn"), r.experimental ? badge("experimental", "warn") : null),
  el("div", {}, "Model: " + r.model), el("div", { class: "muted" }, "Billing: " + r.billing_basis),
  el("div", { class: "muted" }, "Allowed for: " + ((r.consumers || []).map(x => x === "installer" ? "installation assistant" : x === "personal" ? "personal assistant" : "an app").join(", ") || "nothing yet")));
  if (r.kind === "openrouter") c.append(capView(r));
  if (r.endpoint) c.append(details("Connection details", "", false, el("code", {}, r.endpoint)));
  const slot = el("div");
  const call = async (path, msg, body, btn) => { const x = await act(c, () => api("POST", "/routes/" + r.id + path, body), msg, btn); if (x) timer("settings", pageSettings, 600); return x; };
  if (!r.enabled) slot.append(el("button", { type: "button", class: "primary", onclick: () => guidedSetup(r, slot) }, "Continue setup"));
  const sec = el("div", { class: "row" });
  const btn = (label, fn, kind) => { const b = el("button", { type: "button", class: kind || "" }, label); b.addEventListener("click", () => fn(b)); return b; };
  sec.append(btn("Check connection", b => {
    if (r.kind !== "openrouter") return call("/check", "Connection checked.", undefined, b);
    for (const x of c.querySelectorAll(".consent")) x.remove();
    b.after(paidTestConsent(r, () => call("/check", "Connection checked.", undefined, b)));
  }));
  for (const who of ["installer", "personal"]) if (!(r.consumers || []).includes(who)) sec.append(btn("Allow for " + (who === "installer" ? "installation assistant" : "personal assistant"), b => call("/consumers", "Allowed.", { consumer: who, approve: true }, b)));
  if (r.kind === "chatgpt_subscription" || r.kind === "claude_subscription") sec.append(btn("Sign out", async b => {
    const x = await act(c, () => api("POST", "/routes/" + r.id + "/sign-out"), "", b);
    if (x) c.append(status("Signed out on this computer. ATL has not confirmed that the provider revoked access; revoke it on the provider's website if needed.", "warn"), x.output ? el("pre", {}, x.output) : "");
  }));
  if (r.enabled) sec.append(btn("Turn off", b => call("/disable", "Turned off.", undefined, b), "danger"));
  else if (r.connection === "verified") sec.append(btn("Turn on", b => call("/enable", "Turned on.", undefined, b)));
  const revs = r.evidence.filter(e => e.kind === "revocation");
  if (revs.length) c.append(el("div", { class: "muted" }, "Provider-side revocation: " + revs[revs.length - 1].result));
  c.append(slot, details("More actions", "", false, sec, r.evidence.length ? details("History", "", false, el("ul", {}, r.evidence.slice(-10).reverse().map(e => el("li", {}, e.at + " " + e.kind + ": " + e.result + " " + e.detail)))) : null));
  return c;
}

const MODEL_HINT = {
  chatgpt_subscription: "Use a model name exactly as OpenAI's model documentation or your ChatGPT/Codex settings list it for your plan. ATL does not guess model names.",
  claude_subscription: "Use a model name exactly as Anthropic's model documentation lists it for your subscription. ATL does not guess model names.",
  openrouter: "Copy the model's identifier from its page on openrouter.ai (it looks like provider/model).",
  local: "Use the model name your local model server reports (see its documentation or its list of models).",
};

function connectCard(eps, routes) {
  const c = el("section", { class: "card" }, el("h3", {}, "Connect an AI provider"), el("p", { class: "muted" }, "Choose where the AI comes from."));
  const slot = el("div");
  const choices = [["chatgpt_subscription", "ChatGPT", "Uses your ChatGPT plan"], ["claude_subscription", "Claude", "Experimental; billing unknown"], ["openrouter", "OpenRouter", "Pay per use with a capped key"], ["local", "Local model", "Runs on this computer"]];
  const row = el("div", { class: "choices" });
  for (const [kind, label, sub] of choices) {
    const b = el("button", { type: "button", "aria-pressed": "false" }, el("strong", {}, label), el("span", { class: "muted" }, sub));
    b.addEventListener("click", () => { for (const x of row.children) x.setAttribute("aria-pressed", String(x === b)); slot.replaceChildren(providerForm(kind, eps, slot)); });
    row.append(b);
  }
  c.append(row, slot);
  return c;
}

function providerForm(kind, eps, slot) {
  const f = el("div", { class: "card" }, el("h4", {}, "Connect " + PROVIDER[kind]));
  const model = el("input", { type: "text", maxlength: "200" });
  const label = el("input", { type: "text", maxlength: "200", placeholder: PROVIDER[kind] });
  const ep = el("select", {}, el("option", { value: "" }, "Choose a local model server"), eps.map(r => el("option", { value: "http://" + r.location + "/v1" }, r.label + (r.sensitivity === "private" ? " (private)" : ""))));
  const epDetail = el("code", {});
  ep.addEventListener("change", () => { epDetail.textContent = ep.value || "none selected"; });
  if (kind === "claude_subscription") f.append(status("Experimental: ATL cannot verify how Claude subscription use is billed. Your known-billing policy may block it for the installation assistant.", "warn"));
  if (kind === "openrouter") f.append(el("p", { class: "muted" }, "You need an OpenRouter key with a spending limit set on openrouter.ai. ATL refuses keys without a provider-enforced cap."));
  f.append(field("Model", model, MODEL_HINT[kind]));
  const create = el("button", { type: "button", class: "primary" }, "Add " + PROVIDER[kind]);
  if (kind === "local") {
    if (!eps.length) {
      f.append(status("No local model server is installed yet. Install one first; ATL only connects to model servers it installed and verified.", "warn"),
        el("button", { type: "button", onclick: () => { state.discover = { category: "Local inference" }; go("discover"); } }, "Find a local model server"));
      create.disabled = true;
    } else f.append(field("Local model server", ep), details("Address", "", false, epDetail));
  }
  f.append(details("Name shown in ATL (optional)", "", false, field("Name", label)));
  const out = el("div");
  create.addEventListener("click", async () => {
    if (!model.value.trim()) { out.replaceChildren(status("Enter the model name.", "bad")); return; }
    if (kind === "local" && !ep.value) { out.replaceChildren(status("Choose a local model server.", "bad")); return; }
    const body = { kind, label: label.value.trim() || PROVIDER[kind], model: model.value.trim(), endpoint: kind === "local" ? ep.value : "" };
    create.disabled = true;
    out.replaceChildren(status("Adding…"));
    try {
      const r = normRoute(await api("POST", "/routes", body));
      slot.replaceChildren(status(routeName(r) + " added. It stays off until setup finishes.", "ok"));
      guidedSetup(r, slot, true);
    } catch (e) {
      if (!e.uncertain) { out.replaceChildren(status(e.message, "bad")); create.disabled = false; return; }
      // Uncertain: never create again automatically. Offer the persisted entries.
      const rs = await getRoutes().catch(() => null);
      const match = (rs || []).filter(r => !r.enabled && r.kind === body.kind && r.model === body.model && r.label === body.label);
      const pick = el("div", {});
      match.forEach((r, i) => pick.append(el("label", { class: "check" }, el("input", { type: "radio", name: "resume", value: r.id }), routeName(r) + " · " + r.model + " · added " + ((r.evidence[0] || {}).at || "") + " (" + r.id + ")")));
      const resume = el("button", { type: "button", class: "primary" }, "Resume setup of the selected provider");
      resume.addEventListener("click", () => { const sel = pick.querySelector("input:checked"); const r = sel && rs.find(x => x.id === sel.value); if (r) { slot.replaceChildren(); guidedSetup(r, slot, true); } });
      const again = el("button", { type: "button" }, "Add as a new provider anyway");
      again.addEventListener("click", () => { create.disabled = false; again.remove(); out.replaceChildren(status("Press Add again to create another entry.", "warn")); });
      out.replaceChildren(status("ATL could not confirm whether the provider was added (" + e.message + ").", "bad"),
        rs === null ? el("p", {}, "The provider list could not be read either. Reload Settings to check.") : match.length ? el("div", {}, el("p", {}, "Matching providers that are not active yet:"), pick, resume) : el("p", {}, "No matching provider was found."), again);
    }
  });
  f.append(create, out);
  return f;
}

// Guided setup of one route using the existing endpoints in order:
// credentials → allow installer + test → enable (only on a verified test).
function guidedSetup(r0, slot, keep) {
  let r = r0;
  let signedIn = r.connection === "verified";
  const box = el("div", { class: "card guided" });
  const msg = el("div", { class: "result", "aria-live": "polite" });
  const name = () => routeName(r);
  const latest = async () => { const rs = await getRoutes(); state.routes = rs; const x = rs.find(y => y.id === r.id); if (!x) throw new Error("This provider no longer exists."); r = x; return x; };
  const stateLine = () => el("p", { class: "muted" }, "Now: " + ((r.consumers || []).includes("installer") ? "allowed for the installation assistant" : "not yet allowed") + " · " + (CONNECTION[r.connection] || r.connection) + " · " + (r.enabled ? "active" : "not active"));
  const render = () => {
    box.replaceChildren(el("h4", {}, "Set up " + name()), stateLine());
    // Step 1: credentials.
    if (r.kind === "chatgpt_subscription" || r.kind === "claude_subscription") {
      const out = el("div");
      const sign = el("button", { type: "button" }, "Sign in with " + PROVIDER[r.kind]);
      sign.addEventListener("click", async () => { const x = await act(box, () => api("POST", "/routes/" + r.id + "/sign-in"), "", sign); if (x) out.replaceChildren(el("p", {}, "Follow these instructions from the provider, then continue:"), el("pre", {}, x.output)); });
      const cont = el("button", { type: "button", class: signedIn ? "" : "primary" }, "I've completed sign-in: continue");
      cont.addEventListener("click", () => { signedIn = true; render(); });
      box.append(el("h5", {}, "1. Sign in"), el("div", { class: "row" }, sign, signedIn ? badge("done", "ok") : cont), out);
    } else if (r.kind === "openrouter") {
      const k = el("input", { type: "password", autocomplete: "off" });
      const store = el("button", { type: "button" }, "Store key and read its cap");
      store.addEventListener("click", async () => {
        const v = k.value; k.value = "";
        const x = await act(box, () => api("POST", "/routes/" + r.id + "/key", { key: v }), "Key stored; cap read from OpenRouter.", store);
        if (x) { r = normRoute(x); render(); }
      });
      const has = r.cap && r.cap.verified;
      box.append(el("h5", {}, "1. Key and spending cap"), capView(r), has ? el("p", { class: "muted" }, "A key is stored. You don't need to enter it again.") : null,
        has ? details("Replace the stored key", "", false, field("OpenRouter key", k), store) : el("div", {}, field("OpenRouter key", k, "Stored only on this computer and never shown again."), store));
    }
    const ready1 = r.kind === "local" || (r.kind === "openrouter" ? !!(r.cap && r.cap.verified) : signedIn);
    // Step 2: allow and test (and, for ChatGPT/local, activate on a verified result).
    const paid = r.kind === "openrouter", combined = r.kind === "chatgpt_subscription" || r.kind === "local";
    const go2 = el("button", { type: "button", class: "primary", disabled: !ready1 }, "Allow the installation assistant to use this provider and test the connection");
    const run2 = async () => {
      go2.disabled = true;
      const done = [];
      try {
        msg.replaceChildren(status("Working…"));
        if (!(r.consumers || []).includes("installer")) { await api("POST", "/routes/" + r.id + "/consumers", { consumer: "installer", approve: true }); done.push("allowed for the installation assistant"); }
        await api("POST", "/routes/" + r.id + "/check");
        await latest();
        if (r.connection !== "verified") {
          const ev = r.evidence[r.evidence.length - 1];
          throw new Error("the connection test did not pass (" + (CONNECTION[r.connection] || r.connection) + (ev ? ": " + ev.detail : "") + ")");
        }
        done.push("connection works");
        if (combined) {
          await api("POST", "/routes/" + r.id + "/enable");
          await latest();
          if (!r.enabled) throw new Error("the provider did not turn on");
          done.push("turned on");
        }
        msg.replaceChildren(status("Done: " + done.join("; ") + ".", "ok"));
      } catch (e) {
        await latest().catch(() => null);
        msg.replaceChildren(status((done.length ? "Done: " + done.join("; ") + ". " : "") + "Stopped: " + e.message + ". Nothing else was changed; you can try again.", "bad"));
      }
      render();
    };
    go2.addEventListener("click", () => {
      if (!paid) return run2();
      for (const x of box.querySelectorAll(".consent")) x.remove();
      go2.after(paidTestConsent(r, run2));
    });
    box.append(el("h5", {}, "2. Allow and test"),
      el("p", {}, "The test sends a short harmless message to " + name() + ". It may use " + (paid ? "money from the key's balance" : r.kind === "local" ? "your computer's resources" : "your plan's usage quota") + "."),
      combined ? el("p", { class: "muted" }, "If the test succeeds, this also turns the provider on.") : null,
      r.connection === "verified" && (r.consumers || []).includes("installer") ? badge("done", "ok") : go2);
    if (combined && !r.enabled && r.connection === "verified" && (r.consumers || []).includes("installer")) {
      const on = el("button", { type: "button", class: "primary" }, "Turn on " + name());
      on.addEventListener("click", async () => { if (await act(box, () => api("POST", "/routes/" + r.id + "/enable"), "Turned on.", on)) { await latest().catch(() => null); render(); } });
      box.append(el("p", {}, "The test passed, but the provider is not on yet."), on);
    }
    // Step 3: separate activation for paid and experimental providers.
    if (!combined) {
      const on = el("button", { type: "button", class: "primary", disabled: r.connection !== "verified" }, "Turn on " + name() + (r.experimental ? " (billing unknown)" : ""));
      on.addEventListener("click", async () => { if (await act(box, () => api("POST", "/routes/" + r.id + "/enable"), "Turned on.", on)) { await latest().catch(() => null); render(); } });
      box.append(el("h5", {}, "3. Turn on"), r.experimental ? status("Experimental: replies do not show how use is billed." + (state.policy && state.policy["policy.subscription_only"] !== "false" ? " Your known-billing policy blocks it for the installation assistant; ATL does not change that policy for you." : ""), "warn") : null,
        r.enabled ? badge("active", "ok") : on);
    }
    if (r.enabled) box.append(el("button", { type: "button", onclick: () => pageSettings() }, "Finish"));
    box.append(msg);
  };
  render();
  if (keep) slot.append(box); else slot.replaceChildren(box);
}

function policyCard(s) {
  const c = el("div", {});
  const sub = el("input", { type: "checkbox", checked: s["policy.subscription_only"] === "true" });
  const search = el("input", { type: "checkbox", checked: s["search.enabled"] === "true" });
  const dest = el("input", { type: "text", value: s["search.destinations"] || "", placeholder: "host:443 of the search provider used by OpenClaw" });
  const note = el("input", { type: "text", value: s["search.billing_note"] || "", placeholder: "Search provider and billing" });
  const save = el("button", { type: "button" }, "Save");
  save.addEventListener("click", () => act(c, () => api("POST", "/settings", { "policy.subscription_only": String(sub.checked), "search.enabled": String(search.checked), "search.destinations": dest.value, "search.billing_note": note.value }), "Saved.", save));
  c.append(el("label", { class: "check" }, sub, "Require known billing for the installation assistant (blocks providers whose billing is unknown, such as Claude subscription)"),
    el("p", { class: "muted" }, "Web search is optional and technical: it lets the installation assistant look up an app by name when you give no website. It needs a search provider destination and adds outbound traffic to it."),
    el("label", { class: "check" }, search, "Enable the single web-search route for name-only lookup"), field("Search destinations", dest), field("Search provider and billing (shown to you)", note), save);
  return c;
}

// Qualification evidence for whoever is qualifying this build on their
// configuration (spec v1.4 §9): checks describe the named app.
async function evidenceCard(routes) {
  const apps = (await apiList("/apps").catch(() => [])).filter(a => a.management_kind === "managed" && a.state === "ready");
  const c = el("div", {}, el("p", { class: "muted" }, "Name the app you tested. Checks describe that app's requested features and observed results; accelerator checks apply only if it holds a device grant. Observations are bound to the app's runtime or route and to this candidate."));
  const app = el("select", {}, el("option", { value: "" }, "(no app tested yet)"), apps.map(a => el("option", { value: a.id }, a.name + " · " + a.id)));
  const adapter = el("select", {}, el("option", { value: "" }, "None (acceleration unverified)"), el("option", { value: "llama.cpp" }, "llama.cpp server log"));
  const archive = el("input", { type: "text", placeholder: "optional: path to the downloaded archive" });
  const out = el("div");
  const run = el("button", { type: "button", class: "primary" }, "Collect evidence");
  run.addEventListener("click", async () => {
    const r = await act(c, () => api("POST", "/qualification/run", { app_id: app.value, accelerator_adapter: adapter.value, archive_path: archive.value }), "Evidence updated.", run);
    if (!r) return;
    out.replaceChildren(el("div", { class: "table-wrap" }, el("table", {}, el("tr", {}, el("th", {}, "Check"), el("th", {}, "Outcome"), el("th", {}, "Observed")),
      r.checks.map(k => el("tr", {}, el("td", {}, k.title + (k.manual ? " (manual)" : "")), el("td", {}, badge(k.outcome, { pass: "ok", fail: "bad", blocked: "warn" }[k.outcome] || "")), el("td", {}, k.observed || ""))))));
  });
  const ids = [["app_feature_used", "app"], ["private_view_local_render", "app"], ["exact_copy_disclosure", "app"], ["accelerated_use_observed", "app"], ["persistent_login", "route"], ["private_repair_release_controls", ""]];
  const sel = el("select", { "aria-label": "Check" }, ids.map(([i]) => el("option", { value: i }, i)));
  const route = el("select", {}, routes.map(r => el("option", { value: r.id }, routeName(r))));
  const note = el("input", { type: "text", "aria-label": "Observation note" });
  const obs = outcome => act(c, () => api("POST", "/qualification/observe", { check_id: sel.value, outcome, note: note.value, app_id: app.value, route_id: route.value }), "Recorded.");
  c.append(field("Tested app", app), field("Accelerator evidence adapter", adapter), field("Archive", archive), el("div", { class: "row" }, run,
    el("button", { type: "button", onclick: () => window.open("/api/v1/qualification/report", "_blank", "noopener") }, "Download report")),
  el("h4", {}, "Record a manual observation"), el("div", { class: "row" }, sel, field("Provider (for sign-in checks)", route), note,
    el("button", { type: "button", onclick: () => obs("pass") }, "Passed"), el("button", { type: "button", class: "danger", onclick: () => obs("fail") }, "Failed")), out);
  return c;
}

document.addEventListener("DOMContentLoaded", boot);
