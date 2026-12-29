# hebi8/orbit (`hebi8-Orbit`)

Single-user personal ADE delivery and review workbench (`github.com/Hebi8/hebi8-Orbit`, Apache-2.0, default branch `master`). Pure-Go (`CGO_ENABLED=0`) core (`cmd/h8o-hub`, `cmd/h8o-runner`, `cmd/h8o`), standalone Session Bus (`busd/` -> `h8o-busd`), React 19 + Vite + Tailwind v4 SPA (`web/`), pure-Go `egoist/mygo` desktop client (`desktop/` -> `h8o-client`), and optional native SwiftUI `WKWebView` iOS companion shell (`ios/`).

Read **[FOCUS.md](FOCUS.md)** first for current **Local-first** priorities (`Now / Keep / Parked`), and check **[docs/README.md](docs/README.md)** (`docs/active/` vs `docs/parked/` vs `docs/archive/`) before changing architecture, protocol contracts, or UX.

## Domain Guidance (Read When Working in That Area)

- **Frontend SPA & Visual/UX Contracts (`web/`)**: Read **[web/AGENTS.md](web/AGENTS.md)** (`Lunar Umbra` A1 tokens, unified `Say` + `Detail` timeline, OS-only subscribed notifications, unified `Composer`, sub-session v4, and `?preview=1`).
- **Desktop Client Shell (`desktop/`)**: Read **[desktop/AGENTS.md](desktop/AGENTS.md)** (`egoist/mygo` WebView, local loopback gateway & runner identity, OS notifications, direct local IDE handoff, macOS `.app` bundle integrity).
- **iOS Companion Shell (`ios/`)**: Read **[ios/AGENTS.md](ios/AGENTS.md)** (optional SwiftUI + `WKWebView` shell, persistent OS mic permission, on-demand `AVAudioSession`, `UIBackgroundModes: audio`, zero-dependency Apple frameworks, opt-in Xcode builds).
- **Go Core, CLI & Session Bus (`internal/`, `cmd/`, `busd/`)**: Read **[internal/AGENTS.md](internal/AGENTS.md)** (`internal/protocol` single source, single-writer SQLite WAL, thin ACP Runner & approval lifecycle, Working View continuity, `h8o` CLI including `h8o speech`, `busd` module boundary).

## Commands

```sh
make gen-types          # REQUIRED after editing internal/protocol; updates web/src/generated/protocol.ts
pnpm --dir web test     # frontend unit and component tests
pnpm --dir web build    # tsc -b && vite build (TypeScript check + embedded SPA bundle)
make test               # go vet + go test -race -count=1 ./... (core + CLI)
make test-fast          # go test -count=1 ./... across root, busd/, and desktop/ (no -race)
make test-bus           # go vet + go test -race ./... inside busd/
make test-desktop       # go vet + go test -race ./... inside desktop/
make build              # gen-types + build-web + CGO_ENABLED=0 h8o-hub / h8o-runner / h8o / h8o-busd
make build-desktop      # CGO_ENABLED=0 h8o-client
make build-ios-sim      # opt-in (macOS + Xcode): build ios/ Orbit app for iOS Simulator
make test-ios           # opt-in (macOS + Xcode): run OrbitIOSTests on iOS Simulator
make check-privacy      # REQUIRED before commit; scans index blobs & untracked files
make check-test-health  # REQUIRED before commit; enforces file-size, test harness & anti-cement ceilings
make check-attribution  # checks origin/master..HEAD (or BASE / TIP) for clean human git attribution
```

## Global Rules (Engineering, CI & Privacy)

- **Pure Go (`CGO_ENABLED=0`) & Single Protocol Source**: All Go targets across root, `busd/`, and `desktop/` build with `CGO_ENABLED=0`. Edit shared DTOs/enums exclusively in `internal/protocol/` and run `make gen-types` immediately (`web/src/generated/protocol.ts` is generated — never edit by hand).
- **Public Repo Hygiene (Apache-2.0)**: Every commit MUST pass `make check-privacy` and `make check-attribution`. Never commit real usernames, personal paths, Tailscale CGNAT IPs or real `*.ts.net` domains, personal hostnames, emails, secrets, or runtime state (`~/.config/hebi8-orbit/`, `~/.local/share/hebi8-orbit/`). Use sanitized placeholders (`hub-node`, `mac-node`, `aux-node`, `deploy-vps`, `orbit.example.ts.net`, `user@example.com`, `/home/orbit`, RFC 5737 IPs). Use the configured Git identity with zero assistant names in authorship or `Co-authored-by` trailers.
- **Code & Test Discipline**: Follow Conventional Commits. Do not write speculative defensive fallbacks or compatibility shims for retired assumptions; resolve stale tests or hints in touched modules toward [FOCUS.md](FOCUS.md).
  - **Test Pyramid & File Consolidation**: Prefer L0 pure-function tests and L1 in-process Store/Handler tests; extend table-driven cases in existing domain `*_test.go` / `*.test.*` files instead of adding per-fix fragment files. Name test files and cases after observable behavior (leave roadmap phases, review rounds, and reviewer names to git history) and mock network calls in component tests.
  - **Behavioral Invariants over Implementation Cement**: Assert contracts, budget caps, balanced structural tags, and state transitions — never assert LLM prompt prose literals, transitional magic numbers, or application source text.
  - **Pre-Commit Health & File-Size Gate**: Run `make check-test-health` alongside `make check-privacy` before commit (caps new production source files at `<= 1,200` lines and test files at `<= 1,500` lines; split cohesive sibling modules instead of expanding monoliths).
- **Branch, CI & Release Gate** (keywords: release, verify, tag, CI, `[ci]`, `[test]`, `[verify]`, 发版, 发布, 打 tag, 跑 CI): Never push, tag, or publish a release without explicit user instruction. Docs-only diffs (`docs/`, root `*.md`, `**/AGENTS.md`, `**/CLAUDE.md`) skip `Build, Test & Cross-Compile` unless `[ci]`, `[test]`, or `[verify]` appears in the head commit message; all CI test steps run deterministically with zero automatic retries. See [ci-and-release.md](docs/active/architecture/ci-and-release.md) and [fleet-update.md](docs/active/architecture/fleet-update.md).
- **Documentation Lifecycle**: Keep all Orbit specs in `docs/` under `active/`, `parked/`, or `archive/` with English ASCII filenames, registered in [docs/README.md](docs/README.md). Update matching `docs/active/` specs whenever changing protocol contracts, state machines, or UI/UX structure.
