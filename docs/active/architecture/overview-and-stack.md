# System Overview & Technology Stack (`hebi8-Orbit`)

- **Project & Repository**: **`hebi8/orbit`** (CLI `h8o`, Hub `h8o-hub`, Runner `h8o-runner`, Session Bus `h8o-busd`, Desktop Client `h8o-client`), Apache-2.0 repository **`github.com/Hebi8/hebi8-Orbit`**.
- **Positioning**: Single-user, **Local-first** Agent Development Environment (ADE) delivery, orchestration, and code/artifact review workbench.
- **Core Stack**: **100% Pure Go (`CGO_ENABLED=0`, Go `1.27.3+`) + React 19 / Vite 6 / Tailwind v4 SPA/PWA + `egoist/mygo` thin native desktop shell**, built directly on standard upstream ACP (`github.com/coder/acp-go-sdk` for `agy`, `claude-agent-acp`, and `codex-acp`), an isolated Session Bus daemon (`busd/`), a 9-tool built-in stdio MCP server (`h8o mcp-serve`, retaining `bus_schedule` only as a hidden call alias), and zero-token `h8o` CLI subcommands.
- **Local-First, LAN-Second Steering ([FOCUS.md](../../../FOCUS.md))**: By default, `h8o-client`, `h8o-hub`, the primary `h8o-runner`, and `h8o-busd` co-locate on the user's primary machine over `127.0.0.1` loopback with zero manual network setup and zero remote-parity compromise. Logical projects (`Project → Part → Location`) abstract workspace paths so optional LAN/Tailnet Runners and human-approved outbound SSH deployment targets attach without changing the local workflow.

---

## 1. Topology & Network Boundaries

### 1.1 Local-First Primary Home + Optional Peer Extensions

Orbit operates cleanly on a single developer machine out of the box and scales optionally across auxiliary machines using sanitized logical roles:

| Logical Role | Default Bind / Transport | Runtime Components | Responsibility & Security Boundary |
|---|---|---|---|
| **Primary Local Host** (`hub-node` in examples) | `127.0.0.1` loopback (optional Tailscale HTTPS via `tailscale serve` when multi-device access is enabled) | `h8o-client` (or browser) + `h8o-hub` + local `h8o-runner` + `h8o-busd` + Agent CLIs (`agy` / `claude` / `codex`) | Zero-input local ADE home: single-writer SQLite WAL Hub, primary workspace execution (isolated Git worktrees or in-place plain folders), native OS notifications, direct local IDE handoff, and optional `macOS` native speech (`internal/speech/`) |
| **Optional Auxiliary Runner** (`mac-node` / `aux-node` in examples) | Outbound WebSocket (`WSS` / `WS`) + Git Smart HTTP to Hub | Standalone `h8o-runner` single binary + local Agent CLIs | Executes tasks routed by `Project → Part → Location` or capability tags with persistent local SQLite Outbox and optional exclusive-resource probes; going offline never blocks local work |
| **Optional Deploy Target** (`deploy-vps` in examples) | Outbound SSH from Hub (`ssh_outbound` only) | Standard SSH + Git / Docker / service manager (**zero** Orbit daemons or Agent CLIs) | **One-way isolation**: Hub connects outbound via `SshDeployExecutor` strictly after `approvals.decided_by == "human"` verification; remote targets never dial back into the Hub |
| **Mobile / Secondary Browser** | Authenticated HTTPS / WSS (e.g. LAN or Tailnet MagicDNS) | Standalone 4-tab React PWA | Stateless view and steering client (`ock_...` Bearer token + optional `Tailscale-User-Login` allowlist) |

> **Parked Boundary**: The 3-layer project model (`Project → Part → Location`), plain-folder execution, and controlled `#3b` SQLite Hub handover (`internal/handover/`) are active. Symmetric multi-writer `orbitd` peer-mesh designs remain frozen in [peer-mesh-and-v3-spec.md](../../parked/peer-mesh-and-v3-spec.md).

### 1.2 Four-Component Runtime Topology

```mermaid
flowchart TB
    subgraph Client["Stateless Client Surfaces"]
        Desktop["Desktop: h8o-client (egoist/mygo WebView) or Local Browser\nUnified Say + Detail Timeline · 4-Tier Conversational GenUI\nLive Worktree Source Review · Direct Local IDE Open · OS Notifications"]
        Mobile["Mobile / Secondary Client: 4-Tab Standalone PWA\nOverview · Assistant (Hebi8) · Artifacts · New Thread"]
    end

    subgraph PrimaryHost["Primary Host (127.0.0.1 Loopback Co-Located Default)"]
        Hub["h8o-hub (Pure-Go Single Binary · Embedded SPA)\n• Single-Writer SQLite WAL + Read-Only Query Pool\n• Dynamic Pairing, YAML/DB Registry & Passkey/Token Auth\n• Live Worktree Checkpoints & Git Smart HTTP Mirror\n• Sub-Session ReviewGate (Worker ⇄ Reviewer ⇄ Arbiter)\n• BusBridge + Hebi8 Runtime + Outbound SshDeployExecutor"]
        Busd["h8o-busd (Standalone Go Module · busd/)\n• Unix Socket / Loopback HTTP · Own SQLite WAL\n• Direct Mailboxes · RSS/Webhook/GitHub Feeds · Cron · Wake Leases"]
        LocalRunner["Local h8o-runner (Pure-Go · coder/acp-go-sdk)\n• agy / claude-agent-acp / codex-acp Drivers\n• Ordered SQLite Outbox & Zero-Pollution Git Checkpoints\n• Local Unix Socket Delegate for Built-In MCP & h8o CLI"]
        OptSidecar["Optional External Seams (Fail-Open)\n• Artifact Review Sidecar (ryugi, when installed)\n• External Continuity Hook Snapshot (h8s, <15ms fail-open)"]
    end

    subgraph OptionalPeers["Optional Remote Extensions"]
        PeerRunner["Auxiliary LAN / Tailnet h8o-runner\n(Outbound WSS + Git Smart HTTP)"]
        DeployTarget["Isolated Deploy Host (deploy-vps)\n(Outbound Human-Approved SSH Only)"]
    end

    Desktop <-->|"127.0.0.1 Loopback HTTP/WS\n(or Authenticated HTTPS/WSS)"| Hub
    Mobile <-->|"Authenticated HTTPS/WSS"| Hub
    Hub <-->|"Unix Socket / Loopback HTTP\n(Managed Lifecycle + WakeClaimLoop)"| Busd
    Hub <-->|"Local WS"| LocalRunner
    Hub -.->|"Optional CLI / Local HTTP"| OptSidecar
    PeerRunner -->|"Outbound WSS + Git Smart HTTP"| Hub
    Hub -->|"Outbound SSH (Human Approval Required)"| DeployTarget
```

---

## 2. Core Boundaries, Four Single Sources of Truth (4A) & Repo Hygiene

### 2.1 Four Single Sources of Truth (Zero Dual-Master Drift)

| Fact Domain | Single Source of Truth | Mutation & Sync Path | Forbidden Anti-Pattern |
|---|---|---|---|
| **Codebase & Architecture Contracts** | Target Git repository (code + `docs/`) | Committed and reviewed via Git worktrees / plain-folder diffs | Never maintain shadow copies of project architecture in external memory stores or assistant state |
| **Runtime Tasks, Attempts, Events, Checkpoints & Approvals** | Hub single-writer SQLite (`orbit.sqlite`, WAL) | Serialized `BEGIN IMMEDIATE` write transactions in `h8o-hub` projecting atomically into `events` and `inbox_items` | Never perform dual-master client/runner DB writes or bypass `internal/protocol` enums |
| **Async Mailboxes, Subscriptions & Wake Leases** | `h8o-busd` SQLite (`bus.sqlite`, WAL) | `busd/` HTTP/Unix-socket APIs bridged by `internal/hub/bus_bridge*.go` | Never import `internal/...` packages inside `busd/` |
| **Optional Cross-Project Personal Continuity** | External CLI/MCP hooks on the user's machine (e.g. `SessionStart` hooks or optional `h8s`/`h8c` URI references) | Fail-open external hooks (`< 15ms` snapshot budget when present; zero requirement when absent) | Never hard-couple Orbit core startup or tests to personal external memory daemons |

### 2.2 Architectural Restraint Principles

1. **No multi-agent chatroom daemons or consensus meshes**: Cross-model review and parallel work run through depth-1 observable sub-sessions (`parent_task_id`, `ReviewGate` `Worker ⇄ Reviewer ⇄ Arbiter`) over Session Bus `busd`.
2. **Protect upstream Agent tool budgets**: `h8o mcp-serve` exposes strictly **9 compact built-in stdio MCP tools** (`orbit_spawn_child`, `orbit_list_children`, `orbit_read_child`, `orbit_send_child`, `orbit_cancel_child`, `bus_say`, `bus_read`, `bus_news`, `bus_subscribe`, plus `bus_schedule` as a hidden `tools/call` compatibility alias), proxied over the Runner's local Unix socket with `X-Orbit-Delegate-Token`.
3. **No external message brokers (Redis / NATS / Kafka)**: Single-writer SQLite WAL + Runner persistent ordered SQLite Outbox + `h8o-busd` wake leases handle local and intermittent LAN/Tailnet execution deterministically.
4. **Native conversational UI first, optional external sidecars second**: Inline micro-controls (`{{ui:...}}`), streaming control flows (```` ```orbit-ui ````), lazy `beautiful-mermaid` diagrams, hardened `srcdoc` interactive HTML surfaces (```` ```orbit-html ````), and live worktree code diffs (`react-diff-view` + `shiki`) run natively inside the embedded SPA with zero external processes. External `ryugi-artifacts` integration remains strictly an optional black-box sidecar when configured.

### 2.3 Public Repository Hygiene (`Hebi8/hebi8-Orbit`, Apache-2.0)

- **Zero personal environment leakage**: Code, documentation, YAML templates, test fixtures, and previews must never contain real usernames, personal paths, Tailscale CGNAT IPs, real `*.ts.net` domains, personal hostnames, emails, or secrets. Use generic placeholders (`hub-node`, `mac-node`, `aux-node`, `deploy-vps`, `orbit.example.ts.net`, `user@example.com`, `/home/orbit`, RFC 5737 TEST-NET IPs).
- **Externalized runtime state**: User configuration lives in `~/.config/hebi8-orbit/` and runtime data in `~/.local/share/hebi8-orbit/`.
- **Mechanical pre-commit gates**: Every commit must pass `make check-privacy`, `make check-test-health` (enforcing file-size, fixture, and anti-cement ceilings), and `make check-attribution`.

---

## 3. Technology Stack & Origin Security

| Layer | Choice | Rationale |
|---|---|---|
| **Core Language** | **Go `1.27.3+` (`CGO_ENABLED=0`)** | Single static cross-compiled binaries across `darwin/arm64`, `linux/amd64`, and `windows/amd64` with ~15–30 MB RSS |
| **ACP SDK** | `github.com/coder/acp-go-sdk` (`v0.20.0+`) | Standard stdio JSON-RPC framing, session lifecycle, permission requests, and cancel propagation across `agy`, `claude-agent-acp`, and `codex-acp` |
| **Embedded SQLite** | `github.com/ncruces/go-sqlite3` | Pure-Go (`CGO_ENABLED=0`) SQLite 3 with WAL, composite foreign keys, partial unique indexes, and online backup |
| **HTTP / WebSocket** | `go-chi/chi/v5` + `coder/websocket` | Minimal standard `net/http` routing and heartbeat/backpressure WebSocket transport |
| **Native Speech (macOS)** | `ebitengine/purego` (`internal/speech/`) | Dynamic Objective-C / Speech framework binding without CGO (`h8o speech` CLI & loopback transcription) |
| **Desktop Shell** | `github.com/egoist/mygo` (`desktop/`) | Pure-Go native WebView shell (`WKWebView` / `WebKitGTK` / `WebView2`), hidden-inset titlebar, and OS notifications without Electron/Node bloat |
| **Web / PWA Workbench** | React 19 + TypeScript + Vite 6 + Tailwind v4 + TanStack Query + Zustand | Embedded into `h8o-hub` via `embed.FS`, supporting offline `?preview=1` fixtures, `react-diff-view` + `shiki` code review, and lazy `beautiful-mermaid` |

### Authentication & Sandboxing Boundaries

- **Never trust `RemoteAddr == 127.0.0.1` alone**: Reverse proxies (such as `tailscale serve`) also forward from loopback. Every Hub API request validates explicit credentials (`ock_...` Bearer client token, Runner token hash, one-time `/api/auth/handoff` code, `X-Orbit-Dev-Token`, or configured `Tailscale-User-Login`).
- **Hardened `srcdoc` CSP for `orbit-html`**: Interactive HTML surfaces mount inside `sandbox="allow-scripts"` (without `allow-same-origin`) and a leading `<meta http-equiv="Content-Security-Policy">` (`default-src 'none'; connect-src 'none'; form-action 'none'`), communicating strictly via structured `postMessage`.

---

## 4. Repository Layout (Codebase Map)

```text
hebi8-orbit/
├── FOCUS.md                        # Active Now / Keep / Parked priority steering
├── AGENTS.md                       # Root commands, engineering gates & privacy rules
├── Makefile                        # Pure-Go build, test, gen-types & health gates
├── scripts/                        # check-privacy.sh, check-test-health.sh, check-attribution.py, package-mac-app.sh
├── configs/                        # Sanitized *.example.yaml configuration templates
├── cmd/
│   ├── h8o-hub/                    # Control plane HTTP/WS server & embedded SPA host
│   ├── h8o-runner/                 # Thin ACP execution daemon
│   ├── h8o/                        # Unified CLI (up, tasks, deliveries, child, bus, context, speech, network)
│   └── gen-ts/                     # Go -> web/src/generated/protocol.ts generator
├── internal/                       # See internal/AGENTS.md
│   ├── protocol/                   # Single source of truth for DTOs, enums & WS frames
│   ├── store/                      # SQLite single-writer WAL schema.go, migrations & queries
│   ├── hub/                        # HTTP/WS handlers, scheduler, Working View, ReviewGate, BusBridge, Voice
│   ├── runner/                     # ACP adapter drivers, session serialization, Outbox & worktree manager
│   ├── mcpserver/                  # Built-in 9-tool stdio MCP server (h8o mcp-serve)
│   ├── gitops/                     # Zero-pollution Git checkpoints, bare mirror & worktree diffs
│   ├── handover/                   # Controlled #3b SQLite Hub duty handover
│   ├── speech/                     # Pure-Go macOS native speech / ASR binding
│   └── updater/                    # Fleet release ETag checker & self-update installer
├── busd/                           # Standalone Session Bus Go module (h8o-busd; zero internal/ imports)
├── desktop/                        # Standalone Pure-Go egoist/mygo desktop client module (h8o-client)
├── web/                            # React 19 + Vite 6 + Tailwind v4 SPA/PWA (see web/AGENTS.md)
│   ├── src/                        # Components, session timeline, Composer, orbitUi, htmlSurface, preview
│   └── tests/                      # Behavioral unit & DOM integration tests
└── docs/                           # See docs/README.md (active/, parked/, archive/)
```
