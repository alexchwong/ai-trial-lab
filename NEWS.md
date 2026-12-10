# News

## Deterministic Installation and Shared webSpell v1.4 development

- After Quit, the Windows launcher cancels its readiness check when the supervisor exits.

## Deterministic Installation and Shared webSpell v1.1 development

- ATL installs apps without an OpenClaw bootstrap or a model provider.
- OpenClaw is an optional app in Discover.
- Reviewed Dockerfile and Railpack builds require runtime approval before starting the app.

## Installation Lifecycle Safety v1.2 development

- New Windows installs recommend a dedicated ATL environment in WSL2.
- Fresh rollout candidates create current metadata and claim the selected engine during setup.
- Compatible current-schema installations keep their selected environment and lab identity.
- The hosted Windows gate records acceptance for the exact downloadable candidate ZIP.

## Installation Lifecycle Safety v1.1 development

- The disposable Linux candidate binds one metadata root to a verified Docker lab claim.
- Failed first installs have separate keep-data and discard reviews.
- Failed updates block the previous runtime when a candidate may have written shared data.
- The header offers Stop all, and Settings supports cache review, engine reconnect and whole-lab removal.
- Windows stages and verifies complete WSL packages before activation and keeps the previous verified generation.
- Windows retries the same failed activation and preserves damaged generation evidence.
- Ordinary schema-3 migration remains gated. See the [acceptance evidence](docs/ATL_Installation_Lifecycle_Safety_Checklist_v1.1.md.txt).

## 0.1.0

- New ATL containers request Docker log rotation with three files of up to 10 MB.
- File transfers stop when a journal write fails and preserve already published files.
- Installation and lifecycle workers pause if ATL cannot write their intent or result.
- Managed app Stop checks for exit, and uninstall preserves runtimes whose stop remains unconfirmed.
- Failed updates preserve candidate runtimes and block prior runtimes from starting against potentially changed data.
- An isolated Firefox display waits for its browser to exit. ATL checks the recorded profile writer before launching its replacement.
- ATL preserves an app’s borrowed images and refuses to remove a same-name helper or network whose recorded identity differs.
- Leave-running Quit keeps the current installation assistant and search service available when the controller closes.
- Leave-running Quit lists unresolved browser and research sessions before asking whether to close anyway.

- Discover adds app cards with compatibility filters, public app discovery and locally saved results.
- My apps shows verified runtime status, prominent launch actions and a management menu.

- Setup now installs the official OpenClaw SearXNG search plugin, verified and offline, into the
  installation assistant only. Approval covers the whole plan, and changed plugin files block the
  assistant until setup is approved again.
- Setup also starts ATL's own search service and checks a real search before finishing. Finding
  apps by name searches only through it. Turning search off disconnects it at once, and the lab
  stays usable with known official URLs. Quit stops the assistant and the search service; reopening
  the lab restarts them.

- Quit AI Trial Lab from the header. Reopen it with Start AI Lab.
- Setup reports an exited gateway promptly with bounded, redacted diagnostic details.

- Approving setup shows live progress immediately; approval no longer reappears or needs a second click.
- Header Activity shows running work, what needs you and recent outcomes on every page.
- Long actions show their current stage and elapsed time; copies and checks show observed counts.
- Subscription sign-in instructions appear while the login waits, only in the session that started it.
- Actions in progress lock conflicting controls; lost responses show outcome unknown and are never resent.
- The Linux launcher works from folders with spaces or special characters; the menu entry is quoted correctly.

- Clean redo: assess any app by name or official URL; OpenClaw researches and proposes a plan.
- Approve an exact plan revision showing downloads, folders, network, devices, costs, retained data and tests.
- Apps run in one hardened container on a private network, with allowlisted egress through a proxy.
- Ready only after independent observation and a passing functional check; results kept in a verification report.
- Separate installer and optional personal OpenClaw instances with their own state, credentials and network.
- Apps open at the launch target their plan declared and verification exercised.
- Model routes: ChatGPT subscription, experimental Claude subscription, local model and capped OpenRouter; no fallback.
- Uninstall keeping data, then reinstall the same version with the same data under the same app.
- Uninstall or delete retained data after reviewing exact targets; confirmation is single-use and bound to them.
- Interrupted removals show Cleanup incomplete and one Retry cleanup; nothing is replayed or reported as success.
- Start, Stop and lifecycle actions work without any model route.
- Pay-per-use routes need a spend allowance covering the key's provider-enforced remaining cap.
- Private apps open their own interface; web apps through an isolated browser shown by ATL.
- Copy files with Preview, Confirm and Copy, bound to exact contents and recipients.
- Register existing apps and HTTPS shortcuts at their real management level.
- Private planning uses a local-only private installer; private context never reaches a cloud installer.
- Private apps reach approved private services only through fixed-target links.
- Model files in any format can be registered read-only; GGUF metadata is read when present.
- Run qualification collects evidence for a named app, bound to its runtime and route.
- Web Research: apps' MCP calls and the panel send nothing until you approve the exact text or URL.
- Private content cannot be copied to Cloud apps or non-private folders.
- ATL 0.1.0 is not fully private: approved research leaves the machine; see Limitations.
- Command-line apps run their verified command from Open; API apps show their endpoint.
- If no official source can be found, ATL asks you for the URL and continues.
- New data location; 1.x state is left untouched.
- Describe the goal and one everyday test; the installation assistant turns it into an automatic check.
- Guided provider connection: sign in or store a key, consented test, verified before turning on.
- Configure, Repair and Update reuse the app's saved request, access, limits and checks.
- Plan review shows authorised spend, exact access, each check's probe and any private-mode switch.
- First launch prepares the OpenClaw download only when you press Review required download.
- App cards show state-sensitive actions; progress follows actual server state and refreshes the list.
- Discover adds category and use-case filters, with separate shortcut and existing-app registration.
- Workspace simplifies folder and model registration, shows measured storage and links access review to Configure.
- File copies list sources automatically and clear the review when selections change.
- My apps guides personal assistant creation; Settings groups policy and research, diagnostics and qualification.
