# AI Trial Lab

AI Trial Lab (ATL) lets you try AI applications on your own computer without a terminal. Name an app or paste its official URL; ATL's installer (an OpenClaw instance) researches it from public sources and proposes a plan. You see exactly what it will download, which folders, network destinations and devices it may use, how models are billed and how it will be tested, and nothing happens until you approve that exact plan. You can then use the app, share selected files with it and remove it while keeping its data.

Version 0.1.0 is a clean redo of the 1.x lab. It keeps its state in a new location and leaves any 1.x state untouched.

## Install and launch

Prerequisites:

- **Linux:** Docker Engine 25.0.5 or later.
- **Windows 11:** hardware virtualisation; the launcher prepares WSL and an engine as in 1.x.
- **macOS:** Docker Desktop or another local Docker context.

1. Download the archive for your computer and extract it into a folder you will keep.
2. Double-click **Start AI Lab**. Your browser opens the lab at `lab.localhost`. Opening it again reconnects to the running lab.
3. On first launch ATL shows engine readiness, the OpenClaw download (image, digest, size) and where state is kept. Approve it to start the OpenClaw **installer**. A separate **personal** OpenClaw assistant is optional; create it later from My apps if you want one.
4. In **Settings**, add a model route, sign in or store a capped key, approve the consumer (installer or personal), run **Check connection**, then enable it.

The illustrated walkthrough is in [docs/Owner_Guide.md.txt](docs/Owner_Guide.md.txt).

## Pages

- **My apps:** each app's state, AI provider and warnings, with the action that fits its state (Open, Run, Connection details, Start, Repair, Stop); Configure, Update, Remove and history under **More**. Review and approve plans, request changes, follow progress and cancel. Repair and Update reuse the app's saved checks, provider, folders and limits. Stop and Remove work even when every AI provider is off. Removed apps are listed separately. Private apps open in ATL's own view.
- **Discover:** filter suggestions by category or use, or assess any app by name (website optional). Describe what you want and one everyday test; technical check settings are under Advanced. Add a website shortcut or register an existing app.
- **Workspace:** free space, model and image sizes, folders (create new or use existing), model files (registered in place), which apps can use each folder (approved and observed) and file copies (files listed automatically, Preview → Copy).
- **Settings:** connect an AI provider with guided steps; existing providers with billing, caps and status. Policy and research, diagnostics and **Run qualification** are under Advanced.

## Model routes and billing

| Route | Notes |
| --- | --- |
| ChatGPT subscription | Guided setup: sign in, then one action allows the installation assistant, tests the connection and turns it on only if the test passes. Sign in on the provider's page from inside OpenClaw. A successful reply does not by itself prove subscription billing. |
| Claude subscription | Experimental: billing basis unknown. Blocked when the policy requires known billing (the default). |
| Local model | Must point at an endpoint served by an ATL-managed app (for example llama.cpp). |
| OpenRouter | Needs a key with a provider-enforced spending cap, read back with the key itself, and a request spend allowance at least as large as the key's remaining cap (a shared key balance is never treated as a per-operation limit). |

No paid route starts enabled. A route is fixed for an operation and never falls back to another. Installer charges are shown separately from the app's billing; when the provider does not attribute a charge it is shown as unknown.

## Safety model

- Each managed app runs in one hardened container (no added capabilities, no privilege escalation, read-only root) on its own internal network with no internet unless you approved specific destinations. Approved destinations go through a per-app proxy that rechecks every connection.
- Folders are granted read-only by default; models read-only; app state in private volumes. Private folders are never reachable by an app that has internet access or cloud credentials; copy a reviewed file instead.
- Web UIs are published only on `127.0.0.1`, and only when you approve it. Nothing is exposed to your LAN.
- ATL records every step before doing it, reconciles after a restart and never replays an uncertain step.

## Limitations in 0.1.0

- Installs one prebuilt, digest-pinned container per app. Multi-service apps, source builds and native desktop installs get an assessment explaining the limitation.
- Accelerator use is only claimed where it has been qualified; a GPU device can be granted, but acceleration is reported as unverified unless evidence exists.
- External apps and shortcuts are registered at their real management level: no isolation, uninstall or provider-revocation claims.
- The OpenClaw CLI contract and digest lock in this build are **unqualified**; bootstrap discloses this and asks you to acknowledge it (see `docs/STATUS.md`).
- Local model routes must use an ATL-managed endpoint; servers running directly on the host are not reachable from the sandbox.
- A hard writable-storage ceiling cannot be enforced on engine volumes and is refused rather than treated as an estimate.
- Only the platforms recorded in `docs/STATUS.md` are qualified; others are unverified.

## License

See [LICENSE](LICENSE).
