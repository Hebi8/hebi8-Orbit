# `internal/`, `cmd/` & `busd/` — Go Core, Runner & Session Bus Invariants

Pure-Go (`CGO_ENABLED=0`) backend core (`cmd/h8o-hub`, `cmd/h8o-runner`, `cmd/h8o`, `cmd/gen-ts`, `internal/*`) and standalone Session Bus module (`busd/` -> `h8o-busd`). Read root [../FOCUS.md](../FOCUS.md) and [../AGENTS.md](../AGENTS.md) alongside the active architecture contracts in [../docs/README.md](../docs/README.md).

- Route X decentralized peer mesh ([../docs/parked/peer-mesh-and-v3-spec.md](../docs/parked/peer-mesh-and-v3-spec.md)) is **parked** under [../FOCUS.md](../FOCUS.md): preserve `Project → Part → Location`, plain-folder execution, and controlled `#3b` SQLite Hub handover (`internal/handover`), without building multi-writer oplogs or `orbitd` daemon mergers.

## Core Backend Contracts

- **Single Protocol Source (`internal/protocol/`)**:
  - Define all REST/WS DTOs, enums, and SQLite check constants exclusively in `internal/protocol/` (registering generated types in `registry.go`).
  - Run `make gen-types` immediately after any protocol edit so `web/src/generated/protocol.ts` stays in sync.
- **SQLite Single-Writer WAL Discipline (`internal/store/`)**:
  - Use pure-Go `ncruces/go-sqlite3` (`CGO_ENABLED=0`). `h8o-hub` opens one serialized writer connection (`MaxOpenConns(1)`, `_txlock=immediate` / `BEGIN IMMEDIATE`) plus a separate read-only pool (`mode=ro`) for heavy queries.
  - Maintain the three-tier table separation (unified `events` stream / `tasks` & `attempts` / immutable `deliveries`, `annotations`, `approvals`), composite foreign keys, partial unique indexes, serialized settings updates (e.g. `preferredIde`, voice settings), and monotonic notification watermarks (rolling back watermarks on concurrent cancelled approvals and capping initial `SetTaskHumanSubscription(true)` floors to the current max task event seq; see [data-model-and-contracts.md](../docs/active/architecture/data-model-and-contracts.md)).
- **Thin ACP Runner, Approvals & Delivery (`internal/runner/`, `internal/gitops/`)**:
  - Communicate with `agy`, `claude-agent-acp`, and `codex-acp` strictly via `github.com/coder/acp-go-sdk` with per-session serialization and persistent SQLite Outbox ([acp-runner-and-cross-machine.md](../docs/active/architecture/acp-runner-and-cross-machine.md)).
  - **Zero zombie approvals**: Pending permission and elicitation requests MUST clean up immediately on per-RPC `<-ctx.Done()` cancellation (handling concurrent `HandleApprovalDecision` races safely), expire atomically on terminal attempt transitions (`AttemptSucceeded`, `AttemptNeedsVerification`, `AttemptFailed`, `AttemptCancelled`), and get swept by `ScanExpiredApprovals`.
  - **Workspace & Deploy boundaries**: Package Git checkpoints with zero working-tree pollution via temporary index (`git read-tree`); execute plain folders in place without shadow Git repos. Enforce `approvals.decided_by == "human"` on `ssh_deploy` execution (`403` for PA/agent bypasses).
- **Context Continuity & Hebi8 Fold (`internal/hub/`)**:
  - Enforce max child sub-session depth = 1 (`parent_task_id` cannot nest grandchildren).
  - Keep fresh-instance `AssembleWorkingView` envelopes (including `<turn_presence>`, `<hebi8_fold_opening>`, and `<hebi8_participated_inbox>`) strictly `<= 5,000` units ([context-continuity.md](../docs/active/architecture/context-continuity.md)). Global Linear Session Rollover is retired; only `Hebi8` (`_pa`) retains manual Git-Tree Fold (`POST /api/hebi8/fold`).
- **Session Bus & Polling Boundaries (`internal/hub/`, `busd/`)**:
  - `busd/` (`github.com/Hebi8/hebi8-Orbit/busd`) owns its own `busd/go.mod` and MUST maintain zero Go import dependency on `github.com/Hebi8/hebi8-Orbit/internal/...` (verify with `make test-bus`; see [session-bus-daemon.md](../docs/active/architecture/session-bus-daemon.md)).
  - Multi-endpoint ETag pollers (such as GitHub ETag feeds) must preserve newly established ETag baselines across partial endpoint failures and advance feed cursors with zero empty wakeups unless wake filters explicitly match.

## Test Harness Tiers

- **L0 — Pure Functions**: Deterministic, zero-I/O unit tests for parsers, token normalization, budget/trimming invariants, and policy matchers. Always call `t.Parallel()`.
- **L1 — In-Process SQLite / HTTP Hub & Runner**: Default integration tier. Use in-process `store.Store` and non-daemon `hub.Server` fixtures (without spawning `h8o-busd`) together with in-memory `FakeAcpDriver` and copied seed Git repos. Call `t.Parallel()` on every isolated `TempDir` test that does not call `t.Setenv`/`os.Setenv`/`os.Chdir` or mutate package globals.
- **L2 — Cross-Process `h8o-busd` & Git E2E**: Reserved strictly for real `h8o-busd` IPC, `WakeGate`, wakeup-edge routing, process handover boundaries, and real Git worktree/checkpoint plumbing. Keep serial tests limited to `t.Setenv` or process-global fixtures, and keep `make check-test-health` green.
