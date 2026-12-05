// AI Trial Lab management UI. Plain JavaScript; all text is inserted as
// text nodes (never as HTML). Works with the master agent stopped, offline,
// and before any provider is connected.
//
// Interaction rules (UI simplification spec v1.1):
// - Results and failures are shown inline, next to what they concern, and
//   stay until resolved or replaced; updates are announced to assistive tech.
// - Details open on demand with native <details> (keyboard and tap).
// - Dialogues have a title, trap focus, close on Escape and return focus.
//   Closing a dialogue never approves, cancels a saved plan or deletes data.
// - Rows are keyed by stable IDs; background refreshes keep open details,
//   focus and selections. Stale responses are discarded.
"use strict";

let CSRF = "";
const main = document.getElementById("main");
let PAGE_GEN = 0;
let LAST_REPORT = null; // checks report from this browser view
const UI = { catalogueQuery: "", folderView: "folder", activityType: "", activityApp: "", keyApp: "", reveal: "" };

// ---------- helpers ----------
function h(tag, attrs, ...kids) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k.startsWith("on") && typeof v === "function") el.addEventListener(k.slice(2), v);
    else if (k === "class") el.className = v;
    else if (k === "style") continue; // CSP: no inline styles
    else if (k === "value" && (tag === "input" || tag === "select" || tag === "textarea")) el.value = v;
    else if (k === "checked" || k === "selected" || k === "open") el[k] = !!v;
    else el.setAttribute(k, v === true ? "" : String(v));
  }
  for (const c of kids.flat(Infinity)) {
    if (c === undefined || c === null || c === false) continue;
    el.appendChild(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return el;
}
// put appends children, skipping null/undefined/false (native append would
// render them as text).
function put(el, ...kids) {
  for (const c of kids.flat(Infinity)) {
    if (c === undefined || c === null || c === false) continue;
    el.appendChild(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return el;
}
function clear(el) { while (el.firstChild) el.removeChild(el.firstChild); return el; }
function bytes(n) {
  if (n === undefined || n === null || n < 0) return "unknown";
  const u = ["B", "KB", "MB", "GB", "TB"]; let i = 0; let x = n;
  while (x >= 1024 && i < u.length - 1) { x /= 1024; i++; }
  return (i ? x.toFixed(1) : x) + " " + u[i];
}
function when(s) { if (!s) return "—"; const d = new Date(s); return isNaN(d) ? s : d.toLocaleString(); }
function whenShort(s) {
  if (!s) return "—"; const d = new Date(s); if (isNaN(d)) return s;
  const t = d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
  return d.toDateString() === new Date().toDateString() ? t : d.toLocaleDateString([], { day: "numeric", month: "short" }) + " " + t;
}
function usd(n) { return "$" + Number(n).toFixed(2); }
function badge(text, kind) { return h("span", { class: "badge " + (kind || "") }, text); }
function words(s) { return String(s || "").replace(/_/g, " "); }
function idem() { return (crypto.randomUUID && crypto.randomUUID()) || String(Date.now()) + Math.random(); }
function announce(msg) { const a = document.getElementById("announce"); a.textContent = ""; setTimeout(() => { a.textContent = msg; }, 30); }
function basename(p) { return String(p || "").split(/[\\/]/).pop(); }

const ROUTE_LABEL = { chatgpt_plan: "ChatGPT plan", claude_plan: "Claude plan (experimental)", openrouter: "OpenRouter", local: "Local model", none: "No model", google_account: "Google account in your browser" };
const routeLabel = (r) => ROUTE_LABEL[r] || words(r);
const BILLING_LABEL = { subscription: "your subscription allowance", capped_api: "pay-as-you-go, capped by the provider", none: "no model billing", local: "runs on this computer, no provider billing", unknown: "billing unverified" };
const STATE_KIND = { ready: "ok", succeeded: "ok", complete: "ok", pass: "ok", failed: "bad", interrupted: "bad", fail: "bad", unresolved: "bad",
  partial: "warn", installing: "warn", running: "warn", queued: "warn", pending: "warn", proposed: "warn" };
function stateBadge(s, label) { return badge(label || words(s), STATE_KIND[s] || ""); }
const FIT_LABEL = { compatible: "Works here", partially_compatible: "Partly works here", untested_unknown: "Unknown", incompatible: "Not supported here" };
const DELIVERY = {
  container: ["Runs in a lab container", "Install…"],
  native_installer: ["Installs a native app on this computer", "Install…"],
  user_package: ["Installs a native package on this computer", "Install…"],
  external_runtime: ["Uses an app already installed on this computer", "Register existing app…"],
  web_link: ["Opens a website in your browser", "Add shortcut…"],
};
const CHECK_NAMES = {
  "engine.local_compose": "Local engine and Compose", "engine.private_minimum_version": "Engine version for Private apps",
  "engine.mount_read_write": "Folder mounts read and write", "auth.bootstrap_one_use": "Sign-in link works only once",
  "auth.host_and_origin": "Host and origin checks", "auth.csrf_and_session": "Session and request protection",
  "permissions.agent_cannot_approve": "Agents cannot approve plans", "permissions.stale_plan_fails": "Stale plans are refused",
  "secrets.permissions_and_diagnostics": "Keys stay out of diagnostics", "providers.no_implicit_paid_route": "No implicit paid route",
  "provider.real_calls": "Live provider calls", "compose.generated_projects_audit": "App containers pass the hardening audit",
  "isolation.matrix_no_drift": "Folder access matches grants", "isolation.internal_network_egress": "Private network has no internet",
  "transfer.copy_checksum_and_rules": "File handoff rules", "advisories.feed": "Security advisory feed",
};
const STEP_NAMES = { register: "Register", validate_host: "Check this computer", stage_verify: "Download and verify", create_start: "Create and start",
  verify_mounts: "Check folder access", readiness: "Readiness check", functional_test: "Functional test", ready: "Finish", snapshot: "Save snapshot",
  rollback: "Roll back", stop_services: "Stop services", delete_app_data: "Delete app data", unregister: "Unregister", package_install: "Install package",
  package_uninstall: "Uninstall package", detect: "Find existing app", operation: "Operation" };
const stepName = (s) => STEP_NAMES[s] || words(s);
const AUDIT_LABEL = { "plan.proposed": "Plan prepared", "plan.approved": "Plan approved", "plan.replaced": "Plan replaced with a download budget",
  "operation.failed": "Operation failed", "operation.cleanup": "Cleaned up after a failed install", "transfer": "File copy recorded", "route.enable": "Route setting changed",
  "route.openrouter.saved": "OpenRouter key saved", "route.openrouter.key_removed": "OpenRouter key removed", "route.disabled.uncapped": "OpenRouter disabled: cap removed at the provider",
  "account.disconnect": "Account disconnected", "recipe.accepted": "Recipe added to catalogue", "checks.run": "Checks run", "private.extract": "Private extraction run",
  "app.start": "App started", "app.stop": "App stopped", "app.remove": "Removal requested", "app.delete_data": "Data deletion requested" };
const auditLabel = (a) => AUDIT_LABEL[a] || words(a);
const KIND_LABEL = { install: "Install", update: "Update", remove: "Remove", delete_data: "Delete data", copy: "Copy" };

class APIError extends Error { constructor(msg, status) { super(msg); this.status = status; } }
async function api(method, path, body, opts) {
  const opt = { method, headers: { "Accept": "application/json" }, credentials: "same-origin", signal: opts && opts.signal };
  if (method !== "GET") { opt.headers["Content-Type"] = "application/json"; opt.headers["X-CSRF-Token"] = CSRF; opt.body = JSON.stringify(body || {}); }
  const r = await fetch("/api/v1" + path, opt);
  const t = await r.text();
  let j = null; try { j = t ? JSON.parse(t) : null; } catch { j = { error: t }; }
  if (r.status === 401 || (r.status === 403 && /session|csrf/i.test((j && j.error) || ""))) sessionLost();
  if (!r.ok) throw new APIError((j && j.error) || r.statusText, r.status);
  return j === null ? [] : j;
}
const isAbort = (e) => e && e.name === "AbortError";

// Inline status: persistent until replaced; failures stay readable.
function statusArea(extra) { return h("div", { class: "status " + (extra || ""), role: "status" }); }
function setStatus(el, kind, ...content) {
  if (!el) return;
  clear(el);
  if (!content.length || content[0] === null) return;
  put(el, h("div", { class: "notice " + (kind || "info") }, ...content));
  announce(el.textContent);
}
// guard runs an action and reports its failure inline in el.
function guard(el, fn) {
  return async (...a) => {
    try { await fn(...a); } catch (e) { if (!isAbort(e)) setStatus(typeof el === "function" ? el() : el, "bad", e.message); }
  };
}
function sessionLost() {
  if (document.getElementById("session-lost")) return;
  main.prepend(h("div", { class: "notice bad", id: "session-lost", role: "alert" },
    h("b", {}, "This management page is not signed in."), " Its session ended or the lab restarted. Close this tab and open the lab again with ",
    h("b", {}, "Start AI Lab"), " (or the lab launcher); it opens a fresh signed-in page."));
}
function copyField(value, label) {
  const inp = h("input", { type: "text", readonly: true, value, class: "mono", "aria-label": label });
  const st = h("span", { class: "small muted", role: "status" });
  return h("div", { class: "row" }, inp, h("button", { type: "button", class: "secondary", onclick: async () => {
    try { await navigator.clipboard.writeText(value); st.textContent = "Copied"; } catch { inp.select(); st.textContent = "Selected: press Ctrl+C or ⌘C to copy"; }
  } }, "Copy"), st);
}
function disclosure(key, summary, ...content) { return h("details", { "data-key": key }, h("summary", {}, summary), ...content); }

// ---------- dialogue ----------
const Dialog = {
  el: document.getElementById("dialog"), box: null, trigger: null, onClose: null, open: false, gen: 0,
  show(title, ...content) {
    if (!this.open) this.trigger = document.activeElement;
    this.gen++;
    if (this.onClose) { const f = this.onClose; this.onClose = null; f(); }
    document.getElementById("dialog-title").textContent = title;
    put(clear(document.getElementById("dialog-body")), ...content);
    this.el.classList.remove("hidden");
    this.open = true;
    const first = document.getElementById("dialog-body").querySelector("input:not([type=hidden]):not([readonly]), select, textarea, button, summary, a[href]");
    (first || document.getElementById("dialog-close")).focus();
    return this.gen;
  },
  setTitle(t) { document.getElementById("dialog-title").textContent = t; },
  close() {
    if (!this.open) return;
    this.el.classList.add("hidden");
    this.open = false;
    this.gen++;
    if (this.onClose) { const f = this.onClose; this.onClose = null; f(); }
    if (this.trigger && document.contains(this.trigger)) this.trigger.focus();
    else main.focus();
    this.trigger = null;
    softRefresh();
  },
};
Dialog.box = Dialog.el.querySelector(".modal-box");
document.getElementById("dialog-close").addEventListener("click", () => Dialog.close());
Dialog.el.addEventListener("mousedown", (e) => { if (e.target === Dialog.el) Dialog.close(); });
document.addEventListener("keydown", (e) => {
  if (!Dialog.open) return;
  if (e.key === "Escape") { e.preventDefault(); Dialog.close(); return; }
  if (e.key !== "Tab") return;
  const f = [...Dialog.box.querySelectorAll("button:not([disabled]), [href], input:not([disabled]), select:not([disabled]), textarea, summary, [tabindex]:not([tabindex='-1'])")].filter(x => x.offsetParent !== null);
  if (!f.length) return;
  const first = f[0], last = f[f.length - 1];
  if (e.shiftKey && document.activeElement === first) { e.preventDefault(); last.focus(); }
  else if (!e.shiftKey && document.activeElement === last) { e.preventDefault(); first.focus(); }
});

// ---------- shared data ----------
let RECIPES = {}; // id → catalogue entry
async function recipeName(id) {
  if (RECIPES[id]) return RECIPES[id].name;
  try { const r = await api("GET", "/recipes/" + encodeURIComponent(id)); return r.name || id; } catch { return id; }
}

// ---------- Home ----------
const pages = {};
pages.home = async function (root) {
  const [st, apps] = await Promise.all([api("GET", "/status"), api("GET", "/apps")]);
  put(root, h("h1", {}, "Home"));
  const e = st.engine || {};
  const recheck = (label, cls) => {
    const s = statusArea();
    return [h("button", { class: cls || "secondary", "data-fkey": "recheck", onclick: guard(s, async (ev) => {
      ev.target.disabled = true; setStatus(s, "info", "Checking the engine…");
      try { await api("POST", "/engine/probe"); setStatus(s, null); await render(true); } finally { ev.target.disabled = false; }
    }) }, label), s];
  };
  // Lab readiness (C87, C88, K19, D36)
  const blockers = [];
  if (!e.reachable) blockers.push("No working container engine was found. " + (e.problems || []).join(" "));
  else {
    if (!e.local) blockers.push("The container engine is not local to this computer. " + (e.problems || []).join(" "));
    if (e.mount_check === "failed") blockers.push("The folder mount check failed: apps could not read and write lab folders.");
  }
  const ready = h("div", { class: "card" + (blockers.length ? " failed" : "") }, h("h2", {}, "Lab readiness"));
  if (!blockers.length) put(ready, h("p", {}, badge("Ready", "ok"), " The lab can run apps." + (e.mount_check === "passed" ? " Folder mounts work." : "")));
  else put(ready, h("div", { class: "notice bad" }, h("b", {}, "Apps cannot run yet. "), h("ul", { class: "tight" }, blockers.map(b => h("li", {}, b))),
    h("p", { class: "small" }, "Start or repair the container engine (Docker Desktop or Docker Engine), then recheck."), h("div", { class: "row" }, recheck("Recheck", ""))));
  if (e.reachable && !e.private_capable) put(ready, h("div", { class: "notice" }, h("b", {}, "Private apps are unavailable. "),
    "This engine is Docker " + (e.server_version || "unknown") + "; Private needs Docker Engine 25.0.5 or later. Update Docker Engine or Docker Desktop, then recheck."));
  if (st.advisory_feed_error) put(ready, h("div", { class: "notice" }, h("b", {}, "Security advisory coverage is degraded. "), "New advisories may not be shown for your apps.",
    disclosure("home-adv", "Advisory service details", h("p", { class: "small" }, st.advisory_feed_error))));
  put(ready, disclosure("home-engine", "Engine details",
    h("div", { class: "kv small" }, h("div", {}, "Docker engine"), h("div", {}, e.server_version || "not found"),
      h("div", {}, "Compose"), h("div", {}, e.compose_version || "missing"),
      h("div", {}, "Engine context"), h("div", { class: "mono" }, (e.context || "—") + (e.endpoint ? " · " + e.endpoint : "")),
      h("div", {}, "Mount check"), h("div", {}, words(e.mount_check || "not run")),
      h("div", {}, "Private apps"), h("div", {}, e.private_capable ? "available" : "needs Docker Engine 25.0.5 or later")),
    blockers.length ? null : h("div", { class: "row" }, recheck("Recheck engine"))));
  // Free space (C60, C62)
  const cap = st.capacity || {};
  const space = h("div", { class: "card" }, h("h2", {}, "Free space"),
    h("p", {}, "Lab disk: ", h("b", {}, bytes(cap.guest_free_bytes)), " free of " + bytes(cap.guest_total_bytes)),
    cap.host_free_bytes ? h("p", {}, "Windows drive: ", h("b", {}, bytes(cap.host_free_bytes)), " free") : null,
    h("p", { class: "small" }, h("a", { href: "#folders" }, "Storage details")));
  // Apps needing attention
  const att = [];
  for (const a of apps) {
    const lo = a.latest_operation;
    if (lo && (lo.state === "failed" || lo.state === "interrupted")) att.push([a, KIND_LABEL[lo.kind] + " " + words(lo.state) + ": " + (lo.error || "see details"), () => watchOperation(lo.id), "Review"]);
    else if (a.state === "failed") att.push([a, "The app is in a failed state.", null]);
    for (const v of (a.advisories || [])) att.push([a, "Security advisory " + v.id + " (" + v.severity + "): " + v.summary, null]);
    const q = a.provider && a.provider.quota;
    if (q && q.state !== "known") att.push([a, "OpenRouter balance " + (q.state === "stale" ? "is stale" : "is unavailable"), null]);
    else if (q && q.cap && q.cap.remaining_usd === 0) att.push([a, "OpenRouter spending cap reached ($0.00 left)", null]);
  }
  const attention = h("div", { class: "card" + (att.length ? " attention" : "") }, h("h2", {}, "Apps needing attention"),
    !apps.length ? h("p", { class: "muted" }, "No apps installed yet. ", h("a", { href: "#apps" }, "Add one in Apps.")) :
      att.length ? h("ul", { class: "plain" }, att.map(([a, why, act, label]) => h("li", { "data-key": a.id },
        h("div", { class: "strong" }, a.name), h("div", { class: "small" }, why),
        h("div", { class: "row" }, act ? h("button", { class: "secondary", "data-fkey": "att-" + a.id, onclick: act }, label) : null, h("a", { href: "#apps", class: "small" }, "Open in Apps"))))) :
        h("p", {}, badge("All clear", "ok"), " " + apps.length + " app" + (apps.length === 1 ? "" : "s") + " installed, none need attention."));
  const hc = st.host || {};
  const computer = disclosure("home-computer", "This computer",
    h("div", { class: "kv small" },
      h("div", {}, "Platform"), h("div", {}, hc.os + "/" + hc.arch + (hc.wsl ? " (the lab runs in WSL)" : "")),
      h("div", {}, "CPU"), h("div", {}, (hc.cpu_model || "unknown") + " · " + hc.cpus + " threads"),
      h("div", {}, "Memory"), h("div", {}, hc.ram_mib ? bytes(hc.ram_mib * 1048576) : "unknown"),
      h("div", {}, "GPU"), h("div", {}, hc.gpu || "none detected")));
  put(root, ready, h("div", { class: "grid" }, attention, space), h("div", { class: "card" }, computer,
    h("p", { class: "small muted" }, st.threat_model)));
};

// ---------- Apps ----------
pages.apps = async function (root, gen) {
  put(root, h("h1", {}, "Apps"));
  const pageStatus = statusArea();
  put(root, pageStatus);
  const [installed, plans, all] = await Promise.all([api("GET", "/apps"), api("GET", "/plans?status=proposed"), api("GET", "/recipes")]);
  for (const r of all || []) RECIPES[r.id] = r;
  if (plans.length) {
    put(root, h("h2", {}, "Waiting for your approval"), h("div", { class: "card" }, h("ul", { class: "plain" }, plans.map(p => h("li", { "data-key": p.id, class: "row spread" },
      h("span", {}, h("b", {}, (KIND_LABEL[p.kind] || words(p.kind)) + " " + p.app_id), h("span", { class: "small muted" }, " · prepared " + whenShort(p.created_at) + (p.requested_by === "agent" ? " by the agent" : ""))),
      h("button", { class: "secondary", "data-fkey": "plan-" + p.id, onclick: () => showPlan(p.id) }, "Review plan"))))));
  }
  put(root, h("h2", {}, "Installed"));
  if (!installed.length) put(root, h("div", { class: "card" }, h("p", {}, "No apps installed yet. Choose one from the catalogue below, or assess an app by its URL.")));
  for (const a of installed) put(root, appRow(a));
  // Catalogue (C39–C48)
  put(root, h("h2", {}, "Add an app"));
  const q = h("input", { type: "search", placeholder: "Search the catalogue", "aria-label": "Search the catalogue", value: UI.catalogueQuery, "data-fkey": "cat-search" });
  const url = h("input", { type: "url", placeholder: "https://github.com/owner/project or an image", "aria-label": "App URL to assess", "data-fkey": "assess-url" });
  const assessStatus = statusArea();
  const list = h("div", { class: "grid", id: "catalogue" });
  const listStatus = statusArea();
  let ctl = null, timer = null;
  const load = async () => {
    if (ctl) ctl.abort();
    ctl = new AbortController();
    const my = ctl;
    try {
      const rs = await api("GET", "/recipes" + (UI.catalogueQuery ? "?q=" + encodeURIComponent(UI.catalogueQuery) : ""), null, { signal: my.signal });
      if (my.signal.aborted || gen !== PAGE_GEN) return;
      for (const r of rs || []) RECIPES[r.id] = r;
      setStatus(listStatus, null);
      put(clear(list), ...(rs || []).map(recipeCard));
      if (!(rs || []).length) put(list, h("p", { class: "muted" }, "Nothing in the catalogue matches “" + UI.catalogueQuery + "”. Assess the app by its URL instead."));
      if (UI.reveal) {
        const el = list.querySelector('[data-recipe="' + CSS.escape(UI.reveal) + '"]');
        UI.reveal = "";
        if (el) { el.classList.add("revealed"); el.scrollIntoView({ block: "center" }); const b = el.querySelector("button"); if (b) b.focus(); }
      }
    } catch (e) { if (!isAbort(e)) setStatus(listStatus, "bad", "The catalogue could not be loaded: " + e.message); }
  };
  q.addEventListener("input", () => { UI.catalogueQuery = q.value.trim(); clearTimeout(timer); timer = setTimeout(load, 200); });
  put(root, h("div", { class: "card" },
    h("div", { class: "row spread" },
      h("div", { class: "field" }, h("label", {}, "Search the catalogue"), q),
      h("form", { class: "field", onsubmit: (ev) => { ev.preventDefault(); } },
        h("label", {}, "Or assess an app by its URL"),
        h("div", { class: "row" }, url, h("button", { type: "submit", onclick: guard(assessStatus, async (ev) => {
          ev.preventDefault();
          if (!url.value.trim()) { setStatus(assessStatus, "bad", "Enter the app's official website, GitHub repository or image."); return; }
          setStatus(assessStatus, "info", "Assessing " + url.value.trim() + " from official sources…");
          const a = await api("POST", "/assess", { url: url.value.trim() });
          setStatus(assessStatus, null);
          showAssessment(a);
        }) }, "Assess")))),
    h("p", { class: "small muted" }, "The catalogue is a convenience, not an allowlist: any official project website, public repository, vendor release or registry image can be assessed."),
    assessStatus), listStatus, list);
  await load();
};

function offersOpenRouter(a) {
  const r = RECIPES[a.recipe_id];
  return a.profile !== "private" && !!r && (r.routes || []).some(x => x.id === "openrouter");
}

function appWhere(a) {
  if (a.delivery === "native") return "Native app on this computer";
  if (a.delivery === "web") return "Website shortcut";
  return a.profile === "private" ? "Private container: isolated model, no internet" : "Cloud container";
}

function appRow(a) {
  const s = statusArea();
  const lo = a.latest_operation;
  const failedOp = lo && (lo.state === "failed" || lo.state === "interrupted") ? lo : null;
  const card = h("div", { class: "card" + (failedOp || a.state === "failed" ? " failed" : (a.advisories || []).length ? " attention" : ""), "data-key": a.id });
  const p = a.provider || {};
  const routeLine = h("div", { class: "small" }, "Model route: ",
    p.basis === "unknown" ? h("b", {}, "Unknown") : h("b", {}, routeLabel(p.route)),
    p.basis === "unknown" ? " (no approval record for this app)" : " (configured at approval)",
    p.sign_in ? " · " + p.sign_in : "",
    p.enabled === false ? " · route now disabled for new plans" : "");
  let quota = null;
  if (p.quota) {
    const c = p.quota.cap;
    if (p.quota.state === "known") quota = h("div", { class: "small" }, "OpenRouter balance: ", h("b", {}, usd(c.remaining_usd) + " of " + usd(c.limit_usd) + " left"),
      c.remaining_usd === 0 ? [" ", badge("cap reached", "bad")] : null);
    else quota = h("div", { class: "small" }, badge(p.quota.state === "stale" ? "Balance stale" : "Balance unavailable", "warn"),
      p.quota.state === "stale" ? " last measured " + whenShort(p.quota.measured_at) : " the provider has not reported a balance");
  }
  let check = null;
  if (a.last_check && a.last_check.checks && !failedOp && a.state !== "failed") {
    const cs = a.last_check.checks, c0 = cs[cs.length - 1];
    check = h("div", { class: "small muted" }, "Last checks: " + cs.map(c => stepName(c.check).toLowerCase() + " " + (c.result === "pass" ? "passed" : "failed")).join(", "),
      " · version " + (c0.version || "?") + " · " + routeLabel(c0.route) + " · " + whenShort(c0.at),
      disclosure("chk-" + a.id, "What these checks show", h("ul", { class: "tight small" }, cs.map(c => h("li", {}, c.scope, c.detail ? [" ", h("span", { class: "mono" }, c.detail)] : null)))));
  }
  // Actions: Open, Start/Stop in one position, Manage menu.
  const act = (label, fn, cls, key) => h("button", { class: cls || "secondary", "data-fkey": key, onclick: guard(s, fn) }, label);
  const actions = h("div", { class: "row" });
  if (a.ui_url) put(actions, act("Open", async () => {
    if (a.profile === "private") return openPrivate(a);
    const x = await api("POST", "/apps/" + a.id + "/open");
    if (x && x.url) window.open(x.url, "_blank", "noopener");
    if (x && x.launched) setStatus(s, "ok", "Launched " + a.name + " on this computer.");
  }, "", "open-" + a.id));
  if (a.delivery === "container") {
    if (a.state === "ready") put(actions, act("Stop", async () => { await api("POST", "/apps/" + a.id + "/stop"); setStatus(s, "ok", "Stopped " + a.name + ". Its data is kept."); await render(true); }, "", "ss-" + a.id));
    else if (a.state === "stopped") put(actions, act("Start", async () => { await api("POST", "/apps/" + a.id + "/start"); setStatus(s, "ok", "Started " + a.name + "."); await render(true); }, "", "ss-" + a.id));
  }
  const menu = h("details", { class: "menu", "data-key": "menu-" + a.id }, h("summary", { "data-fkey": "manage-" + a.id }, "Manage"), h("div", {},
    a.delivery === "container" ? h("button", { class: "secondary", onclick: guard(s, async () => { menu.open = false; showPlan((await api("POST", "/apps/" + a.id + "/update-plan")).id); }) }, "Update…") : null,
    offersOpenRouter(a) ? h("button", { class: "secondary", onclick: () => { menu.open = false; UI.keyApp = a.id; location.hash = "#settings"; } }, "Set up OpenRouter key…") : null,
    h("button", { class: "secondary", onclick: () => { menu.open = false; confirmRemove(a); } }, "Remove…"),
    a.delivery === "container" ? h("button", { class: "danger", onclick: () => { menu.open = false; confirmDeleteData(a); } }, "Delete data…") : null,
    h("button", { class: "secondary", onclick: () => { menu.open = false; confirmDisconnect(a); } }, "Disconnect account…")));
  put(actions, menu);
  put(card, 
    h("div", { class: "row spread" }, h("div", {}, h("b", {}, a.name), " ", stateBadge(a.state), " ", h("span", { class: "small muted" }, appWhere(a)), a.installed_version ? h("span", { class: "small muted" }, " · version " + a.installed_version) : null), actions),
    routeLine, quota,
    a.delivery === "native" ? h("div", { class: "small" }, badge("Host-account access", "warn"), " Runs as your account: it can read all lab data, private files and keys.") : null,
    (a.advisories || []).map(v => h("div", { class: "notice bad small" }, h("b", {}, v.id + " (" + v.severity + "): "), v.summary,
      " Affects the installed version " + (a.installed_version || "(unknown)") + ".", v.fixed_in ? " Fixed in " + v.fixed_in + "." : "",
      v.blocks_cloud_routes ? " Cloud routes stay blocked for this app until it is updated." : "",
      v.url ? [" ", h("a", { href: v.url, target: "_blank", rel: "noopener noreferrer" }, "Advisory")] : null,
      a.delivery === "container" ? [" ", h("button", { class: "link", onclick: guard(s, async () => showPlan((await api("POST", "/apps/" + a.id + "/update-plan")).id)) }, "Prepare update")] : null)),
    failedOp ? h("div", { class: "notice bad small" }, h("b", {}, KIND_LABEL[failedOp.kind] + " " + words(failedOp.state) + ": "), failedOp.error || "", " ",
      h("button", { class: "link", "data-fkey": "op-" + a.id, onclick: () => watchOperation(failedOp.id) }, "Details and recovery")) :
      lo && (lo.state === "running" || lo.state === "queued") ? h("div", { class: "small" }, badge(KIND_LABEL[lo.kind] + " in progress", "warn"), " ", h("button", { class: "link", onclick: () => watchOperation(lo.id) }, "Follow progress")) : null,
    check, s);
  return card;
}

async function confirmRemove(a) {
  const s = statusArea();
  Dialog.show("Remove " + a.name + "?", h("p", { class: "muted" }, "Loading what this removes…"));
  try {
    const p = await api("POST", "/apps/" + a.id + "/remove-preview");
    Dialog.show("Remove " + a.name + "?",
      h("h3", {}, "Removed"), h("ul", { class: "tight" }, (p.removed || []).map(x => h("li", {}, x))),
      h("h3", {}, "Kept"), h("ul", { class: "tight" }, (p.kept || []).map(x => h("li", {}, x))), s,
      h("div", { class: "row" }, h("button", { class: "danger solid", onclick: guard(s, async () => {
        const x = await api("POST", "/apps/" + a.id + "/remove"); watchOperation(x.operation);
      }) }, "Remove app"), h("button", { class: "secondary", onclick: () => Dialog.close() }, "Keep app")));
  } catch (e) { Dialog.show("Remove " + a.name + "?", h("div", { class: "notice bad" }, e.message)); }
}
async function confirmDeleteData(a) {
  const s = statusArea();
  Dialog.show("Delete " + a.name + "'s data?", h("p", { class: "muted" }, "Loading what this deletes…"));
  try {
    const p = await api("POST", "/apps/" + a.id + "/delete-preview");
    Dialog.show("Delete " + a.name + "'s data?",
      h("div", { class: "notice bad" }, "This cannot be undone. The app is also removed and unregistered from the lab."),
      h("h3", {}, "Deleted"), h("ul", { class: "tight" }, (p.deleted || []).map(x => h("li", {}, x)),
        (p.volumes || []).length ? h("li", {}, "Volumes: ", (p.volumes || []).map(v => h("code", {}, v + " "))) : h("li", {}, "No data volumes were found for this app.")),
      p.volumes_error ? h("p", { class: "small" }, p.volumes_error) : null,
      h("h3", {}, "Kept"), h("ul", { class: "tight" }, (p.kept || []).map(x => h("li", {}, x))), s,
      h("div", { class: "row" }, h("button", { class: "danger solid", onclick: guard(s, async () => {
        const x = await api("POST", "/apps/" + a.id + "/delete-data"); watchOperation(x.operation);
      }) }, "Delete data"), h("button", { class: "secondary", onclick: () => Dialog.close() }, "Keep data")));
  } catch (e) { Dialog.show("Delete " + a.name + "'s data?", h("div", { class: "notice bad" }, e.message)); }
}
async function confirmDisconnect(a) {
  const s = statusArea();
  try {
    const p = await api("POST", "/apps/" + a.id + "/disconnect-preview");
    Dialog.show("Disconnect " + a.name + "'s account?",
      p.present ? null : h("p", { class: "muted" }, "The lab holds no provider sign-in for this app; disconnecting changes nothing here."),
      h("h3", {}, "Deleted"), h("ul", { class: "tight" }, (p.deleted || []).map(x => h("li", {}, x))),
      h("h3", {}, "Kept"), h("ul", { class: "tight" }, (p.kept || []).map(x => h("li", {}, x))), s,
      h("div", { class: "row" }, h("button", { class: "danger solid", onclick: guard(s, async () => {
        await api("POST", "/apps/" + a.id + "/disconnect");
        setStatus(s, "ok", "Disconnected. The app signs in again the next time you use it. To end other sessions, sign out or revoke access at the provider.");
      }) }, "Disconnect"), h("button", { class: "secondary", onclick: () => Dialog.close() }, "Keep signed in")));
  } catch (e) { Dialog.show("Disconnect account", h("div", { class: "notice bad" }, e.message)); }
}

async function openPrivate(a) {
  const x = await api("POST", "/private/" + a.id + "/open");
  // Hand over sign-in to the private relay with a form POST; the relay only
  // accepts it from this page's origin and sets a cookie on its own hostname.
  const f = h("form", { method: "POST", action: x.action, target: "_blank" },
    h("input", { type: "hidden", name: "token", value: x.token }), h("input", { type: "hidden", name: "next", value: x.next || "/" }));
  document.body.append(f); f.submit(); f.remove();
}

function featureItem(f) {
  return h("li", {}, h("span", { class: "strong" }, f.label || f.feature), ": ", stateBadge(f.state === "compatible" ? "ready" : f.state === "incompatible" ? "failed" : "pending", FIT_LABEL[f.state] || words(f.state)),
    (f.reasons || []).length ? h("div", { class: "small muted" }, f.reasons.join("; ")) : null,
    (f.missing_evidence || []).length ? h("div", { class: "small muted" }, "Not known yet: " + f.missing_evidence.join(", ")) : null);
}

function recipeCard(r) {
  const feats = (r.compatibility && r.compatibility.features) || [];
  const [deliv, action] = DELIVERY[r.install_kind] || [words(r.install_kind), "Install…"];
  return h("div", { class: "card", "data-key": "rc-" + r.id, "data-recipe": r.id },
    h("div", {}, h("b", {}, r.name), " ", r.unreviewed ? badge("Unreviewed recipe", "warn") : null),
    r.summary ? h("p", { class: "small muted" }, r.summary) : null,
    feats.length ? h("ul", { class: "tight small" }, featureItem(feats[0])) : null,
    feats.length > 1 ? disclosure("feat-" + r.id, "More features (" + (feats.length - 1) + ")", h("ul", { class: "tight small" }, feats.slice(1).map(featureItem))) : null,
    r.native_scope ? h("p", { class: "small" }, badge("Host-account access", "warn"), " " + r.native_scope) : null,
    h("div", { class: "row spread" }, h("span", { class: "small muted" }, deliv), h("button", { "data-fkey": "inst-" + r.id, onclick: () => chooseInstall(r) }, action)));
}

// ---------- install, plan review, operation ----------
const PROFILE_LABEL = { cloud: "Cloud: lab container with internet access", private: "Private: isolated container, local model, no internet" };

async function chooseInstall(r, pre) {
  const s = statusArea();
  pre = pre || {};
  const prof = h("select", { id: "inst-profile" }, r.profiles.map(p => h("option", { value: p, selected: pre.profile === p }, PROFILE_LABEL[p] || p)));
  const route = h("select", { id: "inst-route" });
  const claudeWarn = h("div", {});
  const fillRoutes = () => {
    put(clear(route), ...r.routes.filter(rt => prof.value !== "private" || rt.id === "local" || rt.id === "none")
      .map(rt => h("option", { value: rt.id, selected: pre.route === rt.id }, routeLabel(rt.id) + " · " + (BILLING_LABEL[rt.billing] || rt.billing))));
    showClaude();
  };
  const showClaude = () => setStatus(claudeWarn, route.value === "claude_plan" ? "bad" : null,
    h("b", {}, "Experimental billing. "), "Claude plan usage through third-party agents may be charged as extra usage by Anthropic. Billing is unverified and not covered by release testing.");
  prof.addEventListener("change", fillRoutes);
  route.addEventListener("change", showClaude);
  let modelSel = null, modelBox = null;
  const importBox = h("div", {});
  if (r.needs_model) {
    modelSel = h("select", { id: "inst-model" });
    modelBox = h("div", {});
    const fillModels = async (selectDigest) => {
      const ms = await api("GET", "/models");
      put(clear(modelSel), ...ms.map(m => h("option", { value: m.digest, selected: (selectDigest || pre.model) === m.digest },
        basename(m.path) + " · " + m.quantisation + " · " + m.architecture + " · " + bytes(m.size_bytes))));
      if (!ms.length) put(modelSel, h("option", { value: "" }, "No models yet: import one"));
    };
    await fillModels();
    put(modelBox, h("label", { for: "inst-model" }, "Model"), h("div", { class: "row" }, modelSel,
      h("button", { type: "button", class: "secondary", onclick: () => { put(clear(importBox), importPanel(async (m) => { await fillModels(m.digest); clear(importBox); modelSel.focus(); })); } }, "Import GGUF…")));
    put(modelBox, importBox);
  }
  fillRoutes();
  Dialog.show("Install " + r.name,
    r.profiles.length > 1 ? [h("label", { for: "inst-profile" }, "Where it runs"), prof] : h("p", {}, h("span", { class: "muted" }, "Where it runs: "), PROFILE_LABEL[r.profiles[0]] || r.profiles[0]),
    h("label", { for: "inst-route" }, "Model and billing route"), route, claudeWarn, modelBox, s,
    h("div", { class: "row" }, h("button", { onclick: guard(s, async (ev) => {
      if (modelSel && !modelSel.value) { setStatus(s, "bad", "Choose a model, or import a GGUF file first."); return; }
      ev.target.disabled = true; setStatus(s, "info", "Preparing the plan: resolving downloads and sizes…");
      try {
        const p = await api("POST", "/plans", { recipe_id: r.id, profile: prof.value, route: route.value, model: modelSel ? modelSel.value : undefined });
        showPlan(p.id);
      } finally { ev.target.disabled = false; }
    }) }, "Prepare plan")));
}

const RUNS_TEXT = {
  container: (pl) => pl.profile === "private" ? "In an isolated lab container with no internet access. Models run on this computer." : "In a lab container with internet access, all capabilities dropped, its page reachable only from this computer.",
  host_account: () => "As a native app under your account, outside lab isolation.",
  browser_upload: () => "In your browser, as a website. It receives only files you upload to it yourself.",
};
const ROUTE_NEEDS = { chatgpt_plan: "Sign in inside the app with your ChatGPT account. The lab does not observe that sign-in.", claude_plan: "Sign in inside the app with your Claude account. The lab does not observe that sign-in.",
  openrouter: "Uses this app's dedicated OpenRouter key with its provider-enforced cap.", local: "No account or provider requests.", none: "No account needed.", google_account: "Your Google sign-in in the browser; the lab grants nothing." };

async function showPlan(id) {
  const myGen = Dialog.show("Plan review", h("p", { class: "muted" }, "Loading the plan…"));
  let full;
  try { full = await api("GET", "/plans/" + encodeURIComponent(id)); } catch (e) { Dialog.show("Plan review", h("div", { class: "notice bad" }, e.message)); return; }
  if (myGen !== Dialog.gen) return;
  const pl = full.plan;
  const name = await recipeName(pl.recipe_id);
  if (myGen !== Dialog.gen) return;
  let folders = [];
  try { folders = await api("GET", "/folders"); } catch { /* labels fall back to ids */ }
  const fLabel = (fid) => (folders.find(f => f.id === fid) || {}).label || (String(fid).startsWith("model:") ? "Model file" : fid);
  const s = statusArea();
  const d = pl.disk || {};
  const container = pl.install_kind === "container";
  const unknownSize = d.app_transfer_bytes < 0;
  const needBudget = container && unknownSize && !(pl.max_download_bytes > 0);
  const downloadLine = unknownSize ? "unknown" + (pl.max_download_bytes > 0 ? " · stops at " + bytes(pl.max_download_bytes) + " (bound to this plan)" : container ? "" : " · no lab limit applies") :
    bytes(d.app_transfer_bytes) + (d.estimated ? " (estimated)" : " (measured)");
  const known = (d.after_extract_bytes > 0 ? d.after_extract_bytes : 0) + (d.staging_bytes > 0 ? d.staging_bytes : 0);
  const short = d.free_bytes > 0 && known > 0 && known > d.free_bytes;
  const titleVerb = pl.kind === "update" ? "Update" : "Install";
  const title = titleVerb + " " + name;
  const body = [];
  if (full.status !== "proposed") {
    const follow = h("div", { class: "row" });
    if (full.status === "approved" || full.status === "applied") {
      put(follow, h("button", { class: "secondary", onclick: guard(s, async () => {
        const ops = await api("GET", "/activity/feed?type=operation&app=" + encodeURIComponent(pl.app_id));
        const op = ops.find(o => o.plan_id === pl.id);
        if (op) watchOperation(op.id); else setStatus(s, "bad", "The operation for this plan was not found.");
      }) }, "View operation"));
    } else if (RECIPES[pl.recipe_id] || pl.recipe_id) {
      put(follow, h("button", { class: "secondary", onclick: guard(s, async () => {
        if (pl.kind === "update") return showPlan((await api("POST", "/apps/" + pl.app_id + "/update-plan")).id);
        const r = RECIPES[pl.recipe_id] || await api("GET", "/recipes?q=" + encodeURIComponent(pl.recipe_id)).then(rs => rs.find(x => x.id === pl.recipe_id));
        if (r) chooseInstall(r, { profile: pl.profile, route: pl.route, model: pl.model }); else setStatus(s, "bad", "This recipe is no longer in the catalogue.");
      }) }, "Prepare a new plan"));
    }
    body.push(h("div", { class: "notice info" }, "This plan is " + words(full.status) + (full.status === "superseded" ? ": a newer plan replaced it." : "."), follow));
  }
  body.push(h("div", { class: "kv" },
    h("div", {}, "Runs"), h("div", {}, (RUNS_TEXT[pl.host_access] || (() => words(pl.host_access)))(pl)),
    h("div", {}, "Model requests"), h("div", {}, h("b", {}, routeLabel(pl.route)), " · " + (BILLING_LABEL[pl.billing] || pl.billing), h("div", { class: "small muted" }, ROUTE_NEEDS[pl.route] || "")),
    h("div", {}, "Version"), h("div", {}, pl.version || "—")));
  if (pl.route === "claude_plan" || pl.billing === "unknown") body.push(h("div", { class: "notice bad" }, h("b", {}, "Experimental billing. "), "Usage may be charged as extra usage by the provider. Billing is unverified."));
  // Access (expanded)
  const mounts = (pl.mounts || []);
  body.push(h("h3", {}, "Access"));
  if (pl.host_access === "host_account") body.push(h("div", { class: "notice bad" }, h("b", {}, "Host-account access. "), "Native software runs as your account. It can read and change everything your account can, including every lab folder, the private workspace and provider keys. Lab isolation applies only to container apps."));
  body.push(h("div", { class: "kv small" },
    h("div", {}, "Folders"), h("div", {}, mounts.length ? h("ul", { class: "tight" }, mounts.map(m => h("li", {}, h("b", {}, fLabel(m.folder_id)), ": " + (m.access === "read_write" ? "read and write" : "read only") + " at ", h("code", {}, m.target), m.service ? " (" + m.service + ")" : ""))) :
      pl.host_access === "host_account" ? "Everything your account can access" : pl.host_access === "browser_upload" ? "None: only files you upload" : "None"),
    h("div", {}, "Credentials"), h("div", {}, (pl.secret_grants || []).length ? (pl.secret_grants || []).join(", ") : "None"),
    h("div", {}, "Privileges"), h("div", {}, (pl.privileges || []).length ? h("ul", { class: "tight" }, pl.privileges.map(x => h("li", {}, words(x)))) : "None beyond the hardened defaults")));
  // Disk
  body.push(h("h3", {}, "Disk"), h("div", { class: "kv small" },
    h("div", {}, "Download"), h("div", {}, downloadLine),
    h("div", {}, "Installed size"), h("div", {}, d.after_extract_bytes < 0 ? "unknown" : "about " + bytes(d.after_extract_bytes) + (d.estimated ? " (estimate)" : "")),
    h("div", {}, "Staging during install"), h("div", {}, d.staging_bytes > 0 ? bytes(d.staging_bytes) + " (temporary)" : d.after_extract_bytes < 0 ? "unknown" : "none"),
    h("div", {}, "Peak requirement"), h("div", {}, "not calculated: the known parts are shown separately"),
    h("div", {}, "Free now"), h("div", {}, bytes(d.free_bytes))));
  if (short) body.push(h("div", { class: "notice bad" }, "Not enough free space: the known parts need about " + bytes(known) + " and " + bytes(d.free_bytes) + " is free."));
  // Unknown size budget (K13)
  let budgetIn = null;
  if (needBudget && full.status === "proposed") {
    budgetIn = h("input", { type: "number", min: "1", step: "1", id: "plan-budget", "aria-describedby": "budget-help" });
    body.push(h("div", { class: "notice" }, h("b", {}, "The download size is unknown. "), h("span", { id: "budget-help" }, "Set a maximum download. The lab prepares a replacement plan that binds it; the download stops at that limit."),
      h("label", { for: "plan-budget" }, "Maximum download (MiB)"), h("div", { class: "row" }, budgetIn, h("button", { class: "secondary", onclick: guard(s, async () => {
        const mib = Number(budgetIn.value);
        if (!(mib > 0)) { setStatus(s, "bad", "Enter a positive number of MiB."); budgetIn.focus(); return; }
        const np = await api("POST", "/plans/" + pl.id + "/replace", { max_download_bytes: Math.round(mib * 1048576) });
        showPlan(np.id);
      }) }, "Prepare replacement plan"))));
  }
  if ((pl.effects || []).length) body.push(h("h3", {}, "What happens"), h("ol", { class: "tight" }, pl.effects.map(e => h("li", {}, e))));
  if ((pl.warnings || []).length) body.push(h("h3", {}, "Before you approve"), pl.warnings.map(w => h("div", { class: "notice" }, w)));
  // Download details (D25–D28)
  if ((pl.artifacts || []).length) body.push(disclosure("plan-dl-" + pl.id, "Download details", h("ul", { class: "plain small" }, pl.artifacts.map(a => h("li", {},
    h("div", { class: "mono" }, a.ref),
    a.digest ? copyField(a.digest, "Pinned digest for " + a.ref) : h("div", { class: "muted" }, "No pinned digest"),
    h("div", {}, a.already_local ? (a.verify === "bundled" ? "Bundled with the lab" : "Already on this computer") : "Download: " + bytes(a.bytes) + (a.estimated ? " (estimate)" : "")),
    h("div", {}, "Verification: " + ({ oci_digest: "image digest", bundled: "built from the lab's own binary", package_manager: "delegated to the package manager", sha256: "SHA-256 from the recipe" }[a.verify] || words(a.verify))))))));
  else body.push(h("p", { class: "small muted" }, "Nothing is downloaded."));
  body.push(s);
  if (full.status === "proposed") {
    const reason = needBudget ? "Set a maximum download and prepare a replacement plan first." : short ? "Free up disk space first." : "";
    const approve = h("button", { disabled: !!reason, "aria-describedby": reason ? "approve-why" : null, onclick: guard(s, async (ev) => {
      ev.target.disabled = true;
      try { const x = await api("POST", "/plans/" + pl.id + "/approve", { version: full.version, idempotency_key: idem() }); watchOperation(x.operation); }
      catch (e) { ev.target.disabled = false; throw e; }
    }) }, "Approve");
    body.push(h("div", { class: "row" }, approve,
      h("button", { class: "secondary", onclick: guard(s, async () => { await api("POST", "/plans/" + pl.id + "/cancel"); setStatus(s, "ok", "Plan cancelled. Nothing was changed."); Dialog.setTitle(title + " (cancelled)"); clear(approve.parentNode); }) }, "Cancel plan"),
      reason ? h("span", { class: "small muted", id: "approve-why" }, reason) : null));
  }
  if (myGen !== Dialog.gen) return;
  Dialog.show(title + (full.status === "proposed" ? "" : " (" + words(full.status) + ")"), ...body);
}

function watchOperation(id) {
  const s = statusArea();
  const head = h("div", {});
  const current = h("div", {});
  const steps = h("ol", { class: "steps" });
  const actions = h("div", {});
  const details = h("div", {});
  let lastState = "";
  Dialog.show("Operation", head, current, actions, s, disclosure("op-steps-" + id, "All steps", steps), details);
  const myGen = Dialog.gen;
  const draw = (snap) => {
    if (myGen !== Dialog.gen) return;
    const o = snap.operation, rec = snap.recovery || { actions: [] };
    Dialog.setTitle((KIND_LABEL[o.kind] || words(o.kind)) + " " + (snap.app_name || o.app_id));
    const st = snap.steps || [];
    put(clear(steps), ...st.map(x => h("li", { class: x.state }, stepName(x.name), x.detail ? h("div", { class: "small muted" }, x.detail) : null)));
    const failedStep = [...st].reverse().find(x => x.state === "failed");
    const runningStep = [...st].reverse().find(x => x.state === "intent" || x.state === "running");
    clear(head);
    if (o.state === "failed" || o.state === "interrupted") {
      put(head, h("div", { class: "notice bad" }, h("b", {}, (o.state === "interrupted" ? "Interrupted: " : "Failed: ")), o.error || "",
        failedStep ? h("div", { class: "small" }, "Failed step: " + stepName(failedStep.name)) : null,
        rec.rollback ? h("div", { class: "small" }, "Rollback: " + ({ succeeded: "the previous version, its containers and data were restored", failed: "failed; the app may be in an inconsistent state", unknown: "outcome unknown", not_needed: "not needed; the running version was not replaced" }[rec.rollback] || rec.rollback)) : null,
        rec.app_state ? h("div", { class: "small" }, "Observed app state: " + rec.app_state) : null));
    } else put(head, h("p", {}, stateBadge(o.state, o.state === "succeeded" ? "Done" : words(o.state))));
    put(clear(current), runningStep && o.state !== "failed" ? h("p", { class: "small" }, "Now: " + stepName(runningStep.name) + "…") : null);
    clear(actions);
    if (o.state === "failed" || o.state === "interrupted") {
      put(actions, h("p", { class: "small" }, rec.explanation || ""));
      const row = h("div", { class: "row" });
      if ((rec.actions || []).includes("retry")) put(row, h("button", { onclick: guard(s, async () => {
        const x = await api("POST", "/operations/" + id + "/retry");
        if (x.plan) showPlan(x.plan.id); else watchOperation(id);
      }) }, rec.retry === "fresh_plan" ? "Retry with a fresh plan" : "Retry"));
      if ((rec.actions || []).includes("cleanup")) put(row, h("button", { class: "secondary", onclick: guard(s, async () => {
        const x = await api("POST", "/operations/" + id + "/cleanup");
        setStatus(s, "ok", "Cleaned up. " + (x.kept || "App data volumes and your files were kept."));
      }) }, "Clean up"), rec.cleanup_keeps ? h("span", { class: "small muted" }, rec.cleanup_keeps) : null);
      if (row.childNodes.length) put(actions, row);
    }
    put(clear(details), disclosure("op-details-" + id, "Operation details", h("div", { class: "kv small" },
      h("div", {}, "Operation ID"), h("div", {}, copyField(o.id, "Operation ID")),
      h("div", {}, "Created"), h("div", {}, when(o.created_at)),
      h("div", {}, "Last updated"), h("div", {}, when(o.updated_at)))));
    if (o.state !== lastState) { announce((KIND_LABEL[o.kind] || o.kind) + " " + words(o.state)); lastState = o.state; }
  };
  const refresh = async () => { try { draw(await api("GET", "/operations/" + encodeURIComponent(id))); } catch (e) { setStatus(s, "bad", e.message); } };
  const es = new EventSource("/api/v1/operations/" + encodeURIComponent(id) + "/events");
  es.addEventListener("snapshot", (e) => { try { draw(JSON.parse(e.data)); } catch { refresh(); } });
  es.addEventListener("step", refresh);
  es.onerror = () => { es.close(); refresh(); };
  Dialog.onClose = () => es.close();
}

// ---------- assessment ----------
function showAssessment(a) {
  const c = a.candidate_recipe;
  const s = statusArea();
  const probs = a.candidate_problems || [];
  const feats = (a.compatibility && a.compatibility.features) || [];
  const critical = (a.missing_evidence || []);
  Dialog.show(a.name || a.input,
    h("p", { class: "small muted" }, "Assessed from ", h("span", { class: "mono" }, a.input), a.version ? " · version " + a.version : ""),
    feats.length ? [h("h3", {}, "Can it run here?"), h("ul", { class: "tight" }, feats.map(featureItem))] : h("p", {}, "No features could be assessed."),
    critical.length ? h("div", { class: "notice" }, h("b", {}, "Not known yet: "), h("ul", { class: "tight" }, critical.map(m => h("li", {}, m)))) : null,
    (a.unsupported_steps || []).length ? h("div", { class: "notice bad" }, h("b", {}, "The lab cannot run these steps: "), h("ul", { class: "tight" }, a.unsupported_steps.map(u => h("li", {}, u))),
      h("p", { class: "small" }, "Options: use the app's website if it has one, install it yourself and register it, or ask its maintainers for a container image.")) : null,
    probs.length ? h("div", { class: "notice bad" }, h("b", {}, "This candidate cannot be added yet: "), h("ul", { class: "tight" }, probs.map(p => h("li", {}, p.field + ": " + p.message)))) : null,
    c && !probs.length ? h("div", { class: "row" }, h("button", { onclick: guard(s, async () => {
      const x = await api("POST", "/recipes/accept", c);
      UI.catalogueQuery = ""; UI.reveal = x.accepted;
      Dialog.close();
      if (location.hash !== "#apps") location.hash = "#apps"; else await render(true);
      announce("Added " + (a.name || x.accepted) + " to your catalogue. Install it from its row; a plan review follows.");
    }) }, "Add to catalogue"), h("span", { class: "small muted" }, "Adding does not install anything. Installing is a separate plan you approve.")) : null,
    s,
    disclosure("as-evidence", "Evidence (" + (a.evidence || []).length + ")",
      a.from_cache ? h("p", { class: "small muted" }, "From cache, retrieved " + when(a.retrieved)) : h("p", { class: "small muted" }, "Retrieved " + when(a.retrieved)),
      h("ul", { class: "tight small" }, (a.evidence || []).map(e => h("li", {}, e.fact, " — ", h("a", { href: e.source_url, target: "_blank", rel: "noopener noreferrer" }, "source"))))),
    c ? disclosure("as-raw", "Technical details: candidate recipe", h("pre", { class: "mono card" }, JSON.stringify(c, null, 2))) : null);
}

// ---------- transfer ----------
async function sendFiles(src, allFolders) {
  const s = statusArea();
  const dests = allFolders.filter(f => f.id !== src.id);
  const dest = h("select", { id: "xfer-dest" }, dests.map(f => h("option", { value: f.id }, f.label + " (" + f.zone + " zone)")));
  const handoff = h("div", { class: "handoff" });
  const recips = h("div", {});
  const fileBox = h("div", { class: "file-list", role: "group", "aria-label": "Files to send" }, h("p", { class: "muted small" }, "Loading files…"));
  const renameBox = h("div", {});
  const result = h("div", {});
  let rctl = null, preview = null;
  const selected = () => [...fileBox.querySelectorAll("input[type=checkbox]:checked")].map(x => x.value);
  const invalidate = () => { preview = null; clear(result); };
  const drawHandoff = () => {
    const d = dests.find(f => f.id === dest.value) || {};
    const crossing = src.zone === "private" && d.zone !== "private";
    put(clear(handoff), h("p", {}, h("b", {}, src.label), " (" + src.zone + ") → ", h("b", {}, d.label || "—"), " (" + (d.zone || "?") + ")",
      crossing ? [" ", badge("private → cloud", "bad")] : null));
    if (crossing) put(handoff, h("div", { class: "notice bad small" }, "Private files leave the private zone. Apps that can read the destination may send them to a cloud model."));
  };
  const loadRecipients = async () => {
    if (rctl) rctl.abort();
    rctl = new AbortController();
    const my = rctl;
    put(clear(recips), h("p", { class: "small muted" }, "Checking which apps can read the destination…"));
    try {
      const x = await api("GET", "/folders/" + encodeURIComponent(dest.value) + "/recipients", null, { signal: my.signal });
      if (my.signal.aborted) return;
      put(clear(recips), recipientView(x.recipients, x.exposure));
    } catch (e) { if (!isAbort(e)) put(clear(recips), h("div", { class: "notice small" }, "Recipients could not be checked: " + e.message)); }
  };
  const drawRename = () => {
    const sel = selected();
    clear(renameBox);
    const only = sel.length === 1 && !fileBox.querySelector('input[value="' + CSS.escape(sel[0]) + '"]').dataset.dir;
    if (only) put(renameBox, h("label", { for: "xfer-name" }, "Rename this file (optional)"), h("input", { type: "text", id: "xfer-name", placeholder: sel[0], oninput: invalidate }));
  };
  dest.addEventListener("change", () => { invalidate(); drawHandoff(); loadRecipients(); });
  const previewBtn = h("button", { onclick: guard(s, async () => {
    const files = selected();
    if (!files.length) { setStatus(s, "bad", "Select at least one file."); return; }
    setStatus(s, null);
    const nameIn = document.getElementById("xfer-name");
    const req = { source_folder: src.id, files, dest_folder: dest.value, dest_name: nameIn && nameIn.value ? nameIn.value : undefined };
    const p = await api("POST", "/transfers/preview", req);
    preview = { req, p };
    drawPreview();
  }) }, "Preview");
  const drawPreview = () => {
    const { req, p } = preview;
    const approve = h("input", { type: "checkbox", id: "xfer-approve" });
    const copyBtn = h("button", {}, "Copy");
    const why = h("span", { class: "small muted", id: "copy-why" });
    const problems = p.problems || [];
    const sync = () => {
      let reason = "";
      if (problems.length) reason = "Resolve the problems above first.";
      else if (p.needs_human_approval && !approve.checked) reason = "Confirm the private-file release first.";
      copyBtn.disabled = !!reason; why.textContent = reason;
      copyBtn.setAttribute("aria-describedby", "copy-why");
    };
    approve.addEventListener("change", sync);
    copyBtn.addEventListener("click", guard(s, async () => {
      copyBtn.disabled = true;
      try {
        const body = p.preview_ref ? { preview_ref: p.preview_ref, human_approved: approve.checked } : { ...req, human_approved: false };
        const rc = await api("POST", "/transfers", body);
        drawReceipt(rc);
      } catch (e) {
        sync();
        if (e.status === 409) { invalidate(); setStatus(s, "bad", e.message, h("div", { class: "small" }, "Preview again to review the current files.")); return; }
        throw e;
      }
    }));
    const files = (p.items || []).filter(i => !i.dir);
    put(clear(result), h("h3", { tabindex: "-1", id: "xfer-preview-head" }, "Review"),
      p.recipients ? recipientView(p.recipients, p.exposure) : null,
      h("ul", { class: "plain small" }, (p.items || []).map(i => h("li", {}, h("span", { class: "mono" }, i.source + (i.dir ? "/" : "")), " → ", h("span", { class: "mono" }, i.dest + (i.dir ? "/" : "")),
        i.renamed_on_collision ? [" ", badge("renamed: a file with that name exists", "warn")] : null, i.dir ? "" : " · " + bytes(i.bytes)))),
      h("div", { class: "footer-total" }, files.length + " file" + (files.length === 1 ? "" : "s") + " · " + bytes(p.total_bytes)),
      problems.map(x => h("div", { class: "notice bad" }, x)),
      p.needs_human_approval ? h("div", { class: "notice bad" }, h("label", { class: "inline", for: "xfer-approve" }, approve,
        h("span", {}, "I approve releasing exactly these " + files.length + " private file" + (files.length === 1 ? "" : "s") + " to " + ((dests.find(f => f.id === req.dest_folder) || {}).label || req.dest_folder) + " in the cloud zone."))) : null,
      h("div", { class: "row" }, copyBtn, why));
    sync();
    document.getElementById("xfer-preview-head").focus();
  };
  const drawReceipt = (rc) => {
    const fails = rc.failed || [];
    put(clear(result), h("h3", {}, "Result"),
      h("div", { class: "notice " + (rc.state === "complete" ? "ok" : rc.state === "partial" ? "" : "bad") },
        h("b", {}, { complete: "Copied.", partial: "Partly copied.", failed: "Not copied.", unresolved: "Needs your review.", pending: "Still copying." }[rc.state] || words(rc.state)),
        " " + (rc.files || []).length + " file(s) copied" + (fails.length ? ", " + fails.length + " not copied." : "."),
        fails.length ? h("ul", { class: "tight small" }, fails.map(f => h("li", {}, h("span", { class: "mono" }, f.source), ": " + f.error))) : null),
      disclosure("xfer-ok-" + rc.id, "Copied files and checksums", h("ul", { class: "plain small" }, (rc.files || []).map(f => h("li", { class: "mono" }, f.dest + " · " + bytes(f.bytes) + " · sha256 " + f.sha256)))),
      h("p", { class: "small" }, "The receipt is kept in Activity. ", h("button", { class: "link", onclick: () => showReceipt(rc.id) }, "Open receipt")));
    announce("Transfer " + rc.state);
  };
  Dialog.show("Send files",
    h("p", { class: "small muted" }, "Copies files; your originals stay where they are."),
    h("label", { for: "xfer-dest" }, "Destination folder"), dest, handoff, recips,
    h("label", {}, "Files in " + src.label), fileBox, renameBox, s, h("div", { class: "row" }, previewBtn), result);
  drawHandoff(); loadRecipients();
  try {
    const fs = (await api("GET", "/folders/" + src.id + "/files")) || [];
    const usable = fs.filter(f => !f.symlink);
    put(clear(fileBox), ...usable.map(f => h("label", { class: "inline" }, h("input", { type: "checkbox", value: f.name, "data-dir": f.dir ? "1" : null, onchange: () => { invalidate(); drawRename(); } }),
      h("span", {}, h("span", { class: "mono" }, f.name + (f.dir ? "/" : "")), " · " + (f.dir ? "folder" : bytes(f.bytes))))));
    if (!usable.length) put(fileBox, h("p", { class: "muted small" }, "This folder is empty."));
  } catch (e) { put(clear(fileBox), h("div", { class: "notice bad small" }, e.message)); }
}

const EXPOSURE_TEXT = {
  configured: "Configured: an app that can read the destination has a declared cloud model route. This does not mean an upload has happened.",
  possible: "Possible: apps that can read the destination have internet access, though no cloud model route is declared.",
  unknown: "Unknown: the lab cannot tell whether the destination's readers send contents to a cloud model.",
  none: "None known: no app that can read the destination has internet access.",
};
const BASIS_TEXT = { owner: "owns this folder", grant: "has a granted permission", observed_mount: "mounts it (observed)", host_account: "native: host-account access" };
function recipientView(rs, exposure) {
  const apps = rs.apps || [];
  return h("div", { class: "small" },
    h("div", {}, h("b", {}, "Who can read the destination: "), apps.length ? apps.map((a, i) => [i ? ", " : "", h("b", {}, a.name || a.app_id), " (" + (BASIS_TEXT[a.basis] || a.basis) + (a.route ? ", route " + routeLabel(a.route) : "") + ")"]) : "no app is known to read it"),
    !rs.complete ? h("div", { class: "notice small" }, "This list may be incomplete: " + ((rs.gaps || []).join("; ") || "inspection was not possible") + ".") : null,
    h("div", {}, h("b", {}, "Cloud model exposure: "), EXPOSURE_TEXT[exposure] || exposure),
    h("div", { class: "muted" }, "Copying to a cloud-zone folder copies files on this computer; it does not upload them."));
}

async function showReceipt(id) {
  Dialog.show("Transfer receipt", h("p", { class: "muted" }, "Loading…"));
  const myGen = Dialog.gen;
  try {
    const r = await api("GET", "/transfers/" + encodeURIComponent(id));
    if (myGen !== Dialog.gen) return;
    const rc = r.receipt || {};
    const fails = rc.failed || [];
    Dialog.show("Transfer receipt",
      h("p", {}, h("b", {}, r.source_folder), " → ", h("b", {}, r.dest_folder), " · " + words(r.classification), " ", stateBadge(r.state)),
      r.approved_by_human ? h("p", { class: "small" }, "You approved this private-file release" + (r.bound ? " for the exact files you reviewed." : ".")) : null,
      r.state === "unresolved" ? h("div", { class: "notice bad" }, "The lab stopped while copying and could not confirm some files. Check them in the destination folder before relying on them.") : null,
      fails.length ? h("div", { class: "notice " + (r.state === "partial" ? "" : "bad") }, h("b", {}, "Not copied:"), h("ul", { class: "tight small" }, fails.map(f => h("li", {}, h("span", { class: "mono" }, f.source), ": " + f.error)))) : null,
      disclosure("rc-files-" + id, "Copied files (" + (rc.files || []).length + ")", h("ul", { class: "plain small" }, (rc.files || []).map(f => h("li", { class: "mono" }, f.source + " → " + f.dest + " · " + bytes(f.bytes) + " · sha256 " + f.sha256)))),
      disclosure("rc-meta-" + id, "Receipt details", h("div", { class: "kv small" }, h("div", {}, "Receipt ID"), h("div", {}, copyField(id, "Receipt ID")),
        h("div", {}, "Created"), h("div", {}, when(r.created_at)), h("div", {}, "Updated"), h("div", {}, when(r.updated_at)))));
  } catch (e) { Dialog.show("Transfer receipt", h("div", { class: "notice bad" }, e.message)); }
}

// ---------- Folders & storage ----------
const ACCESS_TEXT = { read: "read", read_write: "read/write", partial_read: "part read", partial_read_write: "part read/write", pending: "change pending", host_account: "host-account", explicit_uploads: "explicit uploads", none: "—" };
const OBS_TEXT = { inspected: "Observed live", partial: "Observed live; some services stopped", stopped: "Stopped: remembered permissions", inspection_unavailable: "Inspection unavailable: remembered permissions", scope: "" };

pages.folders = async function (root, gen) {
  put(root, h("h1", {}, "Folders & storage"));
  const pageStatus = statusArea();
  const [fs, mx] = await Promise.all([api("GET", "/folders"), api("GET", "/folders/matrix")]);
  const inst = mx.instances || [];
  const view = h("select", { id: "folder-view", "data-fkey": "folder-view" },
    h("option", { value: "folder", selected: UI.folderView === "folder" }, "By folder"), h("option", { value: "app", selected: UI.folderView === "app" }, "By app"),
    inst.length ? h("option", { value: "matrix", selected: UI.folderView === "matrix" }, "Compare apps across folders") : null);
  view.addEventListener("change", () => { UI.folderView = view.value; render(true); });
  put(root, pageStatus, h("div", { class: "row" }, h("label", { for: "folder-view" }, "View"), view));
  const nameOf = (id) => (inst.find(i => i.app_id === id) || {}).name || id;
  const native = inst.filter(i => i.kind === "native"), web = inst.filter(i => i.kind === "web");
  const workspace = h("div", {});
  put(root, workspace);
  if (!inst.length) put(workspace, h("p", { class: "muted" }, "No apps have folder access yet. Install an app in Apps; its folders and access appear here."));
  if (native.length) put(workspace, h("div", { class: "notice" }, h("b", {}, "Host-account access: "), native.map(n => n.name).join(", "),
    native.length === 1 ? " runs" : " run", " as your account and can read and change every folder below, including private data and keys."));
  if (web.length) put(workspace, h("p", { class: "small muted" }, "Websites (" + web.map(w => w.name).join(", ") + ") receive only files you upload to them yourself."));
  for (const i of inst) for (const w of (i.warnings || [])) if (/unmanaged/.test(w)) put(workspace, h("div", { class: "notice bad small" }, h("b", {}, i.name + ": "), w));
  const sizeCells = {};
  if (UI.folderView === "matrix" && inst.length) {
    const cols = inst;
    put(workspace, h("div", { class: "card table-wrap" }, h("table", {},
      h("thead", {}, h("tr", {}, h("th", { scope: "col" }, "Folder"), cols.map(i => h("th", { scope: "col" }, i.name, h("div", { class: "small muted" },
        i.kind === "native" ? "Host-account access" : i.kind === "web" ? "Explicit uploads" : OBS_TEXT[i.observation] || i.observation))))),
      h("tbody", {}, mx.folders.map(f => h("tr", {}, h("th", { scope: "row" }, f.label, h("div", { class: "small muted" }, f.zone)),
        cols.map(i => { const c = (mx.cells[f.id] || {})[i.app_id] || { state: "none" };
          return h("td", { class: "cell-" + c.state }, ACCESS_TEXT[c.state] || words(c.state), c.basis === "remembered" && c.state !== "none" ? " (remembered)" : "",
            c.warning ? h("div", { class: "small" }, "⚠ " + c.warning) : null, c.pending ? h("div", { class: "small" }, c.pending) : null); })))))));
  } else if (UI.folderView === "app") {
    for (const i of inst) {
      const rows = mx.folders.map(f => [f, (mx.cells[f.id] || {})[i.app_id] || { state: "none" }]).filter(([, c]) => c.state !== "none");
      put(workspace, h("div", { class: "card", "data-key": "fa-" + i.app_id }, h("div", {}, h("b", {}, i.name), " ", h("span", { class: "small muted" }, OBS_TEXT[i.observation] || "")),
        i.scope ? h("p", { class: "small" }, i.scope) : null,
        (i.services || []).length > 1 ? h("p", { class: "small muted" }, "Services: " + i.services.map(x => x.service + " " + x.state).join(", ")) : null,
        (i.warnings || []).map(w => h("div", { class: "notice small" }, w)),
        i.scope ? null : rows.length ? h("ul", { class: "plain small" }, rows.map(([f, c]) => h("li", {}, h("b", {}, f.label), " (" + f.zone + "): " + (ACCESS_TEXT[c.state] || c.state),
          c.basis === "remembered" ? " — remembered, not observed" : "", c.warning ? h("div", { class: "notice small" }, c.warning) : null, c.pending ? h("div", { class: "small" }, c.pending) : null,
          (c.detail || []).length ? disclosure("md-" + i.app_id + "-" + f.id, "Mount details", h("ul", { class: "tight" }, c.detail.map(d => h("li", { class: "mono" }, d)))) : null))) :
          h("p", { class: "small muted" }, "No lab folders.")));
    }
  } else {
    const list = h("ul", { class: "plain" });
    for (const f of fs) {
      const cells = Object.entries(mx.cells[f.id] || {}).filter(([app]) => { const i = inst.find(x => x.app_id === app); return i && i.kind === "container"; });
      const by = (pred) => cells.filter(([, c]) => pred(c)).map(([app, c]) => nameOf(app) + (c.basis === "remembered" ? " (remembered)" : ""));
      const readers = by(c => c.state === "read"), writers = by(c => c.state === "read_write"), partial = by(c => String(c.state).startsWith("partial_")), pending = cells.filter(([, c]) => c.pending);
      const drift = cells.filter(([, c]) => c.warning);
      const size = h("span", { class: "small muted" }, "measuring…");
      sizeCells[f.id] = size;
      const sizeDetail = h("div", { class: "small" }, h("span", { class: "muted" }, "Measuring…"));
      sizeCells[f.id + ":detail"] = sizeDetail;
      const mountDetails = cells.filter(([, c]) => (c.detail || []).length);
      put(list, h("li", { "data-key": "f-" + f.id },
        h("div", { class: "row spread" }, h("div", {}, h("b", {}, f.label), " ", h("span", { class: "small muted" }, "(" + f.zone + " zone)"), " · ", size),
          h("div", { class: "row" }, h("button", { class: "secondary", "data-fkey": "open-" + f.id, onclick: guard(pageStatus, async () => { await api("POST", "/folders/" + f.id + "/open"); setStatus(pageStatus, "ok", "Opened " + f.label + " on this computer."); }) }, "Open folder"),
            h("button", { "data-fkey": "send-" + f.id, onclick: () => sendFiles(f, fs) }, "Send to app…"))),
        h("div", { class: "small" }, !inst.some(i => i.kind === "container") ? null :
          readers.length || writers.length || partial.length ? [writers.length ? ["Read/write: ", h("b", {}, writers.join(", ")), " "] : null, readers.length ? ["Read: ", h("b", {}, readers.join(", ")), " "] : null,
            partial.length ? ["Part of it: ", partial.join(", ")] : null] : h("span", { class: "muted" }, "No container app can read this folder.")),
        pending.map(([app, c]) => h("div", { class: "small" }, badge("pending", "warn"), " " + nameOf(app) + ": " + c.pending)),
        drift.map(([app, c]) => h("div", { class: "notice bad small" }, h("b", {}, "Access drift — " + nameOf(app) + ": "), c.warning)),
        disclosure("fd-" + f.id, "Folder details", sizeDetail, mountDetails.length ? [h("div", { class: "small strong" }, "Mounts"), mountDetails.map(([app, c]) => h("div", { class: "small" }, nameOf(app) + ":", h("ul", { class: "tight" }, c.detail.map(d => h("li", { class: "mono" }, d)))))] : null)));
    }
    put(workspace, h("div", { class: "card" }, list));
  }
  // Storage overview (C60–C64, D9–D15, D35)
  put(root, h("h2", {}, "Storage"));
  const card = h("div", { class: "card" }, h("p", { class: "muted", role: "status" }, "Measuring storage…"));
  const modelsBox = h("div", {});
  put(root, card, h("h2", {}, "Private models"), modelsBox);
  renderModels(modelsBox);
  let s;
  try { s = await api("GET", "/storage"); } catch (e) { if (gen === PAGE_GEN) put(clear(card), h("div", { class: "notice bad" }, "Storage could not be measured: " + e.message)); return; }
  if (gen !== PAGE_GEN) return;
  for (const x of s.folders || []) {
    const sc = x.scan || {};
    const incomplete = sc.truncated || sc.cancelled || sc.errors > 0;
    const el = sizeCells[x.folder];
    if (el) put(clear(el), bytes(sc.allocated_bytes) + " on disk", incomplete ? [" ", badge(sc.cancelled ? "measurement stopped" : sc.truncated ? "scan incomplete" : "some files unreadable", "warn")] : null);
    const de = sizeCells[x.folder + ":detail"];
    if (de) put(clear(de), h("div", { class: "kv" }, h("div", {}, "On disk"), h("div", {}, bytes(sc.allocated_bytes)), h("div", {}, "Logical size"), h("div", {}, bytes(sc.logical_bytes)),
      h("div", {}, "Files"), h("div", {}, String(sc.files) + (sc.truncated ? "+ (stopped at the limit)" : "")), h("div", {}, "Measured"), h("div", {}, when(sc.measured_at))));
  }
  const capy = s.capacity || {};
  put(clear(card), 
    h("p", {}, "Lab disk: ", h("b", {}, bytes(capy.guest_free_bytes)), " free of " + bytes(capy.guest_total_bytes)),
    capy.host_free_bytes ? h("p", {}, "Windows drive: ", h("b", {}, bytes(capy.host_free_bytes)), " free") : null,
    capy.host_note ? disclosure("st-win", "Why Windows free space may not grow", h("p", { class: "small" }, capy.host_note)) : null,
    h("h3", {}, "App images"),
    s.images ? (s.images.length ? h("ul", { class: "plain small" }, s.images.map(i => h("li", { "data-key": "img-" + i.repository + ":" + i.tag }, h("b", {}, basename(i.repository)),
      disclosure("img-" + i.repository + ":" + i.tag, "Image details", h("div", { class: "kv" }, h("div", {}, "Repository and tag"), h("div", { class: "mono" }, i.repository + ":" + i.tag),
        h("div", {}, "Total layers"), h("div", {}, bytes(i.size)), h("div", {}, "Shared with other images"), h("div", {}, bytes(i.shared_size)),
        h("div", {}, "Unique to this image"), h("div", {}, bytes(i.unique_size))), h("p", { class: "muted" }, "Shared layers are stored once. Removing this image frees at most its unique size."))))) : h("p", { class: "muted small" }, "No app images.")) :
      h("div", { class: "notice small" }, "Image sizes are unavailable, so totals above exclude app images. " + (s.images_error || "")));
};

// Shared model inventory (Settings and Storage; the install selector uses the same list).
async function renderModels(box) {
  const s = statusArea();
  const importBox = h("div", {});
  const list = h("div", {});
  put(clear(box), h("div", { class: "card" }, s, list, importBox));
  const load = async () => {
    const ms = await api("GET", "/models");
    clear(list);
    if (!ms.length) put(list, h("p", {}, "No models yet. Import a GGUF file you already have; nothing is downloaded."));
    else put(list, h("ul", { class: "plain" }, ms.map(m => {
      const inUse = (m.references || []).length > 0;
      const users = (m.references || []).map(r => r.split(":")[0]);
      const label = m.external ? "Forget…" : "Remove copy…";
      return h("li", { "data-key": "m-" + m.digest },
        h("div", { class: "row spread" }, h("div", {}, h("b", { class: "mono" }, basename(m.path)), " · " + m.quantisation + " · " + bytes(m.size_bytes), " ",
          badge(m.external ? "Your original, referenced read-only" : "Lab copy")),
          h("button", { class: "danger", disabled: inUse, "aria-describedby": inUse ? "use-" + m.digest.slice(7, 19) : null, onclick: () => confirmModel(m, s, load) }, label)),
        h("div", { class: "small", id: "use-" + m.digest.slice(7, 19) }, inUse ? "Used by " + users.join(", ") + ". Remove or update " + (users.length > 1 ? "those apps" : "that app") + " first." : "Not used by any app."),
        disclosure("md-" + m.digest, "Model details", h("div", { class: "kv small" }, h("div", {}, "Source path"), h("div", { class: "mono" }, m.path),
          h("div", {}, "Architecture"), h("div", {}, m.architecture), h("div", {}, "Checksum"), h("div", { class: "mono" }, m.digest),
          m.provenance ? [h("div", {}, "Provenance"), h("div", {}, m.provenance)] : null)));
    })));
  };
  put(importBox, h("button", { class: "secondary", onclick: (ev) => { ev.target.remove(); put(importBox, importPanel(async (m) => { await load(); })); } }, "Import GGUF…"));
  try { await load(); } catch (e) { setStatus(s, "bad", e.message); }
}

function confirmModel(m, s, reload) {
  const ds = statusArea();
  Dialog.show(m.external ? "Forget " + basename(m.path) + "?" : "Remove the lab copy of " + basename(m.path) + "?",
    m.external ? h("p", {}, "The lab stops listing this model. Your original file at ", h("span", { class: "mono" }, m.path), " is not changed or deleted.") :
      h("p", {}, "Deletes the lab's copy at ", h("span", { class: "mono" }, m.path), " and frees " + bytes(m.size_bytes) + ". Any original elsewhere is not affected."), ds,
    h("div", { class: "row" }, h("button", { class: "danger solid", onclick: guard(ds, async () => {
      const x = await api("POST", "/models/" + encodeURIComponent(m.digest) + "/remove");
      Dialog.close();
      setStatus(s, "ok", x.file_deleted ? "Removed the lab copy of " + basename(m.path) + "." : "Forgot " + basename(m.path) + ". Your file was not changed.");
      await reload();
    }) }, m.external ? "Forget model" : "Remove copy"), h("button", { class: "secondary", onclick: () => Dialog.close() }, "Keep")));
}

function importPanel(onImported) {
  const s = statusArea();
  const path = h("input", { type: "text", id: "gguf-path", placeholder: "/path/to/model.gguf" });
  const prev = h("div", {});
  const doImport = h("button", { disabled: true, onclick: guard(s, async (ev) => {
    ev.target.disabled = true;
    setStatus(s, "info", "Importing: reading and checksumming the model…");
    try {
      const m = await api("POST", "/models/import", { path: path.value.trim() });
      setStatus(s, "ok", m.reused ? "This model was already in the lab (" + basename(m.path) + "); it was reused and nothing was copied." :
        "Imported " + basename(m.path) + ": " + m.architecture + " " + m.quantisation + ", " + bytes(m.size_bytes) + (m.external ? ", referenced read-only." : ", copied into the lab."));
      clear(prev);
      await onImported(m);
    } finally { ev.target.disabled = false; }
  }) }, "Import");
  const check = h("button", { class: "secondary", onclick: guard(s, async () => {
    if (!path.value.trim()) { setStatus(s, "bad", "Enter the full path of a .gguf file."); return; }
    const p = await api("POST", "/models/import-preview", { path: path.value.trim() });
    setStatus(s, null);
    put(clear(prev), h("div", { class: "notice info small" }, h("div", { class: "kv" }, h("div", {}, "Source"), h("div", { class: "mono" }, p.source),
      h("div", {}, p.copy ? "Copied to" : "Referenced at"), h("div", { class: "mono" }, p.destination), h("div", {}, "Size"), h("div", {}, bytes(p.size_bytes)),
      h("div", {}, "Extra disk"), h("div", {}, p.copy ? bytes(p.extra_bytes) : "none")), h("p", {}, p.note)));
    doImport.disabled = false;
  }) }, "Check file");
  path.addEventListener("input", () => { doImport.disabled = true; clear(prev); });
  return h("div", { class: "card" }, h("label", { for: "gguf-path" }, "GGUF file on this computer"), h("div", { class: "row" }, path, check), prev, h("div", { class: "row" }, doImport), s);
}

// ---------- Activity ----------
pages.activity = async function (root, gen) {
  put(root, h("h1", {}, "Activity"));
  let apps = [];
  try { apps = await api("GET", "/apps"); } catch { /* filter falls back to all */ }
  const type = h("select", { id: "act-type", "data-fkey": "act-type" }, [["", "All activity"], ["operation", "Operations"], ["transfer", "Transfers"], ["audit", "Audit events"]].map(([v, l]) => h("option", { value: v, selected: UI.activityType === v }, l)));
  const app = h("select", { id: "act-app", "data-fkey": "act-app" }, h("option", { value: "" }, "All apps"), apps.map(a => h("option", { value: a.id, selected: UI.activityApp === a.id }, a.name)));
  const s = statusArea();
  const list = h("ul", { class: "plain" });
  let ctl = null;
  const load = async () => {
    if (ctl) ctl.abort();
    ctl = new AbortController(); const my = ctl;
    try {
      const rows = await api("GET", "/activity/feed?type=" + encodeURIComponent(UI.activityType) + "&app=" + encodeURIComponent(UI.activityApp), null, { signal: my.signal });
      if (my.signal.aborted || gen !== PAGE_GEN) return;
      setStatus(s, null);
      put(clear(list), ...rows.map(activityRow));
      if (!rows.length) put(list, h("li", { class: "muted" }, "No activity matches these filters."));
    } catch (e) { if (!isAbort(e)) setStatus(s, "bad", e.message); }
  };
  type.addEventListener("change", () => { UI.activityType = type.value; load(); });
  app.addEventListener("change", () => { UI.activityApp = app.value; load(); });
  put(root, h("div", { class: "row" }, h("div", { class: "field" }, h("label", { for: "act-type" }, "Show"), type), h("div", { class: "field" }, h("label", { for: "act-app" }, "App"), app)), s, h("div", { class: "card" }, list));
  await load();
};

function activityRow(e) {
  let title, open;
  if (e.type === "operation") { title = (KIND_LABEL[e.action] || words(e.action)); open = () => watchOperation(e.id); }
  else if (e.type === "transfer") { title = "Copy " + e.source_folder + " → " + e.dest_folder; open = () => showReceipt(e.id); }
  else { title = auditLabel(e.action); open = () => showAudit(e); }
  return h("li", { "data-key": e.id, class: "row spread" },
    h("div", {}, h("span", { class: "small muted" }, whenShort(e.at) + " · "), e.app_name ? h("b", {}, e.app_name + " ") : null, title, " ",
      e.state ? stateBadge(e.state) : null, e.type === "audit" ? h("span", { class: "small muted" }, " by " + e.actor) : null,
      e.error ? h("div", { class: "small" }, e.error) : null,
      e.type === "transfer" && e.approved_by_human ? h("div", { class: "small muted" }, "Private release approved by you") : null),
    h("button", { class: "secondary", "data-fkey": "act-" + e.id, "aria-label": "Details: " + title + (e.app_name ? " for " + e.app_name : "") + ", " + whenShort(e.at), onclick: open }, "Details"));
}

function showAudit(e) {
  const linkBtn = e.subject_link === "operation" ? h("button", { class: "link", onclick: () => watchOperation(e.subject) }, "Open operation") :
    e.subject_link === "transfer" ? h("button", { class: "link", onclick: () => showReceipt(e.subject) }, "Open receipt") :
      e.subject_link === "plan" ? h("button", { class: "link", onclick: () => showPlan(e.subject) }, "Open plan") : null;
  let detail = e.detail;
  try { detail = detail ? JSON.stringify(JSON.parse(detail), null, 2) : ""; } catch { /* keep text */ }
  Dialog.show(auditLabel(e.action), h("div", { class: "kv small" }, h("div", {}, "When"), h("div", {}, when(e.at)), h("div", {}, "Who"), h("div", {}, e.actor),
    h("div", {}, "Subject"), h("div", {}, e.app_name || h("span", { class: "mono" }, e.subject || "—"), " ", linkBtn)),
    detail ? h("pre", { class: "mono card" }, detail) : null);
}

// ---------- Settings ----------
pages.settings = async function (root) {
  put(root, h("h1", {}, "Settings"));
  const [rr, apps, recipes] = await Promise.all([api("GET", "/routes"), api("GET", "/apps"), api("GET", "/recipes")]);
  for (const r of recipes || []) RECIPES[r.id] = r;
  put(root, h("h2", {}, "Providers"), h("p", { class: "lead small" }, rr.policy));
  const rows = h("div", {});
  for (const r of rr.routes) put(rows, providerRow(r));
  put(root, rows);
  // Add a capped OpenRouter key (C54, C57–C59)
  const orApps = new Map();
  for (const r of recipes || []) if ((r.routes || []).some(x => x.id === "openrouter")) orApps.set(r.id, r.name);
  for (const a of apps) if (orApps.has(a.recipe_id)) orApps.set(a.id, a.name);
  const ks = statusArea();
  const appSel = h("select", { id: "key-app" }, [...orApps].map(([id, name]) => h("option", { value: id, selected: UI.keyApp === id }, name)));
  const key = h("input", { type: "password", id: "key-value", placeholder: "sk-or-v1-…", autocomplete: "off" });
  put(root, h("h3", {}, "Add a capped OpenRouter key"), h("div", { class: "card" },
    h("p", { class: "small" }, h("b", {}, "The key must have a spending limit. "), "Create a dedicated key for one app with a limit on ",
      h("a", { href: "https://openrouter.ai/settings/keys", target: "_blank", rel: "noopener noreferrer" }, "OpenRouter's key settings"),
      ". The lab reads the limit back from OpenRouter and refuses keys without one. Saving does not enable the route."),
    orApps.size ? [h("label", { for: "key-app" }, "App"), appSel] : h("p", { class: "muted small" }, "No app in the catalogue offers OpenRouter."),
    h("label", { for: "key-value" }, "Key"), key, ks,
    h("div", { class: "row" }, h("button", { disabled: !orApps.size, onclick: guard(ks, async () => {
      const x = await api("POST", "/routes/openrouter", { app_id: appSel.value, key: key.value }); key.value = "";
      setStatus(ks, "ok", h("b", {}, "Verified cap: " + usd(x.cap.limit_usd) + (x.cap.reset && x.cap.reset !== "none" ? " per " + x.cap.reset : "") + ". "), "OpenRouter is not enabled yet: enable it for " + (orApps.get(appSel.value) || appSel.value) + " in its provider row above.");
      clear(rows); const fresh = await api("GET", "/routes"); for (const r of fresh.routes) put(rows, providerRow(r));
    }) }, "Verify and save"))));
  if (UI.keyApp) { UI.keyApp = ""; setTimeout(() => { key.scrollIntoView({ block: "center" }); key.focus(); }, 0); }
  put(root, h("h2", {}, "Private models"));
  const mb = h("div", {}); put(root, mb); renderModels(mb);
  put(root, h("h2", {}, "Checks"));
  put(root, checksPanel());
  put(root, h("h2", {}, "Export"));
  const reportBtn = LAST_REPORT ? h("a", { class: "btn secondary", href: URL.createObjectURL(new Blob([JSON.stringify(LAST_REPORT, null, 2)], { type: "application/json" })), download: "ailab-checks.json" }, "Download checks report") :
    h("button", { class: "secondary", disabled: true, "aria-describedby": "report-why" }, "Download checks report");
  put(root, h("div", { class: "card", id: "export-card" },
    h("div", { class: "field" }, h("a", { class: "btn secondary", href: "/api/v1/diagnostics", download: "ailab-diagnostics.json" }, "Download diagnostics"),
      h("p", { class: "small" }, "Diagnostics exclude prompts, file contents, keys, sign-in links and private paths.")),
    h("div", { class: "field", id: "report-export" }, reportBtn, LAST_REPORT ? h("p", { class: "small muted" }, "Report from " + when(LAST_REPORT.finished) + ".") : h("p", { class: "small muted", id: "report-why" }, "Run checks first: the report is the result of a run in this page."))));
};

function providerRow(r) {
  const s = statusArea();
  const name = r.kind === "openrouter" ? "OpenRouter for " + (r.app_id || "?") : routeLabel(r.kind);
  const card = h("div", { class: "card", "data-key": "rt-" + r.id });
  const ack = r.experimental && !r.enabled ? h("input", { type: "checkbox", id: "ack-" + r.id }) : null;
  const toggle = h("button", { class: r.enabled ? "secondary" : "", "data-fkey": "tog-" + r.id, onclick: guard(s, async () => {
    if (ack && !ack.checked) { setStatus(s, "bad", "Confirm that you understand the experimental billing first."); ack.focus(); return; }
    const x = await api("POST", "/routes/" + encodeURIComponent(r.id) + "/enable", { enabled: !r.enabled, acknowledge_experimental: ack ? ack.checked : false, version: r.version });
    const nr = { ...r, ...x.route, enabled: x.route.enabled, version: x.route.version };
    const fresh = providerRow(nr);
    card.replaceWith(fresh);
    setStatus(fresh.querySelector(".status"), "ok", (x.route.enabled ? "Enabled. " : "Disabled. ") + x.effect);
    fresh.querySelector("[data-fkey='tog-" + r.id + "']").focus();
  }) }, r.enabled ? "Disable" : "Enable");
  let quota = null;
  if (r.kind === "openrouter") {
    const c = r.cap, q = r.quota || {};
    quota = h("div", { class: "small" }, c && c.verified ? ["Cap " + usd(c.limit_usd) + (c.reset && c.reset !== "none" ? " per " + c.reset : "") + " · "] : null,
      q.state === "known" ? h("b", {}, usd(c.remaining_usd) + " left") : badge(q.state === "stale" ? "Balance stale" : "Balance unavailable", "warn"),
      c && c.remaining_usd === 0 && q.state === "known" ? [" ", badge("cap reached", "bad")] : null,
      disclosure("cap-" + r.id, "Cap details", h("div", { class: "kv small" }, h("div", {}, "Last measured"), h("div", {}, when(q.measured_at)),
        h("div", {}, "Reset period"), h("div", {}, c && c.reset ? (c.reset === "none" ? "does not reset" : c.reset) : "unknown"),
        h("div", {}, "Used"), h("div", {}, c ? usd(c.usage_usd || 0) : "unknown"))));
  }
  put(card, 
    h("div", { class: "row spread" }, h("div", {}, h("b", {}, name), " ", badge(r.scope === "app" ? "This app only" : "Lab-wide"), " ",
      r.enabled ? badge("Enabled", "ok") : badge("Disabled"), r.experimental ? [" ", badge("experimental", "warn")] : null),
      h("div", { class: "row" }, toggle, r.kind === "openrouter" && r.has_key ? h("button", { class: "danger", onclick: () => confirmRemoveKey(r) }, "Remove key…") : null)),
    h("div", { class: "small" }, r.eligibility || ""), r.sign_in ? h("div", { class: "small" }, h("b", {}, r.sign_in)) : null,
    h("div", { class: "small muted" }, r.billing_note), quota,
    r.experimental && !r.enabled ? h("div", { class: "notice bad small" }, h("b", {}, "Experimental billing. "), "Claude plan usage through third-party agents may be charged as extra usage. Billing is unverified and not covered by release testing.",
      h("label", { class: "inline", for: "ack-" + r.id }, ack, h("span", {}, "I understand the billing is unverified and may be charged"))) : null,
    h("div", { class: "small muted" }, (r.enabled ? "Disabling: " + r.disable_effect : "Enabling: " + r.enable_effect)), s);
  return card;
}

function confirmRemoveKey(r) {
  const s = statusArea();
  Dialog.show("Remove the OpenRouter key for " + r.app_id + "?",
    h("ul", { class: "tight" }, h("li", {}, "Deletes the key from this lab and disables OpenRouter for " + r.app_id + "."),
      h("li", {}, "If " + r.app_id + " is installed with this key, its running copy keeps the key until the app is updated or removed."),
      h("li", {}, "The key keeps working at OpenRouter until you revoke it there. Outputs are not deleted.")), s,
    h("div", { class: "row" }, h("button", { class: "danger solid", onclick: guard(s, async () => {
      const x = await api("POST", "/routes/" + encodeURIComponent(r.id) + "/remove-key");
      Dialog.show("Key removed from the lab", h("div", { class: "notice ok" }, x.scope),
        h("div", { class: "notice bad" }, h("b", {}, "Next step: "), x.revoke, " ", h("a", { href: "https://openrouter.ai/settings/keys", target: "_blank", rel: "noopener noreferrer" }, "Open OpenRouter key settings")));
    }) }, "Remove key"), h("button", { class: "secondary", onclick: () => Dialog.close() }, "Keep key")));
}

function checksPanel() {
  const s = statusArea();
  const out = h("div", {});
  const run = h("button", { onclick: guard(s, async () => {
    run.disabled = true; setStatus(s, "info", "Running checks…");
    try {
      const rep = await api("POST", "/checks/run");
      LAST_REPORT = rep;
      setStatus(s, rep.failed ? "bad" : "ok", "Checks finished: " + rep.passed + " passed, " + rep.failed + " failed, " + rep.skipped + " skipped.");
      showChecks(out, rep);
      const ex = document.getElementById("report-export");
      if (ex) put(clear(ex), h("a", { class: "btn secondary", href: URL.createObjectURL(new Blob([JSON.stringify(rep, null, 2)], { type: "application/json" })), download: "ailab-checks.json" }, "Download checks report"),
        h("p", { class: "small muted" }, "Report from " + when(rep.finished) + "."));
    } finally { run.disabled = false; }
  }) }, "Run checks");
  if (LAST_REPORT) showChecks(out, LAST_REPORT);
  return h("div", { class: "card" }, h("div", { class: "row" }, run), s, out);
}

function showChecks(el, rep) {
  const sorted = [...rep.results].sort((a, b) => ({ fail: 0, skipped: 1, pass: 2 }[a.status] - { fail: 0, skipped: 1, pass: 2 }[b.status]));
  put(clear(el), 
    h("p", {}, badge(rep.passed + " passed", "ok"), badge(rep.failed + " failed", rep.failed ? "bad" : ""), badge(rep.skipped + " skipped")),
    h("p", { class: "small muted" }, rep.note),
    h("ul", { class: "plain" }, sorted.map(r => h("li", { "data-key": "chk-" + r.id },
      h("div", {}, h("b", {}, CHECK_NAMES[r.id] || words(r.id)), " ", stateBadge(r.status, { pass: "passed", fail: "failed", skipped: "skipped" }[r.status])),
      r.status !== "pass" && r.detail ? h("div", { class: "small" }, r.detail.split(/[.\n]/)[0] + ".") : null,
      disclosure("chkd-" + r.id, "Check details", h("div", { class: "kv small" }, h("div", {}, "Check"), h("div", { class: "mono" }, r.id), h("div", {}, "Area"), h("div", {}, words(r.area)),
        h("div", {}, "Detail"), h("div", {}, r.detail || "—")))))),
    disclosure("chk-report", "Report details", h("div", { class: "kv small" }, h("div", {}, "Platform"), h("div", {}, rep.platform), h("div", {}, "Engine"), h("div", {}, rep.engine_version || "none"),
      h("div", {}, "Lab version"), h("div", {}, rep.lab_version), h("div", {}, "Started"), h("div", {}, when(rep.started)), h("div", {}, "Finished"), h("div", {}, when(rep.finished)))));
}

// ---------- router ----------
async function render(soft) {
  const gen = ++PAGE_GEN;
  const page = (location.hash || "#home").slice(1);
  document.querySelectorAll("#nav a").forEach(a => { if (a.dataset.page === page) a.setAttribute("aria-current", "page"); else a.removeAttribute("aria-current"); });
  const root = document.createElement("div");
  try { await (pages[page] || pages.home)(root, gen); } catch (e) {
    if (gen !== PAGE_GEN) return;
    put(root, h("div", { class: "notice bad" }, "This page could not be loaded: " + e.message));
  }
  if (gen !== PAGE_GEN) return;
  // Capture view state just before swapping, so nothing the owner opened
  // or focused while the page was loading is lost.
  const keepOpen = soft ? [...main.querySelectorAll("details[open][data-key]")].map(d => d.dataset.key) : [];
  const act = document.activeElement;
  const focusKey = soft && act && main.contains(act) ? (act.dataset.fkey || act.id) : null;
  const statuses = soft ? [...main.querySelectorAll("[data-key]")].map(el => [el.dataset.key, el.querySelector(":scope > .status")]).filter(([, st]) => st && st.childNodes.length) : [];
  const y = window.scrollY;
  put(clear(main), ...root.childNodes);
  for (const k of keepOpen) { const d = main.querySelector('details[data-key="' + CSS.escape(k) + '"]'); if (d) d.open = true; }
  for (const [k, st] of statuses) { const el = main.querySelector('[data-key="' + CSS.escape(k) + '"] > .status'); if (el && !el.childNodes.length) el.replaceWith(st); }
  if (soft) {
    window.scrollTo(0, y);
    if (focusKey) { const f = main.querySelector('[data-fkey="' + CSS.escape(focusKey) + '"]') || document.getElementById(focusKey); if (f) f.focus(); }
  } else { main.focus(); window.scrollTo(0, 0); }
}
function softRefresh() {
  if (Dialog.open || !CSRF) return;
  const a = document.activeElement;
  if (a && main.contains(a) && (a.tagName === "INPUT" || a.tagName === "TEXTAREA" || a.tagName === "SELECT")) return;
  if (main.querySelector("details.menu[open]")) return;
  const page = (location.hash || "#home").slice(1);
  if (page === "home" || page === "apps" || page === "activity") render(true);
}
window.addEventListener("hashchange", () => { if (Dialog.open) Dialog.close(); render(false); });
(async () => {
  try { CSRF = (await api("GET", "/session")).csrf; } catch (e) { sessionLost(); return; }
  render(false);
  setInterval(softRefresh, 20000);
})();
