# Fleet release and self-update contract

A macOS Hub, Runner, or CLI whose canonical path (resolved via `filepath.EvalSymlinks`) resides inside a signed `.app` bundle advertises bundle-managed status and refuses in-place binary replacement; the desktop helper replaces the entire signed app bundle instead.

The Hub checks the latest stable GitHub Release for `Hebi8/hebi8-Orbit` every 30 minutes by default. `UpdateConfig` is stored in SQLite `hub_settings.update_config`; `autoCheck`, interval (1–1440 minutes), and `channel=stable` can be changed through `PUT /api/v1/updates/config`. The release client uses an ETag (deep-copying cached assets on `304`), preserves previously fetched release metadata alongside `error` on transient fetch failures, and backs off polling on errors or rate limits (`Retry-After` / `X-RateLimit-Reset`). Release assets and their SHA-256 values come from the published `SHA256SUMS.txt`. A release missing that manifest or any asset checksum cannot be applied.

On a GitHub REST API `403` or `429`, the client reads the redirect from `https://github.com/<repo>/releases/latest`. It accepts only a stable tag in the same repository on the same origin. It builds the asset list and digests from that tag's `SHA256SUMS.txt` and caches the result without changing the API ETag. The Hub reuses these digests during the check. If the fallback fails, the original API error and retry hint still govern polling.

Download URL validation is split into two strict policies across Hub, Runner, CLI, and Desktop:
- **Initial release URL**: strictly `https://github.com/Hebi8/hebi8-Orbit/releases/download/<tag>/<filename>` with `path.Clean(u.Path) == u.Path`, strict release-tag regex, exact 6 path segments, and no `..`, percent-encoded traversal, query, fragment, userinfo, or port.
- **Redirect allowlist (`CheckRedirect`)**: HTTPS-only, no userinfo/port, host in `{github.com (valid release path), release-assets.githubusercontent.com, objects.githubusercontent.com}`. Arbitrary `release-assets.githubusercontent.com` URLs are never accepted as initial URLs.

Version comparisons strip `+build` metadata, compare numeric prerelease tokens numerically, treat `git describe` post-tag builds (e.g. `v0.3.2-14-gabcdef1`) as newer than their base tag without blocking upgrades to later tags, and return `(0, false)` for unparseable versions (`""`, `"unknown"`, raw SHAs) so they never satisfy `>= rel.Tag`. Published core archives are allowlisted to `linux/amd64`, `linux/arm64`, `darwin/arm64`, `darwin/amd64` (plus `windows/amd64` CLI ZIP).

Authenticated Hub endpoints:

- `GET /api/v1/updates/status`: `FleetUpdateStatusResponse` (`hubVersion`, `hubOs`, `hubArch`, `latest`, `config`, `nodes`, `fleetJob`). Node states are scoped to the active release tag and refresh automatically when nodes reconnect or a new release arrives.
- `POST /api/v1/updates/check`: the same response after a release check.
- `PUT /api/v1/updates/config`: accepts optional `autoCheck`, `checkIntervalMinutes`, and `channel`; returns the stored `UpdateConfig`.
- `POST /api/v1/updates/apply`: accepts `TriggerUpdateRequest` (`target=all|hub|machine`, optional `machineId`, optional latest `version`); returns HTTP 202 with `TriggerUpdateResponse.job`. A concurrent job returns 409. `updates.changed` is an ephemeral client WebSocket frame carrying `updates: FleetUpdateStatusResponse`.

For `all`, Hub skips offline and `.app`-bundle-managed nodes cleanly with accurate node details (without failing the fleet job), and dispatches `self_update` RPC to eligible non-primary Runners with a three-worker limit. Each Runner validates URLs, downloads `SHA256SUMS.txt` and the core archive, checks SHA-256 against both the manifest and Hub-provided digest, replaces its binary and co-located regular core binaries, acknowledges the install RPC, receives `self_update_restart`, and exits. `runner.update_progress` frames report download, verification, and installation phases before install acknowledgement. Hub verifies reconnect by checking both a new `runnerInstanceId` and a valid reported `runnerVersion >= rel.Tag`. A failure on any targeted non-primary Runner stops the fleet job before the Hub installation or restart. When Hub and a primary Runner are co-located, Hub passes `skipHub: true` so the primary Runner replaces `h8o-runner` + `h8o` without touching the running `h8o-hub`, aborts Hub self-update if the primary Runner fails, and updates `h8o-hub` + `h8o` without re-replacing the already-updated primary Runner or clobbering its `.bak`. Both `updatePoller` and `runFleetUpdate` are tracked in Hub's background `WaitGroup` so `Server.Shutdown()` finishes cleanly before closing SQLite.

Hub and Runner resolve their canonical executable path once at startup (`os.Executable()` + `filepath.EvalSymlinks`) so Linux `/proc/self/exe` renames to `.bak` never corrupt re-exec or binary paths. On restart, locks, listeners, and SQLite are closed first:
- **Linux systemd (`INVOCATION_ID != ""`)**: exits with status `75` so `Restart=on-failure` units restart automatically on self-update while clean exits (such as primary handover demotion) stay stopped.
- **macOS LaunchAgent (`XPC_SERVICE_NAME` prefixed with `io.github.hebi8.`)**: exits cleanly (`0`) so `launchd` (`KeepAlive=true`) restarts it without a dual-start race.
- **Interactive processes**: re-exec the startup-resolved executable with deduplicated `--update-restart-delay=2s` and inherited stdout/stderr.

Desktop helper endpoints `GET /api/local-update/status` and `POST /api/local-update/apply` enforce the same Origin and `X-Orbit-Request: 1` checks as `/api/local-core` and always return JSON errors (`400` invalid input, `409` busy). `POST /api/local-update/apply` validates the request and acquires the busy lock synchronously, returns `202` immediately, and executes download/verification/staging asynchronously on a bounded background context, always recording `state: "failed"` on any error path and cleaning up outer `.h8o-desktop-*` staging directories. Desktop always fetches `SHA256SUMS.txt` for `<version>` from the trusted GitHub release URL and verifies the archive digest against it (and against `sha256` if provided). The detached helper waits for parent exit via native OS APIs (`syscall.Kill` on Unix; `OpenProcess`/`WaitForSingleObject` on Windows), swaps the bundle/binary, removes the `.bak` copy on success, clears macOS quarantine, and relaunches.

`h8o update` resolves symlinks via `filepath.EvalSymlinks`, refuses execution when targeting a binary inside a macOS `.app` bundle, and updates standalone Unix (`h8o`) or Windows (`h8o-cli-<version>-windows-amd64.zip` via detached helper with native OS process wait) installations from verified GitHub Releases.

## Coordinated desktop updates

The primary entry uses the same `HubHostView` identity as setup and network settings. A `pure_hub` is represented independently of execution machines. A `hub_runner` uses its local machine row. A signed application owns the binaries inside it, so each Mac replaces its own bundle. A desktop session identifies its co-located Runner separately from other Macs.

The application menu opens `#/settings?section=updates&check=1`. Settings performs one live fleet check, refreshes the desktop helper status and consumes the query flag. The workspace popover reads cached availability and links directly to the updates section.

After the user confirms a fleet update, the desktop follows this order.

1. With only a desktop asset eligible, submit the verified release directly to the local helper.
2. With both fleet and desktop work, submit `target=all` for the chosen version. Keep the accepted job ID, approved release and targeted non-primary Runner IDs in the app store across navigation. Poll while the job is pending, including through a Hub restart.
3. Start the desktop step on the matching job's success, or after a restarted Hub reports a known version at least as new as the target, no active fleet job and no remaining eligible fleet updates. Every targeted Runner must report a known version at least as new as the target. If `latest` is missing, has neither a tag nor a version, or carries a transient `error` even with a cached tag, the client uses the approved `rollout.release` and recomputes availability from each reported version. Stale job IDs cannot trigger installation. A failed job or a successful check for a different tag cancels the queued step. Clear the queued intent before calling the helper so a repeated render cannot submit twice.

Until a release check succeeds, Settings shows bundle-managed Runners as unchecked. It names the responsible Mac desktop only when a checked release is available for that Runner.

The helper downloads the ZIP, verifies it, replaces the local application, clears quarantine and relaunches. This flow needs no DMG. ZIP extraction skips `__MACOSX/` and AppleDouble `._*` sidecars from older archives so they cannot add unsealed files to the signed bundle. It defaults missing permissions to `0644` and restores execute bits for `Contents/MacOS/` and `Contents/Resources/bin/`.

## macOS distribution order

Both ZIP passes use `ditto -c -k --norsrc --keepParent` to omit extended attributes and AppleDouble sidecars. The regular files `Contents/CodeResources` and `Contents/_CodeSignature/CodeResources` remain in the archive when present.

When Developer ID signing and either notary credential set are available, `scripts/package-mac-app.sh` first submits a ZIP of the signed application to the notary service. It staples and validates the application ticket, then recreates the ZIP and stages the already-stapled application for the read-only DMG. It signs, submits, staples and validates the DMG separately. Temporary API-key material lasts through both submissions and is removed on exit, including on failure. Ad-hoc and signing-only builds produce both archives without submitting anything to Apple.

## CI verification and release packaging

Ordinary pushes to `master` check privacy only. The [CI and release runbook](ci-and-release.md) describes how Release verifies the exact commit before packaging and checks all nine assets before generating `SHA256SUMS.txt`. Tags with a suffix such as `-rc.1` produce prereleases, keeping them out of `/releases/latest` for `channel=stable`.
