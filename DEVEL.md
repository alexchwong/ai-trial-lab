# Coding-agent development and maintenance directives

Read this file before changing the repository. It owns agent workflow, maintenance policy and
**what belongs in each document**. `.clinerules` defines Cline's handover-review workflow;
do not modify it without explicit owner instruction.

## Documentation ownership and placement

| Document | Put here | Keep out |
| --- | --- | --- |
| `DEVEL.md` | Standing directives agents need to develop and maintain the repo; essential setup/check commands. | User instructions, owner checklists, detailed API inventories, historical decisions and build logs. |
| `README.md` | User installation, launch, configuration, feature use, supported platforms and limitations. | Agent policy, release procedures and regression checklists. |
| `docs/Owner_Guide.md.txt` | The illustrated owner walkthrough required by the specification. | Developer or release material. |
| `docs/architecture.md` | Component map, behaviour contracts, API, persistence, zones, test infrastructure. | Agent policy, release sign-off and history. |
| `docs/releases.md` | Owner/authorised-maintainer build, signing, qualification and publication workflow. | Authority for an agent to publish; test-result history. |
| `docs/decisions.md` | Specification lineage, dated owner dispositions, approved departures, build records. | New standing directives or claims that old results validate current code. |
| `docs/AI_Trial_Lab_Technical_Specification_*.md.txt` | The agreed specification. Change only on owner instruction. | Implementation notes. |
| `NEWS.md` | Concise user-visible changes, grouped by release. | Internal narratives, test logs and procedures. |
| `AGENTS.md`, `CLAUDE.md`, `.clinerules` | Pointers for coding assistants to this file. | Rules (they live here). |

Classify new documentation by audience and update the owning document; merge rather than copy.
Update affected documentation in the same change as behaviour, layout, commands or tests.

For work in an area, read the relevant sections of [the architecture reference](docs/architecture.md)
and preserve its behaviour contracts. Consult [the decision history](docs/decisions.md) for accepted
departures. Verify the current candidate with actual check results; historical reports do not
validate later changes. Raise conflicts with the specification explicitly.

## Workflow and scope

- Inspect the working tree and actual changes before editing; preserve uncommitted work. Treat
  handover completion and validation claims as claims to verify.
- Make the smallest justified change against the agreed specification. Do not infer permission to
  continue a larger build, refactor unrelated areas or add features.
- Report scope changes, new dependencies and unrecorded behavioural departures to the owner before
  merging. **The module has no third-party Go dependencies; adding one requires owner approval.**
- Work on `devel`. Do not commit, push, merge, tag or publish without instruction. `main` receives
  only the owner's merge of a release PR; that merge publishes automatically (`docs/releases.md`).
- A change to shipped files (`cmd/`, `internal/`, `web/`, `recipes/`, `packaging/`, the build
  script, `go.mod`, `VERSION`, `README.md`, `LICENSE`, the owner guide) after a published version
  needs a new `VERSION` and a `## <version>` section in `NEWS.md`. `VERSION` is the single version
  source. NEWS bullets describe what users see; released sections are immutable.
- Finish the agreed scope, inspect the final diff and report corrections, checks actually
  passed/failed/blocked and remaining owner actions. Never weaken a check to obtain a pass.

## Environment and required commands

Go 1.24, gcc and the system SQLite development library (`libsqlite3-dev` on Debian/Ubuntu;
the macOS system library on macOS). Run from the repository root:

```bash
scripts/check.sh                 # offline gate: vet (incl. Windows launcher), tests, race detector
scripts/check.sh --integration   # adds the real-Docker suite (Docker Engine >= 25.0.5, Compose v2)
AILAB_KIND=dev scripts/build-release.sh "$(scripts/version.sh)" linux-amd64 windows-amd64
python3 scripts/check_artifact.py dist/*.zip                  # layout, manifest, checksums, no credentials
```

UI changes must be checked in a real browser (headless Chrome via Playwright is sufficient) for
console errors and CSP violations; report if that was not possible.

## Platform compatibility

- The supervisor (`cmd/ailab`) runs on Linux, macOS and inside the lab's WSL distro. The Windows
  launcher (`cmd/ailab-win`) stays on Windows, must build with `CGO_ENABLED=0`, and must not use
  cgo or third-party modules. `cmd/ailab-helper` must build with `CGO_ENABLED=0` (it runs in
  `docker import`ed images with no libc).
- A Linux pass is not evidence for macOS or Windows. Report unverified platforms as unverified.
- `wsl.exe` writes UTF-16LE; decode it. Never interpolate paths or user input into shell or
  PowerShell scripts; pass them as arguments.

## Architecture and safety invariants

- Only the supervisor applies changes. Agents (through the adapter socket) may read inventory,
  request assessments, propose plans and read job status; never approve, read secrets, change
  grants or transfer files. Do not add adapter routes beyond these.
- Every lifecycle change runs through an approved plan whose digest binds the fields in
  `internal/plan`. A change that alters what the owner approved must produce a revised plan; do not
  widen what "routine retry" covers.
- Compose files come only from `internal/compose.Render` and must pass `compose.Audit`. Never add
  privileged mode, host namespaces, Docker socket mounts, non-loopback ports or tag-only images.
- Journal intent before each side effect (`Executor.step`). Never delete pre-existing user files,
  external models, unrelated images, volumes or distros.
- Private zone: internal network only, no cloud credentials, read-only inputs and models, fail closed
  with no cloud retry. Never switch a private conversation to a cloud route.
- Zone hostnames (`lab.localhost`, `private.localhost`, `app-<id>.localhost`) with host-only cookies
  and an Origin allowlist on every request and WebSocket. Separate ports are not isolation.
- No route falls back to another. OpenRouter requires a provider-verified cap; `claude_plan` stays
  experimental with billing `unknown` unless the owner records a disposition in `docs/decisions.md`.
- Secrets live only in `secrets.env` (owner-only, parsed as data); recipes hold references only.
  Redact logs, audit details, errors and diagnostics with `internal/redact`.
- The isolation claims hold against lab-managed containers only (spec v1.1 §6 threat model); keep
  that disclosure on every native install plan and in the folder matrix.

## Tests (T1–T3)

- **T1** Add a regression test for each fixed defect, at the lowest layer that reproduces it.
- **T2** Do not add tests that only check documentation content or demonstrate review activity.
- **T3** Security and lifecycle behaviour (auth, plan binding, compose hardening, isolation,
  transfer safety, rollback) needs a behavioural test; use the integration suite when the property
  depends on Docker. The fake Docker runner (`internal/testutil`) is for orchestration logic only and
  is not evidence of engine behaviour.
