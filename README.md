# hebi8/orbit

Single-user, multi-machine agent project delivery and review workbench built with a pure-Go (`CGO_ENABLED=0`) core, a lightweight React web UI, a terminal CLI (`h8o`), and a thin pure-Go desktop client (`egoist/mygo`).

## Components

- **Hub (`h8o-hub`)**: Single-writer SQLite WAL (`ncruces/go-sqlite3`), static YAML project/machine registries, Git Smart HTTP mirror with `pre-receive` immutability guard, Ryugi sidecar bridge, PA runtime, and embedded React SPA.
- **ACP Runner (`h8o-runner`)**: Thin pure-Go ACP runner supporting **`agy`**, **`claude` (`claude-agent-acp`)**, and **`codex` (`codex-acp`)** via standard ACP (`github.com/coder/acp-go-sdk`), with dynamic cross-adapter `configOptions` mapping, per-session serialization, persistent SQLite Outbox, and zero-pollution Git checkpoints.
- **CLI (`h8o`)**: Fast terminal interface for daily workflows — `up`, `pair`, `join`, `discover`, `init`, `status`, `tasks` (`list`/`new`/`show`/`followup`/`cancel`/`retry`), `child`, `mcp-serve`, `approvals` (`list`/`allow`/`reject`), `hebi8`/`pa`, `artifacts`, `brief`, `deliver`, `agents`, `machines`, `projects`, `service`, `doctor`, `open`, `version`.
- **Desktop Client (`desktop/` -> `h8o-client`)**: Thin pure-Go (`CGO_ENABLED=0`) desktop shell using `github.com/egoist/mygo` (`WKWebView` / `WebKitGTK` / `WebView2`) with native IDE deep-link handoff (`cursor://`, `vscode://`, `zed://`, `antigravity://`), cross-origin external link routing (Ryugi canvases), global PA shortcut (`CmdOrCtrl+Shift+O`), and built-in Hub setup screen.
- **iOS Companion (`ios/` -> `Orbit`)**: Optional zero-dependency SwiftUI + `WKWebView` mobile shell (iOS 16+) that reuses the `web/` mobile UI while persisting OS microphone permission across launches, auto-granting Hub-origin media capture, and keeping Voice Mode audio active in the background (`UIBackgroundModes: audio`).

## Configuration Paths

Private configuration and runtime data live outside the repository:

- Config directory: `~/.config/hebi8-orbit/` (`hub.yaml`, `machines.yaml`, `projects.yaml`, `client.yaml`)
- Data directory: `~/.local/share/hebi8-orbit/` (`orbit.sqlite`, `git/`, `blobs/`, `deliveries/`, `backups/`)

Copy `configs/*.example.yaml` into `~/.config/hebi8-orbit/` and replace the placeholder values.

## Build & Verify

```bash
# Generate TypeScript protocol types from Go source
make gen-types

# Run Go vet + race tests (core + CLI + desktop client)
make test
make test-desktop

# Build frontend + hub/runner/cli binaries (CGO_ENABLED=0)
make build

# Cross-compile server, CLI, and desktop client (linux/amd64, darwin/arm64, windows/amd64)
make build-all

# Verify zero private information leaks
make check-privacy

# Optional (macOS + Xcode): build and test iOS companion shell on Simulator
make build-ios-sim
make test-ios
```

## CLI Quick Start

```bash
# Guided first-time setup (connect to Hub, scaffold a new Hub, join as Runner, or register a Git repo)
h8o init
h8o init --connect https://orbit.example.ts.net
h8o init --hub
h8o init --runner --hub-url https://orbit.example.ts.net --machine mac-node
h8o init --project .

h8o doctor
h8o status
h8o tasks list
h8o tasks new --project demo-app --adapter claude --effort high --goal "Add unit tests for auth flow"
h8o tasks followup <taskId> --message "Also cover expired tokens"
h8o approvals list
h8o approvals allow <approvalId>
h8o hebi8 "What is blocking today's release?"
h8o artifacts
h8o deliver --project demo-app --summary "Checkpoint"
h8o open
```

## Releases & CI

Pushes to `master` and pull requests run privacy hygiene plus the full CI suite unless they change only documentation (`docs/`, root-level `*.md`, or domain `**/AGENTS.md` / `**/CLAUDE.md` files). To force full CI on a docs-only `master` push, include `[ci]`, `[test]`, or `[verify]` in the head commit message, or run `gh workflow run ci.yml -r master`. Test steps run deterministically with zero automatic retries.

Push a version tag or dispatch `release.yml` with a `tag` input. Release reuses a push or manual run only when both the privacy and build jobs passed together for the exact SHA. It blocks on failures and runs full CI for unverified commits. Packaging runs in parallel and publishes nine assets with `SHA256SUMS.txt`.

See the [CI and release runbook](docs/active/architecture/ci-and-release.md) for commands, prereleases, and supported platforms.

## Documentation

Current priorities live in [FOCUS.md](FOCUS.md). Active architecture specifications, UX guidelines, parked design reserves, and historical records are indexed in [docs/README.md](docs/README.md). See [AGENTS.md](AGENTS.md) for engineering constraints, domain guidance routing (`web/`, `desktop/`, `internal/`), and verification commands.

## License

Apache-2.0 — see [LICENSE](LICENSE).
