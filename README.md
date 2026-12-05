# AI Trial Lab

Try AI applications on your own laptop without a terminal. Double-click **Start AI Lab**, connect a provider on its own sign-in page, and install apps from a plan you review: where each app runs, how it is billed, what it can read or write, and what it downloads. You can copy results between apps and remove a trial while keeping its outputs.

The lab has two configurations:

- **Cloud** (default): apps use a provider you connect. No model weights are downloaded.
- **Cloud + private**: adds a local model on an isolated network with no internet access, and a separate private workspace.

A conversation never switches routes on its own, and no route falls back to another.

## Quick start (AI Trial Lab 1.0.0-rc1)

**Prerequisites**

- **Windows 11:** hardware virtualisation enabled. The lab installs WSL if needed, which asks for administrator permission once and needs one restart. It reuses Docker Desktop or an existing working engine if you have one; otherwise it sets up its own engine in a dedicated Linux environment.
- **macOS:** Docker Desktop, or another working local Docker context. The lab offers guided installation of Docker Desktop and shows its size and terms first.
- **Linux:** Docker Engine with Compose v2.
- **Private mode:** Docker Engine 25.0.5 or later.

**Install and run**

1. Download the archive for your computer from the releases page and extract it into a folder you will keep.
2. Double-click **Start AI Lab**. On Linux, your file manager may ask you to allow launching the first time.
3. Your browser opens the lab at `lab.localhost`. Double-clicking again later just reopens the page.

The step-by-step owner guide is in [docs/Owner_Guide.md.txt](docs/Owner_Guide.md.txt).

## Providers and billing

Configure providers in **Settings → Providers**.

| Route | How it works |
|---|---|
| ChatGPT plan | Each app signs in on OpenAI's own page. No automatic paid fallback. |
| OpenRouter | Off until you add a dedicated key with a spending limit. The lab reads the limit back with the key and refuses keys without one. One key per paid app. |
| Claude plan | **Experimental.** Anthropic's billing for plans used through third-party agents changed during 2026 and may be charged as extra usage. Off unless you acknowledge this. |
| Local | Runs on your computer. Makes no provider requests. |

The top bar shows the active routes and the remaining OpenRouter cap. A reading that is not available is shown as "unavailable", never as zero.

## Features

- **Apps:** a catalogue with per-feature compatibility (compatible, partially compatible, unknown, incompatible), plus **Assess an app by URL** for apps not in the catalogue. Every install, update and removal goes through a plan you approve. Progress shows each step, and failures offer **Retry** or **Clean up**.
- **Folders & storage:** **Send to app…** copies files with a preview and a receipt. The **Who can access what** table shows each app's live access. Storage shows shared and unique image sizes and folder totals.
- **Private:** import an existing GGUF model, chat with it through a local relay, and run a fixed extraction workflow that reads from the Private Inbox. Copying private files to a cloud folder always needs your approval.
- **Activity:** every operation with its steps, plus an audit log.
- **Settings:** providers, models, **Run checks** (one downloadable report) and redacted diagnostics.

Starter catalogue: OpenClaw, Hermes Agent, Private local model (llama.cpp), Node-RED, Obsidian, Zotero, LM Studio, Unsloth Studio and Google NotebookLM.

## Supported platforms and limitations

- Release targets: Windows 11 (x64, ARM64), macOS (Apple silicon, Intel) and Linux (x64). Claims are made per tested host, app version, route and feature. See [NEWS.md](NEWS.md) for what each release has verified.
- Isolation applies to apps the lab runs in containers. Native apps run as your user account and can read everything the lab stores, including keys and the private workspace. Their plans say so before you approve.
- LM Studio is labelled **Local backend**, not verified private.
- GPU training features show as unavailable on CPU-only computers.
- On Windows, deleting lab files frees space inside the lab's Linux disk first. Windows free space may not grow until that disk is compacted, and the lab does not compact it automatically.
- Policy-managed computers: if IT policy blocks a prerequisite, the lab says which one and does not work around it.

## Documentation

| Document | Contents |
|---|---|
| [docs/Owner_Guide.md.txt](docs/Owner_Guide.md.txt) | Illustrated owner walkthrough |
| [docs/AI_Trial_Lab_Technical_Specification_v1.1.md.txt](docs/AI_Trial_Lab_Technical_Specification_v1.1.md.txt) | The specification this implements |
| [docs/architecture.md](docs/architecture.md) | Component map and behaviour contracts |
| [NEWS.md](NEWS.md) | Changes by release |
| [DEVEL.md](DEVEL.md) | Directives for developing and maintaining the repository |

## License

MIT. See [LICENSE](LICENSE).
