# Interactive Surface & Frameless Streaming UI (`orbit-ui` & `orbit-html`) Specification

This specification defines Orbit's two complementary conversational UI layers for `hebi8-Orbit`, a single-user personal Local-first ADE workbench:

- **Frameless Streaming Intelligent UI (`orbit-ui`)**: Native, zero-card-border inline micro-controls (`{{ui:...}}`) and progressive NDJSON/JSON between-paragraph control flows (```` ```orbit-ui ````) woven directly into assistant prose, paired with a continuous **`async` / `sync` / `inbox`** interaction bridge that blurs multi-turn reasoning and live human steering without breaking `Say` bubble rhythm.
- **Unified Interactive HTML Surface (`orbit-html`)**: One sandboxed HTML canvas subsystem for rich custom visualizations that mounts interchangeably across three user-switchable slots (**Top/Inline**, **Right Split Stage**, and **Pop-out Window**), with de-boxed inline filament anchors and `Say`-bubble launchers.

---

## Part I — Frameless Streaming Intelligent UI (`orbit-ui`)

### 1. Dual Frameless Syntax & Streaming Guards

`orbit-ui` activates **strictly** when `<Md>` renders projected assistant prose with `surfaceContext` (`Segments.tsx` `MsgSegmentRow` and `BusReplyRow`). User `.u` bubbles, `FilePreviewModal`, `WakeupRail`, `InboundCommRail`, inline code spans (`` `...` ``), and ordinary code fences never activate `orbit-ui`.

- **Sentence-inline micro-controls (`{{ui:<kind> ...}}`)**:
  - Parsed via a custom remark AST transform (`remarkOrbitUiInline` in `web/src/lib/orbitUi.ts`) that walks `text` nodes only (skipping `code`, `inlineCode`, and `html` nodes) into phrasing `<span data-orbit-ui-inline="...">` elements rendered by `<OrbitUiInline>`.
  - Supported kinds (`key="value"` or `key=value`; deterministic fallback `inl-<ordinal>`; default `mode="async"`, except `action` which defaults to `mode="sync"`):
    - `seg`: `{{ui:seg id="conc" options="2|4*|6" label="并发"}}` (`*` suffix or explicit `value` marks initial choice).
    - `toggle` (alias `switch`): `{{ui:toggle id="prefetch" label="漫游预取" value=true}}` (also accepts `default`).
    - `num`: `{{ui:num id="mem" min=64 max=512 step=32 value=256 unit="MB" label="缓存"}}`.
    - `action`: `{{ui:action id="run_bench" label="直接跑压测" mode="sync"}}`.
  - **Streaming incomplete-tail guard**: While `surfaceContext.streaming === true`, `stripStreamingIncompleteOrbitUiTail` strips any unclosed trailing `{{ui:...` outside fenced code blocks and inline backticks so partial inline markup never flashes raw syntax before `}}` arrives.
- **Between-paragraph streaming flow (```` ```orbit-ui [id="<groupId>"] [mode="async|sync|inbox"] ````)**:
  - Accepts NDJSON (1 JSON object per line) for instant line-by-line streaming mount, as well as closed or streaming multi-line JSON objects and JSON arrays `[...]`, capped at **24** controls per block.
  - While `streaming === true`, every completed JSON object received so far mounts immediately while any trailing partial line/object at EOF is ignored silently until complete.
  - Supported item types (`id` defaults to deterministic `row-<idx>`, per-item `mode` overrides block default): `seg`/`choice` (`variant: "pills" | "rows"`), `switch`/`toggle`, `checks`, `slider`, `input`, `metric`, and `action`.
  - **Pure arithmetic metric evaluator (`evaluateOrbitUiExpr`)**: Evaluates `metric.items[].expr` with a bounded pure recursive-descent parser (max 512 chars, 128 tokens, 32 depth; **zero dynamic code execution**), supporting numeric literals, `$controlId` lookups across the same message/group (including auto-generated hyphenated IDs like `$row-0`), `+ - * / %`, `( )`, `< <= > >= == !=`, ternary `? :`, and `min/max/round/floor/ceil/abs`.
- **Frameless Lunar Umbra visuals**: `.orbit-ui-flow` and `.orbit-ui-inline` carry zero outer `.card` borders, zero elevated boxes, and zero widget headers/toolbars. Flow rows sit directly on the parent `.say-msg-body` or `.turn-response-card` surface separated only by vertical rhythm and subtle `1px` fading hairlines (`color-mix(in srgb, var(--line) 55%, transparent)`).

### 2. Bounded State Continuity & `async` / `sync` / `inbox` Delivery Engine

- **Bounded LRU store (`orbitUiStore`)**: Max **128** message/group entries and **16 KB** UTF-8 cap, persisted to `sessionStorage` under `workspaceKey('orbit.ui.v1')` when `!isPreview`, and 100% in-memory in `?preview=1`.
- **Streaming & named-group continuity**: Unnamed controls key under `${workspaceKey('ui')}:${taskId}:${rootMessageId}:${controlId}`. Once a user touches a control during streaming, user state wins over incoming streaming defaults. Blocks with `id="<groupId>"` inherit prior compatible control values on newer turns in the same `taskId` while respecting monotonic message `order` so historical backfills never overwrite newer values.
- **`mode="async"` (default — silent Composer staging)**:
  - Modifying an `async` control stages `(taskId, rootMessageId, controlId)` without stealing focus or mutating `textarea.value`.
  - When staged count is `0`, `Composer` renders **zero** extra DOM nodes (`Δtop=0px / Δheight=0px`) and keeps empty-input Send `disabled`.
  - When `!editing && stagedCount > 0`, Send becomes ready even with empty text, a quiet `.orbit-ui-stage-chip` (`已附带 N 项界面调整` + `×` clear button) renders inside `attachRow`, and `submit()` appends `[界面交互调整]\n- ...` to both `followup` and `dispatchAnnotations` mutations (clearing optimistically and restoring on mutation error).
- **`mode="sync"` (continuous steering — mid-turn `inject` when busy, lightweight wakeup when idle)**:
  - **Anti-interruption coalescing**: Continuous controls (`slider` after pointer release/change, `input` pause) debounce `1200ms`; discrete controls (`seg`, `toggle`, `switch`, `checks`, `num`) coalesce over `900ms`; `action` clicks flush immediately when idle or micro-coalesce (`250ms`) with pending sibling timers, bundling dirty/group values into **1 compact message** per `(taskId, rootMessageId)`. A tiny inline `↵` button allows instant manual flush while a timer is armed.
  - **Delivery**: Bound per active mounted `taskId` in `SessionConversation.tsx`. Respects curfew/resting/offline guards (`isPreview` completes purely in-memory with zero network requests). When busy, calls `api.followup(taskId, { message, mode: canInjectInTurn ? 'inject' : 'queue', ... })` with a single fallback retry to `mode: 'queue'` on transient inject race; when idle, wakes via `api.followup(taskId, { message, mode: 'queue' })` and invalidates `['task-timeline', taskId]`. Displays quiet inline micro-status (`同步中…` -> `已同步`, auto-fading, no success toast spam).
- **`mode="inbox"` (silent mailbox deposit without waking idle session)**:
  - Uses the same debounce/coalescing rules and posts via `api.busSay({ to: 'task:' + taskId, body: message, priority: 'normal', wake: false, meta: { no_wake: true } })` (`POST /api/v1/bus/say`), showing inline `已入信箱` micro-status (in-memory in `?preview=1`).

---

## Part II — Unified Interactive HTML Surface (`orbit-html`)

### 1. Fence Syntax & Streaming Closure Guard

- **Opt-in activation**: Fenced blocks with language `orbit-html` are rendered interactively **only** when `<Md>` is rendered inside projected assistant prose (`Segments.tsx` `MsgSegmentRow` and `BusReplyRow`) with an explicit `surfaceContext`. Ordinary ```` ```html ```` fences, user `.u` bubbles, `FilePreviewModal`, `WakeupRail`, `InboundCommRail`, and board notes always render as ordinary code blocks.
- **Info-string attributes** (optional, after `orbit-html`):
  - `id="<slug>"`: logical surface identifier matching `[A-Za-z0-9._-]+`. Defaults to `blk-<ordinal>` within that root message.
  - `title="<text>"`: human-readable label. Defaults to explicit `id`, or `"HTML 画布"`.
  - `slot="top" | "right"` (or bare shorthand keyword `top` / `right`): preferred mount slot. Defaults to `"top"`.
  - `height=<px>`: explicit height in pixels for inline `top` display, clamped to `[120, 640]`. When omitted, intrinsic `ResizeObserver` height is clamped to `[120, 480]`.
- **Streaming safety**: Because CommonMark auto-closes trailing unclosed fences at EOF while streaming, `<Md>` scans the raw Markdown source (`scanOrbitHtmlFences` / `isFenceClosedInSource`) to verify a matching closing fence line (`^ {0,3}(\`{3,}|~{3,})\s*$`) when `streaming === true`. While unclosed, a calm Lunar Umbra placeholder card renders without mounting any `<iframe>`.

---

## 2. Stable Identity, Revision Continuity & Bounded Host Store

- **Canonical identity**:
  - `surfaceKey`: `${workspaceKey('surface')}:${taskId}:${rootMessageId}:${blockId}`
  - Route fragment: `#/surface/<taskId>/<encodedSurfaceRef>` where `<encodedSurfaceRef>` encodes `${rootMessageId}:${blockId}`.
- **Zero cross-message state leak vs named revision continuity**:
  - **Unnamed blocks** (`blk-0`, `blk-1`) store state strictly under `(taskId, rootMessageId, blockId)` so independent messages never collide.
  - **Explicitly named blocks** (`id="pricing-sim"`) additionally index latest compatible state under `(taskId, explicitId)`. When a newer turn in the same `taskId` emits the same `id`, it inherits the prior state; if the Right Split Stage or a Pop-out Window is open on that `id` for that `taskId`, the stage/window advances smoothly to the new code revision while preserving state.
  - `bus_say` `editOf` retains the same `rootMessageId` (`segment.eventId`), updating code in place without re-triggering auto-open.
- **Bounded persistence & cross-window sync**:
  - Bounded LRU store: max **64** entries, max **16 KB** UTF-8 serialized JSON state per surface.
  - Persists to `sessionStorage` under `workspaceKey('orbit.htmlSurface.v1')` when `!isPreview`; in `?preview=1`, stays 100% in-memory with zero storage or network side effects.
  - Synchronizes state updates, selection candidates, code revisions, and slot transfers across same-origin windows via `BroadcastChannel('orbit.html-surface.v1')` (guarded when unavailable).

---

## 3. Hardened `srcdoc` Sandbox Shell & Guest API

- **Iframe isolation**: `<iframe sandbox="allow-scripts" referrerPolicy="no-referrer" srcDoc={shellHtml} />` — strictly omitting `allow-same-origin`, `allow-popups`, `allow-top-navigation`, and `allow-forms`.
- **Leading CSP**: Prepended at the very start of `<head>` before any model markup:
  ```
  default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data: blob:; media-src data: blob:; font-src data:; connect-src 'none'; frame-src 'none'; child-src 'none'; worker-src 'none'; object-src 'none'; form-action 'none'; base-uri 'none'
  ```
- **Navigation & form guards**: Captures `<a href>` clicks (allowing smooth in-page `#id` scroll while preventing navigation inside `WKWebView`) and prevents form submissions.
- **Live Lunar Umbra theming**: Injects `<html data-mode="dark|light">`, `color-scheme`, and `--bg`, `--bg-elev`, `--paper`, `--fg`, `--muted`, `--faint`, `--line`, `--acc`, `--ok`, `--warn`, `--bad`, `--sans`, `--mono`. Host theme switches push `{ type: 'orbit-surface:theme', mode, vars }` via `postMessage` without reloading the iframe.
- **Layout modes**:
  - `top`: natural flow height measured via `ResizeObserver` (`orbit-surface:height`), never forcing `html, body { height: 100%; overflow: auto !important }`.
  - `stage` (`right` & `window`): fills `100%` of the stage viewport (`min-height: 100%; margin: 0`).
- **Guest helper (`window.orbit` / `window.orbitSurface`)**:
  - `orbit.getState()` -> initial restored JSON value (`null` if none)
  - `orbit.setState(nextState)` -> posts `orbit-surface:state`
  - `orbit.onState(fn)` -> subscribes to external/cross-window state updates
  - `orbit.select({ label, text, state? })` (alias `orbit.setSelection`) -> posts `orbit-surface:selection` (and optionally saves `state`)
- **Error capture & host validation**: Captures `window.onerror` and `unhandledrejection` (max 5 messages, 240 chars each) into a quiet collapsible warning strip below the frame. The host `message` listener verifies `event.source === iframeRef.current?.contentWindow`, strict payload schemas, and the 16 KB bound.

---

## 4. Three Switchable Slots, Bubble Discipline & 6-Gate Auto-Open

Never reparent `iframe` DOM nodes (`moveBefore` / `appendChild`); slot transitions remount cleanly via React state and restore persisted JSON state from `htmlSurfaceStore`.

- **Single live iframe per surface**: When a surface is active in `right` or popped out in `window`, its inline timeline slot collapses to a frameless Lunar Umbra inline filament anchor (`.html-surface-anchor`, transparent background, `1.5px` muted accent left rule, quiet ghost action links: `正在右侧交互` / `已在独立窗口打开` with `聚焦右侧` / `收回此处` or `切回右侧`).
- **`Say` bubble preservation & filament de-boxing**: Inside narrow `.say-msg-body` bubbles (including `Hebi8` `_pa`), surfaces render as frameless Lunar Umbra inline filament launchers (`.html-surface-launcher.is-bubble`, zero outer card border or nested box fill, subtle left accent rule + quiet ghost action links `在右侧交互` / `内嵌展开` / `弹出窗口`) instead of stacking boxes inside speech bubbles.
- **Historical hibernation**: In full-width `.turn-response-card`, older historical `top` blocks outside the viewport hibernate to lightweight launcher cards with preserved state/height and one-click `[激活画布]` / `[右侧交互]`.
- **Right Split Stage**:
  - `SessionPage`: shares the right split slot width/sash/`--orbit-drawer-w` parallax with `ChildSessionDrawer` while keeping dual-Composer height synchronization gated strictly on `childDrawerOpen`. Opening `ChildSessionDrawer` temporarily yields the right slot.
  - `PAPage` (`Hebi8MainView`): extends `RightDock` with `{ kind: 'surface'; surfaceKey: string }` (mutually exclusive with `'tree'` and `'inspector'`, closable via `Escape` or `×`).
- **6-Gate Non-Intrusive Auto-Open** (`slot="right"`): Evaluates at most once when a closed `slot="right"` surface becomes ready; never queues delayed popups if any gate fails:
  1. Block specifies `slot="right"`;
  2. Event ID was stamped as live-arrived in `useRealtimeSync`'s non-replaying `msg.type === 'event'` path (never replay, initial fetch, session switch, or rollover);
  3. Session is visible in foreground, user is at bottom (`!showScrollToBottom`), and Composer is not actively typing / IME-composing / editing a queued input (`editing === null`);
  4. Right slot is not occupied by `ChildSessionDrawer`, `Hebi8RunInspector`, `Hebi8LineDrawer`, `ReviewOverlay`, or another open surface;
  5. Desktop viewport width `>= 860`;
  6. Surface has not already auto-opened and has not been manually dismissed (`×` / `Escape`).
  - *Revision continuity exception*: If the right stage is already open on a named `id="foo"` for `taskId`, a newer revision of `id="foo"` advances the open stage smoothly.
- **Pop-out Window (`#/surface/<taskId>/<encodedSurfaceRef>`)**:
  - `SurfaceWindowPage` hydrates via `BroadcastChannel` / `sessionStorage` or falls back to `useTimeline(taskId)` (supporting direct reload and `?preview=1`).
  - Uses a `38px+` macOS-safe `window-drag` header (`76px` left traffic-light clearance under `[data-desktop]`) with `预览/源码` toggle and `[收回右侧分栏]`.
  - In `h8o-client` (`desktop/webview_helpers.go`), `resolveDesktopSurfaceWindowOptions` allows user-initiated same-origin `#/surface/<taskId>/<ref>` popups to open a native hidden-inset `mygo` window while keeping all non-surface or cross-origin URLs on the existing external open path.

---

## 5. Composer Selection Handoff

`SessionConversation` composes `<HtmlSurfaceSelectionBar taskId={taskId} appendDraft={appendDraft} />` into `Composer`'s `topSlot` (sharing automatically with both `SessionPage` and `PAPage` `Hebi8Inbox`). When `orbit.select({ label, text })` fires from any slot (`top`, `right`, or `window`), the subtle bar appears above `Composer` **without stealing focus**; clicking `[带入对话]` appends `text` to the draft via `appendDraft` and clears the bar.
