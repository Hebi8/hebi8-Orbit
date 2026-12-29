# Conversational GenUI Specification (`orbit-ui` & `orbit-html`)

This document is the authoritative architecture, authoring, runtime prompt, and regression specification for Orbit's conversational Generative UI (GenUI) stack in `hebi8-Orbit` (single-user personal Local-first ADE workbench).

Orbit organizes conversational visual output under a unified **`Say` (`bus_say.body`) + `Detail` (`bus_say.detail` / shared `TurnDetailBlock`)** timeline with **four progressive visual/UI tiers** sharing Lunar Umbra low-stimulus visual discipline and a strict safety boundary:

1. **Sentence-Inline Micro-Controls (`{{ui:...}}`)** — Native phrasing controls woven directly into a `body` or `detail` prose sentence (zero boxes, zero borders, zero iframe overhead).
2. **Frameless Progressive Control Flows (```` ```orbit-ui ````)** — Line-by-line streaming NDJSON/JSON parameter & decision controls placed in full-width `detail` (or unattended `TurnDetailBlock`) with live pure-arithmetic `$id` metrics.
3. **Static Diagrams (```` ```mermaid ````)** — Lazy `beautiful-mermaid` flowcharts, sequence, state, and ER diagrams (`MdMermaidBlock.tsx`, excluded from eager `vendor` chunk) rendered across all `<Md>` contexts (with or without `surfaceContext`) using `:root` `--mmd-*` Lunar Umbra aliases for 0ms dark/light switching, raw-source streaming closure guard (`mermaid · 生成中…`), defense-in-depth SVG sanitization, `图形`/`源码` toggle with raw-source copy, and graceful `<pre>` fallback on unsupported/invalid syntax.
4. **Sandboxed Interactive HTML Canvas (```` ```orbit-html ````)** — Custom data visualizations, simulations, explainers, or mini-apps placed in `detail` (`slot="right|top"` ONLY; never used as throwaway mock UI artboards when editing Orbit's own React frontend) and mounted in a hardened `srcdoc` iframe across three user-switchable slots (**Top/Inline**, **Right Split Stage**, and **Pop-out Window**).

---

## 1. Architecture Overview & 3-Tier Selection Matrix

### 1.1 Tier Comparison & Selection Rules

| Dimension | Tier 1: Inline `{{ui:...}}` | Tier 2: Flow ```` ```orbit-ui ```` | Tier 3: Canvas ```` ```orbit-html ```` |
|---|---|---|---|
| **Best for** | 1–2 quick choices, boolean toggles, numeric steppers, or one-click actions inside a sentence | Structured multi-parameter tuning, option matrices, checklists, sliders, live derived KPIs, and group actions | Custom charts, timelines, interactive diagrams, calculators, spatial previews, or rich stateful mini-tools |
| **Visual footprint** | Inline phrasing pill/stepper (`<span data-orbit-ui-inline>`) matching surrounding text height | Frameless vertical rows separated only by `1px` fading hairlines (`0` outer card/header) | Sandboxed `<iframe>` (`top` inline / `right` split stage / `#/surface/...` pop-out); de-boxed filament launcher in `Say` bubbles |
| **Streaming behavior** | Unclosed trailing `{{ui:...` stripped until `}}` arrives; unclosed code spans protected | Completed NDJSON/JSON objects mount immediately row-by-row; incomplete EOF tail ignored silently | Held as calm Lunar Umbra placeholder until raw-source closing fence arrives (`isFenceClosedInSource`) |
| **State & continuity** | Bounded LRU (`<= 128` scopes, `<= 16 KB` UTF-8) in `sessionStorage` (in-memory in `?preview=1`) | Same `orbitUiStore` + named `id="<groupId>"` cross-turn inheritance with monotonic order & constraint clamping | Bounded LRU (`<= 64` entries, `<= 16 KB` state) in `htmlSurfaceStore` + `BroadcastChannel` sync + named `id` revision advance |
| **Interaction return** | `async` (default; `action` defaults `sync`), `sync`, or `inbox` | Block-level `mode` (`async` default) with per-item override (`action` defaults `sync` unless block sets explicit `mode`) | `window.orbit.select({ label, text, state? })` -> non-focus-stealing `HtmlSurfaceSelectionBar` above `Composer` |
| **Bubble rhythm rule** | `shouldForceDetailSurface` promotes `{{ui:` in `bus_say` / Voice `msg` to full-width `TurnDetailBlock` (`isBubble: false`) | `shouldForceDetailSurface` promotes ```` ```orbit-ui ```` fences to full-width `TurnDetailBlock` without nested card boxing | `shouldForceDetailSurface` promotes ```` ```orbit-html ```` in `bus_say` / Voice `msg` to full-width `TurnDetailBlock` (`isBubble: false`); low-level `<Md surfaceContext={{ isBubble: true }}>` retains the de-boxed `.html-surface-launcher.is-bubble` filament launcher |
| **Voice Mode rule** | **Skip in Voice Mode** (keep `bus_say` pure natural spoken prose) | **Skip in Voice Mode** | **Skip in Voice Mode** |

### 1.2 Strict Activation Boundary

Both `orbit-ui` and `orbit-html` activate **exclusively** when `<Md>` renders projected assistant prose with an explicit `surfaceContext` (`web/src/session/Segments.tsx` `MsgSegmentRow` and `BusReplyRow`).

They **never** activate in:
- User `.u` speech bubbles or queued human inputs;
- `FilePreviewModal`, `WakeupRail`, `InboundCommRail`, or board notes;
- Markdown inline code spans (`` `{{ui:...}}` ``) or non-matching fences (```` ```html ````, ```` ```json ````, or `orbit-ui` / `orbit-html` fences nested inside outer markdown fences).

### 1.3 Top-Level Runtime Prompt Injection (`internal/hub/scheduler.go`)

`buildOrbitSystemPromptAppend` / `buildOrbitSystemPromptAppendForAdapter` appends a shared `User Communication (bus_say)` contract plus a compact `Say vs Detail & 4-Tier Visual UI:` block (`topLevelConversationalUIHint`, strictly `<= 1,100` bytes) under these exact invariants:

- **Included ONLY for top-level sessions** (`strings.TrimSpace(parentTaskID) == ""`): covers Hebi8 (`_pa`), Scratch (`_scratch`), and top-level project sessions (both worktree and plain-folder), across both human-present and unattended turns.
- **Strictly excluded from all delegated child sessions** (`strings.TrimSpace(parentTaskID) != ""`), regardless of delegated role (`worker`, `reviewer`, `arbiter`, `researcher`) or human takeover.
- **4 exposure invariants**: separates concise `bus_say.body` from repeatable full-width `bus_say.detail`, specifies `orbit-ui` required fields (`seg`/`checks` `options`), optional hover/click `info` rich-text details (`~~del~~`, `**bold**`, `` `code` ``, `\n`), and pure-arithmetic `$id` expression limits (no `&& || !`), exposes Tier 3 ```` ```mermaid ```` diagrams, and constrains `orbit-html` fence syntax strictly to `slot="right|top"` (never exposing an invalid pop-out fence slot).
- **Ordering, adapter scope & reserve budget**: Inserted before `Project Instructions:` (with a 1-line static `Done.` non-empty turn note appended ONLY when `adapter == protocol.AdapterAgy` on top-level sessions). Interactive `<turn_presence>` directives (`human_present`/`hebi8_human` and `subscribed_wakeup`/`hebi8_patrol`, sharing unified inner bodies with zero `Done.` boilerplate) route structured long-form output through `bus_say.detail` while staying well within `WorkingViewMaxTotalUnits <= 5,000`.

---

## 2. Continuous Interaction Bridge (`async` / `sync` / `inbox`)

`orbit-ui` bridges multi-turn reasoning and live human steering via three delivery channels managed by `orbitUiStore` (`web/src/lib/orbitUi/store.ts`) and bound per mounted session in `web/src/session/SessionConversation.tsx`:

| Mode | Trigger UX | Coalescing / Debounce | Transport & Side Effects |
|---|---|---|---|
| **`async`** *(default for value controls)* | Silent staging chip `.orbit-ui-stage-chip` (`已附带 N 项界面调整` + `×`) inside `Composer` `attachRow`; `0` extra DOM nodes (`Δtop=0px / Δheight=0px`) when staged count is `0` | Immediate local staging per `(rootMessageId, controlId)`; never steals focus or mutates `textarea.value` | Enables Send even with empty textarea when `!editing`. Submitting appends `[界面交互调整]\n- <label>: <displayValue>` to `followup` / `dispatchAnnotations`, clearing optimistically and rolling back via `restoreStaged` on error. Async `action` also stages untouched sibling group defaults first. |
| **`sync`** *(default for `action`)* | Live micro-status (`待同步` -> `同步中…` -> `已同步`, fading after `2400ms`, error after `3500ms`) + inline `↵` manual-flush trigger while armed | Continuous (`slider` release, `input` pause): **`1200ms`**; discrete (`seg`, `toggle`, `switch`, `checks`, `num`): **`900ms`**; `action`: **immediate** when idle, **`250ms`** micro-coalesce when sibling timer is armed; input blur accelerates armed timer to `250ms` | Bound per `taskId`: when busy & `canInjectInTurn()`, calls `api.followup(taskId, { message, mode: 'inject' })` with a **single** retry to `mode: 'queue'` strictly on explicit Hub `400`/`409` inject-race rejection (never on `CURFEW_ACTIVE`, `OFFLINE`, `ERR_TASK_ARCHIVED`, `ERR_VERIFICATION_REQUIRED`, `ERR_TASK_CANCELLED`, or ambiguous network errors). When busy & `!canInjectInTurn()`, queues with `deferToNextTurn: true`. When idle, wakes via `mode: 'queue'` and triggers `onDelivered` (`['task-timeline', taskId]` invalidation). |
| **`inbox`** | Live micro-status (`待入信箱` -> `写入信箱…` -> `已入信箱`) | Same debounce/coalescing windows as `sync` | Silent mailbox deposit via `api.busSay({ to: 'task:' + taskId, body: message, priority: 'normal', wake: false, meta: { no_wake: true } })` without waking an idle session. |

### Guardrails & State Budgets

- **IME composition guard**: Sync/inbox text inputs pause armed timers on `compositionstart` (`pauseDelivery`) and resume with `1200ms` delay on `compositionend` (`resumeDelivery`). Active slider drags pass `deferDelivery: true` so live derived metrics update smoothly while network delivery fires only on release/commit.
- **Mixed-mode action merging & atomic staged cleanup**: Firing a `sync`/`inbox` `action` inside a flow block merges the block's `contextSnapshot` with pending dirty entries by `controlId` into one compact message (`[界面交互操作] <label>...\n- ...`), and clears only those staged `async` refs whose `stageSeq` matches the exact values included in that outgoing payload.
- **Curfew, read-only & `?preview=1` isolation**: Every delivery calls `assertWorkWrite(true)` (blocking during cross-midnight rest / offline) and respects `channelBinding.isReadOnly()`. In `?preview=1`, `orbitUiStore` runs 100% in-memory with zero `sessionStorage` writes and zero network calls.
- **Bounded `sessionStorage` LRU**: Persisted under `workspaceKey('orbit.ui.v1')` with hard caps of **128** total scope entries (`ORBIT_UI_MAX_ENTRIES`), **16 KB** UTF-8 total serialized payload (`ORBIT_UI_MAX_BYTES`), and **4,096** bytes per control value (`ORBIT_UI_MAX_VALUE_BYTES`), protecting the currently mutated message/group keys during eviction.

---

## 3. `orbit-ui` Syntax, Schema & Pure Arithmetic Grammar

### 3.1 Sentence-Inline Micro-Controls (`{{ui:<kind> ...}}`)

Parsed by `remarkOrbitUiInline` (`web/src/lib/orbitUi/inlineParser.ts`) walking Markdown `text` nodes only (skipping `code`, `inlineCode`, and `html`). Attributes accept `key="value"`, `key='value'`, or unquoted `key=value`. Invalid IDs or missing `id` fall back deterministically to `inl-<ordinal>` (`VALID_ID_RE = /^[A-Za-z0-9._-]+$/`). Unrecognized kinds or invalid tags remain literal text.

| Kind | Example | Attributes & Defaults | Default `mode` |
|---|---|---|---|
| **`seg`** | `{{ui:seg id="conc" options="2\|4*\|6" label="并发"}}` | `options` (required, `\|`-delimited; trailing `*` marks default), `value`/`defaultValue`/`default` (overrides `*`), `id`, `label`, `info` (`description`/`tooltip` alias, `<= 1,024` UTF-8 bytes), `mode` | `async` |
| **`toggle`** *(alias `switch`)* | `{{ui:toggle id="prefetch" label="预取" value=true}}` | `value`/`defaultValue`/`default` (`true`/`1`/`yes`/`on` vs `false`), `id`, `label` (falls back to `id`), `info` (`description`/`tooltip` alias), `mode` | `async` |
| **`num`** | `{{ui:num id="mem" min=64 max=512 step=32 value=256 unit="MB" label="缓存"}}` | `min`, `max`, `step` (`> 0`, default `1`), `value`/`defaultValue`/`default` (snapped via `clampStepNumber`), `unit`, `id`, `label`, `info` (`description`/`tooltip` alias), `mode` | `async` |
| **`action`** | `{{ui:action id="run" label="立即压测" payload="bench" mode="sync"}}` | `label` (falls back to `id`), `payload` (optional structured note), `id`, `info` (`description`/`tooltip` alias), `mode` | `sync` |

**Lightweight hover / focus / click `info` details (`OrbitUiInfo.tsx`)**:
- Optional `info` strings (clamped to `ORBIT_UI_MAX_INFO_BYTES = 1,024` UTF-8 bytes) are supported on all sentence-inline tags (`{{ui:... info="..."}}`, decoding literal `\n`), block-level flow items (`seg`, `switch`, `checks`, `slider`, `input`, `action`; aliases `description` / `tooltip`), and per-option objects in `seg` / `checks` (`{ value, label, sub?, info? }`, alias `tooltip`).
- Triggers render as subtle low-stimulus `?` sibling buttons (strictly zero `<button>`-inside-`<button>` nesting; `stopPropagation` + `preventDefault` prevents accidental option toggling or `sync` triggers), opening a viewport-clamped Lunar Umbra portal popover (`useAnchoredPopover`) on pointer hover (with `140ms` hover-bridge), keyboard focus, or click/tap toggle, and dismissing on `Escape` or outside click.
- `renderOrbitUiInfoRichText` tokenizes `\n` (`<br>`), `` `code` `` (`<code>`), `~~strikethrough~~` (`<del>` styled with muted/bad-tinted strike readability in dark & light themes for concise `~~before~~ → **after**` diffs), and `**bold**` (`<strong>`) purely into React nodes with zero `dangerouslySetInnerHTML` and zero `eval`.

**Streaming protection (`stripStreamingIncompleteOrbitUiTail`)**:
- Strips trailing unclosed `{{ui:...` (and partial EOF prefixes `{{u` / `{{ui`) outside code fences and inline backtick spans while `streaming === true`.
- Protects unclosed inline backtick spans containing `{{` in the trailing paragraph by balancing closing backticks during streaming so half-streamed syntax documentation never momentarily mounts as live controls.

### 3.2 Between-Paragraph Progressive Flow (```` ```orbit-ui ````)

Fence info syntax: ```` ```orbit-ui [id="<groupId>"] [mode="async|sync|inbox"] ```` (bare `async`/`sync`/`inbox` shorthand also accepted; default block `mode` is `async`, default `blockId` is `ui-<ordinal>`).

Body parser (`parseOrbitUiFlowBody` in `web/src/lib/orbitUi/flowParser.ts`) accepts:
- **NDJSON** (1 JSON object per line — preferred for instant row-by-row streaming mount);
- **JSON array** `[...]` (complete or streaming);
- **Single or multi-line JSON objects**, including flattened wrapper containers `{ type: "form" | "group" | "panel", fields | items | controls: [...], submitLabel? | actionLabel?, mode? }` (inheriting wrapper `mode` on inner items and appending `{ type: "action", label: submitLabel }` when non-empty and no inner action exists).

Hard caps: max **24** controls per block (`ORBIT_UI_MAX_CONTROLS_PER_BLOCK`); deterministic fallback IDs `row-<idx>` (first block) or `b<blockOrdinal>-row-<idx>` (subsequent blocks). Duplicate control IDs across sibling blocks use first-wins default registration to prevent render loops. Common model-prior field aliases (`name` -> `id` when valid, `defaultValue`/`default` -> `value`, `title` -> `label`, `description`/`tooltip` -> `info`) are accepted when the canonical key is omitted.

**Graceful non-blank `<pre>` fallback**: When a closed ```` ```orbit-ui ```` fence yields `0` valid control items (e.g., malformed YAML or prose), `<Md>` falls back to `<MdCodeBlock>` (`<pre><code>...</code></pre>`) and direct `<OrbitUiFlow rawBody={...} />` renders `<pre className="orbit-ui-fallback"><code>{rawBody}</code></pre>` instead of returning `null` so human-readable text is never invisibly swallowed (while `streaming === true` keeps the calm streaming spinner).

| `type` (aliases) | Required Fields | Optional Fields & Defaults | Value Type |
|---|---|---|---|
| **`seg`** (`choice`, `select`, `radio`, `radiogroup`) | `options` (`string[]` \| `number[]` \| `{ value, label?, sub?, info? }[]`) | `id`/`name`, `label`/`title`, `value`/`defaultValue`/`default` (defaults to `options[0]`), `variant` (`"pills"` \| `"rows"`, auto-`"rows"` if any option has `sub`), `info`/`description`/`tooltip`, `mode` | `string` |
| **`switch`** (`toggle`) | *(none)* | `id`/`name`, `label`/`title`, `sub`, `value`/`defaultValue`/`default` (`false`), `info`/`description`/`tooltip`, `mode` | `boolean` |
| **`checks`** (`checkbox`, `checkboxes`, `multiselect`) | `options` | `id`/`name`, `label`/`title`, `value`/`defaultValue`/`default` (`string[]`, deduplicated & filtered to valid options), `info`/`description`/`tooltip`, `mode` | `string[]` |
| **`slider`** (`number`, `range`) | *(none)* | `id`/`name`, `label`/`title`, `min` (`0`), `max` (`100`, forced `> min`), `step` (`1`), `value`/`defaultValue`/`default` (clamped/snapped), `unit`, `info`/`description`/`tooltip`, `mode` | `number` |
| **`input`** (`text`) | *(none)* | `id`/`name`, `label`/`title`, `placeholder`, `value`/`defaultValue`/`default` (`""`), `info`/`description`/`tooltip`, `mode` | `string` |
| **`metric`** | `items` (`{ label, expr, unit? }[]`, capped at **12** entries) | `id`/`name`, `mode` | *(derived read-only)* |
| **`action`** (`button`, `submit`) | *(none)* | `id`/`name`, `label`/`title`, `payload`, `info`/`description`/`tooltip`, `mode` (inherits explicit item `mode` -> explicit wrapper/block `mode` -> `'sync'`) | *(trigger)* |

**Named-group continuity & monotonic order**:
- Unnamed controls key under `${workspaceKey('ui')}:${taskId}:${rootMessageId}:${controlId}`.
- Blocks with `id="<groupId>"` additionally track `${workspaceKey('ui')}:group:${taskId}:${groupId}` with monotonic `order` (`seq`, then `createdAt`, then `ordinal`) so historical backfills never overwrite newer values.
- When a newer revision inherits a group value, `resolveConstrainedValue` validates types, clamps/snaps numbers to the new revision's `[min, max, step]`, and filters `seg`/`checks` values against the new revision's `options`.

### 3.3 Pure Arithmetic Metric Grammar (`evaluateOrbitUiExpr`)

Implemented in `web/src/lib/orbitUi/exprEval.ts` as a pure recursive-descent parser with **zero dynamic code execution** (`eval` / `Function` forbidden).

- **Safety ceilings**: max **512** chars (`ORBIT_UI_MAX_EXPR_LENGTH`), **128** tokens (`ORBIT_UI_MAX_EXPR_TOKENS`), **32** recursion depth (`ORBIT_UI_MAX_EXPR_DEPTH`), and **16** function arguments. Division/modulo by zero, unknown identifiers, or non-finite results return `null` (rendered gracefully as `—`).
- **Variable resolution (`$controlId`)**: Looks up local resolved block values -> message values -> group values -> registered message defaults. Coerces via `coerceOrbitUiNumericValue` (`number` -> number, `boolean` -> `1`/`0`, numeric `string` -> number, empty `string` -> `0`, `string[]` -> `.length`). Supports hyphenated IDs (e.g. `$row-0`) via longest-existing-lookup probing while preserving tight subtraction (`$mem-64`).
- **Precedence (lowest -> highest)**:
  1. Ternary: `cond ? thenExpr : elseExpr` (truthy when finite and `!== 0`)
  2. Equality: `==`, `!=` (returns `1` or `0`)
  3. Comparison: `<`, `<=`, `>`, `>=` (returns `1` or `0`)
  4. Additive: `+`, `-`
  5. Multiplicative: `*`, `/`, `%`
  6. Unary: `+x`, `-x`
  7. Primary: numeric literals, `$var`, `(expr)`, whitelisted functions: `min(...)`, `max(...)`, `round(x[, digits<=6])`, `floor(x)`, `ceil(x)`, `abs(x)`.

---

## 4. `orbit-html` Sandbox, 3-Slot Lifecycle & Guest API

### 4.1 Fence Syntax & Streaming Closure Guard

Fence info syntax (`web/src/lib/htmlSurface/fenceParser.ts`):
```` ```orbit-html [id="<slug>"] [title="<text>"] [slot="top|right"] [height=<px>] ````
- `id`: matches `/^[A-Za-z0-9._-]+$/`; defaults to `blk-<ordinal>` within the root message.
- `title`: defaults to explicit `id`, or `"HTML 画布"`.
- `slot`: `"top"` (default) or `"right"` (bare `top`/`right` shorthand supported).
- `height`: explicit inline `top` height in px, clamped to **`[120, 640]`**. When omitted, intrinsic `ResizeObserver` height is clamped to **`[120, 480]`** (`SURFACE_AUTO_HEIGHT_MAX`).
- **Streaming guard**: Because CommonMark auto-closes trailing fences at EOF while streaming, `<Md>` runs `scanOrbitHtmlFences` / `isFenceClosedInSource` on raw Markdown while `streaming === true`. Unclosed blocks hold a calm Lunar Umbra placeholder without mounting an `<iframe>`.

### 4.2 Hardened `srcdoc` Sandbox, CSP & Live Theme Tokens

Built by `buildSurfaceSrcDoc` (`web/src/lib/htmlSurface/srcdoc.ts`):
- **Iframe attributes**: `<iframe sandbox="allow-scripts" referrerPolicy="no-referrer" srcDoc={shellHtml} />` — strictly omits `allow-same-origin`, `allow-popups`, `allow-top-navigation`, and `allow-forms`.
- **Leading CSP** (prepended at the top of `<head>` before any model markup; any `<base>` tags are stripped defensively):
  ```
  default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data: blob:; media-src data: blob:; font-src data:; connect-src 'none'; frame-src 'none'; child-src 'none'; worker-src 'none'; object-src 'none'; form-action 'none'; base-uri 'none'
  ```
- **Navigation, form & error guards**: Captures `<a href>` clicks (smooth-scrolling `#id` anchors while blocking external/frame navigation inside `WKWebView`), prevents form `submit`, and forwards `window.onerror` / `unhandledrejection` (max **5** errors, **240** chars each) to a quiet collapsible strip.
- **Live Lunar Umbra CSS tokens**: Injects `<html data-mode="dark|light">`, `color-scheme`, and `--bg`, `--bg-elev`, `--paper`, `--fg`, `--muted`, `--faint`, `--line`, `--acc`, `--ok`, `--warn`, `--bad`, `--sans`, `--mono`. Host theme switches push `{ type: 'orbit-surface:theme', mode, vars }` via `postMessage` with zero iframe reload.
- **Layout modes**: `top` measures intrinsic height via `ResizeObserver` (`orbit-surface:height`); `stage` (`right` & `window`) fills `min-height: 100%` of the stage viewport.
- **Host validation**: The host `window` `message` listener in `HtmlSurface.tsx` verifies `event.source === iframeRef.current?.contentWindow` before passing `event.data` to `parseSurfaceGuestMessage`, which enforces strict payload schemas, the **16 KB** UTF-8 ceiling (`SURFACE_MAX_STATE_BYTES`) on the **complete serialized `postMessage` envelope** (including `{ type, state, ... }` wrapper overhead, so raw state near 16 KB plus envelope bytes is rejected), the **160**-char label cap, and the **4,000**-char selection text cap.

### 4.3 `window.orbit` Guest API (`window.orbitSurface` alias)

| Method | Signature | Behavior |
|---|---|---|
| **`getState()`** | `() => unknown` | Returns restored JSON state (`null` if none), hydrated synchronously in the shell |
| **`setState(next)`** | `(next: unknown) => void` | Updates local guest state and posts `orbit-surface:state` to host (accepted, persisted, and broadcast only if the complete serialized `postMessage` envelope and state stay `<= 16 KB` UTF-8 JSON) |
| **`onState(fn)`** | `(fn: (state: unknown) => void) => () => void` | Subscribes to external/cross-window state updates; returns unsubscribe function |
| **`select(payload)`** *(alias `setSelection`)* | `(payload: string \| { label?: string; text?: string; state?: unknown }) => void` | Posts `orbit-surface:selection` (optionally persisting `state`), surfacing `HtmlSurfaceSelectionBar` above `Composer` |

### 4.4 Bounded Store, Identity & `BroadcastChannel` Sync

Managed by `htmlSurfaceStore` (`web/src/lib/htmlSurface/store.ts`):
- **Canonical key & route**: `surfaceKey = ${workspaceKey('surface')}:${taskId}:${rootMessageId}:${blockId}`; pop-out hash route `#/surface/<taskId>/<encodeURIComponent(rootMessageId + ':' + blockId)>`.
- **Unnamed isolation vs named revision continuity**: Unnamed blocks (`blk-0`, `blk-1`) isolate state strictly per message. Explicitly named blocks (`id="pricing-sim"`) index latest state under `(taskId, explicitId)` guarded by monotonic `compareSurfaceOrder` so newer turns inherit state and smoothly advance an open Right Split Stage or Pop-out Window, while historical backfills never overwrite newer state. `bus_say` `editOf` retains the same `rootMessageId` and updates code in place without re-triggering auto-open.
- **Bounded LRU & pinning**: Max **64** entries (`SURFACE_MAX_ENTRIES`), **16 KB** state cap, **8** tracked right-stage tasks, **16** open window keys. Active foreground right-stage and open pop-out surfaces are pinned against LRU eviction (while still respecting hard ceilings). Persists to `sessionStorage` (`workspaceKey('orbit.htmlSurface.v1')`) when `!isPreview`; 100% in-memory in `?preview=1`.
- **Cross-window sync**: `BroadcastChannel('orbit.html-surface.v1')` filters by `senderId` and `workspaceScope` (isolating preview, direct-Hub, and desktop-gateway workspaces on the same origin) to sync `state-update`, `selection-update`, `code-update`, `revision-advance`, `window-opened`/`window-closed`, `slot-transfer`, and `request-snapshot`/`snapshot-reply`.

### 4.5 Three Switchable Slots, Bubble Discipline & 6-Gate Auto-Open

Never reparent `iframe` DOM nodes (`moveBefore` / `appendChild`); slot transitions remount cleanly via React state and restore JSON state from `htmlSurfaceStore`.

- **Single live iframe per surface**: When open in `right` or `window`, the inline timeline slot collapses to a frameless Lunar Umbra inline filament anchor (`.html-surface-anchor`, transparent background, `1.5px` muted accent left rule, quiet ghost links `聚焦右侧` / `收回此处` / `切回右侧`).
- **Forced full-width promotion & low-level bubble de-boxing**: Because `shouldForceDetailSurface` (`web/src/lib/segments.ts`) deterministically promotes any `bus_say(body)` or non-late Voice Mode `msg` containing `{{ui:`, ```` ```orbit-ui ````, ```` ```mermaid ````, or ```` ```orbit-html ```` onto full-width `TurnDetailBlock` (`isBubble: false`, keeping `rootMessageId: segment.eventId` so `#/surface/...` pop-outs resolve seamlessly), GenUI blocks in `Segments` render full-width (`.html-surface-card` for `slot="top"`, `.html-surface-launcher.is-right-card` for collapsed `slot="right"`). Direct `<Md surfaceContext={{ isBubble: true }}>` callers retain the frameless filament launcher (`.html-surface-launcher.is-bubble[data-filament="true"]`, zero card border or nested box fill).
- **Historical hibernation**: In full-width `.turn-response-card`, older off-viewport `top` blocks hibernate to lightweight launchers preserving last height/state with one-click `[激活画布]` / `[右侧交互]`.
- **Right Split Stage**: `SessionPage` shares the right split slot width/sash/`--orbit-drawer-w` parallax with `ChildSessionDrawer` (yielding temporarily when child drawer opens; dual-Composer height sync stays gated strictly on `childDrawerOpen`). `PAPage` (`Hebi8MainView`) adds `{ kind: 'surface'; surfaceKey }` to its mutually exclusive `RightDock` (`'tree' | 'inspector' | 'surface'`, closable via `Escape` or `×`).
- **6-Gate Non-Intrusive Auto-Open** (`tryAutoOpenRightStage` — evaluated at most once per `surfaceKey`; never queues delayed popups on failure; never fires on `editOf`):
  1. Block explicitly requests `slot="right"`;
  2. Event ID was stamped as live-arrived by `stampLiveHtmlSurfaceEvent` in `useRealtimeSync`'s non-replaying `msg.type === 'event'` path for an active foreground mount (never replay, initial fetch, session switch, or rollover);
  3. Session is foreground visible, scrolled to bottom (`!showScrollToBottom`), and Composer is idle (not typing, IME-composing, or editing queued input);
  4. Right slot is unoccupied (`ReviewOverlay`, `ChildSessionDrawer`, `Hebi8` docks, or another open surface);
  5. Desktop viewport width `>= 860px` (`SURFACE_MIN_AUTO_OPEN_WIDTH`);
  6. Surface has neither auto-opened before nor been manually dismissed (`×` / `Escape`).
- **Pop-out Window (`#/surface/<taskId>/<encodedSurfaceRef>`)**:
  - `SurfaceWindowPage` hydrates via `BroadcastChannel` / `sessionStorage` or falls back to `useTimeline(taskId)` (with `> 500`-event incomplete-page guard, folded-commentary exclusion, `~detail` root-scope resolution for `bus_say.detail` surfaces, and live `watch_attempts` subscription; works in `?preview=1`).
  - Uses a `38px+` macOS-safe `window-drag` header (`76px` traffic-light clearance under `[data-desktop]`) with `预览/源码` toggle and `[收回右侧分栏]`.
  - In `h8o-client` (`desktop/webview_helpers.go`), `resolveDesktopSurfaceWindowOptions` permits user-initiated same-origin `#/surface/<taskId>/<ref>` popups as native hidden-inset `mygo` windows while keeping non-surface or cross-origin URLs on the external open path.
- **Composer selection handoff**: `SessionConversation` passes `<HtmlSurfaceSelectionBar taskId={taskId} appendDraft={appendDraft} />` into `Composer`'s `topSlot` (shared by `SessionPage` and `PAPage`). Incoming `orbit.select(...)` displays `[带入对话]` without stealing focus and appends `text` into the draft on click.

---

## 5. Codebase Module Map

| Layer | Module Path | Responsibility |
|---|---|---|
| **`orbit-ui` Public Barrel** | `web/src/lib/orbitUi.ts` | Thin public re-export surface preserving stable import path for all UI components and tests |
| **`orbit-ui` Submodules** | `web/src/lib/orbitUi/types.ts` | Constants, schemas, UTF-8 byte truncation/clamping, monotonic order & scope key helpers, attribute tokenizer |
| | `web/src/lib/orbitUi/inlineParser.ts` | `parseOrbitUiInlineTag`, `stripStreamingIncompleteOrbitUiTail` (incl. unclosed backtick protection), `remarkOrbitUiInline` AST plugin |
| | `web/src/lib/orbitUi/flowParser.ts` | `parseOrbitUiFenceInfo`, `scanOrbitUiFences`, progressive NDJSON/JSON `parseOrbitUiFlowBody` & item normalizers |
| | `web/src/lib/orbitUi/exprEval.ts` | `coerceOrbitUiNumericValue`, bounded pure recursive-descent `evaluateOrbitUiExpr` |
| | `web/src/lib/orbitUi/store.ts` | Formatting helpers, `resolveConstrainedValue`, bounded LRU `orbitUiStore`, `async`/`sync`/`inbox` delivery engine, React hooks |
| **`orbit-html` Public Barrel** | `web/src/lib/htmlSurface.ts` | Thin public re-export surface preserving stable import path for all UI components and tests |
| **`orbit-html` Submodules** | `web/src/lib/htmlSurface/types.ts` | Constants, `SURFACE_CSP_CONTENT`, schemas, order/height/UTF-8/ref/key helpers, channel packet types, `lruSet` |
| | `web/src/lib/htmlSurface/fenceParser.ts` | `parseOrbitHtmlInfo`, CommonMark `scanOrbitHtmlFences`, `isFenceClosedInSource` |
| | `web/src/lib/htmlSurface/srcdoc.ts` | `readHostSurfaceThemeVars`, hardened `buildSurfaceSrcDoc`, `parseSurfaceGuestMessage`, `buildSurfacePopoutUrl` |
| | `web/src/lib/htmlSurface/store.ts` | Bounded LRU `htmlSurfaceStore`, `BroadcastChannel` sync, 6-gate auto-open, `stampLiveHtmlSurfaceEvent`, React hooks |
| **UI Components & Integration** | `web/src/components/OrbitUi.tsx` | `<OrbitUiInline>` and `<OrbitUiFlow>` frameless Lunar Umbra renderers, `<pre className="orbit-ui-fallback">` non-blank fallback, IME/slider-drag coordination, inline delivery status |
| | `web/src/components/OrbitUiInfo.tsx` | `<OrbitUiInfo>` hover/focus/click portal popover (`useAnchoredPopover`) & XSS-safe `renderOrbitUiInfoRichText` (`~~del~~`, `**strong**`, `` `code` ``, `\n`) |
| | `web/src/components/HtmlSurface.tsx` | `<HtmlSurfaceInline>`, `<HtmlSurfaceRightStage>`, `<HtmlSurfaceSelectionBar>`, iframe theme/state/error bridge, filament anchors |
| | `web/src/components/Md.tsx` | Assistant-only `surfaceContext` gating, streaming tail/fence guards, `remarkOrbitUiInline`, `<OrbitUiFlow>` & `<HtmlSurfaceInline>` dispatch |
| | `web/src/components/MdMermaidBlock.tsx` | Dynamic `beautiful-mermaid` loader, `--mmd-*` theme aliasing, streaming closure guard, SVG sanitizer, `图形`/`源码` toggle & `<pre>` fallback |
| | `web/src/session/{Segments,Composer,SessionConversation,SessionPage}.tsx` | `surfaceContext` projection, `Composer` staging chip & `topSlot`, `orbitUiStore.bindTaskChannel`, foreground gate & right split stage |
| | `web/src/pages/{PAPage,SurfaceWindowPage}.tsx` | Hebi8 `RightDock` `'surface'` mode & standalone `#/surface/<taskId>/<ref>` pop-out window hydration |
| | `web/src/hooks/useRealtimeSync.ts` | Non-replaying live event stamping (`stampLiveHtmlSurfaceEvent`) |
| **Desktop & Hub Runtime** | `desktop/webview_helpers.go` | `resolveDesktopSurfaceWindowOptions` same-origin `#/surface/...` native `mygo` window allowlist |
| | `internal/hub/scheduler.go` | Shared top-level `bus_say` contract, unified `<turn_presence>`, `agy`-only runtime guard, and `topLevelConversationalUIHint` in `buildOrbitSystemPromptAppend` / `buildOrbitSystemPromptAppendForAdapter` (`<= 1,100` bytes) |

---

## 6. Regression Invariant Matrix

The table below maps core behavioral contracts to existing deterministic automated tests (zero `readFileSync` source-text scans; zero full prose assertions), explicitly separating **currently tested invariants** from **code-enforced bounds not yet directly asserted**:

| Invariant Domain | Covered by Existing Automated Tests | Test Suite & Case |
|---|---|---|
| **`orbit-ui` streaming & AST isolation** | Unclosed `{{ui:...` tail hidden while streaming; unclosed inline backtick spans protected; NDJSON rows mount progressively; user edits survive subsequent chunks; duplicate control IDs never render-loop | `web/tests/orbit-ui.test.mjs` — streaming incomplete-tail guard & unclosed backtick / duplicate ID tests |
| **`orbit-ui` `info` popovers, synonym normalization & `<pre>` fallback** | Valid DOM nesting (zero `<button>` inside `<button>`); hover/focus/click/Escape `info` popover without firing `sync` controls; safe `<del>`/`<strong>`/`<code>`/`<br>` rendering with HTML escaping; `form`/`radiogroup`/`checkboxes`/`defaultValue`/`submitLabel` normalization; non-blank `<pre>` fallback on malformed closed blocks | `web/tests/orbit-ui.test.mjs` — `info` popover, model-prior normalization & `<pre>` fallback tests |
| **`orbit-ui` frameless safety & isolation** | Zero outer card wrappers/headers; user `.u` bubbles and inline/fenced code spans never activate `orbit-ui` | `web/tests/orbit-ui.test.mjs` — frameless visual & safety invariants test |
| **Pure arithmetic metric evaluator** | `$controlId` (incl. hyphenated `$row-0` vs `$mem-64`), arithmetic/comparison/ternary, whitelisted functions (`min`/`max`/`round`/`floor`/`ceil`/`abs`), division by zero, forbidden identifiers/calls (`window.alert`, `constructor`), and rejected logical operators (`&&`, `\|\|`, `!`) | `web/tests/orbit-ui.test.mjs` — frameless visual & safety invariants test; arithmetic expression parser contract test |
| **`async` staging & Composer contract** | Zero extra DOM nodes when unstaged; staging chip renders without stealing focus; empty-textarea Send enabled; submits `[界面交互调整]`; rolls back on error | `web/tests/orbit-ui.test.mjs` — async staging & Composer test |
| **`sync` / `inbox` coalescing & IME** | 5 rapid slider changes coalesce into 1 `followup` (`inject` busy / `queue` idle); `inbox` posts `wake: false, meta.no_wake: true`; IME composition pauses armed timer; blur coalesces with immediate action click; mixed-mode actions merge async+sync controls and clear only committed `stageSeq` | `web/tests/orbit-ui.test.mjs` — sync/inbox coalescing, mixed-mode actions, and IME composition tests |
| **Named group continuity & 16 KB LRU** | Named `id` inherits values across turns, clamps to new revision `[min, max, step]` / options, preserves monotonic order, enforces `<= 128` entries and `<= 16 KB` storage budget | `web/tests/orbit-ui.test.mjs` — named group inheritance & storage budget tests |
| **`orbit-html` streaming, CSP & live theme** | Unclosed fence holds placeholder while ordinary `html` stays `<pre>`; `srcdoc` prepends `SURFACE_CSP_CONTENT`, `sandbox="allow-scripts"`, and updates theme via `postMessage` without reload | `web/tests/orbit-ui.test.mjs` — streaming closure guard & `srcdoc` CSP/theme tests |
| **`orbit-html` identity, LRU & cross-window** | Unnamed blocks isolate state; named `id` carries state & advances right stage; `BroadcastChannel` syncs state, selections & slot transfers; LRU stays `<= 64` across 70+ tasks with active pinning | `web/tests/orbit-ui.test.mjs` — revision continuity, `BroadcastChannel` sync, and LRU eviction tests |
| **6-gate auto-open & pop-out hydration** | Blocks replay, occupied right dock, busy composer, mid-stream navigation away, `bus_say` `editOf`, and dismissed surfaces; opens eligible live arrivals once at desktop width (`1280px`); `SurfaceWindowPage` enforces `> 500`-event guard, hides folded commentary, and watches live attempts | `web/tests/orbit-ui.test.mjs` — 6-gate auto-open, selection handoff, route/info parser, and `SurfaceWindowPage` tests |
| **Top-level runtime GenUI & presence prompt contract** | `<= 1,100`-byte GenUI hint cap; shared inner `<turn_presence>` bodies for `human_present`/`hebi8_human` and `subscribed_wakeup`/`hebi8_patrol`; zero `Done.` in `<turn_presence>` and non-`agy` prompts; `agy`-only static guard on top-level sessions; zero GenUI tokens on delegated children (`worker`, `reviewer`, `arbiter`, `researcher`) | `internal/hub/scheduler_test.go` — `TestPerAttemptPresencePromptContract` |

**Code-enforced invariants pending dedicated unit coverage** (enforced at runtime, not yet asserted directly in `web/tests/orbit-ui.test.mjs`):
- `evaluateOrbitUiExpr` hard safety ceilings in `web/src/lib/orbitUi/exprEval.ts`: expression length `> 512` chars, token count `> 128`, recursion depth `> 32`, and `> 16` function arguments.
- `tryAutoOpenRightStage` Gate 5 narrow-viewport rejection (`window.innerWidth < 860`) in `web/src/lib/htmlSurface/store.ts`.
