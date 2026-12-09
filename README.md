# AI Trial Lab

AI Trial Lab (ATL) lets you try AI applications on your own computer without a terminal. Name an app or paste its official URL; ATL's installer (an OpenClaw instance) researches it from public sources and proposes a plan. You see exactly what it will download, which folders, network destinations and devices it may use, how models are billed and how it will be tested, and nothing happens until you approve that exact plan. You can then use the app, share selected files with it, uninstall it while keeping its data, reinstall exactly that version later, or delete it completely.

Version 0.1.0 is a clean redo of the 1.x lab. It keeps its state in a new location and leaves any 1.x state untouched.

## Installation lifecycle safety development builds

Packages marked `safety_test_only` in `MANIFEST.json` are for development and qualification work
in an isolated test environment. The native Linux qualification archive exercises schema-3 lab
ownership, exact cleanup reviews and graceful Stop all on a bound disposable Docker engine.
Migration for a working lab remains gated on independent qualification and owner approval.
The Windows launcher stages and verifies the whole package in WSL before switching.
For a qualified upgrade, choose **Quit AI Trial Lab** in the old build, extract the
complete new archive into a separate folder, then open **Start AI Lab** there.
If startup asks you to retry, reopen that same verified archive. Windows 11 WSL2
qualification and normal rollout approval are still open. To run qualification
on a Windows 11 x64 laptop, double-click **Qualify Windows 11.cmd** in the
repository and select an official English Windows 11 Pro or Enterprise x64 ISO.
Explorer selects the diagnostic ZIP for review. [Qualification guide](DEVEL.md#installation-lifecycle-safety)
See the [unified acceptance checklist](docs/ATL_Installation_Lifecycle_Safety_Checklist_v1.1.md.txt).

## Install and launch

Prerequisites:

- **Linux:** Docker Engine 25.0.5 or later.
- **Windows 11:** hardware virtualisation; the launcher prepares WSL and an engine as in 1.x.
- **macOS:** Docker Desktop or another local Docker context.

1. Download the archive for your computer and extract it into a folder you will keep.
2. Double-click **Start AI Lab**. Your browser opens the lab at `lab.localhost`. Opening it again reconnects to the running lab. On Linux, trust the launcher first if your file manager asks (GNOME Files: **Allow Launching**); `./ailab install-desktop-entry` also adds it to the applications menu.
3. On first launch ATL shows engine readiness. **Review required download** shows the OpenClaw download (size, image, digest) and where state is kept; nothing is downloaded until you approve it, which starts the OpenClaw **installer**. A separate **personal** OpenClaw assistant is optional; create it later from My apps if you want one.
4. **Connect AI** (or **Settings → Connect an AI provider**) guides you through choosing a provider and its exact model identifier, signing in or storing a capped key, allowing the installation assistant, a consented test message and turning it on. Paid and experimental providers are turned on separately.
Long actions show a status row (activity · current stage · elapsed) where they start, and **Activity** in the header lists running work, what needs you and recent outcomes on every page. Counts and sizes are shown only where ATL observes them; nothing is cancelled by navigating away.

5. In **Discover**, describe what you want the app to do and one everyday test (what to try, what should happen); the installation assistant turns it into an automatic check. Configure, Repair and Update reuse the app's saved settings.

The illustrated walkthrough is in [docs/Owner_Guide.md.txt](docs/Owner_Guide.md.txt).

On native Linux, start ATL from a completed extraction. The launcher checks the
package contents and matches the manifest digest before reconnecting to a running
supervisor. Run `ailab preflight` to inspect the package identity and resolved paths.

## Quit and reopen

Choose **Quit AI Trial Lab** in the header. ATL closes its management sessions and keeps your settings and files. Apps may continue to run. To stop one first, choose **Stop** in My apps. If ATL is working, open Activity and wait or use the task's existing cancel control.

Choose **Leave apps running and close ATL** to retain the running installation assistant and search service when closing the controller.

Closing the browser tab leaves ATL running. Double-click **Start AI Lab** to open a fresh browser session. On Windows, running AI apps may stop when the ATL WSL environment becomes idle.

## Pages

- **My apps:** state, management level (managed, external, shortcut), actual model route, drift and required actions. Start, stop, configure, repair and update apps; **Uninstall (keep data)**, **Uninstall** (also deletes the app's data), **Reinstall** and **Delete retained data**; open the installer conversation, review and approve plans, follow progress and cancel. These lifecycle actions work even when every model route is disabled. Private apps open in their own interface (see Private mode).
- **Discover:** search the local app shop by name, description, category or use case. Filter by model access or documented compatibility. **Get** opens the ordinary assessment form. With a working public installer route and search enabled, **Find an app for me** checks public project sources after you approve the route and disclosure. **Save** keeps a selected result locally. Use **Add website shortcut** or **Register existing app** for an app you already have.
- **Workspace:** review **Web Research**, see storage measurements, add folders or register an existing model file. **Change access** opens Configure for a ready managed app. For file copies, choose the folders and files, then **Preview** and **Copy**.
- **Settings:** model routes, the **private installer** and isolated display setup. Open **Policy and research** for optional name lookup, **Diagnostics** to export a redacted report, or **Qualification** to collect evidence for a named app.

## Uninstall, reinstall and delete

- **Uninstall (keep data)** removes the app's verified container, helpers and network. It can also remove a verified ATL-acquired image when no app, container or unfinished operation needs it. It keeps settings, data, and the exact verified version for reinstall.
- **Reinstall** recreates the app under the same ID from that exact digest and attaches the original data volumes. It never substitutes a newer version or creates an empty store; a missing digest, volume or grant is shown as a blocked reason.
- **Uninstall** and **Delete retained data** first show the exact targets, what is preserved (shared images, model files, named folders, anything ATL cannot prove is the app's own) and an estimate of reclaimable space. You confirm by typing the app's name; the confirmation is single-use, expires after 15 minutes and is refused if anything changed.
- Results report logical bytes removed separately from measured storage reclaimed (or “unknown”). If a removal stops part-way, the app shows **Cleanup incomplete** with what remains and one **Retry cleanup** action; nothing is replayed blindly.
- Deleted data cannot be recovered by ATL. Keep an independent backup of anything you may need.

Managed app Stop waits for an observed exit. An incomplete stop preserves the container and its
data. A failed update can block the prior runtime from starting if the candidate could have
changed shared data.

## Private mode

**ATL 0.1.0 is not fully private.** Private mode restricts where an app can send data and run inference:

1. Its documents, prompts, history and outputs stay inside the private boundary: no internet, no cloud credentials, no copies to Cloud apps or non-private folders.
2. Inference and AI-assisted private setup use only an ATL-managed local model endpoint. Private plans are made by a separate, local-only **private installer**; private context is never sent to a cloud installer.
3. Public web retrieval happens only through **Web Research**, after you approve the exact text or URL. Approved text leaves this computer and may reveal confidential information even with names removed; it cannot be recalled.

First setup: install a local model service through the ordinary install (public inputs only), then in **Settings → Private installer and display** make it the private endpoint, add a Local route to it and use that route for private requests.

A private web app opens in an isolated browser inside its private network; ATL shows it through its own display, so the app's pages never load in your browser and only the picture and your input cross over. Command-line and API apps keep their verified command and endpoint.

## Model routes and billing

| Route | Notes |
| --- | --- |
| ChatGPT subscription | Sign in on the provider's page from inside OpenClaw. A successful reply does not by itself prove subscription billing. |
| Claude subscription | Experimental: billing basis unknown. Blocked when the policy requires known billing (the default). |
| Local model | Must point at an endpoint served by an ATL-managed app (for example llama.cpp). |
| OpenRouter | Needs a key with a provider-enforced spending cap, read back with the key itself, and a request spend allowance at least as large as the key's remaining cap (a shared key balance is never treated as a per-operation limit). |

No paid route starts enabled. A route is fixed for an operation and never falls back to another. Installer charges are shown separately from the app's billing; when the provider does not attribute a charge it is shown as unknown.

## Safety model

- Each managed app runs in one hardened container (no added capabilities, no privilege escalation, read-only root) on its own internal network with no internet unless you approved specific destinations. Approved destinations go through a per-app proxy that rechecks every connection.
- Folders are granted read-only by default; models read-only; app state in private volumes. Private folders are never reachable by an app that has internet access or cloud credentials, and private content is never copied to such an app.
- Web UIs are published only on `127.0.0.1`, and only when you approve it. Nothing is exposed to your LAN.
- ATL records every step before doing it, reconciles after a restart and never replays an uncertain step.

## Limitations in 0.1.0

**ATL 0.1.0 is not fully private.** Approved Web Research queries and URLs leave the machine; search providers and sites can infer a subject from rare details, URL parameters, IP address or timing, and an approval cannot be recalled. Isolation relies on this computer, Docker, the browser image, the broker and the approved local services; a host administrator, a compromised helper or a software defect can expose data. Nothing about a passing qualification implies anonymity, guaranteed de-identification or suitability for confidential clinical material.

- Installs one prebuilt, digest-pinned container per app. Multi-service apps, source builds and native desktop installs get an assessment explaining the limitation.
- Accelerator use is only claimed where it has been qualified; a GPU device can be granted, but acceleration is reported as unverified unless evidence exists.
- External apps and shortcuts are registered at their real management level: no isolation, uninstall or provider-revocation claims.
- The OpenClaw CLI contract and digest lock in this build are **unqualified**; bootstrap discloses this and asks you to acknowledge it (see `docs/STATUS.md`).
- Local model routes must use an ATL-managed endpoint; servers running directly on the host are not reachable from the sandbox.
- A hard writable-storage ceiling cannot be enforced on engine volumes and is refused rather than treated as an estimate.
- Private apps cannot use external sign-in, cloud inference or mandatory direct internet access; ATL names the dependency. Native MCP research depends on the app's MCP client; other apps use the Web Research panel.
- The isolated display browser, Web Research search (SearXNG) and local-model compatibility depend on the host and app. The display browser lock is **unqualified** and search is disabled until an ATL-managed SearXNG profile is pinned; page retrieval works without it.
- Exact reinstall needs the recorded digest to be available and the retained data intact.
- Only the platforms recorded in `docs/STATUS.md` are qualified; others are unverified.
- Image downloads show stage and elapsed time, not bytes transferred. Live subscription sign-in instructions depend on the unqualified OpenClaw login flow; if it offers none, sign-in is reported as unsupported.
- In-progress summaries of request-bound actions (display download, provider checks, copies, qualification, sign-in) live in memory and are lost if ATL restarts; re-read the affected page.

## License

See [LICENSE](LICENSE).
