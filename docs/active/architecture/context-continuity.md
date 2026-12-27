# 上下文连续性架构契约（Context Continuity v1）

本文档定义 `hebi8-Orbit` 跨长对话、多适配器切换与多机委派场景下的最小可行上下文连续性底座。设计坚持「边界清楚、结构最小、真源外置」原则：不引入平行的多表影子项目数据库，不在热路径递归让 LLM 重写祖先摘要，而是以输入归属拆分、角色分层、事件溯源目标链、统一紧致工作视图与真值内联注入遥测协同 `hebi8-spine`（`h8s`）与原片归档（`h8c`）完成零漂移交接。

> **已下线历史组件说明**：`context.decision` 决策账本、`<active_decisions>` 同适配器增量与右侧静态 `GET /api/tasks/{taskId}/context/working-view` 预览路由已全链路下线（保留 `EventContextDecision` 枚举常量及既有 SQLite 表结构/索引以确保旧库非破坏性解码，Outbox 侧安全忽略历史 `context.decision` 子事件）。

## 1. 核心支柱总览

| 支柱 | 核心职责 | 存储与协议真源 |
|---|---|---|
| **1. 可信输入归属与双向混排拆分** | 对每条入站输入在 Hub 侧写入不可伪造来源（`InputProvenanceKind`）并按精确 UTF-8 字节区间 `[startByte, endByte)` + `sha256` 拆分为 `human` 与机器/回执/增量分片 | `task_context_inputs` 表、`ContextInputRecord` / `ContextInputPart` |
| **2. 角色分层与人类接管原子晋升** | Classifies tasks as `hebi8` / `interactive` / `worker` from trusted creation provenance; ordinary sessions rely on native adapter compaction + `hebi8-spine` hooks (global linear rollover is retired), and direct human followup/annotation/config takeover atomically promotes `worker` to `interactive` | `task_continuity_state` 表、`ContinuityTier` |
| **3. 事件溯源目标链（`context.goal`）与 `--propose`** | 顶层会话按 `seq` 回放 `GoalTrailView`（含可选 `pendingProposal`），支持人类及顶层 Agent 中文直更目标，重大歧义或破坏性转向可通过 `--propose` 提交待确认建议；子会话严格 403 禁止 | `events` 表（`kind = 'context.goal'`）、`GET/POST /api/tasks/{taskId}/context/goals`、`POST /api/runner/delegate/context-goal` |
| **4. 统一紧致新实例工作视图（`<= 5,000` units）与真值内联注入遥测** | Deterministic internal assembler shared by **Hebi8 manual Fold**, **cross-adapter/new-session handoff**, and **session recovery** (`<= 3,200` task units across 5 sections + optional `h8s` snapshot `<= 1,800` / `<= 550` units); Runner attaches `ContextInjectionMeta` on `attempt.state_changed` strictly when an injection wrapper is actually dispatched to `drv.Prompt(...)` | `AssembleWorkingView`（内部结构）、`ContextInjectionMeta`（`attempt.state_changed` payload） |

---

## 2. 支柱一：可信输入归属与双向混排拆分

### 2.1 来源归属（`InputProvenanceKind`）

Hub 在 `CreateTask`、`SubmitFollowupAtomic`、`EnqueuePendingInput`、`DispatchAnnotations` 等所有入站写事务中写入服务端推导的 `provenance`（绝不依赖用户可编辑负载或历史 `tasks.created_by == "human"`）：

- 可信人类来源：`human_direct`、`human_annotation`；
- 非人类/机器来源：`agent_delegation`、`child_result`、`bus_wake`、`bus_spawn`、`schedule_trigger`、`review_gate`、`pa_dispatch`、`system`。

非人类来源的输入无论正文内容如何，拆出的全部分片均严格标记 `trusted = false`、`kind != "human"`，永远不会冒充人类原话进入纯净原话槽。

### 2.2 双向混排拆分器（`SplitContextInputParts`）

对可信人类输入，拆分器按以下确定性顺序处理两个方向的混排内容，并为每个分片计算精确 UTF-8 字节区间 `[startByte, endByte)` 与小写 hex `sha256`：

1. **前置/尾随机器增量与人类正文**：识别 `<network_delta>`、`<system_delta>`、`<bus_envelope>`、`<orbit_workspace>`、`<hebi8_participated_inbox>`、`<cross_adapter_delta>`、`<turn_presence>`、`<spine_context>` 等完整 XML 块，以及行首 `[Bus Wake]`、`[System Delta]`、`[Network Delta]`、`[WakeGate ...]`、`[Board @target]` 等前缀；
2. **人类正文 + 尾随回执/引文**：识别 `[Orbit 子会话回传]`、`[子会话汇报]`、`[Delegation Receipt]`、`[Subagent Result]`、`[Orbit Review Gate]`、`[Review Quote]`、`[Lody] This message was sent by another agent` 等结构化尾随块；
3. **结构化审阅批注包（`human_annotation`）**：把模板引导句与代码行号锚点拆为 `annotation_context`（`trusted = false`），仅把用户的 `补充说明:` 与每条 `批注:` 原文标记为 `human`（`trusted = true`）。

---

## 3. 支柱二：角色分层、Worker 原厂压缩信任与原子晋升

### 3.1 初始分层规则

- `hebi8`：`project_id == "_pa"` (retains explicit manual Git-Tree Fold via `POST /api/hebi8/fold` plus over-cache-TTL idle auto-fold once completely idle `>= 60m` with active-session usage `>= 200k` tokens).
- `worker`：所有子会话（`parent_task_id != ""`）、委派任务（`delegated_by_attempt_id != ""`）、Bus 唤醒派生（`bus_spawn`）、定时/事件触发（`schedule_trigger`）、Review Gate（`review_gate`）、PA 非 `_pa` 派发（`pa_dispatch`）或任意非人类创建的任务。
- `interactive`：顶层人类直接创建的任务，或由人类接管晋升后的原 `worker` 任务。

### 3.2 Native Adapter Compaction & Retired Linear Rollover

- **Global Linear Session Rollover retired**: Ordinary `interactive` and `worker` sessions rely on upstream ACP adapter native compaction (`agy`, `claude-agent-acp`, `codex-acp`) paired with `hebi8-spine` (`h8s hook`) `SessionStart` / post-compaction re-injection. Orbit does not run background `:seal`/`:renew` linear rollovers or intercept `/rollover`.
- **Manual controls & Hebi8 post-cache idle auto-fold**: Explicit Git Checkpoints, explicit new-session reset, native `/compact` (including an inline one-click `/compact` trigger inside `.voice-call-bar` when entering real-time Voice Mode at `>= 250k` tokens), and `Hebi8` (`_pa`) manual Git-Tree Fold (`POST /api/hebi8/fold`) remain available. In addition, `StartMaintenance` (`MaybeAutoFoldIdleHebi8`) deterministically folds `Hebi8` when completely idle for `>= 60m` (past the 1-hour prompt KV cache window) with active-session `acp.usage.used >= 200,000` tokens, zero active/non-terminal/`needs_verification` attempts, zero queued inputs, and zero pending approvals.

### 3.3 人类接管原子晋升（`worker → interactive`）

一旦人类向一个 `worker` 任务执行以下任一经验证动作，Hub 在**同一条 `BEGIN IMMEDIATE` 入队写事务**内以 `policy_rev` CAS 将其晋升为 `interactive`（记录 `promoted_from_tier = "worker"`、`promoted_by_input_id`、`promoted_at`，且永不自动降级）：

1. 直接发送包含有效人类分片的追问或插队（`followup` / `queue` / `steer`）；
2. 派发代码/产物审阅批注（`dispatch-annotations`）；
3. 显式切换底层模型、适配器或思考档位（`adapter` / `config.model` / `config.effort`）。

---

## 4. 支柱三：事件溯源目标链（`context.goal`）与 `--propose` 确认

### 4.1 纯事件回放（零新表）

目标链直接复用既有 `events` 表（`kind = "context.goal"`，`visibility = "timeline"`），在 `replayGoalTrailRowsTx` 中按 `seq` 回放为 `GoalTrailView{ goalTrail, activeGoalId?, pendingProposal? }`：

- 支持动作：`start` | `park` | `resume` | `finish` | `pivot` | `dismiss_proposal`；
- **`propose: true`**：仅支持 `start` 与 `pivot`（要求非空 `title`；`pivot` 要求当前存在活跃目标并绑定 `targetGoalId = activeGoalId`），写入 `view.PendingProposal`（含 `id`, `action`, `title`, `targetGoalId?`, `proposedBy`, `updatedAt`）而不改动 `goalTrail` 或 `activeGoalId`；
- **`dismiss_proposal`**：清空 `view.PendingProposal = nil`；
- 任意常规非建议变更（`start` / `pivot` / `park` / `resume` / `finish`）应用状态流转并同步清空 `view.PendingProposal = nil`；
- 若尚无任何常规目标变更事件（含仅有建议或已忽略建议），继续回退展示创建任务时的初始目标 `goal_initial`。

### 4.2 权限边界与 Agent 自主中文更新

- 顶层会话（`parent_task_id == ""`）允许 `ActorHuman` 与 `ActorAgent` 更新 `GoalTrail`；子会话（`parent_task_id != ""`）在 `UpdateTaskGoalTrail` 与 `POST /api/runner/delegate/context-goal` 均返回 `403 ERR_FORBIDDEN`（`GET` 返回 `400`）。
- 顶层 `SystemPromptAppend`（绝不注入委派子会话）指导 Agent 在阶段目标自然推进或明确转向时直接以简洁中文执行 `h8o context goal --action <start|pivot|park|resume|finish> --title "..."`，仅在存在明显歧义或将丢弃未完成工作的破坏性转向时附加 `--propose` 请人类在右侧面板确认或忽略。

---

## 5. 支柱四：统一紧致新实例工作视图（`<= 5,000` units）与真值内联注入遥测

### 5.1 统一计量与硬预算（`1 unit = ceil(UTF-8 bytes / 3)`）

所有新实例开启路径共享内部 `AssembleWorkingView` 拼装器（不再暴露公共 `/context/working-view` 静态预览路由），并执行硬上限预算（已将原决策账本释放的 400 units 全额划归纯净人类原话）：

| 分段 | 上限（units） | 衰减速度 / 真源策略 |
|---|---:|---|
| 1. `Current Focus & Immediate Why` | `<= 300` | 慢衰减：当前活跃 `context.goal` 或清洗后的任务目标/用户提示 |
| 2. `Pure Human Verbatim` | `<= 1,100` | 中速衰减：仅从 `task_context_inputs` 读取已派发的 `trusted=true` 人类分片（严格排除未消费队列项）；按新→旧装包、按时间正序渲染 `[inputId]`；零机器回执；超长单条优先保留结尾限定/纠偏完整句并附显式 `[...bytes X..Y omitted from <inputId>...]` 省略标记 |
| 3. `Live Working Set` | `<= 750` | 快衰减（旧工具输出归零）：只读重算 SQLite 实时状态（子任务、Review Gate、Wakeup Edge、WakeGate、待审批、Worktree）、优先探测任务实际隔离 Worktree 目录的 50ms 只读 `git --no-optional-locks status`、以及**严格只读 Bus Peek**（`HookCheck(peek=true)` / `PeekUnreadMessages` / `PullNews(Peek=true)`，**零游标推进**） |
| 4. `Recent Outcomes` | `<= 550` | Medium decay: recent deliveries and assistant conclusions, compact Hebi8 node index, and `h8o hebi8 expand` / `h8o context inputs` / `h8c` addressing pointers |
| 5. `Entrypoints & Conditions` | `<= 400` | 按角色过滤的高风险边界与入口提示（预算吃紧时最先收缩） |
| **任务视图小计** | **`<= 3,200`** | 硬上限（按 Sec5→Sec3→Sec4→Sec1→Sec2 顺序兜底裁剪，最后保护人类原话） |
| **可选 `h8s` 主体快照** | **`<= 1,800`**（Interactive/Hebi8）<br>**`<= 550`**（Worker） | Injected only when the target adapter does not have a native SessionStart `h8s` hook enabled (for `agy`, checked via `~/.gemini/config/config.json` `plugins["hebi8-spine"]` and `~/.gemini/config/plugins/hebi8-spine/hooks.json` in addition to legacy settings) and the prompt does not already contain `<spine_context`; local warm snapshot preferred, CLI fallback strictly `< 15ms` fail-open; XML trim preserves closing `</spine_context>` |
| **总计硬上限** | **`<= 5,000`** | 全场景永不突破 |

### 5.2 新实例路径共享同一底座与真值注入遥测

1. **Hebi8 折叠换代**：`buildHebi8FoldOpeningForAttemptWithBudget` 直接调用 `AssembleWorkingView` 产出 `<hebi8_fold_opening>`，并将前置 `<hebi8_participated_inbox>` 一并纳入 `<= 5,000` units 整体预算（仅在驱动实际观测到 Prompt 输出/终态后按实际展示条目 ACK，排除预热 `acp.usage`）；前导 `/` 斜杠命令自动跳过且保留待投递折叠开场给下一条真实消息，显式 `/reset`（`fork_new_session`）则清空待投递折叠开场并推进 `delta_floor_attempt_no` / `delta_floor_event_seq`；`POST /api/hebi8/fold` 确定性写入 `linkedTaskIds` / `linkedDeliveryIds` / `humanInputIds`（`decisionIds` 留空，历史节点 JSON 保持兼容可读）。
2. **Cross-adapter / new-session handoff & cold fallback**: `buildCrossAdapterDeltaPrompt` calls `AssembleWorkingView` when opening a fresh underlying ACP session (honoring the `/reset` delta floor, keeping explicit user `@` `<referenced_conversations>` intact outside the `<= 5,000`-unit machine continuity envelope, and syncing `hebi8_inbox_ack_json` strictly to retained `<hebi8_participated_inbox>` items); when reusing an existing live session, Hub attaches `fallbackFreshPrompt` (`<session_recovery_opening reason="resume_fallback">`) within the `<= 5,000`-unit total budget for Runner `LoadSession -> NewSession` cold fallback, without sending redundant incremental overlays on warm resumes.
3. **Uninitialized session recovery**: On a follow-up turn without a provider session ID, when post-floor prior turn history exists, Hub prepends `<session_recovery_opening task_id="..." reason="uninitialized_session_recovery" view="working_view_v1">` within the `<= 5,000`-unit total budget including leading decorations and trailing `<turn_presence>` (skipped when cross-adapter or Hebi8 opening is already present, on explicit reset, prepare-only failure history, or slash commands).
4. **Runner Ground-Truth `ContextInjectionMeta` Telemetry**: Only after all pre-send checks (driver lookup, worktree snapshot, lease/cancel gate) pass and right before `drv.Prompt(...)` is invoked, Runner enters `running` and inspects the exact final `promptText` dispatched to `drv.Prompt(...)`. Strictly when `<hebi8_fold_opening>`, `<cross_adapter_delta>`, or `<session_recovery_opening>` is actually present (so warm resumes that never fell back to `FallbackFreshPrompt` and pre-send failures emit nothing), Runner attaches `contextInjection: { kind, reason?, targetAdapter?, units, content }` (inner content trimmed without outer XML tags, UTF-8 safely capped at `<= 16,384` bytes, `units = ceil(bytes/3)`). Primary timeline loads retain historical `attempt.state_changed` events carrying `contextInjection` past the 500-event page cap alongside pinned rollover/receipt events. The Web timeline renders a quiet collapsible single-line `ContextInjectionRail` at the top of the turn whenever present and zero DOM nodes when absent.
5. **Session-Stable `SystemPromptAppend` & Trailing `<turn_presence>`**: `SystemPromptAppend` carries only session-stable contract sections (workspace identity, delegation/role framing, top-level GoalTrail guidance, Session Bus overview, project instructions, and child `<group_shared_context>`), omitting per-attempt `Turn Presence` switches, per-turn voice guidance, and `attempt=<id>` suffixes so warm session prefixes stay cache-stable across turns. Per-turn presence mode, voice spoken directives, and the compact interactive UI surface cue are placed in the trailing `<turn_presence mode="...">...</turn_presence>` recency slot at the end of `Prompt` (and `FallbackFreshPrompt`), budgeted inside `WorkingViewMaxTotalUnits <= 5,000` and classified as untrusted `system_delta` by `SplitContextInputParts`.

### 5.3 Session-Group Shared Context Projection (`<group_shared_context>`)

To prevent delegated children (`researcher`, `worker`, `reviewer`, `arbiter`) from drifting away from the parent task's intent or triggering complexity ratchets, Hub deterministically projects a strictly read-only `<group_shared_context parent_task_id="...">...</group_shared_context>` block (`<= 800` context units via `EstimateContextUnits`) onto every child attempt's `SystemPromptAppend`, leaving `task_context_inputs` and the `<= 5,000`-unit `df.Prompt` Working View budget untouched:

1. **Parent Motivation & Human Verbatim**: Parent's active `context.goal` (or cleaned `parentTask.Goal`) plus newest verified `trusted=true` human slices from `ListTaskVerifiedHumanSlices` (honoring parent's `delta_floor_attempt_no`, polarity-safe trimmed, zero machine receipts).
2. **Assigned Slice Bounds**: The child's active `ReviewGate` slice contract (`allowedFiles` and immutable `closedDecisions`) when present, keeping scope boundaries aligned across Worker, Reviewer, and Arbiter without a separate shared message board.

Role-specific perspective guidance is appended alongside `Delegated Child Context` for `researcher` (read-only probes + Session Bus reporting), `worker` (contract-anchored execution + `<review_dispute>` short-circuit), `reviewer` (immutable `ClosedDecisions` + net simplification), and `arbiter` (1-shot independent read-only adjudication).

---

## 6. HTTP API 与 CLI 契约

Without expanding the 9 built-in child/Bus MCP tools, context continuity is exposed via the following Hub REST APIs and `h8o` CLI commands:

- `GET /api/tasks/{taskId}/context/inputs?limit=50`：查看带来源、分片字节偏移与 `sha256` 的输入列表。
- `GET/POST /api/tasks/{taskId}/context/goals`：顶层会话多目标链（`GoalTrailView`，含 `pendingProposal`）查询与显式流转（`start` / `park` / `resume` / `finish` / `pivot` / `dismiss_proposal`，支持 `propose: true`），底层持久化为 `context.goal` 事件按 `seq` 回放；同一事务至多 1 个 `active` 目标（无则省略 `activeGoalId`），无显式目标事件时回退为创建会话时的初始任务目标。`AssembleWorkingView` 仅将当前 `active` 目标注入 Section 1（严格受既有 `300` units 上限与 `<= 5,000` units 总预算约束），折叠换代不会自动把活跃目标标为完成。
- `POST /api/runner/delegate/context-goal`：顶层运行中 Agent 通过 Runner 本地套接字（`/delegate/context-goal`，支持 MCP `X-Orbit-Delegate-Token` 或按工作树 CWD 唯一匹配的无令牌壳内解析，并拒绝跨任务写入）鉴权直更或 `--propose` 目标链（以 `ActorAgent` 写入并广播 `context.goal`；子会话返回 `403 ERR_FORBIDDEN`；直接 HTTP 路径对 `ActorAgent` 亦强制校验活跃 `X-Orbit-Attempt-Id` 归属目标顶层任务）。
- CLI 命令：`h8o context [goals|goal|inputs] [taskId] ...`（缺省 `taskId` 时自动通过 Runner `/delegate/whoami` 或 `ORBIT_TASK_ID` 解析；`h8o context goal` 支持 `--propose` 及 `dismiss_proposal`，在活跃 Runner 会话内自动经由 `/delegate/context-goal` 代理）。
