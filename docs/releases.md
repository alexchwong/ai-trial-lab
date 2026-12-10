# Release procedure

Owner-controlled. An agent never merges to `main`, tags or publishes.

1. **Develop** on `devel` with one writer. `ci.yml` runs on every push to `devel`:
   offline tests, contract validation, the real-Docker sandbox suite and a packaging smoke check.
   No model calls or owner credentials are used in CI.
2. **Candidate.** Open a PR from `devel` into `main`. `pr-release-checks.yml` runs platform tests,
   builds and verifies every installer ZIP (layout, manifest commit, checksums, no credentials),
   checks authenticated Quit, relaunch and SIGTERM on each extracted Linux and macOS package, rebuilds byte-identically
   and uploads the candidate ZIPs as
   workflow artifacts named by PR number and commit.
3. **Candidate qualification.** On the exact candidate commit, require the pinned BuildKit
   worker, deterministic Dockerfile and Railpack acquisition, Qdrant verification, exact reinstall
   and shared webSpell readiness on Linux amd64 and arm64. OpenClaw is an optional catalogue app.
   For the Windows x64 installation and lifecycle claim, require the passing hosted
   `windows-qualification` receipt for the exact deliverable ZIP and manifest, plus
   final-SHA shared checks and independent audit. See [Windows Part B v1.2](ATL_Installation_Lifecycle_Safety_Windows_Spec_v1.2.md.txt).
   For other configuration and device claims, the owner or a tester runs the packaged candidate,
   completes the CPU baseline lifecycle through the normal UI with a small CPU app, and collects
   evidence in *Settings → Run qualification* naming that app, then downloads the report. Each
   accelerator claim is qualified separately on its configuration with an app holding a device grant
   and a supported evidence adapter. A missing or failed CPU baseline blocks that configuration's
   claim; a missing accelerator result leaves only that accelerator claim unqualified. Record results
   per configuration in `docs/STATUS.md`.
4. **Merge.** The owner reviews the recorded evidence, decides which configuration and
   accelerator claims to make, and merges the qualified PR. On the resulting `main` SHA,
   `main-package.yml` builds the Linux amd64 and arm64 rollout ZIPs with their pinned
   dependencies. It checks byte-identical packaging and runs deterministic installation and
   lifecycle acceptance on those ZIPs. macOS builds continue as advisory artifacts.
5. **Qualify the Windows distributable.** On the same `main` SHA, `windows-host.yml` builds
   one Windows x64 rollout ZIP with OverlayFS and runs the full fresh, dedicated and existing
   WSL routes. If signing is configured, it happens before the archive is built. The aggregate
   receipt identifies the exact ZIP and manifest and binds the latest passing route attempts
   and prerequisite jobs to the original package artifact.
6. **Publish.** Run `publish.yml` manually with the successful `main-package` run ID, the
   successful Windows qualification run ID and their common SHA. The owner approves the
   `release` environment. The workflow verifies both run identities, the exact Linux rollout
   ZIPs and the Windows receipt against the selected main SHA. It downloads the Windows ZIP
   by the receipt's immutable artifact ID and compares both hashes. It publishes those three
   archives as `v<VERSION>` and re-downloads them to verify the public hashes. A rebuilt or
   re-signed Windows ZIP needs its own passing hosted receipt.

Configure the repository's `release` environment with the owner as required reviewer.
Optional signing secrets are `WINDOWS_SIGN_CMD`, `MACOS_SIGN_ID` and `MACOS_NOTARY_PROFILE`.
