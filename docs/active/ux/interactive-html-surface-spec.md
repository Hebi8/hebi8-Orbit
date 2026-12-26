# V1 Unified Interactive HTML Surface (`orbit-html`) Specification

This specification defines **V1 Unified Interactive HTML Surface (`orbit-html`)** for `hebi8-Orbit`, a single-user personal Local-first ADE workbench. It provides one sandboxed HTML canvas subsystem that mounts interchangeably across three user-switchable slots (**Top/Inline**, **Right Split Stage**, and **Pop-out Window**) while preserving Orbit's 4-gear conversational UX (`Say` bubbles vs `Response` cards vs lightweight native controls vs interactive HTML canvases).

---

## 1. Fence Syntax & Streaming Closure Guard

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

- **Single live iframe per surface**: When a surface is active in `right` or popped out in `window`, its inline timeline slot collapses to a compact anchor pill (`正在右侧交互` / `已在独立窗口打开`) with `[收回此处]` / `[聚焦右侧]` or `[切回右侧]`.
- **`Say` bubble preservation**: Inside narrow `.say-msg-body` bubbles (including `Hebi8` `_pa`), surfaces render as compact Lunar Umbra launcher cards (`在右侧交互` / `内嵌展开` / `弹出窗口`) instead of breaking speech-bubble width.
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
