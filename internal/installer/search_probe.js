// Fixed ATL probe: invoke OpenClaw's web_search tool through the gateway's
// authenticated HTTP tool boundary on loopback inside the ordinary installer.
// The token is read from this container's environment and never printed.
// stdin: {"port":N,"tool":"web_search","query":"...","count":N,"token":"env"|"invalid"}
// stdout: one JSON line with the HTTP status, error type and bounded results.
const chunks = [];
process.stdin.on("data", c => chunks.push(c));
process.stdin.on("end", async () => {
  const out = r => { console.log(JSON.stringify({ atl_search_probe: 1, ...r })); process.exit(0); };
  let req;
  try { req = JSON.parse(Buffer.concat(chunks).toString("utf8")); } catch { out({ status: 0, error: "bad_request" }); }
  const token = req.token === "invalid" ? "atl-invalid-token" : process.env.OPENCLAW_GATEWAY_TOKEN;
  if (!token) out({ status: 0, error: "no_gateway_token" });
  const ctl = new AbortController();
  const timer = setTimeout(() => ctl.abort(), 45000);
  let res, text;
  try {
    res = await fetch("http://127.0.0.1:" + Number(req.port) + "/tools/invoke", {
      method: "POST", signal: ctl.signal,
      headers: { "Content-Type": "application/json", Authorization: "Bearer " + token },
      body: JSON.stringify({ tool: String(req.tool), args: { query: String(req.query).slice(0, 200), count: Math.min(10, Number(req.count) || 5) } }),
    });
    const chunks = [];
    let bytes = 0;
    for await (const chunk of res.body) {
      bytes += chunk.byteLength;
      if (bytes > 1000000) {
        ctl.abort();
        out({ status: res.status, error: "response_too_large" });
      }
      chunks.push(chunk);
    }
    text = Buffer.concat(chunks).toString("utf8");
  } catch (e) {
    out({ status: 0, error: ctl.signal.aborted ? "timeout" : "gateway_unreachable" });
  } finally { clearTimeout(timer); }
  let body;
  try { body = JSON.parse(text); } catch { out({ status: res.status, error: "malformed_response" }); }
  if (!body || body.ok !== true) {
    const e = (body && body.error) || {};
    out({ status: res.status, error: String(e.type || "tool_error").slice(0, 60), message: String(e.message || "").slice(0, 300) });
  }
  // Find the provider payload: {provider, results:[{url,title,snippet}]},
  // either as an object or as JSON text inside the tool result.
  let payload = null;
  const seen = new Set();
  (function find(v, depth) {
    if (payload || depth > 8 || v === null || v === undefined || seen.has(v)) return;
    if (typeof v === "string") {
      if (v.length < 2000000 && v.trimStart().startsWith("{")) { try { find(JSON.parse(v), depth + 1); } catch { } }
      return;
    }
    if (typeof v !== "object") return;
    seen.add(v);
    if (typeof v.provider === "string" && Array.isArray(v.results)) { payload = v; return; }
    for (const k of Object.keys(v)) find(v[k], depth + 1);
  })(body.result, 0);
  if (!payload) out({ status: res.status, error: "no_search_payload" });
  const strip = s => String(s || "").replace(/<<<[^>]*>>>/g, "").replace(/\s+/g, " ").trim();
  const results = payload.results.slice(0, 10).map(r => ({
    url: String(r.url || "").slice(0, 500), title: strip(r.title).slice(0, 200), snippet: strip(r.snippet || r.description).slice(0, 300),
  }));
  out({ status: res.status, provider: String(payload.provider).slice(0, 40), results });
});
