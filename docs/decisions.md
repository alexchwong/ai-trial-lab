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

## Build records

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
