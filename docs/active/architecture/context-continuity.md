# 上下文连续性架构契约（Context Continuity v1）

本文档定义 `hebi8-Orbit` 跨长对话、多适配器切换与多机委派场景下的最小可行上下文连续性底座。设计坚持「边界清楚、结构最小、真源外置」原则：不引入平行的多表影子项目数据库，不在热路径递归让 LLM 重写祖先摘要，而是以四根支柱协同 `hebi8-spine`（`h8s`）与原片归档（`h8c`）完成零漂移交接。

## 1. 四根支柱总览

| 支柱 | 核心职责 | 存储与协议真源 |
|---|---|---|
| **1. 可信输入归属与双向混排拆分** | 对每条入站输入在 Hub 侧写入不可伪造来源（`InputProvenanceKind`）并按精确 UTF-8 字节区间 `[startByte, endByte)` + `sha256` 拆分为 `human` 与机器/回执/增量分片 | `task_context_inputs` 表、`ContextInputRecord` / `ContextInputPart` |
| **2. 角色分层与人类接管原子晋升** | Classifies tasks as `hebi8` / `interactive` / `worker` from trusted creation provenance; ordinary sessions rely on native adapter compaction + `hebi8-spine` hooks (global linear rollover is retired), and direct human followup/annotation/config takeover atomically promotes `worker` to `interactive` | `task_continuity_state` 表、`ContinuityTier` |
| **3. 最小追加式 `context.decision` 账本** | 在既有 `events` 表内追加记录五类语义决策变更（`set_focus` / `preserve` / `restrict` / `replace` / `release`），由 Hub 强制校验 `confirmed_human` 原话引用与作用域级 `replaces` 净生效集合 | `events` 表（`kind = 'context.decision'` + 部分索引 `idx_events_task_context_decision`） |
| **4. 统一紧致新实例工作视图（`<= 5,000` units）** | Deterministic assembler shared by **Hebi8 manual Fold**, **cross-adapter/new-session handoff**, and **uninitialized session recovery**; builds 6 task sections (`<= 3,200` units) plus optional `h8s` snapshot (`<= 1,800` / `<= 550` units) | `AssembleWorkingView`、`GET /api/tasks/{taskId}/context/working-view` |

---

## 2. 支柱一：可信输入归属与双向混排拆分

### 2.1 来源归属（`InputProvenanceKind`）

Hub 在 `CreateTask`、`SubmitFollowupAtomic`、`EnqueuePendingInput`、`DispatchAnnotations` 等所有入站写事务中写入服务端推导的 `provenance`（绝不依赖用户可编辑负载或历史 `tasks.created_by == "human"`）：

- 可信人类来源：`human_direct`、`human_annotation`；
- 非人类/机器来源：`agent_delegation`、`child_result`、`bus_wake`、`bus_spawn`、`schedule_trigger`、`review_gate`、`pa_dispatch`、`system`。

非人类来源的输入无论正文内容如何，拆出的全部分片均严格标记 `trusted = false`、`kind != "human"`，永远不会冒充人类原话进入纯净原话槽或决策引用校验。

### 2.2 双向混排拆分器（`SplitContextInputParts`）

对可信人类输入，拆分器按以下确定性顺序处理两个方向的混排内容，并为每个分片计算精确 UTF-8 字节区间 `[startByte, endByte)` 与小写 hex `sha256`：

1. **前置/尾随机器增量与人类正文**：识别 `<network_delta>`、`<system_delta>`、`<bus_envelope>`、`<orbit_workspace>`、`<hebi8_participated_inbox>`、`<cross_adapter_delta>`、`<turn_presence>`、`<spine_context>` 等完整 XML 块，以及行首 `[Bus Wake]`、`[System Delta]`、`[Network Delta]`、`[WakeGate ...]`、`[Board @target]` 等前缀；
2. **人类正文 + 尾随回执/引文**：识别 `[Orbit 子会话回传]`、`[子会话汇报]`、`[Delegation Receipt]`、`[Subagent Result]`、`[Orbit Review Gate]`、`[Review Quote]`、`[Lody] This message was sent by another agent` 等结构化尾随块；
3. **结构化审阅批注包（`human_annotation`）**：把模板引导句与代码行号锚点拆为 `annotation_context`（`trusted = false`），仅把用户的 `补充说明:` 与每条 `批注:` 原文标记为 `human`（`trusted = true`）。

---

## 3. 支柱二：角色分层、Worker 原厂压缩信任与原子晋升

### 3.1 初始分层规则

- `hebi8`：`project_id == "_pa"` (retains explicit manual Git-Tree Fold via `POST /api/hebi8/fold`).
- `worker`：所有子会话（`parent_task_id != ""`）、委派任务（`delegated_by_attempt_id != ""`）、Bus 唤醒派生（`bus_spawn`）、定时/事件触发（`schedule_trigger`）、Review Gate（`review_gate`）、PA 非 `_pa` 派发（`pa_dispatch`）或任意非人类创建的任务。
- `interactive`：顶层人类直接创建的任务，或由人类接管晋升后的原 `worker` 任务。

### 3.2 Native Adapter Compaction & Retired Linear Rollover

- **Global Linear Session Rollover retired**: Ordinary `interactive` and `worker` sessions rely on upstream ACP adapter native compaction (`agy`, `claude-agent-acp`, `codex-acp`) paired with `hebi8-spine` (`h8s hook`) `SessionStart` / post-compaction re-injection. Orbit does not run background `:seal`/`:renew` linear rollovers or intercept `/rollover`.
- **Manual controls retained**: Explicit Git Checkpoints, explicit new-session reset, native `/compact`, and `Hebi8` (`_pa`) manual Git-Tree Fold (`POST /api/hebi8/fold`) remain available.

### 3.3 人类接管原子晋升（`worker → interactive`）

一旦人类向一个 `worker` 任务执行以下任一经验证动作，Hub 在**同一条 `BEGIN IMMEDIATE` 入队写事务**内以 `policy_rev` CAS 将其晋升为 `interactive`（记录 `promoted_from_tier = "worker"`、`promoted_by_input_id`、`promoted_at`，且永不自动降级）：

1. 直接发送包含有效人类分片的追问或插队（`followup` / `queue` / `steer`）；
2. 派发代码/产物审阅批注（`dispatch-annotations`）；
3. 显式切换底层模型、适配器或思考档位（`adapter` / `config.model` / `config.effort`）。

---

## 4. 支柱三：最小追加式 `context.decision` 与作用域级 `replaces`

### 4.1 事件结构与 Hub 权威校验

决策直接复用既有 `events` 表（`kind = "context.decision"`，`visibility = "audit"`），不新建冗余决策表，并通过部分索引 `idx_events_task_context_decision` 支持毫秒级回放。每条决策包含：

- `ruleId`、`scope: { task, artifact, condition }`
- `change`：`set_focus` | `preserve` | `restrict` | `replace` | `release`
- `effect: { requirement, action, allowed, summary, why }`（含一行 `why` 动机）
- `replaces`、`effectiveFrom`、`recordedSeq`、`authority`（`confirmed_human` | `candidate_unverified`）
- 可选 `quote: { ref, rangeBytes: [start, end], sha256, excerpt }`

**Hub 侧权威门控**（忽略客户端声称的 `authority`）：

1. 携带 `quote` 时，Hub 必须核验非空 `quote.ref` 严格指向目标 `inputId`（且目标记录已派发不可变，拒绝引用未消费的可变队列项；绑定 `inputId` 的决策强制 `effectiveFrom == inputId`），且规范原始 UTF-8 字节范围 `rangeBytes` 与 `sha256` 严格命中某条 `trusted = true` 的 `human` 分片；校验失败或指向机器回执分片时一律返回 `403 ERR_FORBIDDEN`。
2. 经鉴权的人类 API/CLI 操作（`ActorHuman`）可直接确立 `confirmed_human`；通过 Runner 代理口（`POST /api/runner/delegate/context-decision`）、Runner Outbox 或携带 Runner/Agent 身份的 CLI 提交的提案若无已校验原话 `quote`，强制降级为 `candidate_unverified`，**不会进入生效规则集**且不可 `release` 已确认规则，仅在工作视图第 5 段作为显式 `[UNVERIFIED GAP · NOT ACTIVE]` 缺口提示；已结束 Attempt 的迟到 Outbox 决策帧（`late_arrival`）一律降级为仅审计的 `candidate_unverified`。

### 4.2 作用域级 `replaces` 净生效解析（`ResolveContextDecisions`）

- 仅 `confirmed_human` 决策进入 `activeDecisions` 并具备取代（supersede）旧决策的权限；
- 被取代的旧决策从提示词活跃投影中彻底移除（消除新旧规则在上下文中互相打架），同时完整保留在 `events` 追加历史与 `supersededIds` 中供审计；
- **作用域保护与按 `effectiveFrom` 排序**：解析优先按规范 `effectiveFrom`（已校验来源输入序/回合序）排序，仅在同一生效点下以 `recordedSeq` 破平；隐式取代严格要求四元组 `(task, artifact, condition, ruleId)` 完全匹配，绝不误伤兄弟 `ruleId` 或未触及的通用基线。
- **引文确认与显式取代**：确认时引用较早回合，人类原话的 `effectiveFrom` 仍指向该输入。后记录的确认若用 `replaces` 明确指定作用域允许取代的已确认规则，回放时排在该目标之后。没有显式取代关系时，补录旧引文不能覆盖生效点更晚的规则。
- **缺口处理**：同键确认或解除的生效点晚于候选，或其记录序号大于候选的记录序号，均会消除这条历史缺口。后续新提案仍可进入 `unverifiedGaps`，原始候选、引文和确认事件都保留在历史中。

---

## 5. 支柱四：统一紧致新实例工作视图（`<= 5,000` units）

### 5.1 统一计量与硬预算（`1 unit = ceil(UTF-8 bytes / 3)`）

所有新实例开启路径共享同一个 `AssembleWorkingView` 拼装器，并执行硬上限预算：

| 分段 | 上限（units） | 衰减速度 / 真源策略 |
|---|---:|---|
| 1. `Current Focus & Immediate Why` | `<= 300` | 慢衰减：最新 `confirmed_human` 的 `set_focus` 或清洗后的任务目标/用户提示 |
| 2. `Confirmed Active Boundaries & Overrides` | `<= 500` | 慢衰减：仅投影 Hub 确认的 `ResolveContextDecisions` 净生效规则（最新优先装包、内联展示短版已校验人类原话 `— [inputId]: "..."` 与 `[replaces=<ids>]` 溯源，超限时显式提示 `+N omitted active decisions`；绝不混入模型自撰的 `StateCard.LockedInvariants`） |
| 3. `Pure Human Verbatim` | `<= 700`（空闲借用最高 `1,100`） | 中速衰减：仅从 `task_context_inputs` 读取已派发的 `trusted=true` 人类分片（严格排除未消费队列项）；基线配额 `700` units，当第 2 节实际占用 `< 500` units 时可动态借用第 2 节未用完的配额（最多借 `+400` units，上限 `1,100` units，整体仍严守任务小计 `<= 3,200` units）；按新→旧装包、按时间正序渲染 `[inputId]`；零机器回执；超长单条优先保留结尾限定/纠偏完整句并附显式 `[...bytes X..Y omitted from <inputId>...]` 省略标记 |
| 4. `Live Working Set` | `<= 750` | 快衰减（旧工具输出归零）：只读重算 SQLite 实时状态（子任务、Review Gate、Wakeup Edge、WakeGate、待审批、Worktree）、优先探测任务实际隔离 Worktree 目录的 50ms 只读 `git --no-optional-locks status`、以及**严格只读 Bus Peek**（`HookCheck(peek=true)` / `PeekUnreadMessages` / `PullNews(Peek=true)`，**零游标推进**） |
| 5. `Recent Outcomes & Evidence Gaps` | `<= 550` | Medium decay: recent deliveries and assistant conclusions, compact Hebi8 node index, `[UNVERIFIED GAP]` unverified candidate gaps, and `h8o hebi8 expand` / `h8o context decisions` / `h8o context inputs` / `h8c` addressing pointers |
| 6. `Entrypoints & Conditions` | `<= 400` | 按角色过滤的高风险边界与入口提示（预算吃紧时最先收缩） |
| **任务视图小计** | **`<= 3,200`** | 硬上限（按 Sec6→Sec4→Sec5→Sec2→Sec1→Sec3 顺序兜底裁剪，最后保护人类原话） |
| **可选 `h8s` 主体快照** | **`<= 1,800`**（Interactive/Hebi8）<br>**`<= 550`**（Worker） | Injected only when the target adapter does not have a native SessionStart `h8s` hook enabled (for `agy`, checked via `~/.gemini/config/config.json` `plugins["hebi8-spine"]` and `~/.gemini/config/plugins/hebi8-spine/hooks.json` in addition to legacy settings) and the prompt does not already contain `<spine_context`; local warm snapshot preferred, CLI fallback strictly `< 15ms` fail-open; XML trim preserves closing `</spine_context>` |
| **总计硬上限** | **`<= 5,000`** | 全场景永不突破 |

### 5.2 新实例路径共享同一底座

1. **Hebi8 折叠换代**：`buildHebi8FoldOpeningForAttemptWithBudget` 直接调用 `AssembleWorkingView` 产出 `<hebi8_fold_opening>`，并将前置 `<hebi8_participated_inbox>` 一并纳入 `<= 5,000` units 整体预算（仅在驱动实际观测到 Prompt 输出/终态后按实际展示条目 ACK，排除预热 `acp.usage`）；前导 `/` 斜杠命令自动跳过且保留待投递折叠开场给下一条真实消息，显式 `/reset`（`fork_new_session`）则清空待投递折叠开场并推进 `delta_floor_attempt_no` / `delta_floor_event_seq`；`POST /api/hebi8/fold` 确定性写入 `linkedTaskIds` / `linkedDeliveryIds` / `humanInputIds` / `decisionIds`。
2. **Cross-adapter / new-session handoff & same-adapter decision delta**: `buildCrossAdapterDeltaBlockWithMeta` calls `AssembleWorkingView` when opening a fresh underlying ACP session (honoring the `/reset` delta floor); when reusing an existing live session, it independently tracks `last_synced_decision_seq` (advancing only on turns where decisions are actually presented, skipping `/` slash commands), reserves dedicated budget for `<active_decisions>` (emitting explicit `status="empty"` when all decisions are released), and attaches `fallbackFreshPrompt` within the `<= 5,000`-unit total budget for Runner `LoadSession -> NewSession` cold fallback.
3. **Uninitialized session recovery**: On a follow-up turn without a provider session ID, when post-floor execution, delivery, or decision history exists, Hub prepends `<session_recovery_opening task_id="..." reason="uninitialized_session_recovery" view="working_view_v1">` within the `<= 5,000`-unit total budget including leading decorations and trailing `<turn_presence>` (skipped when cross-adapter or Hebi8 opening is already present, on explicit reset, prepare-only failure history, or slash commands).
4. **Session-Stable `SystemPromptAppend` & Trailing `<turn_presence>`**: `SystemPromptAppend` carries only session-stable contract sections (workspace identity, delegation/role framing, Session Bus overview, project instructions, and child `<group_shared_context>`), omitting per-attempt `Turn Presence` switches, per-turn voice guidance, and `attempt=<id>` suffixes so warm session prefixes stay cache-stable across turns. Per-turn presence mode, voice spoken directives, and the compact interactive UI surface cue are placed in the trailing `<turn_presence mode="...">...</turn_presence>` recency slot at the end of `Prompt` (and `FallbackFreshPrompt`), budgeted inside `WorkingViewMaxTotalUnits <= 5,000` and classified as untrusted `system_delta` by `SplitContextInputParts`.

### 5.3 Session-Group Shared Context Projection (`<group_shared_context>`)

To prevent delegated children (`researcher`, `worker`, `reviewer`, `arbiter`) from drifting away from the parent task's intent or triggering complexity ratchets, Hub deterministically projects a strictly read-only `<group_shared_context parent_task_id="...">...</group_shared_context>` block (`<= 800` context units via `EstimateContextUnits`) onto every child attempt's `SystemPromptAppend`, leaving `task_context_inputs` and the `<= 5,000`-unit `df.Prompt` Working View budget untouched:

1. **Parent Motivation & Human Verbatim**: Parent's active `context.goal` (or cleaned `parentTask.Goal`) plus newest verified `trusted=true` human slices from `ListTaskVerifiedHumanSlices` (honoring parent's `delta_floor_attempt_no`, polarity-safe trimmed, zero machine receipts).
2. **Confirmed Active Boundaries**: Parent's `confirmed_human` `ActiveDecisions` from `GetTaskContextDecisionsAfterResetFloor` (`candidate_unverified` proposals are never projected).
3. **Assigned Slice Bounds**: The child's active `ReviewGate` slice contract (`allowedFiles` and immutable `closedDecisions`) when present, keeping scope boundaries aligned across Worker, Reviewer, and Arbiter without a separate shared message board.

Role-specific perspective guidance is appended alongside `Delegated Child Context` for `researcher` (read-only probes + Session Bus reporting), `worker` (contract-anchored execution + `<review_dispute>` short-circuit), `reviewer` (immutable `ClosedDecisions` + net simplification), and `arbiter` (1-shot independent read-only adjudication).

---

## 6. HTTP API 与 CLI 契约

不改变内置 10 个子会话/Bus MCP 工具数量；上下文连续性通过以下 Hub REST API 与 `h8o` CLI 暴露：

- `GET /api/tasks/{taskId}/context/decisions`：读取任务分层状态、`activeDecisions`、`unverifiedGaps`、`supersededIds` 与追加 `history`。
- `POST /api/tasks/{taskId}/context/decisions`：记录一条 `context.decision`（Hub 侧权威校验）。
- `GET /api/tasks/{taskId}/context/inputs?limit=50`：查看带来源、分片字节偏移与 `sha256` 的输入列表。
- `GET /api/tasks/{taskId}/context/working-view?adapter=...`：按只读方式预览当前紧致工作视图与各段 unit 统计。
- `GET/POST /api/hebi8/decisions`：查看或记录 Hebi8 主会话的上下文决策。
- `POST /api/runner/delegate/context-decision`：运行中 Agent 通过 Runner 鉴权提交决策提案（`ExplicitHumanAction = false`，无已校验人类原话引用时强制 `candidate_unverified`）。
- `GET/POST /api/tasks/{taskId}/context/goals`：顶层会话多目标链（`GoalTrailView`）只读查询与人类显式流转（`start` / `park` / `resume` / `finish` / `pivot`），底层持久化为 `context.goal` 事件按 `seq` 回放；同一事务至多 1 个 `active` 目标（无则省略 `activeGoalId`），无显式目标事件时回退为创建会话时的初始任务目标。`AssembleWorkingView` 仅将当前 `active` 目标注入 Section 1（严格受既有 `300` units 上限与 `<= 5,000` units 总预算约束），折叠换代不会自动把活跃目标标为完成。
- `POST /api/tasks/{taskId}/reactions`：对话消息与 `busReply` 气泡双向轻量表态（`👍` / `👀` / `❌`），按 `actionId` 幂等去重，向当前会话 `busd` 邮箱投递 `no_wake: true` 结构化反馈并写入 `bus.reaction` 时间线事件（零追问、零自动审批、零决策确认）；Agent 通过 `bus_say(to="user", reply_to=<feedback_msg_id>)` 回复单个表态 emoji 时由 Hub 反向关联回原 `targetId`。
- CLI 命令：`h8o context [decisions|decide|goals|goal|inputs|view] <taskId> ...`、`h8o hebi8 decisions`。
