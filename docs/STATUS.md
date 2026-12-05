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
| C. Control and recovery | Covered by offline behavioural tests (`internal/ops`, `internal/contract`, `internal/transfer`, `internal/atl`) and the real-Docker sandbox suite; live OpenClaw paths pending Gate A. |
| D. Real application and UI | UI checked in headless Chrome (desktop and 375 px); live install through the UI pending Gate A. |
| E. Owner Strix qualification | **Pending — owner.** |
| F. Release | Not started. |

The OpenClaw lock (`internal/installer/openclaw.lock.json`) is **unqualified**: image digests are
null (resolved and disclosed at bootstrap) and the gateway, health, config, login and agent argv follow
the public docs but were not executed against a pinned image.

## Outstanding owner decisions

1. Create the archival tag for `ba78ced` (name to be chosen by the owner).
2. After Gate A: confirm or correct the OpenClaw argv and config keys, pin digests, set `qualified: true`.
3. Whether the Strix needs the bounded source-build path (§4); it is implemented as validation only and
   disabled (`ATL_ENABLE_STRIX_BUILD_PATH`), with execution returning "not qualified".
4. Local routes accept only ATL-managed endpoints; decide whether host-run servers should be supported.
5. Configure the `release` environment (owner as required reviewer) before `publish.yml` is used.
