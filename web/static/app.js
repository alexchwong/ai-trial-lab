// AI Trial Lab management UI. Plain JavaScript; all text is inserted as
// text nodes (never as HTML). Works with the master agent stopped, offline,
// and before any provider is connected.
"use strict";

let CSRF = "";
const main = document.getElementById("main");

// ---------- helpers ----------
function h(tag, attrs, ...kids) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k.startsWith("on") && typeof v === "function") el.addEventListener(k.slice(2), v);
    else if (k === "class") el.className = v;
    else if (k === "style") continue; // CSP: no inline styles
    else el.setAttribute(k, v === true ? "" : String(v));
  }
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
function when(s) { if (!s) return "—"; try { return new Date(s).toLocaleString(); } catch { return s; } }
function toast(msg) {
  const t = document.getElementById("toast"); t.textContent = msg; t.classList.remove("hidden");
  clearTimeout(toast._t); toast._t = setTimeout(() => t.classList.add("hidden"), 5000);
}
function badge(text, kind) { return h("span", { class: "badge " + (kind || "") }, text); }
function stateBadge(s) {
  const map = { compatible: "ok", partially_compatible: "warn", untested_unknown: "", incompatible: "bad",
    ready: "ok", failed: "bad", installing: "warn", stopped: "", succeeded: "ok", running: "warn", interrupted: "bad",
    pass: "ok", fail: "bad", skipped: "", connected: "ok", eligible: "", expired: "warn", blocked_by_policy: "bad", unknown: "" };
  return badge(String(s).replace(/_/g, " "), map[s] || "");
}
function idem() { return (crypto.randomUUID && crypto.randomUUID()) || String(Date.now()) + Math.random(); }

async function api(method, path, body) {
  const opt = { method, headers: { "Accept": "application/json" }, credentials: "same-origin" };
  if (method !== "GET") { opt.headers["Content-Type"] = "application/json"; opt.headers["X-CSRF-Token"] = CSRF; opt.body = JSON.stringify(body || {}); }
  const r = await fetch("/api/v1" + path, opt);
  const t = await r.text();
  let j = null; try { j = t ? JSON.parse(t) : null; } catch { j = { error: t }; }
  if (!r.ok) throw new Error((j && j.error) || r.statusText);
  return j === null ? [] : j;
}
function guard(fn) {
  return async (...a) => { try { await fn(...a); } catch (e) { toast(e.message); } };
}
function modal(...content) {
  const m = document.getElementById("modal");
  clear(document.getElementById("modal-body")).append(...content);
  m.classList.remove("hidden");
}
function closeModal() { document.getElementById("modal").classList.add("hidden"); }
document.getElementById("modal-close").addEventListener("click", closeModal);

// ---------- top widget ----------
async function refreshWidget() {
  const w = clear(document.getElementById("widget"));
  try {
    const [routes, quota] = await Promise.all([api("GET", "/routes"), api("GET", "/quota")]);
    const enabled = routes.routes.filter(r => r.enabled).map(r => r.kind.replace(/_/g, " "));
    w.append(h("span", {}, "Routes: ", h("b", {}, enabled.join(", ") || "none")));
    for (const q of quota.routes) {
      if (q.kind !== "openrouter") continue;
      const rd = q.reading;
      const txt = rd === "unavailable" || !rd ? "unavailable" : ("$" + (rd.remaining_usd ?? 0).toFixed(2) + " of $" + (rd.limit_usd ?? 0).toFixed(2) + " left");
      w.append(h("span", {}, "OpenRouter (" + q.app + "): ", h("b", {}, txt), q.last_updated ? " · " + when(q.last_updated) : ""));
    }
  } catch (e) { w.append(h("span", {}, "status unavailable")); }
}

// ---------- pages ----------
const pages = {
  async home() {
    const st = await api("GET", "/status");
    const e = st.engine || {};
    const apps = await api("GET", "/apps");
    main.append(h("h1", {}, "Home"));
    const eng = h("div", { class: "card" }, h("h3", {}, "Container engine"),
      e.reachable ? h("div", {}, stateBadge(e.local ? "ready" : "failed"), " Docker ", e.server_version, " · Compose ", e.compose_version || "missing",
        " · mount check ", e.mount_check, e.private_capable ? "" : " · Private blocked on this engine version") :
        h("div", { class: "notice bad" }, "No working container engine. ", (e.problems || []).join(" ")),
      h("div", { class: "row" }, h("button", { class: "secondary", onclick: guard(async () => { await api("POST", "/engine/probe"); render(); }) }, "Check again")));
    const cap = st.capacity || {};
    const hostCard = h("div", { class: "card" }, h("h3", {}, "This computer"),
      h("div", { class: "kv" },
        h("div", {}, "Platform"), h("div", {}, st.host.os + "/" + st.host.arch + (st.host.wsl ? " (lab runs in WSL)" : "")),
        h("div", {}, "CPU"), h("div", {}, (st.host.cpu_model || "unknown") + " · " + st.host.cpus + " threads"),
        h("div", {}, "Memory"), h("div", {}, st.host.ram_mib ? bytes(st.host.ram_mib * 1048576) : "unknown"),
        h("div", {}, "GPU"), h("div", {}, st.host.gpu),
        h("div", {}, "Lab free space"), h("div", {}, bytes(cap.guest_free_bytes)),
        cap.host_free_bytes ? [h("div", {}, "Windows drive free"), h("div", {}, bytes(cap.host_free_bytes))] : null),
      cap.host_note ? h("p", { class: "small muted" }, cap.host_note) : null);
    const appsCard = h("div", { class: "card" }, h("h3", {}, "Your apps"),
      apps.length ? h("ul", { class: "tight" }, apps.map(a => h("li", {}, a.name, " ", badge(a.profile), " ", stateBadge(a.state)))) :
        h("p", { class: "muted" }, "Nothing installed yet. Ask the master agent, or go to Apps."));
    main.append(h("div", { class: "grid" }, eng, hostCard, appsCard),
      h("div", { class: "notice info small" }, st.threat_model),
      st.advisory_feed_error ? h("div", { class: "notice" }, "Security advisories: ", st.advisory_feed_error) : null);
  },

  async apps() {
    main.append(h("h1", {}, "Apps"));
    const installed = await api("GET", "/apps");
    main.append(h("h2", {}, "Installed"));
    if (!installed.length) main.append(h("p", { class: "muted" }, "No apps installed."));
    for (const a of installed) main.append(appCard(a));
    main.append(h("h2", {}, "Assess an app by URL"),
      h("p", { class: "lead small" }, "Official project website, public GitHub repository, vendor release, or registry image. The starter list below is a convenience, not an allowlist."));
    const url = h("input", { type: "url", placeholder: "https://github.com/owner/project or ghcr.io/owner/image:tag" });
    main.append(h("div", { class: "row" }, url, h("button", { onclick: guard(async () => showAssessment(await api("POST", "/assess", { url: url.value }))) }, "Assess")));
    main.append(h("h2", {}, "Catalogue"));
    const q = h("input", { type: "text", placeholder: "Search" });
    const list = h("div", { class: "grid" });
    const load = guard(async () => {
      const rs = await api("GET", "/recipes" + (q.value ? "?q=" + encodeURIComponent(q.value) : ""));
      clear(list).append(...rs.map(recipeCard));
    });
    q.addEventListener("input", load);
    main.append(q, list); await load();
  },

  async folders() {
    main.append(h("h1", {}, "Folders & storage"));
    const fs = await api("GET", "/folders");
    main.append(h("h2", {}, "Folders"));
    const t = h("table", {}, h("tr", {}, h("th", {}, "Folder"), h("th", {}, "Zone"), h("th", {}, ""), h("th", {}, "")));
    for (const f of fs) {
      t.append(h("tr", {}, h("td", {}, f.label), h("td", {}, badge(f.zone, f.zone === "private" ? "warn" : "")),
        h("td", {}, h("button", { class: "secondary", onclick: guard(() => api("POST", "/folders/" + f.id + "/open")) }, "Open folder")),
        h("td", {}, h("button", { class: "secondary", onclick: guard(() => sendFiles(f, fs)) }, "Send to app…"))));
    }
    main.append(h("div", { class: "card" }, t));
    main.append(h("h2", {}, "Who can access what"));
    const mx = await api("GET", "/folders/matrix");
    const mt = h("table", { class: "matrix" }, h("tr", {}, h("th", {}, "Folder"), mx.instances.map(i => h("th", {}, i.app_id, " ", badge(i.profile), i.running ? "" : " (stopped)"))));
    for (const f of mx.folders) {
      mt.append(h("tr", {}, h("td", {}, f.label), mx.instances.map(i => {
        const c = (mx.cells[f.id] || {})[i.app_id] || { state: "none" };
        return h("td", { class: "cell-" + c.state, title: (c.detail || []).join("\n") }, c.state.replace(/_/g, " "), c.live ? "" : "*");
      })));
    }
    main.append(h("div", { class: "card" }, mx.instances.length ? mt : h("p", { class: "muted" }, "No app instances."),
      h("p", { class: "small muted" }, "* last applied configuration (app stopped), not live access. Hover a cell for mount details."),
      (mx.warnings || []).map(w => h("div", { class: "notice" }, w))));
    main.append(h("h2", {}, "Storage"));
    const card = h("div", { class: "card" }, h("p", { class: "muted" }, "Measuring…"));
    main.append(card);
    const s = await api("GET", "/storage");
    clear(card).append(
      h("div", { class: "kv" }, h("div", {}, "Lab free"), h("div", {}, bytes(s.capacity.guest_free_bytes) + " of " + bytes(s.capacity.guest_total_bytes)),
        s.capacity.host_free_bytes ? [h("div", {}, "Windows drive free"), h("div", {}, bytes(s.capacity.host_free_bytes))] : null),
      s.capacity.host_note ? h("p", { class: "small muted" }, s.capacity.host_note) : null,
      h("h3", {}, "Images"), s.images ? h("table", {}, h("tr", {}, h("th", {}, "Image"), h("th", {}, "Total"), h("th", {}, "Shared"), h("th", {}, "Unique")),
        s.images.map(i => h("tr", {}, h("td", { class: "mono" }, i.repository + ":" + i.tag), h("td", {}, bytes(i.size)), h("td", {}, bytes(i.shared_size)), h("td", {}, bytes(i.unique_size))))) :
        h("p", { class: "muted" }, s.images_error || "unavailable"),
      h("h3", {}, "Folders (deduplicated)"),
      h("table", {}, h("tr", {}, h("th", {}, "Folder"), h("th", {}, "Files"), h("th", {}, "Logical"), h("th", {}, "On disk"), h("th", {}, "Measured")),
        s.folders.map(f => h("tr", {}, h("td", {}, f.folder), h("td", {}, f.scan.files + (f.scan.truncated ? "+" : "")), h("td", {}, bytes(f.scan.logical_bytes)), h("td", {}, bytes(f.scan.allocated_bytes)), h("td", {}, when(f.scan.measured_at))))),
      h("h3", {}, "Models"), (s.models || []).length ? h("ul", { class: "tight" }, s.models.map(m => h("li", {}, m.path.split("/").pop(), " · ", m.architecture, " ", m.quantisation, " · ", bytes(m.size_bytes), m.external ? " (your original, referenced read-only)" : ""))) : h("p", { class: "muted" }, "No models."));
  },

  async activity() {
    main.append(h("h1", {}, "Activity"));
    const ops = await api("GET", "/operations");
    main.append(h("h2", {}, "Operations"));
    const t = h("table", {}, h("tr", {}, h("th", {}, "When"), h("th", {}, "App"), h("th", {}, "Action"), h("th", {}, "State"), h("th", {}, "")));
    for (const o of ops) t.append(h("tr", {}, h("td", {}, when(o.created_at)), h("td", {}, o.app_id), h("td", {}, o.kind), h("td", {}, stateBadge(o.state), o.error ? h("div", { class: "small" }, o.error) : null),
      h("td", {}, h("button", { class: "secondary", onclick: () => watchOperation(o.id) }, "Details"))));
    main.append(h("div", { class: "card" }, t));
    const ev = await api("GET", "/activity");
    main.append(h("h2", {}, "Audit log"), h("div", { class: "card" }, h("table", {}, h("tr", {}, h("th", {}, "When"), h("th", {}, "Who"), h("th", {}, "What"), h("th", {}, "Subject")),
      ev.map(e => h("tr", {}, h("td", {}, when(e.at)), h("td", {}, e.actor), h("td", {}, e.action), h("td", { class: "mono" }, e.subject || ""))))));
  },

  async settings() {
    main.append(h("h1", {}, "Settings"));
    const rr = await api("GET", "/routes");
    main.append(h("h2", {}, "Providers"), h("p", { class: "lead small" }, rr.policy));
    const t = h("table", {}, h("tr", {}, h("th", {}, "Route"), h("th", {}, "State"), h("th", {}, "Billing"), h("th", {}, "")));
    for (const r of rr.routes) {
      const ack = r.experimental ? h("input", { type: "checkbox", id: "ack-" + r.id }) : null;
      t.append(h("tr", {}, h("td", {}, r.id, r.experimental ? [" ", badge("experimental", "warn")] : null, r.cap && r.cap.verified ? h("div", { class: "small" }, "Cap $" + r.cap.limit_usd + " (" + r.cap.reset + "), $" + r.cap.remaining_usd.toFixed(2) + " left") : null),
        h("td", {}, stateBadge(r.state), r.enabled ? badge("enabled", "ok") : badge("disabled")),
        h("td", { class: "small" }, r.billing_note),
        h("td", {}, ack ? h("label", {}, ack, " I understand billing is unverified") : null,
          h("button", { class: r.enabled ? "secondary" : "", onclick: guard(async () => {
            await api("POST", "/routes/" + encodeURIComponent(r.id) + "/enable", { enabled: !r.enabled, acknowledge_experimental: ack ? ack.checked : false, version: r.version });
            render();
          }) }, r.enabled ? "Disable" : "Enable"),
          r.kind === "openrouter" ? h("button", { class: "danger", onclick: guard(async () => { const x = await api("POST", "/routes/" + encodeURIComponent(r.id) + "/remove-key"); toast(x.revoke); render(); }) }, "Remove key") : null)));
    }
    main.append(h("div", { class: "card" }, t,
      h("p", { class: "small muted" }, "ChatGPT and Claude sign-in happen on the provider's own page, opened by each app. The lab never sees or copies your password or browser cookies.")));
    const app = h("input", { type: "text", placeholder: "app id, e.g. hermes-agent" });
    const key = h("input", { type: "password", placeholder: "sk-or-v1-…", autocomplete: "off" });
    main.append(h("h3", {}, "Add a capped OpenRouter key"), h("div", { class: "card" },
      h("p", { class: "small" }, "Create a dedicated key with a spending limit on ", h("a", { href: "https://openrouter.ai/settings/keys", target: "_blank", rel: "noopener noreferrer" }, "OpenRouter's key settings"),
        ". The lab reads the limit back with the key itself and refuses keys without one. Each paid app gets its own key."),
      h("label", {}, "App"), app, h("label", {}, "Key"), key,
      h("div", { class: "row" }, h("button", { onclick: guard(async () => {
        const x = await api("POST", "/routes/openrouter", { app_id: app.value.trim(), key: key.value }); key.value = "";
        toast("Cap verified: $" + x.cap.limit_usd + ". " + x.next); render();
      }) }, "Verify and save"))));

    main.append(h("h2", {}, "Private models"));
    const mp = h("input", { type: "text", placeholder: "/path/to/model.gguf" });
    const ms = await api("GET", "/models");
    main.append(h("div", { class: "card" },
      h("p", { class: "small" }, "Import an existing GGUF before downloading anything. Files on a Windows drive are copied into the lab (shown before copying); other originals are referenced read-only and never deleted."),
      h("div", { class: "row" }, mp, h("button", { onclick: guard(async () => { const m = await api("POST", "/models/import", { path: mp.value.trim() }); toast("Imported " + m.architecture + " " + m.quantisation + " (" + bytes(m.size_bytes) + ")"); render(); }) }, "Import")),
      ms.length ? h("table", {}, h("tr", {}, h("th", {}, "Model"), h("th", {}, "Arch / quant"), h("th", {}, "Size"), h("th", {}, "Used by"), h("th", {}, "")),
        ms.map(m => h("tr", {}, h("td", { class: "mono" }, m.path), h("td", {}, m.architecture + " " + m.quantisation), h("td", {}, bytes(m.size_bytes)), h("td", {}, (m.references || []).join(", ") || "—"),
          h("td", {}, h("button", { class: "danger", disabled: (m.references || []).length > 0, onclick: guard(async () => { await api("POST", "/models/" + encodeURIComponent(m.digest) + "/remove"); render(); }) }, m.external ? "Forget" : "Remove"))))) : null));

    main.append(h("h2", {}, "Checks and diagnostics"));
    const out = h("div", {});
    main.append(h("div", { class: "card" },
      h("div", { class: "row" },
        h("button", { onclick: guard(async () => { clear(out).append(h("p", { class: "muted" }, "Running checks…")); showChecks(out, await api("POST", "/checks/run")); }) }, "Run checks"),
        h("a", { class: "btn", href: "/api/v1/diagnostics", download: "ailab-diagnostics.json" }, "Download diagnostics")),
      h("p", { class: "small muted" }, "Diagnostics exclude prompts, file contents, keys, sign-in links and private paths."), out));
  },
};

function showChecks(el, rep) {
  const blob = new Blob([JSON.stringify(rep, null, 2)], { type: "application/json" });
  clear(el).append(h("p", {}, rep.passed + " passed · " + rep.failed + " failed · " + rep.skipped + " skipped · " + rep.platform + " · engine " + (rep.engine_version || "none")),
    h("table", {}, h("tr", {}, h("th", {}, "Check"), h("th", {}, "Result"), h("th", {}, "Detail"), h("th", {}, "ms")),
      rep.results.map(r => h("tr", {}, h("td", { class: "mono" }, r.id), h("td", {}, stateBadge(r.status)), h("td", { class: "small" }, r.detail || ""), h("td", {}, r.duration_ms)))),
    h("p", { class: "small muted" }, rep.note),
    h("a", { class: "btn", href: URL.createObjectURL(blob), download: "ailab-checks.json" }, "Download report"));
}

function appCard(a) {
  const act = (action, label, cls) => h("button", { class: cls || "secondary", onclick: guard(async () => {
    if (action === "delete-data") {
      const p = await api("POST", "/apps/" + a.id + "/delete-preview");
      if (!confirm("Delete app data volumes: " + (p.volumes.join(", ") || "none") + "\nKept: " + p.kept.join(", "))) return;
    }
    if (action === "remove" && !confirm("Remove " + a.name + "? Outputs and app data are kept.")) return;
    if (action === "open" && a.profile === "private") return openPrivate(a);
    if (action === "update-plan") return showPlan(await api("POST", "/apps/" + a.id + "/update-plan"));
    const x = await api("POST", "/apps/" + a.id + "/" + action);
    if (x && x.url) window.open(x.url, "_blank", "noopener");
    if (x && x.operation) watchOperation(x.operation);
    else render();
  }) }, label);
  return h("div", { class: "card" },
    h("div", { class: "row spread" }, h("div", {}, h("b", {}, a.name), " ", badge(a.profile, a.profile === "private" ? "warn" : ""), " ", stateBadge(a.state),
      Object.entries(a.verified || {}).filter(([, v]) => v).map(([k]) => badge("verified: " + k, "ok"))),
      h("div", { class: "row" }, a.ui_url ? act("open", "Open") : null,
        a.install_kind === "container" ? [act("start", "Start"), act("stop", "Stop"), act("update-plan", "Update…")] : null,
        act("remove", "Remove", "danger"), a.install_kind === "container" ? act("delete-data", "Delete data…", "danger") : null,
        act("disconnect", "Disconnect account"))),
    a.access_note ? h("div", { class: "notice small" }, a.access_note) : null,
    (a.advisories || []).map(v => h("div", { class: "notice bad small" }, v.id + " (" + v.severity + "): " + v.summary + " — fixed in " + v.fixed_in)));
}

async function openPrivate(a) {
  const x = await api("POST", "/private/" + a.id + "/open");
  // Hand over sign-in to the private relay with a form POST; the relay only
  // accepts it from this page's origin and sets a cookie on its own hostname.
  const f = h("form", { method: "POST", action: x.action, target: "_blank" },
    h("input", { type: "hidden", name: "token", value: x.token }), h("input", { type: "hidden", name: "next", value: x.next || "/" }));
  document.body.append(f); f.submit(); f.remove();
}

function recipeCard(r) {
  const c = r.compatibility;
  return h("div", { class: "card" },
    h("div", { class: "row spread" }, h("b", {}, r.name), stateBadge(c.overall)),
    h("p", { class: "small muted" }, r.summary || ""),
    h("ul", { class: "tight small" }, c.features.map(f => h("li", {}, f.label || f.feature, ": ", stateBadge(f.state), f.verified ? badge("verified", "ok") : null,
      (f.reasons || []).length ? h("div", { class: "muted" }, f.reasons.join("; ")) : null,
      (f.missing_evidence || []).length ? h("div", { class: "muted" }, "Unknown: " + f.missing_evidence.join(", ")) : null))),
    h("div", { class: "row" }, badge(r.install_kind.replace(/_/g, " ")), r.provenance && r.provenance.generated_by !== "curated" ? badge("generated", "warn") : null,
      h("button", { onclick: () => chooseInstall(r) }, "Install…")));
}

function chooseInstall(r) {
  const prof = h("select", {}, r.profiles.map(p => h("option", { value: p }, p)));
  const route = h("select", {}, r.routes.map(rt => h("option", { value: rt.id }, rt.id + (rt.experimental ? " (experimental)" : "") + " · " + rt.billing)));
  const budget = h("input", { type: "number", min: "0", placeholder: "only if size is unknown" });
  modal(h("h2", {}, "Install " + r.name), h("label", {}, "Where it runs"), prof, h("label", {}, "Model / billing route"), route,
    h("label", {}, "Maximum download (MiB)"), budget,
    h("div", { class: "row" }, h("button", { onclick: guard(async () => {
      const p = await api("POST", "/plans", { recipe_id: r.id, profile: prof.value, route: route.value, max_download_bytes: budget.value ? Number(budget.value) * 1048576 : 0 });
      showPlan(p);
    }) }, "Prepare plan")));
}

async function showPlan(p) {
  const full = await api("GET", "/plans/" + p.id);
  const pl = full.plan;
  const sizeLine = pl.disk.app_transfer_bytes < 0 ? "unknown" + (pl.max_download_bytes ? " (budget " + bytes(pl.max_download_bytes) + ")" : "") : bytes(pl.disk.app_transfer_bytes) + (pl.disk.estimated ? " (estimate)" : "");
  modal(h("h2", {}, "Review plan: " + pl.app_id),
    h("div", { class: "kv" },
      h("div", {}, "Runs"), h("div", {}, pl.profile === "private" ? "Private: isolated, no internet" : "Cloud", " · ", pl.host_access.replace(/_/g, " ")),
      h("div", {}, "Billing"), h("div", {}, pl.route + " · " + pl.billing),
      h("div", {}, "Download"), h("div", {}, sizeLine),
      h("div", {}, "Disk after install"), h("div", {}, bytes(pl.disk.after_extract_bytes) + (pl.disk.estimated ? " (estimate)" : "")),
      h("div", {}, "Staging headroom"), h("div", {}, bytes(pl.disk.staging_bytes)),
      h("div", {}, "Free now"), h("div", {}, bytes(pl.disk.free_bytes)),
      h("div", {}, "Secret grants"), h("div", {}, (pl.secret_grants || []).join(", ") || "none"),
      h("div", {}, "Privileges"), h("div", {}, (pl.privileges || []).join(", ") || "none")),
    h("h3", {}, "Can read or write"), (pl.mounts || []).length ? h("ul", { class: "tight" }, pl.mounts.map(m => h("li", {}, m.role.replace(/_/g, " "), " → ", h("code", {}, m.target), " (", m.access.replace("_", "/"), ")"))) : h("p", { class: "muted" }, pl.host_access === "host_account" ? "Everything your account can access." : "No lab folders."),
    h("h3", {}, "Downloads"), (pl.artifacts || []).length ? null : h("p", { class: "muted" }, "Nothing is downloaded."), h("ul", { class: "tight" }, (pl.artifacts || []).map(a => h("li", { class: "mono" }, a.ref, a.digest ? "@" + a.digest.slice(0, 19) + "…" : "", " · ", a.already_local ? "already present" : bytes(a.bytes), " · verify: ", a.verify))),
    h("h3", {}, "What happens"), h("ul", { class: "tight" }, (pl.effects || []).map(e => h("li", {}, e))),
    (pl.warnings || []).map(w => h("div", { class: "notice" }, w)),
    h("p", { class: "small muted mono" }, "Approval binds " + pl.digest),
    full.status === "proposed" ? h("div", { class: "row" },
      h("button", { onclick: guard(async () => { const x = await api("POST", "/plans/" + pl.id + "/approve", { version: full.version, idempotency_key: idem() }); watchOperation(x.operation); }) }, "Approve"),
      h("button", { class: "secondary", onclick: guard(async () => { await api("POST", "/plans/" + pl.id + "/cancel"); closeModal(); }) }, "Cancel plan")) :
      h("p", {}, "Status: ", stateBadge(full.status)));
}

function watchOperation(id) {
  const list = h("ol", { class: "steps" });
  const status = h("div", {});
  const actions = h("div", { class: "row" });
  modal(h("h2", {}, "Operation"), h("p", { class: "mono small" }, id), status, list, actions);
  const draw = (snap) => {
    clear(list).append(...(snap.steps || []).map(s => h("li", { class: s.state }, s.name.replace(/_/g, " "), s.detail ? h("div", { class: "small muted" }, s.detail) : null)));
    const o = snap.operation;
    clear(status).append(stateBadge(o.state), o.error ? h("div", { class: "notice bad small" }, o.error) : null);
    clear(actions);
    if (o.state === "failed" || o.state === "interrupted") {
      actions.append(h("button", { onclick: guard(async () => { await api("POST", "/operations/" + id + "/resume"); watchOperation(id); }) }, "Retry"),
        h("button", { class: "secondary", onclick: guard(async () => { await api("POST", "/operations/" + id + "/cleanup"); toast("Cleaned up; volumes and your files were kept"); closeModal(); render(); }) }, "Clean up"));
    }
  };
  const es = new EventSource("/api/v1/operations/" + encodeURIComponent(id) + "/events");
  es.addEventListener("snapshot", e => draw(JSON.parse(e.data)));
  es.addEventListener("step", guard(async () => draw(await api("GET", "/operations/" + id))));
  document.getElementById("modal-close").addEventListener("click", () => es.close(), { once: true });
}

function showAssessment(a) {
  const c = a.candidate_recipe;
  modal(h("h2", {}, "Assessment: " + (a.name || a.input)), a.from_cache ? h("p", { class: "small muted" }, "From cache, retrieved " + when(a.retrieved)) : null,
    h("h3", {}, "Evidence"), h("ul", { class: "tight small" }, (a.evidence || []).map(e => h("li", {}, e.fact, " — ", h("a", { href: e.source_url, target: "_blank", rel: "noopener noreferrer" }, "source")))),
    (a.missing_evidence || []).length ? [h("h3", {}, "Unknown"), h("ul", { class: "tight small" }, a.missing_evidence.map(m => h("li", {}, m)))] : null,
    (a.unsupported_steps || []).map(u => h("div", { class: "notice" }, u)),
    a.compatibility ? [h("h3", {}, "Features"), h("ul", { class: "tight" }, a.compatibility.features.map(f => h("li", {}, f.label || f.feature, ": ", stateBadge(f.state))))] : null,
    c ? [h("h3", {}, "Candidate recipe"), (a.candidate_problems || []).map(p => h("div", { class: "notice bad small" }, p.field + ": " + p.message)),
      h("pre", { class: "mono card" }, JSON.stringify(c, null, 2)),
      (a.candidate_problems || []).length ? null : h("button", { onclick: guard(async () => { const x = await api("POST", "/recipes/accept", c); toast("Recipe " + x.accepted + " added. Install it from the catalogue; a normal plan review follows."); closeModal(); render(); }) }, "Add to my catalogue")] : null);
}

function sendFiles(src, allFolders) {
  const files = h("select", { multiple: true, size: "8" });
  const dest = h("select", {}, allFolders.filter(f => f.id !== src.id).map(f => h("option", { value: f.id }, f.label + " (" + f.zone + ")")));
  const name = h("input", { type: "text", placeholder: "optional new name (single file)" });
  const cloud = h("input", { type: "checkbox" });
  const prev = h("div", {});
  modal(h("h2", {}, "Send from " + src.label), h("label", {}, "Files"), files, h("label", {}, "Destination"), dest, h("label", {}, "Name"), name,
    h("label", {}, cloud, " The receiving app sends contents to a cloud model"),
    h("div", { class: "row" }, h("button", { onclick: guard(async () => {
      const req = { source_folder: src.id, files: [...files.selectedOptions].map(o => o.value), dest_folder: dest.value, dest_name: name.value || undefined, dest_reaches_cloud_model: cloud.checked };
      const p = await api("POST", "/transfers/preview", req);
      const approve = h("input", { type: "checkbox" });
      clear(prev).append(h("h3", {}, "Preview"), h("table", {}, h("tr", {}, h("th", {}, "From"), h("th", {}, "To"), h("th", {}, "Size")),
        p.items.map(i => h("tr", {}, h("td", { class: "mono" }, i.source), h("td", { class: "mono" }, i.dest, i.renamed_on_collision ? " (renamed)" : ""), h("td", {}, bytes(i.bytes))))),
        h("p", {}, "Total ", bytes(p.total_bytes), " · ", p.classification.replace(/_/g, " "), p.contents_can_reach_cloud_model ? " · contents can reach a cloud model" : ""),
        (p.problems || []).map(x => h("div", { class: "notice bad" }, x)),
        p.needs_human_approval ? h("div", { class: "notice bad" }, h("label", {}, approve, " I approve copying exactly these private files to a cloud folder")) : null,
        h("button", { disabled: (p.problems || []).length > 0, onclick: guard(async () => {
          const rc = await api("POST", "/transfers", { ...req, human_approved: approve.checked });
          clear(prev).append(h("h3", {}, "Receipt " + rc.id), stateBadge(rc.state), h("ul", { class: "tight small" }, (rc.files || []).map(f => h("li", { class: "mono" }, f.dest + " · " + bytes(f.bytes) + " · sha256 " + f.sha256.slice(0, 16) + "…")),
            (rc.failed || []).map(f => h("li", { class: "mono" }, "FAILED " + f.source + ": " + f.error))));
        }) }, "Copy"));
    }) }, "Preview")), prev);
  api("GET", "/folders/" + src.id + "/files").then(fs => (fs || []).filter(f => !f.symlink).forEach(f => files.append(h("option", { value: f.name }, f.name + (f.dir ? "/" : "") + " · " + bytes(f.bytes))))).catch(e => toast(e.message));
}

// ---------- router ----------
async function render() {
  const page = (location.hash || "#home").slice(1);
  document.querySelectorAll("#nav a").forEach(a => a.classList.toggle("active", a.dataset.page === page));
  clear(main);
  try { await (pages[page] || pages.home)(); } catch (e) { main.append(h("div", { class: "notice bad" }, e.message)); }
  refreshWidget();
}
window.addEventListener("hashchange", () => { closeModal(); render(); });
(async () => {
  try { CSRF = (await api("GET", "/session")).csrf; } catch (e) { main.append(h("div", { class: "notice bad" }, e.message)); return; }
  render();
  setInterval(refreshWidget, 60000);
})();
