# Architecture (0.1.0)

Spec: `ATL_Redo_Technical_Specification_v1.4.md.txt` as amended by
`ATL_Lifecycle_and_Private_Parity_Spec_0.1.0.md.txt`. This page maps them to code.

## Components

| Component | Code | Role |
| --- | --- | --- |
| Launchers | `cmd/ailab`, `cmd/ailab-win`, `packaging/` | Double-click start; one supervisor per OS user; reconnect on second launch. The Linux `.desktop` Exec uses Desktop Entry quoting: `sh -c <fixed script> atl-launch %k`, the entry's path passed as data; the menu entry passes the executable path the same way. |
| Supervisor | `internal/atl` | Loopback HTTP server, session/CSRF/Origin/Host guard, `/api/v1`, bootstrap, qualification, diagnostics. |
| Management UI | `web/static/index.html`, `app.js`, `app.css` | Four pages, no framework, text nodes only. Presents existing API state; guided sequences (provider setup, maintenance prefill) call existing endpoints only on explicit actions, never approve or spend on navigation or refresh, keep retried operation bodies byte-identical with their idempotency key, and ignore late responses for a page or form the owner left. Development-only browser fixture: `internal/atl/uifixture_test.go` (build tag `uifixture`) with `scripts/ui-check.mjs`. |
| Private display | `internal/atl/private.go`, `websocket.go`, `browser.lock.json`, `web/static/display.*`, `web/static/novnc` | Open by verified launch kind; private web apps in an isolated browser on the app network; authenticated same-origin WebSocket (single-use ticket, owner session, app, instance) bridged to the browser's VNC backend through an engine exec byte stream; bundled noVNC. |
| Web Research | `internal/research`, `internal/atl/research.go`, helper `mcp-gateway` | Broker with pending requests and single-use approvals bound to app, session, tool, canonical value and recipients; no-redirect fetch policy; optional pinned SearXNG profile; MCP Streamable HTTP per app through a gateway that reaches the broker over attached stdio; panel and private-folder import. |
| Contracts | `internal/contract`, `internal/contract/schema/*.json` | v1 Request, Proposal, Manifest, Verification report and step params; strict decoders, canonical encoder, SHA-256 digests. |
| Operations | `internal/ops` | Intake with idempotency, research, revisions, atomic approval, journalled execution, verification, cancellation, reconcile/resume/cleanup/retry, lifecycle, registration. |
| Managed lifecycle | `internal/ops/inventory.go`, `removal.go`, `reinstall.go`, `privatize.go` | Inventory from the recorded runtime, reinstall record and operations plus observed identity; single-use previews bound to the inventory digest; per-resource effect journal; Cleanup incomplete and Retry cleanup; exact reinstall through the existing-volume path; `make_private` reconfiguration of the first local endpoint. |
| Installer | `internal/installer` | OpenClaw lock, fixed infrastructure lock (`infrastructure.lock.json`: official SearXNG plugin pins and the ordinary installer's search policy), instance setup (Cloud installer, local-only private installer `privinstaller`, optional personal), offline plugin installation and verification (`plugin.go`, `plugin_verify.js`), agent CLI adapter (`--json` envelope), structured replies. |
| Sandbox | `internal/sandbox`, `cmd/ailab-helper` | Per-app internal networks, egress proxy, loopback forwarder, private link relays (`relay`), research gateway (`mcp-gateway`), typed in-network HTTP calls and probes. |
| Engine | `internal/engine` | Docker CLI with fixed argv; typed hardened `Spec`; independent inspection and `Verify`. |
| Resources | `internal/resources` | Registry (folders, models, devices, endpoints, credentials, egress, loopback) and grants (proposed → provisional → committed → revoked); privacy rules. |
| Routes | `internal/routes` | Four route kinds, preflight, evidence, caps and quota states, charges. |
| Fetch | `internal/fetch` | Public HTTPS research fetch with address revalidation and limits. |
| Transfers | `internal/transfer`, Workspace in `web/static/app.js` | Source selection lists files. Any selection change clears the inline preview and discards late responses. Copy confirms the reviewed ID and digest; the service revalidates file contents and recipients. |
| Progress and activity | `internal/atl/activity.go`, `signin.go`, header **Activity** in `web/static/app.js` | Read-only `GET /api/v1/activity`: every active durable operation (plus recent outcomes), bootstrap while running or recently settled, and bounded in-memory summaries of long request-bound actions (at most 32 active, 20 settled per session for 10 minutes, session-scoped, conflict key held until the worker exits). Summaries carry no payloads, instructions or secrets and confer no authority. One browser poller (1 s busy, 3 s idle, backoff to 10 s). Sign-in instructions are served only by `GET /routes/{id}/sign-in/status` to the initiating session, sanitised, links only for verified provider hosts, cleared when the attempt or session ends. |
| Registry resolution | `internal/registry` | Verify the selected OCI/Docker manifest and image configuration by digest. Confirm the requested platform for both multi-platform indexes and single manifests. |
| Reused 1.x | `sqlite`, `secrets`, `redact`, `storage`, `models`, `host`, `hostact`, `config` | See `docs/STATUS.md` for provenance. |

## Storage and logging during lifecycle safety development

The SQLite connection uses WAL and verifies FULL synchronous mode. Before an existing schema is
upgraded, the store creates an owner-only consistent snapshot, flushes it and publishes it by
rename in the metadata filesystem before applying migrations. The snapshot contains ATL metadata.
Transfer item intent must commit before copying. A journal error after publication stops the attempt
and leaves the original intent and any already published destination files available for inspection.

The schema-3 store migration creates the ownership, live-reference and maintenance tables,
extends the existing journals and carries forward the legacy bootstrap attempt as interrupted
evidence. Test-only packages continue to use schema 2 for ordinary launches. The Linux rollout
entry point consumes an approval bound to the manifest, engine and migration snapshot. The
schema-3 runtime rechecks the established claim before Docker mutations and attached streams.
Installation and lifecycle execution stop when a journal write fails. Unfinished install
steps require reconciliation before reuse. Interrupted reinstall reserves the app and preserves
the observed resources for recovery. Whole-lab maintenance holds one durable gate. Stop all
records exact targets before signals, observes them in dependency order, and preserves the
linked operation when its app already has an interrupted mutation.

The isolated schema-3 claim path preserves a private identity sidecar, binds it to the canonical
metadata root and engine ID, and journals an intent before attempting the reserved
`atl_lab_owner` volume. The claim is verified by its exact token, lab UUID, root digest and local
volume configuration. Fresh admission refuses pre-existing ATL inventory and preserves mismatching
or missing records for recovery. The Linux qualification archive restricts claim admission
to the bound disposable Docker engine. Ordinary rollout requires separate owner approval.

The typed ledger links creation receipts, exact engine observations and live references.
Application runtime admission checks shared writable binds and named volumes and records whether
a prior runtime's data could be exposed before creating a candidate. Unresolved work reserves the
app or the lab maintenance gate. Reopening reconciles previously issued effects before accepting
another mutation. Cache workers remove scoped references, and whole-lab retirement publishes
its final result after the exact marker disappears. A fresh review is required to retry a pending
marker removal.


Managed container creation requests Docker's per-container `json-file` driver with `max-size=10m`
and `max-file=3`. The normal create path checks the returned container's policy before attaching
additional networks. Existing containers may require a separately approved recreate to obtain it.

## Operation states

`researching → awaiting_approval → applying → verifying → succeeded`, with `blocked`, `failed`,
`cancelled` terminal per attempt and `interrupted` after a restart. Owner messages that change terms
supersede the revision (or pause before the next effect). Retry creates a linked attempt.
Lifecycle actions (`start`, `stop`, `remove_keep_data`, `uninstall`, `delete_retained_data`,
`reinstall`, `retry_cleanup`, `make_private`) are deterministic operations with no proposal and no
model route. Destructive ones and reinstall are admitted by consuming a preview in the same
transaction; on restart they are reconciled resource by resource, never replayed.

App states added by the amendment: `retained` (uninstalled, data and reinstall record kept),
`cleanup_incomplete` (a removal stopped part-way; start, update and reinstall blocked),
`inspection_required` (a legacy removed record whose ownership cannot be proven) and `purged`
(hidden; minimal audit record).

## Execution

Steps run in dependency order (ties by proposal order). Before each effect the executor rechecks
approval digest, grant states and policy, journals intent with an ownership label, performs the
effect and records the observation (output capped at 64 KiB, exit status, redacted error).
`create_service` derives every bind, volume, device and destination from the registry and creates
`atl_<app>_<service>_r<rev>_<op>` with labels `atl.managed`, `atl.app`, `atl.operation`, `atl.role`.
Updates stop the prior runtime, keep it until the new one is committed, and restore it on failure.

Verification inspects the container (image ID, mounts, devices, networks, ports, hardening), runs or
collects every check (HTTP via an in-network helper call; CLI via exec; interactive by owner
observation) and commits the manifest, runtime grants and report in one transaction.

### App stop and replacement

Managed app stop records the exact container ID and observes exit after sending one
graceful signal. Uninstall records stop and removal separately and removes an observed
stopped container without force. Replacement observes the prior writer exit before preparing
the candidate. In-process admission checks for conflicting volume or bind users immediately
before app create and start. Verified apps can share an exact folder under valid grants.
If a replacement could write to prior data, the recorded exposure blocks starting the
prior runtime. Failed updates preserve candidates for inspection.

App creation checks image volume declarations. Startup then checks the actual mount sources
and access against the approved runtime before executing it.

## Networks

- `atl_app_<subject>`: internal, one per app and per OpenClaw instance.
- `atl_egress`: only egress proxies attach (allowlist host:port; internal endpoint grants only for
  named services on attached networks).
- `atl_edge`: only loopback forwarders attach; publication is `127.0.0.1:<port>`.
- Private links: a `relay` container attached only to the consumer's and the provider's internal
  networks. It answers to the provider's alias on the consumer network, accepts only the consumer's
  address and dials only the provider's container inside the provider network.
- Private apps never use `atl_egress` or `atl_edge`. The private installer reaches its endpoint only
  through a link. The research gateway and the display browser attach only to the app's network.

## Supervisor shutdown

Owner sessions can request Quit through authenticated `POST /api/v1/quit` with the usual Origin and CSRF checks. Admission is shared with mutations, setup and background work. A busy supervisor returns `quit_busy` and continues working. After admission it returns HTTP 202, drains management connections, cancels owned display and research streams, joins workers and closes SQLite and the instance lock. The control socket refuses new sign-in URLs during shutdown. SIGTERM enters the same drain without the idle requirement.

## API

All endpoints are under `/api/v1`, same-origin, session cookie plus `X-CSRF-Token` for mutations.
Errors: `{code, reason, retryable, operation_id, activity_id}` with 400/401/403/404/409/422/429.
`POST /bootstrap/plan` returns the image, the search plugin pins, the configuration revision and a
`plan_digest`; `POST /bootstrap/approve` must present that `plan_digest` (`plan_mismatch`, 409,
otherwise). The supervisor downloads the exact plugin tarball (no redirects, SHA-512, members,
search-only capability surface and per-file digests checked), stages it read-only under the data
folder and installs it in the network-less configuration worker before configuration. The installed
file manifest and effective plugin set are verified there, before reusing a running installer, and
on each `GET /bootstrap`; drift blocks the installer until an approved plan reinstalls it. Only the
ordinary installer receives the plugin, and its search overlay applies only while `search.enabled`
is `true`. The plan also names the locked SearXNG image (`infrastructure.lock.json`), engines,
public destinations and generated-config hash. Setup runs it as `atl_search_searxng` on `atl_app_search`
only (non-root, read-only, secret via env file, egress proxy limited to the locked destinations),
creates the `search-link` relay (`atl_installer_search-link_search`, peer = ordinary installer only,
alias `atl-search`, the installer's only `NO_PROXY` entry), and requires a credential-free
`/tools/invoke` `web_search` with usable results before saving. `GET /bootstrap` is `ready` only with
service and relay observed, else `degraded`. Approved repair of a replaced search service can reuse
the running installer after verifying its identity, health, effective plugin policy and relay.
Setup then rechecks authenticated search before saving. Quit stops installer → relay → service; relaunch resumes
existing approved components. `POST /bootstrap/approve` admits the worker first and returns the resulting status (never the
pre-admission plan); `bootstrap_running` (409) means follow `GET /bootstrap`. `activity_conflict`
(409) refuses an overlapping long action before any work.
See `internal/atl/api.go` for the route table (operations, apps, lifecycle, transfers, resources,
routes, settings, catalogue, schemas, diagnostics, qualification).


### App shop

The v2 embedded catalogue uses stable project IDs and the same metadata type
for bundled suggestions, saved results and selected install snapshots. Local
saved entries are versioned settings with optimistic updates. A selected
install snapshot is committed with the existing install request. Older app
records can still be shown with an icon fallback or matched by official URL.

Public discovery uses the ordinary installer lock, live gateway search,
existing route and cap checks and the supervisor's bounded, non-redirecting
public fetcher. The model ranks already observed search results through
OpenClaw's one-shot agent command with tool access and tool search disabled,
without gateway credentials, and with temporary state. A bounded supervisor wrapper signals and drains that command on Stop.
Paid discovery isolates stored auth profiles and matches the injected key to the key whose cap is checked.
Key replacement is serialized with installer work.
Results are held in the owner session until selected. Discovery does not
create an install operation. The activity tracks request cancellation.
Bundled logos are local raster assets with provenance. Candidate URLs are
inert metadata and never image sources.
