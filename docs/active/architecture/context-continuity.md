# 上下文连续性架构契约（Context Continuity v1）

本文档定义 `hebi8-Orbit` 跨长对话、多适配器切换与多机委派场景下的最小可行上下文连续性底座。设计坚持「边界清楚、结构最小、真源外置」原则：不引入平行的多表影子项目数据库，不在热路径递归让 LLM 重写祖先摘要，而是以四根支柱协同 `hebi8-spine`（`h8s`）与原片归档（`h8c`）完成零漂移交接。

## 1. 四根支柱总览

| 支柱 | 核心职责 | 存储与协议真源 |
|---|---|---|
| **1. 可信输入归属与双向混排拆分** | 对每条入站输入在 Hub 侧写入不可伪造来源（`InputProvenanceKind`）并按精确 UTF-8 字节区间 `[startByte, endByte)` + `sha256` 拆分为 `human` 与机器/回执/增量分片 | `task_context_inputs` 表、`ContextInputRecord` / `ContextInputPart` |
| **2. 角色分层与人类接管原子晋升** | 基于 Hub 可信创建来源将任务分为 `hebi8` / `interactive` / `worker`；`worker` 信任原厂压缩（禁无条件回合末自动 `:seal` 与用量骤降冷切换），人类直接追问/批注/切模型时在入队事务内原子晋升为 `interactive` | `task_continuity_state` 表、`ContinuityTier`、`acp.compact_detected` 事件 |
| **3. 最小追加式 `context.decision` 账本** | 在既有 `events` 表内追加记录五类语义决策变更（`set_focus` / `preserve` / `restrict` / `replace` / `release`），由 Hub 强制校验 `confirmed_human` 原话引用与作用域级 `replaces` 净生效集合 | `events` 表（`kind = 'context.decision'` + 部分索引 `idx_events_task_context_decision`） |
| **4. 统一紧致新实例工作视图（`<= 5,000` units）** | 用同一套确定性拼装器服务 **Hebi8 折叠换代**、**Interactive `:renew` 换代** 与 **跨适配器/模型新会话交接**；按「三速衰减」拼装六段任务视图（`<= 3,200` units）与可选 `h8s` 主体快照（`<= 1,800` / `<= 550` units） | `AssembleWorkingView`、`GET /api/tasks/{taskId}/context/working-view` |

---

## 2. 支柱一：可信输入归属与双向混排拆分

### 2.1 来源归属（`InputProvenanceKind`）

Hub 在 `CreateTask`、`SubmitFollowupAtomic`、`EnqueuePendingInput`、`DispatchAnnotations`、`StartRolloverRenew` 等所有入站写事务中写入服务端推导的 `provenance`（绝不依赖用户可编辑负载或历史 `tasks.created_by == "human"`）：

- 可信人类来源：`human_direct`、`human_annotation`；
- 非人类/机器来源：`agent_delegation`、`child_result`、`bus_wake`、`bus_spawn`、`schedule_trigger`、`review_gate`、`pa_dispatch`、`system`。

非人类来源的输入无论正文内容如何，拆出的全部分片均严格标记 `trusted = false`、`kind != "human"`，永远不会冒充人类原话进入纯净原话槽或决策引用校验。

### 2.2 双向混排拆分器（`SplitContextInputParts`）

对可信人类输入，拆分器按以下确定性顺序处理两个方向的混排内容，并为每个分片计算精确 UTF-8 字节区间 `[startByte, endByte)` 与小写 hex `sha256`：

1. **前置机器增量 + 人类正文**：识别 `<network_delta>`、`<system_delta>`、`<bus_envelope>`、`<orbit_workspace>`、`<hebi8_participated_inbox>`、`<cross_adapter_delta>`、`<spine_context>` 等完整 XML 块，以及行首 `[Bus Wake]`、`[System Delta]`、`[Network Delta]`、`[WakeGate ...]`、`[Board @target]` 等前缀；
2. **人类正文 + 尾随回执/引文**：识别 `[Orbit 子会话回传]`、`[子会话汇报]`、`[Delegation Receipt]`、`[Subagent Result]`、`[Orbit Review Gate]`、`[Review Quote]`、`[Lody] This message was sent by another agent` 等结构化尾随块；
3. **结构化审阅批注包（`human_annotation`）**：把模板引导句与代码行号锚点拆为 `annotation_context`（`trusted = false`），仅把用户的 `补充说明:` 与每条 `批注:` 原文标记为 `human`（`trusted = true`）。

---

## 3. 支柱二：角色分层、Worker 原厂压缩信任与原子晋升

### 3.1 初始分层规则

- `hebi8`：`project_id == "_pa"`（采用 Git-Tree 折叠换代，不走线状自动 `:seal`）。
- `worker`：所有子会话（`parent_task_id != ""`）、委派任务（`delegated_by_attempt_id != ""`）、Bus 唤醒派生（`bus_spawn`）、定时/事件触发（`schedule_trigger`）、Review Gate（`review_gate`）、PA 非 `_pa` 派发（`pa_dispatch`）或任意非人类创建的任务。
- `interactive`：顶层人类直接创建的任务，或由人类接管晋升后的原 `worker` 任务。

### 3.2 Worker 策略与原厂压缩观测

- **禁用无条件自动封存**：`maybeTriggerAutoRollover` 仅对 `tier == "interactive"` 生效；`worker` 任务在回合末达到 350K/40% 等用量阈值时**不会**触发后台自动 `:seal`。
- **压缩观测不触发自动冷切换**：按底层运行实例（`peak_usage_session_key`）独立跟踪峰值用量；当 `acp.usage` 在同实例内出现陡降（下降 `> 35%` 且 `> 40,000` tokens）时，`RecordTaskUsageSamplesForContinuity` 仅更新 `degraded_by_native_compact = 1` 并向 `events` 写入一条 `acp.compact_detected` 审计观测事件，**绝不**因此自动触发冷封存或重置底层 ACP 会话，且切换全新会话实例不会误报压缩。
- **手动控制保留**：显式 `/rollover [hint]` 与 Git Checkpoint 在 `interactive` 与 `worker` 上均保持可用。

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
| 5. `Recent Outcomes & Evidence Gaps` | `<= 550` | 中速衰减：近期 Delivery 与助手结论、标明 `[Prior segment summary (unverified note)]` 的前段 `StateCard` 备注、Hebi8 紧凑节点索引、`[UNVERIFIED GAP]` 未确认候选缺口、以及 `h8o hebi8 expand` / `h8o context decisions` / `h8o context inputs` / `h8c` 寻址指针 |
| 6. `Entrypoints & Conditions` | `<= 400` | 按角色过滤的高风险边界与入口提示（预算吃紧时最先收缩） |
| **任务视图小计** | **`<= 3,200`** | 硬上限（按 Sec6→Sec4→Sec5→Sec2→Sec1→Sec3 顺序兜底裁剪，最后保护人类原话） |
| **可选 `h8s` 主体快照** | **`<= 1,800`**（Interactive/Hebi8）<br>**`<= 550`**（Worker） | 仅在目标适配器未配置原生 SessionStart `h8s` Hook 且原 Prompt 不含 `<spine_context` 时注入；本地热快照优先，CLI 兜底严格 `< 15ms` fail-open；XML 裁剪保证闭合 `</spine_context>` 标签完整 |
| **总计硬上限** | **`<= 5,000`** | 全场景永不突破 |

### 5.2 新实例路径共享同一底座

1. **Hebi8 折叠换代**：`buildHebi8FoldOpeningForAttemptWithBudget` 直接调用 `AssembleWorkingView` 产出 `<hebi8_fold_opening>`，并将前置 `<hebi8_participated_inbox>` 一并纳入 `<= 5,000` units 整体预算（仅在驱动实际观测到 Prompt 输出/终态后按实际展示条目 ACK，排除预热 `acp.usage`）；前导 `/` 斜杠命令自动跳过且保留待投递折叠开场给下一条真实消息，显式 `/reset`（`fork_new_session`）则清空待投递折叠开场并推进 `delta_floor_attempt_no` / `delta_floor_event_seq`；`POST /api/hebi8/fold` 确定性写入 `linkedTaskIds` / `linkedDeliveryIds` / `humanInputIds` / `decisionIds`。
2. **Interactive 会话 `:renew` 与兜底**：在 `:renew` 启动与派发时刻按当前 SQLite 决策与**目标适配器**原生 Hook 去重能力**实时重建** `<session_rollover_handoff ... view="working_view_v1">` 与 `<session_rollover_fallback ... view="working_view_v1">`，全程遵守 `delta_floor_attempt_no` / `delta_floor_event_seq`（含空闲期预置决策隔离）且不做裸字符 XML 截断。
3. **跨适配器/模型新会话交接与同适配器决策增量**：`buildCrossAdapterDeltaBlockWithMeta` 在首次开新底层 ACP 会话时调用 `AssembleWorkingView`（严格传递 `/reset` 隔离线）；在复用既有活会话（含同适配器延续）时独立跟踪 `last_synced_decision_seq` 水位（仅在实际展示决策的回合推进，跳过 `/` 斜杠命令与内部 `:seal`）、预留独立预算同步 `<active_decisions>`（全部 `release` 时输出显式 `status="empty"` 标记），同时在可恢复派发帧上附带含前置装饰块总预算 `<= 5,000` units 的 `fallbackFreshPrompt` 以兜底 Runner `LoadSession -> NewSession` 冷回退。
4. **未初始化的会话**　在没有 provider ID 的后续普通回合，仅当隔离线后已有执行、交付、决策或有效封卷时，才直接在用户消息前加入工作视图。有封卷时使用 `session_rollover_fallback`，否则使用 `session_recovery_opening` 并标记 `reason="uninitialized_session_recovery"`。完整开场含前置装饰合计不超过 5,000 units。已有跨适配器工作视图或 Hebi8 开场时不重复添加。显式重置、仅准备失败的历史和斜杠命令均不触发此开场。

### 5.3 Session-Group Shared Context Projection (`<group_shared_context>` & Pinned Board Briefs)

To prevent delegated children (`researcher`, `worker`, `reviewer`, `arbiter`) from drifting away from the parent task's intent or triggering complexity ratchets, Hub deterministically projects a strictly read-only `<group_shared_context parent_task_id="...">...</group_shared_context>` block (`<= 800` context units via `EstimateContextUnits`) onto every child attempt's `SystemPromptAppend` (non-internal-rollover attempts), leaving `task_context_inputs` and the `<= 5,000`-unit `df.Prompt` Working View budget untouched:

1. **Parent Motivation & Human Verbatim** (~260–280 units): Parent's active `context.goal` (or cleaned `parentTask.Goal`) plus newest verified `trusted=true` human slices from `ListTaskVerifiedHumanSlices` (honoring parent's `delta_floor_attempt_no`, polarity-safe trimmed, zero machine receipts).
2. **Confirmed Active Boundaries** (~210–220 units): Parent's `confirmed_human` `ActiveDecisions` from `GetTaskContextDecisionsAfterResetFloor` (`candidate_unverified` proposals are never projected).
3. **Pinned Group Brief & Verified Research Facts** (~290–300 units): Chronological `board_messages` marked `pinned = 1` (`ListPinnedBoardMessages`, latest 8, packed newest-first with polarity-safe trimming). Pinned briefs are posted via `orbit_board_post(..., pinned=true)`, `POST /api/tasks/{taskId}/board/messages` (`pinned: true`), or `h8o child board post --pinned`.

Role-specific perspective guidance is appended alongside `Delegated Child Context` for `researcher` (read-only probes + pinned facts), `worker` (contract-anchored execution + `<review_dispute>` short-circuit), `reviewer` (immutable `ClosedDecisions` + net simplification), and `arbiter` (1-shot independent read-only adjudication).

---

## 6. HTTP API 与 CLI 契约

不改变内置 12 个子会话/Bus MCP 工具数量；上下文连续性通过以下 Hub REST API 与 `h8o` CLI 暴露：

- `GET /api/tasks/{taskId}/context/decisions`：读取任务分层状态、`activeDecisions`、`unverifiedGaps`、`supersededIds` 与追加 `history`。
- `POST /api/tasks/{taskId}/context/decisions`：记录一条 `context.decision`（Hub 侧权威校验）。
- `GET /api/tasks/{taskId}/context/inputs?limit=50`：查看带来源、分片字节偏移与 `sha256` 的输入列表。
- `GET /api/tasks/{taskId}/context/working-view?adapter=...`：按只读方式预览当前紧致工作视图与各段 unit 统计。
- `GET/POST /api/hebi8/decisions`：查看或记录 Hebi8 主会话的上下文决策。
- `POST /api/runner/delegate/context-decision`：运行中 Agent 通过 Runner 鉴权提交决策提案（`ExplicitHumanAction = false`，无已校验人类原话引用时强制 `candidate_unverified`）。
- `GET/POST /api/tasks/{taskId}/context/goals`：顶层会话多目标链（`GoalTrailView`）只读查询与人类显式流转（`start` / `park` / `resume` / `finish` / `pivot`），底层持久化为 `context.goal` 事件按 `seq` 回放；同一事务至多 1 个 `active` 目标（无则省略 `activeGoalId`），无显式目标事件时回退为创建会话时的初始任务目标。`AssembleWorkingView` 仅将当前 `active` 目标注入 Section 1（严格受既有 `300` units 上限与 `<= 5,000` units 总预算约束），折叠换代不会自动把活跃目标标为完成。
- `POST /api/tasks/{taskId}/reactions`：对话消息与 `busReply` 气泡双向轻量表态（`👍` / `👀` / `❌`），按 `actionId` 幂等去重，向当前会话 `busd` 邮箱投递 `no_wake: true` 结构化反馈并写入 `bus.reaction` 时间线事件（零追问、零自动审批、零决策确认）；Agent 通过 `bus_say(to="user", reply_to=<feedback_msg_id>)` 回复单个表态 emoji 时由 Hub 反向关联回原 `targetId`。
- CLI 命令：`h8o context [decisions|decide|goals|goal|inputs|view] <taskId> ...`、`h8o hebi8 decisions`。
