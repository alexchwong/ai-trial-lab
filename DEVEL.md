# Development rules for AI Trial Lab (ATL) 0.1.x

Read this file before changing the repository. It owns development rules, safety invariants and the
one-command checks. The specification is `docs/ATL_Redo_Technical_Specification_v1.4.md.txt` (v1.3 is kept for
history; `docs/spec_v1.4_from_v1.3.py` regenerates v1.4 from it) as amended by
`docs/ATL_Lifecycle_and_Private_Parity_Spec_0.1.0.md.txt`, which takes precedence where they differ; change them only on owner instruction. The approved [OpenClaw and Quit amendment](docs/ATL_OpenClaw_Installation_CI_and_Graceful_Quit_Spec_v1.1.md.txt) defines the additional acceptance criteria. `AGENTS.md`, `CLAUDE.md` and `.clinerules` point here.

## Documents

| Document | Owns |
| --- | --- |
| `README.md` | User installation, operation and limitations. |
| `docs/Owner_Guide.md.txt` | The illustrated owner walkthrough. |
| `docs/architecture.md` | Component map and behaviour contracts. |
| `docs/releases.md` | Release procedure (build, qualify, merge, publish). |
| `docs/STATUS.md` | Archive SHA, reuse provenance, trial configuration, qualification evidence, outstanding owner decisions. |
| `NEWS.md` | Newest version first; one user-visible change per bullet, at most 20 words. Published sections are immutable. |
| `web/static/novnc/PROVENANCE.txt` | Source, tag, commit and licence of the bundled noVNC client (unmodified). |

Update the owning document in the same change as the behaviour it describes.

## Workflow

- All work must be performed strictly on the `devel` branch. Never create task, feature or other
  branches; the only branches are `main`, `devel` and `legacy/*`. Before starting, check that no
  other branch or open pull request carries unmerged work, and build on the current head of
  `devel`. One writer on `devel` at a time.
- No history rewrite, force-push or destructive cleanup. For work done by or on behalf of the
  owner, use `Alex Chit Hei Wong <80015046+alexchwong@users.noreply.github.com>` as both author
  and committer. Retain accurate AI co-author trailers. Never include AI session URLs or session
  trailers in commits or pull request descriptions, and verify attribution before pushing.
  Other contributors attribute their own work truthfully.
- Commit, push and open pull requests only as the owner authorises. Changes to `main`, tags,
  publication and version bumps need owner approval. `VERSION` is the single version source.
- Make the smallest change that satisfies the specification. Report new dependencies, scope changes
  and specification departures to the owner. **No third-party Go modules** without owner approval.
- Never weaken a check to obtain a pass; report checks as passed, failed, blocked or not run.

## Installation lifecycle safety

The [shared specification](docs/ATL_Installation_Lifecycle_Safety_Shared_Spec_v1.1.md.txt),
[Windows Part B v1.2](docs/ATL_Installation_Lifecycle_Safety_Windows_Spec_v1.2.md.txt) and
[unified checklist](docs/ATL_Installation_Lifecycle_Safety_Checklist_v1.1.md.txt) govern this work.
Apply v1.2's precedence for fresh and current-schema admission and Windows exact-package acceptance.
Build the rollout archive with `AILAB_KIND=candidate AILAB_SAFETY_ROLLOUT_CANDIDATE=1`.
Its verified manifest and executable bind the package disposition. Intermediate
`safety_test_only` packages and dev fixtures remain for isolated development checks.

Run destructive acceptance only after disposable-engine and lab-root preflight.
The native qualification job uses three verified archives with distinct helper
build IDs and ten changes against a populated current-schema lab on each native
Linux architecture. A separate job exercises actual shared-writer exclusion.

For ATL v1.1 development on `devel`, a commit message containing
`[atl-quick-check]` runs a time-boxed Linux amd64 diagnostic for shared service
readiness, Dockerfile acquisition and exact archive reinstall, Qdrant readiness,
and the leave-running decision for unused shared services. Add
`[atl-quick-railpack]` to exercise Railpack alone after shared service readiness.
That probe records disk and worker activity while the native snapshotter assembles
the runtime image. Run the full suite on the exact candidate commit without
either marker before qualification.

First setup creates the current schema and a scoped claim. Unknown, incompatible
or orphaned metadata remains intact for inspection. Legacy migration experiments
and snapshots are separate from ordinary setup. Restore a snapshot only in a
disposable recovery environment that can verify the matching engine claim.

Windows activates complete generations under `/opt/ailab/generations` and records
readiness after the exact supervisor's authenticated Windows loopback response.
A new install recommends dedicated WSL. Existing selections and current-schema
lab identities carry forward. If a possible launch was interrupted, reopen the
same verified archive to recover or obtain a concrete refusal.

`windows-host.yml` runs on every push to `devel`. The hosted Windows Server 2025
jobs exercise the dedicated and existing WSL2/Engine routes, the unseeded shipped
EXE on the dedicated route, and locked OpenClaw with real authenticated search.
The rollout candidate artifact contains the exact ZIP measured by SHA-256. The
`windows-qualification` job requires the Windows jobs and their route receipts
for those ZIP and manifest bytes. Use the final-SHA native results and the
independent implementation audit for delivery. Any repack or rebuild needs its
own exact-byte acceptance. See [release procedure](docs/releases.md).

Unattended setup uses the same launcher pipeline. In a disposable Windows
environment, invoke the extracted executable with
`--unattended --engine dedicated --prepare-only --result-file <absolute-new-file>`
to prepare the runtime. After independently binding the disposable test root
and engine, use the same package with `--unattended --result-file <absolute-new-file>`
to continue. The result has schema `atl.windows.setup/1`. A launcher that starts
the supervisor stays attached through Quit. Automated qualification tests the
hosted x64 Windows/WSL2 environment. Windows 11 desktop behavior, cold WSL feature
enablement, Docker Desktop integration and Windows ARM64 runtime remain outside
the hosted acceptance scope. The earlier Windows 11 guest scripts are historical
tools for the v1.1 workflow.

## Checks

Go 1.24, Python 3, gcc and the system SQLite development library (`libsqlite3-dev` on Debian/Ubuntu).

```bash
scripts/check.sh                 # offline gate: gofmt, vet (incl. Windows launcher), tests, contract schemas, race
scripts/check.sh --integration   # adds the real-Docker sandbox suite (local Docker Engine; no registry, no model)
AILAB_KIND=dev scripts/build-release.sh "$(scripts/version.sh)" linux-amd64 windows-amd64
python3 scripts/check_artifact.py dist/*.zip          # layout, manifest, checksums, no credentials (clean tree)
```

Linux launcher check (GLib launch from a relocated folder with spaces and shell metacharacters; needs
`python3-gi`; `gio launch` cannot test `%k`). It is not a substitute for a file-manager double-click:

```bash
scripts/check-linux-launcher.sh
```

Development-only browser checks (fixture data; illustrations, not live evidence):

```bash
ATL_UI_SCENARIO=lab ATL_UI_URLFILE=/tmp/ui.url ATL_UI_STOPFILE=/tmp/ui.stop \
  go test -tags uifixture -run TestUIFixture -timeout 0 ./internal/atl &   # scenarios: lab, followup, setup, planned, down
node scripts/ui-check.mjs /tmp/ui.url lab /tmp/ui-shots              # same scenario name; touch /tmp/ui.stop to end
```

The `planned` scenario holds the approved pull until the check writes `<urlfile>.release`, and `lab`
holds container starts while `<urlfile>.hold` exists, so real progress transitions are observed. Use
a separate URL and STOP file per scenario.

UI changes must be checked in a real browser (headless Chrome is sufficient) at desktop and 375 px
width for console errors, CSP violations and horizontal overflow; report if that was not possible.

The release workflows run the packaged Unix supervisor through Quit, relaunch and a separate SIGTERM cycle.
To run this check on one native Linux or macOS package:

```bash
python3 scripts/check-installed-shutdown.py <installer.zip> --expect-commit "$(git rev-parse HEAD)"
```

The `openclaw-install` development CI job also tests first-time OpenClaw setup from the native
Linux package on amd64 and arm64. It uses a disposable Docker engine and downloads the real public
image through ATL's normal plan and approval flow. The check requires a running gateway, a
reported version and the configured installer settings. Setup failures fail the job. To run the
same check with a fresh disposable Linux Docker engine and the package from this checkout:

```bash
python3 scripts/check-installed-shutdown.py <installer.zip> --expect-commit "$(git rev-parse HEAD)" --openclaw-platform "linux/$(go env GOARCH)" --private-search-boundary
```

## Foundational search preflight (v1.1)

Verify the candidate SearXNG platform manifests and official OpenClaw plugin archive:

```bash
python3 scripts/check-search-artifacts.py
```

On disposable native Linux amd64 and arm64 GitHub runners, before finalising the
engine list, run the candidate probe on each runner:

```bash
go test -tags 'integration searchpreflight' -run '^TestSearchEngineCandidates$' -count=1 -v ./integration
```

This probe pulls the verified SearXNG image for the runner, uses the existing sandbox
helper and restricted egress, and tries each configured candidate separately. Logs
contain only the platform, pinned image, engine, result count and outcome. Select a
common set from observed results. The probe does not start OpenClaw or satisfy the
packaged Phase 1 test or the Phase 2 gate.

The native packaged OpenClaw job records the credential-free plugin inventory
and provider catalog before changing the policy. After the package check has
pulled the pinned image, the offline archive check can also be run on that
same disposable engine:

```bash
python3 scripts/check-openclaw-plugin-offline.py "linux/$(go env GOARCH)" "$(git rev-parse HEAD)"
```

Archive installation and catalog visibility are pre-activation evidence. Phase 1
acceptance still requires the combined setup and the authenticated search tool.

Plugin pins live only in `internal/installer/infrastructure.lock.json`; both scripts
above read them from there. The packaged check (`check-installed-shutdown.py` with
`--openclaw-platform`) now also approves the search plugin through the setup plan,
checks stale-plan and missing-acknowledgement refusals, then submits concurrent
approvals and requires exactly one worker admission. It checks the installed file
manifest, effective ordinary installer configuration, plugin set, route catalog
and model resolver outcomes against a pre-activation baseline on the same image.
An unresolved credential-free reference remains unqualified. It then modifies one plugin
file to confirm that ATL blocks the installer, and repairs it through a fresh plan
with search turned off.

The same packaged check covers the search service:
- the plan pins, live gateway source URLs and snippets, and content-free observations
  of search-relay connections and allowed upstream CONNECT destinations;
- the fixed probe's explicit 503 handling against a local HTTP response fixture,
  alongside the live gateway's bad-token and unknown-tool refusals;
- live search before and after disabling a credential-free cloud-route
  configuration, exact proxy environment in both states, and public evidence
  fetch from a known official URL while the search service is stopped;
- the service, relay and installer network topology and the installer's exact `NO_PROXY`;
- refusal of a non-peer and an isolated container, and gateway refusal of a bad token and an unknown tool;
- immediate relay removal on opt-out, and re-enable;
- Quit stopping installer, relay and service, and relaunch resuming them without duplicates.

The Phase 1 browser job runs the embedded UI at desktop and 375 px with
fixture-backed setup states. Run it locally with Node.js 22+, Go and Chrome:

```bash
CHROME=/usr/bin/google-chrome scripts/check-phase-one-browser.sh /tmp/atl-phase-one-browser
CHROME=/usr/bin/google-chrome scripts/check-phase-one-browser.sh /tmp/atl-phase-two-browser phase-two
```

The browser results and screenshots are UI evidence. Native Linux amd64 and
arm64 packaged tests still provide live infrastructure evidence. The separate
macOS offline workflow reports advisory results.

Both native jobs add `--private-search-boundary` to the packaged check. It runs
with search live, creates a credential-free private installer, serves synthetic
content from a managed private app, and launches the approved browser through
ATL. It checks the private installer plugin policy and probes all three
containers against the relay and service by name and observed address. The
browser follows its existing digest-plan acknowledgement and qualification
policy.

The native browser preflight uses the production display container arguments, a synthetic
URL and an internal Docker network. The amd64 and arm64 runners inspect listeners and read
an RFB greeting from the engine relay. The packaged native jobs separately verify the approval
API, embedded lock identity, private app navigation and authenticated display transport.

Public search engines can throttle runners. A failed live search fails the job; it is never replaced
by a fixture.

## Native Linux package preflight

Run `ailab preflight` from a completed extraction to read the verified manifest
identity and canonical metadata, data and lifetime-lock paths. Preflight opens no
database, creates no directories and uses no engine. Package extraction must be
complete before launching either the supervisor or launcher.

## Disposable Docker acceptance

Real-engine suites accept an explicitly selected local Unix Docker endpoint on a separately
provisioned daemon, VM, or runner. Set `DOCKER_HOST`, unset `DOCKER_CONTEXT` and the `DOCKER_TLS*`
and `DOCKER_CERT_PATH` selectors, and set `ATL_TEST_ENGINE=disposable`. Set
`ATL_TEST_ENGINE_ID` to the engine's `docker info --format '{{.ID}}'` value, `ATL_TEST_RUN_ID`
to an independent 32-character lowercase hex value, and `ATL_TEST_ROOT` to a new private
canonical directory under the system temporary directory. Keep `AILAB_HOME` unset or under the
test root. A metadata directory alone does not isolate a Docker engine.

The first admission reserves the engine ID for that run and records its inventory. Under the
same binding, `ATL_TEST_RESUME=1` permits a subsequent Go suite invocation only if the observed
inventory matches the recorded checkpoint. The native packaged test records a checkpoint for
its private-search fixture and offline plugin check. Packaged smoke tests without live OpenClaw
use a deliberately unavailable local socket. Hosted Linux CI selects its fresh runner daemon
through `scripts/with-ci-test-engine.sh`.

## Platform rules

- `cmd/ailab` runs on Linux, macOS and inside the lab's WSL distro. `cmd/ailab-win` stays on Windows,
  builds with `CGO_ENABLED=0` and uses no cgo or third-party modules. `cmd/ailab-helper` builds with
  `CGO_ENABLED=0` (it runs in a `docker import`ed image with no libc).
- A Linux pass is not evidence for macOS or Windows. Never interpolate paths or user input into
  shell or PowerShell strings.

## Safety invariants (spec §2, §4–§6)

- Only the supervisor has engine access. The installer OpenClaw proposes; it never executes,
  approves, reads secrets, changes grants or transfers files. No host tools are exposed through
  model output.
- Every effect runs from an approved proposal revision whose exact stored bytes and SHA-256 digest
  the approval binds (`internal/ops`). Approval is consumed atomically; superseded revisions,
  changed artifacts, stale grants and consumed approvals are refused. One active mutation per app
  (also enforced by a unique index).
- Contracts are decoded strictly (`internal/contract`): unknown fields, duplicate keys, missing
  required fields, unsupported versions, bad enums, negative limits, invalid references and cyclic
  dependencies are rejected. Unknown permissions never authorise execution.
- Containers come only from `engine.Spec` → `engine.CreateArgs`: cap-drop ALL, no-new-privileges,
  read-only root, tmpfs `/tmp`, per-app internal network, digest-pinned or local `atl/` images,
  labelled ownership, loopback-only publication, GPU device allowlist. Never add privileged mode,
  host namespaces, engine sockets, arbitrary host mounts or host command strings.
- Mounts, devices and destinations derive from the resource registry (`internal/resources`).
  Private resources are never reachable by a cloud-capable runtime; private runtimes have no egress
  and no cloud credentials. Private context never reaches a cloud installer, cloud inference or a
  private-to-Cloud copy; there is no release path (amendment §3). Private planning runs only on the
  local-only private installer. Private services are reached only through fixed-target link relays
  (`relay` helper mode) attached to the two internal app networks.
- Private web apps open only in the isolated display browser; never publish a private app's port or
  load its pages in the host browser, and never fall back to doing so when the display is unavailable.
- Web Research: only the broker (`internal/research`) has public retrieval authority. Nothing is sent
  before the owner approves the exact canonical value and recipients; approvals are single-use and in
  memory only. Never log or export queries, URLs with parameters, page content or results.
- Egress only through the per-app helper proxy with an explicit allowlist; every connection's
  resolved address is revalidated. Public fetches (`internal/fetch`) refuse non-HTTPS, credentials
  in URLs, and local, private and metadata addresses on every redirect.
- Journal intent before each side effect; reconcile against labelled engine objects on restart;
  never replay uncertain effects. Never delete volumes, images or containers except through the
  lifecycle inventory (`internal/ops/inventory.go`): recorded inventory plus observed identity, never
  labels or name prefixes alone. Permanent deletion needs a single-use preview bound to the
  inventory digest, consumed in the same transaction that admits the mutation. Never force image
  removal, prune globally or touch host folders and model files. A partial removal is shown as
  Cleanup incomplete, never as success.
- No route falls back to another. Paid routes start disabled; OpenRouter needs a verified
  provider-reported cap; Claude subscription billing is experimental and unknown.
- Secrets live only in `secrets.env` and are injected as engine env files, never in argv, the
  database, logs, reports or the approval UI. Redact with `internal/redact`.

## Tests

- Add a regression test for each fixed defect at the lowest layer that reproduces it.
- Security and lifecycle behaviour needs behavioural tests. `internal/testutil.FakeEngine` is for
  orchestration logic only and is not evidence of engine behaviour; use `integration/` when the
  property depends on Docker.
- Do not add tests that only check documentation content.
