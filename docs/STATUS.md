# Status

## Archive

- Legacy 1.x line (`1.0.0-rc2`) preserved at `legacy/atl-v1` = `ba78ced0d6f3a3917c44339df2f70519882fb08c`
  (remote ref verified 2026-12-06). The owner-approved archival tag has **not** been created (tags need
  owner approval).
- `devel` restarted from `main` (`10cd4ac`, initial commit) on the owner's instruction of 2026-12-06,
  so the 0.1.0 tree starts clean. The legacy history remains reachable through `legacy/atl-v1`.

## Reuse provenance (from `ba78ced`)

| Area | Disposition |
| --- | --- |
| `internal/sqlite`, `secrets`, `redact`, `registry`, `storage`, `host`, `hostact`, `models` | Copied verbatim with their tests. |
| `internal/config` | Adapted: new `ailab-0.1` data directory; fewer roots. |
| `internal/store` | Migration mechanism reused; new 0.1.0 schema. |
| `internal/engine` | CLI runner and probe reused (Compose requirement removed); typed runtime added. |
| `internal/atl/server.go` | 1.x HTTP guard reused (bootstrap token, session, CSRF, Origin, Host, fetch metadata); adapter socket removed. |
| `internal/routes` | OpenRouter cap check and quota states adapted from `internal/providers`. |
| `cmd/ailab`, `cmd/ailab-win`, `packaging/`, `scripts/` | Launchers and packaging reused; version ldflags moved to `internal/atl`. |
| `cmd/ailab-helper` | Rewritten (egress proxy, forwarder, typed calls); `dial`/`resolve` reused. |
| Recipes, Compose orchestration, planner/executor, assessor, advisory feed, relay | Replaced (spec §10). |

## Trial configuration and qualification evidence

| Gate | State |
| --- | --- |
| A. Feasibility trial (real OpenClaw, real model route, CPU app) | **Pending.** The install CI reproduced the first-run failure. The updated lock requires successful Docker setup on both architectures. Real provider routes require the owner. |
| B. Clean transition | Done on owner instruction (see Archive); archival tag outstanding. |
| C. Control and recovery | Audit defects fixed (see below); covered by offline behavioural tests (`internal/ops`, `internal/contract`, `internal/transfer`, `internal/atl`) and the real-Docker sandbox suite; live OpenClaw paths pending Gate A. |
| D. Real application and UI | UI checked in headless Chrome (desktop and 375 px); live install through the UI pending Gate A. |
| E. Candidate qualification (per configuration, spec v1.4) | **Pending.** |
| F. Release | Not started. |

The OpenClaw lock (`internal/installer/openclaw.lock.json`) pins official 2026.12.4 platform images
and is **unqualified**. The exact amd64 CLI wrote and validated the corrected offline configuration.
Docker gateway health, retry with previously created state, and agent and provider routes remain unverified.

## Audit of 44fdacd (ATL_Implementation_Audit_44fdacd_v1.3) — dispositions

| Finding | Disposition |
| --- | --- |
| Install could succeed with zero functional checks | Fixed: requests and proposals need a mandatory check; a report with none is `blocked`. Regression tests in `internal/contract`, `internal/ops`. |
| Private inference sent to any ready app | Fixed: `ops.PrivateEligible` observes private flag, grants, egress proxy, networks and boundary before dispatch; unknown → refused. |
| Operation-scoped grant could back a persistent mount | Fixed: mounts, devices, network, credentials and publication require runtime-scoped grants (validation and execution). |
| Shared OpenRouter balance treated as a per-operation ceiling | Fixed: paid routes need a nonzero allowance at least as large as the provider-enforced remaining cap, re-read from the provider before every paid turn; otherwise blocked. UI gains a spend allowance. |
| Download ceiling enforced from proposal sizes | Fixed: enforced only from registry-resolved sizes at the pinned digests, at approval and again before the pull; unresolvable → ceiling refused. |
| Irreversible update passed with any backup ID; blind rollback | Fixed: irreversible migrations and backup IDs are refused in 0.1.0; rollback restarts the prior version only if the new one never started or shares no writable volume, else the app is left stopped. |
| Cancel terminal although effects unreconciled | Fixed: cancel and cleanup stay `interrupted` (retryable, authority revoked) until removal is observed. |
| No tested OpenClaw lock | **Open — needs Gate A** (registries unreachable from the build environment). Bootstrap now refuses an unqualified lock unless the owner explicitly acknowledges it. |
| Report copied expected egress/route | Fixed: egress read from the running proxy's arguments; credential compared in memory against the granted secret; mismatch = deviation, unobservable = unresolved (blocks ready). |
| Qualification report could issue unsupported passes | Fixed: hard-coded pass removed (now a manual check); billing check exercises a real route or is `untested`; manifest and archive digests read from the install; manual observations bound to candidate and workload. |

## General-purpose audit of 0685d1c — dispositions

| # | Finding | Disposition |
| --- | --- | --- |
| 1 | Spec makes one computer the reference architecture | Resolved in spec v1.4 (decision 1). |
| 2 | Release authority requires the developer's machine | Resolved in spec v1.4 (decision 2); `docs/releases.md` follows it. |
| 3 | Machine-named build flag | Fixed: flag and plumbing removed; source artifacts and build steps are rejected before approval. |
| 4 | Qualification target guessed from a name | Fixed: the tester names the app; checks use its runtime, operation and route. |
| 5 | Report encodes one inference run | Fixed: generic checks (`atl.qualification/2`); private-use evidence stored per app and runtime; isolation tested on the named app. |
| 6 | GPU success conflates backend logs with acceleration | Fixed: accelerator checks only for apps with device grants; device mapping observed; backend log parsing only through an explicitly selected adapter; otherwise "unverified". |
| 7 | Hardware fingerprint in tests; unused `fake-llm` | Fixed: anonymous adapter fixtures with several outcomes; `fake-llm` removed; device fixtures varied. |
| 8 | Every private app opens a chat dialog | Fixed: private actions derived from passed verification checks; chat only when demonstrated. |
| 9 | Developer acceptance shipped as user guidance | User guide no longer asks to send a report. Owner chose to keep v1.3's "Run qualification" action in every build (v1.4 strictly limited to decisions 1–4), so the candidate-only gating was reverted. |
| 10 | Mandatory attribution to one person | Resolved in spec v1.4 (decision 3): ATL is authored by Alex C H Wong. |
| — | GGUF-only model inventory | Fixed: other formats register as opaque read-only model files. |
| — | Isolation test depended on 1.1.1.1 | Fixed: controlled target with positive control (inconclusive → blocked), exercised on real Docker. |
| — | Limits fixed by the UI | Partly fixed: CPU ceiling exposed; proposals must keep requested ceilings and allowance. Writable ceiling stays refused and disclosed. |
| — | Local route example and protocol | Fixed in UI wording (OpenAI-compatible, ATL-managed). Host-run servers remain an open decision. |
| — | Personal instance always created; launch inferred from port names; billing determinacy by route kind | Resolved in spec v1.4 (decision 4) and implemented: opt-in personal instance, declared and verified launch target, documented per-kind billing defaults. |

## Implementation audit of 6a39fbb (ATL_Implementation_Audit_6a39fbb_v1.4) — dispositions

| # | Finding | Disposition |
| --- | --- | --- |
| C1 | Private workloads could be published on the host | Fixed: a private plan holding a loopback publish grant is refused before approval; execution, start and revalidation refuse private runtimes with host ports or egress. |
| C2 | Endpoint privacy not propagated to consumers | Fixed: endpoints are registered only for a declared, verified API launch port; turning private revokes grants held by cloud-capable consumers and stops them. |
| C3 | Private content could reach a cloud installer route without review | Fixed: owner-authored content of a private operation is held (`awaiting_release`) until the owner releases the exact payload by digest; it is sent once, in a fresh session. A revised message restarts research. |
| C4 | Old engines with the internal-network flaw accepted for private use | Fixed: engines older than 25.0.5 block private workloads at research, execution and start; qualification reports `engine_private_capable`. |
| C5 | Installer route reconfiguration could interleave across operations | Fixed: one installer lock covers reconfiguration and the turn (operations, route checks, sign-in, route disable). Concurrency test added. Also fixed a shared TLS config race in the fetcher found by that test. |
| C6 | Candidate identity by version only | Fixed: the Windows launcher reuses an installed supervisor only with the same version and source SHA; launchers reconnect only to a matching running supervisor (`/identity` on the control socket); the helper image tag includes its content hash. |
| L1 | Launch check matched loosely | Fixed: path must match for web and API; web needs GET; any matching passing check counts. |
| L2 | Local route endpoint typed by hand | Fixed: chosen from verified endpoint resources; URLs use the runtime's unique alias. |
| L3 | CLI and API launch unusable | Fixed: CLI Open runs exactly the verified argv in the running app (2 min, 64 KiB output); API shows its full endpoint and opens no browser. |
| L4 | Candidate manifest not found in packages | Fixed: searched up from the binary (zip root, macOS bundle); nested `source.commit`, target and dirty flag reported; the WSL bootstrap copies MANIFEST.json; WSL host reported. |
| L5 | Separation check and private evidence too loose | Fixed: no shared network or volume and each instance mounts its own state volume; stored private-use evidence keeps only a validated model ID and allowlisted numeric metrics. |
| L6 | Missing source ended the operation | Fixed: the operation waits for the owner (`awaiting_owner`) and resumes when a reply carries an https URL. |
| L7 | Legacy personal instance not recognised | Fixed: shown as created without being started; the card refreshes after creation. |
| — | Spec §4 example wording ("qualified build inputs") | Not changed: v1.4 is frozen; recorded here for the next spec revision. |

## Lifecycle and private parity amendment (spec `ATL_Lifecycle_and_Private_Parity_Spec_0.1.0`)

Implemented on branch `atl-lifecycle-private-parity` from `93dd5de`. Evidence is offline behavioural
tests (`internal/ops`, `internal/atl`, `internal/research`, `internal/transfer`, `internal/store`,
`cmd/ailab-helper`) and the real-Docker suite (`integration/private_test.go`: private link relay,
research gateway stdio relay, volume identity, image removal without force). The fake engine is
orchestration evidence only.

| Area | State |
| --- | --- |
| §2 Managed lifecycle | Implemented: inventory from records plus observed identity; preview/confirm bound to inventory digest; per-resource journal; Cleanup incomplete and Retry cleanup; exact reinstall via existing-volume path; logical vs measured reclaim. Live A1–A3 on a real app pending (needs a registry-reachable host). |
| §3 Private boundary | Implemented: cloud release path and synthetic chat removed (explicit 422 for stale clients); private installer `privinstaller` over a private link; `make_private` first-endpoint reconfiguration; private consumers link only to eligible private providers (rechecked at create, start and drift); private-to-Cloud copies refused. |
| §4 Original interfaces | Implemented: Open by launch kind; isolated display with bundled noVNC v1.6.0 and authenticated WebSocket bridged through engine exec. **Browser lock unqualified.** Native preflight passed on Linux amd64 and arm64. Packaged Phase 1 acceptance and live owner qualification are separate. |
| §5 Web Research | Implemented: broker, approvals, no-redirect fetch, headings, MCP Streamable HTTP via per-app gateway, panel and import. **Search disabled**: no ATL-managed SearXNG instance or upstream profile is pinned in this build (profile digest binding and drift checks implemented and unit-tested). Named MCP client fixture not exercised. |
| §6 Transition | Store migration v2 (additive, transactional, snapshot before). Legacy `removed` managed apps → `inspection_required` (no creation marker, so ownership/generation cannot be proven; resources preserved, no destructive action offered). Legacy installed apps capture a reinstall record at first uninstall from volumes attached to the verified runtime. Pending disclosure approvals discarded. |
| §8 Qualification | Schema `atl.qualification/3`: `private_native_interface` (manual), `private_to_cloud_denied` (manual UI) plus `private_to_cloud_denied_service` (automated), `private_installer_local_only` (automated observation); lifecycle receipts per app and operation; optional paired fixture for A9. |

Departures and notes for the owner:

- P1-04-01. [Native preflight 47986227046](https://github.com/alexchwong/ai-trial-lab/actions/runs/47986227046) reproduced the original jlesage init failure and observed an unexpected IPv6 loopback listener on the first alternate launch. [Native preflight 47986471013](https://github.com/alexchwong/ai-trial-lab/actions/runs/47986471013) verified the amended alternate launch and RFB greeting with the sole IPv4 loopback VNC listener on both runners. The lock records the native Selenium Firefox manifests. ATL starts Firefox, Xvfb and x11vnc under its existing hardened policy as UID 1200, GID 1201.
- After replacement approval, an existing browser profile remains in lifecycle inventory for owner-controlled cleanup. The replacement uses a separate versioned profile. Saved browser sessions and preferences from the previous browser remain in the old volume. Reverting to a build that cannot read the new inventory calls for a forward fix to preserve visibility of both volumes.
- Browser recovery. Exit of Firefox, Xvfb or x11vnc ends the display container. A new Open can restart a stopped display using its verified profile. If that recorded profile is missing, Open refuses and retains its generation in inventory. Display create and start failures show fixed messages that omit private paths.
- Phase 2 remains gated by the complete required workflow and independent audit on the exact repaired Phase 1 SHA. Record the repaired SHA and native job outcomes with the audit evidence.
- SearXNG provisioning is deferred (five-step audit step 4: exercise a managed app before the
  optional search provider). URL retrieval works without it.
- Private link relays dial the provider's container name: on a real engine the provider alias
  resolved to the relay itself (found by the integration test). Consumers are relinked when a
  provider's runtime is replaced, or stopped if the link cannot be made.
- Audit 6a39fbb C3 (release gate) is superseded by amendment §3: there is no release path.

## Outstanding owner decisions

1. Create the archival tag for `ba78ced` (name to be chosen by the owner).
2. After Gate A: confirm or correct the OpenClaw argv and config keys, pin digests, set `qualified: true`.
3. (Resolved by spec v1.4, 6 December 2026: decisions 1–4 of the general-purpose audit.)
4. Local routes accept only ATL-managed endpoints; decide whether host-run servers should be supported.
5. Configure the `release` environment (owner as required reviewer) before `publish.yml` is used.
6. Qualify (or replace) the display browser lock on each claimed platform.
7. Choose and pin the SearXNG image and the single upstream engine profile before enabling search.

## UX simplification v1.3, Pass 1 (7 December 2026)

Implemented on `devel` from `a87cedd`: plain-language request form and installer prompt wording
(`internal/ops/research.go`), maintenance prefill from the committed manifest operation, guided
provider connection, approval/progress/app-card changes and first-launch flow, all in `web/static/`.
No backend contract, schema, endpoint, dependency or version change. Browser checks run against the
build-tagged fixture (`internal/atl/uifixture_test.go`, `scripts/ui-check.mjs`): fixture results show
presentation and submitted request shape only, not provider, sandbox or engine behaviour. Live owner
walkthrough (spec §6.2) and Gate A remain outstanding. No existing action lets the owner reach a
candidate before it is ready, so mandatory interactive checks are always withheld from approval and a
pending observation can only be recorded as not confirmed.

## UX simplification v1.3, Pass 2 (7 December 2026)

Based on `devel` at `800e097`. The §5 follow-up adds Discover filters, separate registration paths,
Workspace folder/model onboarding, the Configure shortcut from the access matrix, measured storage,
inline file-copy review, secondary Settings sections and guided personal assistant creation.
The existing API, privacy limitations and qualification schema still apply. The development-only
browser driver adds a `followup` scenario. JavaScript syntax, diff whitespace and synthetic UI logic
checks passed. The Go gate and browser fixture runs were blocked in the implementation environment.
Actual engine behavior, live provider use and Gate A remain open.

## Progress tracking and operation-state consistency v1.0 (7 December 2026)

Implemented on `devel` from `8d6bc9d` per
`docs/ATL_Progress_Tracking_and_Operation_State_Consistency_Spec_v1.0.md.txt` (owner-approved).
No version change, schema migration, new dependency or new persistence.

- P1 (owner-observed): `POST /bootstrap/approve` returned the pre-admission `planned` snapshot (Go
  evaluated `BootStatus()` before `ApproveBootstrap`), so the page redrew the plan and a second click
  hit "already running". Fixed: admit first, then report; `PlanBootstrap` refuses while running and
  discards a plan resolved across an admission; in-memory stages and start/end times.
- P13 (owner-observed): the packaged Linux launcher used shell quoting in a Desktop Entry `Exec`.
  Fixed with Desktop Entry quoting (`sh -c <fixed script> atl-launch %k`); the menu entry passes the
  executable as a data argument. Verified with GLib `GDesktopAppInfo` launch from a folder with
  spaces, `$()`, `;`, `&`, quotes, backquotes and `%` (`scripts/check-linux-launcher.sh`). A
  file-manager double-click and the trust prompt remain an owner live check.
- Read-only `GET /api/v1/activity`, header Activity control, per-surface stages and elapsed time,
  subject locks, stale/unknown states, targeted app-card refresh preserving open forms.
- Sign-in instructions are streamed (stdout and stderr drained, stdin closed) and served only to the
  initiating session. The existing redactor removes OAuth URLs, so instructions use a dedicated
  sanitiser that keeps exact `https` URLs only for `auth.openai.com`, `chatgpt.com`, `claude.ai` and
  `console.anthropic.com`. **Unqualified:** the pinned OpenClaw login flow was not executed; whether it
  prints usable instructions without a TTY is a Gate A item. If it offers none, ATL reports
  sign-in as unsupported (Gate A) rather than working.
- Turning a provider off is never blocked by another action on it; Stop stays available while an
  operation runs. Docker pulls show stage and elapsed time only (no byte parsing).

Evidence: see the implementation report for this commit (offline gate, browser fixture scenarios at
1280 and 375 px, GLib launcher check). Docker integration suite: **not run** (no Docker Engine in
the implementation environment). Owner live acceptance (spec §6) is outstanding.


## OpenClaw and graceful Quit v1.1, partial implementation (7 December 2026)

Baseline `36fbdd767547fdfec14c3107257cfeed0dc2f159`. Quit is implemented in the common
browser UI and supervisor. API checks exercise same-origin and CSRF refusal, global busy admission,
duplicate Quit, closing control requests and draining both local listeners. The installed-package
check covers Quit, normal exit, reopening the same database and SIGTERM on Linux and macOS.
Full package execution requires native Unix sockets. This workspace refused `AF_UNIX` with
`operation not permitted`, and actual Windows 11/WSL2 and macOS execution remain unverified.
Current transient cleanup failures are recorded as uncertain. Reconciliation of unverified
shutdown cleanup on the next startup remains unimplemented.

The OpenClaw diagnostics detect observed container exit on the exact ID, surface a safe cause,
and refuse to record a missing version as successful. Retry checks container and volume evidence
and refuses name collisions or unexpected attachments. Bootstrap status and the matching route cache check that the
gateway actually runs and responds, while full link, egress and credential observation remains
pending.

The official `2026.12.1` GHCR tag and both platform manifests/configuration blobs were retrieved
and their content digests verified. Linux AMD64 manifest
`sha256:e72b1892bdf3d7f0a644cfa9108ccf4b026ce5bb275506de7a3398e1f04f7a91`
and Linux ARM64 manifest
`sha256:fd2a4b09476f88897ae69d37db1a4b756c9c5a3ffb0b7c8156f2cab3c9cb761a`
both declare user `node`, workdir `/app`, entrypoint
`tini -s -- node /app/docker-entrypoint.mjs` and CMD `node openclaw.mjs gateway`.
Those registry observations established image identity only. The first live install CI run on
`d1fc1ba` downloaded official 2026.12.4 and reproduced missing gateway configuration (exit 78)
on amd64 and arm64. Running the exact amd64 image CLI outside Docker reproduced exit 78 and
rejected the old `tools.exec.enabled` and `channels.enabled` settings. The image declares a
node-owned `/home/node/.openclaw` directory. A non-writable state directory prevented offline
configuration with EACCES. The corrected config passed from writable state, but this workspace
denied the Unix socket bind required for full gateway startup.

ATL now applies and validates configuration in a short-lived container on the `none` network
before launching the gateway. It uses the verified instance volume at `/home/node/.openclaw`,
fails with a state-preserved diagnostic if access is denied, and supplies the installer and
private installer with separate local gateway tokens. Docker empty-volume copy-up, recovery of
existing failed volumes and health on both architectures still require live CI. A2 and A3
remain unverified. Release qualification remains pending.

## Foundational infrastructure and app shop v1.1 — Phase 1 preflight

Baseline `4a7e2d82dfd30ea36d6495ad69776fa48adee3e3`. GitHub CI run
[47811323862](https://github.com/alexchwong/ai-trial-lab/actions/runs/47811323862)
passed packaged baseline OpenClaw setup on native amd64 and arm64. This run predates
the SearXNG work and cannot satisfy the Phase 1 gate. The OpenClaw lock remains
unqualified for model/provider paths.

- Verified the SHA-256 bytes of the SearXNG index and both platform manifests/configs.
  The certificate- and ownership-updating branches of the pinned image entrypoint
  are avoided by running the probe as its image-defined non-root user. Its config is
  mounted read-only and its cache is a bounded tmpfs. Docker startup and effective
  configuration under these settings still require the candidate probe.
- Downloaded the official npm plugin `@openclaw/searxng-plugin@2026.12.4` and verified
  the SHA-512 SRI, package and manifest identities, declared provider and per-file
  archive hashes. The package declares no additional runtime dependency and an
  optional OpenClaw host peer. The archive hashes describe the upstream package.
  Offline installation and an observed installed-file manifest remain pending.
- The OpenClaw lock now selects independent ordinary, private and personal
  configuration blocks. Their existing values are preserved. Ordinary search
  plugin activation, stale-state cleanup and effective policy tests remain pending.
- The candidate test is opt-in and separate from the existing offline Docker
  suite. It uses two single-engine settings profiles on standard sandbox networks.
  It checks the effective engine and counts usable HTTPS results without persisting
  queries, returned text or secrets. Engine selection remains pending until native
  runner results are available. A standalone upstream HTTP response is insufficient.

| v1.1 check | Evidence (run 47930903963 on `bd3ce79` unless stated) |
| --- | --- |
| P1-01 | Pass. All seven jobs green, including native Docker integration, packaging and supervisor Quit/relaunch. |
| P1-02 | Partial. The plan binds the OpenClaw image, plugin pins, search service image, engines, destination and config revision. Stale-plan refusal, offline plugin install, byte manifest, effective config and before/after inventory pass natively. Missing: packaged duplicate-approval and unqualified-acknowledgement refusals (unit-tested only), a created private installer's effective inventory, and real model-reference resolution (catalog counts are not resolution). |
| P1-03 | Pass for the credential-free gateway path. Setup invokes the real `web_search` tool through the installer's authenticated loopback `/tools/invoke`: 5 usable results on each architecture. A same-profile SearXNG diagnostic showed Bing usable (7 amd64, 10 arm64). Bad token returned 401/403 and an unknown tool 404 natively; 503 mapping is unit-tested only. Relay CONNECT correlation per call is not recorded. |
| P1-04 | Partial. SearXNG sits only on `atl_app_search`, non-root and read-only, with no ports. The relay sits only on the installer and search networks. The installer is not on the search network, and its `NO_PROXY` is exactly `atl-search`. A non-peer container on the installer network and an isolated container could not reach the service. Missing: unrelated app, private installer, private app and isolated-browser cases, IPv6, upstream deny paths, and DNS/address validation. |
| P1-05 | Partial. Plugin drift blocks and a fresh approval repairs it. Opt-out removes the relay immediately, and re-enable passes the live search again. Missing: service outage with known-URL fallback, retry of only missing components, cloud route switch with proxy active, nil-route search after route disable, interrupted setup, and foreign-object preservation. |
| P1-07 | Partial. Quit stopped the installer, relay and search service on both architectures. Relaunch resumed them to `ready` without duplicates or approval. Missing: a scan of diagnostics, logs and package for credentials. |
| P1-08 | Not met. The setup fixture's version is fixed, and the plan shows the search service and its destination. A required CI browser check and degraded-state screenshots are absent. |
| Phase 2 | Blocked: Phase 1 incomplete; no independent audit of the risky phase. |

### Foundational spec v1.2 Phase 1 follow-up (local changes based on `63bd332`)

- P1-04: the real-Docker integration suite passed with an explicit check that
  an allowlisted name resolving to a controlled private address is denied.
  The packaged test adds an unrelated-network client and explicit egress
  refusals. The effective private/personal installer inventory, actual private
  app and isolated-browser cases, and full IPv6 path remain open.
- P1-05: the packaged test now drives a service outage, checks the gateway
  failure and degraded status, and uses approved setup to restore live search.
  Actual known-URL retrieval during the outage, retry of only failed components,
  cloud/nil route transitions, and interrupted native setup remain open.
- P1-07: the standalone packaged supervisor smoke passed locally. The expanded
  native check covers unrelated container and volume preservation, stale
  helpers, resumed live search, and runtime credential scans.
- P1-08: all 23 local Chromium assertions passed at desktop and 375 px,
  including plan, current stage, failure, Retry, ready/degraded settings, CSP,
  console and overflow. The required browser job now records result JSON and
  screenshots. The fixture demonstrates UI behavior only.
- Native evidence: the local amd64 package run was stopped during the pinned
  OpenClaw image pull after Docker's VFS storage consumed most free space.
  The expanded packaged assertions have no native pass on either architecture.
  [CI for `63bd332`](https://github.com/alexchwong/ai-trial-lab/actions/runs/47938533048)
  passed all six Linux jobs and cancelled macOS, before the browser job was
  added. The separate macOS workflow is advisory. The Phase 2 gate remains closed.

### Phase 1 acceptance follow-up to `da1c06c`

The packaged checks now test the unqualified-lock acknowledgement and concurrent
approval refusals and probe four individual model references using the pinned
OpenClaw resolver. The transport check records a new relay connection and the
observed upstream CONNECT allow set during a live gateway call. A loopback
failure fixture exercises the probe's HTTP 503 response path. The native route
check reconfigures and disables a credential-free cloud route, verifies both
proxy policies and invokes live search in both states. An install operation with
the search service stopped selects, retrieves and saves its supplied official
URL while the native test guards inference. Setup journals its attempt ID before
creating containers. Crash recovery can identify and remove that attempt's
isolated installer worker while preserving the state volume and other workers.

The Phase 1 gate requires the exact pushed SHA's CI results and independent
audit disposition. Owner live qualification remains separate.

### Phase 1 gate record for Phase 2

Phase 2 is based on `8d22830f5061b60b386b8f7ed906bb1ee3c6c63f`, the
remote `devel` head at the start of Phase 2. The independent audit passed
against that commit. [Required CI](https://github.com/alexchwong/ai-trial-lab/actions/runs/47995845296)
passed both Linux offline jobs, both native packaged OpenClaw jobs, Docker
integration, package smoke and the 23-assertion Phase 1 browser check.
[Advisory macOS](https://github.com/alexchwong/ai-trial-lab/actions/runs/47995845282)
also passed.

Both native jobs proved approval refusals, local model reference resolution,
live gateway search through the fixed relay to Bing, private isolation, outage
and interrupted-worker recovery, cloud-route transitions, and Quit/relaunch.
Credential-free ChatGPT, Claude and OpenRouter references remained unqualified
in the before/after comparison. Owner provider and host qualification are
separate.

### Native search candidate evidence

The [native preflight run](https://github.com/alexchwong/ai-trial-lab/actions/runs/47904185088)
tested `5525d16aea45c372b65104d41a22cdea67818b85`. Bing returned 10 usable
results on each architecture. DuckDuckGo reported `engine_unresponsive` with
zero usable results on both. Bing is the only candidate supported by this
run, using the tested `www.bing.com:443` destination. This tested SearXNG
directly through ATL's proxy. Packaged OpenClaw search remains untested.

The packaged native setup test now emits a credential-free baseline report
with the discovered and enabled plugin inventory counts and the catalog match
count for each configured route prefix. It records catalog visibility and does
not qualify route login, model resolution in an agent turn, or inference.
Capture native baseline evidence before activating the new plugin policy.

The native installer matrix also attempts the verified npm archive install in
a separate worker with Docker networking disabled, a read-only root, and
throwaway state. Its installed file manifest must match the archive bytes.
On `3d9b80c` it failed on both architectures. The probe now reports the failing
step with bounded, redacted CLI output, and
[run 47909498350](https://github.com/alexchwong/ai-trial-lab/actions/runs/47909498350)
on `c6e6cb7` showed that `plugins install` failed on both: the pinned CLI refuses
a local archive until its declared capabilities are accepted. The worker now
passes `--accept-capabilities` only after the artifact check confirms that the
verified manifest declares exactly `webSearchProviders: searxng` and no other
capability surface. Networking stays disabled and the artifact stays pinned.
[Run 47910391650](https://github.com/alexchwong/ai-trial-lab/actions/runs/47910391650)
on `489f1dd` passed consent on both architectures and then hit a second refusal:
the pinned CLI needs at least 512 MiB available in `/tmp` to capture plugin
source, and the probe's tmpfs was 32 MiB. The probe's `/tmp` is now a 640 MiB
memory-backed tmpfs under the existing 2 GiB memory cap. ATL's own offline
worker currently gives `/tmp` exactly 512 MiB (`TmpfsBytes`), which leaves no
margin for this check when the plugin install moves into the supervisor.
[Run 47911047235](https://github.com/alexchwong/ai-trial-lab/actions/runs/47911047235)
on `ebe7665` installed and listed the plugin on both architectures. The probe's
own manifest walk then stopped at a non-file entry: the CLI links the plugin's
optional `openclaw` peer to the image's own `/app`. The manifest now records
links by resolved target without following them. It accepts only
`node_modules/openclaw -> /app` beside the exact archive file digests, and it
names any other entry type.

### Supervisor plugin installation

`f18e0df` moved the proven offline install into ATL itself, and `c5a110f`
completed it. [Run 47925197765](https://github.com/alexchwong/ai-trial-lab/actions/runs/47925197765)
on `c5a110f` passed both native packaged jobs (linux/amd64 and linux/arm64):

- The setup plan lists the plugin package, version, tarball, SHA-512 integrity,
  size, expected installed-manifest digest, accepted surface and configuration
  revision. A wrong `plan_digest` is refused with `plan_mismatch`.
- The supervisor downloads and verifies the exact archive and stages it read-only.
  The network-less worker installs it, then applies, validates and verifies the
  configuration. The installed manifest digest was `sha256:cba14c5be2b5…` on both
  architectures. An independent in-container walk matched every locked file and
  the single `node_modules/openclaw -> /app` link.
- With search turned on, the enabled plugins went from none (pre-activation
  baseline, same image) to exactly `searxng`. With search off, none. Discovered
  plugins went from 81 to 82. The credential-free route catalog was identical
  before and after: 0 matches for ChatGPT, Claude, OpenRouter and local prefixes.
  Every provider route therefore remains unqualified, as before this change.
- The first attempt (`f18e0df`, run 47924689654) was refused by ATL's own
  verifier. Enabling plugins also activated bundled `memory-core` through its
  default memory slot, which `plugins.allow` does not restrict. Both search
  overlays now set `plugins.slots.memory` to `none`.
- Appending one byte to an installed plugin file made `GET /bootstrap` report a
  blocking failure. A fresh approved plan with search off reinstalled the plugin
  and passed the same checks.
- No private installer or personal instance was created. Unit tests cover refusing
  the plugin for both, and the private and personal configurations carry no search
  policy.

Not covered by this slice: the SearXNG service, its relay link and `NO_PROXY`
exemption, the authenticated `web_search` probe (P1-03), network negative tests
(P1-04), route-switch, outage and retry behaviour (P1-05), Quit/relaunch of the
new infrastructure (P1-07) and the setup UI browser check (P1-08). Search cannot
succeed yet, and `search.enabled` keeps its existing default (off). Legacy setup
records without the plugin keep working and report the plugin as not set up.

### Search service, relay and live gateway search

`bd3ce79` addresses audit 7b8f320 findings A1–A5. Setup now pulls the locked
SearXNG image (Bing only), starts it on its own network behind the egress
proxy, connects only the ordinary installer through a `search-link` relay, and
completes only after the real gateway `web_search` returns usable results. With
search off, setup completes as `degraded` and skips the probe. Status is `ready`
only with the service and relay observed; otherwise `degraded`, and known
official URLs keep working. Saved `search.destinations` values are inert. Name
lookup searches through the gateway itself and accepts only candidates whose
host is among the results. Quit stops consumers before the search service, and
relaunch resumes existing approved components. Evidence is in
[run 47930903963](https://github.com/alexchwong/ai-trial-lab/actions/runs/47930903963).
Single-engine dependence remains a gate risk: if Bing refuses runner
addresses, P1-03 fails until the lock is revised.

## Installation Lifecycle Safety v1.1 Part A

The current candidate implementation uses schema-3 ownership and maintenance on a bound
disposable native Linux Docker engine. On `3a64b82`, hosted amd64 and arm64 passed ten package
changes, graceful OpenClaw and Firefox persistence, native Force observations, legacy cache
alias protection and exact whole-lab cleanup. The local follow-up passed real writable-bind
and named-volume recovery exclusions and the separately confirmed last-marker retry. Current
qualification, open acceptance work and the independent audit are tracked in the
[unified acceptance checklist](ATL_Installation_Lifecycle_Safety_Checklist_v1.1.md.txt).
Ordinary schema-3 migration remains gated.

### Development checkpoints

Incremental source delivery from `ffeb9213d7ce2c8227f57f157ed5e8478c06b816`.
SQLite durability, migration snapshot publication, selected transfer journal checks and
container log configuration are implemented. Packages are test-only. See the
[unified acceptance checklist](ATL_Installation_Lifecycle_Safety_Checklist_v1.1.md.txt)
for evidence and open requirements. Schema 3, lab claims and lifecycle maintenance are pending.

The follow-up from `de941336aff52536b28494f0210ec830eeaa5a93` adds the isolated store
migration, preserves interrupted bootstrap evidence and links effect journals to future
ownership or maintenance records. The supervisor retains schema 2 admission. Installation
and lifecycle workers stop when they cannot record intent or results. An interrupted
reinstall keeps the app reserved for recovery. Claim/preflight and runtime ownership are pending.

The stop and writer checkpoint from `f347ab7e74d90d453822257aa7a31d0e0f0dd92f`
adds observed, signal-only stops for managed app runtimes and ordinary inventory removal,
writer checks at app creation and start, prior-runtime exclusion after possible writes,
and application mount checks. Offline installer workers and isolation probe cleanup use
exact IDs. Existing auxiliary teardown, containment, maintenance, and full lab shutdown
still require the remaining Part A work. See the unified checklist for verification limits.

The disposable-engine and claim checkpoint adds shared admission to the direct Go fixtures
and packaged live-OpenClaw harness. Isolated schema-3 fixtures exercise the production
`atl_lab_owner` name, identity sidecar and competing roots. Production rollout, adoption and
the owner-confirmed reconnect outcomes remain open.

The native Linux package identity checkpoint verifies every extracted payload against both
the release manifest and checksum ledger, identifies the active supervisor by the verified
manifest digest, and exposes a read-only path preflight. Flat Windows activation remains
under Part B. Hosted CI found that the claim unit fixture had inherited a permissive
numbered Go temp directory. The fixture now creates its private metadata directory via the
store, without changing the admission rule.

The graceful writer checkpoint adds a real Docker signal/flush exercise and verifies
that a writer ignoring TERM survives ordinary Stop. Firefox display cleanup waits for
the child to exit and preserves an unconfirmed profile writer. The schema-3 store can
reserve maintenance and record its intents and outcomes. Full runtime maintenance,
reconciliation, shutdown and owner controls are still open. Hosted native OpenClaw
passed install, search and plugin checks on amd64 before a nested inventory handoff
failed. The handoff now compares stable network identity fields.

Hosted amd64 and arm64 packaged OpenClaw and browser candidate checks passed on
`05e38f1`. The following checkpoint records display writer and helper creation
identities, removes the legacy timed-stop and force-remove engine wrappers, and
uses dependency order for foundational stops. Leave-running Quit has a distinct
receipt. The packaged native private test now takes the same disposable
metadata lock after the supervisor leaves its infrastructure running.

The `53ef0e2` native Linux workflow passed on amd64 and arm64, including real
Firefox history persistence and an integrity check of a read-only profile copy.
The following checkpoint adds schema-3 snapshot-bound approval, corroborated
legacy app inventory, reference-aware image cleanup, exact app network removal
and the isolated Stop all/Wait worker. The browser fixture now seeds its test
helper image. See the unified checklist for lifecycle and rollout gates still open.

The owner-control checkpoint adds isolated schema-3 management controls for Stop all,
Wait, Force stop, Cancel, and leave-running, plus the exact whole-lab cleanup and
fresh-lab worker. Local Chromium exercises the shutdown attention and Force dialogs
at desktop and 375 px. The build script continues to issue test-only packages.

## Installation Lifecycle Safety v1.1 Part B

The Windows launcher verifies complete package generations, guards activation and
preserves interrupted recovery sets. A pinned pre-Part-B package is the fixture
for flat-layout conversion and the live launch race. Windows Server 2025 runs
both disposable WSL2 routes as prequalification. Windows 11 WSL2 qualification
for both routes and explicit owner approval of the exact candidate remain open.
The [unified checklist](ATL_Installation_Lifecycle_Safety_Checklist_v1.1.md.txt)
records the acceptance criteria. The unattended Windows 11 command and
diagnostic ZIP are documented in [DEVEL.md](../DEVEL.md#installation-lifecycle-safety).

## Installation Lifecycle Safety v1.2 Part B

Windows Server 2025 with real WSL2 is the Windows x64 acceptance environment.
The workflow exercises dedicated and existing WSL Docker Engine routes and a
fresh installation by the exact distributable EXE, then attaches real
OpenClaw/search probes to that installed supervisor. Its acceptance receipt
identifies the raw ZIP and exact manifest separately from the test run.
Prior Windows Server results remain historical v1.1 evidence.

Fresh initialization and compatible current-schema reopen use the normal setup
path. Incompatible, missing-with-surviving-evidence and uncertain metadata
remain preserved. Windows 11 desktop behavior, cold WSL setup, Docker Desktop
integration and Windows ARM64 runtime are outside the hosted acceptance scope.
Complete Windows removal remains a separate assignment. See the
[unified checklist](ATL_Installation_Lifecycle_Safety_Checklist_v1.1.md.txt) for
the implementation criteria and exact-package evidence gate.


### Deterministic Windows qualification v1.2

The focused Windows Railpack job records the exact candidate, approval and image
identities, the Windows feature response, build phases and guest disk observations.
The [first focused run](https://github.com/alexchwong/ai-trial-lab/actions/runs/48496977328)
uses the standard Windows Server 2025 runner. Use the job summary and diagnostic
artifact for the observed timings. A different storage configuration requires a
comparable cold run before reporting a speed improvement.

An unmarked candidate still requires every full route on that exact ZIP. A same-run
route retry requires the original package and fixtures, plus receipts from the
latest successful execution of each required route. The combined artifact records
the selected job attempts. See [the development guide](../DEVEL.md) for the trigger
and retry command.

The v1.3 feasibility workflow tests in-kernel rootless OverlayFS on the packaged
Windows Railpack path and traces SQLite integrity on a separate native-profile
populated installation. The paired WSL benchmark showed 8.092 seconds for the
synthetic OverlayFS build. Its native control hit the six-minute cap. The last
full Windows run failed on all three routes, including SQLite errors on the two
populated routes. [Paired benchmark](https://github.com/alexchwong/ai-trial-lab/actions/runs/48508865882/job/149021658810) · [Full Windows run](https://github.com/alexchwong/ai-trial-lab/actions/runs/48497972894)

The cold packaged OverlayFS Railpack diagnostic passed on Windows Server 2025
at `28d9bbc`. It took 114.078 seconds from build approval to HTTP 200 from the
Windows host. The verified runtime used `is-number@7.0.0` fetched through the
approved npm proxy. The run matched the installed image and archive identities
and verified cleanup after Quit. [OverlayFS Railpack run](https://github.com/alexchwong/ai-trial-lab/actions/runs/48526667821/job/149084355277)

The native-profile SQLite reproduction was ended at the owner's direction
after the OverlayFS result. The Windows qualification candidate uses the tested
worker and checks SQLite before and after acquisition and after reopen on both
populated routes. The previous malformed-database errors remain unexplained.

The first full OverlayFS candidate passed all three fresh-route acquisitions.
Reopen then refused the stale test-run inventory. The Windows route harness now
checkpoints the bound disposable engine after authenticated Quit and before
reopen. The installed supervisor still verifies the recorded inventory at
startup. [Fresh route evidence](https://github.com/alexchwong/ai-trial-lab/actions/runs/48530843835/job/149099130524)

### Deterministic Installation and Shared webSpell v1.4

The owner approved the 10 December 2026 revision on `devel` at
`59b6b726a76609c3638241800f69210474eabb0b`. The approved attachment has
SHA-256 `6bf0668189b4b2757d80fe364f0e9e6681353cadaa8029df49e5bbdac8defd78`.

The scope covers the shutdown regression (A26), existing-WSL Docker subprocess
PATH (A27), and one hosted five-cycle existing-route diagnostic (A28). The
historical dedicated failure reproduced locally as a shutdown cancellation race.
Hosted attribution remains unresolved. Dedicated hosted confirmation and full
qualification require separate approval.


The v1.4 existing-route diagnostic passed five cycles at `d3b0601` in 94.855 s
compared with 265.895 s on `9b8a009`. Matching phase totals fell by 48.261 s
for readiness, 67.732 s for guest checks including both nested inventory checks,
and 28.288 s for authenticated Quit. The runs reported the same Windows runner
image, WSL and Docker versions. SQLite quick checks passed before and after the
five cycles. [Five-cycle evidence](https://github.com/alexchwong/ai-trial-lab/actions/runs/48557316765/job/149191499456)
· [Baseline](https://github.com/alexchwong/ai-trial-lab/actions/runs/48544773409/job/149147258352)

The baseline existing route passed all three acquisitions and the SQLite checks
through acquisition, then the Windows launcher remained alive after Quit. The
launcher now cancels its periodic endpoint probe when the supervisor exits. The
hosted harness reads the authenticated shutdown attempt and records a bounded
failure with target outcome counts when it needs attention. The precise cause
of the baseline failure remains unresolved. Hosted post-acquisition Quit and
dedicated private reopen require confirmation on the updated candidate.

The release workflow on `main` now qualifies the Linux amd64 and arm64 rollout
archives and promotes the exact Windows x64 ZIP accepted by the full Windows
workflow on the same SHA. Publication validates the latest Windows qualification
receipt against the original ZIP and manifest. See the [release procedure](releases.md).
