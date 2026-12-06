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
| A. Feasibility trial (real OpenClaw, real model route, CPU app) | **Pending — owner.** Not runnable in the build environment (no registry access, no model credentials). |
| B. Clean transition | Done on owner instruction (see Archive); archival tag outstanding. |
| C. Control and recovery | Audit defects fixed (see below); covered by offline behavioural tests (`internal/ops`, `internal/contract`, `internal/transfer`, `internal/atl`) and the real-Docker sandbox suite; live OpenClaw paths pending Gate A. |
| D. Real application and UI | UI checked in headless Chrome (desktop and 375 px) against the development fixture (real UI and API, fake engine, scripted installer); live install through the UI pending Gate A. |
| E. Candidate qualification (per configuration, spec v1.4) | **Pending.** |
| F. Release | Not started. |

The OpenClaw lock (`internal/installer/openclaw.lock.json`) is **unqualified**: image digests are
null (resolved and disclosed at bootstrap) and the gateway, health, config, login and agent argv follow
the public docs but were not executed against a pinned image.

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

## End-user experience simplification (UX spec v1.1, 7 December 2026)

Implemented on baseline `93dd5de` with no change to contracts, schemas, database, endpoints,
dependencies, approval or execution semantics, or `VERSION`. Changed: `web/static/*`, the installer
prompt's explanatory text (`internal/ops/research.go`), a contract regression test
(`TestPlainLanguageCheckInstallerChoosesProbe`), the development UI fixture and browser check, and docs.

| Evidence | Result |
| --- | --- |
| `scripts/check.sh --integration` (local Docker Engine 29.9.3, Linux amd64) | Pass. |
| Headless Chrome 1280 and 375 px, fixture scenarios `lab`, `setup`, `planned` (`scripts/ui-check.mjs`) | 91 checks pass covering A01–A05, A07, A08, A10–A19 and the PR #3 audit findings; no console errors, exceptions or CSP violations; no page overflow. Fixture-backed: not live evidence. |
| A06 | `TestPlainLanguageCheckInstallerChoosesProbe`: everyday check accepted with an installer-chosen HTTP probe; changed fixture, optional check, missing launch check and malformed probe rejected. |
| A09 | Fail-closed paths implemented (missing manifest/operation/proposal, revision or request mismatch, unknown grants or privacy, disabled prior provider); not browser-exercised with fixture data. |
| Live owner walkthrough (spec §6.2) | **Pending — owner.** Needs a live OpenClaw, a real provider and the installed candidate. |

### Implementation audit of PR #3 (`005f81c`) — dispositions

| ID | Finding | Disposition |
| --- | --- | --- |
| B1 | Secondary Check connection skipped paid-test consent | Fixed: OpenRouter tests from the guided panel and from More actions share one consent step showing the route and current cap; nothing is sent until confirmed. |
| B2 | Maintenance preselected a substitute installation assistant | Fixed: the single-route default applies to new installs only; maintenance leaves the choice empty and blocks submission until the owner picks one. |
| M1 | Verified, approved but inactive ChatGPT/local route stranded in guided setup | Fixed: Continue setup offers an explicit Turn on for that state. |
| M2 | Late request result could navigate away or touch a detached form | Fixed: results after navigation are recorded but do not navigate; DOM updates are guarded. The detached-`closest()` crash was not reproducible (the form stays inside its holder); the guard is kept. |
| M3 | Unreadable or wrong-shaped list became "no access" | Fixed: an unreadable success body is an uncertain error, and list reads require an array (the server sends empty lists as `[]`). |
| M4 | No Refresh list after a failed listing | Fixed: Refresh list reruns the guarded listing and discards any reviewed preview. |

Each fix has a browser check that runs the real UI path with a delayed, failed or malformed response.
Against the pre-fix UI these checks fail for B2, M2 (navigation), M3 and M4; the run then stops before
B1 and M1, whose missing controls are evident from the code.

Deferred or limited: added maintenance checks are sent with the request-side default kind (the
installer chooses the probe); conflicting saved checks require an explicit choice rather than an
advanced editor; checks added under Configure are always mandatory; model sizes show Unknown for
registered files without size metadata.

## Outstanding owner decisions

1. Create the archival tag for `ba78ced` (name to be chosen by the owner).
2. After Gate A: confirm or correct the OpenClaw argv and config keys, pin digests, set `qualified: true`.
3. (Resolved by spec v1.4, 6 December 2026: decisions 1–4 of the general-purpose audit.)
4. Local routes accept only ATL-managed endpoints; decide whether host-run servers should be supported.
5. Configure the `release` environment (owner as required reviewer) before `publish.yml` is used.
