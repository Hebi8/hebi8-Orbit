# `internal/`, `cmd/` & `busd/` — Go Core, Runner, CLI & Session Bus

Pure-Go (`CGO_ENABLED=0`) backend core (`cmd/h8o-hub`, `cmd/h8o-runner`, `cmd/h8o`, `cmd/gen-ts`, `internal/*`) and standalone Session Bus module (`busd/` -> `h8o-busd`). Read root [../FOCUS.md](../FOCUS.md) and [../AGENTS.md](../AGENTS.md) first, and open the matching L2 specification below before modifying schemas, state machines, or cross-process protocols.

## 1. Core Backend Invariants & Anti-Patterns (Never Violate)

- **Single Protocol Source (`internal/protocol/`)**: Define all REST/WS DTOs, enums, and SQLite check constants exclusively in `internal/protocol/` (registering generated types in `registry.go`) and run `make gen-types` immediately. Never hand-edit `web/src/generated/protocol.ts`.
- **SQLite Single-Writer WAL Discipline (`internal/store/`)**: `h8o-hub` opens one serialized writer connection (`MaxOpenConns(1)`, `_txlock=immediate` / `BEGIN IMMEDIATE`) plus a separate read-only pool (`mode=ro`) via pure-Go `ncruces/go-sqlite3`. Keep domain writes, `events` appends, and `inbox_items` / notification watermark projections atomic in one write transaction (rolling back watermarks on concurrent cancelled approvals and capping initial `SetTaskHumanSubscription(true)` floors to the current max task event seq).
- **Thin ACP Runner, Zero Zombie Approvals & Workspace Safety (`internal/runner/`, `internal/gitops/`)**: Communicate with `agy`, `claude-agent-acp`, and `codex-acp` strictly via `github.com/coder/acp-go-sdk` with per-session serialization and persistent SQLite Outbox. Pending approvals/elicitations must clean up immediately on `<-ctx.Done()` (handling concurrent decision races), expire atomically on terminal attempt transitions, and get swept by `ScanExpiredApprovals`. Package Git checkpoints via temporary index (`git read-tree`) with zero working-tree pollution; execute plain folders in place without shadow Git repos; enforce `approvals.decided_by == "human"` (`403` for non-human bypasses) on `ssh_deploy`.
- **Context Continuity & Depth-1 Sub-Sessions (`internal/hub/`)**: Enforce max child sub-session depth = 1 (`parent_task_id` cannot nest grandchildren). Keep fresh-instance `AssembleWorkingView` envelopes strictly `<= 5,000` units and `<group_shared_context>` `<= 800` units. Do not reintroduce retired Global Linear Session Rollover, `context.decision` ledgers, or two-phase reaction outboxes.
- **Standalone `busd/` Module Isolation**: `busd/` (`busd/go.mod`) must maintain **zero** Go import dependency on `github.com/Hebi8/hebi8-Orbit/internal/...` (verify with `make test-bus`). Multi-endpoint ETag pollers must preserve newly established ETag baselines across partial failures and emit zero empty wakeups unless wake filters match.
- **Parked Route X Boundary**: Preserve `Project → Part → Location`, plain-folder execution, and controlled `#3b` SQLite Hub handover (`internal/handover`), without building multi-writer oplogs or symmetric `orbitd` mesh mergers ([peer-mesh-and-v3-spec.md](../docs/parked/peer-mesh-and-v3-spec.md)).

## 2. Mandatory Step-In Specification Routing (Open Before Editing)

| Task / Subsystem Area | Required L2 Specification (`docs/active/`) |
|---|---|
| System topology, 4A source-of-truth boundaries, 9-tool built-in stdio MCP catalog, package map | [overview-and-stack.md](../docs/active/architecture/overview-and-stack.md) |
| SQLite WAL schema, composite foreign keys, partial unique indexes, REST/WS frames, live worktree Checkpoint API | [data-model-and-contracts.md](../docs/active/architecture/data-model-and-contracts.md) |
| Thin ACP Runner state machine, 5 ACP hard boundaries, external MCP catalog (`mcp.json`), Git checkpoints, outbound SSH deploy | [acp-runner-and-cross-machine.md](../docs/active/architecture/acp-runner-and-cross-machine.md) |
| Trusted input provenance, `worker` / `interactive` / `hebi8` tiers, `context.goal` GoalTrail, `AssembleWorkingView`, `ContextInjectionMeta`, Hebi8 fold | [context-continuity.md](../docs/active/architecture/context-continuity.md) |
| `h8o-busd` daemon, `bus_say`/`bus_read`(`wait_ms`)/`bus_news`/`bus_subscribe`, `WakeGate`, `Worker ⇄ Reviewer ⇄ Arbiter` gates | [session-bus-daemon.md](../docs/active/architecture/session-bus-daemon.md) |
| Zero-input local startup, pairing codes, per-machine Agent probing, `agent_auth.v1` login flow, `h8o` CLI subcommands | [onboarding-and-machine-setup.md](../docs/active/architecture/onboarding-and-machine-setup.md) |
| GitHub Releases ETag polling, Runner-before-Hub fleet update ordering, macOS `.app` bundle replacement | [fleet-update.md](../docs/active/architecture/fleet-update.md) & [ci-and-release.md](../docs/active/architecture/ci-and-release.md) |
| Native speech engine (`internal/speech/`, `h8o speech`), `/api/audio/{transcribe,polish}`, Voice Mode effort clamp & standby release | [voice-input-and-asr-plugin-spec.md](../docs/active/ux/voice-input-and-asr-plugin-spec.md) |

## 3. Canonical Backend Primitives (Reuse Before Inventing)

- **Schema & Protocol**: Authoritative SQLite DDL lives in `internal/store/schema.go` (and `busd/internal/store/`); shared types/enums live in `internal/protocol/{dto,enums,continuity,goals,mcp,registry}.go`.
- **Store & Hub Seam Helpers**: Serialized write transactions and RO queries in `internal/store/store.go`; Working View & group context budgeters in `internal/hub/{working_view,group_context,context_goals}.go`; in-turn injection & `bus_read(wait_ms)` standby in `internal/hub/in_turn.go`; built-in MCP server & Runner delegate proxy in `internal/mcpserver/server.go` and `internal/runner/local_delegate.go`.
- **Test Harnesses (Do Not Duplicate Setup Boilerplate)**:
  - `internal/store`: `openTestStore(t)` (`internal/store/store_test.go`).
  - `internal/hub` (L1 default, zero `h8o-busd` subprocess): `setupTestHub(t, cfgMut, ryugiRunner)` (`internal/hub/hub_test.go`) and in-process `newFakeStandbyBusd(t)` (`internal/hub/in_turn_inject_test.go`).
  - `internal/hub` (L2 real `h8o-busd` IPC only): `setupBusHubEnv` / `setupMultiProjectBus` (`internal/hub/bus_fixtures_test.go`, strictly capped by `MAX_HUB_BUSD_FIXTURES` in `scripts/check-test-health.sh`).
  - `internal/runner`: `newTestEnv(t)` with in-memory `FakeAcpDriver` and copied seed Git repos (`internal/runner/runner_fixtures_test.go`).

## 4. Test Harness Tiers & Health Ceilings

- **L0 — Pure Functions**: Deterministic, zero-I/O table-driven unit tests for parsers, budget/trimming invariants, and policy matchers. Always call `t.Parallel()`.
- **L1 — In-Process SQLite / HTTP Hub & Runner**: Default integration tier (`openTestStore`, `setupTestHub`, `newTestEnv`). Call `t.Parallel()` on every isolated `TempDir` test that does not mutate process-wide state (`t.Setenv`, `os.Chdir`, global loggers).
- **L2 — Cross-Process `h8o-busd` & Git E2E**: Reserved strictly for real `h8o-busd` IPC, `WakeGate`, wakeup-edge routing, process handover, and real Git worktree plumbing. Keep `make check-test-health` green (enforces file-size ceilings `<= 1,200` prod / `<= 1,500` test LOC, `h8o-busd` fixture ceiling, and `internal/runner` parallel test ceiling).
