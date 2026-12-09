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
3. **Candidate qualification (Gate E, spec v1.4 §9).** The approved OpenClaw amendment
   also requires A1 (real installation) and A2 (real agent transport against a controlled local
   endpoint) on the required Linux matrix and A3 on genuine provider routes. Check `docs/STATUS.md`
   for pending evidence. Record a separate result for OpenClaw.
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
4. **Merge.** The owner reviews the recorded evidence, decides which configurations and accelerator
   claims the release states, and merges the qualified PR. `main-package.yml` rebuilds the final ZIPs from the
   event SHA, verifies them, checks byte-identical rebuilds and uploads them with version, manifest,
   provenance and SHA-256. It has no release-write permission and never publishes.
5. **Compare.** Before publishing Windows x64 installation and lifecycle claims, match the raw final ZIP
   and exact manifest SHA-256 to their hosted acceptance receipt. A rebuild, repack or signing change
   needs acceptance on its own distributable bytes. Record any future publication integration required
   to produce that evidence. For other configuration claims, compare the final payload with the
   qualified candidate (manifest `files` hashes) and repeat affected checks if content changed.
6. **Publish.** Run `publish.yml` manually with the `main-package` run ID and SHA. The `release`
   environment must require the owner's approval. It checks the run (success, `main`, push, SHA),
   refuses an already published version, verifies digests and manifests, publishes those exact bytes
   as `v<VERSION>`, re-downloads them and checks the public hashes.

Configure in the repository settings: a `release` environment with the owner as required reviewer,
and optional signing secrets `WINDOWS_SIGN_CMD`, `MACOS_SIGN_ID`, `MACOS_NOTARY_PROFILE`.
