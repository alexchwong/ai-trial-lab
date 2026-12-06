"""Build spec v1.4 from v1.3 by targeted, labelled replacements.

Every edit is tagged with the decision it implements:
  D1 reference machine / build path removed
  D2 per-configuration release qualification
  D3 attribution to Alex C H Wong
  D4 personal instance opt-in, declared launch target, billing by route kind
  REV revision header, dispositions and change log
Each `old` string must occur exactly once in the input.
"""
import sys

src, dst = sys.argv[1], sys.argv[2]
s = open(src, encoding="utf-8").read()

EDITS = [
("REV", "# AI Trial Lab redo — implementation specification v1.3\n\n**Target release 0.1.0 · 5 December 2026 · Supersedes technical specification v1.2**",
        "# AI Trial Lab redo — implementation specification v1.4\n\n**Target release 0.1.0 · 6 December 2026 · Supersedes technical specification v1.3**"),

# ---- D1: reference machine and conditional build path ----
("D1", "| Reference hardware | Owner’s Strix Halo. Qualify the actual OS and engine combination used. Prefer a supported Vulkan build of llama.cpp. A different backend requires the owner’s explicit choice before adding drivers or dependencies. No comparative benchmark or tokens-per-second threshold. |",
       "| Hardware and acceleration | No reference machine. The CPU path is the baseline on every supported configuration. Accelerators are optional, granted per named device and claimed only for configurations where they were qualified (§9). Qualify the actual OS and engine combination used. A different backend requires the owner’s explicit choice before adding drivers or dependencies. No comparative benchmark or tokens-per-second threshold. |"),
("D1", "Defer multi-service installation and general source builds. Add the bounded source-build path in §4 only if the Strix qualification requires it. Register",
       "Defer multi-service installation and all source builds. Register"),
("D1", "The optional Strix build path uses a disposable build container under the same supervisor-controlled boundary. ", ""),
("D1", " Confine any build-time write authority to the disposable environment.", ""),
("D1", " An immutable commit is also allowed for source in the conditional Strix build path.", ""),
("D1", "If the prebuilt-image check for Strix in §9 shows that a local build is necessary, enable fetch_source and run_build for that qualified path. Approval binds pinned base image, pinned source and dependencies, approved download destinations, build argv and resource limits. Run the build in a disposable container with no app data, host control access or GPU device grant. Record the produced image digest before runtime creation. Runtime uses the same single-container lifecycle. Plans for other apps requiring builds return an unsupported-method assessment.",
       "Plans requiring a source build return an unsupported-method assessment; no build step is executed."),
("D1", "fetch_source and run_build are valid only when the conditional Strix build path is enabled.",
       "fetch_source and run_build are reserved and always rejected in 0.1.0."),
("D1", "For example, the Strix test runs inference through ATL’s own UI against the named llama.cpp endpoint.",
       "For example, a private inference test runs through ATL’s own UI against the app’s named endpoint."),
("D1", "| Device exposure | Supervisor maps the selected GPU to only the required render/device nodes for the qualified backend. Verify mappings at runtime. Failure to expose the device blocks GPU qualification. CPU-only use may be reported as such for apps whose requested features permit it. |",
       "| Device exposure | Supervisor maps a granted device to only the required render/device nodes for the selected backend. Verify mappings at runtime. Failure to expose the device blocks that accelerator’s qualification. CPU-only use may be reported as such for apps whose requested features permit it. |"),
("D1", " Record the intended Strix Vulkan device path and check available prebuilt images and hardware prerequisites. Require an early hardware check only if the Docker backend choice depends on it.", ""),
("D1", "The feasibility trial and the owner’s Strix run are pending.",
       "The feasibility trial and candidate qualification are pending."),
("D1", "| R5. Release size and qualification timing | Accept | Prove prebuilt single-container installs first. Build from source only if the Strix reference workload requires it. Keep the packaged owner GPU run mandatory. |",
       "| R5. Release size and qualification timing | Accept | Prove prebuilt single-container installs first. Defer source builds. Qualify packaged candidates per configuration (§9). |"),

# ---- D2: per-configuration release qualification ----
("D2", "| E. Package and owner qualification | Build commit-identified candidate ZIPs. Determine whether a suitable pinned prebuilt Vulkan image is usable for accelerated llama.cpp on the owner’s configuration. If no candidate meets the documented GPU and boundary requirements, or observed device support fails despite a working host/runtime path, enable and qualify the bounded build path in §4. Owner double-clicks the packaged candidate on their Strix, uses ATL to set up llama.cpp, selects a local GGUF and runs inference through ATL’s first-party UI. Capture successful output and runtime evidence of actual GPU work, such as identified Strix device plus nonzero model layers offloaded. Also verify offline denial, explicit local endpoint access, persistent login, rejection of unknown subscription billing, private-repair release controls and denial of ATL secrets and sibling private state. Use a benign private fixture to verify that the browser view renders it locally and cannot execute an app-supplied page or load remote assets, and that a cloud-capable consumer can receive only the approved exact copy. | Missing owner run, CPU-only fallback, or absent GPU-use evidence blocks release. Record other platforms as unqualified until tested. |",
       "| E. Package and candidate qualification | Build commit-identified candidate ZIPs. For each configuration claimed for release, the owner or a tester runs the packaged candidate, completes the CPU baseline lifecycle with a small CPU app and records evidence naming that app. Verify offline denial, explicit local endpoint access, persistent login, rejection of unknown subscription billing, private-repair release controls and denial of ATL secrets and sibling private state. Use a benign private fixture to verify that the browser view renders it locally and cannot execute an app-supplied page or load remote assets, and that a cloud-capable consumer can receive only the approved exact copy. Qualify each accelerator claim separately on its configuration: an app holding a device grant, observed device mapping and runtime evidence of work on that device from a supported backend adapter. | A missing or failed CPU baseline blocks the release claim for that configuration. A missing accelerator result leaves only that accelerator claim unqualified. Record untested configurations as unqualified. |"),
("D2", "| F. Owner-controlled release | Owner qualifies candidate and approves merge separately from publication.",
       "| F. Owner-controlled release | Owner reviews the recorded evidence, decides which configurations and accelerator claims the release states, and approves merge separately from publication."),
("D2", "**One owner report.** Provide a Run qualification action in Settings and a single downloadable redacted JSON report. Guide the owner through launching the app, choosing a local model and completing any required interactive sign-in. Gather software version, candidate SHA and archive digest, OS, engine, driver, device, backend, llama.cpp build, model identifier, requested route, actual observation, pass/fail/blocked/untested per check, timestamps and redacted error detail. Display any manual observation explicitly. Keep tokens, private excerpts and model weights out of the report. An owner can return that one file for interpretation. Use a fresh benign prompt and a non-sensitive fixture.",
       "**One evidence report.** Provide a Run qualification action in Settings and a single downloadable redacted JSON report. The tester names the tested app. Guide the tester through launching the app and completing any required interactive sign-in. Gather software version, candidate SHA and packaged-manifest digest (archive digest when the archive is supplied), OS, engine, device resources, the tested app’s runtime and route, requested features, actual observation, pass/fail/blocked/untested per check, timestamps and redacted error detail; for an accelerator claim add the granted device and the backend adapter’s evidence. Display any manual observation explicitly. Keep tokens, private excerpts and model weights out of the report. Use a fresh benign prompt and a non-sensitive fixture."),
("D2", "Use offline CI for repeatable checks and the packaged owner test for claims that depend on real hardware or account access.",
       "Use offline CI for repeatable checks and packaged-candidate evidence for claims that depend on real hardware or account access."),

# ---- D3: attribution ----
("D3", "Follow the owner’s existing commit authorisation policy and identify work performed on behalf of alexchwong.",
       "Follow the owner’s existing commit authorisation policy. ATL is authored by Alex C H Wong; attribute his work, including work done with AI assistants, to him, recording an assistant only through the co-author trailer its tool requires."),

# ---- D4: personal opt-in, declared launch target, billing by route kind ----
("D4", "Pull the official OpenClaw image by resolved digest, record version and digest, start separate instances, then verify readiness.",
       "Pull the official OpenClaw image by resolved digest, record version and digest, start the installer instance, then verify readiness. Create the separate personal instance only on the owner’s first explicit use, after its own approval."),
("D4", "4. **Personal OpenClaw** has its own state, credentials and UI.",
       "4. **Personal OpenClaw**, once the owner creates it, has its own state, credentials and UI."),
("D4", "Launch personal OpenClaw or an app.",
       "Launch personal OpenClaw (offering to create it on first use) or an app at its declared launch target."),
("D4", "| Proposal | schema_version, request_id, revision, evidence, resolved_artifacts, steps, grants, limits, estimates, checks, retention, recovery.",
       "| Proposal | schema_version, request_id, revision, evidence, resolved_artifacts, steps, grants, limits, estimates, checks, retention, recovery, launch. Launch declares the interface (web, API or CLI) with its service and port name and path, or argv for CLI; a passing check must exercise it, and port names carry no meaning."),
("D4", "Launch references a verified service, sandboxed argv entry point, owner-selected existing launcher or reviewed HTTPS URL.",
       "Launch references the declared and verified service target, sandboxed argv entry point, owner-selected existing launcher or reviewed HTTPS URL."),
("D4", "Treat Claude as experimental while billing is uncertain.",
       "Treat Claude as experimental while billing is uncertain. Billing determinacy is a documented per-route-kind default (ChatGPT subscription, local and capped OpenRouter determinate; Claude subscription indeterminate); changing a default requires a spec revision citing current official evidence."),

# ---- REV: dispositions ----
("REV", "| R5. Release size and qualification timing | Accept | Prove prebuilt single-container installs first. Defer source builds. Qualify packaged candidates per configuration (§9). |",
        "| R5. Release size and qualification timing | Accept | Prove prebuilt single-container installs first. Defer source builds. Qualify packaged candidates per configuration (§9). |\n"
        "| G1. One computer as reference architecture | Accept | Removed the reference machine and conditional build path; CPU baseline; accelerators optional and qualified per configuration. |\n"
        "| G2. Release qualification tied to one machine | Accept | Gate E accepts owner or tester evidence per configuration; a missing accelerator result leaves only that claim unqualified. |\n"
        "| G3. Attribution | Accept | Work is attributed to its author, Alex C H Wong. |\n"
        "| G4. Personal instance, launch target, billing basis | Accept | Personal instance opt-in; proposals declare a verified launch target; billing determinacy is a documented per-route-kind default. |"),
]

for tag, old, new in EDITS:
    n = s.count(old)
    if n != 1:
        sys.exit(f"{tag}: expected exactly one occurrence, found {n}: {old[:80]!r}")
    s = s.replace(old, new)

s += """
## 🟪 Change log v1.3 → v1.4

Only these owner decisions changed; all other text is unchanged from v1.3.

1. **Reference machine removed:** no reference computer or backend; CPU baseline; accelerators optional and qualified per configuration; conditional source-build path removed (`fetch_source`, `run_build` reserved and rejected).
2. **Per-configuration release qualification:** Gate E accepts owner or tester evidence per configuration; accelerator claims qualified separately; evidence report is generic (names the tested app; no machine-specific fields).
3. **Attribution:** work is attributed to its author, Alex C H Wong.
4. **Smaller behaviours:** personal OpenClaw instance is opt-in; proposals declare a launch target that verification exercises; billing determinacy is a documented per-route-kind default.
"""
s += """
## 🟪 Superseded by the lifecycle and private parity amendment

`ATL_Lifecycle_and_Private_Parity_Spec_0.1.0.md.txt` (reviewed revision, owner-approved for implementation) amends this contract for 0.1.0 and takes precedence where they differ:

- §5 removal and retained-data deletion → amendment §2 (uninstall keeping data, uninstall, exact reinstall, inventory-bound previews, Cleanup incomplete).
- §2.2 and §6 release of reviewed private payloads to a cloud installer, exact-copy disclosure to cloud-capable consumers, and cloud repair of private content → removed by amendment §3; private planning uses a local-only private installer.
- §6 ATL-owned private views and typed local calls (synthetic chat) → amendment §4 original interfaces (isolated display, verified CLI and API).
- §9 Gate E private-render, exact-copy disclosure and private cloud-repair clauses → amendment §8 (`private_native_interface`, `private_to_cloud_denied`, `private_installer_local_only`).
"""
open(dst, "w", encoding="utf-8").write(s)
print(f"applied {len(EDITS)} edits")
