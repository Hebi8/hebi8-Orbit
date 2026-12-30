# Personal ADE · A1 visual and preview specification

A1 is the visual layer for the [v4 workbench](subsession-ux-v4-spec.md). Conversations, documents and source review share one surface. The product React components are the design reference. The old hand-written Ryugi boards are historical material only.

## Window and surfaces

- Use `mygo.TitleBarHiddenInset` and the native launch colors `light-dark(#f6f8fb, #10141c)`. In the desktop shell (`[data-desktop]` at `>= 768px`), `.side-top` pairs the native window controls and quick search/collapse actions on the top `38px` chrome row (`--chrome-height` minimum, keeping `--chrome-left` draggable clearance) and places the `Hebi8/Orbit` brand row (`24px`) tightly beneath it (`64px` total). A collapsed single-line header matches the chrome height and a collapsed two-line session header aligns its first row with the traffic-light centerline while reserving the actual left inset (`76px` default plus `12px` clearance). Honor the right inset on platforms with right-side controls. Mark empty chrome as draggable and interactive descendants as non-draggable.
- Dark paper uses `#10141c` across sidebar and stage, silver text `#e7edf6`, lunar steel `#9ab3d4` and a small corona mark `#cf7d66`. Light paper uses `#f5f7fa`, ink `#131822`, steel `#4f6b8a` and corona `#b8644f`. Use the semantic tokens in `web/src/index.css`.
- Separate sections with whitespace and 1px fading gradients. Keep the 2.5px urgent-row arc, single trailing status slot, 1.5px communication rails and transparent full-width folder change strip. Right-side session surfaces (`RightCard`, `Hebi8LineDrawer`, `Hebi8Inbox` and `ChildSessionDrawer`) use solid paper (`var(--bg)`) behind their 1px vertical fading edge on desktop so prose never overlaps rotating dial glyphs. Floating menus, lightboxes and dialogs use legible raised surfaces. The split composer has one continuous top line across the sash.
- Controls use soft translucent ghost-pill primaries without harsh solid fills or enclosed box borders. Routine per-turn token metrics fold into the turn's `过程` disclosure (or a zero-height right-aligned hover caption on process-less turns), surfacing inline in the reading corridor only on unexpected cold session resets (`resume_fallback`, `worktree_switched`) or non-succeeded `.done-line` endings; cumulative task and child-session token rollups live inside the composer telemetry popover (while per-child token and cold-reset breakdowns stay in child row `title` tooltips instead of an extra bottom row in `RightCard`). `WorkbenchIcon` renders 1.35px orbital phase glyphs (concentric double ring for active duty, single ring for full peer, dotted ring for worker, open rail for folders, and directional horizon for archive/restore). Settings and the preview switcher share the dark/light palette toggle, persisted locally under `orbit.theme`.

## Clock and rest

The non-interactive 600-unit SVG stays vertically centered behind the stage. Its desktop width scales with the stage (`clamp(360px, min(78vh, calc(var(--stage-w) * 0.49)), 980px)`) with 30% of the square beyond the right edge. Wide single-column session timelines and composers anchor along a left reading corridor (`clamp(20px, calc(var(--stage-w) * 0.042), 68px)`) so prose clears the outer track tangent while holding a stable left reading axis when right docks open; opening a right dock or split child drawer occults the dial cleanly with solid paper while shifting the dial leftward (`-0.42 × drawerWidth`) and tucking the epoch stamp into a single bottom line clear of composer controls. At widths up to 767px, retain `min(110vw, 82vh)`, a right offset of `-48vw`, and the date inset of 16px. The outer track has radius 282. The rails at 203 and 218 carry 60 rungs, eleven minor diamonds and a fixed corona diamond at nine o'clock. The twelve Roman numerals rotate by `270 − (h × 30 + m × 0.5)` degrees. The reversed Greek alphabet and origin rotate by `270 + (m × 6 + s × 0.1)`. The date has no digital time or countdown. Hidden documents stop ticking.

| Phase | Trigger | Behavior |
| --- | --- | --- |
| In orbit | Normal connection | Continuous track, ORBITAL EPOCH |
| Coasting | Disconnected WebSocket, unreachable Hub or Hub RTT above 800ms | Dashed 4/6 track, INERTIAL COAST, retain loaded content |
| Umbra | Local cutoff or preview rest | Stationary dim dial, UMBRA REST, read-only work surfaces |

The local cutoff is opt-in. Settings stores `enabled`, `timeHHMM` (23:30) and `resumeHHMM` (07:30) on the device. Use local civil time, inclusive start and exclusive end. An earlier end crosses midnight and equal endpoints give an empty interval. Re-evaluate on minute boundaries and wake. Rest replaces the composer and its shortcuts with a one-line rail, keeps drafts and allows reading, navigating and downloading. It leaves Hub scheduling and already-running agents alone.

With saved credentials, show the last workspace snapshot while bootstrap runs. Defer the review overlay and its diff and highlighting bundles until review opens. The dial and workspace header share the median of the last three healthy Hub measurements. While online with a live socket and a healthy baseline, confirm a failure or a sample above 800ms once after 400ms. A second poor result clears the window and takes effect immediately. Per-machine latency still uses the separate 60ms threshold.

### Opening and updating conversations

The first visit warms the app shell. On subsequent launches, show the cached shell immediately and offer **工作台界面已更新** with a **刷新** action once per new asset set. Keep the current document and cached review modules usable until the user refreshes. Preview never registers the worker or uses display snapshots.

Use the saved Hebi8 task ID to load its main record and timeline in parallel. Show recent threads in Home and the sidebar while the project lists refresh. Hovering or focusing a thread or Hebi8 prefetches content older than 15 seconds. If only a summary is available, show its title, parent breadcrumb when known, status mark and the shared composer. Drafts remain editable while waiting for the timeline. Sending requires confirmed data.

If the Hub is unreachable while the device is online, retain cached conversations, project lists and editable drafts in Coasting. Keep submissions and read receipts paused while the displayed data is unconfirmed. Restore the live view in place when reads recover. Rejected credentials open pairing.

An approval decision immediately hides the pending notice. Confirmed archive removes an idle row and leaves the active page. A busy thread stays mounted until the Hub accepts the archive. Follow-ups clear the submitted draft and echo a temporary message without queue actions. On failure restore the affected approval or thread, and restore the submitted text and references only when the draft is still empty. A late acknowledgment preserves subsequent typing.

## Immutable media

The web client reads authenticated `GET /api/v1/blobs/<sha256>`. Cache only bytes and their type under the digest path in `orbit-blobs-v1`, with memory storage if CacheStorage is unavailable. Coalesce identical requests, allow three total attempts on transient failures, and offer manual retry. Image object URLs live with their query cache entry. Full-size viewing uses an inline dialog. Downloads use an anchor with a filename. HTML stays sandboxed. The artifact viewer can hide and restore its conversation pane.

Markdown images with a same-origin `/api/blobs/<sha256>` or `/api/v1/blobs/<sha256>` URL share the authenticated viewer and cache with conversation attachments. Other HTTP images use ordinary lazy loading. Each blob request has a 20-second deadline including body transfer. The desktop shows a completion toast with a reveal action when its helper is available, or a quiet error toast on failure.

## Live preview

Run `pnpm --dir web dev` and open [the preview](http://127.0.0.1:5173/?preview=1#/). No Hub, Runner, desktop helper or Ryugi server is needed. Only the exact search parameter `preview=1` loads the separate fixture bundle before the app mounts. Requests use the in-memory workspace. Unmodelled actions stop locally. Reload resets fixture mutations. Drafts, navigation and curfew settings use separate preview keys. Theme and visual choices are shared with the regular app.

Append the following fragments to `http://127.0.0.1:5173/?preview=1`. Set `&phase=coasting` or `&phase=umbra` before the hash to open a specific phase.

| Surface | Fragment |
| --- | --- |
| Overview | `#/` |
| Session, IDE, sub-sessions and images | `#/t/lunar` |
| Split, full child and sibling | `#/t/lunar?child=cache`, `#/t/cache`, `#/t/spacing` |
| Plain folder | `#/t/field` |
| PNG palette sample | `#/t/palette` |
| Source Review, current and late | `#/t/lunar?review=code`, `#/t/lunar?review=late` |
| Verification warning, full page and split | `#/t/verify`, `#/t/lunar?child=verify` |
| Artifacts, HTML and Markdown | `#/artifacts`, `#/t/lunar?review=html`, `#/t/lunar?review=doc` |
| Hebi8 and new thread | `#/hebi8`, `#/new?mode=project&project=orbit` |
| Settings, offline peer and worker | `#/settings`, `#/settings?machine=aux-node`, `#/settings?machine=deploy-vps` |
| Projects, parts and locations | `#/projects`, `#/p/orbit?tab=settings` |
| Archive | `#/archived` |
| Pipelines · attention, automation, runs and diagnostics | `#/pipelines`, `#/pipelines?view=listeners`, `#/pipelines?view=runs`, `#/pipelines?view=backplane` |

Desktop navigation pins three primary entries in `.quick` (`新建线程` / `Hebi8` / `管道`) while placing `总览` / `产物` directly below them at the top of the scrollable workspace list without horizontal divider lines, and exposes `设置` alongside `已归档` in the sidebar footer. All four pipeline views share the same orbital glyph and trailing status slot. Below 768px, ship standalone PWA metadata (`manifest.webmanifest`, iOS standalone tags, and theme-synced status bar color), show the four bottom tabs (总览 / Hebi8 / 产物 / 新建) only on top-level tabs while hiding them on secondary stack routes (`session` / `project` / `pipelines` / `archived` / `settings`) and during virtual keyboard open, expose `<` back + a slide-over workspace/thread drawer in `PageHeader`, compact session headers to one line (with on-demand metadata disclosure), and fold mobile `Composer` runtime controls into a single-row inline capsule + bottom sheet.

### Wave 3A preview checks

- Open **生效决策与连续性** on `#/t/lunar` and in the tree on `#/hebi8`. Check the quoted rule, the proposed change to the same rule and the separate offline gap. Confirm with the dispatched human excerpt, then inspect the read-only **查看工作视图** drawer. The machine prelude and queued draft stay out of the quote picker. The budget shows the task, subject and overall totals, seven section metrics and the subject skip reason when applicable.
- Reload and choose **解除** on the media candidate. Verify **同时解除当前规则** and the existing text before supplying a summary. The media rule and proposal disappear together. The offline gap remains. Check the promoted worker on `#/t/cache` and the unpromoted worker on `#/t/spacing`.
- On `#/hebi8`, confirm zero dynamic prompt/inbox bar renders above the composer. Open the top-right **信箱** drawer (with compact flat count badge for unread top-level sessions plus open bus alerts; mutually exclusive with **上下文节点树** and dismissible via `Escape`). Verify unsubscribed child `cache` is excluded, switch between **未读** and **最近已读**, follow a session title without marking it read, mark one unread row read, resolve an open bus alert via one-click **消除**, then mark the remaining batch read. Neither action starts a turn. In `Umbra` and `Coasting`, the mailbox drawer stays readable with all ACK/resolve write buttons disabled.
- In **协作子会话** on `#/t/lunar`, inspect the barrier, short circuit, reviewer and predecessor links. Read the direct message and the Hop-TTL alert twice. Both remain unread. Create a child after the gated cache task and another after the completed reviewer. Both retain their predecessor link. The escalated and verification tasks are unavailable as predecessors.
- Open `#/t/field` with no children. Enable review, change the worker Agent and check that the default reviewer follows it. Select a different reviewer and a round limit of 1–3. Create the first child and inspect its split drawer. Child, archived and Hebi8 views have no create action. Check both palettes and repeat in Coasting and Umbra with writes disabled and no external requests.

### Wave 2 preview checks

- Switch views, follow a wake rule from 自动化 to its condition in 运行记录 and use browser Back. Check that filters, scroll positions and open drafts survive. Repeat in both palettes, Coasting and Umbra.
- Signal `review:cache=approved` once and check that gate A triggers while gate B waits. Change workspace presence from 休眠 to 在线 to release B. Inspect the unread messages twice and check the counts.
- Use the preview switcher or set `&bus=normal`, `hop`, `failed`, `rss`, `disabled`, `unhealthy`, `fenced` or `partial` before the hash. The default `failed` includes a dead letter and a failing RSS source. The `partial` preset drops only the subscription sample. See the [pipeline preview checks](ade-roadmap-and-pipeline-spec.md#preview) for the full in-memory dataset.

Use `?preview=1&fleet=partial#/settings?section=updates&check=1` to confirm a fleet update with one timed-out worker. Inspect the partial result, retry failed nodes and check that the previous failure remains in history. All changes stay in fixture memory.

Use `?preview=1&hub=pure#/settings?section=network` for a standalone controller with an offline first-choice Runner. The controller appears above the priority list and in the machine section without an Agent editor. Its double ring stays on the serving host. Try renaming it, dragging an online full Runner to the top and opening `#/settings?section=updates&check=1`. The preview check reads only fixture data. Omit `hub=pure` for the co-located Hub and Runner.

### Wave 1 preview checks

- From **添加项目**, switch between `~` and `/data` on `hub-node`. On `mac-node`, enter `/data/repos/demo`, grant that directory and verify both roots remain available. On `worker-node`, enter `~/Documents` and follow the settings link after the local Runner limit prevents access.
- Open **工作区与来源** on `#/t/lunar`. Copy the decision, transcript and historical reference. Only the first two are removable. Attach a new reference here or on `#/new?mode=project&project=orbit`.
- On `#/artifacts`, select Field Notes and search for `studies/`. On `#/archived`, compare the latest machine for the survey with the removed `retired-node` and the outline with no attempts.
- The workspace popover and **机器与 Agent** show quiet zero queues on `hub-node`, pending transfers on `mac-node`, an offline partial sample and uncertain approval on `aux-node`, and unreported queues on `worker-node`. The SSH route and standalone controller have no queue row.

## Verification

On a late diff, add and delete an inline comment. Checkpoint stays disabled and the current delivery keeps its own comments. On the verification fixture, the warning stays visible and a human can retry or send text or annotations directly. Rest blocks both actions and retains the draft.

1. Switch both palettes on real pages and confirm orbital phase glyphs and ghost-pill controls across surfaces. Check hidden-inset clearance, collapsed navigation, mobile tabs, overlays, long titles and narrow columns.
2. Check status aggregation before and after branch expansion. Open a child full page, switch away and confirm that the branch stays open. With a multiline draft or pending annotation on only one side, both dock top and height differences must be 0px.
3. Exercise the process disclosure, inline `@` / `/ref` conversation references, SSH pencil, quota popover, split diff comments, Checkpoint undo and Hebi8 fold. Test the directory picker from home, removal of a last location, duty reordering and two-step worker removal.
4. Force both orbital states, then test actual cutoff and resume. Verify that media stays visible and drafts reappear. Independently test retries, persistence and recovery on the live transport with isolated test data.
5. Run `pnpm --dir web test`, `pnpm --dir web build`, `make test`, `make test-desktop` and `make check-privacy`.
