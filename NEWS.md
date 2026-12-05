# NEWS

## 1.0.0-rc2
- Simpler management pages. Home shows whether the lab can run apps, what blocks it, free space and apps needing attention; engine and computer details open on demand.
- Apps: each installed app shows its state, configured model route (or Unknown for older installs) and the check that actually ran, with what it proves. The generic "verified" and overall compatibility badges are gone. **Manage** holds Update, Remove, Delete data and Disconnect, each with a confirmation that lists what is removed and kept.
- The catalogue shows each app's main feature and reason first, marks unreviewed recipes, and names the action (Install, Register existing app, Add shortcut). An app added through **Assess an app by URL** appears in the catalogue straight away.
- Plan review groups where the app runs, model and billing, access, and disk. Full download digests can be copied, and delegated or weaker download verification is called out. When a container download size is unknown, you set a maximum and the lab prepares a replacement plan before you can approve. The model you approved is kept when you update.
- Failed operations show only the recovery the lab can do safely. A rolled-back update keeps the previous version; **Retry with a fresh plan** prepares a new plan instead of resuming the old one.
- Sending private files to a cloud folder is bound to the exact files, names and recipients you reviewed, and is checked again before each file is copied. The review shows which apps can read the destination and whether contents may reach a cloud model. Receipts record partial and interrupted copies and can be reopened from Activity.
- Folders show who can read or write each folder, marked observed or remembered, with drift and unexpected mounts on the affected row.
- Providers: ChatGPT and Claude are shown as lab-wide routes with sign-in not observed by the lab; OpenRouter is per app. Each row says what enabling or disabling changes. Zero, stale and unavailable balances are shown differently.
- Model import shows where a Windows-drive model is copied and how much disk it needs first, and reports when a model is reused.
- Activity combines operations, transfer receipts and audit events with filters. Results and errors stay next to what they concern instead of disappearing pop-ups. The checks report can be downloaded after a run; diagnostics are always available.
- Keyboard, screen-reader and narrow-screen use: details open without hover, dialogues return focus, and status changes are announced.

## 1.0.0-rc1
- First implementation of specification v1.1.
- **Start AI Lab** opens a browser management page that works offline, before any provider is connected, and with the master agent stopped.
- Windows launcher: checks prerequisites, sets up WSL and a dedicated Linux environment with resumable setup across restarts, and reuses Docker Desktop or an existing engine instead of installing a second one.
- Every install, update and removal goes through a plan you approve. The approval covers the recipe, version, route, billing, privileges, secrets, folders, model and size.
- Container apps run with all capabilities dropped, no-new-privileges, a non-root user, a read-only root where possible, and web pages bound to this computer only.
- Failed updates restore the previous version and its data.
- Remove keeps outputs and data. Delete data, disconnect account and remove model are separate actions with previews.
- **Assess an app by URL** builds a candidate recipe from official repository and registry metadata and reports what is unknown.
- Private profile: isolated network with no internet access, local relay sign-in, a fixed extraction workflow, and a visible failure (with no cloud retry) when the model stops.
- **Send to app…** copies files with a checksum receipt. Private-to-cloud copies need approval.
- OpenRouter keys must carry a provider-enforced cap. The Claude plan route is experimental and off by default.
- **Run checks** produces one downloadable report; diagnostics exclude prompts, file contents, keys, sign-in links and private paths.
- Verified on Linux with Docker Engine 29.9.3. Windows, macOS, code signing, native installs, real provider calls and the starter app images are not yet qualified.
