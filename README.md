# hebi8/orbit

**[Gemini Web Task · 三仓交接与离线演示](https://github.com/Hebi8/hebi8-spine/blob/poc/gemini-webtask/docs/webtask/README.md)** · [任务和权限协议](docs/architecture/webtasks.md) · [网站与 Mac 客户端调查](https://github.com/Hebi8/hebi8-spine/blob/poc/gemini-webtask/docs/webtask/clients.md)

This experimental branch starts at `6d42bf3`. The control UI is under New Thread → Web Tasks. A matching browser worker is required.

Single-user, multi-machine agent project delivery and review workbench built with a pure-Go (`CGO_ENABLED=0`) core, a lightweight React web UI, a terminal CLI (`h8o`), and a thin pure-Go desktop client (`egoist/mygo`).

## Components

- **Hub (`h8o-hub`)**: Single-writer SQLite WAL (`ncruces/go-sqlite3`), static YAML project/machine registries, Git Smart HTTP mirror with `pre-receive` immutability guard, Ryugi sidecar bridge, PA runtime, and embedded React SPA.
- **ACP Runner (`h8o-runner`)**: Thin pure-Go ACP runner supporting **`agy`**, **`claude` (`claude-agent-acp`)**, and **`codex` (`codex-acp`)** via standard ACP (`github.com/coder/acp-go-sdk`), with dynamic cross-adapter `configOptions` mapping, per-session serialization, persistent SQLite Outbox, and zero-pollution Git checkpoints.
- **CLI (`h8o`)**: Fast terminal interface for daily workflows — `up`, `pair`, `join`, `discover`, `init`, `status`, `tasks` (`list`/`new`/`show`/`followup`/`cancel`/`retry`), `child`, `mcp-serve`, `approvals` (`list`/`allow`/`reject`), `hebi8`/`pa`, `artifacts`, `brief`, `deliver`, `agents`, `machines`, `projects`, `service`, `doctor`, `open`, `version`.
- **Desktop Client (`desktop/` -> `h8o-client`)**: Thin pure-Go (`CGO_ENABLED=0`) desktop shell using `github.com/egoist/mygo` (`WKWebView` / `WebKitGTK` / `WebView2`) with native IDE deep-link handoff (`cursor://`, `vscode://`, `zed://`, `antigravity://`), cross-origin external link routing (Ryugi canvases), global PA shortcut (`CmdOrCtrl+Shift+O`), and built-in Hub setup screen.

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

Ordinary pushes to `master` run only the privacy check. To run full CI, include `[ci]`, `[test]`, or `[verify]` in the head commit message, or run `gh workflow run ci.yml -r master`. Pull requests also run the full suite unless they change only documentation.

Push a version tag or dispatch `release.yml` with a `tag` input. Release reuses a push or manual run only when both the privacy and build jobs passed together for the exact SHA. It blocks on failures and runs full CI for unverified commits. Packaging runs in parallel and publishes nine assets with `SHA256SUMS.txt`.

See the [CI and release runbook](docs/architecture/ci-and-release.md) for commands, prereleases, and supported platforms.

## Documentation

Architecture specifications, communication contracts, UI/UX guidelines, and historical design records live in [docs/README.md](docs/README.md). See [AGENTS.md](AGENTS.md) for engineering constraints, verification commands, and design-sync rules.

## License

Apache-2.0 — see [LICENSE](LICENSE).
