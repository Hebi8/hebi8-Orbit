# Personal ADE · v0.3.7 之后的三波路线与管道工作台

**状态**　实施规格，基线为 v0.3.7（现行执行优先级受 [../../../FOCUS.md](../../../FOCUS.md) **Local-first** 总纲约束：优先打磨本机交互与零配置拉取如 GitHub ETag 轮询，通用公网入站 Webhook 重基建暂缓）。本文的 Wave 指 ADE 交付顺序。[会话总线 §6.4](../architecture/session-bus-daemon.md) 中同名的三波编排能力已经存在。下文将现有接口标为「现有」，将需要实施的行为标为「新增」或「改动」。只有 Wave 2 切换导航时才覆盖 [v4](subsession-ux-v4-spec.md) 的四项约定。其余交互沿用 v4，外观与预览遵循 [A1](ade-a1-visual-and-preview-spec.md)。

| 交付 | 用户能完成的操作 | 实施入口 |
| --- | --- | --- |
| Wave 1 | 跨根浏览、引用原片、找回交付、看懂离线补传 | [既有页面](#wave-1)、[Runner 采样](#runner) |
| Wave 2 | 在同一页配置唤醒，核对实际入站、等待与熔断 | [导航](#nav)、[管道工作台](#page)、[协议](#api) |
| Wave 3 | 控制连续性与协作节奏，处理租约过期、合并回执、同步跨端已读 | [3A](#wave-3a)、[3B](#wave-3b)、[3C](#wave-3c) |

## 1. 基线与执行顺序

v0.3.7 已收口工作区启动快照、停滞 WebSocket 恢复、鉴权 `sha256` blob 缓存、macOS `.app` 协同更新与公证票据 stapling、独立 `pure_hub` 的 `HubHostRow` 管理。后续沿用启动、重连、媒体、更新和主控身份逻辑。纯 Hub 无本机 Runner 也可以管理管道。

<a id="wave-1"></a>
### Wave 1 · 既有页面摩擦与技术债

#### 1.1 TrymenT 按视口比例缩放

`web/src/index.css` 的 `.tryment-stage` 现用 `width: min(82vh, 600px)`、`right: -180px`。2K/4K/5K 大窗口很快触及 600px 上限，小窗口缩小时外裁比例又超过 30%。按 CSS 视口计算，Retina 缩放后不再乘设备像素比。替换桌面尺寸和偏移，保留原有纵向居中、遮罩与阶段透明度。

```css
.tryment-stage {
  --tryment-size: clamp(500px, min(80vh, 52vw), 1040px);
  width: var(--tryment-size);
  right: calc(var(--tryment-size) * -0.30);
}
@media (max-width: 767px) {
  .tryment-stage { width: min(110vw, 82vh); right: -48vw; }
}
```

`TrymentClock.tsx` 保持 `viewBox="0 0 600 600"`、中心 (300,300)、日期独立排版、无交互、隐藏停摆。桌面 30% 指 SVG 方框越出舞台右边的宽度。验收 768×720、1440×900、2560×1440 分别为 500/−150、720/−216、1040/−312 px，4K、5K 和超宽窗口仍受上限约束。以 375px 和 767px 复核原移动裁切、日期离右边 16px、休眠静止。

#### 1.2 目录选择器内授权与跳根

现有 `DirBrowseModal.tsx` 内的 `CodexDirBrowser` 把 `ERR_PATH_OUTSIDE_ROOT` 转成纯文本，修改入口在 `SettingsMachinesSection.tsx`。当 `allowedRoots=["~","/data"]` 时默认到 home，上级 `/home` 越界，服务端不返 `parentPath`，仅靠 ↑ 无法到达另一棵树。

1. 设备行下、唯一可编辑面包屑上增加根切换条。按配置顺序去重，home 用 `~`，其余用绝对路径，溢出水平滚动。空配置表示隐式 `~`。显式仅允许 `/data` 时不凭空加入已授权 home。多根才显示，当前项以路径分段最长匹配标记。点根调用原 `loadDir(mid, root)`，成功清空选中、滚动回顶。↑/Backspace 仍只认响应的 `parentPath`。
2. 手输 Enter、确认时校验、显式初始路径加载都保留失败的 `machineId + rawPath + code`。仅越界时在路径下显示 **允许访问 `<candidateRoot>` 并继续**，注明将写入该设备白名单。候选取本次请求目录本身，按目标平台清理分隔符和点段，`~` 与相对路径基于该机 `homePath` 展开。不猜父目录，不自动扩大到磁盘根。无法确定绝对路径时先让用户改路径。目录不存在、非目录、操作系统拒绝、离线各走现有错误。
3. 单击后锁定该操作，读最新机器配置。现有 `PATCH /api/machines/{machineId}` 会**替换整组**，故只提交 `{allowedRoots: [...原有效根, candidateRoot]}`，规范化去重，原空配置先保留 `~`。例如输入 `/data/repos/demo` 只加这一项。用返回机器列表刷新机器与 bootstrap 缓存，立即用原路径重试一次 `api.listMachineDirs`（`GET /api/machines/{machineId}/dirs`）。成功停在该目录等用户确认，不代选项目。
4. 保留 `reqSeqRef`、`validateSeqRef` 与机器校验，切机、改路径、关闭后旧响应不能改选中或重试到新机器。PATCH 失败保留输入。若写入成功仍越界，显示该机本地限制并给机器设置入口，不循环追加。`Runner.effectiveBrowseRoots` 优先使用本地 `AllowedBrowseRoots`，最终解析与符号链接校验仍由 `gitops.ResolveAllowedPath` 执行。覆盖输入法组合键、鼠标与键盘选择一致性。

#### 1.3 来源锚点替换

- 在 `internal/protocol/enums.go` 的 `TaskSourceKind` 与 `AllTaskSourceKinds` 加 `h8s`、`h8c`，保留 `nmem` 解码历史数据。改协议后立即 `make gen-types`。新建任务的 `sources[]`、`POST /api/tasks/{taskId}/sources` 共用写入校验，只允许 `link | file | h8s | h8c`，拒绝新写 `nmem`（400）。沿用 `CreateTaskSourceInput{kind,label,uriOrRef}`，trim 后引用非空，空标签取引用。
- `task_sources.kind` 有从枚举生成的 SQLite CHECK。旧库在一次迁移事务内按扩展后的枚举重建表、逐列复制、换名、恢复复合外键与 `idx_task_sources_task`。保留所有历史 ID、时间及原文。历史 nmem 行不显示修改或删除按钮。验收旧库二次启动、两条写入路径、历史行只读可复制，均不触发旧服务。
- `NewThreadPage.tsx` 与 `RightCard.tsx` 共享四项创建菜单，后者移除原生 `<select>`，用 ghost-pill 与键盘可用的自绘 popover。`h8s` 接受 `note://<id>` 或非空无空格的决策 ID，`h8c` 接受 `h8c://<node>/<session_key>#id<msg_id>`（节点与会话非空，保留会话中的冒号，消息号为十进制整数）。显示标签并可复制完整锚点，不把原文写入引用或查询外部服务。同步更新 `lib/drafts.ts`，旧草稿里的 `nmem` 保留为待移除或重选的引用，不能静默丢弃或原样提交。成功创建才清空。

#### 1.4 交付、归档与机器同步

| 页面 | 改动与验收 |
| --- | --- |
| `ArtifactsPage.tsx` | 现有 `GET /api/artifacts` 返回 `GlobalArtifactView[]`（包在 `artifacts` 中）。在类型条前加「全部项目」与「搜索标题或路径」，本地按 `projectId`、类型和 trim 后大小写无关的 `title` 或 `locator` 子串取交集。保留排序、批注、`openReview`。区分空库和无匹配，后者可清筛选。 |
| `ArchivedPage.tsx` | 已有项目下拉、150ms 搜索与三种排序。沿用项目下拉，加同形「执行机器」下拉，两项选中值显示为可清除的 chip，窄屏换行。给 `GET /api/tasks?archived=only&topLevelOnly=1`、`listTasksWithMeta`、`useArchivedTasks` 的 query key 和 `ListRecentTasksOptions` 加可选 `machineId`。按该任务最大 `attempt_no` 对应的 `attempts.machine_id` 筛选，无执行记录只在全部机器中出现。服务端先过滤再排序和 LIMIT 200。保留 `projectCounts/totalCount` 的全量顶层归档口径，新增同口径 `ListTasksResponse.machineCounts?: Record<string,number>`，已移除机器以 ID 展示。验收匹配项在第 201 条、跨机续跑和恢复后刷新。 |
| `MachinesPopover`、设置机器行 | 在 RTT 后的次行轻写「Outbox 待确认 3 · 总线待补传 2」「审批结果未知，需核对」。只列非零项，离线显示最后采样时间，未报为未知，`pure_hub` 不占 Runner 位。详见[采样契约](#runner)。`Uncertain` 指已发送审批结果不明，禁止推导为可重试。会话行仍只有原 `StatusMark`。 |

#### 1.5 `InputDelivery` 增量 Bundle 拉取与同机对象快路（ReviewGate / Pipeline 止血）

远端 `pure_hub` 拓扑实测暴露不对称瓶颈：上传 `PUT /api/runner/projects/{projectId}/deliveries/{deliveryId}/bundle` 已通过 `GET .../mirror-heads` 协商公共祖先发送 KB 级增量包，但下载 `GET /api/runner/projects/{projectId}/deliveries/{deliveryId}/bundle`（`internal/hub/runner_git_bundle.go`）无条件执行全量 `git bundle create <path> refs/orbit/deliveries/<id>`，且 Runner `downloadInputDeliveryBundle`（`internal/runner/hub_bundle.go`）复用 `30s` 控制面 `r.httpClient`（含响应体传输总时长上限且无重试）。在跨区高 RTT 链路上，同机或异机 `ReviewGate` 派生兄弟 Reviewer、`afterTaskId` 流水线及跨机续跑拉取 `InputDelivery` 易在 30s 超时触发 `WORKTREE_PREPARE_FAILED` 并导致审查门误升级。

1. **同机 Git 对象快路**　`PrepareWorktree` 处理 `InputDelivery` 时，先在本机目标仓库（或同机已缓存 worktree 对象库）执行 `git cat-file -e <headSha>^{commit}`；若目标提交已在本机存在，直接基于本机对象检出隔离 worktree，**0 网络流量**跳过远端 Bundle 下载。
2. **协商式增量下载**　需向 Hub 拉取时，Runner 附带最多 16 个本机已知祖先 `?have=<sha>`（含项目当前 `HEAD` 与 `InputDelivery.ReviewBaseSHA`）。Hub 过滤出 `MirrorBarePath` 内真实存在且是目标提交祖先的 `<sha>`，以 `git bundle create <path> refs/orbit/deliveries/<id> ^<sha>...` 导出增量包；无公共祖先时回退全量包。
3. **传输客户端解耦**　`downloadInputDeliveryBundle` 改用与上传一致的传输级超时（响应头超时 + 独立流式读取时限，对瞬时连接中断做至多 2 次幂等重试），消除 30s 控制面超时误杀。

### Wave 2 · 管道与唤醒

先交付 [§4](#api) 的只读查询、RSS 删除和目标持久化，再按 [§2](#nav) 接路由、按 [§3](#page) 实现四个视角和预览。运行记录与诊断能解释某条规则收到了什么、是否满足、为何未唤醒。复用现有调度、认领、回放、门闩和编排器，浏览器不参与派发。

<a id="wave-3a"></a>
### Wave 3A · 连续性与子会话门控

**生效决策与连续性**　`RightCard` 和 `Hebi8LineDrawer` 共用默认折叠区，首次展开请求普通任务 `GET /api/tasks/{taskId}/context/decisions` 或主线 `GET /api/hebi8/decisions`。按 [连续性契约](../architecture/context-continuity.md) 展示 `TaskContextDecisionsResponse`。

- 首行读 `continuity.tier`。worker 信任原生 compact，直接人类接管后可晋升 interactive，显示 `promotedFromTier`。hebi8 走主线折叠。浏览、确认决策与查看缺口都不伪造接管。
- 先列 `activeDecisions` 中的 `confirmed_human`，展示规则、范围、效果、why 与可展开引文。随后列出 `unverifiedGaps` 中的 `candidate_unverified`，标「[UNVERIFIED GAP] 未生效」。分别用 `POST /api/tasks/{taskId}/context/decisions` 与 `POST /api/hebi8/decisions` 发送 `RecordContextDecisionRequest` 追加事件。单击「确认」沿用候选的 `ruleId/scope/change/effect`，展示将取代的生效项，`replaces` 只指向明确被替换的规则。以本次鉴权人类操作确立权威，不复制候选的 authority 或旧生效点。选引文时从 `GET /api/tasks/{taskId}/context/inputs` 取已派发可信人类片段，带 `inputId/partId` 与 `quote{ref,rangeBytes,sha256,excerpt}`，范围是 UTF-8 字节。由 Hub 核验，拒绝后保留原候选。
- 「解除」同键提交 `change:"release"` 和解除摘要。现有解析器按 `(task,artifact,condition,ruleId)` 取最新确认，release 也会清掉同键生效项。有冲突时明示「同时解除当前规则」及原文，不能伪装成仅隐藏候选。201 后重取决策和视图，历史不删。
- 「查看工作视图」打开只读抽屉，主线取主任务 ID，同走 `GET /api/tasks/{taskId}/context/working-view?adapter=…`。展示 `WorkingViewResponse.rendered`、`sections[].units/budget`、`taskUnits/subjectUnits/totalUnits/maxUnits`、主体跳过原因。总量 ≤ 5,000 units（按 UTF-8 字节数除以 3 向上取整），不启动回合、不推进游标。

**参与信箱**　`PAPage` 在 Composer 上方与「快速汇总」分列，顶栏仍只有树入口。以 `GET /api/hebi8/inbox` 的 `unreadCount` 决定折叠入口，展开按服务端顺序列标题、子会话归属、`lastSummary` 与跳转。点标题直达 `#/t/<taskId>`，不隐式 ACK。每行「已阅」发 `POST /api/hebi8/inbox/ack`，体为 `{taskIds:[taskId],upToSeq:lastEventSeq}`，整批用 `{upToSeq:maxEventSeq}`。成功刷新 inbox 和 main，绝不发送 brief、followup 或唤醒，H+1 保持未读。`advanceHebi8BusInboxCursor` 逐条校验镜像的任务 ID 与事件序号，只推进连续已确认前缀，不越过另一任务的较早未读项。主库逐任务 ACK 为准，镜像仍为 `wake_mode=never`。休眠时可读不可确认。

**协作子会话**　非 Hebi8、未归档的顶层任务在 `RightCard` 区标题旁提供「新建」，零子会话也可用。展开同级表单，使用现有 `POST /api/tasks/{taskId}/children` 与 `CreateChildTaskRequest`。必填 goal，沿用项目/机器/Agent 选择器。可选项如下。

- `reviewGate?: ReviewGateSpec` 含 `adapter/model/effort/rubric/maxRounds`。默认沿用 worker 适配器，可另选，禁止 manual 与 ssh_deploy。轮数 1–3，默认 2。Hub 负责在同父下建立 reviewer，`notifyParent=false`，最大深度仍为 1。
- `afterTaskId` 仅选同父未归档兄弟。前置最近一次业务执行成功、无活跃回合且无锁定审查门时可立即衔接，否则等待。失败、取消、过期、待核对或审查升级的前置不能新选。对空闲的 `in_review` 兄弟，仅在表单打开后通过 `GET /api/tasks/{taskId}/transcript?limit=1` 核对最近一次业务执行，前置选择器只缓存状态。保留串行与扇出、同项目交付衔接、跨项目仅传上下文、失败级联取消。
- 在原行标题下按需显示 `Barrier 2/3`、本地化的 `审查 R1/2 · 审查中 / 修订中 / 已移交终验`、`after → 前置标题` 等细字，关联对象可跳转。默认展示全部活跃/需关注子会话与最近 3 个已完成子会话（更早已完成收折至 `展开更早 N 个已完成`），不渲染独立消息板入口或每行底部 token 行，且已移交终验（`escalated`）的静息子会话不强制标 `needs-you`。门、批次和告警取[背部投影](#dto)。`ChildTaskView` 的可选 `afterTaskId/settlePolicy/barrierGroup` 从 `tasks` 读取，边触发后也能回看。未读直达与熔断只按需展开[只读预览](#peek)，不消票、不增行尾图标。

<a id="wave-3b"></a>
### Wave 3B · Lody PA v2/v3 与 46 次折叠审计回流

以下是实施目标。验收时用同一组长会话分别检查意图、时间段、用量和通知，不从折叠次数推算节省的 token。

**回合中发言与回复定位**

- 现有 `bus_say(to="user")` 经 `RecordBusSayToUser` 写 `acp.message_batch`，`visibility=raw_acp`、`payload.source="bus_say"`，不进信箱。`lib/segments.ts` 目前会拼接相邻正文。先识别来源，独立生成 `busReply` 段，以 `eventId` 去重、`seq` 定序，用 `createdAt` 显示本地时分与轻量气泡，保留前后正文边界。沿用 attempt-raw 的 WS 增量与历史回放。一个回合仍只有一个过程折叠块，所有交付、附件、Artifacts、跨目录跳转卡与最终正文分别渲染。
- 直达消息沿用 `reply_to_msg_id`。给发往用户的分支补传现有工具参数 `reply_to` 至事件 `payload.replyTo`。跳转按消息 ID 或事件 ID 定位，缺页按需取历史，原项不可见时留引用摘要。跳转不发送、不标读。
- **双向表情反馈（新增）**　鼠标悬停、键盘聚焦或长按最终答复或主动 Say 消息可选 👍、👀、❌。新增鉴权 `POST /api/tasks/{taskId}/reactions`，体 `{targetId,emoji,active,actionId}`，目标为本会话稳定的首个正文事件 ID 或消息 ID。Hub 按 actionId 去重，向该会话信箱投递 `no_wake:true` 的结构化反馈（`meta.reaction={targetId,emoji,active}`，body 为表情和动作，幂等键含 actionId），保存并广播 `bus.reaction` 时间线事件。再点同一表情撤销。反向由 Agent 在既有 `bus_say(to="user")` 通过 `reply_to` 引用反馈 msg_id、正文仅为上述单个表情时，Hub 关联原目标显示回应，普通回复仍为气泡。按目标、发送方、表情取最新事件，失败回退选中态，重试复用 actionId。无 followup、无自动审批或决策确认，离线或禁用总线时禁用提交。
- **Context usage ring**: On successful manual `POST /api/hebi8/fold` (or live `hebi8.folded`), update `['task-timeline', taskId].contextUsage` to `null` in the same frame (honoring `snapshotSeq` watermarks) and render an empty 14px ring with `—` until the new instance reports valid used/size. `resolveActiveGenerationContextUsage` also suppresses stale usage predating historical completed `session.rollover` (`status === "done"`) events in `tl.events`. Hub uses `loadTaskLatestContextUsageTx` to filter for the latest non-internal-rollover attempt's live session; quota popover stays independent.

**意图、时间与唤醒**

1. 新增顶层任务的 `GoalTrailView{goalTrail: GoalEntry[],activeGoalId?: string}`。每项含 `id,title,state,updatedAt,previousGoalId?,inputId?`，state 为 `active | parked | done | pivoted`。以 `tasks` 的顶层会话为单位，在 `events` 追加 `context.goal`，按 seq 回放，主线也绑定其唯一 taskId。新增 `GET/POST /api/tasks/{taskId}/context/goals`，GET 返回视图，POST `{action:"start"|"park"|"resume"|"finish"|"pivot",goalId?,title?,inputId?}` 后返回新视图。start 需标题，已有活跃项时把旧项 parked。park/finish/pivot 指定当前项，pivot 将原项置 pivoted 并以新标题创建后继。resume 只恢复 parked，暂存当前项。事务内保证至多一项 active，无活动项则省略 activeGoalId。人类显式操作才改链，历史无记录时显示原任务目标。仅把活跃意图放入工作视图第 1 段原预算，已确认边界继续由决策账本控制。
2. GoalTrail expands above the tree. Hebi8 fold nodes (`Hebi8LineNode` + immutable Markdown) store per-segment `title`, up to 6 deduplicated `tags`, and `summary`. One goal may span multiple segments and one segment may correlate with multiple goals by input/event range; historical `session.rollover` (`status === "done"`) events in `tl.events` keep lightweight read-only `n_000X` correlation in `milestonePreset.ts` without a dedicated rollover DTO. Folding never auto-completes an active goal.
3. 同日 L0 再折叠节流只影响 `FoldExcessLevels` 的 L0 → L1 自动聚合。现规则为同层未覆盖且未置顶达到 8 个时合并最老 5 个。新增约束为按 Hub 本地自然日每条主线最多生成一个 L1，重启从已提交 L1 的创建时间判断。当天达到上限跳过该层，下一日首次折叠重新评估。手动记录新 L0、HEAD 归零、上层聚合及展开原片均不受阻。
4. 「只在里程碑唤醒」预设分两种。兄弟批次复用 `settlePolicy="barrier"`，同批显式共用唯一 `barrierGroup`，`notifyParent=true`，全部收敛或失败/待核对/升级短路后合并回传。跨任务用 WakeGate 组合成功与审查事实，关闭同一目标重复的单条回传。普通进度只入流，保留紧急和审批通道。不用定时空问进度。

<a id="wave-3c"></a>
### Wave 3C · 租约、回执与跨端已读

以下三项已实现。排查样本取自 v0.3.15，验收场景见本文第 4.4 节。

#### 1. Runner 租约与迟到结果

**升级前**　Runner 默认每 10 秒发送一次心跳，Hub 授予 45 秒租约。6 次过期中，2 次本地已成功但终态迟到，1 次过期后才开始执行，3 次执行到重连才取消，其中两条会话在同一 Runner 上同时过期。心跳与 Outbox 共用 WebSocket 发送队列。已观察到断连和迟到，网络、排队和 Hub 处理各占多少延迟仍待测。

**断线恢复**　保留派发、接收、续租、待确认帧和重连对账时间。积压时优先发送心跳，Hub 连续静默时主动重连。过期派发不开工。已开工的 ACP 可离线执行并保存结果，收到 Hub 明确取消或拒绝后停止。同一进程恢复未被替代的尝试时，关闭超时提醒，恢复原会话和信箱运行状态，撤回待发的过期回执。本地已完成的回合按原水位补交。

**历史与核对**　已被替代的迟到交付可添加行评和 Ryugi 批注，不能标记 Checkpoint、覆盖当前交付或重复回传。`needs_verification` 在时间线和输入区保留核对工作区的提示。人点击重试或发送追问、批注时直接提交 `verifiedSite: true` 和当前尝试 ID，无需另勾选。Hub 允许省略 ID，拒绝不匹配的 ID。未核对的后台队列和总线唤醒仍需等待。

#### 2. 子会话回执先入信箱，空闲时合并唤醒

**升级前**　同一父会话的 11 条 `child_result` 启动了 11 轮对话，其中 8 条排队，最长约 138 秒。`child_wakeup.go` 将摘要作为追问发送，`handlers_tasks.go` 的队列镜像仅覆盖普通 `followup`。3B 的里程碑预设能减少回传次数，默认回执仍逐条进入对话。

**改动**　按[会话总线 §6.1](../architecture/session-bus-daemon.md)将自动回执接入父会话直达信箱。以 `childAttemptId` 或合并批次标识去重。唤醒只带来源、状态和结果引用，短摘要也不自动注入上下文。时间线可展开回执，Agent 可按消息 ID 取回正文。沿用 `notifyParent`、Barrier、ReviewGate 和 WakeGate 的投递条件，关闭同一结果的旧追问路径。

| 父会话状态 | 交付行为 |
| --- | --- |
| 正在工作 | 在可用的工具回包或 Hook 中捎带简短未读提示，调用 `bus_read` 按需取回。提示不算消费，不打断 Codex，不排新对话。 |
| 自然结束或已经空闲 | 将同批未消费且允许唤醒的回执合并为一次对话唤醒。无可用 Hook 时也走此兜底。已全部消费则不唤醒。 |
| 仅有进度或用户主动停止 | 保留可查记录，不因普通回执自动续跑。即使停止后才收到成功帧，恢复前的旧回执也不再唤醒。手动恢复后的新回执照常处理。阻塞、审批和紧急消息沿用专用通道。 |

#### 3. 会话蓝点跨端同步

**升级前**　Hub 维护 `readyVersion`，客户端通过 `seenStorage.ts` 在各自的 `localStorage` 记录已读版本。两条会话在没有新结果时，换到缺少本地记录的设备后重新亮点。单端模拟七天后重载未复现按时间失效。

**改动**　同一工作区内由 Hub 按任务保存单用户共享的已读版本。沿用可见页面与已完成子会话的标读规则，只提交实际看到的版本。Hub 取已读版本的最大值，上限为该任务的 `readyVersion`。启动和重连时下发，在线变更通过 WS 同步。本地缓存支持离线读取，恢复连接后补交原水位。升级时按任务合并已有本地记录，保留真正的新结果。继续遵守 v4 单槽状态优先级和折叠时的子会话状态穿透。

**三种已读分别确认**　人查看会话只消除对应版本的蓝点。Hebi8 参与信箱沿用 [3A](#wave-3a) 的逐任务事件水位，Agent 直达回执按消息消费。三者互不代为确认，Hebi8 保持独立主线。

#### 后续扩展能力与暂缓池

| 顺序 | 最小交付与边界 |
| --- | --- |
| 1 · 同机多配置 | 以 `(machineId,adapter,profileId)` 区分同一适配器，如 Antigravity (OAuth) 与 Antigravity (API)。Runner 按 profile 隔离凭据引用、环境、登录目录、探测和额度。Hub 只收 ID、显示名、就绪态和模型能力。给现有创建、会话配置、派发及 `meta.spawn` 增加可选 `profileId`，未指定保持原默认。Composer 在 Agent 菜单内选，唤醒在机器与适配器之后选。切换 profile 不复用另一身份的 ACP 实例。验收同机并跑与失效项显式报错。 |
| 2 · 本地状态探针 | 在自动化追加独立「状态变化」，配置机器、间隔、HTTP 状态/JSON 值、Git 引用或进程存在性断言、目标事实或唤醒目标。Runner 按 probeId 保存末次观测和变更序号，初次建立基线，相同值及不可达不触发。每次匹配边沿以 `probeId + 变更序号` 幂等上报，经 Hub 发事实或由 busd 投递出票，断网重放不重复唤醒。纯时间规则仍归 schedules。等待与比对消耗 0 LLM token。 |
| 3 · 底部终端 | 遵循 [session-bus-daemon.md §6.3](../architecture/session-bus-daemon.md)。从会话按需打开默认收起的底部 PTY 抽屉，Runner 在当前 worktree/cwd 分配 PTY，Runner ↔ Hub 二进制 WS 传入键、输出和 resize，关闭释放 PTY。收起不改 Composer 等高。busd 只收显式发布的结果，不传终端字节。 |

**远期暂缓**　轻量 Telegram Bot 外部 IM 桥不排入 Wave 1–3。

<a id="nav"></a>
## 2. 主导航演进 · 已选方案 A

v0.3.7 和 Wave 1 保持四项。Wave 2 上线时，`Sidebar.tsx` 的 `.quick` 扩为五项，顺序固定如下。该次实施同步更新根协作说明的四项基线。

| 顺序 | 入口 | Hash |
| --- | --- | --- |
| 1 | 总览 | `#/` |
| 2 | Hebi8 | `#/hebi8` |
| 3 | Artifacts | `#/artifacts` |
| 4 | 管道 | `#/pipelines` |
| 5 | 新建线程 · ⌘N | `#/new` |

- `lib/router.ts` 的 `pipelineViews` 统一提供路由与标签。未知视角回到「待处理」。四个视角共用一个 `PipelinesPage` 和侧栏选中态，切换写入 hash，刷新、前进和后退恢复相应视角。
- ⌘K 可直接打开「管道 · 待处理」「管道 · 自动化」「管道 · 运行记录」「管道 · 诊断」。命令仅导航，休眠也可用。
- **移动端确定保留四 Tab**。小于 768px 时 `MobileTabs.tsx` 仍为「总览 / Hebi8 / Artifacts / 新建」，`.mtabs` 左右各 8px，四等分、按钮高 48px，底部留 `4px + env(safe-area-inset-bottom)`，375px 下每项 89.75px 宽。在 `HomePage` 的 `PageHeader.right` 搜索前加仅移动显示的「管道」ghost-pill，最小 64×44px，搜索热区至少 44×44px。管道页不误选总览，点总览直接返回。桌面总览顶栏继续留白。
- `WorkbenchIcon` 新增 `Pipelines`，20×20 viewBox，两段错开的开口轨道与一条相接短切线，`currentColor`、1.35px 圆端描边、无填充、无动画。桌面 15px、移动 17px。尾部沿用 14×14px 单个 `StatusMark reserveSlot`，静息为 null。优先级仅有 **failed > needs-you > 留白**。存在死信票或启用的 RSS 连续失败 ≥ 3 次为 failed，存在未解除的 Hop-TTL 告警为 needs-you。阈值 3 是本次界面约定，不改变抓取退避。计数见[背部契约](#dto)。正常定时、租约、运行、补传不显示角标、转圈或文字状态。不得把管道状态传给父子行。

<a id="page"></a>
## 3. `#/pipelines` · 一个工作台，四个视角

### 3.1 页面骨架与操作规则

`PageHeader` 固定标题「管道与唤醒」，各视角复用同一 `.main`、`.page-scroll` 及内容列。Lunar Umbra 深色 `#10141c`、浅色 `#f5f7fa` 使用 A1 语义 token。分区之间留 24px 和 1px `var(--filament)` 渐隐线。无闭合卡片、外框、投影、常亮状态胶囊。控件为半透明 ghost-pill，运行字段用次级文本与等宽数字。遵守 hidden-inset 左右实际留空，折叠侧栏左侧默认预留 76px。只让空白标题区拖动，按钮、输入、菜单和滚动区均排除。

| 视角 | 路径 | 用途 |
| --- | --- | --- |
| 待处理 | `#/pipelines` | 集中看投递失败、启用后连续抓取失败至少三次的 RSS、尚未解除的自动回传告警。同一失败票据只列一次，直接定位记录、来源或会话。采样缺失或截断时明示范围。 |
| 自动化 | `#/pipelines?view=listeners` | 依次管理定时、外部来源与订阅、条件规则。可从规则跳到当前满足情况。 |
| 运行记录 | `#/pipelines?view=runs` | 从触发原因、目标和结果查到执行回合，再看条件、审查、批次和协作关系。 |
| 诊断 | `#/pipelines?view=backplane` | 核对总线健康、机器同步、信箱、入站事件和自动回传告警。计数可跳到筛选后的运行记录。 |

标题右侧依次为工作区 Presence、视角切换器和搜索。窄屏将切换器放在第二行，等宽四段，各高 44px。日期独占滚动区下方一行。切换视角保留各自的滚动位置、筛选、展开与未提交草稿。焦点回选中段，方向键循环切换，Home 和 End 到首尾，`aria-selected` 同步。跨视角定位时清除目标视角的筛选并聚焦相应行，保留其余来源的未提交编辑。

**工作区 Presence**　`GET /api/v1/bus/presence` 返回 `WorkspacePresence{status,note?,updatedAt}`。菜单列 `online 在线 / focus 专注 / away 离开 / sleeping 休眠`，附行内备注编辑器（最多 400 个 Unicode 码点）。保存 `PUT` 同路径，发送完整 `{status,note}`，清空传空串。成功更新缓存、重取 gates/backplane。按 `WorkspacePresenceStatus` 用 focus，旧架构摘要中的 busy 不是合法枚举。切换可能立即放行已满足的门，菜单显示受影响数量。用户在线态、机器连接、信箱 presence 和本机作息相互独立。

| 状态 | 可读与可操作范围 |
| --- | --- |
| 正常 | 读写依赖就绪时开放。行级提交期间仅锁该操作，成功按响应更新再校准查询。失败原位显示错误，保留可重试输入。 |
| Coasting | 在当前工作区的内存查询缓存中保留各视角最近成功的数据、时间、已解析媒体、筛选与草稿。高 RTT 本身不清缓存。失联时暂停发送，不排队补发写操作。恢复后刷新，禁止以失败的空数组覆盖已知数据。 |
| Umbra | 各视角仍可切换、展开、搜索、复制、跳转和读取最新数据。只在写控件上设 `disabled` 或 `inert`，表单提交与快捷键也检查 `useResting()`。锁定 Presence、来源及订阅增改删启停、调度/门闩写入、立即抓取、Signal、授权和 ACK。保留草稿，退出休眠不自动提交。不写入 sleeping，不暂停 Hub、busd 和已运行任务。 |
| 禁用、异常或围栏 | 显示可用分区与末次成功时间，区分「未启用」「暂不可达」「交接中」和真实零项。总线依赖写入不可用，围栏期间整页只读，禁止手动干预租约。 |

现有 `web/src/lib/api.ts` 的 `apiFetch` 作息检查尚未覆盖 `/api/v1/bus/`。新增对该前缀所有 POST/PUT/PATCH/DELETE 的发送前检查，目录授权也在提交前检查。预览 API 同步执行。写操作使用在线直发、离线拒绝，避免 React Query 将暂停的写入留到恢复后补交。

### 3.2 自动化

分区标题左侧名称，右侧放筛选与「＋」。点击 ＋ 在该区首行下展开新建。点击行首箭头展开详情或编辑。桌面行最小 44px，按 `grid-template-columns: 20px minmax(0,1fr) auto auto` 排箭头、两行主副文、关键值和操作。手机把关键值移到副文，表单单列、动作热区至少 44×44px。长 URL/ID 在行内省略，详情可换行复制。每区保留一份新建草稿，标签、错误和保存/取消就地排列。来源详情独立展开，切换详情保留在编内容。调度和规则已有草稿时禁用「复制为新草稿」，保存或取消后恢复。展开按钮用 `aria-expanded`，键盘可达，IME 选字不提交。删除/取消先切为「确认删除/确认取消」，第二次才发请求，Esc、点击别处、切面复位。定时与门只新建、查看、取消，重配通过复制为新草稿并显式处理旧项。

#### 3.2.1 统一唤醒目标选择器

| 目标 | 控件与实际写值 |
| --- | --- |
| Hebi8 主线 | 取主线 taskId，写 `task:<taskId>`。优先用现有主线缓存，选择时才用 `GET /api/hebi8/main` 的 `task.taskId`。该请求会确保单例存在，不能用作遥测。 |
| 既有会话 | Task Picker 搜索标题或 ID，显示项目与父级，支持一等子会话。用 `GET /api/tasks` 的 `q/projectId` 查标题等，精确 ID 可取对应 timeline 核对。排除归档、取消及重复主线，写 `task:<id>`。 |
| 自动新建项目线程 | 选择有效真实 `projectId`，目标为 `spawn:<projectId>`。排除归档与虚拟项目。直达模式可选机器、adapter、model、effort、线程标题、tags。按机器能力联动，排除 ssh_deploy、部署机器与非会话适配器。标题与规则标题分开，标签 trim 去重。对应 [spawn 序列化](#spawn)。 |
| 发布到主题 | 只供 schedule 的 `target_kind:"topic"`，输入非空 topicId。Webhook 的 inbox 在模式内单独填 topicId。主题发布不保证唤醒。 |

schedule 直达写 `target_kind:"direct",target_id`，Webhook immediate 和 WakeGate 写 `target_mailbox`，订阅写 `mailbox_id`。切换目标后剔除非当前模式字段。订阅的 spawn 仅选项目，feed 每个命中条目按项目默认配置独立新建，不显示不会生效的机器/模型参数。选 spawn 时明确「每条命中会新建一个顶层线程」，不挂到 Hebi8 或其他父会话。

#### 3.2.2 外部管道源

同一分区的「＋」先选 Webhook 或 RSS/Atom。每行左侧为来源类型、标题或 ID。Webhook 显示投递模式与目标，RSS 显示失败原因或上次抓取时间及下次抓取时间。展开可复制端点或订阅地址。右侧为启停和原位两步删除，开关必须有可读标签。写入规则详见 [§4.3](#listeners)。

**HMAC Webhook**

- `sourceId` 创建必填，限 ASCII 字母、数字、点、下划线、短横线，排除单独的 `.` 与 `..`，保存后不可改名。复制完整 `<hubOrigin>/api/hooks/<sourceId>`，用当前连接的 Hub origin，禁止复制桌面 WebView 的本地页面地址。端点不带 secret、Cookie 或 token。
- 密钥为只写密码框。新增必填，编辑为空沿用原值，仅以 `hasSecret` 指示已配置。仅主动保存时发送，绝不写进查询缓存、持久草稿、预览数据、日志或错误提示，保存/取消清空。新建默认启用。
- 模式默认 `inbox`，显示可改 topicId，空值预览 `webhook:<sourceId>`。入站抑制 feed 唤醒。`immediate` 必须选直达目标。两种模式都可联动门闩。行内 `factTemplate` 仅列 `{{source}}`、`{{event}}`、`{{action}}`、`{{status}}`、`{{fact}}`，用样例预览结果而不发请求。例如 `ci:{{source}}={{status}}` 得到 `ci:build=passed`。空模板仍可使用入站 JSON 的 fact。禁用后保留配置，删除不撤回已入站事件。

**RSS/Atom**

- `feedUrl` 必填，合法 HTTP(S) URL 含主机。`title` 可空，未取到标题时显示 URL。`pollIntervalSec` 默认 900，整数 ≥ 60。行上显示 `lastPolledAt`（0 显示「尚未抓取」）、`consecutiveFailures` 与下一次抓取时间，展开显示 `lastError`。启停只改变自动轮询，单源「立即抓取」走 `poll_now`，明确可能触发订阅。检查每项的 error、304、插入和出票数，不以 HTTP 200 判定抓取成功。
- 保存源取得实际 `topic_id` 后原位展开「主题订阅」。每个 `(mailboxId,topicId)` 一行，显示目标、模式、过滤条件及未读。可新增、修改模式、退订，换目标先建新订阅再显式退旧。选择 Hebi8、既有会话或项目 spawn。默认 `never` 只积攒，`always` 每条新入站尝试出票，`match` 必填非空 `wakeFilter`，仍受 mailbox 策略限制。示例 `severity:urgent|important,release|outage`，逗号分句取或，严重度或大小写无关的子串匹配 title/summary/URL/payload，非正则。离开 match 清空过滤字段。
- 同一编辑器可从调度的 topic 展开。订阅行显示会话名或新线程的项目名，以及唤醒条件。Webhook 收件箱仅提供静默订阅，注明订阅不会唤醒会话。系统维护的 `hebi8:inbox` 与 `workspace:presence` 在本页只读。源保存与订阅写入分别反馈，订阅失败保留已建源及输入。分区末尾提供「全部主题订阅」折叠行，按 topic 分组复用编辑器，便于源删除后查阅或退订。按入口和主题保留页内订阅草稿，展开其他来源或切换视角后仍可继续填写。

#### 3.2.3 定时与周期调度

默认「活跃」，切至「已完成与已取消」时按最近更新倒序显示历史。主文 `title` 或正文首行，副文为规则、时区和目标。右侧显示 `nextRunAt` 和取消动作，展开显示 `scheduleId`、正文、优先级、归属、`lastRunAt/runCount/maxRuns` 及 spawn 设置。未运行或无下次时间显示「—」。一次性完成指投递已完成，执行结果到「运行记录」或目标会话核查。

| ruleKind | 表单与校验 |
| --- | --- |
| `once` | 「延迟秒数」与「指定时刻」二选一。整数 `delaySec >= 0` 或含时区偏移的 RFC3339 `runAt`，0 秒明确显示立即到期。只发选中字段，次数固定 1。 |
| `interval` | `intervalSec` 为 ≥ 1 的整数，首次执行为创建后一个间隔。 |
| `cron` | `cronExpr` 为分、时、日、月、周五段，例如 `0 9 * * 1-5`。IANA `timezone` 默认 UTC，按 `ParseCron` 与 `time.LoadLocation` 校验，展示服务端返回的下次时刻及规则时区。 |

标题和正文至少一项非空，空正文用标题。周期规则 `maxRuns` 为非负整数，0 表示不限。`priority` 默认 normal，可选 urgent。选择目标后可再指定 `ownerMailboxId` 绑定生命周期，空为无归属。归档或取消 owner 或直达目标会联动取消活跃调度。已完成、已取消只读。取消不撤回已投递项。

#### 3.2.4 联合条件门闩

每行「标题 → 目标」与已满足数/总数，副文为禁止放行的 Presence 和创建时间，右侧仅 armed 可取消。展开后按以下顺序创建或查看。

1. 标题可选，空值由服务端截取提示前 64 个码点。`requiredFacts` 用 chip 编辑，预设「执行成功」`task:<taskId>=succeeded`（Attempt 成功，不是 task 的 done）、「审查通过」`review:<workerTaskId>=approved` 或自定义/Webhook 字符串。去首尾空白、精确去重、至少一个，全 AND。注册时只收未来信号，不回放旧成功，已有部分条件为真时到「运行记录」核对后手动补齐。
2. `notDuringPresence` 多选 sleeping / focus / away，默认空。直达目标必选，`wakePrompt` 去空白后必填，可选优先级写入 `meta.priority`。
3. 创建即 armed。全部事实已满足且当前 Presence 允许时一次性转 triggered，取消仅适用于 armed。查看已满足证据和手动操作统一跳到「运行记录」对应行。审查门和事实门分开，补事实不会替代审查结论。

### 3.3 运行记录与诊断

「运行记录」展示唤醒与投递、条件和协作关系。「诊断」展示总线与执行节点、信箱和入站流，并保留采样时间。宽屏以对齐的无边框数据行展示，拖窄时先把 ID、错误与时间移入详情，手机保留标题、关键信息和展开按钮，详情逐字段排版。运行态是数据列，避免把状态做成行尾徽章。ID 可复制，时间显示本地值，悬停或聚焦看绝对时间。

**刷新模型**　React Query 键包含当前工作区、`includeSettled/feedLimit/ticketLimit`，同键复用。待处理、运行记录、诊断可见时立即请求 [backplane](#dto)，之后每 5s 一次。仅运行记录默认请求投递历史。自动化列表和 Presence 每 30s 校准，待处理发现异常 RSS 时按需读取来源。轮询保留草稿，导航和自动化的常规采样每 60s 一次。机器弹窗复用机器查询。倒计时按采样后本地经过时间每秒更新，不逐秒请求。

- `useRealtimeSync` 收到 `bus.*`（后续新增事件）、`task.*`、`attempt.*`、审批或交付变化，250ms 内合并失效，包括当前实际广播的 `task.blocked`。没有 WS 的 RSS 等变化由轮询覆盖。本人写成功立即失效关联列表、运行记录与导航。切换工作区隔离查询，旧请求不得覆盖新键。
- `document.hidden` 暂停轮询、倒计时和主动重取，WS 只标脏。恢复可见、重连或结束交接后合并刷新一次。失败保留最近数据并标「上次更新 …」，从未加载则显示局部重试。未访页面离线显示「尚无缓存」。遥测不触发读取 ACK、提醒冷却、claim 或唤醒。

#### 3.3.1 诊断 · 总线与执行节点

第一行依次展示 `h8o-busd`、是否启用、健康、托管/外接、socket/URL 模式、PID、instanceId、fenced。第二行展示完整 pending / leased / failed 计数与 armed 数。点计数定位分区。其下按机器名列 Outbox、bus_spool 和待核对项，点击进入 `#/settings?machine=<id>`。未知、已停用和真零分开。无重启、解围栏或强制重放按钮。

#### 3.3.2 运行记录 · 唤醒与投递

按等待投递、投递中、投递失败、已投递或跳过分组。投递历史默认展示 5 条，展开可查本次采样的全部 acked/skipped。关闭「投递历史」后只请求前三组。行内优先展示入站标题或唤醒原因、目标、执行或投递结果和时间。展开可见票据 ID、上次错误、优先级、尝试次数、可认领与租约时间、原始类型和目标标识。

Hub 按票据中实际消息或条目及幂等键批量查执行记录。直达取 `bus_wake` 回执指向的同一任务回合。新建线程逐项匹配项目、幂等键和总线创建事件，只取首回合。多目标分别链接，其他轮次的成败不参与。没有对应回合的 acked 仅标「已投递」，展开说明执行结果未知。入站标题只来自同批采样，无需读取私信正文。

pending 显示防抖/退避剩余 `max(0, availableAtMs − now)`，到零仅表示可排队认领，同信箱仍受队头阻塞。leased 显示租约到期，failed 为隔离死信。只允许跳转、复制、查看，不提供 claim、ACK、NACK、重试、删除和模拟执行。

#### 3.3.3 运行记录 · 条件与协作关系

- 列出全部 armed 和最近 triggered。每个事实按 `satisfiedFacts` 的**键是否存在**标记，展开证据。全满足但 Presence 命中禁止集合时显示「全部条件已满足 · 等待离开休眠状态后放行」等对应文案。triggered 且 `busDelivered=false` 提示待处理，true 仅表示桥接已处理，不能据此认定目标执行成功。
- 仅未满足项旁放「手动满足条件」。按钮旁预先列出同名事实将影响的全部 armed 门数量和目标，展开可逐一核对。单击发 `POST /api/v1/bus/gates/signal`，按事实全局锁定在途按钮，成功显示 updated 与 triggered，刷新各相关视角。事实以字符串全局匹配，没有 gateId 定向语义。独立「取消唤醒规则」原位两步确认。两者不直接修改任务、ReviewGate 或边。
- 第二组为只读关系行，用短线与箭头表示方向，无拖拽画布。Worker ↔ Reviewer 列 `currentRound/maxRounds`、状态与最后 verdict 摘要，未派生 reviewer 留空。Barrier 按父任务和组展示 k/N、未收敛成员和是否短路。按实际 `fromTaskId → toTaskId` 列 `delegation`、`pipeline`、`root_return`，双向策略画 ↔。点击任务标题直达会话，无孙会话入口。已触发边不再当作活跃依赖。

#### 3.3.4 诊断 · 活跃信箱、入站流与防环告警

- 信箱按标题列 `running | idle | detached`、`wakePolicy`、未读直达数、活跃订阅数、积压条目数。展开按 topic 显示 `wakeMode/wakeFilter/cursorSeq/cursorLag`，点击未读取[只读详情](#peek)。直达与 feed 分栏，避免把订阅积压算成直达未读。
- 入站流按实际入库顺序倒序，列 `topicId/severity/title/publishedAt/dedupKey`。允许过滤当前样本和复制去重键，不显示原始 payload。即使没有订阅、已读或被抑制唤醒，已落库事件仍可查。immediate Webhook 走直达，不能从 feed 缺席推断未到。
- 「防环告警」列出 `bus.alert` 的触发时间、原因、受影响任务、ticketId、摘要、跳数与 trace（有则显示）。`auto_hop_count >= 5` 时 Hub 熔断对应消息并设 `no_wake=true`，保留 unread。用「查看会话」核查，不自动重置跳数或重投。普通静默广播也可能 no_wake，不能据此认定熔断。

<a id="preview"></a>
### 3.4 Workbench Preview 与验收数据

在 `web/src/preview/` 的 workspace、api 和现有切换器补同构内存实现，仅页面 search 精确 `preview=1` 时加载。运行 `pnpm --dir web dev`，以下路径前接 `http://127.0.0.1:5173/`。phase 在 hash **之前**，view 在 hash **之后**。

| 路径 | 必验行为 |
| --- | --- |
| `?preview=1#/pipelines` | 直接落待处理，检查失败记录与来源跳转。`&bus=hop` 下仅出现未解除告警。 |
| `?preview=1#/pipelines?view=runs` | 对照实际回合与仅有投递回执的记录。检查分组、展开、目标跳转、条件证据与协作关系。 |
| `?preview=1#/pipelines?view=listeners` | 新建、展开、启停、两步删除，切换目标后检查实际请求体，重载恢复初值。 |
| `?preview=1#/pipelines?view=backplane` | 直接落诊断，切换后再后退，核对状态、信箱、计数和事件顺序。 |
| `?preview=1&phase=coasting#/pipelines`、`?preview=1&phase=coasting#/pipelines?view=backplane` | 首屏提供已缓存样本，模拟刷新失败后仍能检索、切面、读详情，恢复只刷新一次。 |
| `?preview=1&phase=umbra#/pipelines`、`?preview=1&phase=umbra#/pipelines?view=backplane` | 全部读操作可用。鼠标、触摸、Enter、快捷键均无写请求，跨午夜恢复后草稿仍在。 |

**最小样本集**

- 沿用 `orbit`、`lunar`、`cache`、`spacing` 和预览主线实际 ID。配置 `hub-node`、`mac-node`、离线 `aux-node` 与 `deploy-vps`，含无本机 Runner 的独立 Hub、已清空/待补传/未上报等采样情况，另备审批 uncertain。为验收同父关系补一个 reviewer 和一条串行子任务，不改变既有预览路由。
- Webhook 各一条 inbox/immediate，只存 `has_secret`，复制地址为 `https://orbit.example.ts.net/api/hooks/build`。RSS 包含正常、连续三次失败和禁用源，三种订阅模式覆盖三种信箱，带游标空洞、无订阅但有事件的主题。模拟抓取成功、304、失败和去重，绝不联网取 feed。
- 三种规则、三种生命周期和四种投向均有代表，包含 owner、空 nextRunAt 和带 tags 的 spawn。门 A 缺审查、门 B 共享该事实且被 sleeping 阻塞，另有已触发门。Signal 后 A 触发，B 仍等待，改 online 仅放行 B。模拟触发只更新内存。
- 票据覆盖五态、四原因、退避、租约与历史截断。另有在审、修订、升级、Barrier 未齐与短路、三类边、跳数 5 的未读熔断与普通静默消息。可切换正常、仅告警、死信、禁用、健康失败与 fenced，验证导航优先级。两套配色、375px/桌面、隐藏恢复和原生拖拽留白都要覆盖。
- 四个视角共用同一内存状态，变化可重复验证。未建模操作本地终止，网络断言覆盖 Hub、busd、Runner、桌面 helper、Ryugi、Webhook 和 RSS 外站，均为零请求。实际网络、HMAC、断网回放和 WAL 正确性由隔离集成测试证明。

<a id="api"></a>
## 4. 后端协议与 API 增量

**边界**　管理与运行态接口均在 `internal/hub/server.go` 的 `/api` 鉴权组。外部唯一窄入口仍为 `POST /api/hooks/{source}`。浏览器只访问 Hub。Hub 用现有 `BusBridge` 走本地 socket 或外接 URL，不跨模块 import，不打开 bus.db。两个库各守纯 Go `CGO_ENABLED=0`、SQLite WAL 单写者、多表写 `BEGIN IMMEDIATE`，读用只读池。禁止持有 Hub 写事务等待 daemon HTTP。沿用围栏、主备快照和旧库增量迁移。Orbit `h8o mcp-serve` 严格 **10 个工具**（5 个 `orbit_*` 加 5 个 `bus_*`），独立 busd 仍为 5 个。管理增量不进入 delegate 或 MCP。

**版本和命名**　以 [Hub 路由](../../../internal/hub/server.go)、[管理代理](../../../internal/hub/bus_handlers.go)、[门与 Webhook](../../../internal/hub/bus_gates_webhooks.go)、[桥接](../../../internal/hub/bus_bridge.go)、[DAG](../../../internal/hub/dag_orchestrator.go)、[daemon 路由](../../../busd/internal/server/server.go) 和 [模型](../../../busd/internal/model/types.go) 为当前基线。现有 presence 与 Orbit DTO 用 camelCase。现有 gates/webhooks 直接返回 Store JSON，RSS/schedule/subscribe 经原样代理，均用 **snake_case**，前端在 `lib/api.ts` 按表映射，不向旧接口发送页面的 camelCase 字段。新增公开 DTO、枚举、WS 字段进 `internal/protocol` 并登记 `registry.go`，立即 `make gen-types`，不手改生成文件。busd 独立维护内部模型和 JSON 契约测试。

<a id="dto"></a>
### 4.1 新增鉴权 `GET /api/v1/bus/backplane`

一次请求返回可独立刷新的只读投影。示例 `GET /api/v1/bus/backplane?includeSettled=0&feedLimit=30&ticketLimit=50`。布尔参数只收 0/1，默认 0。feedLimit 默认 30、范围 1–100，ticketLimit 默认 50、范围 1–200，各组独立应用。非法值返回 400 `ERR_INVALID_INPUT`。200 为 `BusBackplaneResponse` 本体，无 data 外壳。时间和序号是 int64，时间为 Unix 毫秒，计数、PID、轮次、跳数用 int，TS 均为 number。

**精确 DTO**　以下用生成后的 TS 形状同时定义 Go 字段。每个 interface 对应同名 Go struct，JSON tag 为下列键名，Go 按现有 ID、PID、Ms 命名习惯。string、boolean、数组、Record 分别为 string、bool、切片、map，`?` 对应 omitempty，`| null` 对应 Go 指针。选填数值或布尔无观测时省略，已观察到的 0/false 必须返回。切片和映射始终初始化。用现有 `WorkspacePresence`、`Adapter` 和 `WorkspacePresenceStatus`。

```ts
interface BusBackplaneResponse {
  sampledAt: number
  busStatus: BusBackplaneStatus
  presence: WorkspacePresence
  counts: BusBackplaneCounts
  wakeTickets: BusWakeTicketView[]
  mailboxes: BusMailboxView[]
  subscriptions: BusSubscriptionView[]
  recentFeedItems: BusFeedItemView[]
  wakeGates: BusWakeGateView[]
  reviewGates: BusReviewGateView[]
  barriers: BusBarrierView[]
  wakeupEdges: BusWakeupEdgeView[]
  recentAlerts: BusAlertView[]
  runnerSpools: RunnerSpoolView[]
  unavailable: string[]
}
interface BusBackplaneStatus {
  enabled: boolean
  healthy: boolean
  managed: boolean
  mode?: string
  pid?: number
  instanceId?: string
  fenced?: boolean | null
  error?: string
}
interface BusBackplaneCounts {
  pending?: number | null
  leased?: number | null
  failed?: number | null
  rssFailing?: number | null
  armed: number
  openHopAlerts: number
}
interface BusWakeRunView {
  attemptId: string
  taskId: string
  state: AttemptState
  title?: string
}
interface BusWakeTicketView {
  runs?: BusWakeRunView[]
  feedTitles?: string[]
  ticketId: string
  mailboxId: string
  taskTitle?: string
  projectId?: string
  projectTitle?: string
  reason: string
  priority: string
  state: string
  attempts: number
  availableAtMs: number
  leaseUntilMs?: number
  lastError?: string
  updatedAt: number
}
interface BusMailboxView {
  mailboxId: string
  title: string
  machineId?: string
  presence: string
  wakePolicy: string
  unreadDirect: number
  activeSubscriptions?: number | null
  cursorLag?: number | null
}
interface BusSubscriptionView {
  mailboxId: string
  topicId: string
  cursorSeq: number
  cursorLag: number
  wakeMode: string
  wakeFilter: string
}
interface BusFeedItemView {
  itemSeq: number
  topicId: string
  severity: string
  title: string
  publishedAt: number
  dedupKey: string
}
interface BusWakeGateView {
  gateId: string
  title: string
  targetMailbox: string
  requiredFacts: string[]
  satisfiedFacts: Record<string,string>
  notDuringPresence: WorkspacePresenceStatus[]
  state: string
  busDelivered: boolean
  triggeredAt?: number | null
}
interface BusReviewGateView {
  parentTaskId: string
  workerTaskId: string
  reviewerTaskId?: string
  adapter: Adapter
  currentRound: number
  maxRounds: number
  state: string
  lastVerdictSummary?: string
  updatedAt: number
}
interface BusBarrierView {
  parentTaskId: string
  barrierGroup: string
  totalCount: number
  inFlightCount: number
  inFlightTaskIds: string[]
  shortCircuit: boolean
  ready: boolean
}
interface BusWakeupEdgeView {
  edgeId: string
  fromTaskId: string
  toTaskId: string
  kind: string
  policy: string
  forwardDelivery: boolean
}
interface BusAlertView {
  seq: number
  taskId: string
  alertKey: string
  reason: string
  title: string
  summary: string
  open: boolean
  ticketId?: string
  autoHopCount?: number
  traceId?: string
  msgIds: string[]
  createdAt: number
}
interface RunnerSpoolView {
  machineId: string
  connected: boolean
  sampledAt?: number | null
  busSpoolPending?: number | null
  outboxPending?: number | null
  uncertainApprovalCount: number
}
```

**值域与数据来源**　上述字符串状态原样沿用上游值域，UI 文案不写回数据库。各数据源独立快照，`sampledAt` 为 Hub 本次汇总时间，不声称两库处于同一事务。

| 字段 | 读取、合并与排序 |
| --- | --- |
| `busStatus` | 复用 `BusBridge.Status(ctx)`，它已调用 `GET /v1/healthz`。只探活一次。取 enabled、managed、healthy，由 socket_path/http_url 得 `mode="socket"\|"url"`。从 health 提取 pid（缺省再用托管进程 PID）、instance_id、fenced。健康响应省略 fenced 时按 false，探活失败则未知。只返简短错误，绝不透传路径、URL、Bearer、实例配置或密钥。 |
| `presence`、`counts` | Hub `GetWorkspacePresence`。armed 取全部 armed 数，openHopAlerts 计全部仍 open 的熔断项。三种票数由 daemon 在截断前统计，rssFailing 由 `GET /v1/rss/list?enabled_only=1` 中 consecutive_failures ≥ 3 的源数得出。侧栏不用当前样本条数推断。 |
| `wakeTickets` | 读取下节 `/v1/wake/list` 运行视图，映射 ticket_id 等。reason 为 §3.3.2 四值，priority 为 normal/urgent。批量解析 `task:` 到任务和项目名、`spawn:` 到项目名，缺失则显示原 mailboxId。仅真实任务链接到会话，项目跳 `#/p/<projectId>`。 |
| `mailboxes`、`subscriptions` | 活跃信箱按 mailboxId 排。wakePolicy 为 auto/urgent_only/passive。订阅按 mailboxId、topicId 排，`cursorLag = unread ?? 0`，按信箱汇总 activeSubscriptions 和 lag。不用全局最大 item_seq 减 cursor_seq。 |
| `recentFeedItems` | 取下节全局只读入站摘要，severity 为 info/important/urgent，按 itemSeq 降序。 |
| `wakeGates` | Hub `wake_gates` 全部 armed（created_at 降序），加最近 20 条 triggered（triggered_at 降序）。不漏仍待桥接的 triggered，按 gate_id 去重。JSON 列解码复用 `WakeGateRecord`，Presence 命中由客户端按返回的 presence 和 notDuringPresence 判断。 |
| `reviewGates` | 联结未归档 worker，取 `task_review_gates` 的 active/in_review/revising/escalated，updated_at 降序。reviewer 未绑定时省略 ID，last_verdict_summary 展示前 160 个码点。不返回配置 JSON 或完整 rubric。 |
| `barriers` | 从未归档、`notify_parent_on_finish=1`、`settle_policy='barrier'` 且组非空的 tasks 枚举父与组。复用 `EvaluateChildBarrierGroup` 的只读判定，保留仍有在途或待回传项的组。k = totalCount − inFlightCount，N = totalCount。锁定的 ReviewGate 和活跃下游计入在途，shortCircuit 时 k 可小于 N，ready 不表示已经送达。 |
| `wakeupEdges` | 取 `wakeup_edges.state='active'` 的 delegation/pipeline/root_return，按 created_at、edge_id 排，保留 policy 和 forward_delivery。用 mailboxes 或任务缓存解析端点标题，失败时显示 ID。 |
| `recentAlerts` | 见下文实际事件映射。最近 30 条外加仍 open 的告警，按 alertKey 去重、seq 降序。 |
| `runnerSpools` | 与 Wave 1 机器行同一来源，按 machineId 排，不向 Runner 发额外查询。 |

**告警识别**　`bus.alert` 是产品分类。现有 `internal/store/bus.go::RecordTaskBusAlert` 写 `events.kind='task.blocked'`、`actor_id='bus-bridge'`、`visibility='inbox'`，不能查一个不存在的 EventKind。读取 `payload_json.alertKey/inboxId/reason/title/summary/ticketId/msgIds/autoHopCount/traceId`，按 inboxId 左联 `inbox_items.inbox_id` 得 open。只取 `hop_ttl_circuit_breaker` 与 `wake_ticket_dead_letter`。熔断项按 open 计入 needs-you，死信按票据状态计入 failed。浏览不关闭 inbox。Hub 现有事件不带逐条 no_wake 写回结果，须检查消息本身，不能伪造确认。

**降级**　`--disable-bus` 返回 HTTP 200、`busStatus.enabled=false, healthy=false`，不发 daemon 请求。Hub 侧 presence、门闩、审查、批次、边、历史告警、Runner 信息照常返回。daemon 数组为空，对应 counts 数值省略。`unavailable` 取未能采样的分区名 `wakeTickets/mailboxes/subscriptions/recentFeedItems/rss`，正常为 []。启用但探活失败时保留 enabled、记录健康失败，同样保留 Hub 投影。探活正常而单个读取失败只标对应分区，订阅失败时省略信箱的订阅数与 lag。前端按分区保留旧数据并标过期，不把未知计为 0。围栏可健康且只读。Hub 自身查询失败走 500 `ERR_BUS_BACKPLANE`，不拼造健康快照。

### 4.2 busd 只读补齐与 Runner 采样

在 [busd HTTP server](../../../busd/internal/server/server.go) 和独立 Store 做以下增量。新查询固定走 `WithReadTx`，一次按集合查完，无逐信箱轮询。原调用不带新参数时维持响应和筛选语义。Hub 对 daemon 请求共享本轮 3s 超时，可并发读取不同分区。不要为了查看而 upsert 信箱、同步任务状态、触发 Hook 或修改订阅。

| 端点 | 当前行为 | 新增的最小契约 |
| --- | --- | --- |
| `GET /v1/wake/list` | `host_id/mailbox_id/state` 过滤，handler 固定传 100，Store 按 ticket_seq 正序取最早一页。 | 聚合请求带 `host_id=orbit-hub&view=backplane&limit=50&include_settled=0`。view 模式在同一读事务内先按 host 统计全量三态，再依 pending、leased、failed 组序各取 limit 条，前两组 ticket_seq 升序，failed 按 updated_at、ticket_seq 降序。include_settled=1 追加 acked/skipped 合并的最近 limit 条，同样降序。返回 `{tickets: WakeTicket[],counts:{pending,leased,failed}}`。limit 与 ticketLimit 同范围，该模式不混用 state/mailbox_id。UI 标明样本/总数，历史不挤掉活跃票。 |
| `GET /v1/mailboxes/list?lifecycle=active` | 返回 `{mailboxes}`，无未读计数。 | 加 `host_id=orbit-hub&stats=1`。按 `direct_messages.to_mailbox_id` 统计 `state='unread'`，含静默未读，给每行补 `unread_direct: int`，零也返回。表示物理信箱计数，不能视作经队列核销后的待唤醒数。 |
| `GET /v1/subscriptions/list` | 现有 `ListSubscriptions` 强制非空 mailbox_id，可带 include_inactive，已计算 unread，零时 JSON 省略。 | 给集合查询加显式 `all=1&host_id=orbit-hub`，与 mailbox_id 互斥。联结相同 host 的 active mailboxes，沿用 include_inactive，默认只返回 active 订阅，形状仍为 `{subscriptions: Subscription[]}`。不带 all 时保留必填检查。沿用按 topic、`item_seq > cursor_seq` 且排除 `subscription_consumed_items` 的计数。 |
| **新增** `GET /v1/topics/recent?limit=30` | `POST /v1/news/pull` 即便 `peek:true` 也只给指定信箱已订阅、游标之后的未消费条目，按旧到新排列。 | limit 与 feedLimit 同范围。只读 `feed_items f JOIN topics t ON f.topic_id=t.topic_id`，按 `f.item_seq DESC LIMIT ?`，每条仅取 f 的 `item_seq,topic_id,severity,title,published_at,dedup_key`，返回 `{items:[…]}`。topics 没有 active 列，近期有实际入站即视为有活动，覆盖未订阅或已消费的主题。无需观察者信箱，不调用 pull，不推进任何游标。 |

<a id="peek"></a>
**直达消息检查（新增 Hub 只读入口）**　`GET /api/v1/bus/messages/peek?mailboxId=task%3Alunar&afterSeq=0&limit=20`，必填 mailboxId，afterSeq 为非负整数，limit 1–100。可选 `msgId` 精确定位同信箱单条，允许已读，和分页参数互斥。调用现有 `POST /v1/messages/read`，由 Hub 强制 `{mailbox_id,peek:true,include_read:false,after_seq,limit}` 或 `{mailbox_id,peek:true,msg_id}`。普通分页按 msg_seq 升序，用最后一条 seq 续页。返回 `BusMessagePeekResponse{messages: BusMessagePeekView[],remainingUnread: number}`，行字段为 `msgSeq:number, msgId:string, fromMailboxId:string, replyToMsgId?:string, body:string, noWake:boolean, state:string, createdAt:number`，noWake 来自 `meta.no_wake`。remainingUnread 为该信箱未读总量，不是剩余页数。禁止复用会标读的 Hub `POST /api/v1/bus/read`。明文只在显式查看时拉取，不放入轮询结果或启动快照。

<a id="runner"></a>
**Runner 采样（Wave 1 实施，Wave 2 复用）**

- 现有 `RunnerHelloFrame`、`RunnerHeartbeatFrame` 未报告两项总量。给二者新增 `BusSpoolPending *int` 和 `OutboxPending *int`，JSON 分别为 `busSpoolPending,omitempty`、`outboxPending,omitempty`。TS 各为 `?: number | null`。握手与每次心跳从 Runner 本地只读采样，沿用 `LocalOutbox.CountBusSpool`，另按 `outbox_items i JOIN attempt_cursors c ON i.attempt_id=c.attempt_id WHERE i.outbox_seq>c.acked_seq` 计行数。采样失败省略对应值，不阻塞续租。不拿最大 seq 或尝试次数当待补传量。
- Hub `RunnerGateway` 只接受当前连接和对应 runnerInstanceId，以接收时间标 sampledAt。连接替换丢弃旧实例数据，断开后可保留最近样本并标离线，无样本时省略。Hub 从 `approvals.state='uncertain'` 联结 attempts，按 machine_id 汇总仍需核对的审批（任务未归档且该次仍为最新业务 attempt、状态 needs_verification，排除内部 seal/renew）。审批不明和传输队列独立，不能依据重连或计数归零自动重发批准。
- `MachineView` 新增 `Spool *RunnerSpoolView`（`spool?: RunnerSpoolView | null`），复用 `enrichMachineViews` 暴露给 `GET /api/bootstrap` 与 `GET /api/machines`。机器列表可见时每 15s 刷新。诊断用同一投影，按已注册 Runner 机器列出，排除纯控制器与仅 SSH 路由。无需写一张遥测历史表。

<a id="listeners"></a>
### 4.3 管理接口逐项对接

路径参数逐段编码。未注明创建状态的成功响应为 200。沿用 Hub 的 `{code,message}` 与 busd 原样代理的 `{error}` 两种错误体，前端 API 层读取两者，按字段显示 400，404 刷新失效行，409 重取状态，503 保留草稿。不要从 HTTP 失败猜测未执行并盲目重发。禁止把 HMAC 输入、签名、完整请求体写入 toast 或日志。

| Hub 方法与路径 | 请求、响应与实现边界 |
| --- | --- |
| 现有 `GET /api/v1/bus/presence`、`PUT /api/v1/bus/presence` | `UpdateWorkspacePresenceRequest` → `WorkspacePresence`，均为 camelCase。PUT 写 workspace_presence，非 online 时可镜像到 workspace:presence，所有状态变更均重估 armed gates。修改备注也应重取结果。 |
| 现有 `GET /api/v1/bus/webhooks`、`POST /api/v1/bus/webhooks`、`DELETE /api/v1/bus/webhooks/{sourceId}` | GET → `{webhooks:[WebhookSourceRecord]}`。POST 全量 upsert `{source_id,secret_hmac?,mode,target_mailbox?,topic_id?,fact_template?,enabled,meta?}` → 单个记录，meta 为下节新增。返回 `source_id,has_secret,mode,target_mailbox?,topic_id?,fact_template?,enabled,created_at,updated_at,meta?`。开关重发非敏感配置，省略密钥保持旧值。DELETE → `{source_id,deleted:true}`。 |
| 现有 `GET /api/v1/bus/schedule`、`POST /api/v1/bus/schedule` | GET 支持 `state/owner_mailbox_id/target_id` → `{schedules:[Schedule]}`。活跃传 `state=active`，历史传 `state=all` 后取 completed/cancelled。POST `{action:"create",title,body,rule_kind,delay_sec?,run_at?,interval_sec?,cron_expr?,timezone?,max_runs?,priority,owner_mailbox_id?,target_kind,target_id,meta?}` 或 `{action:"cancel",schedule_id,owner_mailbox_id?}` → `{schedule:Schedule}`。映射 daemon `GET /v1/schedules/list`、`POST /v1/schedules/create`、`POST /v1/schedules/cancel`。返回主键 schedule_id 与 run_count、last_run_at?、next_run_at?、state，时间空缺不当作 0。无 PATCH，重复使用原 ID 不会编辑规则。 |
| 现有 `GET /api/v1/bus/gates`、`POST /api/v1/bus/gates`、`DELETE /api/v1/bus/gates/{gateId}` | GET 可带 `state=armed\|triggered\|cancelled\|all` → `{gates:[WakeGateRecord]}`。POST `{title?,target_mailbox,required_facts,not_during_presence?,wake_prompt,meta?}` → 201 单条。记录另含 `gate_id,satisfied_facts,state,bus_delivered,created_at,updated_at,triggered_at?`。DELETE 返回实际记录，若已 triggered 不得显示取消成功。 |
| 现有 `POST /api/v1/bus/gates/signal` | `{fact,evidence?}` → `{fact,updated,triggered:[WakeGateRecord]}`，前端拒绝空 fact。证据最多 500 码点。updated 为匹配门数，含重复信号更新的证据。一次事务更新所有匹配的 armed 行，满足时切为 triggered，现有桥以 `wake_gate:<gateId>` 幂等投递。 |

<a id="spawn"></a>
#### 直达 spawn 与 Webhook 持久化增量

项目由目标字符串唯一决定。现有 `extractSpawnConfigFromMeta` 接受嵌套 spawn，effort 转入 `config.thought_level`。schedule 和 gate 已能原样携带 meta。统一写法如下（调度用 target_id，其余用 target_mailbox）。

```json
{
  "target_mailbox": "spawn:orbit",
  "meta": {
    "spawn": {
      "machineId": "mac-node",
      "adapter": "codex",
      "model": "example-model",
      "effort": "high",
      "title": "检查构建结果",
      "tags": ["build"]
    }
  }
}
```

- **缺口**　现有 `webhook_sources`、`WebhookSourceRecord` 和 upsert handler 无 meta，immediate 只取已签名入站 JSON 的 `payload.spawn`。新增列 `meta_json TEXT NOT NULL DEFAULT '{}'`，新旧库均覆盖。用协议 `BusSpawnOptions{machineId?,adapter?,model?,effort?,title?,tags?}`（adapter 为 Adapter，tags 为 string[]，其余 string），`WebhookMeta{spawn?: BusSpawnOptions | null}`。Go 可选嵌套对象用指针并按生成器映射。只存和返回这些非敏感字段，沿用 `SecretHMAC` 的 JSON 排除标记。
- 创建、编辑和启停都传当前非敏感全量配置。仅 immediate + spawn 可设 `meta.spawn`，省略 meta 且目标未变则沿用已存值，显式 `meta:{}` 或换离旧目标清除旧配置。**已配置的 spawn 对象整体优先**，忽略入站同名对象，避免混配。历史源未配置时保留签名 payload.spawn 路径。与现有 `mergeAuthoritativeBusMeta` 合并时，身份与信封始终由 Hub 生成。Hub 校验项目、机器和非部署适配器，保留消费端禁止 ssh_deploy 的约束。
- 现有窄入口 `POST /api/hooks/{source}` 验原始 body 的 HMAC-SHA256（`X-Orbit-Signature-256` 或 `X-Hub-Signature-256`，`sha256=<hex>`，上限 2 MiB）。无效签名 401、禁用或不存在 404、超限 413。inbox 用 `/v1/events/ingest` 加 `suppress_wake:true`，immediate 用直达。投递后两者均可产生事实。继续按 delivery 标识或 body 摘要去重。spawn 消费沿用 `bus_wake:<ticketId>:m:<msgId>` / `:f:<itemSeq>` 逐条幂等，保留超长正文 blob 指针。

#### RSS/Atom 与主题订阅

1. **现有 `GET /api/v1/bus/rss`** → daemon `GET /v1/rss/list` → `{sources:RSSSource[]}`。管理页不带 enabled_only，因此禁用项仍可见。读取 `source_id,topic_id,feed_url,title,poll_interval_sec,enabled,last_polled_at,next_poll_at,consecutive_failures,last_error?`。feed_url 唯一，重复 URL 更新已有源，使用返回的 source_id 和 topic_id。
2. **现有 `POST /api/v1/bus/rss`** → daemon `POST /v1/rss/upsert` → `{source:RSSSource,subscription?:Subscription}`。**开关不需要增加端点**。两层均已有 `Enabled *bool`。写 `{action:"upsert",source_id?,feed_url,title,poll_interval_sec,enabled}`。启停必须携带既有 source_id、feed_url、title 和原间隔，仅翻转 enabled，false 不可被 omitempty 吞掉。仅给 ID 会因缺 URL 返回 400，丢间隔会重置为 900。已有源省略 enabled 沿用原值。开关不同时提交 subscribe_mailbox_id，避免改写订阅。停用不删除历史或撤销在途请求。
3. 同一 POST 发 `{action:"poll_now",source_id}` → `POST /v1/rss/poll-now` → `{results:[{source_id,topic_id,status_code?,not_modified?,fetched_items,inserted_items,wake_tickets,error?}]}`。单行操作必须带 ID，空 ID 会抓取所有启用源。指定 ID 允许手动抓取已暂停源，且不重新启用它。
4. **新增 `DELETE /api/v1/bus/rss/{sourceId}`** → **`POST /v1/rss/delete`**，请求 `DeleteRSSSourceRequest{source_id:string}`，200 透传 `DeleteRSSSourceResponse{source_id:string,deleted:true}`。沿用 busd `enterWrite` 围栏，trim 空 ID 为 400，未知 404。单写事务只删对应 `rss_sources`，提交后 `notifyRSSChanged()`。保留 topics、feed_items、订阅与游标、已出票据及其消费记录。确认文案「停止抓取并移除来源，保留主题历史和订阅」，退订单独执行。已删除源的在途回写不能重建源或插入新条目。按 URL 重加时使用新返回的 ID，不自动绑定旧主题。Hub 禁用总线时上述 daemon 管理请求返回 503 `ERR_BUS_UNAVAILABLE`。
5. **新增 `GET /api/v1/bus/subscriptions`** 支持 `mailbox_id?`、`topic_id?`、`include_inactive=0|1`（默认 0）。传 mailbox_id 则走现有 daemon `GET /v1/subscriptions/list?mailbox_id=…`，否则走 §4.2 显式集合查询。Hub 按 topic_id 精确过滤，保留 `{subscriptions:[{mailbox_id,topic_id,topic_kind?,topic_title?,cursor_seq,wake_mode,wake_filter,active,unread?,created_at,updated_at}]}`。用于按源管理和查看保留的订阅，不调用会写入的 ensure。无匹配返回空数组。
6. **复用 `POST /api/v1/bus/subscribe`**。Hub REST 已支持指定非调用方信箱。写 `{action:"subscribe",mailbox_id,topic_id,topic_kind?,wake_mode,wake_filter}`，由现有 `ensureRestBusMailboxIfTask` 解析 task/spawn，代理 `POST /v1/subscriptions/upsert` → `{subscription}`。修改也发完整模式和过滤条件，不带 cursor_seq，保留连续游标与已消费空洞。退订用 `{action:"unsubscribe",mailbox_id,topic_id}` → `POST /v1/subscriptions/delete` → `{ok:true}`，现行行为为 active=0 并清理该订阅的离散消费记录。保留 POST action=list 单信箱用法。Runner delegate 和 MCP 仍绑定调用方自身，绝不开放任意 mailbox_id。

### 4.4 实施验收门槛

| 范围 | 自动化必须证明的结果 |
| --- | --- |
| Wave 1 | 老库含 nmem 迁移后能新增两种锚点，禁新增旧种类。根授权链依次为失败、一次 PATCH、一次原路径重读，切机后旧返回无副作用。跨机器/项目搜索在 LIMIT 前生效。缺报、真零、补传中、审批未知可区分。 |
| Wave 2 读路径 | 构造 100 条以上早期已结票、混合状态和稀疏主题游标。分别请求默认/含历史、非法参数、未鉴权、禁用、fenced、单分区失败。验证全量计数与最近样本。对比前后 direct_messages 的 state/notified_count、mailboxes.last_reminded_at、subscriptions.cursor_seq、离散消费记录和票据状态/租约，无一变化。 |
| Wave 2 写路径 | 在隔离库验证 RSS true → false → true 保留非默认间隔与游标，删除与在途抓取交错，显式跨信箱订阅、退订，HMAC 两模式、签名失败、密钥不回显、重启后 spawn 配置优先级。两扇门同一事实、Presence 阻塞后放行、重复信号只投递一次。 |
| Wave 3A / 3B | 候选与已确认规则同键时核验 release 影响，局部 ACK 不跨未读，回合中回复、最终正文、交付与跳转同时存在。旧 usage 乱序、手动折叠连续两次、跨日节流、短路批次与审核升级均有状态断言。 |
| 3C 租约 | 双会话积压时优先续租，单向静默时在租约到期前重连，过期派发不开工。同实例在扫描前后都能恢复，覆盖在途和离线完成、原会话复用及信箱同步。重启、已有后继或审批不明时拒绝恢复，迟到成功不重复结算，隐藏封存只降级一次。 |
| 3C 回执 | 忙时连收多条，验证零追问、零正文注入。读完后零唤醒，部分读取只合并剩余项。覆盖读取与转空闲竞态、重启重放、无 Hook、主动停止和门控短路，逐条核对无丢失、无双发。 |
| 3C 已读 | 两端用独立存储，一端读到 N，另一端同步消点。离线端补报 N−1、旧快照迟到或清缓存重连均不回退。N+1 到达后旧确认不能消点。分别核对父子会话、Hebi8、参与信箱与直达消息的状态。 |

后续实现每波按改动范围运行 `make gen-types`、`make test`、`make test-bus`、`pnpm --dir web test`、`pnpm --dir web build` 和 A1 真页面验收。构建保持纯 Go，race 测试使用可运行 race 的环境。每次提交前运行 `make check-privacy`。本规格本身不声明上述目标已经上线。
