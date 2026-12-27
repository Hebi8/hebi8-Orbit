# `h8o-busd` — Asynchronous Session Mailbox & Event Wakeup Daemon

`busd/` is a standalone, zero-CGO Go module (`github.com/Hebi8/hebi8-Orbit/busd`) implementing the architecture contract in [../docs/active/architecture/session-bus-daemon.md](../docs/active/architecture/session-bus-daemon.md).

It has zero Go import dependency on `github.com/Hebi8/hebi8-Orbit/internal/...` so it can be developed in-repo and split into an independent repository with zero code changes.

## Key Capabilities

- **Single-writer SQLite WAL store** (`ncruces/go-sqlite3`, `MaxOpenConns=1`, `_txlock=immediate`) with an independent read-only query pool (`mode=ro`, `query_only(1)`), authority-less POSIX & Windows `file:...` URI handling, and `2 MiB` page byte-budget pagination on `ReadDirectMessages` / `PullNews`.
- **Five state-machine invariants**:
  1. `running`/`detached -> idle` unread zero-loss fallback (`turn_end_unread`), deducting `msg_id`s already covered by open (`pending`/`leased`) tickets.
  2. Sliding debounce coalescing (`debounce_ms` default `1200ms`, strict `5000ms` hard cap on both initial creation and subsequent slides), immediate urgent promotion, and unified `all_items_consumed` cleanup across direct + feed payloads (`ReadDirectMessages`, `PullNews`, `NackWakeTicket`, and expired lease reclaim).
  3. Strict per-mailbox global FIFO head-of-line isolation (`MIN(ticket_seq)` among `pending`/`leased`), monotonic `lease_seq` ABA validation on `Ack`/`Nack`, host migration handoff, and exponential backoff (`1s -> 2s -> ... <= 60s`).
  4. One-shot (`once`) atomic self-completion plus `interval` and pure-Go 5-field `cron` scheduling (with embedded `time/tzdata` and DST spring-forward safety).
  5. Atomic lifecycle cascade cleanup on `archived` / `cancelled` mailboxes.
- **RSS 2.0 / Atom 1.0 poller** with `ETag` / `Last-Modified` (`304 Not Modified`), `4 MiB` response body cap, exponential failure backoff, `feed_url` change cache reset & stale write-back guard, `UNIQUE(topic_id, dedup_key)` deduplication, and subscriber `wake_mode` (`never` | `match` | `always`) + `wake_filter` evaluation.
- **Transport & Lifecycle**:
  - Local Unix domain socket (`0600` socket perms; `0700` on newly created or default `.../busd` dir without mutating arbitrary pre-existing parent directories) and/or TCP HTTP with constant-time `Authorization: Bearer <token>` enforcement.
  - Active RW/RO `SELECT 1` `/v1/healthz` (HTTP `503` on DB failure), non-busy-waiting long-poll `/v1/wake/claim` (`wait_ms <= 30000`), and read-only query routes (`GET /v1/mailboxes/list`, `GET /v1/subscriptions/list`, `GET /v1/wake/list`).
  - Stage 1 lifecycle: resolves `os.Executable()` + `filepath.EvalSymlinks` once at startup; graceful shutdown cancels root request contexts, closes listeners (`UnixListener.Close()` unlinks once), drains background loops and all active HTTP handlers before closing SQLite. (Fleet self-update restart exit-code `75` integration belongs to Stage 2.)
- **Agent interfaces**:
  - `h8o-busd mcp-serve`: strict 4-tool stdio MCP server (`bus_say`, `bus_read`, `bus_news`, `bus_subscribe` unifying `webhook -> rss -> topic -> cron` with `timezone`; `bus_schedule` remains a hidden `tools/call` execution alias), bound `ORBIT_BUS_MAILBOX` identity (Stage 1; per-session HMAC/Delegate tokens belong to Stage 2), and unread piggybacking (`unread_direct` / `unread_hint` at top level of the JSON encoded inside `result.content[0].text`). Exits cleanly on `SIGINT`/`SIGTERM` even when stdin stays open.
  - `h8o-busd hook-check`: zero-noise fail-open unread probe (`--format text|claude-hook`). Local Unix Socket IPC round-trip is `<1ms` (total cold-start CLI invocation is a few milliseconds); `--timeout` is strictly clamped to `(0, 150ms]`.

## Quick Start

```sh
# Run race-detector tests and build from repository root
make test-bus
make build-bus

# Start daemon on default local Unix socket (~/.local/share/hebi8-orbit/busd/busd.sock)
./bin/h8o-busd up

# Or start with authenticated TCP HTTP (e.g., on Windows or hub-node)
./bin/h8o-busd up --socket="" --http-listen 127.0.0.1:4320 --http-token "example-secret-token"

# Run strict 4-tool stdio MCP server for a session mailbox
ORBIT_BUS_MAILBOX=task:01JEXAMPLE ./bin/h8o-busd mcp-serve

# Run PostToolUse hook probe (0-byte stdout when silent or on failure)
ORBIT_BUS_MAILBOX=task:01JEXAMPLE ./bin/h8o-busd hook-check --format claude-hook

# Claim, Ack, and Nack wake tickets (lease_seq + owner required on ack/nack)
./bin/h8o-busd wake claim --host-id orbit-hub --lease-owner hub-node --wait-ms 5000
./bin/h8o-busd wake ack --ticket-id <ticket_id> --owner hub-node --lease-seq 1
./bin/h8o-busd wake nack --ticket-id <ticket_id> --owner hub-node --lease-seq 1 --error "busy"
```

## Example Remote Configuration

```sh
export ORBIT_BUS_URL="https://orbit.example.ts.net/bus"
export ORBIT_BUS_TOKEN="example-secret-token"
export ORBIT_BUS_MAILBOX="task:01JEXAMPLE"
```
