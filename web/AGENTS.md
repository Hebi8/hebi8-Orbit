# `web/` — Frontend Design Taste, Progressive Spec Routing & Primitives

React 19 + Vite 6 + TypeScript + Tailwind v4 SPA. Read root [../FOCUS.md](../FOCUS.md) and [../AGENTS.md](../AGENTS.md) first. This file defines **non-negotiable visual taste / anti-patterns** and **routes you to the authoritative L2 UX specifications** — always open the matching `docs/active/ux/*.md` spec before changing layouts, components, or interaction flows.

## 1. `Lunar Umbra` Design Taste & Anti-Patterns (Never Violate)

- **User workflow over data-model dumps**: Design around what the human acts on at each step; collapse reasoning, tool calls, and routine token metrics into one concise disclosure (`思考 · N 步` / `N 步操作` / `已思考` / `进展`, streaming with live status + latest thought preview, expanding directly into single-axis thought prose and pure-monochrome icon tool steps with click-to-inspect bounded details & Orbit `FilePreviewModal` previews), and never repeat the same list, counter, or status across adjacent panels.
- **Resting is whitespace (single trailing `StatusMark`)**: Every sidebar/list row carries at most one `14×14` trailing `StatusMark` (`failed > approval > running > ready > armed > resting`; resting renders **pure blank whitespace**). **Never** render literal status words (`运行中` / `已结束` / `需要注意`), colored left status dots, status pills, or blurred/glowing `box-shadow`s (urgent Home rows use `9px` radius + flat `2.5px` solid left arc only).
- **Proximity & fading hairlines over boxes & dividers**: Separate groups with typographic proximity spacing and open `1px` fading gradients on continuous `#10141c` / `#f5f7fa` paper (`web/src/index.css` semantic tokens), using `1.35px` orbital phase glyphs and soft translucent ghost-pill controls. **Never** wrap elements in nested bordered cards, add redundant section headers or wordy empty-state filler prose, or use decorative emojis. Keep hidden-inset desktop window chrome (`38px` min height, `76px + 12px` macOS traffic-light clearance) unobstructed.
- **Two timeline primitives (`Say` + `Detail`) & OS-only notifications**: Render concise 1–3 sentence left-aligned **`Say`** bubbles (`.say-msg-body`, spoken by TTS in Voice Mode) and always-open full-width **`Detail`** surfaces (`TurnDetailBlock` with zero collapse toggles across normal sessions and non-voice `Hebi8`). Unbundle `bus_say` (`body` vs `detail`): within any human-input epoch, reply selection follows `finalSay > finalText > prose > say` so concluding native ACP Markdown streams live at 60ms as full-width `Detail` after upfront/mid-turn non-final `bus_say` updates, while `bus_say(end=true)` folds trailing epilogues, work boundaries clear pre-tool chatter when a `say` exists, and `Done` / `Done.` always fold silently; non-human wakeups never render inside human `.u` bubbles. Deliver subscribed alerts **exclusively** via OS native notifications — never in-page toast panels.
- **Real React `?preview=1` over mock HTML artboards**: Prototype, preview, and verify Orbit UI changes directly in real React components against offline sanitized fixtures (`http://127.0.0.1:5173/?preview=1#/`, zero live network/Hub/sidecar calls). **Never** use ```` ```orbit-html ```` fences or hand-written HTML mockups as throwaway UI artboards for Orbit frontend tasks.
- **Single generated protocol source**: Never hand-edit `web/src/generated/protocol.ts`; edit `internal/protocol/` and run `make gen-types`.

## 2. Mandatory Step-In Specification Routing (Open Before Editing)

Do not rely on memory for pixel dimensions, layout order, or state transitions — read the authoritative L2 specification for the area you touch:

| Task / Surface Area | Required L2 Specification (`docs/active/ux/`) |
|---|---|
| Palette tokens, hidden-inset chrome, TrymenT dial (`In orbit` / `Coasting` / `Umbra` rest), immutable blob media, `?preview=1` route matrix | [ade-a1-visual-and-preview-spec.md](../docs/active/ux/ade-a1-visual-and-preview-spec.md) |
| Desktop/mobile PWA navigation, proximity sidebar & single-thread pinning, unified `/new` & `Composer` (media, `@`/`/ref`, `@mcp:`, single `14px` telemetry ring), `RightCard`, live worktree Source Review, depth-1 sub-sessions (Plan A & `ReviewGate`), `Hebi8 (_pa)`, Settings (`MachineMcpBlock`, `~` picker, fleet update) | [subsession-ux-v4-spec.md](../docs/active/ux/subsession-ux-v4-spec.md) |
| Conversational GenUI: inline `{{ui:...}}`, streaming ```` ```orbit-ui ```` (`async` / `sync` / `inbox` + `$id` arithmetic), lazy ```` ```mermaid ````, and 3-slot sandboxed ```` ```orbit-html ```` surfaces | [interactive-html-surface-spec.md](../docs/active/ux/interactive-html-surface-spec.md) |
| Full-duplex Voice Mode call, barge-in truncation, TTS `spoken` channel, cross-session dictation & ASR polish | [voice-input-and-asr-plugin-spec.md](../docs/active/ux/voice-input-and-asr-plugin-spec.md) |
| Wave 1–3 `管道` views, wakeup/receipt rails, `GoalTrailPanel` & `ContextInjectionRail`, cross-client read sync | [ade-roadmap-and-pipeline-spec.md](../docs/active/ux/ade-roadmap-and-pipeline-spec.md) |

## 3. Canonical Frontend Primitives (Reuse Before Inventing)

- **Tokens & Chrome**: Semantic CSS variables in `web/src/index.css`; `<StatusMark>` (`components/StatusMark.tsx`); `1.35px` orbital glyphs in `<WorkbenchIcon>` (`components/WorkbenchIcon.tsx`); `<PageHeader>` (`components/PageHeader.tsx`).
- **Markdown, Diagrams & GenUI**: `<Md>` + lazy `beautiful-mermaid` `<MdMermaidBlock>` (`components/{Md,MdMermaidBlock}.tsx`); modular engines under `lib/orbitUi/{types,inlineParser,flowParser,exprEval,store}.ts` and `lib/htmlSurface/{types,fenceParser,srcdoc,store}.ts` (via thin barrels `lib/orbitUi.ts`, `lib/htmlSurface.ts`).
- **Timeline, Composer & State**: `TurnDetailBlock` / segment projection (`session/{Turn,Segments,CommRails}.tsx`, `lib/segments.ts`); unified `<Composer>` (`session/{Composer,ComposerView,ComposerControls}.tsx`); shared project/task formatters (`lib/format.ts`, e.g. `isPlainFolderProject`, `isVirtualProject`); persisted UI preferences (`store/useWorkbenchStore.ts`); offline preview fixtures (`preview/{api,workspace,timelines,routes}.ts`).

## 4. Verification & Anti-Cement Testing

- Run `pnpm --dir web test` and `pnpm --dir web build` before committing, and verify UI changes live on `pnpm --dir web dev` (`?preview=1`).
- Extend existing domain files in `web/tests/` with table-driven behavioral DOM assertions (`role`, `aria-label`, `data-status-mark`, user interactions) using offline preview or mocked API/WS harnesses.
- Never `readFileSync` scan `web/src/` source text (enforced by `make check-test-health`), and never lock down decorative SVG pixel coordinates or brittle `:nth-child` chains.
