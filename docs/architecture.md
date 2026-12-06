# Architecture (0.1.0)

Spec: `ATL_Redo_Technical_Specification_v1.4.md.txt`. This page maps it to code.

## Components

| Component | Code | Role |
| --- | --- | --- |
| Launchers | `cmd/ailab`, `cmd/ailab-win`, `packaging/` | Double-click start; one supervisor per OS user; reconnect on second launch. |
| Supervisor | `internal/atl` | Loopback HTTP server, session/CSRF/Origin/Host guard, `/api/v1`, bootstrap, qualification, diagnostics, private views. |
| Contracts | `internal/contract`, `internal/contract/schema/*.json` | v1 Request, Proposal, Manifest, Verification report and step params; strict decoders, canonical encoder, SHA-256 digests. |
| Operations | `internal/ops` | Intake with idempotency, research, revisions, atomic approval, journalled execution, verification, cancellation, reconcile/resume/cleanup/retry, lifecycle, registration, delete-data. |
| Installer | `internal/installer` | OpenClaw lock, instance setup, agent CLI adapter (`--json` envelope), structured replies. |
| Sandbox | `internal/sandbox`, `cmd/ailab-helper` | Per-app internal networks, egress proxy, loopback forwarder, typed in-network HTTP calls and probes. |
| Engine | `internal/engine` | Docker CLI with fixed argv; typed hardened `Spec`; independent inspection and `Verify`. |
| Resources | `internal/resources` | Registry (folders, models, devices, endpoints, credentials, egress, loopback) and grants (proposed → provisional → committed → revoked); privacy rules. |
| Routes | `internal/routes` | Four route kinds, preflight, evidence, caps and quota states, charges. |
| Fetch | `internal/fetch` | Public HTTPS research fetch with address revalidation and limits. |
| Transfers | `internal/transfer` | Preview → Confirm → Copy bound to content and recipient digests. |
| Web UI | `web/static` (`app.js`, `app.css`, `index.html`) | Four pages, no framework, text nodes only. Presents server state and calls existing endpoints; never an authority. Maintenance forms prefill from the committed manifest's operation, approved proposal and committed grants. |
| UI fixture (dev only) | `internal/atl/uifixture_test.go` (`-tags uifixture`), `scripts/ui-check.mjs` | Real UI and API over a fake engine and scripted installer for headless-Chrome checks; not shipped, not live evidence. |
| Reused 1.x | `sqlite`, `secrets`, `redact`, `registry`, `storage`, `models`, `host`, `hostact`, `config` | See `docs/STATUS.md` for provenance. |

## Operation states

`researching → awaiting_approval → applying → verifying → succeeded`, with `blocked`, `failed`,
`cancelled` terminal per attempt and `interrupted` after a restart. Owner messages that change terms
supersede the revision (or pause before the next effect). Retry creates a linked attempt.
Lifecycle actions (`start`, `stop`, `remove_keep_data`) are deterministic operations with no
proposal and no model route.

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

## Networks

- `atl_app_<subject>`: internal, one per app and per OpenClaw instance.
- `atl_egress`: only egress proxies attach (allowlist host:port; internal endpoint grants only for
  named services on attached networks).
- `atl_edge`: only loopback forwarders attach; publication is `127.0.0.1:<port>`.

## API

All endpoints are under `/api/v1`, same-origin, session cookie plus `X-CSRF-Token` for mutations.
Errors: `{code, reason, retryable, operation_id}` with 400/401/403/404/409/422.
See `internal/atl/api.go` for the route table (operations, apps, lifecycle, transfers, resources,
routes, settings, catalogue, schemas, diagnostics, qualification).
