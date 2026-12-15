# Fleet release and self-update contract

A macOS Hub, Runner, or CLI whose canonical path (resolved via `filepath.EvalSymlinks`) resides inside a signed `.app` bundle advertises bundle-managed status and refuses in-place binary replacement; the desktop helper replaces the entire signed app bundle instead.

The Hub checks the latest stable GitHub Release for `Hebi8/hebi8-Orbit` every 30 minutes by default. `UpdateConfig` is stored in SQLite `hub_settings.update_config`; `autoCheck`, interval (1–1440 minutes), and `channel=stable` can be changed through `PUT /api/v1/updates/config`. The release client uses an ETag (deep-copying cached assets on `304`), preserves previously fetched release metadata alongside `error` on transient fetch failures, and backs off polling on errors or rate limits (`Retry-After` / `X-RateLimit-Reset`). Release assets and their SHA-256 values come from the published `SHA256SUMS.txt`. A release missing that manifest or any asset checksum cannot be applied.

Download URL validation is split into two strict policies across Hub, Runner, CLI, and Desktop:
- **Initial release URL**: strictly `https://github.com/Hebi8/hebi8-Orbit/releases/download/<tag>/<filename>` with `path.Clean(u.Path) == u.Path`, strict release-tag regex, exact 6 path segments, and no `..`, percent-encoded traversal, query, fragment, userinfo, or port.
- **Redirect allowlist (`CheckRedirect`)**: HTTPS-only, no userinfo/port, host in `{github.com (valid release path), release-assets.githubusercontent.com, objects.githubusercontent.com}`. Arbitrary `release-assets.githubusercontent.com` URLs are never accepted as initial URLs.

Version comparisons strip `+build` metadata, compare numeric prerelease tokens numerically, treat `git describe` post-tag builds (e.g. `v0.3.2-14-gabcdef1`) as newer than their base tag without blocking upgrades to later tags, and return `(0, false)` for unparseable versions (`""`, `"unknown"`, raw SHAs) so they never satisfy `>= rel.Tag`. Published core archives are allowlisted to `linux/amd64`, `linux/arm64`, `darwin/arm64`, `darwin/amd64` (plus `windows/amd64` CLI ZIP).

Authenticated Hub endpoints:

- `GET /api/v1/updates/status`: `FleetUpdateStatusResponse` (`hubVersion`, `hubOs`, `hubArch`, `latest`, `config`, `nodes`, `fleetJob`). Node states are scoped to the active release tag and refresh automatically when nodes reconnect or a new release arrives.
- `POST /api/v1/updates/check`: the same response after a release check.
- `PUT /api/v1/updates/config`: accepts optional `autoCheck`, `checkIntervalMinutes`, and `channel`; returns the stored `UpdateConfig`.
- `POST /api/v1/updates/apply`: accepts `TriggerUpdateRequest` (`target=all|hub|machine`, optional `machineId`, optional latest `version`); returns HTTP 202 with `TriggerUpdateResponse.job`. A concurrent job returns 409. `updates.changed` is an ephemeral client WebSocket frame carrying `updates: FleetUpdateStatusResponse`.

For `all`, Hub skips offline and `.app`-bundle-managed nodes cleanly with accurate node details (without failing the fleet job), and dispatches `self_update` RPC to eligible non-primary Runners with a three-worker limit. Each Runner validates URLs, downloads `SHA256SUMS.txt` and the core archive, checks SHA-256 against both the manifest and Hub-provided digest, replaces its binary and co-located regular core binaries, acknowledges the install RPC, receives `self_update_restart`, and exits. `runner.update_progress` frames report download, verification, and installation phases before install acknowledgement. Hub verifies reconnect by checking both a new `runnerInstanceId` and a valid reported `runnerVersion >= rel.Tag`. When Hub and a primary Runner are co-located, Hub passes `skipHub: true` so the primary Runner replaces `h8o-runner` + `h8o` without touching the running `h8o-hub`, aborts Hub self-update if the primary Runner fails, and updates `h8o-hub` + `h8o` without re-replacing the already-updated primary Runner or clobbering its `.bak`. Both `updatePoller` and `runFleetUpdate` are tracked in Hub's background `WaitGroup` so `Server.Shutdown()` finishes cleanly before closing SQLite.

Hub and Runner resolve their canonical executable path once at startup (`os.Executable()` + `filepath.EvalSymlinks`) so Linux `/proc/self/exe` renames to `.bak` never corrupt re-exec or binary paths. On restart, locks, listeners, and SQLite are closed first:
- **Linux systemd (`INVOCATION_ID != ""`)**: exits with status `75` so `Restart=on-failure` units restart automatically on self-update while clean exits (such as primary handover demotion) stay stopped.
- **macOS LaunchAgent (`XPC_SERVICE_NAME` prefixed with `io.github.hebi8.`)**: exits cleanly (`0`) so `launchd` (`KeepAlive=true`) restarts it without a dual-start race.
- **Interactive processes**: re-exec the startup-resolved executable with deduplicated `--update-restart-delay=2s` and inherited stdout/stderr.

Desktop helper endpoints `GET /api/local-update/status` and `POST /api/local-update/apply` enforce the same Origin and `X-Orbit-Request: 1` checks as `/api/local-core` and always return JSON errors (`400` invalid input, `409` busy). `POST /api/local-update/apply` validates the request and acquires the busy lock synchronously, returns `202` immediately, and executes download/verification/staging asynchronously on a bounded background context, always recording `state: "failed"` on any error path and cleaning up outer `.h8o-desktop-*` staging directories. Desktop always fetches `SHA256SUMS.txt` for `<version>` from the trusted GitHub release URL and verifies the archive digest against it (and against `sha256` if provided). The detached helper waits for parent exit via native OS APIs (`syscall.Kill` on Unix; `OpenProcess`/`WaitForSingleObject` on Windows), swaps the bundle/binary, removes the `.bak` copy on success, clears macOS quarantine, and relaunches.

`h8o update` resolves symlinks via `filepath.EvalSymlinks`, refuses execution when targeting a binary inside a macOS `.app` bundle, and updates standalone Unix (`h8o`) or Windows (`h8o-cli-<version>-windows-amd64.zip` via detached helper with native OS process wait) installations from verified GitHub Releases.

## CI verification and release packaging

CI verifies pushes to `main` and pull requests. Use CI's `workflow_dispatch` to run the full suite on any branch. Privacy checks always run. Pull requests can skip builds and tests when only documentation changed since the merge base. A documentation-only push to `main` can do so only if a push or manual CI run passed for the previous SHA.

Push a version tag or select a branch and supply `tag` via the Release workflow's `workflow_dispatch`. Manual releases reject published versions and tags pointing to another commit. Release marks tags such as `v0.3.7-rc.1` as prereleases to keep them out of `/releases/latest` for `channel=stable`.

Release checks only push and manual CI runs for the exact commit SHA. It reuses a success or waits for one active run. A confirmed failure stops packaging immediately. Release runs full CI if there is no matching run, all matching runs were cancelled or skipped, or the run it was watching was cancelled.

The Linux and macOS jobs package in parallel. Before publishing, Release requires exactly nine nonempty files for the same version (four Unix core archives, the Windows CLI, the Linux and Windows clients, and the macOS DMG and ZIP). It generates one checksum per file in `SHA256SUMS.txt` and publishes the verified set and manifest together.
