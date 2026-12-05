# Release operations

For the owner and authorised maintainers. This document does not authorise an agent to publish.

## Branches and workflows

Work happens on `devel`; `main` only receives the owner's merge of a release PR from `devel`.

| Workflow | Trigger | What it does |
|---|---|---|
| `ci.yml` | push to `devel`, PRs not into `main` | Offline gate on Linux x64/arm64 and macOS; real-Docker integration suite; dev installer build with artifact check. |
| `pr-release-checks.yml` | PR `devel` → `main` | Same tests, then **candidate installer zips** for all six targets on native runners, artifact checks, a byte-identical rebuild on Linux, uploaded as workflow artifacts `AI-Trial-Lab-candidate-pr<N>-<runner>` (never a Release). Required check: **Release gate**. |
| `main-package.yml` | push to `main` (the merge) | Reruns the tests, **rebuilds the final zips** from the exact merge SHA, verifies them, and **publishes GitHub Release `v<VERSION>`** with NEWS notes and `SHA256SUMS`, then re-downloads and verifies the public assets. |

A published version is never replaced. If `v<VERSION>` already exists, `main-package` checks
`scripts/changed-since.sh v<VERSION>` and fails when any shipped file changed. To release again,
bump `VERSION` and add the matching `## <version>` section to `NEWS.md`. Versions containing `-` (for example `1.0.0-rc1`) are published as pre-releases.

Configure `main` branch protection to require **Release gate**.

## Build

Requirements: Go 1.24; gcc with a static `libsqlite3.a` for Linux supervisors (statically linked so
the WSL distro and Linux hosts need no extra libraries). macOS releases must be built on macOS.
Cross-compiling `linux-arm64` / `windows-arm64` needs `CC_LINUX_ARM64` (an aarch64 compiler with a
static `libsqlite3`).

```bash
scripts/build-release.sh 1.0.0 linux-amd64 windows-amd64 windows-arm64 linux-arm64   # on Linux
scripts/build-release.sh 1.0.0 darwin-arm64 darwin-amd64                              # on macOS
```

Output in `dist/`: one deterministic zip per platform, named `AI-Trial-Lab-<version>-<target>-<sha7>.zip`,
plus `SHA256SUMS`, `SIZES.txt` and `SIGNING.txt` (which states what was and was not signed). Each zip has a
single top-level folder with that platform's binaries only, an inner `MANIFEST.json` (version, kind, target,
source commit, dirty flag, file hashes) and an inner `SHA256SUMS`. `AILAB_KIND` is `dev`, `candidate` or
`final`. Check zips with `python3 scripts/check_artifact.py dist/*.zip --expect-commit <sha>`.

Signing:

- Windows: `WINDOWS_SIGN_CMD` is invoked with the path of `Start AI Lab.exe`.
- macOS: `MACOS_SIGN_ID` (Developer ID Application) and `MACOS_NOTARY_PROFILE`. Without notarisation,
  Gatekeeper blocks double-click.

The version is injected with `-X .../internal/lab.Version` and, for the Windows stub, `-X main.Version`.
The Windows stub reinstalls the in-distro supervisor whenever the versions differ.

## Qualification checklist (spec §10)

1. `scripts/check.sh --integration` on Linux with Docker Engine ≥ 25.0.5.
2. Real-machine qualification on each advertised host, using **Settings → Run checks** and attaching
   the report: Windows 11 clean and with Docker Desktop present; interrupted bootstrap and reboot;
   macOS on Apple silicon and Intel; Linux.
3. Provider checks (real ChatGPT call, capped OpenRouter key, restart persistence, no fallback) from
   Settings after reviewing the cost.
4. Pin in `deps.json`: the Docker Engine package for the Windows bootstrap (`AILAB_DOCKER_VERSION`),
   and digests for starter recipe images that pass their functional tests. Set `"reviewed": true`
   only then.
5. Run the CPU coordinator spike (spec v1.1 §6) on the reference laptop and record the decision in
   `docs/decisions.md`.
6. Generate the production advisory-feed signing key, add the public key to `lab.AdvisoryKeys`, and
   publish a signed feed.
7. Measure and publish the footprint (spec §10.9): wrapper download per architecture (target < 25 MiB),
   cold and warm downloads, disk after install, and peak temporary disk.
8. Update `NEWS.md` with verified features and known limitations.
