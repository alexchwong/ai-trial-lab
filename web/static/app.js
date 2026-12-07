// AI Trial Lab UI. No framework, no build step. All content is inserted as
// text nodes (never innerHTML), so app- or model-supplied text cannot run.
"use strict";

const state = {
  csrf: "", page: "apps", gen: 0, poll: null, opPoll: null, routes: [], resources: [], apps: [], openOp: null, research: [],
  // Operation-creating calls whose outcome was uncertain: slot -> {bytes, key}.
  uncertain: new Map(),
  // Approval acknowledgements, bound to operation, revision, digest and kind.
  acks: new Map(),
  // Unsent text per operation panel.
  drafts: new Map(),
  // Last seen state per operation, to refresh the app list on settlement.
  opSeen: new Map(),
  focusConnect: false, resumeRoute: null,
};
const PRIVACY = "ATL 0.1.0 is not fully private.";
const ACTIVE = ["researching", "awaiting_approval", "applying", "verifying", "interrupted"];
const SETTLED = ["succeeded", "failed", "blocked", "cancelled", "interrupted"];
const SAFE_INPUT = "Use only public or sample inputs. Never type passwords, keys or private file contents into installer messages or test fields.";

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
  for (const k of kids.flat()) {
    if (k === null || k === undefined || k === false) continue;
    e.append(k instanceof Node ? k : document.createTextNode(String(k)));
  }
  return e;
}
const main = () => document.getElementById("main");
function announce(msg) { document.getElementById("live").textContent = msg; }
function status(msg, kind) { return el("div", { class: "status " + (kind || ""), role: kind === "bad" ? "alert" : null }, msg); }
// Replaces a node's children, skipping null, undefined and false entries.
function setKids(n, ...kids) { n.replaceChildren(...kids.flat().filter(k => k !== null && k !== undefined && k !== false)); return n; }
function badge(text, kind) { return el("span", { class: "badge " + (kind || "") }, text); }
function bytes(n) {
  if (n === null || n === undefined) return "Unknown";
  const u = ["B", "KB", "MB", "GB", "TB"]; let i = 0; let x = Number(n);
  while (x >= 1000 && i < u.length - 1) { x /= 1000; i++; }
  return x.toFixed(i ? 1 : 0) + " " + u[i];
}
// Exact display of integer micro-units (no floating-point rounding).
function exactMicros(n) {
  if (n === null || n === undefined) return null;
  const neg = n < 0; let v = BigInt(Math.abs(n));
  const whole = v / 1000000n; let frac = (v % 1000000n).toString().padStart(6, "0").replace(/0+$/, "");
  if (frac.length < 2) frac = frac.padEnd(2, "0");
  return (neg ? "-" : "") + whole.toString() + "." + frac;
}
function micros(n, cur) { if (n === null || n === undefined) return "Unknown"; return exactMicros(n) + " " + (cur || "USD"); }
// Parses a USD amount with up to six decimal places into integer micros.
function parseUSD(s) {
  s = String(s).trim();
  if (!/^\d+(\.\d{1,6})?$/.test(s)) return null;
  const [i, f = ""] = s.split(".");
  const v = BigInt(i) * 1000000n + BigInt((f + "000000").slice(0, 6));
  return v > BigInt(Number.MAX_SAFE_INTEGER) ? null : Number(v);
}
function field(label, input, hint) {
  const id = "f" + Math.random().toString(36).slice(2);
  input.id = id;
  return el("div", { class: "field" }, el("label", { for: id }, label), input, hint ? el("div", { class: "muted" }, hint) : null);
}
function idem() { return crypto.randomUUID ? crypto.randomUUID() : String(Date.now()) + Math.random(); }
function alive(g) { return g === state.gen; }
function details(key, summary, open, ...kids) { return el("details", { "data-k": key, open: !!open }, el("summary", {}, summary), ...kids); }
// Re-renders root's contents while keeping each keyed details section as the owner left it.
function keepOpen(root, fn) {
  const was = new Map([...root.querySelectorAll("details[data-k]")].map(d => [d.dataset.k, d.open]));
  fn();
  for (const d of root.querySelectorAll("details[data-k]")) if (was.has(d.dataset.k)) d.open = was.get(d.dataset.k);
}

// ---------- API ----------
async function api(method, path, body, extraHeaders, raw) {
  const h = { "Accept": "application/json" };
  if (method !== "GET") { h["Content-Type"] = "application/json"; h["X-CSRF-Token"] = state.csrf; }
  Object.assign(h, extraHeaders || {});
  let r;
  try {
    r = await fetch("/api/v1" + path, { method, headers: h, body: raw !== undefined ? raw : (body === undefined ? undefined : JSON.stringify(body)), credentials: "same-origin" });
  } catch (err) {
    const e = new Error("No response from ATL (" + err.message + "). The request may or may not have taken effect; check before retrying.");
    e.uncertain = true;
    throw e;
  }
  let data = null;
  try { data = await r.json(); } catch (_) { data = null; }
  if (!r.ok) {
    const e = new Error((data && data.reason) || ("HTTP " + r.status));
    e.code = data && data.code; e.op = data && data.operation_id; e.status = r.status;
    e.uncertain = r.status >= 500;
    throw e;
  }
  return data;
}
// Calls an endpoint with an existing idempotency contract. If the outcome is
// uncertain, the exact serialized body and key are kept in memory so an
// explicit retry of the same bytes reuses the key; a changed body (or a
// later, deliberate new request) gets a fresh key.
async function idemCall(slot, method, path, body) {
  const bytes = body === undefined ? undefined : JSON.stringify(body);
  const prev = state.uncertain.get(slot);
  const key = prev && prev.bytes === bytes ? prev.key : idem();
  try {
    const r = await api(method, path, undefined, { "Idempotency-Key": key }, bytes);
    state.uncertain.delete(slot);
    return r;
  } catch (e) {
    if (e.uncertain) state.uncertain.set(slot, { bytes, key }); else state.uncertain.delete(slot);
    throw e;
  }
}
async function act(target, fn, okMsg) {
  const slot = target.querySelector(":scope > .result") || target.appendChild(el("div", { class: "result" }));
  setKids(slot, status("Working…"));
  try {
    const r = await fn();
    setKids(slot, status(okMsg || "Done.", "ok"));
    announce(okMsg || "Done.");
    return r;
  } catch (e) {
    setKids(slot, status(e.message + (e.op ? " (operation " + e.op + ")" : ""), "bad"));
    announce("Error: " + e.message);
    return null;
  }
}
// Disables a control while its action is pending, so duplicate clicks send nothing.
async function withBusy(b, fn) {
  if (b.dataset.busy) return null;
  b.dataset.busy = "1"; b.disabled = true; b.setAttribute("aria-busy", "true");
  try { return await fn(); } finally {
    delete b.dataset.busy; b.removeAttribute("aria-busy"); b.disabled = false;
    if (b._sync) b._sync();
  }
}
function button(label, handler, cls, attrs) {
  const b = el("button", Object.assign({ type: "button", class: cls || "" }, attrs || {}), label);
  b.addEventListener("click", () => withBusy(b, handler));
  return b;
}

// ---------- dialog ----------
function dialog(title, content, actions) {
  const d = document.getElementById("dialog");
  const opener = document.activeElement;
  document.getElementById("dialog-title").textContent = title;
  document.getElementById("dialog-content").replaceChildren(...[].concat(content).filter(Boolean));
  const bar = document.getElementById("dialog-actions");
  setKids(bar);
  const btns = [];
  for (const a of actions) {
    const b = el("button", { type: "button", class: a.kind || "" }, a.label);
    b.addEventListener("click", async () => {
      if (b.dataset.busy) return;
      for (const x of btns) { x.dataset.busy = "1"; x.disabled = true; }
      let keep = false;
      try { if (a.run) keep = (await a.run()) === true; } finally { for (const x of btns) { delete x.dataset.busy; x.disabled = false; if (x._sync) x._sync(); } }
      if (!keep) d.close();
    });
    if (a.sync) { b._sync = () => { b.disabled = !a.sync(); }; b._sync(); }
    btns.push(b); bar.append(b);
  }
  bar.append(el("button", { type: "button", onclick: () => d.close() }, actions.length ? "Cancel" : "Close"));
  d.addEventListener("close", () => { if (opener && opener.focus) opener.focus(); }, { once: true });
  d.showModal();
  return { resync: () => btns.forEach(b => b._sync && b._sync()) };
}

// ---------- navigation ----------
function stopPolling() {
  if (state.poll) { clearTimeout(state.poll); state.poll = null; }
  if (state.opPoll) { clearTimeout(state.opPoll); state.opPoll = null; }
}
function go(page) {
  state.page = page;
  state.gen++;
  stopPolling();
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
  // Pending Web Research reviews are flagged on every page.
  const flag = async () => {
    const x = await api("GET", "/research").catch(() => null);
    const n = x ? x.requests.filter(r => r.state === "pending").length : 0;
    const b = document.querySelector('nav button[data-page="workspace"]');
    if (b) b.textContent = n ? "Workspace (" + n + " to review)" : "Workspace";
    setTimeout(flag, 3000);
  };
  flag();
  const bs = await api("GET", "/bootstrap").catch(() => null);
  if (!bs || bs.bootstrap.state !== "ready") { showSetup(bs); return; }
  go("apps");
}

// ---------- first launch (spec §4.2) ----------
// Opening or refreshing this page only reads status; preparation happens on
// an explicit click and approval binds the displayed digest.
function showSetup(bs) {
  state.page = "setup";
  state.gen++;
  stopPolling();
  for (const b of document.querySelectorAll("nav button")) b.setAttribute("aria-current", "false");
  renderSetup(bs, state.gen);
}
function setupRefresh(g, delay) {
  state.poll = setTimeout(async () => {
    if (!alive(g)) return;
    const s = await api("GET", "/bootstrap").catch(() => null);
    if (alive(g)) renderSetup(s, g);
  }, delay);
}
function renderSetup(bs, g) {
  const m = main();
  const box = el("section", { class: "card" });
  setKids(m, el("h2", {}, "Set up AI Trial Lab"), box);
  if (!bs) {
    box.append(status("Could not read the setup status.", "bad"), button("Refresh", async () => { const s = await api("GET", "/bootstrap").catch(() => null); if (alive(g)) renderSetup(s, g); }));
    return;
  }
  const st = bs.bootstrap || {};
  if (st.state === "ready") { go("apps"); return; }
  const eng = bs.engine;
  const engineOK = !!(eng && eng.reachable && eng.local);
  box.append(el("h3", {}, "Container engine"),
    eng && eng.reachable ? status("Docker Engine " + eng.server_version + " is ready" + (eng.local ? "" : " — but it is remote, which this release does not support"), eng.local ? "ok" : "bad")
      : status("Docker Engine is not reachable. Start Docker, then reload this page. " + ((eng && eng.problems) || []).join("; "), "bad"),
    details("setup-locations", "Where ATL keeps its state", false, el("p", { class: "muted" }, "Settings and history: " + (bs.config_location || "Unknown") + " and engine volumes. Data folders: " + (bs.data_location || "Unknown") + ". Earlier lab versions' state is left untouched.")));
  const planBox = el("div");
  box.append(el("h3", {}, "Installation assistant (OpenClaw)"), planBox);
  if (st.state === "running") {
    planBox.append(status("Setting up… this page updates by itself."), el("pre", {}, (st.steps || []).join("\n")));
    setupRefresh(g, 1000);
    return;
  }
  if (st.state === "failed") {
    planBox.append(status("Setup failed: " + st.error, "bad"), details("setup-steps", "What happened", true, el("pre", {}, (st.steps || []).join("\n") || "No steps recorded.")));
  }
  if (!engineOK) {
    planBox.append(el("p", { class: "muted" }, "Preparation is available once a local Docker Engine is reachable."));
    return;
  }
  if (st.plan && st.state === "planned") { planBox.append(planReview(st.plan, g)); return; }
  if (st.plan && st.state === "failed") {
    const again = button("Try again with the same download", async () => { again.replaceWith(planReview(st.plan, g)); }, "primary");
    planBox.append(el("p", {}, "Completed work is reused. You approve the same download again."), again);
    return;
  }
  const prep = button("Review required download", async () => {
    const p = await act(planBox, () => api("POST", "/bootstrap/plan"), "Review the download below.");
    if (!p || !alive(g)) return;
    prep.remove();
    planBox.append(planReview(p, g));
  }, "primary");
  planBox.append(el("p", {}, "ATL needs to download its installation assistant once. Nothing is downloaded until you approve."), prep);
}
function planReview(p, g) {
  const box = el("div", { class: "card" });
  const unqualified = !p.lock_qualified || p.digest_source !== "lock";
  box.append(el("dl", {},
    el("dt", {}, "Assistant"), el("dd", {}, "OpenClaw installation assistant (research and proposals only)"),
    el("dt", {}, "Download size"), el("dd", {}, bytes(p.download_bytes)),
    el("dt", {}, "Personal assistant"), el("dd", {}, "Not created. You can create one later, only if you choose to.")),
    details("plan-tech", "Technical details", false, el("dl", {},
      el("dt", {}, "Image"), el("dd", {}, p.repository + "@" + p.digest),
      el("dt", {}, "Digest source"), el("dd", {}, p.digest_source === "lock" ? "Lock shipped with this release" : "Resolved now from the registry (not the shipped lock)"),
      el("dt", {}, "Platform"), el("dd", {}, p.platform || "Unknown"),
      el("dt", {}, "Instances"), el("dd", {}, (p.instances || []).join("; ")),
      el("dt", {}, "State locations"), el("dd", {}, (p.state_locations || []).join("; ")))),
    unqualified ? status((p.lock_qualified ? "" : "This OpenClaw version is not a tested (qualified) lock. ") + (p.digest_source !== "lock" ? "Its digest was resolved from the registry now. " : "") + (p.lock_note || ""), "warn") : null,
    el("p", { class: "muted" }, "No AI provider is contacted during setup, and no paid provider is turned on."));
  const ack = unqualified ? el("input", { type: "checkbox" }) : null;
  const ap = button("Approve download and start OpenClaw", async () => {
    const r = await act(box, () => api("POST", "/bootstrap/approve", { digest: p.digest, acknowledge_unqualified: ack ? ack.checked : false }), "Setup started.");
    if (r && alive(g)) renderSetup(r, g);
  }, "primary");
  ap._sync = () => { ap.disabled = !!ack && !ack.checked; };
  if (ack) { ack.addEventListener("change", ap._sync); box.append(el("label", { class: "check" }, ack, "I understand this OpenClaw version is not the tested lock and qualification cannot pass until it is")); }
  ap._sync();
  box.append(ap);
  return box;
}

// ---------- providers: shared eligibility ----------
const KIND_NAMES = { chatgpt_subscription: "ChatGPT", claude_subscription: "Claude", openrouter: "OpenRouter", local: "Local model" };
function routeByID(id) { return state.routes.find(r => r.id === id); }
function routeName(id) { const r = routeByID(id); return r ? r.label : (id ? "Unknown provider (" + id + ")" : "None"); }
function isPaid(r) { return !!r && r.kind === "openrouter"; }
// A local route to an endpoint ATL registered as private (server re-verifies).
function privateRoute(r) {
  if (!r || r.kind !== "local") return false;
  let host = "";
  try { host = new URL(r.endpoint).host.toLowerCase(); } catch (_) { return false; }
  return state.resources.some(x => x.kind === "endpoint" && x.sensitivity === "private" && String(x.location).toLowerCase() === host);
}
// Mirrors the server preflight for the installer consumer so the form can
// show why a provider is unavailable. The server rechecks everything.
function installerProblems(r, ctx) {
  const p = [];
  if (!r.enabled) p.push("turned off");
  if (r.connection !== "verified") p.push("connection not verified");
  if (!(r.consumers || []).includes("installer")) p.push("not allowed for the installation assistant");
  if (ctx.knownBilling && r.kind === "claude_subscription") p.push("billing unknown under your known-billing policy");
  if (r.kind === "openrouter") {
    if (!r.cap || !r.cap.verified) p.push("no verified provider cap");
    else if (r.cap.remaining_micros !== null && r.cap.remaining_micros !== undefined && r.cap.remaining_micros <= 0) p.push("provider reports nothing remaining");
    else if (r.quota_state !== "known") p.push("cap reading is " + r.quota_state + "; refresh it in Settings");
  }
  if (ctx.private && !privateRoute(r)) p.push("not a local route to an ATL private endpoint");
  return p;
}
function installerReady(routes) { return routes.some(r => r.enabled && r.connection === "verified" && (r.consumers || []).includes("installer")); }

// ---------- My apps ----------
async function pageApps() {
  const g = state.gen;
  const m = main();
  setKids(m, el("h2", {}, "My apps"), status("Loading…"));
  let apps, routes, personal;
  try { [apps, routes, state.resources, personal] = await Promise.all([api("GET", "/apps"), api("GET", "/routes"), api("GET", "/resources"), api("GET", "/personal")]); } catch (e) {
    if (!alive(g)) return;
    setKids(m, el("h2", {}, "My apps"), status("Could not load your apps: " + e.message, "bad"), button("Refresh", async () => go("apps")));
    return;
  }
  if (!alive(g)) return;
  state.routes = routes; state.apps = apps;
  const list = el("div", { id: "app-list" });
  const connect = installerReady(routes) ? null : el("section", { class: "card" }, el("h3", {}, "Connect an AI provider"),
    el("p", {}, "The installation assistant needs an AI provider before it can research and plan installs."),
    button("Connect AI", async () => { state.focusConnect = true; go("settings"); }, "primary"));
  setKids(m, el("h2", {}, "My apps"), connect, personalCard(routes, personal), list, el("div", { id: "op-panel" }));
  renderAppList(list, apps);
  if (state.openOp) showOperation(state.openOp);
}

// Re-reads the app list from the server without touching the operation panel.
async function refreshApps() {
  const list = document.getElementById("app-list");
  const g = state.gen;
  let apps;
  try { apps = await api("GET", "/apps"); } catch (e) {
    if (alive(g) && list) list.prepend(status("Could not refresh the app list: " + e.message, "bad"), button("Refresh", refreshApps));
    return null;
  }
  if (!alive(g)) return null;
  state.apps = apps;
  if (list && document.body.contains(list)) keepOpen(list, () => renderAppList(list, apps));
  return apps;
}

function renderAppList(list, apps) {
  const retained = apps.filter(a => a.state === "retained");
  const removed = apps.filter(a => a.state === "removed");
  const active = apps.filter(a => a.state !== "retained" && a.state !== "removed");
  const kids = [];
  if (!active.length && !retained.length) kids.push(el("p", { class: "muted" }, "No apps yet. ", button("Find an app in Discover", async () => go("discover"), "linkish")));
  for (const a of active) kids.push(appCard(a));
  if (retained.length) kids.push(el("h3", { class: "group" }, "Uninstalled · data retained"), ...retained.map(appCard));
  if (removed.length) kids.push(details("removed-regs", "Unregistered (" + removed.length + ")", false, el("ul", {}, removed.map(a => el("li", {}, a.name)))));
  setKids(list, ...kids);
}

function stateBadge(s) {
  const k = { ready: "ok", registered: "ok", failed: "bad", suspended: "bad", stopped: "warn", removed: "", assessing: "", installing: "", assessed: "warn",
    retained: "warn", cleanup_incomplete: "bad", inspection_required: "bad" }[s];
  const label = { retained: "uninstalled · data retained", cleanup_incomplete: "cleanup incomplete", inspection_required: "needs inspection", assessing: "being assessed" }[s] || s;
  return badge(label, k);
}
const ACTION_LABELS = { launch: "Open", start: "Start", stop: "Stop", configure: "Configure…", repair: "Repair…", update: "Update…", remove_keep_data: "Uninstall (keep data)…",
  uninstall: "Uninstall and delete data…", reinstall: "Reinstall…", delete_retained_data: "Delete retained data…", retry_cleanup: "Retry cleanup", inspect: "Inspect" };
const OP_LABELS = { install: "Install", configure: "Configure", repair: "Repair", update: "Update", start: "Start", stop: "Stop", remove_keep_data: "Uninstall (keep data)",
  uninstall: "Uninstall", reinstall: "Reinstall", delete_retained_data: "Delete retained data", make_private: "Make private endpoint", retry_cleanup: "Retry cleanup" };
function primaryActions(a) {
  if (a.management_kind === "external" || a.management_kind === "shortcut") return ["launch"];
  return ({ ready: ["launch", "stop"], stopped: ["start"], suspended: ["repair"], failed: ["repair"], retained: ["reinstall"],
    cleanup_incomplete: ["retry_cleanup"], inspection_required: ["inspect"] })[a.state] || [];
}

function appCard(a) {
  const c = el("section", { class: "card", "data-key": a.id });
  const man = a.manifest || {};
  const external = a.management_kind === "external" || a.management_kind === "shortcut";
  const prov = man.provider_route ? man.provider_route.route_id : null;
  c.append(el("div", { class: "row" }, el("h3", {}, a.name), stateBadge(a.state),
    external ? badge(a.management_kind + " · not managed by ATL") : a.management_kind === "managed" ? badge("managed by ATL") : null,
    a.interface_kind ? badge(a.interface_kind) : null, a.private ? badge("private", "ok") : null, a.cloud_capable ? badge("cloud-capable", "warn") : null));
  if (!external && a.manifest) c.append(el("div", { class: "muted" }, "AI used by this app: " + (prov ? routeName(prov) : "None") + (a.observed_version ? " · version " + a.observed_version : "")));
  if (a.drift) c.append(status("Suspended: the observed boundary differs from what you approved — " + a.drift.join("; ") + ". Start is blocked; repair it through a new plan.", "bad"));
  if (a.assessment) c.append(status("Assessment: " + a.assessment.reason + (a.assessment.supported ? "" : " (not supported in this release)"), "warn"));
  if (external) c.append(el("p", { class: "muted" }, "ATL does not isolate, uninstall or revoke provider access for it; it keeps its own credentials. Unregistering only removes it from this list."));
  if (a.private) c.append(el("p", { class: "muted" }, PRIVACY + " Private mode restricts where this app can send data and run inference; approved Web Research text or URLs leave this computer."));
  if (a.state === "retained") c.append(el("p", { class: "muted" }, "Uninstalled. Its data, settings and verified version are kept so it can be reinstalled exactly; nothing runs."));
  if (a.state === "inspection_required") c.append(status("This app was removed by an earlier ATL build that did not record volume identities. Its resources are preserved; ATL cannot prove which data is its own, so reinstall and deletion are not offered here.", "warn"));
  if (a.state === "cleanup_incomplete" && a.cleanup && a.cleanup.result) {
    const r = a.cleanup.result;
    c.append(status("Cleanup incomplete: " + (r.completed || []).length + " item(s) removed, " + (r.outstanding || []).length + " outstanding. Start, update and reinstall are blocked until cleanup finishes.", "bad"),
      el("ul", {}, (r.outstanding || []).map(i => el("li", {}, i.kind + " " + i.name + (i.reason ? " — " + i.reason : "")))));
  }
  const op = a.latest_operation;
  const busy = op && ACTIVE.includes(op.state);
  if (busy) c.append(status((OP_LABELS[op.action] || op.action) + " in progress: " + opStateText(op) + ".", "warn"));
  const row = el("div", { class: "row" });
  const more = el("div", { class: "row" });
  if (busy) row.append(button("Show progress", async () => follow(op.id), "primary"));
  const prim = primaryActions(a);
  for (const action of a.actions || []) (prim.includes(action) ? row : more).append(actionButton(a, action, c, !busy && action === prim[0]));
  if (a.private && a.state === "ready") {
    more.append(button("Enable Web Research (MCP)", async () => {
      const r = await act(c, () => api("POST", "/apps/" + a.id + "/research/enable"), "Web Research endpoint ready for this app.");
      if (r) c.querySelector(":scope > .result").append(el("dl", {}, el("dt", {}, "MCP endpoint (inside the app's private network)"), el("dd", {}, r.endpoint),
        el("dt", {}, "Authorization"), el("dd", {}, "Bearer " + r.capability), el("dt", {}, "Note"), el("dd", {}, r.note + " " + PRIVACY)));
    }));
  }
  if (op && !busy) more.append(button("History: " + (OP_LABELS[op.action] || op.action) + " · " + opStateText(op), async () => follow(op.id)));
  c.append(row);
  if (more.children.length) c.append(details("more-" + a.id, "More actions", false, more));
  c.append(el("div", { class: "form-slot" }));
  return c;
}

// Opens an operation in the panel and follows its actual state.
function follow(id) {
  state.openOp = id;
  // Refresh the app list when this operation settles, even if it already has.
  if (!state.opSeen.has(id)) state.opSeen.set(id, "new/");
  showOperation(id).then(() => { const p = document.getElementById("op-panel"); if (p && p.scrollIntoView) p.scrollIntoView({ block: "nearest" }); });
}

function actionButton(a, action, card, primary) {
  const external = a.management_kind === "external" || a.management_kind === "shortcut";
  const cli = a.interface_kind === "cli";
  let label = ACTION_LABELS[action] || action;
  if (action === "remove_keep_data" && external) label = "Unregister…";
  if (action === "launch" && cli && !external) label = "Run";
  const danger = ["uninstall", "delete_retained_data"].includes(action);
  return button(label, async () => {
    if (action === "start" || action === "stop") {
      const r = await act(card, () => idemCall("lc:" + a.id + ":" + action, "POST", "/apps/" + a.id + "/lifecycle", { action }), action === "stop" ? "Stopping…" : "Starting…");
      if (r) follow(r.operation_id);
    } else if (action === "remove_keep_data" && external) {
      dialog("Unregister " + a.name + "?", [el("p", {}, "ATL removes only this registration. The app itself, its data and its credentials are not touched, and no space is reclaimed.")],
        [{ label: "Unregister", kind: "danger", run: async () => { const r = await act(card, () => idemCall("lc:" + a.id + ":unregister", "POST", "/apps/" + a.id + "/lifecycle", { action }), "Unregistering…"); if (r) follow(r.operation_id); } }]);
    } else if (action === "remove_keep_data") {
      const p = await act(card, () => api("POST", "/apps/" + a.id + "/lifecycle/preview", { action }), "Review what is removed.");
      if (!p) return;
      api("POST", "/lifecycle/previews/" + p.id + "/cancel").catch(() => {});
      dialog("Uninstall " + a.name + " and keep its data?", [inventoryView(p.inventory),
        el("p", {}, "Kept: data volumes, settings, history, the verified version and digest, so you can reinstall exactly. Shared images, model files and named folders are never removed.")],
        [{ label: "Uninstall (keep data)", kind: "danger", run: async () => { const r = await act(card, () => idemCall("lc:" + a.id + ":" + action, "POST", "/apps/" + a.id + "/lifecycle", { action }), "Uninstalling…"); if (r) follow(r.operation_id); } }]);
    } else if (action === "uninstall" || action === "delete_retained_data") {
      const p = await act(card, () => api("POST", "/apps/" + a.id + "/lifecycle/preview", { action }), "Review the exact targets.");
      if (p) confirmDestructive(card, a, p, action === "uninstall" ? "Uninstall " + a.name + " and delete its data?" : "Delete the retained data of " + a.name + "?");
    } else if (action === "retry_cleanup") {
      const r = await act(card, () => idemCall("cleanup:" + a.id, "POST", "/apps/" + a.id + "/retry-cleanup"), "Cleanup reconciled with the actual state.");
      if (r && r.preview) confirmDestructive(card, a, r.preview, "Finish deleting the data of " + a.name + "?");
      else if (r && r.operation_id) follow(r.operation_id);
    } else if (action === "reinstall") {
      const p = await act(card, () => api("POST", "/apps/" + a.id + "/lifecycle/preview", { action }), "Review the reinstall.");
      if (!p) return;
      const ri = p.reinstall;
      const blocked = ri.blocked && ri.blocked.length;
      dialog("Reinstall " + a.name + "?", [
        el("dl", {}, el("dt", {}, "Version"), el("dd", {}, ri.version || "Unknown"), el("dt", {}, "Image"), el("dd", {}, ri.image_ref),
          el("dt", {}, "Download"), el("dd", {}, ri.download_required ? "Required: this exact digest is pulled from its recorded source (nothing newer is substituted)" : "Not needed: the verified image is on this computer"),
          el("dt", {}, "Original data"), el("dd", {}, ri.volumes.map(v => v.name + " (" + v.status + ")").join("; ") || "none"),
          el("dt", {}, "App access (rechecked now)"), el("dd", {}, ri.grants.map(g => (g.label || g.resource_id) + " · " + g.mode + " · " + g.status).join("; ") || "none")),
        blocked ? status("Blocked: " + ri.blocked.join("; "), "bad") : null],
        blocked ? [] : [{ label: "Reinstall", kind: "primary", run: async () => { const r = await act(card, () => idemCall("preview:" + p.id, "POST", "/lifecycle/previews/" + p.id + "/confirm", { digest: p.digest }), "Reinstalling…"); if (r) follow(r.operation_id); } }]);
    } else if (action === "inspect") {
      const r = await act(card, () => api("GET", "/apps/" + a.id + "/lifecycle"), "Recorded inventory below.");
      if (r) card.querySelector(":scope > .result").append(el("pre", {}, JSON.stringify(r, null, 2)));
    } else if (action === "launch") {
      await launchApp(a, card);
    } else {
      const slot = card.querySelector(".form-slot");
      setKids(slot);
      await requestForm(slot, { action, app: a });
    }
  }, danger ? "danger" : primary ? "primary" : "");
}

// Launch dispatches on the verified result. Private web apps open only in
// ATL's isolated display page; there is never a host-browser fallback.
async function launchApp(a, card) {
  const r = await act(card, () => api("POST", "/apps/" + a.id + "/launch"), "Ready.");
  const res = card.querySelector(":scope > .result");
  if (!r) {
    if (a.private) res.append(el("p", {}, "Private web apps open only in the isolated display browser. Set it up under Settings → Private installer and display."),
      button("Open Settings", async () => go("settings")));
    return;
  }
  if (r.kind === "display") window.open("/display.html#app=" + encodeURIComponent(a.id) + "&inst=" + encodeURIComponent(r.instance) + "&ticket=" + encodeURIComponent(r.ticket), "_blank", "noopener");
  else if (r.kind === "url" && r.url) window.open(r.url, "_blank", "noopener");
  else if (r.kind === "launcher") setKids(res, status(r.launched ? "Asked your computer to start the app's launcher." : "The launcher could not be started.", r.launched ? "ok" : "bad"));
  else if (r.kind === "api") setKids(res, el("div", {}, el("p", {}, "API endpoint (not a web page):"), el("pre", {}, r.endpoint), el("p", { class: "muted" }, r.exposure)));
  else if (r.kind === "cli") {
    // Explicit Run: the click itself runs the verified command once.
    const out = el("pre", {}, "Running " + r.argv.join(" ") + " …");
    setKids(res, el("div", {}, el("p", { class: "muted" }, r.note), out));
    try {
      const x = await api("POST", "/apps/" + a.id + "/run");
      out.textContent = "$ " + r.argv.join(" ") + "\nexit " + x.exit + (x.truncated ? " (output truncated)" : "") + "\n" + x.output;
    } catch (e) { out.replaceWith(status(e.message, "bad")); }
  } else setKids(res, status(r.note || r.endpoint || "No browser launch for this app.", "warn"));
}

// Inventory of a lifecycle preview: exact targets, preserved items and the
// reclaimable estimate.
function inventoryView(inv) {
  const li = i => el("li", {}, i.kind + " " + i.name + (i.bytes !== null && i.bytes !== undefined ? " (" + bytes(i.bytes) + ")" : " (size unknown)") + (i.reason ? " — " + i.reason : ""));
  return el("div", {},
    el("h3", {}, "Removed"), el("ul", {}, (inv.remove || []).length ? inv.remove.map(li) : el("li", {}, "nothing")),
    el("h3", {}, "Preserved"), el("ul", {}, (inv.preserve || []).length ? inv.preserve.map(li) : el("li", {}, "nothing")),
    (inv.unresolved || []).length ? el("div", {}, el("h3", {}, "Not ATL's to delete (reported, kept)"), el("ul", {}, inv.unresolved.map(li))) : null,
    el("p", { class: "muted" }, "Estimated reclaimable: " + bytes(inv.estimated_reclaimable_bytes) + ((inv.estimate_unknown || []).length ? " plus unknown (" + inv.estimate_unknown.join(", ") + ")" : "") + ". Removal is logical; measured space recovered is reported afterwards."),
    (inv.irreversible || []).map(x => status(x, "warn")));
}

// Permanent deletion: the owner types the app name; the single-use
// confirmation is bound to the preview's ID and inventory digest.
function confirmDestructive(card, a, p, title) {
  const typed = el("input", { type: "text", "aria-label": "Type the app name to confirm", autocomplete: "off" });
  const ok = () => typed.value === a.name;
  const dlg = dialog(title, [inventoryView(p.inventory), field("Type " + a.name + " to confirm permanent deletion", typed, "Cancelling, waiting more than 15 minutes or any change to these resources makes this confirmation invalid."),
    details("preview-id", "Preview identity", false, el("p", { class: "muted" }, "Preview " + p.id + " · digest " + p.digest))],
    [{ label: "Delete permanently", kind: "danger", sync: ok, run: async () => {
      if (!ok()) { typed.setAttribute("aria-invalid", "true"); announce("The name does not match."); return true; }
      const r = await act(card, () => idemCall("preview:" + p.id, "POST", "/lifecycle/previews/" + p.id + "/confirm", { digest: p.digest }), "Deleting the confirmed targets…");
      if (r) follow(r.operation_id);
    } }, { label: "Cancel preview", run: () => api("POST", "/lifecycle/previews/" + p.id + "/cancel").catch(() => {}) }]);
  typed.addEventListener("input", dlg.resync);
}

// ---------- operation panel (spec §4.7–§4.8) ----------
function opStateText(op) {
  const planned = ["install", "configure", "repair", "update"].includes(op.action);
  switch (op.state) {
    case "researching": return op.current_step === "awaiting_owner" ? "waiting for your reply" : op.current_step === "revising" ? "preparing a revised plan" : "researching";
    case "awaiting_approval": return "waiting for your plan approval";
    case "applying": return op.current_step === "paused_for_revision" ? "paused for a revised plan" : planned ? "installing" : "working";
    case "verifying": return op.current_step === "awaiting_owner_observation" ? "waiting for your observation" : "checking that it works";
    case "succeeded": return "completed";
    case "interrupted": return "interrupted — recovery needed";
  }
  return op.state;
}
function schedulePoll(id, ms) {
  if (state.opPoll) clearTimeout(state.opPoll);
  const g = state.gen;
  state.opPoll = setTimeout(() => { state.opPoll = null; if (alive(g) && state.openOp === id && state.page === "apps") showOperation(id, { poll: true }); }, ms || 1000);
}

async function showOperation(id, opts) {
  opts = opts || {};
  state.openOp = id;
  const panel = document.getElementById("op-panel");
  if (!panel) return;
  const g = state.gen;
  // Do not overwrite text the owner is typing; try again shortly.
  const ae = document.activeElement;
  if (opts.poll && panel.contains(ae) && ["TEXTAREA", "INPUT", "SELECT"].includes(ae.tagName)) { schedulePoll(id, 1000); return; }
  let v;
  try { v = await api("GET", "/operations/" + id); } catch (e) {
    if (!alive(g) || state.openOp !== id) return;
    setKids(panel, el("section", { class: "card op" }, status("Could not read the operation: " + e.message, "bad"), button("Refresh", async () => showOperation(id)),
      el("button", { type: "button", onclick: () => { state.openOp = null; setKids(panel); } }, "Close")));
    return;
  }
  if (!alive(g) || state.openOp !== id) return;
  const op = v.operation;
  const prev = state.opSeen.get(id);
  state.opSeen.set(id, op.state + "/" + (op.current_step || ""));
  let refreshFailed = false;
  if (SETTLED.includes(op.state) && prev !== undefined && !prev.startsWith(op.state + "/")) {
    if (!(await refreshApps())) refreshFailed = true;
    if (!alive(g) || state.openOp !== id) return;
  }
  if (op.state === "awaiting_approval" || (v.proposal && op.approved_revision)) {
    // Resolve the plan against current records, not a cached list.
    try { [state.routes, state.resources, state.apps] = await Promise.all([api("GET", "/routes"), api("GET", "/resources"), api("GET", "/apps")]); } catch (_) { /* shown as Unknown */ }
    if (!alive(g) || state.openOp !== id) return;
  }
  const ae2 = document.activeElement;
  if (opts.poll && panel.contains(ae2) && ["TEXTAREA", "INPUT", "SELECT"].includes(ae2.tagName)) { schedulePoll(id, 1000); return; }
  keepOpen(panel, () => setKids(panel, renderOperation(v, refreshFailed)));
  if (["researching", "applying", "verifying"].includes(op.state) && op.current_step !== "awaiting_owner" && op.current_step !== "awaiting_owner_observation") schedulePoll(id, v.poll_interval_ms || 1000);
}

function renderOperation(v, refreshFailed) {
  const op = v.operation;
  const id = op.id;
  const app = state.apps.find(a => a.id === op.app_id);
  const acts = v.permitted_actions || [];
  const sec = el("section", { class: "card op", "aria-labelledby": "op-h" });
  const kind = { succeeded: "ok", failed: "bad", blocked: "warn", cancelled: "", interrupted: "bad" }[op.state] || "";
  sec.append(el("div", { class: "row" }, el("h3", { id: "op-h" }, (OP_LABELS[op.action] || op.action) + (app ? " " + app.name : "")), badge(opStateText(op), kind),
    el("button", { type: "button", onclick: () => { state.openOp = null; stopPolling(); document.getElementById("op-panel").replaceChildren(); } }, "Close")));
  const goal = op.request && op.request.goal;
  if (goal) sec.append(el("p", {}, "You asked: " + goal));
  if (op.error) sec.append(status(op.error.reason, op.state === "blocked" ? "warn" : "bad"));
  if (op.error && op.error.code === "needs_official_url") sec.append(el("p", {}, "ATL could not identify an official source. Reply below with the app's official https address, or start a new request with it."));
  if (refreshFailed) sec.append(status("The app list could not be refreshed, so its current state is unknown.", "warn"), button("Refresh", refreshApps));
  if (op.state === "succeeded" && app && (app.actions || []).includes("launch") && ["install", "configure", "repair", "update", "start", "reinstall"].includes(op.action)) {
    sec.append(el("div", { class: "row" }, status("Completed. The app reports it is ready.", "ok"), button("Open application", async () => launchApp(app, sec), "primary")));
  }
  // Cancel and recovery controls stay bound to the server's permitted actions.
  const bar = el("div", { class: "row" });
  const actionMap = { cancel: ["Cancel operation", "cancel", "danger"], reject: ["Reject plan", "reject", "danger"], resume: ["Resume", "resume"], cleanup: ["Clean up", "cleanup", "danger"], retry: ["Try again", "retry"] };
  for (const a of acts) {
    if (!actionMap[a]) continue;
    const [label, path, cls] = actionMap[a];
    bar.append(button(label, async () => {
      const r = await act(sec, () => a === "retry" ? idemCall("retry:" + id, "POST", "/operations/" + id + "/retry") : api("POST", "/operations/" + id + "/" + path), label + " requested.");
      if (r && r.operation && r.operation.id !== id) { follow(r.operation.id); return; }
      if (r) showOperation(id);
    }, cls));
  }
  if (bar.children.length) sec.append(bar);
  let blocked = false;
  if (v.proposal && (op.state === "awaiting_approval" || op.approved_revision)) { const av = approvalView(op, v); blocked = av.dataset.blocked === "1"; sec.append(av); }
  if (acts.includes("message")) sec.append(messageBox(op, blocked));
  if (op.state === "verifying" && op.current_step === "awaiting_owner_observation" && v.report) sec.append(observationView(op, v));
  const needReply = op.state === "researching" && op.current_step === "awaiting_owner";
  const conv = details("conv-" + id, "Installer conversation (" + v.messages.length + ")", needReply);
  for (const msg of v.messages) conv.append(el("div", { class: "msg " + msg.role }, el("div", { class: "who" }, msg.role + " · " + msg.at), el("pre", {}, msg.body)));
  sec.append(conv);
  if (v.sources && v.sources.length) sec.append(details("src-" + id, "Evidence sources", false, el("ul", {}, v.sources.map(s => el("li", {}, s.canonical_url + " (" + s.status + ", " + s.retrieved_at + ", " + bytes(s.bytes) + ")")))));
  if (v.effects && v.effects.length) {
    const t = el("table", {}, el("tr", {}, el("th", {}, "#"), el("th", {}, "Resource"), el("th", {}, "Effect"), el("th", {}, "Outcome"), el("th", {}, "Detail")));
    for (const e of v.effects) t.append(el("tr", {}, el("td", {}, e.seq), el("td", {}, e.kind + " " + e.name), el("td", {}, e.effect), el("td", {}, e.state), el("td", {}, e.detail || "")));
    sec.append(details("journal-" + id, "Resource journal", false, el("div", { class: "table-wrap" }, t)));
  }
  if (op.recovery && op.recovery.measurement_source) {
    const r = op.recovery;
    sec.append(el("p", { class: "muted" }, "Logical bytes removed: " + bytes(r.logical_bytes_removed) + ((r.logical_unknown || []).length ? " plus unknown (" + r.logical_unknown.join(", ") + ")" : "") +
      " · measured storage reclaimed: " + (r.measured_reclaimed_bytes === null || r.measured_reclaimed_bytes === undefined ? "unknown" : bytes(r.measured_reclaimed_bytes)) + " (" + r.measurement_source + ")"));
  }
  if (v.steps && v.steps.length) {
    const t = el("table", {}, el("tr", {}, el("th", {}, "Step"), el("th", {}, "Action"), el("th", {}, "State"), el("th", {}, "Detail")));
    for (const s of v.steps) t.append(el("tr", {}, el("td", {}, s.id), el("td", {}, s.action), el("td", {}, s.state), el("td", {}, (s.error || "") + (s.output ? " " + s.output.slice(0, 300) : "") + (s.truncated ? " [truncated]" : ""))));
    sec.append(details("steps-" + id, "Execution steps", false, el("div", { class: "table-wrap" }, t)));
  }
  if (v.report) sec.append(details("report-" + id, "Verification report: " + v.report.result, false, el("pre", {}, JSON.stringify(v.report, null, 2))));
  if (v.installer_charges && v.installer_charges.length) sec.append(el("p", { class: "muted" }, "Installation assistant charges (separate from the app's billing): " + v.installer_charges.map(c => c.amount_micros === null ? "unknown (" + c.basis + ")" : micros(c.amount_micros, c.currency)).join(", ")));
  sec.append(details("opid-" + id, "Technical details", false, el("p", { class: "muted" }, "Operation " + id + " · state " + op.state + (op.current_step ? " · step " + op.current_step : "") + (op.digest ? " · digest " + op.digest : ""))));
  return sec;
}

function messageBox(op, preferChanges) {
  const id = op.id;
  const t = el("textarea", { "aria-label": "Message to the installation assistant", maxlength: "8000" });
  t.value = state.drafts.get(id) || "";
  t.addEventListener("input", () => state.drafts.set(id, t.value));
  const awaitingReply = op.state === "researching" && op.current_step === "awaiting_owner";
  const applying = op.state === "applying" || op.state === "verifying";
  const revise = !awaitingReply;
  const label = awaitingReply ? "Send reply" : applying ? "Pause and request changes" : "Request changes";
  const send = button(label, async () => {
    if (!t.value.trim()) { announce("Write a message first."); t.focus(); return; }
    const r = await act(box, () => api("POST", "/operations/" + id + "/messages", { body: t.value, revise }), awaitingReply ? "Reply sent." : "Changes requested; the plan was invalidated.");
    if (r) { state.drafts.delete(id); showOperation(id); }
  }, awaitingReply || preferChanges ? "primary" : "");
  const box = el("div", { class: "msgbox" }, el("h3", {}, awaitingReply ? "The installation assistant needs your reply" : "Request changes"),
    awaitingReply ? null : el("p", { class: "muted" }, applying ? "Sending this invalidates the approved plan before ATL's next step and asks for a revised plan." : "Describe what should change. The current plan is withdrawn and a revised plan will need your approval."),
    t, el("p", { class: "muted" }, SAFE_INPUT), send);
  return box;
}

function observationView(op, v) {
  const box = el("div", { class: "card" }, el("h3", {}, "Your observation is needed"));
  const checks = (v.proposal && v.proposal.checks) || [];
  // No existing action lets the owner reach this candidate before it is
  // ready, so a pass cannot be recorded here (spec §4.7–§4.8).
  box.append(status("ATL has no supported way for you to try this candidate before it is ready, so this check cannot be passed here. Cancel the operation, or record that it could not be confirmed, then request a plan with an automatic check.", "warn"));
  for (const c of v.report.checks.filter(c => c.outcome === "untested")) {
    const pc = checks.find(x => x.id === c.check_id) || {};
    const note = el("input", { type: "text", "aria-label": "Note (optional)" });
    box.append(el("div", { class: "card" }, el("p", {}, (pc.feature || c.check_id) + (c.mandatory ? " (required)" : "")),
      el("p", {}, "Try: " + (pc.fixture || "Unknown")), el("p", {}, "Should happen: " + (pc.expected || c.expected)),
      el("div", { class: "row" }, note, button("It could not be confirmed", async () => { if (await act(box, () => api("POST", "/operations/" + op.id + "/observe", { check_id: c.check_id, outcome: "fail", note: note.value }), "Recorded.")) showOperation(op.id); }, "danger"))));
  }
  return box;
}

// ---------- approval (spec §4.7) ----------
function resolveRes(id) {
  if (String(id).startsWith("new-volume:")) return { id, label: "New app data volume " + id.slice(11), kind: "volume", sensitivity: "app", location: "engine volume" };
  return state.resources.find(x => x.id === id) || null;
}
function grantText(g) {
  const r = resolveRes(g.resource_id);
  if (g.resource_id === "res_loopback") return "Opens on this computer only (127.0.0.1), port " + (g.destination || "Unknown");
  if (g.resource_id === "res_egress") return "Internet access to " + (g.destination || "Unknown destination");
  if (!r) return "Unknown resource (" + g.resource_id + ")";
  const kindName = { folder: "folder", model: "model file", device: "device", endpoint: "AI endpoint", credential: "stored credential", volume: "data volume" }[r.kind] || r.kind;
  return r.label + " (" + kindName + (r.sensitivity === "private" ? ", private" : "") + ")";
}
const MODE_TEXT = { read: "read only", read_write: "read and write", connect: "connect", publish: "publish", use: "use", inject: "use credential" };

function approvalView(op, v) {
  const p = v.proposal;
  const awaiting = op.state === "awaiting_approval";
  const req = op.request || {};
  const app = state.apps.find(a => a.id === op.app_id);
  const box = el("div", { class: "card approval" }, el("h3", {}, (OP_LABELS[op.action] || op.action) + (app ? " " + app.name : "") + " · plan revision " + p.revision + (awaiting ? " — awaiting your approval" : "")));
  // 1. Purpose, from the request (not a generated description).
  box.append(el("p", {}, "Purpose: " + (req.goal || "Unknown")));
  // 2. Providers, billing and money.
  const inst = routeByID(op.installer_route_id);
  const appRouteID = req.app_route_policy && req.app_route_policy.route_id;
  const appRoute = appRouteID ? routeByID(appRouteID) : null;
  const L = p.limits || {}, E = p.estimates || {};
  box.append(el("h4", {}, "AI providers and money"), el("dl", {},
    el("dt", {}, "Installation assistant"), el("dd", {}, inst ? inst.label + " — " + inst.billing_basis : "Unknown (" + op.installer_route_id + ")"),
    el("dt", {}, "AI used by this app"), el("dd", {}, appRouteID ? (appRoute ? appRoute.label + " — " + appRoute.billing_basis : "Unknown (" + appRouteID + ")") : "None (no provider credentials)"),
    el("dt", {}, "Spend you authorised for this request"), el("dd", {}, req.limits ? micros(req.limits.spend_max_micros, req.limits.currency) : "Unknown"),
    el("dt", {}, "Estimated charges in the plan"), el("dd", {}, "App: " + micros(E.app_cost_micros, E.currency) + " · Installation assistant: " + micros(E.installer_cost_micros, E.currency)),
    el("dt", {}, "Spend figure in the plan"), el("dd", {}, micros(L.spend_max_micros, L.currency) + " (the plan's own figure, not your authorised ceiling)")));
  // 3. Size and enforced limits.
  box.append(el("h4", {}, "Size and limits"), el("dl", {},
    el("dt", {}, "Download (estimate)"), el("dd", {}, bytes(E.download_bytes)),
    el("dt", {}, "Installed size (estimate)"), el("dd", {}, bytes(E.installed_bytes)),
    el("dt", {}, "Writable data (estimate)"), el("dd", {}, bytes(E.writable_bytes)),
    el("dt", {}, "Measured free space"), el("dd", {}, bytes(v.free_bytes && v.free_bytes.guest_free_bytes)),
    el("dt", {}, "Enforced limits"), el("dd", {}, "memory " + bytes(L.memory_max_bytes) + ", CPU " + (L.cpu_max_millis === null || L.cpu_max_millis === undefined ? "unlimited" : L.cpu_max_millis / 1000 + " cores") +
      ", duration " + (L.duration_max_seconds === null || L.duration_max_seconds === undefined ? "none" : L.duration_max_seconds + " s") + ", download ceiling " + (L.download_max_bytes === null || L.download_max_bytes === undefined ? "none requested" : bytes(L.download_max_bytes)))));
  // 4. Access, network, publication and credentials, with changes.
  const gt = el("table", {}, el("tr", {}, el("th", {}, "What"), el("th", {}, "Access"), el("th", {}, "Lifetime"), el("th", {}, "Exact record")));
  for (const g of p.grants) {
    const r = resolveRes(g.resource_id);
    gt.append(el("tr", {}, el("td", {}, grantText(g)), el("td", {}, MODE_TEXT[g.mode] || g.mode), el("td", {}, g.scope),
      el("td", {}, details("grant-" + op.id + "-" + g.id, "Details", false, el("span", { class: "muted" }, g.id + " · " + g.resource_id + (r && r.location ? " · " + r.location : " · location Unknown") + (g.destination ? " · " + g.destination : ""))))));
  }
  const dests = p.grants.filter(g => g.destination && g.resource_id === "res_egress").map(g => g.destination);
  box.append(el("h4", {}, "App access, network and credentials"), el("div", { class: "table-wrap" }, gt),
    el("p", {}, "Internet destinations: " + (dests.length ? dests.join(", ") : "none")));
  if (app && app.manifest && Array.isArray(app.manifest.resources)) {
    const key = g => g.resource_id + "|" + g.mode + "|" + (g.destination || "");
    const before = new Set(app.manifest.resources.map(key)), after = new Set(p.grants.map(key));
    const added = p.grants.filter(g => !before.has(key(g))), removed = app.manifest.resources.filter(g => !after.has(key(g)));
    box.append(el("p", {}, "Changes from the installed app: " + (added.length || removed.length ? "" : "none")),
      added.length ? el("ul", {}, added.map(g => el("li", {}, "Adds " + grantText(g) + " · " + (MODE_TEXT[g.mode] || g.mode)))) : null,
      removed.length ? el("ul", {}, removed.map(g => el("li", {}, "Removes " + grantText(g) + " · " + (MODE_TEXT[g.mode] || g.mode)))) : null);
  }
  // 5. Retained data, recovery, unknowns and checks.
  const ret = p.retention || {}, rec = p.recovery || {};
  box.append(el("h4", {}, "Data and recovery"), el("dl", {},
    el("dt", {}, "Data kept on removal"), el("dd", {}, (ret.persistent_data || []).map(d => d.volume + " (" + d.purpose + ")").join("; ") || "none"),
    el("dt", {}, "If it fails"), el("dd", {}, rec.rollback || "Unknown"),
    rec.irreversible_migration ? el("dt", {}, "Migration") : null, rec.irreversible_migration ? el("dd", {}, status("This plan includes a data migration that cannot be undone.", "warn")) : null));
  box.append(el("h4", {}, "Check that it works"));
  const ul = el("ul", { class: "checks" });
  for (const c of p.checks) ul.append(el("li", {}, el("div", {}, (c.mandatory ? "Required: " : "Optional: ") + c.feature),
    el("div", {}, "Try: " + c.fixture), el("div", {}, "Should happen: " + c.expected),
    c.kind === "interactive" ? el("div", { class: "muted" }, "Owner observation (you check this yourself)") : details("probe-" + op.id + "-" + c.id, "How ATL checks it", false, probeView(c))));
  box.append(ul, details("evidence-" + op.id, "Evidence", false, el("ul", {}, p.evidence.map(e => el("li", {}, e.claim + " — " + e.url)))));
  if (!awaiting) return box;
  const unknowns = v.unknowns || [];
  if (unknowns.length) box.append(status("Unknown: " + unknowns.join("; "), "warn"));
  // Private-mode switch: resolved from the exact plan and current records.
  const resIDs = new Set(p.grants.map(g => g.resource_id));
  for (const s of p.steps || []) for (const mt of (s.params && s.params.mounts) || []) resIDs.add(mt.resource_id);
  const unresolved = [...resIDs].filter(rid => !resolveRes(rid));
  const privateGrant = [...resIDs].some(rid => { const r = resolveRes(rid); return r && r.sensitivity === "private"; });
  const conversion = app ? (!app.private && privateGrant) : privateGrant;
  let blockReason = "";
  if (conversion) {
    const affected = ((app && app.manifest && app.manifest.resources) || []).filter(g => g.resource_id === "res_egress" || g.resource_id === "res_loopback" || (resolveRes(g.resource_id) || {}).kind === "credential");
    box.append(el("div", { class: "card blocker" }, el("h4", {}, "This app will switch to private mode"),
      el("p", {}, "Private mode bars internet access and cloud AI for this app. " + PRIVACY),
      el("p", {}, affected.length ? "Affected existing access: " + affected.map(grantText).join("; ") : "No existing internet destinations or credentials are affected.")));
    if (unresolved.length || !app) blockReason = "Some effects of this plan cannot be resolved (" + (unresolved.join(", ") || "app record") + "). Refresh, or request changes.";
  }
  const interactive = p.checks.filter(c => c.mandatory && c.kind === "interactive");
  if (interactive.length) blockReason = "A required check (" + interactive.map(c => c.feature).join(", ") + ") needs you to try the app before it is ready, and ATL has no supported way to do that for this candidate. Request changes so the plan uses an automatic check.";
  const ackKey = k => op.id + "|" + op.revision + "|" + op.digest + "|" + k;
  const mk = k => { const cb = el("input", { type: "checkbox" }); cb.checked = !!state.acks.get(ackKey(k)); cb.addEventListener("change", () => { state.acks.set(ackKey(k), cb.checked); sync(); }); return cb; };
  const ackU = unknowns.length ? mk("unknowns") : null;
  const ackC = conversion ? mk("conversion") : null;
  if (ackU) box.append(el("label", { class: "check" }, ackU, "I accept these disclosed unknowns for revision " + p.revision));
  if (ackC) box.append(el("label", { class: "check" }, ackC, "I understand this plan makes the app private: no internet access and no cloud AI"));
  if (blockReason) box.append(status(blockReason, "bad"), button("Refresh", async () => showOperation(op.id)));
  const ap = button("Approve revision " + p.revision, async () => {
    const r = await act(box, () => api("POST", "/operations/" + op.id + "/approve", { revision: op.revision, digest: op.digest, acknowledge_unknowns: ackU ? ackU.checked : false }), "Approved; applying.");
    if (r) showOperation(op.id);
  }, blockReason ? "" : "primary");
  const sync = () => { ap.disabled = !!blockReason || (ackU && !ackU.checked) || (ackC && !ackC.checked); };
  ap._sync = sync; sync();
  box.append(el("div", { class: "row" }, ap, el("span", { class: "muted" }, blockReason ? "Approval withheld." : "Request changes or Reject below if this is not what you want.")),
    details("digest-" + op.id, "Plan digest", false, el("p", { class: "muted" }, op.digest)));
  if (blockReason) { box.dataset.blocked = "1"; box.append(el("p", {}, "Use Request changes below.")); }
  return box;
}
function probeView(c) {
  if (c.http) {
    const h = c.http;
    return el("dl", {}, el("dt", {}, "Request"), el("dd", {}, h.method + " port " + h.port_name + " " + h.path),
      h.body !== null && h.body !== undefined ? el("dt", {}, "Payload") : null, h.body !== null && h.body !== undefined ? el("dd", {}, el("pre", {}, h.body)) : null,
      el("dt", {}, "Expects"), el("dd", {}, "status " + h.expect_status + (h.expect_body_contains ? " and a body containing \"" + h.expect_body_contains + "\"" : "")),
      h.expect_body_contains ? null : el("dd", {}, status("No body assertion: only the status is checked, not the answer you expect.", "warn")));
  }
  if (c.cli) {
    const x = c.cli;
    return el("dl", {}, el("dt", {}, "Command"), el("dd", {}, el("pre", {}, x.argv.join(" "))),
      el("dt", {}, "Expects"), el("dd", {}, "exit " + x.expect_exit + (x.expect_output_contains ? " and output containing \"" + x.expect_output_contains + "\"" : "")),
      x.expect_output_contains ? null : el("dd", {}, status("No output assertion: only the exit code is checked.", "warn")));
  }
  return el("p", { class: "muted" }, "No probe.");
}

function personalCard(routes, personal) {
  const c = el("section", { class: "card" }, el("h3", {}, "Personal OpenClaw (optional)"),
    el("p", { class: "muted" }, "Your own assistant, separate from the installer: its own state, credentials and network. Its conversations cannot use installer authority."));
  const enabled = routes.filter(r => r.enabled);
  if (!enabled.length) { c.append(el("p", {}, "Enable a model route in Settings to use it.")); return c; }
  const sel = el("select", {}, enabled.map(r => el("option", { value: r.id }, r.label + " — " + r.billing_basis)));
  const start = async approveCreate => {
    const r = await act(c, () => api("POST", "/personal/configure", { route_id: sel.value, approve_create: approveCreate }), "Personal OpenClaw is running on this computer only.");
    if (r) { window.open(r.url, "_blank", "noopener"); if (approveCreate) pageApps(); }
  };
  if (personal && personal.created) {
    c.append(el("div", { class: "row" }, field("Model route", sel, "Approve the route for consumer \"personal\" in Settings first."),
      el("button", { type: "button", class: "primary", onclick: () => start(false) }, "Start and open")));
  } else {
    const create = el("button", { type: "button" }, "Create personal OpenClaw…");
    create.addEventListener("click", () => dialog("Create your personal OpenClaw?", [
      el("p", {}, "This is optional. ATL will create:"), el("ul", {}, (personal ? personal.creates : []).map(x => el("li", {}, x))),
      field("Model route", sel, "Approve the route for consumer \"personal\" in Settings first.")],
      [{ label: "Create and open", kind: "primary", run: () => start(true) }]));
    c.append(el("p", {}, "Not created. Nothing runs for it until you choose to create it."), create);
  }
  return c;
}

// ---------- request form: install, configure, repair, update (spec §4.4, §4.6) ----------
const RES_KINDS = { folder: "folder", model: "model file", device: "device", endpoint: "AI endpoint" };
const MAINT_GOALS = {
  repair: n => "Restore " + n + " so its previously verified features work again.",
  update: n => "Update " + n + " while keeping its existing data and functionality.",
};

// Loads the last committed configuration of an installed app: the
// manifest's own operation and revision, verified against each other, plus
// the app's current committed grants. Returns {prov, problems, grants...}.
async function loadPrefill(a) {
  const out = { provenance: false, problems: [], request: null, proposal: null, grantsOK: false, grants: [] };
  // Grants: a valid empty response is an empty array; anything else blocks.
  try {
    const gs = await api("GET", "/grants?subject=" + encodeURIComponent(a.id));
    if (Array.isArray(gs) && gs.every(g => g && typeof g.resource_id === "string" && typeof g.state === "string")) { out.grantsOK = true; out.grants = gs; }
    else out.problems.push("The app's current access could not be read (unexpected response).");
  } catch (e) { out.problems.push("The app's current access could not be read: " + e.message); }
  const man = a.manifest;
  if (!man || !man.operation_id || !man.revision) { out.problems.push("The installed configuration does not record the plan that produced it."); return out; }
  try {
    const v = await api("GET", "/operations/" + encodeURIComponent(man.operation_id));
    const op = v && v.operation;
    if (!op || op.id !== man.operation_id || op.app_id !== a.id) { out.problems.push("The recorded operation does not belong to this app."); return out; }
    if (!op.request || !["install", "configure", "repair", "update"].includes(op.action)) { out.problems.push("The app was last changed by " + (OP_LABELS[op.action] || op.action) + ", which has no saved request."); return out; }
    if (op.state !== "succeeded" || op.approved_revision !== man.revision) { out.problems.push("The recorded operation did not commit this revision."); return out; }
    const pv = await api("GET", "/operations/" + encodeURIComponent(op.id) + "/proposal/" + man.revision);
    const p = pv && pv.proposal;
    if (!p || pv.revision !== man.revision || p.revision !== man.revision || p.request_id !== op.request.request_id) { out.problems.push("The saved plan does not match the installed revision."); return out; }
    out.provenance = true; out.op = op; out.request = op.request; out.proposal = p;
  } catch (e) { out.problems.push("The saved request could not be read: " + e.message); }
  return out;
}

// Union of owner-requested and committed mandatory checks (spec §4.6).
function mergeChecks(reqChecks, manChecks) {
  const same = (x, y) => x.fixture === y.fixture && x.expected === y.expected && !!x.mandatory === !!y.mandatory;
  const out = [];
  const man = (manChecks || []).filter(c => c.mandatory);
  const req = (reqChecks || []).filter(c => c.mandatory);
  for (const m of man) {
    const r = req.find(x => x.id === m.id);
    if (!r || same(r, m)) out.push({ id: m.id, feature: m.feature, mandatory: true, kind: m.kind, fixture: m.fixture, expected: m.expected });
    else out.push({ id: m.id, conflict: { request: r, app: m } });
  }
  for (const r of req) if (!man.some(m => m.id === r.id)) out.push({ id: r.id, feature: r.feature, mandatory: true, kind: r.kind, fixture: r.fixture, expected: r.expected, review: true });
  return out;
}

async function requestForm(container, opts) {
  opts = opts || {};
  const token = {};
  container._token = token;
  const live = () => container._token === token && document.body.contains(container);
  const action = opts.action || "install";
  const install = action === "install";
  const a = opts.app;
  setKids(container, status("Loading…"));
  let routes, res, settings, pre = null;
  try {
    [routes, res, settings] = await Promise.all([api("GET", "/routes"), api("GET", "/resources"), api("GET", "/settings")]);
    if (!install) pre = await loadPrefill(a);
  } catch (e) { if (live()) setKids(container, status("Could not load the form: " + e.message, "bad")); return; }
  if (!live()) return;
  state.routes = routes; state.resources = res;
  const knownBilling = settings["policy.subscription_only"] === "true";
  const form = el("form", { class: "card request", novalidate: true });
  const errSlot = el("div", { class: "result" });
  const prov = pre && pre.provenance;
  const prior = prov ? pre.request : null;

  // --- target ---
  const name = el("input", { type: "text", value: opts.name || "", maxlength: "200", autocomplete: "off" });
  const url = el("input", { type: "url", value: opts.url || "", placeholder: "https://", autocomplete: "off" });
  const title = install ? "Install " + (opts.name || "an app") : (OP_LABELS[action] || action) + " " + a.name;
  form.append(el("h3", {}, title));
  if (install) {
    form.append(field("App name", name), field("Official web address (optional)", url, opts.url ? "From the catalogue." + (opts.verified === false ? " This link has not been verified yet." : "")
      : "If ATL cannot identify an official source from the name, it asks you for the address."));
  }
  if (pre && pre.problems.length) form.append(status("Saved settings are incomplete: " + pre.problems.join(" ") + " Review every field below.", "warn"));

  // --- goal ---
  const goal = el("textarea", { maxlength: "4000", placeholder: "e.g. I want to ask questions about my PDF files." });
  if (action === "repair" || action === "update") goal.value = MAINT_GOALS[action](a.name);
  form.append(field(install ? "What would you like to do with it?" : action === "configure" ? "What would you like to change?" : "What should happen?", goal,
    action === "configure" && prior ? "Previously: " + prior.goal : "Describe the result in everyday words."));

  // --- checks ---
  const checkBox = el("fieldset", {}, el("legend", {}, "Check that it works"));
  const fixture = el("input", { type: "text", maxlength: "2000", placeholder: "What should we try?", "aria-label": "What should we try?" });
  const expected = el("input", { type: "text", maxlength: "2000", placeholder: "What should happen?", "aria-label": "What should happen?" });
  const feature = el("input", { type: "text", value: install ? "Requested task" : "Requested change", maxlength: "200" });
  const kind = el("select", {}, ["interactive", "http", "cli"].map(k => el("option", { value: k }, k === "interactive" ? "Let the installation assistant choose (default)" : k)));
  const newCheck = el("div", {}, field("What should we try?", fixture, "e.g. Use a public sample PDF containing the words 'blue bicycle', or ask 'What is 2 + 2?' using a sample conversation."),
    field("What should happen?", expected, "e.g. The app answers that the bicycle is blue, or the app returns an answer of 4."));
  let merged = [];
  const reviews = []; // [{select, item}]
  let changeYes = null, changeNo = null;
  if (install) {
    checkBox.append(el("p", { class: "muted" }, "Describe one concrete thing to try and what you expect to see. The installation assistant turns it into an automatic check; you do not need commands, ports or web addresses."), newCheck);
    checkBox.append(button("I just want to open the app", async () => {
      const n = name.value.trim() || "the app";
      fixture.value = "Open " + n + "'s main page or start screen";
      expected.value = n + " shows its main page or start screen without an error";
      fixture.focus();
    }));
  } else {
    const manChecks = a.manifest && Array.isArray(a.manifest.health_checks) ? a.manifest.health_checks : [];
    merged = mergeChecks(prior ? prior.checks : [], manChecks);
    const ul = el("ul", { class: "checks" });
    for (const c of merged) {
      if (c.conflict) {
        const sel = el("select", { "aria-label": "Which version of check " + c.id }, el("option", { value: "" }, "(choose)"),
          el("option", { value: "app" }, "Keep the installed app's version"), el("option", { value: "request" }, "Keep your original request's version"));
        reviews.push({ select: sel, item: c });
        ul.append(el("li", {}, status("Check " + c.id + " differs between your original request and the installed app. Choose one.", "warn"),
          el("div", {}, "Installed app: try " + c.conflict.app.fixture + " → " + c.conflict.app.expected),
          el("div", {}, "Original request: try " + c.conflict.request.fixture + " → " + c.conflict.request.expected), sel));
      } else if (c.review) {
        const sel = el("select", { "aria-label": "Keep check " + c.id }, el("option", { value: "" }, "(choose)"), el("option", { value: "keep" }, "Keep this check"), el("option", { value: "drop" }, "Drop it"));
        reviews.push({ select: sel, item: c });
        ul.append(el("li", {}, "Try: " + c.fixture + " → " + c.expected, el("div", { class: "muted" }, "From your original request; not recorded on the installed app."), sel));
      } else ul.append(el("li", {}, "Try: " + c.fixture + " → " + c.expected));
    }
    checkBox.append(merged.length ? el("div", {}, el("p", {}, "These saved checks are carried over:"), ul) : status("No verified checks are saved for this app. Add one below.", "warn"));
    if (action === "configure") {
      changeYes = el("input", { type: "radio", name: "chg-" + a.id, value: "yes" });
      changeNo = el("input", { type: "radio", name: "chg-" + a.id, value: "no" });
      const syncNew = () => { newCheck.hidden = !(changeYes.checked || !merged.length); };
      changeYes.addEventListener("change", syncNew); changeNo.addEventListener("change", syncNew);
      checkBox.append(el("fieldset", {}, el("legend", {}, "Does this add or change what the app does?"),
        el("label", { class: "check" }, changeYes, "Yes — add a check for the new behaviour"), el("label", { class: "check" }, changeNo, "No")), newCheck);
      syncNew();
    } else {
      checkBox.append(newCheck);
      newCheck.hidden = !!merged.length;
    }
  }
  checkBox.append(el("p", { class: "muted" }, SAFE_INPUT));
  form.append(checkBox);

  // --- privacy and resources ---
  const priv = el("input", { type: "checkbox" });
  const committed = pre && pre.grantsOK ? pre.grants.filter(g => g.state === "committed") : [];
  const selectable = res.filter(r => Object.keys(RES_KINDS).includes(r.kind));
  const resBoxes = selectable.map(r => {
    const cur = committed.find(g => g.resource_id === r.id);
    const cb = el("input", { type: "checkbox", value: r.id, checked: !!cur });
    return el("label", { class: "check" }, cb, r.label + " (" + RES_KINDS[r.kind] + (r.sensitivity === "private" ? ", private" : "") + ")" + (cur ? " — currently " + (MODE_TEXT[cur.mode] || cur.mode) : ""));
  });
  const resInputs = () => resBoxes.map(l => l.querySelector("input"));
  const missing = [];
  if (!install && a.manifest && Array.isArray(a.manifest.resources)) {
    for (const g of a.manifest.resources) {
      if (String(g.resource_id).startsWith("new-volume:") || g.resource_id === "res_egress" || g.resource_id === "res_loopback") continue;
      const r = res.find(x => x.id === g.resource_id);
      if (!r) missing.push(g.resource_id + " (no longer registered)");
      else if (Object.keys(RES_KINDS).includes(r.kind) && !committed.some(c => c.resource_id === g.resource_id)) missing.push(r.label + " (access no longer committed)");
    }
  }
  if (prior) for (const rid of prior.resource_ids || []) {
    if (!committed.some(c => c.resource_id === rid) && !missing.some(x => x.startsWith(rid))) {
      const r = res.find(x => x.id === rid);
      missing.push((r ? r.label : rid) + " (offered before, not currently granted)");
    }
  }
  const privHint = el("div");
  if (install) form.append(el("label", { class: "check" }, priv, "Keep this app's processing on this computer (limitations apply)"));
  else form.append(el("p", {}, "Current privacy mode: " + (a.private ? "Private" : "Not private") + " (informational)."));
  form.append(privHint);
  form.append(el("fieldset", {}, el("legend", {}, "Files and models it may use"),
    resBoxes.length ? resBoxes : el("p", { class: "muted" }, "No folders or models registered yet (Workspace)."),
    missing.length ? status("Not offered automatically: " + missing.join("; ") + ". Select a resource again only if you want to offer it.", "warn") : null,
    el("p", { class: "muted" }, "Nothing is granted until you approve a plan that asks for it.")));
  const convAck = el("input", { type: "checkbox" });
  const convBox = el("div", { class: "card blocker", hidden: true }, el("p", {}, "You offered private access to an app that is not private. Planning will use the private installer. If you approve a plan that takes this private access, the app becomes private: it loses internet access and cannot use cloud AI."),
    el("label", { class: "check" }, convAck, "I understand that approving such a plan makes this app private"));
  form.append(convBox);

  // --- providers ---
  const instSel = el("select", {});
  const appSel = el("select", {});
  const instNote = el("div", { class: "muted" });
  const appNote = el("div");
  const priorInst = prior ? prior.installer_route_id : null;
  const priorApp = !install ? (a.manifest && a.manifest.provider_route ? a.manifest.provider_route.route_id : null) : null;
  let instTouched = false;
  instSel.addEventListener("change", () => { instTouched = true; });
  form.append(field("Installation assistant", instSel, null), instNote, field("AI used by this app", appSel, "Separate from the installation assistant. Only this provider's credential is given to the app, and only if the plan asks for it."), appNote);

  // --- spend and advanced limits ---
  const L = prior ? prior.limits : null;
  const spend = el("input", { type: "text", inputmode: "decimal", value: L ? exactMicros(L.spend_max_micros) : (install ? "0" : "") });
  const spendReconfirm = el("input", { type: "checkbox" });
  const spendRe = el("label", { class: "check", hidden: !(L && L.spend_max_micros > 0) }, spendReconfirm, "I confirm the saved spend allowance above");
  const spendField = el("div", {}, field("Spend allowance (USD)", spend, "Zero blocks pay-per-use providers. A pay-per-use key is usable only if its provider-enforced remaining cap is no larger than this allowance. The provider's cap is not a per-operation budget."), spendRe);
  const capNote = el("div");
  const paidSlot = el("div");
  const num = (v, f) => v === null || v === undefined ? "" : String(f(v));
  const mem = el("input", { type: "number", min: "0", placeholder: "MiB (optional)", value: L ? num(L.memory_max_bytes, x => x / 1048576) : "" });
  const cpu = el("input", { type: "number", min: "0.1", step: "0.1", placeholder: "cores (optional)", value: L ? num(L.cpu_max_millis, x => x / 1000) : "" });
  const dur = el("input", { type: "number", min: "60", value: L ? num(L.duration_max_seconds, x => x) : (install ? "1800" : "") });
  const dl = el("input", { type: "number", min: "0", placeholder: "MB (optional, enforced or refused)", value: L ? num(L.download_max_bytes, x => x / 1e6) : "" });
  const edited = new Set();
  for (const [k, inp] of [["memory", mem], ["cpu", cpu], ["duration", dur], ["download", dl], ["spend", spend]]) inp.addEventListener("input", () => { edited.add(k); if (k === "spend") { spendReconfirm.checked = false; spendRe.hidden = true; } sync(); });
  const advSpendSlot = el("div");
  const adv = details("adv-" + (a ? a.id : "new"), "Advanced limits and technical check settings", !install && !L,
    !install && !L ? status("Limits could not be taken from the saved request. Enter them explicitly.", "warn") : null,
    field("Memory ceiling (MiB)", mem), field("CPU ceiling (cores)", cpu, "Enforced by the container engine."), field("Operation duration (seconds)", dur), field("Download ceiling (MB)", dl),
    el("p", { class: "muted" }, "A hard writable-storage ceiling is not offered: this engine cannot enforce one on app volumes, so estimates are shown instead."),
    advSpendSlot,
    install || (action === "configure") ? el("div", {}, field("Feature name for your check", feature), field("Check kind", kind, "Normally leave this to the installation assistant: it supplies an automatic web or command check. An interactive check needs you to try the app yourself before it is ready, which ATL cannot offer for a new candidate.")) : null,
    prior && prov ? details("prior-limits", "Limits enforced by the previously approved plan (reference)", false, el("p", { class: "muted" }, JSON.stringify(pre.proposal.limits))) : null);
  form.append(paidSlot, capNote, adv);

  // --- re-evaluation ---
  function privatePlanning() {
    const offered = resInputs().filter(c => c.checked).map(c => res.find(r => r.id === c.value)).filter(Boolean);
    const committedPrivate = committed.some(g => { const r = res.find(x => x.id === g.resource_id); return r && r.sensitivity === "private"; });
    return (install ? priv.checked : !!a.private) || offered.some(r => r.sensitivity === "private") || committedPrivate;
  }
  function offeredPrivateToCloudApp() {
    if (install || a.private) return false;
    return resInputs().filter(c => c.checked).some(c => { const r = res.find(x => x.id === c.value); return r && r.sensitivity === "private"; });
  }
  let lastConvKey = "";
  function fillProviders(initial) {
    const ctx = { knownBilling, private: privatePlanning() };
    const cur = instSel.value;
    const opts = routes.map(r => ({ r, problems: installerProblems(r, ctx) }));
    const eligible = opts.filter(o => !o.problems.length);
    setKids(instSel, el("option", { value: "" }, "(choose a provider)"),
      opts.map(o => el("option", { value: o.r.id, disabled: !!o.problems.length }, o.r.label + " · " + o.r.model + " · " + (KIND_NAMES[o.r.kind] || o.r.kind) + (o.problems.length ? " — unavailable: " + o.problems.join(", ") : ""))));
    let pick = "";
    if (eligible.some(o => o.r.id === cur)) pick = cur;
    else if (initial && install && eligible.length === 1 && !isPaid(eligible[0].r)) pick = eligible[0].r.id;
    else if (initial && !install && priorInst && eligible.some(o => o.r.id === priorInst)) pick = priorInst;
    instSel.value = pick;
    setKids(instNote, 
      !routes.length || !eligible.length ? status(ctx.private ? "No eligible provider for private planning. Private planning needs an enabled local provider connected to an ATL private endpoint (Settings → Private installer and display)." : "No eligible provider. Connect one in Settings.", "warn") : null,
      pick && initial && install ? el("span", {}, "Preselected: your only eligible provider that is not pay-per-use.") : null,
      pick && initial && !install ? el("span", {}, "The provider used last time.") : null,
      !install && priorInst && !eligible.some(o => o.r.id === priorInst) ? status("The provider used last time (" + routeName(priorInst) + ") is not available now. Choose one explicitly.", "warn") : null);
    // App provider: retained visibly even when unavailable, never cleared silently.
    const curApp = appSel.dataset.init ? appSel.value : (install ? "" : (priorApp || ""));
    appSel.dataset.init = "1";
    const enabled = routes.filter(r => r.enabled);
    const list = [el("option", { value: "" }, "None — the app gets no AI provider credentials")];
    for (const r of enabled) list.push(el("option", { value: r.id }, r.label + " · " + r.billing_basis));
    if (curApp && !enabled.some(r => r.id === curApp)) list.push(el("option", { value: curApp }, routeName(curApp) + " — unavailable (turned off or missing)"));
    setKids(appSel, ...list);
    appSel.value = curApp;
  }
  function appProblem() {
    const id = appSel.value;
    if (!id) return "";
    const r = routeByID(id);
    if (!r || !r.enabled) return "The app's AI provider is unavailable (turned off or missing). Choose another or None.";
    if (privatePlanning() && !privateRoute(r)) return "This app will be planned privately, so it cannot use " + r.label + ". Choose an ATL private endpoint or None.";
    return "";
  }
  function paidRoutes() {
    const ids = [...new Set([instSel.value, appSel.value].filter(Boolean))];
    return ids.map(routeByID).filter(isPaid);
  }
  function sync() {
    const pp = privatePlanning();
    setKids(privHint, pp ? status(PRIVACY + " Planning runs on the local private installer; it needs an enabled local provider connected to an ATL private endpoint. No cloud provider is used.", "warn")
      : install ? el("p", { class: "muted" }, PRIVACY + " Private mode bars internet access and cloud AI for the app.") : null);
    const conv = offeredPrivateToCloudApp();
    const convKey = conv + "|" + resInputs().filter(c => c.checked).map(c => c.value).join(",") + "|" + appSel.value;
    if (convKey !== lastConvKey) { convAck.checked = false; lastConvKey = convKey; }
    convBox.hidden = !conv;
    const ap = appProblem();
    setKids(appNote, ap ? status(ap, "bad") : null);
    const paid = paidRoutes();
    (paid.length ? paidSlot : advSpendSlot).append(spendField);
    const sp = parseUSD(spend.value);
    const caps = paid.filter(r => r.cap && r.cap.remaining_micros !== null && r.cap.remaining_micros !== undefined);
    const total = caps.reduce((s, r) => s + r.cap.remaining_micros, 0);
    setKids(capNote, ...paid.map(r => el("p", { class: "muted" }, r.label + ": provider cap " + (r.cap ? micros(r.cap.limit_micros, r.cap.currency) + ", remaining " + micros(r.cap.remaining_micros, r.cap.currency) + " (" + r.quota_state + ")" : "Unknown"))),
      paid.length && sp !== null && caps.length && total > sp ? status("The providers' remaining caps (" + micros(total) + ") exceed this allowance (" + micros(sp) + "). Lower the key's limit at the provider or raise the allowance.", "bad") : null);
  }
  fillProviders(true);
  for (const x of [priv, ...resInputs()]) x.addEventListener("change", () => { fillProviders(false); sync(); });
  appSel.addEventListener("change", sync); instSel.addEventListener("change", sync);
  sync();

  // --- submit ---
  const label = install ? "Start assessment" : action === "configure" ? "Ask for a configuration plan" : action === "repair" ? "Ask for a repair plan" : "Ask for an update plan";
  const submit = el("button", { type: "submit", class: "primary" }, label);
  form.append(submit, errSlot);
  form.addEventListener("submit", ev => { ev.preventDefault(); withBusy(submit, doSubmit); });
  async function doSubmit() {
    const errs = [];
    const bad = (inp, msg) => { errs.push(msg); if (inp) inp.setAttribute("aria-invalid", "true"); };
    for (const x of form.querySelectorAll("[aria-invalid]")) x.removeAttribute("aria-invalid");
    const g = goal.value.trim(), fx = fixture.value.trim(), ex = expected.value.trim();
    if (install && !name.value.trim() && !url.value.trim()) bad(name, "Enter the app's name or official address.");
    if (install && url.value.trim() && !/^https:\/\/[^\s/]+/.test(url.value.trim())) bad(url, "The official address must start with https://.");
    if (!g) bad(goal, action === "configure" ? "Describe what you would like to change." : "Describe what you would like to do with it.");
    if (g.length > 4000) bad(goal, "Keep the description under 4000 characters.");
    const checks = [];
    for (const c of merged) {
      if (c.conflict) {
        const rv = reviews.find(x => x.item === c);
        if (!rv.select.value) { bad(rv.select, "Choose which version of check " + c.id + " to keep."); continue; }
        const src = rv.select.value === "app" ? c.conflict.app : c.conflict.request;
        checks.push({ id: c.id, feature: src.feature, mandatory: true, kind: rv.select.value === "app" ? c.conflict.app.kind : c.conflict.request.kind, fixture: src.fixture, expected: src.expected, http: null, cli: null });
      } else if (c.review) {
        const rv = reviews.find(x => x.item === c);
        if (!rv.select.value) { bad(rv.select, "Choose whether to keep check " + c.id + "."); continue; }
        if (rv.select.value === "keep") checks.push({ id: c.id, feature: c.feature, mandatory: true, kind: c.kind, fixture: c.fixture, expected: c.expected, http: null, cli: null });
      } else checks.push({ id: c.id, feature: c.feature, mandatory: true, kind: c.kind, fixture: c.fixture, expected: c.expected, http: null, cli: null });
    }
    let wantNew = install || !merged.length;
    if (action === "configure") {
      if (!changeYes.checked && !changeNo.checked) bad(changeYes, "Answer whether this adds or changes what the app does.");
      if (changeYes.checked) wantNew = true;
    }
    if (wantNew) {
      if (!fx) bad(fixture, "Describe what we should try.");
      if (!ex) bad(expected, "Describe what should happen.");
      let n = 1, cid = "c1";
      while (checks.some(c => c.id === cid) || merged.some(c => c.id === cid)) cid = "c" + (++n);
      if (fx && ex) checks.push({ id: cid, feature: feature.value.trim() || "Requested task", mandatory: true, kind: kind.value, fixture: fx, expected: ex, http: null, cli: null });
    }
    if (!checks.length) errs.push("At least one check is required.");
    if (!instSel.value) bad(instSel, "Choose the installation assistant's provider.");
    const ap = appProblem(); if (ap) bad(appSel, ap);
    if (offeredPrivateToCloudApp() && !convAck.checked) bad(convAck, "Confirm that you understand the private-mode change.");
    // Limits: untouched saved values are kept exactly; only edited fields are converted.
    const conv = (k, inp, f, orig) => {
      if (L && !edited.has(k)) return orig;
      const s = inp.value.trim();
      if (s === "") return null;
      const x = Number(s);
      if (!isFinite(x) || x < 0) { bad(inp, "Enter a valid number."); return null; }
      return f(x);
    };
    const memB = conv("memory", mem, x => Math.round(x * 1048576), L && L.memory_max_bytes);
    const cpuM = conv("cpu", cpu, x => Math.round(x * 1000), L && L.cpu_max_millis);
    let durS = conv("duration", dur, x => Math.round(x), L && L.duration_max_seconds);
    if (durS === null || durS === undefined) { if (install) durS = 1800; else bad(dur, "Enter the operation duration."); }
    const dlB = conv("download", dl, x => Math.round(x * 1e6), L && L.download_max_bytes);
    let spendM = L && !edited.has("spend") ? L.spend_max_micros : parseUSD(spend.value);
    if (spendM === null || spendM === undefined) bad(spend, "Enter the spend allowance in USD (up to six decimal places; 0 for none).");
    if (L && !edited.has("spend") && L.spend_max_micros > 0 && !spendReconfirm.checked) bad(spendReconfirm, "Confirm the saved spend allowance or change it.");
    const paid = paidRoutes();
    const caps = paid.filter(r => r.cap && r.cap.remaining_micros !== null && r.cap.remaining_micros !== undefined);
    if (paid.length && spendM !== null && caps.reduce((s, r) => s + r.cap.remaining_micros, 0) > spendM) errs.push("The providers' remaining caps exceed the spend allowance.");
    if (!install && pre && !pre.grantsOK) errs.push("The app's current access could not be read, so this request cannot be submitted. Refresh and try again.");
    if (errs.length) {
      setKids(errSlot, status(errs.join(" "), "bad"));
      const first = form.querySelector("[aria-invalid]"); if (first) first.focus();
      return;
    }
    const body = { action, goal: g, installer_route_id: instSel.value,
      app_route_policy: { route_id: appSel.value || null, require_known_billing: prior ? !!prior.app_route_policy.require_known_billing : true },
      resource_ids: resInputs().filter(c => c.checked).map(c => c.value), checks,
      limits: { memory_max_bytes: memB === undefined ? null : memB, cpu_max_millis: cpuM === undefined ? null : cpuM, duration_max_seconds: durS,
        download_max_bytes: dlB === undefined ? null : dlB, writable_max_bytes: null, spend_max_micros: spendM, currency: (L && L.currency) || "USD" },
      private: install ? priv.checked : !!a.private };
    if (install) { body.name = name.value.trim(); body.official_url = url.value.trim(); } else { body.app_id = a.id; }
    const gen0 = state.gen;
    const r = await act(errSlot, () => idemCall("op:" + (install ? "install" : a.id + ":" + action), "POST", "/operations", body), "Request accepted.");
    // A late response never pulls the owner away from a page they moved to.
    if (r && alive(gen0)) { state.openOp = r.operation_id; go("apps"); }
  }
  setKids(container, form);
  (install ? (name.value ? goal : name) : goal).focus();
}

// ---------- Discover ----------
async function pageDiscover() {
  const g = state.gen;
  const m = main();
  const q = el("input", { type: "search", "aria-label": "Search suggestions", placeholder: "Search suggestions" });
  const results = el("div", { class: "grid" });
  const formSlot = el("div");
  setKids(m, el("h2", {}, "Discover"), el("p", { class: "muted" }, "Suggestions are a starting point, not a promise that an app can be installed. Any app can be assessed by name or official address."),
    el("div", { class: "row" }, q, button("Assess any app", async () => requestForm(formSlot, {}))), formSlot, results, registerForm());
  let seq = 0;
  async function search() {
    const mine = ++seq;
    const r = await api("GET", "/catalogue?q=" + encodeURIComponent(q.value)).catch(e => ({ error: e.message }));
    if (!alive(g) || mine !== seq) return;
    if (r.error) { setKids(results, status("Could not load suggestions: " + r.error, "bad")); return; }
    setKids(results, ...r.entries.map(e => el("div", { class: "card" }, el("h3", {}, e.name), el("div", { class: "muted" }, e.category), el("p", {}, e.description),
      el("div", { class: "muted" }, "Use cases: " + e.use_cases.join(", ")), el("div", { class: "muted" }, e.official_url + (e.link_verified ? "" : " (link not yet verified)")),
      button("Assess", async () => { await requestForm(formSlot, { name: e.name, url: e.official_url, verified: e.link_verified }); formSlot.scrollIntoView && formSlot.scrollIntoView({ block: "start" }); }))));
  }
  q.addEventListener("input", () => { clearTimeout(q._t); q._t = setTimeout(search, 200); });
  search();
}
function registerForm() {
  const box = el("details", { class: "card" }, el("summary", {}, "Register an existing app or a shortcut"));
  const kind = el("select", {}, el("option", { value: "shortcut" }, "HTTPS shortcut (opens your browser)"), el("option", { value: "external" }, "Existing external app"));
  const name = el("input", { type: "text" });
  const url = el("input", { type: "url", placeholder: "https:// or http://127.0.0.1:port" });
  const launcher = el("input", { type: "text", placeholder: "/path/to/existing/launcher (external only)" });
  const b = el("button", { type: "button" }, "Register");
  b.addEventListener("click", () => act(box, () => api("POST", "/apps/register", { kind: kind.value, name: name.value, url: url.value, launcher: launcher.value }), "Registered. It appears in My apps with its actual management level."));
  box.append(el("p", { class: "muted" }, "Registrations get no managed isolation, uninstall or provider-revocation claims."), field("Kind", kind), field("Name", name), field("URL or endpoint", url), field("Launcher", launcher), b);
  return box;
}

// ---------- Workspace ----------
async function pageWorkspace() {
  const m = main();
  setKids(m, el("h2", {}, "Workspace"), status("Loading…"));
  let w;
  try { w = await api("GET", "/workspace"); } catch (e) { setKids(m, status(e.message, "bad")); return; }
  state.resources = w.resources;
  const eng = w.engine || {};
  const folders = w.resources.filter(r => r.kind === "folder");
  const apps = Object.keys(w.matrix);
  const mt = el("table", {}, el("tr", {}, el("th", {}, "Folder / model"), apps.map(a => el("th", {}, a))));
  for (const r of w.resources.filter(r => r.kind === "folder" || r.kind === "model")) {
    mt.append(el("tr", {}, el("td", {}, r.label + " [" + r.sensitivity + "]"), apps.map(a => {
      const c = w.matrix[a][r.id];
      if (!c) return el("td", {}, "none");
      return el("td", {}, "desired " + c.desired + " / observed " + c.observed, c.drift ? badge("drift", "bad") : null, c.observed === "unknown" ? badge("unknown", "warn") : null);
    })));
  }
  const add = el("div", { class: "card" }, el("h3", {}, "Add a named folder"));
  const lab = el("input", { type: "text" }), path = el("input", { type: "text", placeholder: "absolute path, or empty to create one under ATL's data folder" });
  const sens = el("select", {}, ["normal", "private", "public"].map(s => el("option", { value: s }, s)));
  add.append(field("Label", lab), field("Path", path), field("Sensitivity", sens, "Private folders are never reachable by cloud-capable apps; use a reviewed copy instead."),
    el("button", { type: "button", onclick: async () => { if (await act(add, () => api("POST", "/resources/folders", { label: lab.value, path: path.value, sensitivity: sens.value }), "Folder added.")) pageWorkspace(); } }, "Add folder"));
  const mod = el("div", { class: "card" }, el("h3", {}, "Models"));
  const mp = el("input", { type: "text", placeholder: "/path/to/model file" });
  mod.append(el("ul", {}, (w.models || []).map(x => el("li", {}, x.path + " · " + bytes(x.size_bytes) + " · " + (x.architecture || "") + " " + (x.quantisation || "")))), field("Register a local model file (read-only; GGUF metadata is read when present)", mp),
    el("button", { type: "button", onclick: async () => { if (await act(mod, () => api("POST", "/models/import", { path: mp.value, copy: false }), "Model registered.")) pageWorkspace(); } }, "Import"));
  setKids(m, el("h2", {}, "Workspace"), await researchCard(),
    el("section", { class: "card" }, el("h3", {}, "Sandbox"), eng.reachable ? status("Docker Engine " + eng.server_version + " (" + eng.os + "/" + eng.arch + "), local", "ok") : status("Engine not reachable", "bad"),
      el("p", { class: "muted" }, "Free space: " + bytes(w.capacity && w.capacity.guest_free_bytes) + (w.capacity && w.capacity.host_note ? " " + w.capacity.host_note : "") + ". " + w.note)),
    el("section", { class: "card" }, el("h3", {}, "Folder-by-app access"), apps.length ? el("div", { class: "table-wrap" }, mt) : el("p", { class: "muted" }, "No managed apps.")),
    add, mod, transferCard(folders),
    el("section", { class: "card" }, el("h3", {}, "Images"), w.image_usage_error ? status(w.image_usage_error, "warn") : el("div", { class: "table-wrap" },
      el("table", {}, el("tr", {}, el("th", {}, "Image"), el("th", {}, "Size"), el("th", {}, "Shared"), el("th", {}, "Unique")), (w.image_usage || []).map(i => el("tr", {}, el("td", {}, i.repository + ":" + i.tag), el("td", {}, bytes(i.size)), el("td", {}, bytes(i.shared_size)), el("td", {}, bytes(i.unique_size))))))));
}
// Web Research (amendment §5): one approval path for MCP calls and this
// panel. Nothing leaves this computer until you approve the exact text or
// URL shown. Results are shown as plain text and imported only on request.
async function researchCard() {
  const c = el("section", { class: "card", id: "research" }, el("h3", {}, "Web Research"));
  let v;
  try { v = await api("GET", "/research"); } catch (e) { c.append(status(e.message, "bad")); return c; }
  const st = v.status;
  c.append(status(st.notice, "warn"),
    st.search_enabled ? el("p", { class: "muted" }, "Search is enabled through ATL's search instance.") : el("p", { class: "muted" }, "Search is disabled: " + st.search_reason + ". Page retrieval and headings remain available."));
  const apps = (await api("GET", "/apps").catch(() => [])).filter(a => a.private && a.state === "ready");
  const folders = (await api("GET", "/resources?kind=folder").catch(() => [])).filter(f => f.sensitivity === "private");
  const app = el("select", {}, apps.length ? apps.map(a => el("option", { value: a.id }, a.name)) : el("option", { value: "" }, "(no ready private app)"));
  const tool = el("select", {}, [["web_fetch", "Retrieve page text"], ["web_headings", "Retrieve headings"], ["web_search", "Search"]].map(([v, t]) => el("option", { value: v, disabled: v === "web_search" && !st.search_enabled }, t)));
  const val = el("textarea", { "aria-label": "Search text or https URLs, one per line" });
  const propose = el("button", { type: "button" }, "Propose for review");
  propose.addEventListener("click", async () => {
    const batch = val.value.split("\n").map(x => x.trim()).filter(Boolean);
    if (await act(c, () => api("POST", "/research/requests", { app_id: app.value, tool: tool.value, batch }), "Proposed. Nothing was sent; review below.")) { val.value = ""; refresh(); }
  });
  const list = el("div");
  c.append(field("For private app", app), field("Tool", tool), field("Text or URLs (one per line). Never include confidential details.", val), propose, list);
  async function refresh() {
    const x = await api("GET", "/research").catch(() => null);
    if (!x) return;
    state.research = x.requests;
    const pend = x.requests.filter(r => r.state === "pending");
    const done = x.requests.filter(r => r.state !== "pending");
    const boxes = [];
    const pv = pend.map(r => {
      const cb = el("input", { type: "checkbox" });
      boxes.push([cb, r]);
      const edit = el("input", { type: "text", value: r.value, "aria-label": "Edit before review" });
      return el("div", { class: "card" }, el("div", { class: "row" }, el("label", { class: "check" }, cb, "Select"), badge(r.tool), badge(r.origin), el("span", { class: "muted" }, "app " + r.app_id)),
        el("div", {}, "Recipients: " + r.recipients.join("; ")),
        el("div", {}, "Exact outgoing " + (r.tool === "web_search" ? "text" : "URL") + ":"), el("pre", {}, r.value),
        r.decoded && r.decoded !== r.value ? el("div", {}, "Decoded: ", el("pre", {}, r.decoded)) : null,
        el("div", { class: "row" }, edit, el("button", { type: "button", onclick: async () => { if (await act(c, () => api("POST", "/research/requests/" + r.id + "/edit", { value: edit.value }), "Edited; review the new value.")) refresh(); } }, "Edit"),
          el("button", { type: "button", class: "danger", onclick: async () => { if (await act(c, () => api("POST", "/research/requests/" + r.id + "/reject"), "Rejected; nothing was sent.")) refresh(); } }, "Reject")));
    });
    const approve = el("button", { type: "button", class: "primary" }, "Approve selected and send");
    approve.addEventListener("click", async () => {
      const items = boxes.filter(([cb]) => cb.checked).map(([, r]) => ({ id: r.id, digest: r.digest }));
      if (!items.length) { announce("Select at least one request."); return; }
      if (await act(c, () => api("POST", "/research/approve", { items }), "Sent the selected requests.")) refresh();
    });
    const fsel = () => el("select", { "aria-label": "Private folder" }, folders.map(f => el("option", { value: f.id }, f.label)));
    const dv = done.slice(0, 20).map(r => {
      const fs = fsel();
      const body = r.result ? (r.result.error ? "Error: " + r.result.error : (r.result.headings && r.result.headings.length ? r.result.headings.join("\n") : r.result.text)) : "";
      return el("details", {}, el("summary", {}, r.state + " · " + r.tool + " · " + r.value.slice(0, 80)), el("pre", {}, body || ""),
        r.state === "done" && folders.length ? el("div", { class: "row" }, fs, el("button", { type: "button", onclick: () => act(c, () => api("POST", "/research/requests/" + r.id + "/import", { folder_id: fs.value }), "Imported into the selected app's private folder.") }, "Import into the app")) : null);
    });
    setKids(list, el("h3", {}, "Awaiting your review (" + pend.length + ")"), pend.length ? el("div", {}, ...pv, approve) : el("p", { class: "muted" }, "Nothing to review."),
      el("h3", {}, "Results"), done.length ? el("div", {}, ...dv) : el("p", { class: "muted" }, "No results yet."));
  }
  await refresh();
  const tick = () => { if (state.page === "workspace" && document.body.contains(list)) { if (!list.contains(document.activeElement)) refresh(); setTimeout(tick, 2000); } };
  setTimeout(tick, 2000);
  return c;
}

function transferCard(folders) {
  const box = el("section", { class: "card" }, el("h3", {}, "Copy files between folders"));
  const opt = () => folders.map(f => el("option", { value: f.id }, f.label + " [" + f.sensitivity + "]"));
  const src = el("select", {}, opt()), dst = el("select", {}, opt());
  const files = el("div");
  const load = el("button", { type: "button" }, "List files");
  load.addEventListener("click", async () => {
    const fs = await act(box, () => api("GET", "/folders/" + src.value + "/files"), "Files listed.");
    if (fs) setKids(files, ...fs.map(f => el("label", { class: "check" }, el("input", { type: "checkbox", value: f.path }), f.path + " (" + bytes(f.bytes) + ")")));
  });
  const prev = el("button", { type: "button", class: "primary" }, "Preview copy");
  prev.addEventListener("click", async () => {
    const sel = [...files.querySelectorAll("input:checked")].map(c => c.value);
    const p = await act(box, () => api("POST", "/transfers/preview", { source_resource: src.value, dest_resource: dst.value, files: sel }), "Review the copy.");
    if (!p) return;
    dialog("Copy " + p.items.length + " file(s) to " + p.dest_label + "?", [
      p.private ? status("Private source: only private folders read by verified private apps can receive it.", "warn") : null,
      el("p", {}, "From " + p.source_label + " · " + bytes(p.total_bytes)),
      el("ul", {}, p.items.map(i => el("li", {}, i.source + " → " + i.dest + (i.renamed ? " (renamed; existing file preserved)" : "")))),
      el("p", {}, "Recipients: " + (p.recipients.length ? p.recipients.map(r => r.app_id + " (" + r.mode + (r.cloud_capable ? ", cloud-capable" : "") + ")").join(", ") : "none")),
      el("p", { class: "muted" }, "Expires " + p.expires_at + ". Changed files or recipients require a fresh preview.")],
      [{ label: "Copy", kind: "primary", run: () => act(box, () => api("POST", "/transfers/" + p.id + "/confirm", { digest: p.digest }), "Copied.") }]);
  });
  box.append(field("From", src), load, files, field("To", dst), prev);
  return box;
}

// ---------- Settings ----------
async function pageSettings() {
  const g = state.gen;
  const m = main();
  setKids(m, el("h2", {}, "Settings"), status("Loading…"));
  let routes, s, eps;
  try { [routes, s, state.resources] = await Promise.all([api("GET", "/routes"), api("GET", "/settings"), api("GET", "/resources")]); } catch (e) {
    if (alive(g)) setKids(m, el("h2", {}, "Settings"), status(e.message, "bad"), button("Refresh", async () => go("settings")));
    return;
  }
  if (!alive(g)) return;
  state.routes = routes;
  eps = state.resources.filter(r => r.kind === "endpoint");
  const resume = state.resumeRoute; state.resumeRoute = null;
  const connect = connectProvider(routes, eps, s, resume);
  const rest = [await privateSetupCard(), policyCard(s), await evidenceCard(routes)];
  if (!alive(g)) return;
  setKids(m, el("h2", {}, "Settings"), el("h3", {}, "AI providers"),
    el("p", { class: "muted" }, "The installation assistant and each app use providers you connect here. Nothing falls back to another provider. Turning a provider off blocks its AI work at once; Start, Stop and Uninstall keep working."),
    ...routes.map(r => routeCard(r, s)), connect, ...rest);
  if (state.focusConnect || resume) { state.focusConnect = false; connect.scrollIntoView && connect.scrollIntoView({ block: "start" }); const f = connect.querySelector("button, input, select"); if (f) f.focus(); }
}

const CHECK_TEXT = { verified: "connection verified", failed: "connection test failed", needs_sign_in: "needs sign-in", not_checked: "not checked yet" };
function capText(r) {
  if (!r.cap) return "Provider cap: Unknown (store the key to read it)";
  return "Provider cap: " + micros(r.cap.limit_micros, r.cap.currency) + " · remaining " + (r.cap.remaining_micros === null || r.cap.remaining_micros === undefined ? "Unknown" : micros(r.cap.remaining_micros, r.cap.currency)) +
    " · reading " + r.quota_state + (r.cap.checked_at ? " (" + r.cap.checked_at + ")" : "");
}

// A connection test sends one harmless message to exactly this provider;
// the owner consents to it and its billing basis first. Cancel sends nothing.
function consentToTest(r, title) {
  return new Promise(resolve => {
    const paid = isPaid(r);
    const ok = el("input", { type: "checkbox" });
    let done = false;
    const d = document.getElementById("dialog");
    d.addEventListener("close", () => { if (!done) resolve(false); }, { once: true });
    const dlg = dialog(title || "Test the connection to " + r.label + "?", [
      el("dl", {}, el("dt", {}, "Provider"), el("dd", {}, r.label + " (" + (KIND_NAMES[r.kind] || r.kind) + "), model " + r.model),
        el("dt", {}, "Billing"), el("dd", {}, r.billing_basis), paid ? el("dt", {}, "Cap") : null, paid ? el("dd", {}, capText(r)) : null),
      el("p", {}, "ATL sends one short, harmless test message to this provider through the installation assistant. It may use quota or money."),
      r.experimental ? status("Experimental: this provider's billing basis is unknown and a reply does not establish it.", "warn") : null,
      paid ? el("label", { class: "check" }, ok, "I agree to a paid test message being charged to this key") : null],
      [{ label: paid ? "Send paid test" : "Send test", kind: "primary", sync: () => !paid || ok.checked, run: () => { done = true; resolve(true); } }]);
    if (paid) ok.addEventListener("change", dlg.resync);
  });
}

function routeCard(r, s) {
  const c = el("section", { class: "card", "data-key": r.id });
  const call = (path, msg, body) => act(c, () => api("POST", "/routes/" + r.id + path, body), msg).then(x => { if (x) setTimeout(() => go("settings"), 400); return x; });
  c.append(el("div", { class: "row" }, el("h3", {}, r.label), badge(KIND_NAMES[r.kind] || r.kind), badge(r.enabled ? "on" : "off", r.enabled ? "ok" : ""),
    badge(CHECK_TEXT[r.connection] || r.connection, r.connection === "verified" ? "ok" : "warn"), r.experimental ? badge("experimental", "warn") : null),
    el("div", {}, "Model " + r.model + (r.endpoint ? " · endpoint " + r.endpoint : "")), el("div", { class: "muted" }, "Billing: " + r.billing_basis),
    el("div", { class: "muted" }, "Allowed for: " + ((r.consumers || []).length ? r.consumers.map(x => x === "installer" ? "installation assistant" : x === "personal" ? "personal assistant" : x).join(", ") : "nobody yet")));
  if (r.kind === "openrouter") c.append(el("div", { class: "strong" }, capText(r)));
  if (r.kind === "claude_subscription" && s && s["policy.subscription_only"] === "true") c.append(status("Your known-billing policy blocks this provider for the installation assistant (its billing is unknown).", "warn"));
  const row = el("div", { class: "row" });
  if (!r.enabled) row.append(button("Continue setup", async () => { state.resumeRoute = r.id; go("settings"); }, "primary"));
  c.append(row);
  const more = el("div", { class: "row" });
  if (r.kind === "openrouter") {
    const k = el("input", { type: "password", "aria-label": "OpenRouter key", autocomplete: "off" });
    more.append(k, button("Store new key and read cap", async () => { const v = k.value; k.value = ""; await call("/key", "Key stored; cap read from OpenRouter.", { key: v }); }));
  }
  if (r.kind === "chatgpt_subscription" || r.kind === "claude_subscription") {
    more.append(button("Sign in with provider", async () => {
      const x = await act(c, () => api("POST", "/routes/" + r.id + "/sign-in"), "Follow the provider's instructions below.");
      if (x) c.querySelector(":scope > .result").append(el("pre", {}, x.output));
    }), button("Sign out", async () => call("/sign-out", "Signed out in ATL. Revocation at the provider is not confirmed; check your account there.")));
  }
  const cons = el("select", { "aria-label": "Allow for" }, el("option", { value: "installer" }, "installation assistant"), el("option", { value: "personal" }, "personal assistant"));
  more.append(cons, button("Allow", async () => call("/consumers", "Allowed.", { consumer: cons.value, approve: true })));
  more.append(button("Check connection", async () => { if (await consentToTest(r)) await call("/check", "Connection checked; see the status above."); }));
  if (r.enabled) more.append(button("Turn off", async () => call("/disable", "Turned off."), "danger"));
  else if (r.connection === "verified") more.append(button("Turn on", async () => call("/enable", "Turned on.")));
  c.append(details("route-more-" + r.id, "More actions", false, more));
  if (r.evidence.length) c.append(details("route-ev-" + r.id, "Evidence history", false, el("ul", {}, r.evidence.slice(-10).reverse().map(e => el("li", {}, e.at + " " + e.kind + ": " + e.result + " " + e.detail)))));
  return c;
}

// Guided provider connection (spec §4.3): the existing create, sign-in/key,
// consumer approval, check and enable endpoints, in order, each on an
// explicit action. The created route's identity is kept throughout.
function connectProvider(routes, eps, s, resumeID) {
  const c = el("section", { class: "card", id: "connect" }, el("h3", {}, resumeID ? "Continue connecting a provider" : "Connect an AI provider"));
  const body = el("div");
  c.append(body);
  const anyManaged = eps.length > 0;
  const flow = { routeId: resumeID || null };
  if (flow.routeId) { const r = routes.find(x => x.id === flow.routeId); if (r) nextStep(r); else chooseStep(); } else chooseStep();
  return c;

  function chooseStep() {
    const kinds = [["chatgpt_subscription", "ChatGPT"], ["claude_subscription", "Claude (experimental)"], ["openrouter", "OpenRouter (pay-per-use, capped key)"], ["local", "Local model"]];
    let kind = "chatgpt_subscription";
    const label = el("input", { type: "text", value: "ChatGPT", maxlength: "100" });
    let labelEdited = false;
    label.addEventListener("input", () => { labelEdited = true; });
    const model = el("input", { type: "text", placeholder: "exact model identifier", autocomplete: "off", maxlength: "200" });
    const hint = el("div", { class: "muted" });
    const ep = el("select", {}, el("option", { value: "" }, "(choose an ATL-managed endpoint)"), eps.map(r => el("option", { value: "http://" + r.location + "/v1" }, r.label + (r.sensitivity === "private" ? " · private" : "") + " · http://" + r.location + "/v1")));
    const epBox = el("div", {}, anyManaged ? field("Local endpoint (a verified API of an app ATL installed)", ep)
      : status("No local model server is installed yet. Your first app, including a local model server, needs a cloud installation assistant: connect ChatGPT, Claude or OpenRouter first (it must pass the usual billing and provider checks), then use Discover to install a local model server.", "warn"));
    const choice = el("div", { class: "row", role: "group", "aria-label": "Provider" });
    const hints = {
      chatgpt_subscription: "Enter the exact model identifier your ChatGPT plan offers, as shown in ChatGPT's model picker or your provider account. Sign-in comes next.",
      claude_subscription: "Enter the exact Claude model identifier from your Claude account. Experimental: billing basis unknown; a known-billing policy blocks it for the installation assistant.",
      openrouter: "Enter the exact model identifier shown on the model's page at openrouter.ai (for example vendor/model-name). You will add a key with a provider-enforced spending cap next.",
      local: "Enter the model name configured on your local model server, exactly as the server reports it.",
    };
    const render = () => {
      for (const b of choice.children) b.setAttribute("aria-pressed", b.dataset.k === kind ? "true" : "false");
      if (!labelEdited) label.value = (kinds.find(k => k[0] === kind)[1]).replace(/ \(.*\)$/, "");
      hint.textContent = hints[kind];
      epBox.hidden = kind !== "local";
      create.disabled = kind === "local" && !anyManaged;
    };
    for (const [k, t] of kinds) choice.append(el("button", { type: "button", "data-k": k, onclick: () => { kind = k; render(); } }, t));
    const create = button("Add this provider (it stays off)", async () => {
      if (!model.value.trim()) { model.setAttribute("aria-invalid", "true"); announce("Enter the exact model identifier."); model.focus(); return; }
      if (kind === "local" && !ep.value) { announce("Choose the local endpoint."); ep.focus(); return; }
      const b = { kind, label: label.value.trim() || kinds.find(k => k[0] === kind)[1], model: model.value.trim(), endpoint: kind === "local" ? ep.value : "" };
      try {
        const r = await api("POST", "/routes", b);
        flow.routeId = r.id;
        nextStep(r);
      } catch (e) {
        if (!e.uncertain) { body.querySelector(".result").replaceChildren(status(e.message, "bad")); return; }
        recoverStep(b, e);
      }
    }, "primary");
    setKids(body, 
      routes.length ? null : el("p", {}, "Start with a cloud provider: the first app, including any local model server, is installed with a cloud installation assistant."),
      choice, field("Name shown in ATL", label), field("Model", model), hint, epBox, create, el("div", { class: "result" }));
    render();
  }

  // The create response was lost: show what exists and let the owner pick.
  async function recoverStep(b, e) {
    let list = [];
    try { list = await api("GET", "/routes"); } catch (_) { /* shown below */ }
    const matches = list.filter(r => r.kind === b.kind && r.model === b.model && r.label === b.label && !r.enabled);
    const sel = el("select", {}, el("option", { value: "" }, "(choose)"), matches.map(r => el("option", { value: r.id }, r.label + " · " + r.model + " · " + (CHECK_TEXT[r.connection] || r.connection) + " · " + r.id)));
    setKids(body, status(e.message, "warn"),
      el("p", {}, matches.length ? "ATL may have created the provider before the response was lost. Choose it to resume setup:" : "No matching provider was found."),
      matches.length ? field("Provider to resume", sel) : null,
      matches.length ? button("Resume setup with this provider", async () => { const r = matches.find(x => x.id === sel.value); if (!r) { announce("Choose a provider."); return; } flow.routeId = r.id; nextStep(r); }, "primary") : null,
      button("Create a new one anyway", async () => chooseStep()), el("div", { class: "result" }));
  }

  async function reread() {
    const list = await api("GET", "/routes");
    state.routes = list;
    const r = list.find(x => x.id === flow.routeId);
    if (!r) throw new Error("The provider is no longer registered.");
    return r;
  }

  function nextStep(r) {
    const res = el("div", { class: "result" });
    const head = el("p", {}, el("strong", {}, r.label), " · " + (KIND_NAMES[r.kind] || r.kind) + " · model " + r.model + " · " + (CHECK_TEXT[r.connection] || r.connection) + (r.enabled ? " · on" : " · off"));
    const parts = [head, el("p", { class: "muted" }, "Billing: " + r.billing_basis)];
    const allowed = (r.consumers || []).includes("installer");
    if (r.enabled && r.connection === "verified" && allowed) {
      setKids(body, ...parts, status("This provider is on and the installation assistant can use it.", "ok"), button("Find an app in Discover", async () => go("discover"), "primary"));
      return;
    }
    if (r.connection === "verified" && allowed && !r.enabled) {
      // Verified but not active: activation needs no further model turn.
      parts.push(r.kind === "claude_subscription" && s["policy.subscription_only"] === "true" ? status("Your known-billing policy blocks Claude for the installation assistant even when it is on.", "warn") : null,
        r.experimental ? status("Experimental: the billing basis is unknown; a test reply does not establish it.", "warn") : null,
        el("p", {}, "The connection is verified. Turning it on lets the installation assistant use it."),
        button("Turn on " + r.label, async () => { const x = await act(body, () => api("POST", "/routes/" + r.id + "/enable"), "Turned on."); if (x) nextStep(await reread()); }, "primary"), res);
      setKids(body, ...parts);
      return;
    }
    if (r.kind === "chatgpt_subscription" || r.kind === "claude_subscription") {
      const out = el("pre", { hidden: true });
      parts.push(el("h4", {}, "1. Sign in"), el("p", {}, "Sign in with your " + KIND_NAMES[r.kind] + " account. ATL shows the provider's own instructions; complete them in your browser, then continue."),
        button("Sign in with " + KIND_NAMES[r.kind], async () => { const x = await act(body, () => api("POST", "/routes/" + r.id + "/sign-in"), "Follow the instructions below."); if (x) { out.hidden = false; out.textContent = x.output; } }), out);
    }
    if (r.kind === "openrouter") {
      const k = el("input", { type: "password", "aria-label": "OpenRouter key", autocomplete: "off" });
      parts.push(el("h4", {}, "1. Key with a spending cap"), el("p", {}, "Create a key with a credit limit at openrouter.ai and paste it here. ATL stores it locally and reads the provider-enforced cap; you will not need to enter it again."),
        el("div", { class: "strong" }, capText(r)),
        el("div", { class: "row" }, k, button(r.cap && r.cap.verified ? "Replace key" : "Store key and read cap", async () => {
          const v = k.value; k.value = "";
          const x = await act(body, () => api("POST", "/routes/" + r.id + "/key", { key: v }), "Key stored; cap read from OpenRouter.");
          if (x) nextStep(await reread());
        })), el("p", { class: "muted" }, "The cap is enforced by OpenRouter for the whole key; it is not a per-operation budget."));
    }
    const step2 = r.kind === "local" ? "1" : "2";
    if (r.kind === "chatgpt_subscription" || r.kind === "local") {
      parts.push(el("h4", {}, step2 + ". Allow, test and turn on"),
        el("p", {}, "This allows the installation assistant to use " + r.label + ", sends one short harmless test message to it (which may use quota), and turns the provider on only if the test passes."),
        button("Allow the installation assistant to use this provider and test the connection", async () => combined(r, true, res), "primary"));
    } else if (r.kind === "claude_subscription") {
      parts.push(el("h4", {}, "2. Allow and test"), status("Experimental: billing basis unknown. A test reply does not establish billing. Turning it on is a separate step.", "warn"),
        el("p", {}, "This allows the installation assistant to use " + r.label + " and sends one short harmless test message to it, which may use quota."),
        button("Allow the installation assistant to use this provider and test the connection", async () => combined(r, false, res), "primary"));
    } else if (r.kind === "openrouter") {
      const ok = el("input", { type: "checkbox" });
      const go2 = button("Allow and send paid test", async () => combined(r, false, res), "primary");
      go2._sync = () => { go2.disabled = !ok.checked || !(r.cap && r.cap.verified); };
      ok.addEventListener("change", go2._sync); go2._sync();
      parts.push(el("h4", {}, "2. Allow and test (paid)"), el("p", {}, "This allows the installation assistant to use " + r.label + " and sends one short test message, charged to this key. Turning it on is a separate step."),
        el("label", { class: "check" }, ok, "I agree to a paid test message being charged to this key (" + capText(r) + ")"), go2);
    }
    parts.push(res);
    setKids(body, ...parts);
  }

  // Each existing call is awaited in order; the route is turned on only
  // after the read-back shows a verified connection, never on HTTP 200 alone.
  async function combined(r, activate, res) {
    const say = (m, k) => setKids(res, status(m, k));
    try {
      if (!(r.consumers || []).includes("installer")) { say("Allowing the installation assistant…"); await api("POST", "/routes/" + r.id + "/consumers", { consumer: "installer", approve: true }); }
      say("Testing the connection…");
      await api("POST", "/routes/" + r.id + "/check");
      const after = await reread();
      if (after.connection !== "verified") {
        const last = after.evidence.length ? after.evidence[after.evidence.length - 1] : null;
        nextStep(after);
        body.querySelector(":scope > .result, .result").replaceChildren(status("The connection test did not pass (" + (CHECK_TEXT[after.connection] || after.connection) + ")" + (last ? ": " + last.detail : "") + ". The provider stays off. Fix the cause (for example, sign in) and continue.", "bad"));
        return;
      }
      if (!activate) { nextStep(after); return; }
      say("Turning on…");
      await api("POST", "/routes/" + r.id + "/enable");
      nextStep(await reread());
    } catch (e) {
      let cur = null;
      try { cur = await reread(); } catch (_) { /* keep message */ }
      if (cur) nextStep(cur);
      body.querySelector(".result").replaceChildren(status("Setup stopped: " + e.message + ". Nothing was retried automatically; continue when ready.", "bad"));
    }
  }
}

// Private installer and display setup (amendment §3–§4).
async function privateSetupCard() {
  const c = el("section", { class: "card" }, el("h3", {}, "Private installer and display"),
    el("p", {}, PRIVACY), el("p", { class: "muted" }, "Private planning runs only on the local private installer against an ATL-managed local model endpoint. Install a local model service through the ordinary install (public inputs only), then make it the private endpoint here; then add a Local route to it and use that route for private requests."));
  const apps = (await api("GET", "/apps").catch(() => [])).filter(a => a.management_kind === "managed" && a.interface_kind === "api" && ["ready", "stopped"].includes(a.state));
  const sel = el("select", {}, el("option", { value: "" }, apps.length ? "(choose an installed API service)" : "(no installed API service)"), apps.map(a => el("option", { value: a.id }, a.name + (a.private ? " · private" : ""))));
  const mk = button("Make private endpoint…", async () => {
    if (!sel.value) { announce("Choose an installed API service first."); return; }
    const p = await act(c, () => api("POST", "/apps/" + sel.value + "/lifecycle/preview", { action: "make_private" }), "Review the reconfiguration.");
    if (!p) return;
    const z = p.privatize;
    dialog("Make " + z.name + " the private endpoint?", [el("p", {}, p.note),
      el("dl", {}, el("dt", {}, "Endpoint"), el("dd", {}, z.endpoint || "none"),
        el("dt", {}, "Revoked grants"), el("dd", {}, z.revoke_grants.map(g => g.resource_id + (g.destination ? " " + g.destination : "")).join("; ") || "none"),
        el("dt", {}, "Consumers losing access"), el("dd", {}, z.revoke_consumers.join(", ") || "none"),
        el("dt", {}, "State"), el("dd", {}, z.fresh_state ? "Fresh private state (earlier state was cloud-capable; it is kept untouched: " + z.retained_old_state.join(", ") + ")" : "Existing state reused")),
      z.blocked.length ? status("Blocked: " + z.blocked.join("; "), "bad") : null],
      z.blocked.length ? [] : [{ label: "Approve and reconfigure", kind: "primary", run: async () => { const r = await act(c, () => idemCall("preview:" + p.id, "POST", "/lifecycle/previews/" + p.id + "/confirm", { digest: p.digest }), "Reconfiguring. Then add a Local provider to this endpoint, allow the installation assistant and check it."); if (r) { state.openOp = r.operation_id; c.querySelector(":scope > .result").append(button("Show progress in My apps", async () => go("apps"))); } } }]);
  });
  const disp = await api("GET", "/display").catch(() => null);
  const dbox = el("div");
  const st = disp && disp.status;
  dbox.append(el("h3", {}, "Isolated display browser"), st && st.installed ? status("Installed: " + st.image, "ok") : status("Not installed: private web apps cannot be opened until it is set up.", "warn"));
  const planOut = el("div");
  const plan = button("Prepare display browser download", async () => {
    const p = await act(dbox, () => api("POST", "/display/plan"), "Review the download.");
    if (!p) return;
    const ack = p.lock_qualified ? null : el("input", { type: "checkbox" });
    const approveBtn = button("Approve download", async () => act(dbox, () => api("POST", "/display/approve", { digest: p.digest, acknowledge_unqualified: ack ? ack.checked : false }), "Display browser installed."), "primary");
    approveBtn._sync = () => { approveBtn.disabled = !!ack && !ack.checked; };
    if (ack) ack.addEventListener("change", approveBtn._sync);
    approveBtn._sync();
    setKids(planOut, el("dl", {}, el("dt", {}, "Image"), el("dd", {}, p.reference + "@" + p.digest), el("dt", {}, "Size"), el("dd", {}, bytes(p.download_bytes)),
      el("dt", {}, "Source"), el("dd", {}, p.source), el("dt", {}, "Permissions"), el("dd", {}, p.permissions)),
      p.lock_qualified ? null : status(p.lock_note, "warn"), ack ? el("label", { class: "check" }, ack, "I understand this display browser is not yet qualified") : null,
      approveBtn);
  });
  dbox.append(el("p", { class: "muted" }, "Nothing is downloaded when you open this page; prepare and approve the download explicitly."), plan, planOut);
  c.append(field("Local model service", sel), mk, dbox);
  return c;
}

function policyCard(s) {
  const c = el("section", { class: "card" }, el("h3", {}, "Policy and research"));
  const sub = el("input", { type: "checkbox", checked: s["policy.subscription_only"] === "true" });
  const search = el("input", { type: "checkbox", checked: s["search.enabled"] === "true" });
  const dest = el("input", { type: "text", value: s["search.destinations"] || "", placeholder: "host:443 of the search provider used by OpenClaw" });
  const note = el("input", { type: "text", value: s["search.billing_note"] || "", placeholder: "Search provider and billing" });
  c.append(el("label", { class: "check" }, sub, "Require known billing for the installer (blocks indeterminate subscription billing)"),
    el("label", { class: "check" }, search, "Enable the single OpenClaw web-search route for name-only lookup"), field("Search destinations", dest), field("Search provider and billing (shown to you)", note),
    el("button", { type: "button", onclick: () => act(c, () => api("POST", "/settings", { "policy.subscription_only": String(sub.checked), "search.enabled": String(search.checked), "search.destinations": dest.value, "search.billing_note": note.value }), "Saved.") }, "Save"),
    el("button", { type: "button", onclick: () => window.open("/api/v1/diagnostics", "_blank", "noopener") }, "Export redacted diagnostics"));
  return c;
}

// Qualification evidence for whoever is qualifying this build on their
// configuration (spec v1.4 §9): checks describe the named app.
async function evidenceCard(routes) {
  const apps = (await api("GET", "/apps").catch(() => [])).filter(a => a.management_kind === "managed" && a.state === "ready");
  const c = el("section", { class: "card" }, el("h3", {}, "Run qualification"),
    el("p", { class: "muted" }, "Name the app you tested. Checks describe that app's requested features and observed results; accelerator checks apply only if it holds a device grant. Observations are bound to the app's runtime or route and to this candidate."));
  const app = el("select", {}, el("option", { value: "" }, "(no app tested yet)"), apps.map(a => el("option", { value: a.id }, a.name + " · " + a.id)));
  const adapter = el("select", {}, el("option", { value: "" }, "None (acceleration unverified)"), el("option", { value: "llama.cpp" }, "llama.cpp server log"));
  const archive = el("input", { type: "text", placeholder: "optional: path to the downloaded archive" });
  const out = el("div");
  const run = el("button", { type: "button", class: "primary" }, "Collect evidence");
  run.addEventListener("click", async () => {
    const r = await act(c, () => api("POST", "/qualification/run", { app_id: app.value, accelerator_adapter: adapter.value, archive_path: archive.value }), "Evidence updated.");
    if (!r) return;
    setKids(out, el("div", { class: "table-wrap" }, el("table", {}, el("tr", {}, el("th", {}, "Check"), el("th", {}, "Outcome"), el("th", {}, "Observed")),
      r.checks.map(k => el("tr", {}, el("td", {}, k.title + (k.manual ? " (manual)" : "")), el("td", {}, badge(k.outcome, { pass: "ok", fail: "bad", blocked: "warn" }[k.outcome] || "")), el("td", {}, k.observed || ""))))));
  });
  const ids = [["app_feature_used", "app"], ["private_native_interface", "app"], ["private_to_cloud_denied", ""], ["private_installer_local_only", ""], ["accelerated_use_observed", "app"], ["persistent_login", "route"]];
  const sel = el("select", {}, ids.map(([i]) => el("option", { value: i }, i)));
  const route = el("select", {}, routes.map(r => el("option", { value: r.id }, r.label)));
  const note = el("input", { type: "text", "aria-label": "Observation note" });
  const obs = outcome => act(c, () => api("POST", "/qualification/observe", { check_id: sel.value, outcome, note: note.value, app_id: app.value, route_id: route.value }), "Recorded.");
  c.append(field("Tested app", app), field("Accelerator evidence adapter", adapter), field("Archive", archive), el("div", { class: "row" }, run,
    el("button", { type: "button", onclick: () => window.open("/api/v1/qualification/report", "_blank", "noopener") }, "Download report")),
    el("h3", {}, "Record a manual observation"), el("div", { class: "row" }, sel, field("Route (for sign-in checks)", route), note,
      el("button", { type: "button", onclick: () => obs("pass") }, "Passed"), el("button", { type: "button", class: "danger", onclick: () => obs("fail") }, "Failed")), out);
  return c;
}

document.addEventListener("DOMContentLoaded", boot);
