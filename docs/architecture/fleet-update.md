# Fleet release and self-update contract

A macOS Hub, Runner or CLI inside a signed `.app` always leaves individual binaries intact. The local desktop helper or a non-primary Apple Silicon Runner replaces the complete application. Bundle detection uses the canonical executable path after `filepath.EvalSymlinks`.

The Hub checks the latest stable GitHub Release for `Hebi8/hebi8-Orbit` every 30 minutes by default. `UpdateConfig` is stored in SQLite `hub_settings.update_config`; `autoCheck`, interval (1–1440 minutes), and `channel=stable` can be changed through `PUT /api/v1/updates/config`. The release client uses an ETag (deep-copying cached assets on `304`), preserves previously fetched release metadata alongside `error` on transient fetch failures, and backs off polling on errors or rate limits (`Retry-After` / `X-RateLimit-Reset`). Release assets and their SHA-256 values come from the published `SHA256SUMS.txt`. A release missing that manifest or any asset checksum cannot be applied.

On a GitHub REST API `403` or `429`, the client reads the redirect from `https://github.com/<repo>/releases/latest`. It accepts only a stable tag in the same repository on the same origin. It builds the asset list and digests from that tag's `SHA256SUMS.txt` and caches the result without changing the API ETag. The Hub reuses these digests during the check. If the fallback fails, the original API error and retry hint still govern polling.

Download URL validation is split into two strict policies across Hub, Runner, CLI, and Desktop:
- **Initial release URL**: strictly `https://github.com/Hebi8/hebi8-Orbit/releases/download/<tag>/<filename>` with `path.Clean(u.Path) == u.Path`, strict release-tag regex, exact 6 path segments, and no `..`, percent-encoded traversal, query, fragment, userinfo, or port.
- **Redirect allowlist (`CheckRedirect`)**: HTTPS-only, no userinfo/port, host in `{github.com (valid release path), release-assets.githubusercontent.com, objects.githubusercontent.com}`. Arbitrary `release-assets.githubusercontent.com` URLs are never accepted as initial URLs.

Version comparisons strip `+build` metadata, compare numeric prerelease tokens numerically, treat `git describe` post-tag builds (e.g. `v0.3.2-14-gabcdef1`) as newer than their base tag without blocking upgrades to later tags, and return `(0, false)` for unparseable versions (`""`, `"unknown"`, raw SHAs) so they never satisfy `>= rel.Tag`. Published core archives are allowlisted to `linux/amd64`, `linux/arm64`, `darwin/arm64`, `darwin/amd64` (plus `windows/amd64` CLI ZIP).

Authenticated Hub endpoints:

- `GET /api/v1/updates/status`: `FleetUpdateStatusResponse` (`hubVersion`, `hubOs`, `hubArch`, `latest`, `config`, `nodes`, `fleetJob`, `history`). Node states are scoped to the active release tag and refresh automatically when nodes reconnect or a new release arrives.
- `POST /api/v1/updates/check`: the same response after a release check.
- `PUT /api/v1/updates/config`: accepts optional `autoCheck`, `checkIntervalMinutes`, and `channel`; returns the stored `UpdateConfig`.
- `POST /api/v1/updates/apply`: accepts `TriggerUpdateRequest` (`target=all|hub|machine|failed`, optional `machineId`, optional latest `version`); returns HTTP 202 with `TriggerUpdateResponse.job`. A concurrent job returns 409. `updates.changed` is an ephemeral client WebSocket frame carrying `updates: FleetUpdateStatusResponse`.

## Fleet order and signed Mac applications

The Hub reports `nodes[].appBundle` for the serving Hub when its own executable is bundled, and for non-primary Runners advertising `RunnerCapAppBundle`. It retains this flag during the reconnect gap. A standalone macOS Runner uses the core archive. A bundled non-primary Runner is eligible when connected on `darwin/arm64` and the checked release contains `h8o-client-<tag>-darwin-arm64.zip`. Its row exposes **更新** or **重试** from any browser or desktop. The same Runner participates in `target=all` and `target=machine`. Single-machine jobs report `fleetJob.machineId` from acceptance onward.

The Hub skips offline, unsupported and current nodes for `all`. Up to three non-primary Runners update at a time. Each gets its own six-minute budget after acquiring a worker slot. The co-located Runner and Hub get separate budgets. For each selected archive the Hub reads `SHA256SUMS.txt` again, checks for a changed digest and sends the asset identity, URLs and digest in `self_update`. The two phases separate installation from shutdown.

1. The Runner validates both release URLs and verifies the archive SHA-256 against its independently downloaded manifest and the Hub digest. It reports `downloading`, `verifying` and `installing` via `runner.update_progress`. A standalone Runner installs its own and co-located regular core binaries. A bundled Runner requires the exact client ZIP for the requested tag and reserves a writable sibling directory named `.h8o-desktop-*` before downloading. It extracts and verifies the complete signed app there. It acknowledges phase one while the existing Runner and desktop keep running. A new stage supersedes the last one. Shutdown removes any unclaimed stage.
2. On `self_update_restart`, the bundled Runner starts a temporary copy of itself with `--bundle-update-helper` in a detached session. Startup errors are returned through this RPC. The Runner acknowledges and shuts down normally. The helper waits for that PID to exit, identifies processes in the target application using macOS executable paths and argument vectors, sends them `SIGTERM` and waits for exit. It exchanges the staged and installed directories using sibling renames and a `.bak` rollback, clears `com.apple.quarantine` and removes staging files. With a running GUI it calls `open -n <bundle>` with the original client arguments. The new GUI starts its managed Runner. Without a GUI it kickstarts the existing `io.github.hebi8.*` LaunchAgent after the swap or directly starts the new Runner with the original flags and one `--update-restart-delay=1s`.

The Hub requires both a new `runnerInstanceId` and a valid `runnerVersion >= rel.Tag` to confirm each Runner. Remote failures are isolated. After every remote target settles, the Hub checks its own platform, release asset, checksum and local dependencies. A failed co-located standalone Runner blocks installation. The Hub updates last. A Hub inside a signed app always delegates the entire update to the local desktop. A standalone Hub skips a bundled primary Runner. With a standalone co-located primary Runner the Hub passes `skipHub: true`, waits for its update and then replaces `h8o-hub` and the CLI without overwriting the updated Runner's backup. Hub shutdown joins the update poller and fleet job before closing SQLite.

### Recovery and failed-node retry

The `self_update` request and `runner.update_progress` carry the job ID. The Hub accepts forward progress only for the matching release, active job, machine and connection during installation. A late progress message cannot replace an RPC failure or a restart result. Runners without progress correlation still complete through the RPC and version check.

SQLite `hub_settings.fleet_update_history` stores the current job, machine checkpoints, prior Runner instances and ten preceding job summaries. The job lists the selected `machineIds`, optional `hubMachineId` and `failures` keyed by machine ID. The Hub omits `machineIds` before selection and sends `[]` when selection found no eligible targets. An interrupted update is recorded on startup without automatically installing anything. A restarted Hub confirms its version against the recorded target. A mixed result becomes `partial` unless the Hub itself failed. A late verified reconnect clears the live row while preserving the original failure in history.

Settings shows the current result and a collapsed history. **仅重试失败节点** confirms in place and sends `target=failed` with `retryJobId` and the approved version. Only failures of that exact latest job and release can be retried. Stale requests are rejected and already-current nodes skip installation.

Hub and Runner resolve their canonical executable path once at startup (`os.Executable()` + `filepath.EvalSymlinks`) so Linux `/proc/self/exe` renames to `.bak` never corrupt re-exec or binary paths. On restart, locks, listeners, and SQLite are closed first:
- **Linux systemd (`INVOCATION_ID != ""`)**: exits with status `75` so `Restart=on-failure` units restart automatically on self-update while clean exits (such as primary handover demotion) stay stopped.
- **macOS LaunchAgent (`XPC_SERVICE_NAME` prefixed with `io.github.hebi8.`)**: exits cleanly (`0`) so `launchd` (`KeepAlive=true`) restarts it without a dual-start race.
- **Interactive processes**: re-exec the startup-resolved executable with deduplicated `--update-restart-delay=2s` and inherited stdout/stderr.

## Desktop transport

The desktop binds `OrbitDesktop` before `mygo.App.Run`. In mygo v0.10.0, `window.mygo.call("OrbitDesktop.GetUpdateStatus")` and the other positional calls travel over native IPC. This works from an HTTPS Hub in WKWebView without an HTTP mixed-content request or a stored helper port. The same transport handles local core state and actions, CLI installation, local SSH matching, one-time authentication handoff and revealing a downloaded file. On the active Hub the menu changes only the fragment, keeping any queued desktop step alive. A newly opened window or one returning from setup receives the desktop query parameters.

The main window uses `PageOptions.TrustedOrigins` with `*` to support setup, network changes and Hub migration in one WebView. Each bound method reads `mygo.CallerPage(ctx).URL()` and checks its origin against the live active Hub or setup origin. Missing, cancelled and foreign callers are rejected. The handoff uses the same Hub snapshot for authorization and credential lookup. A rejected IPC call never retries via HTTP. The loopback server remains available for setup and HTTP-only clients. Preview excludes both transports.

Desktop helper endpoints `GET /api/local-update/status` and `POST /api/local-update/apply` enforce the same Origin and `X-Orbit-Request: 1` checks as `/api/local-core` and always return JSON errors (`400` invalid input, `409` busy). `POST /api/local-update/apply` validates the request and acquires the busy lock synchronously, returns `202` immediately, and executes download/verification/staging asynchronously on a bounded background context, always recording `state: "failed"` on any error path and cleaning up outer `.h8o-desktop-*` staging directories. Desktop always fetches `SHA256SUMS.txt` for `<version>` from the trusted GitHub release URL and verifies the archive digest against it (and against `sha256` if provided). The detached helper waits for parent exit via native OS APIs (`syscall.Kill` on Unix; `OpenProcess`/`WaitForSingleObject` on Windows), swaps the bundle/binary, removes the `.bak` copy on success, clears macOS quarantine, and relaunches.

For macOS desktop self-updates, the desktop copies the independently signed `Contents/Resources/bin/h8o-runner` from the verified staged app and starts it with `--desktop-update-helper`. The signature of `h8o-client` as `CFBundleExecutable` binds it to the bundle, so macOS `amfid` can kill a detached copy before it starts under Hardened Runtime. Standalone Linux and Windows clients still run their own copy with `--update-helper`.

`h8o update` resolves symlinks via `filepath.EvalSymlinks`, refuses execution when targeting a binary inside a macOS `.app` bundle, and updates standalone Unix (`h8o`) or Windows (`h8o-cli-<version>-windows-amd64.zip` via detached helper with native OS process wait) installations from verified GitHub Releases.

## Coordinated desktop updates

The primary entry uses the same `HubHostView` identity as setup and network settings. A `pure_hub` is represented independently of execution machines. A `hub_runner` uses its local machine row. The application menu opens `#/settings?section=updates&check=1`. Settings performs one live fleet check, refreshes the desktop status and consumes the query flag. The workspace popover reads cached availability.

The **本机桌面端** row offers **更新桌面端** or **重试桌面端** independently of each eligible Runner's action. The native status includes the active profile's `localRunnerId`. A viewer-only profile sends the empty string even when the WebView remembers an old pairing. The HTTP helper returns `null`, so the UI uses the effective local machine ID. An active update of a local bundled Runner locks the desktop action, including while that Runner reconnects. A pending or active desktop install locks the matching Runner action. Other Macs retain their independent controls when no fleet job is active.

After the user confirms **全网一键更新**, the desktop follows this order.

1. A local online, eligible and outdated non-primary app Runner already replaces the same Mac application. Count that package once and submit only `target=all`. Never queue another local install for it.
2. A bundled primary Hub, viewer-only client, offline local Runner or standalone desktop still needs the desktop helper when a matching desktop update is available. If no fleet node needs an update, submit the desktop asset immediately. Otherwise submit `target=all` and retain the accepted job ID, approved release and targeted non-primary Runner IDs in the app store across navigation.
3. Poll through Hub restart. Start the queued desktop step after the matching job succeeds, or after a restarted Hub reports a known version at least as new as the target, no active fleet job and no remaining eligible fleet updates. Use the Hub's selected machines when available because connectivity may change between confirmation and selection. An isolated remote failure leaves the independent desktop step enabled. Each remaining selected Runner must report a known version at least as new as the target. Without matching job metadata, require every approved Runner to meet the version check. For a missing, blank or transiently failed release check, recompute availability from the approved release and reported versions.
4. Ignore stale job IDs. If another job supersedes the approved job and the approved ID appears in history, release the desktop lock without installing. A failed Hub or local dependency, an unclassified failure or a successful check for a different tag also cancels the queued step. Clear the intent before calling the helper so a repeated render cannot submit twice.

The native and HTTP desktop paths share one update lock. Both desktop and Runner installers extract the same ZIP, bound total expanded size, reject unsafe paths and links, skip `__MACOSX/` and AppleDouble `._*` sidecars, and restore executable bits in `Contents/MacOS/` and `Contents/Resources/bin/`. They require the client, Hub, Runner, CLI, bus daemon and `Info.plist` and run `codesign --verify --deep --strict` before handing off the staged application. A DMG is unnecessary for subsequent updates.

For the initial rollout, an older app such as v0.3.9 lacks both the bound service and the Runner's bundle staging implementation. Install a build containing these changes once on each such Mac. Updating the remote Hub alone cannot add native code to an already installed application.

An affected v0.3.10 desktop still selects the old helper before the swap. Install a corrected app once or update through an eligible non-primary bundled Runner.

## macOS distribution order

Both ZIP passes use `ditto -c -k --norsrc --keepParent` to omit extended attributes and AppleDouble sidecars. The regular files `Contents/CodeResources` and `Contents/_CodeSignature/CodeResources` remain in the archive when present.

When Developer ID signing and either notary credential set are available, `scripts/package-mac-app.sh` first submits a ZIP of the signed application to the notary service. It staples and validates the application ticket, then recreates the ZIP and stages the already-stapled application for the read-only DMG. It signs, submits, staples and validates the DMG separately. Temporary API-key material lasts through both submissions and is removed on exit, including on failure. Ad-hoc and signing-only builds produce both archives without submitting anything to Apple.

## CI verification and release packaging

Ordinary non-docs pushes to `master` run `Privacy Hygiene` and full `Build, Test & Cross-Compile`; docs-only pushes run privacy only unless `[ci]`, `[test]`, or `[verify]` is present. The [CI and release runbook](ci-and-release.md) describes how Release verifies the exact commit before packaging and checks all nine assets before generating `SHA256SUMS.txt`. Tags with a suffix such as `-rc.1` produce prereleases, keeping them out of `/releases/latest` for `channel=stable`.
