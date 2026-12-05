# Decision history

## Specification lineage

- **v1.0** (5 December 2026): decision baseline.
- **v1.1** (5 December 2026): minimal fixes after review. Changes:
  - Claude plan route made experimental and removed from release gates.
  - Explicit host threat model.
  - Trust anchor required for agent-generated native installs.
  - Per-zone browser hostnames and Origin checks.
  - CPU coordinator spike with a defined fallback.
  - Signed security-advisory feed.
  - Minimum engine version (25.0.5) and DNS egress testing for Private.
  - Smaller platform fixes: WSL keep-alive, device-code sign-in, GGUF copy from Windows drives, LM Studio networking, container hardening baseline, launcher packaging, and Increment A releasable alone.

- **UI simplification v1.1** (5 December 2026): owner-supplied *AI Trial Lab UI simplification, technical specification v1.1*, baseline devel `6731db2`. Implemented in 1.0.0-rc2 for the browser UI (170 rows); the six launcher rows are deferred (see the build record below).

## Approved departures and implementation decisions

- **Private relay authentication (2026-12-05).** Spec v1.1 first said the relay uses a bearer token rather than a cookie. Third-party chat UIs cannot add a bearer header, so the relay instead:
  - accepts a sign-in hand-over only from the management origin;
  - then sets a host-only, `SameSite=Lax` cookie on `private.localhost`;
  - still accepts a bearer token from non-browser clients.

  With distinct hostnames, no other zone receives the cookie. The specification text was updated to match.
- **No third-party Go modules.** SQLite is used through a minimal cgo binding to the system library, statically linked into Linux supervisors. The private relay, extraction workflow and checks run in a local helper image built with `docker import` from a shipped static binary, so no registry is needed for lab internals.
- **Image pinning.** Bundled recipes name official tags. Each plan resolves them to immutable digests, and the approval binds those digests. Release engineering pins qualified digests in `deps.json`.
- **Generated recipes.** Assessed apps get billing `none`, because the lab grants them no credentials. They are always labelled as unreviewed experimental trials.
- **Folder grant changes** are applied through an update plan, so that the approval binds the new mount plan.

- **UI simplification v1.1 implementation choices (2026-12-05).** Where the UI specification left a choice open:
  - Peak disk requirement is never computed: the plan review shows download, installed estimate, staging and free space separately and marks the peak as not calculated, because the existing estimates cannot exclude double counting.
  - Clean-up for an update whose rollback failed or is unknown is never offered: the lab cannot yet prove an action safe for restored containers, the snapshot and user data. The observed container state is shown instead.
  - A failed update that never reached `create_start` is treated like a rolled-back one (Retry through a fresh plan), since the running version was not replaced.
  - Content changed with the same size makes only that file `needs_review`; a change to the file list, sizes, destination names, collisions, recipients or exposure requires a fresh review of the whole handoff. Bound previews expire after 30 minutes.
  - Exposure for a recipient with no recorded route (legacy) is `unknown`; for a cloud container or native app without a declared cloud route it is `possible`; for a private container it is `none`.
  - Defect fixed alongside: an engine recheck from Home re-ran start-up reconciliation and could mark running operations as interrupted. Reconciliation now runs once per supervisor start.

## Build records

### 2026-12-05: 1.0.0-rc2 candidate (UI simplification v1.1)

Checked on Linux (Docker Engine 29.9.3, Compose 5.7.1, Go 1.24.7). These results apply only to that commit.

**Passed:**

- `scripts/check.sh` (vet incl. the Windows launcher, unit and API tests, race detector on jobs, lab and helper);
- the real-Docker integration suite, now also rejecting Resume and Clean up of a rolled-back update over the API with the restored containers unchanged;
- new behavioural tests: rolled-back update recovery (old Resume, old Clean up and a direct re-run rejected; a newly approved Retry deploys before checking and records the new version), failed rollback offers no generic recovery, clean-up limited to installs that own the app, unknown-size replacement plans, model carried forward on update, bound transfers (approval, Move refused, repeat returns one receipt, same-size content change, size, collision and recipient changes, interruption before and after publication, unresolved evidence, concurrent commit), matrix observation states, quota states, scoped check display, schema 2 migration keeping receipts;
- headless Chrome at 1280 px and 375 px: all five pages; plan review, operation recovery, Manage → Remove, private → cloud transfer, Activity receipt, checks and export flows driven by keyboard and pointer; Escape returns focus; no console errors, CSP violations or horizontal overflow.

**Disposition check (170 in-scope rows):** R1–R8 removed; D1–D39 moved behind on-demand disclosures (D31 shown only for a single file; D37 staging stays in the main review because the peak is not calculated); C1–C94 and C96–C100 combined into the 14 components; K1–K24 kept at the decision. **Deferred (6 launcher rows):** D40 (A176), C95 (A160), K25 (A45), K26 (A46), K27 (A158), K28 (A159). C96 covers the browser session error only.

**Not run:** Windows and macOS builds and UI; native installs; real provider calls; screen-reader testing with assistive software (live-region announcements were checked in the DOM only).

### 2026-12-05: 1.0.0-rc1 candidate

Checked on Linux (Ubuntu 24.04, Docker Engine 29.9.3, Compose 5.7.1, Go 1.24.7). These results apply only to that commit.

**Passed:**

- unit and API tests, run three times;
- the race detector on the executor, the API and the relay;
- the real-Docker integration suite, covering:
  - hardened cloud install, checked on the live container;
  - update rollback of version and volume data;
  - remove versus delete-data;
  - the private relay, with no external DNS, no outbound TCP and no access to the lab port;
  - extraction with source verification;
  - fail-closed behaviour when the model stops;
  - approval required for private-to-cloud copies;
  - restart persistence;
  - single instance;
- a headless Chrome walkthrough of sign-in, catalogue, plan review, approval and Run checks, with no console errors.

**Not run** (blocked in the build environment):

- Windows launcher (cross-compiled only) and macOS builds;
- code signing;
- native package installs;
- real provider calls;
- starter app images, because registries were unreachable;
- the CPU coordinator spike;
- arm64 supervisors.
