# AI Trial Lab

AI Trial Lab (ATL) lets you try AI applications on your own computer. Choose an app in Discover, or provide its official URL and a reviewed installation recipe. ATL shows the exact source, permissions and checks before you approve an installation. You can share selected files, keep data when uninstalling and reinstall the exact recorded build later.

Version 0.1.0 is a clean redo of the 1.x lab. It keeps its state in a new location and leaves any 1.x state untouched.

## Installation lifecycle safety

Use the complete rollout candidate archive for current-schema setup. Development
packages marked `safety_test_only` in `MANIFEST.json` are for isolated checks.
Windows verifies the whole extracted package before activating a generation. For a compatible
development installation, Quit AI Trial Lab, extract the new archive into a
separate folder and open **Start AI Lab.exe** there. If startup pauses after
activation, reopen that same verified archive. Incompatible or uncertain lab
state is preserved for inspection.

The Windows x64 acceptance gate exercises the exact ZIP on GitHub-hosted Windows
Server 2025 with real WSL2. See the [unified acceptance checklist](docs/ATL_Installation_Lifecycle_Safety_Checklist_v1.1.md.txt).
Windows 11 desktop behavior, first-time Windows prerequisite installation and
Docker Desktop integration fall outside that hosted coverage. Complete Windows
removal is a separate follow-up.

## Install and launch

Prerequisites:

- **Linux:** Docker Engine 25.0.5 or later.
- **Windows x64:** hardware virtualisation and WSL2. For a new install, choose **Create a dedicated ATL environment** to keep ATL and its Docker engine in a separate WSL distribution. The launcher reuses a saved selection.
- **macOS:** Docker Desktop or another local Docker context.

1. Download the archive for your computer and extract it into a folder you will keep.
2. Double-click **Start AI Lab**. Your browser opens the lab at `lab.localhost`. Opening it again reconnects to the running lab. On Linux, trust the launcher first if your file manager asks (GNOME Files: **Allow Launching**); `./ailab install-desktop-entry` also adds it to the applications menu.
3. Open **Discover** and choose an app. Qdrant has a bundled recipe. Other apps may require an operator-supplied recipe and app-specific configuration. OpenClaw is an optional catalogue entry.
4. Review the sources, permissions and checks, then approve. Source builds show a separate runtime review after the build. **Activity** shows what is running and what needs you.

The illustrated walkthrough is in [docs/Owner_Guide.md.txt](docs/Owner_Guide.md.txt).

On native Linux, start ATL from a completed extraction. The launcher checks the
package contents and matches the manifest digest before reconnecting to a running
supervisor. Run `ailab preflight` to inspect the package identity and resolved paths.

## Quit and reopen

Choose **Quit AI Trial Lab** in the header. ATL closes its management sessions and keeps your settings and files. This stops managed apps and shared web services. If ATL is working, open Activity and wait or use the task's existing cancel control.

Choose **Leave apps running and close ATL** to keep managed apps running when closing the controller. ATL stops unused shared web services.

Closing the browser tab leaves ATL running. Double-click **Start AI Lab** to open a fresh browser session. On Windows, running AI apps may stop when the ATL WSL environment becomes idle.

## Pages

- **My apps:** state, management level (managed, external, shortcut), actual model route, drift and required actions. Start, stop, configure, repair and update apps; **Uninstall (keep data)**, **Uninstall** (also deletes the app's data), **Reinstall** and **Delete retained data**; review and approve plans, follow progress and cancel. These lifecycle actions work even when every model route is disabled. Private apps open in their own interface (see Private mode).
- **Discover:** search the local app shop by name, description, category or use case. Filter by model access or documented compatibility. **Get** opens the app’s installation review. **Find an app for me** searches public project sources after you approve disclosure of the query. **Save** keeps a selected result locally. Use **Add website shortcut** or **Register existing app** for an app you already have.
- **Workspace:** review **Web Research**, see storage measurements, add folders or register an existing model file. **Change access** opens Configure for a ready managed app. For file copies, choose the folders and files, then **Preview** and **Copy**.
- **Settings:** provider records and shared webSpell status. Open **Diagnostics** to export a redacted report, or **Qualification** to collect evidence for a named app.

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
2. Inference for a private app uses a permitted local model endpoint. Private apps run without direct internet access.
3. Public web retrieval happens only through **Web Research**, after you approve the exact text or URL. Approved text leaves this computer and may reveal confidential information even with names removed; it cannot be recalled.

A private web app opens in an isolated browser inside its private network; ATL shows it through its own display, so the app's pages never load in your browser and only the picture and your input cross over. Command-line and API apps keep their verified command and endpoint.

## Model routes and billing

| Route | Notes |
| --- | --- |
| ChatGPT subscription | Sign in through the app that uses the provider. |
| Claude subscription | Experimental: billing basis unknown. Blocked when the policy requires known billing (the default). |
| Local model | Must point at an endpoint served by an ATL-managed app (for example llama.cpp). |
| OpenRouter | Needs a key with a provider-enforced spending cap, read back with the key itself, and a request spend allowance at least as large as the key's remaining cap (a shared key balance is never treated as a per-operation limit). |

No paid route starts enabled. A route is fixed for an operation and never falls back to another. The app controls its own provider sign-in.

## Safety model

- Each managed app runs in one hardened container (no added capabilities, no privilege escalation, read-only root) on its own internal network with no internet unless you approved specific destinations. Approved destinations go through a per-app proxy that rechecks every connection.
- Folders are granted read-only by default; models read-only; app state in private volumes. Private folders are never reachable by an app that has internet access or cloud credentials, and private content is never copied to such an app.
- Web UIs are published only on `127.0.0.1`, and only when you approve it. Nothing is exposed to your LAN.
- ATL records every step before doing it, reconciles after a restart and never replays an uncertain step.

## Limitations in 0.1.0

**ATL 0.1.0 is not fully private.** Approved Web Research queries and URLs leave the machine; search providers and sites can infer a subject from rare details, URL parameters, IP address or timing, and an approval cannot be recalled. Isolation relies on this computer, Docker, the browser image, the broker and the approved local services; a host administrator, a compromised helper or a software defect can expose data. Nothing about a passing qualification implies anonymity, guaranteed de-identification or suitability for confidential clinical material.

- Supports single-container recipes and reviewed Dockerfile or Railpack source builds. Multi-service and native desktop installs are outside this flow.
- Accelerator use is only claimed where it has been qualified; a GPU device can be granted, but acceleration is reported as unverified unless evidence exists.
- External apps and shortcuts are registered at their real management level: no isolation, uninstall or provider-revocation claims.
- Local model routes must use an ATL-managed endpoint; servers running directly on the host are not reachable from the sandbox.
- A hard writable-storage ceiling cannot be enforced on engine volumes and is refused rather than treated as an estimate.
- Private apps cannot use external sign-in, cloud inference or mandatory direct internet access; ATL names the dependency. Native MCP research depends on the app's MCP client; other apps use the Web Research panel.
- The isolated display browser, Web Research search (SearXNG) and local-model compatibility depend on the host and app. The display browser lock is **unqualified** and search is disabled until an ATL-managed SearXNG profile is pinned; page retrieval works without it.
- Exact reinstall needs the recorded digest to be available and the retained data intact.
- Only the platforms recorded in `docs/STATUS.md` are qualified; others are unverified.
- Image downloads show stage and elapsed time.
- In-progress summaries of request-bound actions (display download, provider checks, copies, qualification, sign-in) live in memory and are lost if ATL restarts; re-read the affected page.

## License

See [LICENSE](LICENSE).
