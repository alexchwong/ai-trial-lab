// AI Trial Lab UI. No framework, no build step. All content is inserted as
// text nodes (never innerHTML), so app- or model-supplied text cannot run.
"use strict";

const state = { csrf: "", page: "apps", poll: null, routes: [], resources: [], openOp: null, research: [] };
const PRIVACY = "ATL 0.1.0 is not fully private.";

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
function badge(text, kind) { return el("span", { class: "badge " + (kind || "") }, text); }
function bytes(n) {
  if (n === null || n === undefined) return "Unknown";
  const u = ["B", "KB", "MB", "GB", "TB"]; let i = 0; let x = Number(n);
  while (x >= 1000 && i < u.length - 1) { x /= 1000; i++; }
  return x.toFixed(i ? 1 : 0) + " " + u[i];
}
function micros(n, cur) { if (n === null || n === undefined) return "Unknown"; return (n / 1e6).toFixed(2) + " " + (cur || "USD"); }
function field(label, input, hint) {
  const id = "f" + Math.random().toString(36).slice(2);
  input.id = id;
  return el("div", {}, el("label", { for: id }, label), input, hint ? el("div", { class: "muted" }, hint) : null);
}
function idem() { return crypto.randomUUID ? crypto.randomUUID() : String(Date.now()) + Math.random(); }

// ---------- API ----------
async function api(method, path, body, extraHeaders) {
  const h = { "Accept": "application/json" };
  if (method !== "GET") { h["Content-Type"] = "application/json"; h["X-CSRF-Token"] = state.csrf; }
  Object.assign(h, extraHeaders || {});
  const r = await fetch("/api/v1" + path, { method, headers: h, body: body === undefined ? undefined : JSON.stringify(body), credentials: "same-origin" });
  let data = null;
  try { data = await r.json(); } catch (_) { data = null; }
  if (!r.ok) {
    const e = new Error((data && data.reason) || ("HTTP " + r.status));
    e.code = data && data.code; e.op = data && data.operation_id; e.status = r.status;
    throw e;
  }
  return data;
}
async function act(target, fn, okMsg) {
  const slot = target.querySelector(".result") || target.appendChild(el("div", { class: "result" }));
  slot.replaceChildren(status("Working…"));
  try {
    const r = await fn();
    slot.replaceChildren(status(okMsg || "Done.", "ok"));
    announce(okMsg || "Done.");
    return r;
  } catch (e) {
    slot.replaceChildren(status(e.message + (e.op ? " (operation " + e.op + ")" : ""), "bad"));
    announce("Error: " + e.message);
    return null;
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
    bar.append(el("button", { type: "button", class: a.kind || "", onclick: async () => {
      if (a.run) { const keep = await a.run(); if (keep === true) return; }
      d.close();
    } }, a.label));
  }
  bar.append(el("button", { type: "button", onclick: () => d.close() }, "Close"));
  d.addEventListener("close", () => { if (opener && opener.focus) opener.focus(); }, { once: true });
  d.showModal();
}

// ---------- navigation ----------
function go(page) {
  state.page = page;
  if (state.poll) { clearTimeout(state.poll); state.poll = null; }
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
  if (!bs || bs.bootstrap.state !== "ready") { pageSetup(bs); return; }
  go("apps");
}

// ---------- first launch ----------
function pageSetup(bs) {
  for (const b of document.querySelectorAll("nav button")) b.setAttribute("aria-current", "false");
  const m = main();
  const box = el("section", { class: "card" });
  m.replaceChildren(el("h2", {}, "Set up AI Trial Lab"), box);
  const eng = bs && bs.engine;
  box.append(el("h3", {}, "Container engine"),
    eng && eng.reachable ? status("Docker Engine " + eng.server_version + " is ready" + (eng.local ? "" : " (remote: not supported)"), eng.local ? "ok" : "bad")
      : status("Docker Engine is not reachable. Start Docker, then reload this page. " + ((eng && eng.problems) || []).join("; "), "bad"),
    el("p", { class: "muted" }, "State is kept in " + ((bs && bs.config_location) || "") + " and engine volumes; data folders in " + ((bs && bs.data_location) || "") + ". Earlier lab versions' state is left untouched."));
  const planBox = el("div");
  box.append(el("h3", {}, "OpenClaw (installer and your personal assistant)"), planBox);
  const st = bs && bs.bootstrap;
  if (st && st.state === "running") {
    planBox.append(status("Setting up…"), el("pre", {}, (st.steps || []).join("\n")));
    state.poll = setTimeout(async () => pageSetup(await api("GET", "/bootstrap")), 1000);
    return;
  }
  if (st && st.state === "failed") planBox.append(status("Setup failed: " + st.error + ". You can retry; completed work is reused.", "bad"), el("pre", {}, (st.steps || []).join("\n")));
  const planBtn = el("button", { class: "primary", type: "button", disabled: !(eng && eng.reachable) }, "Prepare download");
  planBtn.addEventListener("click", async () => {
    const p = await act(planBox, () => api("POST", "/bootstrap/plan"), "Review the download below.");
    if (!p) return;
    planBox.append(el("dl", {},
      el("dt", {}, "Image"), el("dd", {}, p.repository + "@" + p.digest),
      el("dt", {}, "Digest source"), el("dd", {}, p.digest_source === "lock" ? "Tested lock shipped with this release" : "Resolved now from the registry (the shipped lock is not yet qualified)"),
      el("dt", {}, "Download size"), el("dd", {}, bytes(p.download_bytes)),
      el("dt", {}, "Instances"), el("dd", {}, p.instances.join("; ")),
      el("dt", {}, "State locations"), el("dd", {}, p.state_locations.join("; "))),
      p.lock_qualified ? null : status(p.lock_note, "warn"),
      el("p", { class: "muted" }, "No model is contacted during setup. Choose the installer's model route in Settings afterwards; no paid route is enabled."));
    const ack = p.lock_qualified ? null : el("input", { type: "checkbox" });
    if (ack) planBox.append(el("label", { class: "check" }, ack, "I understand this OpenClaw version is not the tested lock and qualification cannot pass until it is"));
    const ap = el("button", { class: "primary", type: "button" }, "Approve download and start OpenClaw");
    ap.addEventListener("click", async () => {
      const r = await act(planBox, () => api("POST", "/bootstrap/approve", { digest: p.digest, acknowledge_unqualified: ack ? ack.checked : false }), "Setup started.");
      if (r) pageSetup(await api("GET", "/bootstrap"));
    });
    planBox.append(ap);
  });
  planBox.append(planBtn);
}

// ---------- My apps ----------
async function pageApps() {
  const m = main();
  m.replaceChildren(el("h2", {}, "My apps"), status("Loading…"));
  let apps, routes;
  let personal;
  try { [apps, routes, state.resources, personal] = await Promise.all([api("GET", "/apps"), api("GET", "/routes"), api("GET", "/resources"), api("GET", "/personal")]); } catch (e) { m.replaceChildren(status(e.message, "bad")); return; }
  state.routes = routes;
  const list = el("div", {});
  m.replaceChildren(el("h2", {}, "My apps"), personalCard(routes, personal), list, el("div", { id: "op-panel" }));
  if (!apps.length) list.append(el("p", { class: "muted" }, "No apps yet. Use Discover to assess and install one."));
  for (const a of apps) list.append(appCard(a));
  if (state.openOp) showOperation(state.openOp);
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

function stateBadge(s) {
  const k = { ready: "ok", registered: "ok", failed: "bad", suspended: "bad", stopped: "warn", removed: "", assessing: "", installing: "", assessed: "warn",
    retained: "warn", cleanup_incomplete: "bad", inspection_required: "bad" }[s];
  const label = { retained: "uninstalled · data retained", cleanup_incomplete: "cleanup incomplete", inspection_required: "needs inspection" }[s] || s;
  return badge(label, k);
}

function appCard(a) {
  const c = el("section", { class: "card", "data-key": a.id });
  const man = a.manifest || {};
  const route = man.provider_route ? man.provider_route.observed : "none";
  c.append(el("div", { class: "row" }, el("h3", {}, a.name), stateBadge(a.state), badge(a.management_kind),
    a.interface_kind ? badge(a.interface_kind) : null, a.private ? badge("private", "ok") : null, a.cloud_capable ? badge("cloud-capable", "warn") : null));
  c.append(el("div", { class: "muted" }, "Route: " + route + (a.observed_version ? " · version " + a.observed_version : "")));
  if (a.drift) c.append(status("Action required: the observed boundary differs from what you approved — " + a.drift.join("; ") + ". Start is suspended; repair through a new plan.", "bad"));
  if (a.assessment) c.append(status("Assessment: " + a.assessment.reason + " (method " + a.assessment.method + (a.assessment.supported ? "" : ", not supported in this release") + ")", "warn"));
  if (a.management_kind !== "managed" && a.management_kind !== "pending") c.append(el("p", { class: "muted" }, "Registered " + a.management_kind + ": ATL does not isolate, uninstall or revoke provider access for it; it keeps its own credentials."));
  if (a.private) c.append(el("p", { class: "muted" }, PRIVACY + " Private mode restricts where this app can send data and run inference; approved Web Research text or URLs leave this computer."));
  if (a.state === "retained") c.append(el("p", { class: "muted" }, "Uninstalled. Its data, settings and verified version are kept so it can be reinstalled exactly; nothing runs."));
  if (a.state === "inspection_required") c.append(status("This app was removed by an earlier ATL build that did not record volume identities. Its resources are preserved; ATL cannot prove which data is its own, so reinstall and deletion are not offered here.", "warn"));
  if (a.state === "cleanup_incomplete" && a.cleanup && a.cleanup.result) {
    const r = a.cleanup.result;
    c.append(status("Cleanup incomplete: " + (r.completed || []).length + " item(s) removed, " + (r.outstanding || []).length + " outstanding. Start, update and reinstall are blocked until cleanup finishes.", "bad"),
      el("ul", {}, (r.outstanding || []).map(i => el("li", {}, i.kind + " " + i.name + (i.reason ? " — " + i.reason : "")))));
  }
  const row = el("div", { class: "row" });
  for (const action of a.actions || []) row.append(actionButton(a, action, c));
  if (a.private && a.state === "ready") {
    row.append(el("button", { type: "button", onclick: async () => {
      const r = await act(c, () => api("POST", "/apps/" + a.id + "/research/enable"), "Web Research endpoint ready for this app.");
      if (r) c.querySelector(".result").append(el("dl", {}, el("dt", {}, "MCP endpoint (inside the app's private network)"), el("dd", {}, r.endpoint),
        el("dt", {}, "Authorization"), el("dd", {}, "Bearer " + r.capability), el("dt", {}, "Note"), el("dd", {}, r.note + " " + PRIVACY)));
    } }, "Enable Web Research (MCP)"));
  }
  if (a.latest_operation) {
    const op = a.latest_operation;
    row.append(el("button", { type: "button", onclick: () => showOperation(op.id) }, "Installer conversation (" + op.action + ": " + op.state + ")"));
  }
  c.append(row);
  return c;
}

function actionButton(a, action, card) {
  const labels = { launch: "Open", start: "Start", stop: "Stop", configure: "Configure", repair: "Repair", update: "Update", remove_keep_data: "Uninstall (keep data)",
    uninstall: "Uninstall…", reinstall: "Reinstall…", delete_retained_data: "Delete retained data…", retry_cleanup: "Retry cleanup", inspect: "Inspect" };
  const b = el("button", { type: "button", class: ["uninstall", "delete_retained_data"].includes(action) ? "danger" : "" }, labels[action] || action);
  b.addEventListener("click", async () => {
    if (action === "start" || action === "stop") {
      await act(card, () => api("POST", "/apps/" + a.id + "/lifecycle", { action }, { "Idempotency-Key": idem() }), action === "stop" ? "Stopping." : "Starting.");
      setTimeout(pageApps, 1500);
    } else if (action === "remove_keep_data") {
      const p = await act(card, () => api("POST", "/apps/" + a.id + "/lifecycle/preview", { action }), "Review what is removed.");
      if (!p) return;
      api("POST", "/lifecycle/previews/" + p.id + "/cancel").catch(() => {});
      dialog("Uninstall " + a.name + " and keep its data?", [inventoryView(p.inventory),
        el("p", {}, "Kept: data volumes, settings, history, the verified version and digest, so you can reinstall exactly. Shared images, model files and named folders are never removed.")],
        [{ label: "Uninstall (keep data)", kind: "danger", run: async () => { await act(card, () => api("POST", "/apps/" + a.id + "/lifecycle", { action }, { "Idempotency-Key": idem() }), "Uninstalling."); setTimeout(pageApps, 1500); } }]);
    } else if (action === "uninstall" || action === "delete_retained_data") {
      const p = await act(card, () => api("POST", "/apps/" + a.id + "/lifecycle/preview", { action }), "Review the exact targets.");
      if (p) confirmDestructive(card, a, p, action === "uninstall" ? "Uninstall " + a.name + " and delete its data?" : "Delete the retained data of " + a.name + "?");
    } else if (action === "retry_cleanup") {
      const r = await act(card, () => api("POST", "/apps/" + a.id + "/retry-cleanup", undefined, { "Idempotency-Key": idem() }), "Cleanup reconciled.");
      if (r && r.preview) confirmDestructive(card, a, r.preview, "Finish deleting the data of " + a.name + "?");
      else setTimeout(pageApps, 1500);
    } else if (action === "reinstall") {
      const p = await act(card, () => api("POST", "/apps/" + a.id + "/lifecycle/preview", { action }), "Review the reinstall.");
      if (!p) return;
      const ri = p.reinstall;
      const blocked = ri.blocked && ri.blocked.length;
      dialog("Reinstall " + a.name + "?", [
        el("dl", {}, el("dt", {}, "Version"), el("dd", {}, ri.version || "unknown"), el("dt", {}, "Image"), el("dd", {}, ri.image_ref),
          el("dt", {}, "Download"), el("dd", {}, ri.download_required ? "Required: this exact digest is pulled from its recorded source (nothing newer is substituted)" : "Not needed: the verified image is on this computer"),
          el("dt", {}, "Original data"), el("dd", {}, ri.volumes.map(v => v.name + " (" + v.status + ")").join("; ") || "none"),
          el("dt", {}, "Grants (rechecked now)"), el("dd", {}, ri.grants.map(g => (g.label || g.resource_id) + " · " + g.mode + " · " + g.status).join("; ") || "none")),
        blocked ? status("Blocked: " + ri.blocked.join("; "), "bad") : null],
        blocked ? [] : [{ label: "Reinstall", kind: "primary", run: async () => { await act(card, () => api("POST", "/lifecycle/previews/" + p.id + "/confirm", { digest: p.digest }, { "Idempotency-Key": idem() }), "Reinstalling."); setTimeout(pageApps, 1500); } }]);
    } else if (action === "inspect") {
      const r = await act(card, () => api("GET", "/apps/" + a.id + "/lifecycle"), "Recorded inventory below.");
      if (r) card.querySelector(".result").append(el("pre", {}, JSON.stringify(r, null, 2)));
    } else if (action === "launch") {
      const r = await act(card, () => api("POST", "/apps/" + a.id + "/launch"), "Ready.");
      const res = card.querySelector(".result");
      if (!r) return;
      if (r.kind === "display") window.open("/display.html#app=" + encodeURIComponent(a.id) + "&inst=" + encodeURIComponent(r.instance) + "&ticket=" + encodeURIComponent(r.ticket), "_blank", "noopener");
      else if (r.kind === "url" && r.url) window.open(r.url, "_blank", "noopener");
      else if (r.kind === "api") res.replaceChildren(el("div", {}, el("p", {}, "API endpoint (not a web page):"), el("pre", {}, r.endpoint), el("p", { class: "muted" }, r.exposure)));
      else if (r.kind === "cli") {
        const out = el("pre", {}, "");
        const run = el("button", { type: "button" }, "Run " + r.argv.join(" "));
        run.addEventListener("click", async () => {
          out.textContent = "Running…";
          const x = await act(res, () => api("POST", "/apps/" + a.id + "/run"), "Finished.");
          if (x) out.textContent = "exit " + x.exit + (x.truncated ? " (output truncated)" : "") + "\n" + x.output;
        });
        res.replaceChildren(el("div", {}, el("p", { class: "muted" }, r.note), run, out));
      } else res.replaceChildren(status(r.note || r.endpoint || "No browser launch for this app.", "warn"));
    } else {
      requestForm(card, { action, app: a });
    }
  });
  return b;
}

// Inventory of a lifecycle preview: exact targets, preserved items and the
// reclaimable estimate.
function inventoryView(inv) {
  const li = i => el("li", {}, i.kind + " " + i.name + (i.bytes !== null && i.bytes !== undefined ? " (" + bytes(i.bytes) + ")" : "") + (i.reason ? " — " + i.reason : ""));
  return el("div", {},
    el("h3", {}, "Removed"), el("ul", {}, (inv.remove || []).length ? inv.remove.map(li) : el("li", {}, "nothing")),
    el("h3", {}, "Preserved"), el("ul", {}, (inv.preserve || []).length ? inv.preserve.map(li) : el("li", {}, "nothing")),
    (inv.unresolved || []).length ? el("div", {}, el("h3", {}, "Not ATL's to delete (reported, kept)"), el("ul", {}, inv.unresolved.map(li))) : null,
    el("p", { class: "muted" }, "Estimated reclaimable: " + bytes(inv.estimated_reclaimable_bytes) + ((inv.estimate_unknown || []).length ? " plus unknown (" + inv.estimate_unknown.join(", ") + ")" : "")),
    (inv.irreversible || []).map(x => status(x, "warn")));
}

// Permanent deletion: the owner types the app name; the single-use
// confirmation is bound to the preview's inventory digest.
function confirmDestructive(card, a, p, title) {
  const typed = el("input", { type: "text", "aria-label": "Type the app name to confirm", autocomplete: "off" });
  dialog(title, [inventoryView(p.inventory), field("Type " + a.name + " to confirm permanent deletion", typed, "Cancelling, waiting more than 15 minutes or any change to these resources makes this confirmation invalid.")],
    [{ label: "Delete permanently", kind: "danger", run: async () => {
      if (typed.value !== a.name) { typed.setAttribute("aria-invalid", "true"); announce("The name does not match."); return true; }
      const r = await act(card, () => api("POST", "/lifecycle/previews/" + p.id + "/confirm", { digest: p.digest }, { "Idempotency-Key": idem() }), "Deleting the confirmed targets.");
      if (r) { state.openOp = r.operation_id; setTimeout(pageApps, 1500); }
    } }, { label: "Cancel preview", run: () => api("POST", "/lifecycle/previews/" + p.id + "/cancel").catch(() => {}) }]);
}

// ---------- operation panel ----------
async function showOperation(id) {
  state.openOp = id;
  const panel = document.getElementById("op-panel");
  if (!panel) return;
  let v;
  try { v = await api("GET", "/operations/" + id); } catch (e) { panel.replaceChildren(status(e.message, "bad")); return; }
  const op = v.operation;
  const sec = el("section", { class: "card", "aria-labelledby": "op-h" });
  sec.append(el("div", { class: "row" }, el("h3", { id: "op-h" }, "Operation " + op.action + " · " + op.id), badge(op.state, { succeeded: "ok", failed: "bad", blocked: "warn", cancelled: "" }[op.state] || ""),
    op.current_step ? el("span", { class: "muted" }, "step: " + op.current_step) : null,
    el("button", { type: "button", onclick: () => { state.openOp = null; panel.replaceChildren(); } }, "Close")));
  if (op.error) sec.append(status(op.error.reason, op.state === "blocked" ? "warn" : "bad"));
  if (op.error && op.error.code === "needs_official_url") sec.append(el("p", {}, "Request official URL: reply below with the app's official https address, or start a new request with it."));
  // Conversation.
  const conv = el("details", { open: true }, el("summary", {}, "Installer conversation (" + v.messages.length + ")"));
  for (const msg of v.messages) conv.append(el("div", { class: "msg " + msg.role }, el("div", { class: "who" }, msg.role + " · " + msg.at), el("pre", {}, msg.body)));
  sec.append(conv);
  if (v.sources && v.sources.length) sec.append(el("details", {}, el("summary", {}, "Evidence sources"), el("ul", {}, v.sources.map(s => el("li", {}, s.canonical_url + " (" + s.status + ", " + s.retrieved_at + ", " + bytes(s.bytes) + ")")))));
  const acts = v.permitted_actions || [];
  if (v.effects && v.effects.length) {
    const t = el("table", {}, el("tr", {}, el("th", {}, "#"), el("th", {}, "Resource"), el("th", {}, "Effect"), el("th", {}, "Outcome"), el("th", {}, "Detail")));
    for (const e of v.effects) t.append(el("tr", {}, el("td", {}, e.seq), el("td", {}, e.kind + " " + e.name), el("td", {}, e.effect), el("td", {}, e.state), el("td", {}, e.detail || "")));
    sec.append(el("details", { open: true }, el("summary", {}, "Resource journal"), el("div", { class: "table-wrap" }, t)));
  }
  if (op.recovery && op.recovery.measurement_source) {
    const r = op.recovery;
    sec.append(el("p", { class: "muted" }, "Logical bytes removed: " + bytes(r.logical_bytes_removed) + ((r.logical_unknown || []).length ? " plus unknown (" + r.logical_unknown.join(", ") + ")" : "") +
      " · measured storage reclaimed: " + (r.measured_reclaimed_bytes === null || r.measured_reclaimed_bytes === undefined ? "unknown" : bytes(r.measured_reclaimed_bytes)) + " (" + r.measurement_source + ")"));
  }
  if (v.proposal && (op.state === "awaiting_approval" || op.approved_revision)) sec.append(approvalView(op, v));
  if (acts.includes("message")) {
    const t = el("textarea", { "aria-label": "Message to the installer" });
    const rev = el("input", { type: "checkbox" });
    const send = el("button", { type: "button" }, "Send");
    send.addEventListener("click", async () => { await act(sec, () => api("POST", "/operations/" + id + "/messages", { body: t.value, revise: rev.checked }), "Sent."); showOperation(id); });
    sec.append(el("h3", {}, "Message the installer"), t, el("label", { class: "check" }, rev, "This changes what I want (invalidates any approval and asks for a revised plan)"), send);
  }
  if (acts.includes("observe") && v.report) {
    sec.append(el("h3", {}, "Your observation is needed"));
    for (const c of v.report.checks.filter(c => c.outcome === "untested")) {
      const note = el("input", { type: "text", "aria-label": "What you observed" });
      sec.append(el("div", { class: "row" }, el("span", {}, c.check_id + ": " + c.expected), note,
        el("button", { type: "button", onclick: () => act(sec, () => api("POST", "/operations/" + id + "/observe", { check_id: c.check_id, outcome: "pass", note: note.value }), "Recorded.").then(() => showOperation(id)) }, "It worked"),
        el("button", { type: "button", class: "danger", onclick: () => act(sec, () => api("POST", "/operations/" + id + "/observe", { check_id: c.check_id, outcome: "fail", note: note.value }), "Recorded.").then(() => showOperation(id)) }, "It did not work")));
    }
  }
  if (v.steps && v.steps.length) {
    const t = el("table", {}, el("tr", {}, el("th", {}, "Step"), el("th", {}, "Action"), el("th", {}, "State"), el("th", {}, "Detail")));
    for (const s of v.steps) t.append(el("tr", {}, el("td", {}, s.id), el("td", {}, s.action), el("td", {}, s.state), el("td", {}, (s.error || "") + (s.output ? " " + s.output.slice(0, 300) : "") + (s.truncated ? " [truncated]" : ""))));
    sec.append(el("details", { open: op.state === "applying" || op.state === "verifying" }, el("summary", {}, "Progress"), el("div", { class: "table-wrap" }, t)));
  }
  if (v.report) sec.append(el("details", {}, el("summary", {}, "Verification report: " + v.report.result), el("pre", {}, JSON.stringify(v.report, null, 2))));
  if (v.installer_charges && v.installer_charges.length) sec.append(el("p", { class: "muted" }, "Installer charges (separate from the app's billing): " + v.installer_charges.map(c => c.amount_micros === null ? "unknown (" + c.basis + ")" : micros(c.amount_micros, c.currency)).join(", ")));
  const bar = el("div", { class: "row" });
  const actionMap = { cancel: ["Cancel", "cancel", "danger"], reject: ["Reject plan", "reject", "danger"], resume: ["Resume", "resume"], cleanup: ["Clean up", "cleanup", "danger"], retry: ["Retry", "retry"] };
  for (const a of acts) {
    if (!actionMap[a]) continue;
    const [label, path, kind] = actionMap[a];
    bar.append(el("button", { type: "button", class: kind || "", onclick: async () => {
      await act(sec, () => api("POST", "/operations/" + id + "/" + path, undefined, a === "retry" ? { "Idempotency-Key": idem() } : undefined), label + " requested.");
      setTimeout(() => showOperation(id), 300);
    } }, label));
  }
  sec.append(bar);
  panel.replaceChildren(sec);
  if (["researching", "applying", "verifying"].includes(op.state) && op.current_step !== "awaiting_owner" && op.current_step !== "awaiting_owner_observation") {
    if (state.poll) clearTimeout(state.poll);
    state.poll = setTimeout(() => { if (state.openOp === id && state.page === "apps") showOperation(id); }, v.poll_interval_ms || 1000);
  }
}

function approvalView(op, v) {
  const p = v.proposal;
  const box = el("div", { class: "card" }, el("h3", {}, "Plan revision " + p.revision + (op.state === "awaiting_approval" ? " — awaiting your approval" : "")));
  const req = op.request || {};
  const route = state.routes.find(r => r.id === op.installer_route_id);
  box.append(el("dl", {},
    el("dt", {}, "Installer route"), el("dd", {}, route ? route.label + " — " + route.billing_basis : op.installer_route_id),
    el("dt", {}, "App route"), el("dd", {}, (req.app_route_policy && req.app_route_policy.route_id) || "none (no credentials)"),
    el("dt", {}, "Estimated costs"), el("dd", {}, "App: " + micros(p.estimates.app_cost_micros, p.estimates.currency) + " · Installer: " + micros(p.estimates.installer_cost_micros, p.estimates.currency) + " · Spend allowance: " + micros(p.limits.spend_max_micros, p.limits.currency)),
    el("dt", {}, "Download / installed size"), el("dd", {}, bytes(p.estimates.download_bytes) + " / " + bytes(p.estimates.installed_bytes) + " · writable " + bytes(p.estimates.writable_bytes) + " · measured free space " + bytes(v.free_bytes && v.free_bytes.guest_free_bytes)),
    el("dt", {}, "Enforced limits"), el("dd", {}, "memory " + bytes(p.limits.memory_max_bytes) + ", CPU " + (p.limits.cpu_max_millis === null ? "unlimited" : p.limits.cpu_max_millis / 1000 + " cores") + ", duration " + (p.limits.duration_max_seconds === null ? "none" : p.limits.duration_max_seconds + " s") + ", download ceiling " + (p.limits.download_max_bytes === null ? "none requested" : bytes(p.limits.download_max_bytes))),
    el("dt", {}, "Images"), el("dd", {}, p.resolved_artifacts.map(a => a.source + "@" + (a.digest || a.commit)).join("; ")),
    el("dt", {}, "Retained data"), el("dd", {}, p.retention.persistent_data.map(d => d.volume + " (" + d.purpose + ")").join("; ") || "none")));
  const gt = el("table", {}, el("tr", {}, el("th", {}, "Grant"), el("th", {}, "Resource"), el("th", {}, "Access"), el("th", {}, "Destination"), el("th", {}, "Lifetime")));
  for (const g of p.grants) {
    const r = state.resources.find(x => x.id === g.resource_id);
    gt.append(el("tr", {}, el("td", {}, g.id), el("td", {}, r ? r.label + " [" + r.kind + ", " + r.sensitivity + "]" : g.resource_id), el("td", {}, g.mode), el("td", {}, g.destination || ""), el("td", {}, g.scope)));
  }
  box.append(el("h3", {}, "Folders, network and devices"), el("div", { class: "table-wrap" }, gt));
  box.append(el("h3", {}, "Test plan"), el("ul", {}, p.checks.map(c => el("li", {}, (c.mandatory ? "[mandatory] " : "") + c.feature + ": " + c.fixture + " → " + c.expected))));
  box.append(el("details", {}, el("summary", {}, "Evidence"), el("ul", {}, p.evidence.map(e => el("li", {}, e.claim + " — " + e.url)))));
  if (op.state !== "awaiting_approval") return box;
  let ack = null;
  if (v.unknowns && v.unknowns.length) {
    ack = el("input", { type: "checkbox" });
    box.append(status("Unknown: " + v.unknowns.join("; "), "warn"), el("label", { class: "check" }, ack, "I accept these disclosed unknowns"));
  }
  const ap = el("button", { type: "button", class: "primary" }, "Approve revision " + p.revision);
  ap.addEventListener("click", async () => {
    await act(box, () => api("POST", "/operations/" + op.id + "/approve", { revision: op.revision, digest: op.digest, acknowledge_unknowns: ack ? ack.checked : false }), "Approved; applying.");
    showOperation(op.id);
  });
  box.append(el("div", { class: "row" }, ap, el("span", { class: "muted" }, "Digest " + op.digest)));
  return box;
}

// ---------- request form (Discover and app actions) ----------
async function requestForm(container, opts) {
  opts = opts || {};
  const [routes, res] = await Promise.all([api("GET", "/routes"), api("GET", "/resources")]);
  state.routes = routes; state.resources = res;
  const form = el("form", { class: "card" });
  const name = el("input", { type: "text", value: opts.name || "" });
  const url = el("input", { type: "url", value: opts.url || "", placeholder: "https://" });
  const goal = el("textarea", {}, opts.action && opts.action !== "install" ? opts.action + " " + (opts.app ? opts.app.name : "") : "");
  const instRoute = el("select", {}, routes.filter(r => r.enabled).map(r => el("option", { value: r.id }, r.label + " · " + r.model + " · " + r.billing_basis)));
  const appRoute = el("select", {}, el("option", { value: "" }, "None (no credentials)"), routes.filter(r => r.enabled).map(r => el("option", { value: r.id }, r.label)));
  const resBoxes = res.filter(r => ["folder", "model", "device", "endpoint"].includes(r.kind)).map(r => {
    const cb = el("input", { type: "checkbox", value: r.id });
    return el("label", { class: "check" }, cb, r.label + " [" + r.kind + ", " + r.sensitivity + "]");
  });
  const priv = el("input", { type: "checkbox" });
  const feature = el("input", { type: "text", value: "main feature" });
  const kind = el("select", {}, ["http", "cli", "interactive"].map(k => el("option", { value: k }, k)));
  const fixture = el("input", { type: "text", placeholder: "e.g. GET / or a prompt" });
  const expected = el("input", { type: "text", placeholder: "e.g. HTTP 200 containing the app name" });
  const mem = el("input", { type: "number", min: "0", placeholder: "MiB (optional)" });
  const cpu = el("input", { type: "number", min: "0.1", step: "0.1", placeholder: "cores (optional)" });
  const dur = el("input", { type: "number", min: "60", value: "1800" });
  const dl = el("input", { type: "number", min: "0", placeholder: "MB (optional, enforced or refused)" });
  const spend = el("input", { type: "number", min: "0", step: "0.01", value: "0" });
  const install = !opts.action || opts.action === "install";
  form.append(el("h3", {}, install ? "Assess and install" : opts.action + " " + opts.app.name));
  if (install) form.append(field("Name", name), field("Official URL", url, "Without a URL ATL uses an exact catalogue match or, if enabled, the web-search route; otherwise it asks you for the official URL."));
  form.append(field("What do you want to do with it?", goal), field("Installer model route", instRoute, routes.some(r => r.enabled) ? "The route stays fixed for this operation and never falls back." : "No enabled route: set one up in Settings."),
    field("App's model route", appRoute, "Only the selected credential is injected, if the plan requests it."),
    el("fieldset", {}, el("legend", {}, "Resources you offer the app"), resBoxes.length ? resBoxes : el("p", { class: "muted" }, "No named folders or models yet (Workspace).")),
    el("label", { class: "check" }, priv, "Private workload (no internet, no cloud credentials, local inference only; planned by the local private installer)"),
    el("p", { class: "muted" }, PRIVACY + " Private planning needs an eligible local model endpoint (Settings → Private installer)."),
    el("fieldset", {}, el("legend", {}, "Functional check (required evidence)"), field("Feature", feature), field("Check kind", kind), field("Input fixture", fixture), field("Expected observable result", expected)),
    el("details", {}, el("summary", {}, "Limits"), field("Memory ceiling (MiB)", mem), field("CPU ceiling (cores)", cpu, "Enforced by the container engine."), field("Operation duration (seconds)", dur), field("Download ceiling (MB)", dl),
      el("p", { class: "muted" }, "A hard writable-storage ceiling is not offered: this engine cannot enforce one on app volumes, so estimates are shown instead."),
      field("Spend allowance (USD)", spend, "Zero blocks pay-per-use routes. A pay-per-use key is usable only if its provider-enforced remaining cap is no larger than this allowance.")));
  const submit = el("button", { type: "submit", class: "primary" }, install ? "Start assessment" : "Ask the installer");
  form.append(submit);
  form.addEventListener("submit", async ev => {
    ev.preventDefault();
    if (!fixture.value || !expected.value) { form.append(status("Describe the input fixture and expected result.", "bad")); return; }
    const body = { action: opts.action || "install", goal: goal.value || "install and try it", installer_route_id: instRoute.value,
      app_route_policy: { route_id: appRoute.value || null, require_known_billing: true },
      resource_ids: resBoxes.map(l => l.querySelector("input")).filter(c => c.checked).map(c => c.value),
      checks: [{ id: "c1", feature: feature.value, mandatory: true, kind: kind.value, fixture: fixture.value, expected: expected.value, http: null, cli: null }],
      limits: { memory_max_bytes: mem.value ? Number(mem.value) * 1048576 : null, cpu_max_millis: cpu.value ? Math.round(Number(cpu.value) * 1000) : null, duration_max_seconds: Number(dur.value) || 1800,
        download_max_bytes: dl.value ? Number(dl.value) * 1e6 : null, writable_max_bytes: null, spend_max_micros: Math.round((Number(spend.value) || 0) * 1e6), currency: "USD" },
      private: priv.checked };
    if (install) { body.name = name.value; body.official_url = url.value; } else { body.app_id = opts.app.id; }
    const r = await act(form, () => api("POST", "/operations", body, { "Idempotency-Key": form.dataset.key || (form.dataset.key = idem()) }), "Request accepted.");
    if (r) { state.openOp = r.operation_id; go("apps"); }
  });
  container.append(form);
  name.focus();
}

// ---------- Discover ----------
async function pageDiscover() {
  const m = main();
  const q = el("input", { type: "search", "aria-label": "Search suggestions", placeholder: "Search suggestions" });
  const results = el("div", { class: "grid" });
  const formSlot = el("div");
  m.replaceChildren(el("h2", {}, "Discover"), el("p", { class: "muted" }, "Suggestions are a starting point; any app can be assessed by name or URL."),
    el("div", { class: "row" }, q, el("button", { type: "button", onclick: () => { formSlot.replaceChildren(); requestForm(formSlot, {}); } }, "Assess any app")), formSlot, results, registerForm());
  async function search() {
    const r = await api("GET", "/catalogue?q=" + encodeURIComponent(q.value));
    results.replaceChildren(...r.entries.map(e => el("div", { class: "card" }, el("h3", {}, e.name), el("div", { class: "muted" }, e.category), el("p", {}, e.description),
      el("div", { class: "muted" }, "Use cases: " + e.use_cases.join(", ")), el("div", { class: "muted" }, e.official_url + (e.link_verified ? "" : " (link not yet verified)")),
      el("button", { type: "button", onclick: () => { formSlot.replaceChildren(); requestForm(formSlot, { name: e.name, url: e.official_url }); window.scrollTo(0, 0); } }, "Assess"))));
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
  m.replaceChildren(el("h2", {}, "Workspace"), status("Loading…"));
  let w;
  try { w = await api("GET", "/workspace"); } catch (e) { m.replaceChildren(status(e.message, "bad")); return; }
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
  m.replaceChildren(el("h2", {}, "Workspace"), await researchCard(),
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
  c.append(status(PRIVACY + " " + st.notice, "warn"),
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
    list.replaceChildren(el("h3", {}, "Awaiting your review (" + pend.length + ")"), pend.length ? el("div", {}, ...pv, approve) : el("p", { class: "muted" }, "Nothing to review."),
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
    if (fs) files.replaceChildren(...fs.map(f => el("label", { class: "check" }, el("input", { type: "checkbox", value: f.path }), f.path + " (" + bytes(f.bytes) + ")")));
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
  const m = main();
  let routes, s;
  try { [routes, s] = await Promise.all([api("GET", "/routes"), api("GET", "/settings")]); } catch (e) { m.replaceChildren(status(e.message, "bad")); return; }
  m.replaceChildren(el("h2", {}, "Settings"), el("h3", {}, "Model routes"),
    el("p", { class: "muted" }, "Installer and app routes are configured separately. Nothing falls back to another route. Disabling a route blocks model work at once; local Stop and Remove keep working."),
    ...routes.map(routeCard), await newRoute(), await privateSetupCard(), policyCard(s), await evidenceCard(routes));
}

function routeCard(r) {
  const c = el("section", { class: "card", "data-key": r.id });
  c.append(el("div", { class: "row" }, el("h3", {}, r.label), badge(r.kind), badge(r.enabled ? "enabled" : "disabled", r.enabled ? "ok" : ""), badge(r.connection, r.connection === "verified" ? "ok" : "warn"), r.experimental ? badge("experimental", "warn") : null),
    el("div", {}, "Model " + r.model + (r.endpoint ? " · endpoint " + r.endpoint : "")), el("div", { class: "muted" }, "Billing: " + r.billing_basis),
    el("div", { class: "muted" }, "Approved consumers: " + (r.consumers.length ? r.consumers.join(", ") : "none")));
  if (r.cap) c.append(el("div", {}, "Provider cap: " + micros(r.cap.limit_micros, r.cap.currency) + " · remaining " + (r.cap.remaining_micros === null ? "unknown" : micros(r.cap.remaining_micros, r.cap.currency)) + " · quota " + r.quota_state));
  const row = el("div", { class: "row" });
  const call = (path, msg, body) => act(c, () => api("POST", "/routes/" + r.id + path, body), msg).then(x => { if (x) setTimeout(pageSettings, 400); return x; });
  if (r.kind === "openrouter") {
    const k = el("input", { type: "password", "aria-label": "OpenRouter key", autocomplete: "off" });
    row.append(k, el("button", { type: "button", onclick: () => call("/key", "Key stored; cap verified.", { key: k.value }) }, "Store key and verify cap"));
  }
  if (r.kind === "chatgpt_subscription" || r.kind === "claude_subscription") {
    row.append(el("button", { type: "button", onclick: async () => {
      const x = await act(c, () => api("POST", "/routes/" + r.id + "/sign-in"), "Follow the sign-in instructions below on the provider's page.");
      if (x) c.append(el("pre", {}, x.output));
    } }, "Sign in with provider"), el("button", { type: "button", onclick: () => call("/sign-out", "Signed out locally.") }, "Sign out"));
  }
  const cons = el("select", { "aria-label": "Consumer" }, ["installer", "personal"].map(x => el("option", { value: x }, x)));
  row.append(cons, el("button", { type: "button", onclick: () => call("/consumers", "Consumer approved.", { consumer: cons.value, approve: true }) }, "Approve consumer"));
  row.append(el("button", { type: "button", onclick: () => call("/check", "Connection checked.") }, "Check connection"));
  row.append(r.enabled ? el("button", { type: "button", class: "danger", onclick: () => call("/disable", "Route disabled.") }, "Disable")
    : el("button", { type: "button", class: "primary", onclick: () => call("/enable", "Route enabled.") }, "Enable"));
  c.append(row);
  if (r.evidence.length) c.append(el("details", {}, el("summary", {}, "Evidence"), el("ul", {}, r.evidence.slice(-10).reverse().map(e => el("li", {}, e.at + " " + e.kind + ": " + e.result + " " + e.detail)))));
  return c;
}

// Local routes pick an API endpoint that ATL registered for a verified,
// managed app; the URL uses that runtime's unique network alias.
async function newRoute() {
  const c = el("section", { class: "card" }, el("h3", {}, "Add a route"));
  const kind = el("select", {}, [["chatgpt_subscription", "ChatGPT subscription"], ["claude_subscription", "Claude subscription (experimental)"], ["local", "Local model"], ["openrouter", "OpenRouter (capped key)"]].map(([v, t]) => el("option", { value: v }, t)));
  const label = el("input", { type: "text" }), model = el("input", { type: "text", placeholder: "model id" });
  const eps = await api("GET", "/resources?kind=endpoint").catch(() => []);
  const ep = el("select", {}, el("option", { value: "" }, eps.length ? "(choose an endpoint)" : "(no verified API endpoint yet: install a local model server first)"),
    eps.map(r => el("option", { value: "http://" + r.location + "/v1" }, r.label + (r.sensitivity === "private" ? " · private" : "") + " · http://" + r.location + "/v1")));
  const epField = field("Local endpoint (verified API of an ATL-managed app)", ep);
  const sync = () => { epField.hidden = kind.value !== "local"; };
  kind.addEventListener("change", sync); sync();
  c.append(field("Route", kind), field("Label", label), field("Model", model), epField,
    el("button", { type: "button", class: "primary", onclick: async () => { if (await act(c, () => api("POST", "/routes", { kind: kind.value, label: label.value || kind.value, model: model.value, endpoint: kind.value === "local" ? ep.value : "" }), "Route added (disabled).")) pageSettings(); } }, "Add route"));
  return c;
}

// Private installer and display setup (amendment §3–§4).
async function privateSetupCard() {
  const c = el("section", { class: "card" }, el("h3", {}, "Private installer and display"),
    el("p", {}, PRIVACY), el("p", { class: "muted" }, "Private planning runs only on the local private installer against an ATL-managed local model endpoint. Install a local model service through the ordinary install (public inputs only), then make it the private endpoint here; then add a Local route to it and use that route for private requests."));
  const apps = (await api("GET", "/apps").catch(() => [])).filter(a => a.management_kind === "managed" && a.interface_kind === "api" && ["ready", "stopped"].includes(a.state));
  const sel = el("select", {}, el("option", { value: "" }, apps.length ? "(choose an installed API service)" : "(no installed API service)"), apps.map(a => el("option", { value: a.id }, a.name + (a.private ? " · private" : ""))));
  const mk = el("button", { type: "button" }, "Make private endpoint…");
  mk.addEventListener("click", async () => {
    if (!sel.value) return;
    const p = await act(c, () => api("POST", "/apps/" + sel.value + "/lifecycle/preview", { action: "make_private" }), "Review the reconfiguration.");
    if (!p) return;
    const z = p.privatize;
    dialog("Make " + z.name + " the private endpoint?", [el("p", {}, p.note),
      el("dl", {}, el("dt", {}, "Endpoint"), el("dd", {}, z.endpoint || "none"),
        el("dt", {}, "Revoked grants"), el("dd", {}, z.revoke_grants.map(g => g.resource_id + (g.destination ? " " + g.destination : "")).join("; ") || "none"),
        el("dt", {}, "Consumers losing access"), el("dd", {}, z.revoke_consumers.join(", ") || "none"),
        el("dt", {}, "State"), el("dd", {}, z.fresh_state ? "Fresh private state (earlier state was cloud-capable; it is kept untouched: " + z.retained_old_state.join(", ") + ")" : "Existing state reused")),
      z.blocked.length ? status("Blocked: " + z.blocked.join("; "), "bad") : null],
      z.blocked.length ? [] : [{ label: "Approve and reconfigure", kind: "primary", run: () => act(c, () => api("POST", "/lifecycle/previews/" + p.id + "/confirm", { digest: p.digest }, { "Idempotency-Key": idem() }), "Reconfiguring; check My apps.") }]);
  });
  const disp = await api("GET", "/display").catch(() => null);
  const dbox = el("div");
  const st = disp && disp.status;
  dbox.append(el("h3", {}, "Isolated display browser"), st && st.installed ? status("Installed: " + st.image, "ok") : status("Not installed: private web apps cannot be opened until it is set up.", "warn"));
  const plan = el("button", { type: "button" }, "Prepare display browser download");
  plan.addEventListener("click", async () => {
    const p = await act(dbox, () => api("POST", "/display/plan"), "Review the download.");
    if (!p) return;
    const ack = p.lock_qualified ? null : el("input", { type: "checkbox" });
    dbox.append(el("dl", {}, el("dt", {}, "Image"), el("dd", {}, p.reference + "@" + p.digest), el("dt", {}, "Size"), el("dd", {}, bytes(p.download_bytes)),
      el("dt", {}, "Source"), el("dd", {}, p.source), el("dt", {}, "Permissions"), el("dd", {}, p.permissions)),
      p.lock_qualified ? null : status(p.lock_note, "warn"), ack ? el("label", { class: "check" }, ack, "I understand this display browser is not yet qualified") : null,
      el("button", { type: "button", class: "primary", onclick: () => act(dbox, () => api("POST", "/display/approve", { digest: p.digest, acknowledge_unqualified: ack ? ack.checked : false }), "Display browser installed.") }, "Approve download"));
  });
  dbox.append(plan);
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
    out.replaceChildren(el("div", { class: "table-wrap" }, el("table", {}, el("tr", {}, el("th", {}, "Check"), el("th", {}, "Outcome"), el("th", {}, "Observed")),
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
