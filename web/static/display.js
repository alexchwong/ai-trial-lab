// Private display client (amendment §4). The noVNC library is bundled with
// ATL and served from ATL's own origin. The stream is a same-origin
// WebSocket bound to the owner session, the app and the display instance by
// a single-use ticket. No clipboard, file transfer or download handlers are
// connected.
import RFB from "./novnc/core/rfb.js";

const params = new URLSearchParams(location.hash.slice(1));
history.replaceState(null, "", location.pathname); // the ticket is single-use; drop it from the address bar
const app = params.get("app") || "";
const inst = params.get("inst") || "";
const ticket = params.get("ticket") || "";
const stateEl = document.getElementById("state");
const say = (t) => { stateEl.textContent = t; };

async function csrf() {
  const r = await fetch("/api/v1/session", { credentials: "same-origin" });
  return (await r.json()).csrf;
}

document.getElementById("close").addEventListener("click", async () => {
  try {
    await fetch("/api/v1/apps/" + encodeURIComponent(app) + "/display/close", { method: "POST", credentials: "same-origin",
      headers: { "Content-Type": "application/json", "X-CSRF-Token": await csrf() }, body: "{}" });
  } finally { window.close(); say("Closed."); }
});

if (!inst || !ticket) {
  say("This display link is incomplete or was already used. Open the app again from My apps.");
} else {
  const url = (location.protocol === "https:" ? "wss://" : "ws://") + location.host + "/api/v1/display/" + encodeURIComponent(inst) + "/ws?ticket=" + encodeURIComponent(ticket);
  const rfb = new RFB(document.getElementById("screen"), url, { wsProtocols: ["binary"] });
  rfb.scaleViewport = true;
  rfb.resizeSession = false;
  rfb.focusOnClick = true;
  rfb.addEventListener("connect", () => say("Connected."));
  rfb.addEventListener("disconnect", (e) => say(e.detail.clean ? "Disconnected." : "The display closed (the app stopped, its access was revoked or your session ended)."));
  rfb.addEventListener("securityfailure", () => say("The display refused the connection."));
}
