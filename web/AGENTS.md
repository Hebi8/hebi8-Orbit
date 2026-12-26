# `web/` — Frontend Workbench & UX Invariants

React 19 + Vite 6 + TypeScript + Tailwind v4 SPA. Read root [../FOCUS.md](../FOCUS.md) and [../AGENTS.md](../AGENTS.md) alongside [A1 visual & preview spec](../docs/active/ux/ade-a1-visual-and-preview-spec.md), [v4 workbench & sub-session spec](../docs/active/ux/subsession-ux-v4-spec.md), and [Wave 1–3 pipeline spec](../docs/active/ux/ade-roadmap-and-pipeline-spec.md).

- `web/src/generated/protocol.ts` is generated from `internal/protocol` via `make gen-types` — never edit it by hand.
- Verify changes with `pnpm --dir web test`, `pnpm --dir web build`, and live preview via `pnpm --dir web dev` (`http://127.0.0.1:5173/?preview=1#/`; non-preview dev auto-detects the local loopback Hub proxy).
- Maintain sanitized fixtures in `web/src/preview/` (`preview=1` exact query parameter only; preview must never call a live Hub, desktop helper, or Ryugi sidecar). Hand-written `.ryugi` artboard synchronization is retired; Ryugi artifact delivery and review remain supported.

## Lunar Umbra Visual Language & Navigation

- **Low-stimulus flat tokens**: Use semantic tokens in `web/src/index.css` — continuous Lunar Umbra canvas, open fading hairlines, `1.35px` orbital phase glyphs, soft translucent ghost-pill controls, and the date-only TrymenT dial (scales with stage, shifts/occults behind solid-paper right docks, stops ticking when hidden; exercise dark/light palettes, roaming, and cross-midnight rest which locks work submissions while preserving drafts and resolved media). Keep the hidden-inset desktop drag region clear of native controls and interactive targets.
- **Single trailing `StatusMark`**: Every list/sidebar row has at most one trailing `StatusMark` slot (`failed > approval > running > ready > armed > resting`; resting is pure blank whitespace). Never render loud colored dots, status pills, literal status text labels, or blurred/glowing shadows (Home urgent rows use `9px` radius + flat `2.5px` solid left arc only). `approval` (`needs-you`) marks gate strictly on active attempts with live blocking pending approvals.
- **Navigation & Sidebar hierarchy**:
  - Desktop (`>= 768px`) primary navigation has 5 items: `总览` / `Hebi8` / `Artifacts` / `管道` / `新建线程` (`管道` shares one entry for all four pipeline views with a single trailing mark: `failed > needs-you > blank`). `已归档` sits at the bottom-left footer; theme switching lives in Settings and `⌘K`.
  - Mobile (`< 768px`) uses standalone PWA metadata (`manifest.webmanifest` + dynamic `theme-color`), keeps 4 bottom tabs (`总览` / `Hebi8` / `Artifacts` / `新建`) on top-level tabs (auto-hiding on secondary stack pages like Sessions/Projects/Pipelines/Settings/Archived and while the software keyboard is open), exposes `管道` in the Home header, and uses a slide-over workspace drawer plus `<` back in `PageHeader`.
  - Project groups use `12px` spacing + `1px` fading divider + folder/group glyph. Child rows indent `8px`. Row hover exposes a direct archive icon with in-place 2-step confirmation (no `···` menu).

## Timeline, Presence (`Say` vs `Response`) & Notifications

- **Single-block process folding & permanent prose**: Collapse each turn's reasoning, commentary, and tool calls into one `过程 · 思考与 N 步调用` disclosure (routine per-turn token metrics fold inside). Keep direct `Say` messages and final answers permanently visible across turns.
- **Per-attempt presence rendering**:
  - Human-participated turns render `bus_say(to="user")` as left-aligned Lunar Umbra chat bubbles (`.say-msg-body`: max-width `68%` desktop main, `82%` split drawer, `92%` mobile) alongside an optional full-width `.turn-response-card` (aligned on the unified timestamp axis) when `Say` omits `end=true`, or `Say(..., end=true)` alone with no duplicate Response card.
  - Unattended turns render quiet `WakeupRail` / `InboundCommRail` + folded `ProcessGroup` + `.turn-response-card`.
  - Non-human wakeups (`timer`, `direct_message`, `feed_alert`, `wake_gate`, delegated initial) MUST NEVER render inside human `.u` speech bubbles; silent `subscribed_wakeup` turns collapse into quiet process rows.
- **OS-native-only notifications (no in-page toast/note panel)**: Deliver notifications exclusively via OS notifications (desktop bridge or Web `Notification` API) — never in-page toast panels — and strictly for subscribed (`humanSubscribed=true`) sessions on page-visible `Say`, visible non-Say `Response`, or live blocking pending `Approval`/`Elicitation`, revoking/clearing immediately on decision, RPC cancel, or attempt end.

## `Composer`, Session Surfaces, Sub-sessions & Hebi8

- **Unified `Composer` & single Lody ring**:
  - Desktop (`>= 768px`) left footer keeps the exact order **`[媒体] · [Agent] · [Model] · [Effort] · [权限图标]`** (gray geometric icons for `Ask`/`Auto`/`Plan`, amber warning icon for `YOLO`/`Full`); conversation context references (`refIds`) are triggered inline via `@` and `/ref` in the textarea (`TaskRefChips` renders/removes selected refs; board `@member` mentions rank first when `members.length > 0`). Mobile (`< 768px`) collapses into `[调参微标] [自动长高输入框] [语音] [发送]` opening a bottom configuration sheet with both Media upload and Context Reference.
  - Composer supports clipboard image/file paste (`Cmd/Ctrl+V`), drag-and-drop, and file-picker multimedia upload (SHA-256 `HEAD` dedup + `PUT /api/blobs/{sha256}`; `?preview=1` runs purely in-memory with zero network calls), persists `attachments` in `composerDrafts`, enables Send with empty text when attachments exist, forces `canInjectInTurn = false` when attachments are present, and renders authenticated thumbnails/lightboxes on `.it.u` and queued bubbles.
  - Left of send uses a **single `14px` ring + percentage badge** (New Thread = Agent quota; active sessions/sub-sessions/Hebi8 = conversation context; upward popover shows context + `5h`/`7d` quotas and reset times).
  - Empty input (no text, attachments, or pending annotations) keeps send truly `disabled`. Main session and split child drawer reuse the exact `Composer` at strictly equal height (`Δtop=0px / Δheight=0px` when no attachment chips are shown) with a continuous `1px` top divider across the sash.
- **Session, `RightCard`, Folder & Source Review**:
  - Keep Session header free of `ssh <alias>`, code-diff buttons, and sub-session dropdowns; code changes (`+N −M` / `Checkpoint`) live inside collapsible `RightCard`.
  - IDE dropdown syncs `preferredIde` globally, opens local filesystem paths directly when client and workspace share the same machine (using authoritative desktop-injected local runner identity over legacy server inference), and places an inline pencil icon after `SSH · <name>`.
  - Plain-folder change strip is full-width (`100%`), transparent with neutral border/rail, bounded-height scrollable with file count when long, remembers collapse state globally, and has no "收进 Artifacts" button.
  - Keep three content tiers distinct: inline media/attachments vs global reusable `Artifacts` vs project-level `Source Review` (Unified/Split diff, revocable `Checkpoint` before send, full-width inline comments, `×` close button).
- **Sub-session v4**: Max depth = 1 (no grandchildren). Sidebar Plan A chevron (`›`/`⌄`) sits in the parent row's left gutter (`0px` title squeeze), auto-expands when opening a full child page, and never auto-collapses on session switch; child status bleeds onto the parent row ONLY when collapsed. Split drawer uses a `40px` bar with custom dropdown (never native `<select>`) and `Maximize2`; full child page uses `PageHeader` `parent / child` breadcrumb. Cross-session rails use `1.5px` (`↗` neutral gray outbound, `↵` muted accent inbound expanding clean Markdown `child_result`, never raw `<pre>`), plus `消息板 →` inside `RightCard`.
- **Hebi8 (`_pa`) & Settings**: Hebi8 attaches no child sessions, renders as a pure `Say` bubble stream (no `.turn-response-card`), auto-folds consecutive silent patrol turns, keeps a single top-right tree icon (`HEAD · 当前活跃段` at top, merged collapsed, `HEAD` count resets on manual fold), and shows an auto-hiding "快速汇总" suggestion bar above the composer when unread top-level count > 0. Project Settings omits redundant default isolation toggles (`Worktree` fixed label in New Thread only), supports independent Part/path edit & delete, uses the Codex-style `~` directory picker with editable breadcrumb, `GripVertical` duty drag rows, and expandable non-local machines with 2-step removal.

## Frontend Testing

- Assert rendered DOM behavior, user interactions, and semantic attributes (`role`, `aria-label`, `data-status-mark`) via offline preview and mocked API/realtime harnesses. Extend existing domain test files in `web/tests/` with table-driven cases instead of adding per-fix fragment files.
- Never `readFileSync` scan `src/` component or library source text (enforced by `make check-test-health`), and avoid locking down decorative SVG pixel dimensions or brittle `:nth-child` structural indices.
