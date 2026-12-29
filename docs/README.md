# hebi8-Orbit Documentation Index

All architecture contracts, UX specifications, parked design reserves, and historical records for `hebi8-Orbit` live under `docs/` and follow public-repository sanitization rules (see root [AGENTS.md](../AGENTS.md)).

## Steering & Document Precedence

1. **[../FOCUS.md](../FOCUS.md)** — Active direction and `Now / Keep / Parked` priority steering wheel (**Local-first ADE UX over LAN-first distributed complexity**).
2. **Root & Domain `AGENTS.md` files** — Operational rules scoped by execution directory ([../AGENTS.md](../AGENTS.md), [../web/AGENTS.md](../web/AGENTS.md), [../desktop/AGENTS.md](../desktop/AGENTS.md), [../ios/AGENTS.md](../ios/AGENTS.md), [../internal/AGENTS.md](../internal/AGENTS.md)).
3. **`docs/active/`** — Authoritative specifications currently in force (`architecture/` and `ux/`).
4. **`docs/parked/`** — Validated design reserves intentionally frozen for the current focus cycle. Do not treat `parked/` designs as active implementation targets.
5. **`docs/archive/`** — Superseded historical designs and audit records kept solely for decision provenance.

> **Pivoting project focus**: Edit [../FOCUS.md](../FOCUS.md) and move specs between `docs/active/` and `docs/parked/`.

---

## Active Architecture Specifications (`active/architecture/`)

| Document | Scope |
|---|---|
| [overview-and-stack.md](active/architecture/overview-and-stack.md) | System overview, Local-first `127.0.0.1` co-located primary topology + optional LAN/Tailnet Runners, four single-source-of-truth domains (4A), pure-Go (`CGO_ENABLED=0`) + `mygo` desktop stack, and built-in 9-tool stdio MCP/CLI |
| [data-model-and-contracts.md](active/architecture/data-model-and-contracts.md) | SQLite single-writer WAL schema (`internal/store/schema.go` domain map, three lifecycle tiers, composite foreign keys, partial unique indexes), YAML registries, REST/WS frames, live worktree Checkpoint API, and ordered Outbox contract |
| [acp-runner-and-cross-machine.md](active/architecture/acp-runner-and-cross-machine.md) | Thin ACP Runner state machine, 5 ACP hard boundaries, adapter isolation (`agy` / `claude-agent-acp` / `codex-acp`), per-machine external MCP catalog, zero-pollution Git Checkpoints, resource gates, and outbound SSH deploy |
| [context-continuity.md](active/architecture/context-continuity.md) | Context Continuity v1: trusted input provenance, `worker` / `interactive` / `hebi8` tiers with human takeover promotion, event-sourced `context.goal` GoalTrail (`--propose`), `<= 5,000`-unit fresh-instance Working View, and `ContextInjectionMeta` telemetry |
| [session-bus-daemon.md](active/architecture/session-bus-daemon.md) | Standalone `busd/` (`h8o-busd`) module & Wave 1–3 orchestration: `say / read` pseudo-full-duplex, `news` cursor feeds, `<1ms` Hook probe, directed `wakeup_edges` / Fan-in Barrier / `@root` loop, Hub-managed `Worker ⇄ Reviewer` gates, `WakeGate` / `spawn:<projectId>`, and zero-empty-wake `Hebi8` inbox |
| [onboarding-and-machine-setup.md](active/architecture/onboarding-and-machine-setup.md) | Zero-input local startup, one-time pairing codes, per-machine Agent probing & isolated bridge installation, `h8o` CLI, and `hebi8-Orbit.app` |
| [ci-and-release.md](active/architecture/ci-and-release.md) | Branch policy, docs-only CI rules, pre-release verification, release commands, packaging, and `SHA256SUMS.txt` |
| [fleet-update.md](active/architecture/fleet-update.md) | GitHub Releases ETag polling, Runner-before-Hub fleet update ordering, and macOS `.app` bundle replacement contract |

## Active UX Specifications (`active/ux/`)

| Document | Scope |
|---|---|
| [ade-a1-visual-and-preview-spec.md](active/ux/ade-a1-visual-and-preview-spec.md) | Personal ADE appearance & live verification: Lunar Umbra palette, fading filaments, hidden-inset desktop chrome, TrymenT dial, immutable media, curfew/rest, and `?preview=1` routes |
| [subsession-ux-v4-spec.md](active/ux/subsession-ux-v4-spec.md) | v4+ workbench & first-class sub-session contract: desktop proximity nav / 4-tab standalone PWA stack, unified `Composer` & single `14px` telemetry ring, unified `Say` bubbles + full-width `Detail` blocks, OS-native-only subscribed notifications, direct local IDE open, live worktree Source Review, depth-1 sub-sessions (Plan A & `ReviewGate`), and `Hebi8` top-`HEAD` Git-Tree |
| [ade-roadmap-and-pipeline-spec.md](active/ux/ade-roadmap-and-pipeline-spec.md) | Post-v0.3.7 ADE Wave 1–3 pipeline workbench, wakeup diagnostics, read-only `busd` inspection, Runner lease recovery, coalesced receipts, and cross-client read sync (prioritized per [../FOCUS.md](../FOCUS.md)) |
| [voice-input-and-asr-plugin-spec.md](active/ux/voice-input-and-asr-plugin-spec.md) | Pure-Go (`CGO_ENABLED=0` `purego`) macOS native speech engine (`internal/speech/`), unified `h8o speech` CLI, Hub network-wide transcription & unified post-dictation polish (`/api/audio/transcribe`, `/api/audio/polish`, `/api/settings/voice`), in-process desktop loopback bridge, and non-invasive cross-session dictation |
| [interactive-html-surface-spec.md](active/ux/interactive-html-surface-spec.md) | Authoritative Conversational GenUI specification (`orbit-ui` & `orbit-html`): 3-tier selection matrix, `async`/`sync`/`inbox` continuous interaction bridge, complete inline/NDJSON schema & pure arithmetic `$id` grammar, hardened `srcdoc` CSP sandbox & 3-slot lifecycle, top-level runtime prompt contract, codebase module map (`web/src/lib/{orbitUi,htmlSurface}/*`), and regression invariant matrix |

## Parked Design Reserves (`parked/`)

Valuable architectural explorations preserved for future focus pivots, currently frozen under [../FOCUS.md](../FOCUS.md):

| Document | Scope & Current Boundary |
|---|---|
| [peer-mesh-and-v3-spec.md](parked/peer-mesh-and-v3-spec.md) | **S0 shipped & active** (`Project → Part → Location` 3-layer project model, plain-folder in-place execution, controlled `#3b` SQLite Hub handover); **S1–S4 parked** (Route X symmetric `orbitd` merger, Ed25519 multi-writer signed oplogs, decentralized duty-node mesh) |

## Historical Archive (`archive/`)

Superseded early specifications and UX audit records preserved for historical provenance:

| Document | Notes |
|---|---|
| [ux-design-spec-v2.md](archive/ux-design-spec-v2.md) | V2 visual & split-review baseline (superseded by [subsession-ux-v4-spec.md](active/ux/subsession-ux-v4-spec.md) and [ade-a1-visual-and-preview-spec.md](active/ux/ade-a1-visual-and-preview-spec.md)) |
| [ui-ux-and-pa-interface.md](archive/ui-ux-and-pa-interface.md) | V1 information architecture, 3-Tab mobile layout, and initial PA bypass whitelist (superseded by v4/A1, mobile PWA 4-tab stack, and Wave 3 `Hebi8` continuity/bus contracts) |
| [ux-subtraction-review.md](archive/ux-subtraction-review.md) | V1.1 de-noising review that established the single-slot `StatusMark` principle |
| [handoff-2026-11-25-ux-audit.md](archive/handoff-2026-11-25-ux-audit.md) | 2026-11-25 Phase 1 UX audit handoff record |
| [roadmap-and-mvp-verification.md](archive/roadmap-and-mvp-verification.md) | Initial V1 Phase 0–3 roadmap and MVP verification baseline |
| [session-rollover.md](archive/session-rollover.md) | Retired Global Linear Session Rollover (`:seal`/`:renew`, `/rollover`, `/api/v1/settings/rollover`); ordinary sessions rely on native adapter compaction + `hebi8-spine` hooks while `Hebi8` retains explicit manual Git-Tree Fold |

## Live UI Review

Run `pnpm --dir web dev` and open [the workbench preview](http://127.0.0.1:5173/?preview=1#/). Use [the route table and review checklist](active/ux/ade-a1-visual-and-preview-spec.md) to exercise real React components against sanitized local fixtures in `web/src/preview/`.
