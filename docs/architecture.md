# Architecture reference

Behaviour contracts for AI Trial Lab. The specification is `AI_Trial_Lab_Technical_Specification_v1.1.md.txt`; this document says where and how the code implements it.

## Processes

| Process | Where it runs | Role |
|---|---|---|
| `Start AI Lab.exe` (`cmd/ailab-win`) | Windows | Preflight; checkpointed bootstrap in `%LOCALAPPDATA%\AILab\bootstrap.json`; engine choice (Docker Desktop, an existing distro's engine with disclosure, or a dedicated `ailab` distro with Docker Engine); installs `/opt/ailab`; holds `wsl.exe … ailab supervise` open for the supervisor's lifetime; Windows→WSL loopback test; single instance via a named mutex. |
| `ailab` (`cmd/ailab`) | macOS, Linux, the WSL distro | `start` (open the page, starting the supervisor detached if needed), `supervise`, `url`, `install-desktop-entry`, `version`. |
| Supervisor (`internal/lab`) | same | One per OS user (an `flock` on `run/supervisor.lock`). Ordinary user permissions. Owns state, jobs, files, Docker and the UI. |
| `ailab-helper` (`cmd/ailab-helper`) | `ailab/helper:<version>` image, built locally with `docker import` | `relay`, `extract`, `http-check`, `write-file`, `tar-create`/`tar-restore`, `agent`, `dial`/`resolve`, and `fake-llm` (test double). Static, no libc. |

## Packages

| Package | Responsibility |
|---|---|
| `internal/sqlite` | Minimal cgo binding to the system SQLite. One serialised connection; `BEGIN IMMEDIATE` transactions. |
| `internal/store` | Schema (spec §9 entities, plus `audit_event` and `settings`), migrations with a pre-migration `VACUUM INTO` snapshot, refusal of newer schemas, versioned settings. |
| `internal/config` | Directories. Config (owner-only: DB, `secrets.env`, `auth/`, `run/`, `projects/`, `logs/`) is separate from data (`cloud/`, `private/` (0700), `models/`, `exchange/`, `.staging/`). `AILAB_HOME` overrides the base. |
| `internal/recipe` | `ailab.recipe/1` types and `Validate` (structural and semantic rules). The JSON Schema is `recipes/schema/recipe.schema.json`. |
| `internal/compat` | Per-feature state: compatible, partially compatible, untested/unknown, incompatible, plus a verified badge. Unknown evidence is never incompatible. |
| `internal/plan` | Plan body, binding digest (`Seal`/`Verify`), `RevisionReasons`, size-growth rule. |
| `internal/jobs` | Planner, approval, executor, journal, lifecycle, update/rollback, reconcile/resume/cleanup, private extraction, SSE bus. |
| `internal/compose` | `Render` (the only Compose source) and an independent `Audit`. |
| `internal/engine` | Docker CLI with fixed argv; probe (local context, Compose v2, minimum Private version); real mount check; inspect; digest-only pulls; image usage. |
| `internal/folders` | Folder registry, grants, matrix, transfers. |
| `internal/providers` | Routes, connection states, OpenRouter cap check, quota poller. |
| `internal/secrets` | `secrets.env` and per-app grant files. |
| `internal/assess` | Assess URL: GitHub, website and registry metadata, cache, candidate recipe. |
| `internal/registry` | OCI distribution client (anonymous token auth, index → platform manifest, config blob). |
| `internal/models` | GGUF header parser and content-addressed inventory. |
| `internal/storage` | Bounded, cancellable scans and capacity. |
| `internal/hostact` | Narrow native functions per platform (WSL interop, macOS `open`/`spctl`/Homebrew, Linux `xdg-open`/Flatpak). |
| `internal/advisory` | Ed25519-signed advisory feed and version matching. |
| `internal/redact`, `internal/diag` | Redaction, and the diagnostics report. |
| `web/static` | UI: no framework, no build step, text-only DOM insertion. |

## Zones, hostnames and authentication

- Management: `http://lab.localhost:<port>`. The server binds `127.0.0.1` only. Cloud apps use `http://app-<id>.localhost:<port>`; the private relay uses `http://private.localhost:<port>`. Cookies are host-only, so distinct hostnames keep them apart.
- Sign-in: the launcher asks the control socket (`run/control.sock`, 0600) for `/bootstrap?t=` with a one-use token valid for two minutes. Redeeming it sets `ailab_session` (HttpOnly, `SameSite=Strict`, host-only) and returns a per-session CSRF token from `/api/v1/session`.
- Every request goes through `guard`:
  - the `Host` must be `lab.localhost:<port>` (`AILAB_ALLOW_IP_HOST=1` also allows `127.0.0.1`);
  - any `Origin` must equal the management origin;
  - `Sec-Fetch-Site` other than same-origin/none is refused except for top-level GET navigation;
  - `/api/` needs a session;
  - mutations need an exact `Origin` and `X-CSRF-Token`.
- Security headers: a strict CSP (`script-src 'self'`, `style-src 'self'`, `connect-src 'self'`, `frame-ancestors 'none'`, `form-action 'self' http://private.localhost:*`), COOP and CORP.
- Private relay (`ailab-helper relay`):
  - dual-homed on `private_net` (internal) and `relay_edge`; publishes `127.0.0.1:<port>`;
  - the browser reaches private apps only through it;
  - `/ailab-auth` accepts a form POST only from the management origin with the token in `run/<app>/relay-token`, then sets a host-only `SameSite=Lax` cookie;
  - `Authorization: Bearer` is accepted for non-browser clients;
  - enforces own-host, own-Origin (required for WebSocket), fetch metadata and a path allowlist;
  - always dials the configured upstream, uses no proxy, and strips its own cookie and auth header before forwarding.

## Plans, approval and operations

- `PlanInstall`:
  - validates the recipe and route (experimental routes and OpenRouter need an enabled route with a verified cap; private routes must be local or none);
  - resolves tags to index digests and platform sizes;
  - computes the disk estimate, mount plan, model mount, secret grants, privileges (hardening exceptions, package-manager installs, native installers), host access, effects and warnings;
  - then calls `Seal`.
- `Approve(planID, version, idempotencyKey, "owner")` runs in one transaction. It returns the existing operation for a repeated key or an already approved plan. It refuses when:
  - the actor is not the owner;
  - the version is stale;
  - the body no longer matches its digest;
  - a newer proposed plan exists;
  - a container plan has unknown size and no budget;
  - another operation is queued or running for the app.
- `Executor.step` inserts an `intent` row, runs the side effect, then records `done`/`failed` with redacted detail and the side effects so far. Done steps are skipped on resume.
- Container install steps: register → validate_host → stage_verify → create_start → verify_mounts → readiness → functional_test → ready.
  - `verify_mounts` compares observed bind mounts with the plan and fails on unapproved mounts, read-only→writable drift, privileged mode, host networking or unapproved capabilities.
- Update: snapshot (helper `tar-create` per labelled volume) → the install steps → `rollback` step on failure (prior `compose.prior.json`, volume restore, `up`). The operation state is held until rollback ends.
- Remove: `compose down` (volumes kept), package-manager uninstall or vendor notice, grants revoked, model references dropped. Delete data removes volumes labelled `ailab.app=<id>` only.
- Reconcile at startup marks queued/running operations `interrupted`, with the observed container count. Resume re-queues from the first incomplete step. Cleanup removes containers only.

## Compose contract

- Every service has `cap_drop: [ALL]`, `no-new-privileges:true`, `init`, `pids_limit`, `pull_policy: never`, a `/tmp` tmpfs and the supervisor's uid:gid. `read_only: true` unless the recipe declares the `writable_root` exception. `cap_add` only for the declared `chown_capability`/`setuid_capability`.
- Ports are always `127.0.0.1:<host>:<container>` and persisted per app in `settings`.
- Images must be pinned by digest, or be `ailab/…`.
- Volumes are named `ailab_<profile>_<app>_<name>` and labelled with the app, profile and plan.
- Private profile: services only on `private_net` (`internal: true`) and never publish ports.
- `Audit` independently rejects privileged mode, host namespaces, missing capability drops or no-new-privileges, non-loopback ports, Docker socket, `/` and home-directory mounts.

## Folders and transfers

- Default folders: `public-inbox`, `exchange`, `models`, `private-inbox`, `private-outbox`, plus per-app `<id>-inbox` and `<id>-outbox`. Paths overlapping config, auth or run are refused.
- Matrix cell states: `none`, `read`, `read_write`, `pending`, `host_account` (native apps), `explicit_uploads` (web apps). Live cells come from observed mounts; stopped apps show intent marked as not live. Warnings cover drift, parent and subfolder overlap, and unmanaged mounts (model files in the inventory are managed).
- Transfers:
  - `safeJoin` refuses absolute paths, traversal and symlinked components; walks never follow links;
  - files are staged as `.ailab-partial-*` in the destination directory, then the byte count and two hashes are verified, followed by an atomic rename;
  - collisions get ` (n)`;
  - private → non-private needs `human_approved`;
  - each transfer is recorded in `transfer` with its classification.

## Providers and secrets

- `secrets.env`: 0600 file in a 0700 directory, atomic replace, literal `KEY=value` lines, and refusal when it is group- or other-readable. Entry names are `<REF>__<APP>`. Grants are written to `run/<app>/secret-<ref>` (Compose file secret) or `env-<service>` (a single key).
- OpenRouter: `GET /api/v1/key` with the key itself. A cap is verified only when `limit > 0`. A route can be enabled only with a verified cap. The background poll disables a route whose cap disappears.
- `claude_plan` is always experimental and starts disabled.

## Agent adapter

`run/adapter.sock` with a per-start bearer token in `run/adapter-token` is bind-mounted, together with the helper binary as `/run/ailab/ailab-agent`, into services that declare `adapter: true` (curated cloud recipes only). Routes: `GET inventory`, `GET apps` (without UI URLs), `GET recipes`, `POST assess`, `POST plans` (recorded as `requested_by=agent`, status proposed), `GET operations/{id}`. Nothing else exists.

## Persistence

SQLite in WAL mode with foreign keys. Mutable rows carry a `version` for optimistic concurrency (`store.ErrStale` → HTTP 409). `PRAGMA user_version` holds the schema version; `lab.db.v<N>.snapshot` keeps the previous one.

## Test infrastructure

- Unit and API tests use `internal/testutil.FakeDocker`. It parses generated Compose files so mount verification sees real output, but it is not evidence of engine behaviour.
- `integration/` (build tag `integration`) builds the real binaries and drives the supervisor over HTTP against a real Docker Engine, using only the local helper image (including `fake-llm` as a test model).
- Run checks (`lab.RunChecks`) is the in-product qualification report. It never runs paid provider calls.
