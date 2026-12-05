# NEWS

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
