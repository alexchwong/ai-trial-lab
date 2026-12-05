# Release procedure

Owner-controlled. An agent never merges to `main`, tags or publishes.

1. **Develop** on `devel` (one writer) or task branches. `ci.yml` runs on every push to `devel`:
   offline tests, contract validation, the real-Docker sandbox suite and a packaging smoke check.
   No model calls or owner credentials are used in CI.
2. **Candidate.** Open a PR from `devel` into `main`. `pr-release-checks.yml` runs platform tests,
   builds and verifies every installer ZIP (layout, manifest commit, checksums, no credentials),
   runs an installed-launch smoke check, rebuilds byte-identically and uploads the candidate ZIPs as
   workflow artifacts named by PR number and commit.
3. **Owner qualification (Gate E).** The owner downloads the candidate for their Strix, double-clicks
   it, sets up llama.cpp through ATL with a GPU device grant, selects a local GGUF, runs inference in
   ATL's private view, records the manual observations and downloads the report from
   *Settings → Run qualification*. Missing owner run, CPU-only fallback or absent GPU-use evidence
   blocks release. Record the result in `docs/STATUS.md`.
4. **Merge.** The owner merges the qualified PR. `main-package.yml` rebuilds the final ZIPs from the
   event SHA, verifies them, checks byte-identical rebuilds and uploads them with version, manifest,
   provenance and SHA-256. It has no release-write permission and never publishes.
5. **Compare.** Before publishing, compare the final payload with the qualified candidate (manifest
   `files` hashes). Repeat affected owner checks if executable or packaging content changed.
6. **Publish.** Run `publish.yml` manually with the `main-package` run ID and SHA. The `release`
   environment must require the owner's approval. It checks the run (success, `main`, push, SHA),
   refuses an already published version, verifies digests and manifests, publishes those exact bytes
   as `v<VERSION>`, re-downloads them and checks the public hashes.

Configure in the repository settings: a `release` environment with the owner as required reviewer,
and optional signing secrets `WINDOWS_SIGN_CMD`, `MACOS_SIGN_ID`, `MACOS_NOTARY_PROFILE`.
