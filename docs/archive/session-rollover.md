> **Archived**: Global Linear Session Rollover (`:seal`/`:renew`, `/rollover`, `GET/PUT /api/v1/settings/rollover`, and `SettingsSessionSection`) has been retired. Upstream ACP adapters (`agy`, `claude-agent-acp`, `codex-acp`) perform native context compaction and `hebi8-spine` (`h8s hook`) re-injects `<spine_context>` across compaction boundaries, while **Hebi8 (`_pa`)** retains explicit manual Git-Tree Fold (`POST /api/hebi8/fold`). Only minimal read-only historical SQLite/event compatibility remains (ignoring legacy `task_rollover_state` rows, hiding historical `rollover_seal`/`rollover_renew` internal attempts from visible turns while preserving token totals, and correlating historical `session.rollover` `status === "done"` events).

# 线状会话节点切换（Linear Session Rollover）架构契约

本文档记录 `hebi8-Orbit` 普通主会话与子会话（不含已采用 Git-Tree 折叠模型的 Hebi8/PA 及 `ssh_deploy`）的底层 ACP 多会话无缝衔接机制。关于角色分层（`hebi8` / `interactive` / `worker`）、Worker 原厂压缩信任、人类接管原子晋升以及 `<= 5,000` units 统一新实例工作视图，详见 [context-continuity.md](../active/architecture/context-continuity.md)。

## 1. 核心目标

在不依赖单一 ACP 适配器原生 `/compact` 稳定性的前提下，把多个底层 ACP 会话按线性代际（generation `1 → 2 → …`）抽象到同一条 Orbit Session（Task）时间线上：

- 对用户而言仍是一条连续对话，历史回合正文永久保留；
- 保留原生 `/compact` 对照（其中 `agy` 裸 `/compact` 自动附加保留重点指令，并在零正文输出时写出可见的 `acp.compact_done` 反馈）；
- 底层通过 **形态 B 懒切换（Form B Lazy Switch）** 完成 `:seal`（封存交接）与 `:renew`（新节点承接），所有内部 `:seal`/`:renew` 回合对正文流、未读蓝点、Inbox、子任务列表及父会话唤醒完全隐藏，时间线只展示一条低刺激的 `session.rollover` 分隔行。

覆盖范围的首尾序号取当前任务在上一次已提交的换代或显式重置之后、封存开始之前实际写入的最小与最大事件序号。其他任务在同一工作区交错写入的事件不计入范围，空区间不关联旧目标。

## 2. 阈值与配置契约

全局配置通过 SQLite 持久化，并由 `GET/PUT /api/v1/settings/rollover`（单写事务原子读-合并-校验-写）管理，对应协议 DTO `SessionRolloverConfig`：

| 字段 | 默认值 | 校验边界 | 说明 |
|---|---|---|---|
| `enabled` | `true` | `bool` | 是否启用回合末主动自动切换 |
| `minTokens` | `300000` | `[0, 5000000]` | 中/大上下文窗口的下限（`0` 表示不设下限） |
| `maxTokens` | `350000` | `[minTokens, 5000000]` | 绝对上下文上限（窗口大小未知时亦作为兜底阈值） |
| `windowRatio` | `0.40` | `[0.05, 0.95]` | 上下文窗口占比目标 |
| `maxWindowRatio` | `0.75` | `[windowRatio, 0.98]` | 小窗口上限保护，避免 200K 窗口永远无法触达下限 |
| `minDeltaTokens` | `80000` | `[0, 5000000]` | 距上次切换的最小净增量防抖 |

有效阈值公式：
- 已知 `size > 0`：`threshold = min(clamp(floor(size * windowRatio), minTokens, maxTokens), floor(size * maxWindowRatio))`
- 未知 `size == 0` 且 `used > 0`：退回 `maxTokens`（若 `maxTokens == 0` 则不触发自动切换）
- 满足 `used >= threshold` 且 `(used - lastRolloverUsedTokens) >= minDeltaTokens` 时触发自动封存。

## 3. 状态机与硬不变量

per-task 状态表 `task_rollover_state` 维护 `generation`、`active_run_id`、`active_phase`、`active_attempt_id`、`pending_switch_json`、`pending_settlement_json`、`degraded_by_native_compact`、`cancel_intent_kind` / `cancel_steer_input_id` 与 token 峰值/基线：

1. **手动 `/rollover [hint]`**：在 Hub `handleFollowupTask` 本地拦截，不作为普通消息发给 Agent；PA/Hebi8 与 `ssh_deploy` 明确拒绝（且前端菜单隐藏 `/rollover`）。
2. **角色分层、Warm `:seal` 与冷降级（Cold Fallback）**：
   - **角色分层与自动封存门控**：回合末主动自动封存（`maybeTriggerAutoRollover`）对普通会话仅在 `tier == "interactive"`（包括经人类追问/审阅批注/切模型原子晋升的原 Worker）生效；`worker` 会话默认信任原厂压缩，不触发无条件自动 `:seal`（显式 `/rollover [hint]` 仍保持可用）。对 `Hebi8`（`_pa` 主会话），当 `cfg.Enabled` 且回合正常结束、队列排空、无未决审批且非 `/` 斜杠命令时，若上下文用量 `used >= 200,000` 或自上次折叠以来已完成轮数 `>= 24`，自动调用既有确定性 `Hebi8` Fold 完成封段换代；
   - 仅当存在有效 `providerSessionId` 且 `!degraded_by_native_compact` 时执行隐藏 `rollover_seal`（非 `agy` 适配器携带 `TemporaryThoughtLevel: "low"`；`agy` 适配器保留当前思考档位而不写 `TemporaryThoughtLevel`，避免因 `SetConfigOption("thought_level", "low")` 切换底层 Gemini 模型 ID 导致前缀 KV Cache 归零；全新 `:renew` 会话仍沿用 `TemporaryThoughtLevel: "low"`；Runner 严格要求复用原 `providerSessionId`，不可恢复时绝不新建空会话冒充 warm seal）；
   - Warm `:seal` 在创建 Attempt 的同一事务中读取 `tasks.latest_delivery_id`。复用工作树时仍记录该机器与目录最近验证的 `base_sha`，检出优先采用冻结交付的 `headSha`。未交付的本地提交只在同仓、同 Git 公共目录、同会话或显式续用工作树且 `HEAD` 为基线后代时接受。已有交付继续核对冻结树，内容漂移时保留原目录，另建干净工作树。
   - 按底层运行实例（`peak_usage_session_key`）跟踪峰值用量；同实例内 `acp.usage` 按 outbox 顺序逐条检查陡降（>35% 且 >40K）或收到显式 `/compact` 时标记 `degraded_by_native_compact = true` 并写入 `acp.compact_detected` 观测事件；**用量骤降仅作为观测遥测，绝不自动触发冷封存或重置底层会话**。仅当后续发生显式 `/rollover` 或 Interactive 会话触及回合末硬阈值时，才走单事务原子提交的冷工作视图交接；
   - `:renew` 交接包（`<session_rollover_handoff ... view="working_view_v1">`）与兜底头（`<session_rollover_fallback ... view="working_view_v1">`）均在 `:renew` 启动/派发时刻按实时 SQLite 决策、`/reset` 隔离线与**目标适配器**原生 Hook 去重能力**实时重建**（`<= 3,200` 任务 units + 可选 `h8s` 主体快照，总计 `<= 5,000` units，绝不做裸字符 XML 截断），并将前段 `StateCard` 备注单独隔离在第 5 段；
   - 若封存期间已有排队消息，提交 `sealed` 时同事务设置 `pending_queue_drain = 1`，避免 Hub 重启导致队列滞留。
3. **自动封存抢占与原子结算**：
   - 用户在自动 `:seal` 期间发送新消息时，原子取消该自动 `:seal`（记录静默 `interrupted`）并立即处理用户消息；已取消/清空的 `runId` 严禁被派发失败回调复活为 `sealed`；
   - 终态落库时与清理 `tasks.active_attempt_id` 在同一 `BEGIN IMMEDIATE` 事务中写入 `pending_settlement_json`，并由 CAS 守卫防止孤儿恢复或并发追问抢跑。
4. **Form B 懒 `:renew` 与工作树延续**：
   - 下条正常追问或批注进入写事务时若检测到 `pending_switch_json` 非空，强制进入 `:renew` 路径，绝不绕过切换直接跑在旧 `gen1`；
   - `:renew` 以 `ForceNewProviderSession: true` + `ReuseWorktree: true` 在同一校验过的 worktree/CWD（保留已验证的原始 `base_sha`，即便源分支推进或工作区有未提交修改也不误报 `ERR_WORKTREE_DIRTY` / `ERR_WORKTREE_SHA_MISMATCH`）开启全新 ACP 会话并注入交接上下文；跨机路由则不复用旧机绝对路径，按目标机 anchor 重建；
   - 内部 `:seal`/`:renew` 遇权限请求时直接中止走兜底，不创建审批卡/Inbox 项；若用户在 `:renew` 期间显式点击 `Stop`，持久化取消意图优先于迟到的 `succeeded` 帧，保留队列不误发暂存消息；
   - `:renew` 失败后清除 `pending_switch_json`，代次保持不变，暂存用户消息携带兜底交接摘要重新派发。隐藏的 `:renew` 记录保留候选卡片、节点摘要、覆盖到的回合和用户提示。若这次派发也在 `preparing` 失败，未绑定 provider 的会话仍可沿用已绑定的工作树。下条正常消息按未推进的会话同步位置找到交接记录，结合最新决策重建开场。绑定 provider 后恢复普通续聊。
5. **时间线持久分隔线、节点详情与上下文圆环同步**：
   - `session.rollover` 事件按 `visibility = "timeline"` 持久化，`TaskTimelineResponse.RolloverRuns`、`SessionRolloverSpineItem` 与 `SessionRolloverEventPayload` 同步携带可选 `title`、去重 `<= 6` 个 `tags` 及 `summary`（旧记录回退 `oneLiner`），前端 `RolloverDivider` 按 `runId` 去重、隐藏静默取消的自动尝试并支持展开查看节点详情。
   - Hebi8 主线 `FoldExcessLevels` 对 `L0 -> L1` 自动晋升实施按 Hub 本地自然日最多 **1** 次节流（重启后从已落盘 `L1` 节点 `createdAt` 恢复判定，已达当日配额时跳过 `level == 0` 留待次日重算，不阻塞手动新建 `L0`、`HEAD -> 0`、高层 `L1 -> L2` 折叠或节点展开）；历史节点文件永不原地改写，生成与读取两端均裁剪 `tags <= 6`。
   - 前端在 `POST /api/hebi8/fold` 成功及 `session.rollover` `:renew` 完成（`status === "done"`）同一帧清空当前代际 `contextUsage`（新实例未采样前显示 `14px` 空环 + `—`，不回填旧代际数据也不切回额度态；旧代际迟到 `acp.usage`、仅 `:seal` 阶段或失败/中断切换均不清空当前代际占用）。
