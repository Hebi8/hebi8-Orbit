# hebi8-Orbit v4 全量 UX 与一等子会话设计定稿（含 v4.1 增量）

> **定稿日期**：2026-11-27（v4.1 定稿：2026-11-28）  
> **覆盖范围**：完整收口 `artboard/orbit-ux-v4` 全部 66 条交互画板审阅结论（总览 / 侧栏 / 已归档 / 全站统一 Composer 与 Lody 微标 / 新建线程 / 会话页与 RightCard / 普通文件夹 / Source Review / 全站单块过程折叠 / 一等子会话 / Hebi8 Git-Tree / 项目设置与网络容灾），并合入 v4.1 体验增量（`#8` Hebi8 移出总览与侧栏未读蓝点、`#1` Agent 单步隔离一键安装与 Orbit 内置登录流、`#3a` 全节点真实延迟、`#3b` 主节点切换受控五态流、`#6+#7` 桌面端后台常驻与 `h8o` CLI 默认已安装态、以及两步配对先 8 位码后 6 位指纹核准）。  
> **Live review** — [A1 appearance and preview specification](./ade-a1-visual-and-preview-spec.md) and the [interactive workbench](http://127.0.0.1:5173/?preview=1#/).
> **前序基线与覆盖关系**：
> - 本规范承接 [ux-design-spec-v2.md](../../archive/ux-design-spec-v2.md) 与 [peer-mesh-and-v3-spec.md](../../parked/peer-mesh-and-v3-spec.md#五逐页-ui--交互修正规范融合全部-17-条-ryugi-批注与-lody-输入框习惯) 的低刺激视觉基座；**凡与 v2/v3 旧条目存在差异之处，一律以本 v4 / v4.1+ 最终定稿为准**。
> - 历史确立背景参考：[ux-subtraction-review.md](../../archive/ux-subtraction-review.md)。  
> **Status** — v4 defines the interaction baseline. A1 supersedes the earlier panel treatments and hand-written preview workflow.

---

## 一、总览 Home、左侧栏与已归档页

### 1. 总览页（Home）
- **顶栏极简留白**，桌面总览顶栏右侧仅保留 `⌘K`，移动端在搜索前提供「管道」入口。两端都不重复放置「问 Hebi8」与「新建线程」按钮。
- **明确排除 Hebi8（v4.1 · `#8`）**：总览列表（含桌面端与移动端）**明确过滤排除 Hebi8 / PA（`_pa`）线程**，仅展示项目会话与自由对话线程；Hebi8 由独立一级主导航入口承载，避免与常规任务列表重复混杂。
- **紧要行视觉语义**：紧要/需处理会话行采用 **`9px` 圆角行 + `2.5px` 扁平纯色左侧弧形贴边**（**严禁发光或模糊光晕 box-shadow**），深/浅色模式与移动端保持统一克制扁平风格。
- 延续 v2 紧凑单行标题列表与低刺激行尾单槽 `StatusMark`（`failed > approval > running > ready > resting`，静息纯留白）。

### 2. 左侧导航栏（Sidebar）

> [ADE Wave 2 方案 A](ade-roadmap-and-pipeline-spec.md#nav) 的「管道」共用一个入口，默认打开待处理，另有自动化、运行记录与诊断，子会话树的方案 A 展收规则不变。

- **Desktop fixed top `.quick` (3 items) + scrollable secondary entries**: Fixed top navigation keeps `新建线程` (`⌘N`) · `Hebi8` · `管道` (`14×14` single trailing slot: dead letters or enabled RSS/GitHub source failing `>= 3` times > unresolved loop alert > blank, independent of the task tree). Directly below `管道` at the top of the scrollable `.projects` container (with zero horizontal divider line), `总览` and `产物` scroll away naturally along with the project and session list.
- **侧栏会话行单槽位待命微标 `armed`**：每行尾部严格保持最多 1 个 `StatusMark` 槽位，优先级为 **`failed > needs-you > running > ready > armed > null`**。仅当会话无更高优先级状态且无未读通知点、且绑定了活跃定时调度 / 唤醒态外部订阅 / 待命门闩时，显示极轻静态 `Clock` 微标（`var(--faint)`，零动画/零胶囊/零发光）并在 tooltip 中给出直观提示（如 `挂有 1 项定时 · 下次 HH:MM`）；严格遵守父子会话方案 A 条件状态穿透（父分支收起时子会话 `armed` 按最低优先级上浮，展开时父行仅展示自身状态）。
- **移动端保留 4 个底栏入口**，依次为 `总览` · `Hebi8` · `产物` · `新建`。总览顶栏搜索前提供「管道」，进入后底栏无选中项，点总览直接返回。
- **`Hebi8` 导航项同构单槽 `StatusMark`（v4.1 · `#8`）**：在不增加任何新导航项与数字角标的前提下，在左侧主导航 `Hebi8` 项右侧放置与普通会话行完全同构的 `14×14` 单槽 `<StatusMark />`（`failed > approval > running > ready 6px 蓝点 > resting 留白`）：
  - 当 Hebi8 在后台完成新回复或存在未读结果时，显示克制的 **`6px` 未读蓝点（`ready`）**；
  - 点击进入 Hebi8 视图后，自动标记已读并消除蓝点（恢复纯留白 `resting` 态）；
  - 移动端底部导航 `Hebi8` Tab 同步展示极克制未读蓝点，切入后自动消点。
- **Sidebar footer (`设置` & `已归档`)**: Bottom-left `.sfoot` exposes direct icon buttons for `设置` (`Settings`) and `已归档` (`Archive`) alongside the workspace status button on both desktop and mobile (theme switching stays in Settings and `⌘K`).
- **Proximity hierarchy, active/pinned filtering & leading-slot Pin**:
  - **Zero horizontal divider lines** inside the sidebar scroll list: groups separate strictly via Cuvii proximity spacing (`15px` between project groups, `2px` between project header and threads, `24px` before unpinned unbound sessions without any `"自由对话"` group header) under a `项目与会话` micro-header (`#/projects`) with a trailing `+` add-project button;
  - Idle unpinned projects stay hidden from the sidebar by default; pinned projects (even with 0 active sessions) and pinned individual unbound sessions float to the top;
  - Project rows differentiate Git repositories (`GitBranch`) vs plain folders (`Folder` rail) in their leading icon slot and swap to a `Pin` toggle on hover; unbound root session rows align with project session indentation (`8px` + `18px`) and expose an individual `Pin` toggle in their leading blank gutter on hover.
- **会话行悬停原地两步归档**：
  - 彻底取消会话行悬停 `···` 二级菜单；
  - 悬停时行尾直接浮现**归档图标按钮**，执行**两步原地确认**：首次点击切为红色确认态，再次点击直接归档并弹出可撤销 Toast；点击外部区域自动复位取消确认态。

### 3. 已归档页（Archived）
- 桌面工具栏依次显示搜索框、项目、执行机器和排序下拉菜单（最近归档 / 最近活跃 / 按名称）。按最后一次执行的机器筛选，历史机器缺失时显示 ID。选中的项目和机器各有可清除的标签。窄屏让搜索框和标签换行。归档不覆盖会话原始活跃时间。
- 下方保持**扁平化归档会话列表**，支持一键恢复与删除。

---

## 二、全站统一 `Composer` 与 Lody 风格单一微标

### 1. 全站输入区底栏统一顺序（桌面 + 移动端）
全站所有输入区（新建线程、主会话、分屏子会话抽屉、完整子会话页、Hebi8、普通文件夹会话、Source Review 右栏与移动端）底栏统一采用同一左对齐控件顺序：

```text
[媒体] · [Agent] · [Model] · [Effort] · [权限图标]       [○ 百分比微标] [发送/停止]
```

- **多媒体附件上传与 `@` / `/ref` 行内对话引用**：
  - 桌面端左下角原 `[🔗 引用]` 按钮收口替换为 **`[媒体]`** 附件上传入口（移动端 `< 768px` 配置面板同时保留「媒体与文件」与「上下文引用」）；输入框支持 `Cmd/Ctrl+V` 剪贴板粘贴图片/文件、拖拽文件到输入区与文件选择器多选上传（单条最多 8 个、单个上限 32 MiB，SHA-256 `HEAD` 去重 + `PUT /api/blobs/{sha256}`，`?preview=1` 纯内存零网络请求）。
  - 草稿态以可移除缩略图/文件芯片展示并持久化于 `composerDrafts`：图片在草稿区以 **`68×68px` 纯图方片 + 右上角 `×`** 呈现（文件名与体积收敛至悬停 `title`，点击打开全屏灯箱），非图片文件保持紧凑图标+名称+体积胶囊；存在附件时即使纯空文本也允许发送，且运行中强制关闭文本型回合内注入（`canInjectInTurn = false`），避免附件被纯文本通道吞掉；已发人类气泡（`.it.u`）与排队气泡（`.qb`）统一通过鉴权 `blobCache` 展示，图片在对话流中以 **`max-width: min(360px, 82%)` / `max-height: 280px`**（`border-radius: 11px`，2 张及以上自动双列网格）扩大呈现，与紧凑文件/原声胶囊拉开视觉区分。
  - 对话上下文引用（`refIds`，最多 6 个）改由输入区行内 **`@<关键词>`**（句首或空白后触发，仅检索对话上下文）与 **`/ref`** 斜杠命令触发检索，选中后切换引用芯片并干净剥离触发词（保留 `TaskRefChips` 展示与移除）。
  - **按需会话级 `@mcp:` 挂载**：`@` 菜单同时检索目标执行节点 `<configDir>/mcp.json` 上报的 `availableMcps`（输入 `@mcp:` 专筛 MCP 候选，裸 `@` 在「注入 MCP」分组并列展示）。选中 MCP 后剥离触发词并保持 **`Composer` 零额外芯片、零高度增长（`Δheight = 0px`）**：已有会话立即调用 `PUT /api/tasks/{taskId}/mcps` 更新挂载并在运行中存在挂载差异时禁用回合内直注（自动落为下轮排队）；`/new` 新建线程态将待挂载 MCP 暂存于草稿并在 `.nt-ctx-right`（`Worktree` 旁）展示克制可移除微标。
- **权限模式纯图标紧贴 `Effort` 右侧**：整体靠左贴齐，既不放最左也不甩到发送键旁。
  - 普通模式（`Ask` / `Auto` / `Plan`）使用不同**灰色几何图标**区分；
  - 高放权模式（`YOLO` / `Full`）使用**琥珀黄警示图标**；
  - 点击展开菜单时展示完整模式名称与说明。
- **空输入真实禁用态**：空闲且无文本/多媒体附件/待发批注时，发送键为真实 `disabled` 状态（不可误触）。

### 2. Lody 风格单一圆环 + 百分比微标
- 将原分散的上下文与额度指示合并为发送键左侧的**单一 `14px` 细圆环 + 百分比微标按钮**：
  - **新建线程页**：默认显示 **Agent 额度**（如 `86%`）；
  - **活跃会话 / 子会话 / Hebi8**：默认显示 **当前对话上下文占用**（如 `38%`）；
  - 低余量 / 高占用时转为琥珀色提示。
- **点击向上弹出统一详情浮层**（不被父容器裁切）：同屏清晰展示当前对话上下文（token 占用/上限；新建态为 `0 / 上限 · 新会话`）以及 `5 小时 / 7 天` 各自 Agent 额度与重置时间；点开浮层时按当前选中的在线机器与 Agent 自动懒刷新实时额度（Runner 闲时不跑周期额度轮询）。

### 3. 分屏主/子 `Composer` 严格等高与同构红线
- The main and child sessions share one `Composer`, the same open canvas and top filament, identical placeholders and the same icon-only send, stop and queue controls. A split uses a continuous line across the resize handle. Night rest also keeps both rails aligned.
- 左右并列分屏时，两侧底部输入区必须**严格等高、顶线水平齐平（`Δtop = 0px`、`Δheight = 0px`）**，中间可拖拽分隔条底部补齐 **`1px` 连续顶线**，左右底栏构成一条完整连续的基准线；抽屉较窄时仅对长标签做单行溢出省略（`text-overflow: ellipsis`），绝不折行撑高。

---

## 三、新建线程页（New Thread）

- **Unified environment selector (zero mode tabs)**: `/new` omits `项目 / Hebi8 / 对话` tabs (`Hebi8` is accessed directly from primary navigation) and merges project/part selection with `自由对话 · 不绑定项目` in a single `.nt-ctx-bar` dropdown (`0px` vertical shift), defaulting on global `⌘N` / `新建线程` to the current or most recently used project/unbound environment.
- **项目轨右侧开关固定文案**：统一写直白小字 **`Worktree`**，仅通过开关亮/暗态表示是否开启，不再随状态来回切换文字。
- **左下附件与引用**：保留 `＋ 附加参考`、左下 `[媒体]` 附件上传以及行内 `@` / `/ref` 对话引用入口，且**提交创建会话后自动清空已选参考与媒体芯片**，避免残留到下一次新建。
- 新建与右栏共用链接、文件、h8s 决策、h8c 原片四项菜单，支持方向键选择和 Esc 返回。来源显示标签，可复制完整引用。历史 nmem 只读。含旧引用的草稿在移除或重选后才可发送，创建失败保留草稿。

---

## 四、会话页、IDE 下拉、普通文件夹、Source Review 与过程折叠

### 1. 会话顶栏与紧凑可折叠右侧栏（`RightCard`）
- **会话顶栏极简化**：
  - 从 IDE 按钮移除 `ssh <alias>` 文字，仅保留 IDE 图标与名称；
  - 从主/子会话顶栏移除代码变动（`+N −M` / `Checkpoint`）按钮；
  - 删除父会话顶栏的子会话下拉入口（详见第五节）。
- **紧凑可折叠 `RightCard`**：
  - 代码变动（`+N −M` / `Checkpoint` 入口）统一移入右侧栏 `RightCard` 顶部；
  - `RightCard` 内各区块（`代码变动` / `Artifacts` / `协作子会话` / `定时与唤醒` / `生效决策与连续性` / `已挂载 MCP` / `工作区与来源`）标题栏均支持**点击展开/收起**（配 `⌄ / ›` 轻箭头），收紧整体宽度、内边距与行高，同时保留顶栏整栏收起开关；
  - 当会话 `runtimeConfig.mcps` 非空时，`RightCard` 自动显示紧凑的 **`已挂载 MCP`** 区块（空时完全隐藏），每行展示等宽 MCP 名称并在非只读态提供行尾 `×` 卸载按钮（直接调用 `PUT /api/tasks/{taskId}/mcps`）；
  - 当当前会话绑定了活跃定时调度、唤醒态外部订阅或待命门闩时，`RightCard` 自动呈现紧凑的 **`定时与唤醒`** 区块（展示规则与 `下次 HH:MM`、在非只读且未归档态对定时调度、主题订阅及待命门闩均提供原地两步确认操作——`取消定时 → 确认取消`、`取消订阅 → 确认退订`、`取消门闩 → 确认取消`——并在底部提供低刺激的 `在管道中管理 →` 入口）。

### 2. IDE 下拉菜单（`VS Code` 默认置顶、全局偏好同步、本机直开与原位铅笔编辑 SSH 别名）
- 默认编辑器统一为 **`VS Code`** 且处于选项首位（基础顺序 `VS Code` / `Cursor` / `Antigravity` / `Zed`）；菜单按 `orderedIdeOptions(scheme)` 将当前生效编辑器动态置顶。
- 切换编辑器时立即更新本地状态与 `localStorage`，非预览态同步调用 `PATCH /api/network/settings` 持久化 `preferredIde`（并由 `GET /api/bootstrap` 的 `setup.preferredIde` 下发同步），避免多浏览器与桌面端网关端口隔离丢失记忆。
- 桌面端 `h8o-client` 在本地 Runner 启用时向网关 `index.html` 权威注入 `<meta name="orbit-local-machine-id">`（viewer-only 不注入），并在 `/api/local-ide/open` 与原生桥对同机自连接 SSH 请求（`targetMachine == localMachineID` 且路径本机存在）自动降级本地直开；纯浏览器经远端域名访问本机时，下拉菜单 SSH 区域底部提供克制的单行动作 `设为当前本机（直接本地打开）` 一键认领本机身份。
- 删除菜单中多余重复的当前 SSH 别名展示行，且默认**不展开任何别名输入框**；在现有 `SSH · <name>` 后直接紧跟**铅笔编辑图标**，点击铅笔后在原位切换为行内输入框（支持保存 / 取消），完成或取消后立即收起还原。

### 3. 普通文件夹变更条
- 宽度拉至与会话正文**完全同宽（`100%`）**。
- 改为**通透无灰底填充 + 细边框 + 中性左轨**，与用户输入气泡观感彻底拉开，不撞色。
- 删除多余的「收进 Artifacts」按钮；展开后逐文件显示 `+N −M` 与下载图标。
- 文件列表 `.fc-list` 限制最大高度并内部滚动（`max-height: 176px; overflow-y: auto; overscroll-behavior: contain;`，约展示 6.5 行，半行露底自然提示可滚动），顶部 `.fc-hd` 始终固定可见。
- 展开/折叠状态按会话 `taskId` 持久化记忆（`localStorage` `orbit.folderChangesCollapsed`，保留最近 200 个会话）；折叠后同一会话现有及后续新轮次的变更条均默认保持折叠单行态。

### 4. Source Review 审阅浮层
- **任务级实时 Worktree 直接代码审阅**：Source Review 直接面向任务活 Worktree（及只读镜像回退）计算差异，废除旧版 `v1..vn` 交付版本下拉与逐交付审阅状态；支持 **`统一 / 分栏`（Unified / Split）** Diff 切换（分栏模式完整保留批注范围高亮），顶栏提供 `IDE` 直拉入口。
- **主会话 `本步改动 / 全部累计` 与子会话净改动**：主会话首次 Checkpoint 前仅展示当前改动；存在历史 Checkpoint 后，右栏 `RightCard` 与顶栏分段控件提供 **`本步改动`（`step`）** 与 **`全部累计`（`total`）** 切换（跨基线切换时自动跳过旧基线 `old` 侧行内错位挂载，并保留在左下角待发批注抽屉）。子会话默认直看整段 **`全部净改动`（`total`）**，并在父会话 `RightCard` 的 `.child-relations` 内提供紧凑 `+N −M` 入口（保持 `.frow` 单一尾部 `StatusMark` 不变）。
- **`Checkpoint` 作为推进步界且支持发送前撤销**：点击顶栏 `Checkpoint` 将当前 `HEAD` 锚定为下一步审阅基线；在发送下一条消息前再次点击可撤销，发送消息后即正式锁定。
- **右侧会话栏关闭键改 `×`**：取消语义模糊的「全屏会话」按钮，改为直观的 `×` 关闭图标，点击直接退出分栏返回全宽会话。
- **行内批注全宽自适应**：代码区行内 Review 评论卡片与回复输入框适应代码区全宽（取消左侧大缩进）。

运行中输入普通追问时，Enter 先送信箱，当前轮未接收则保留给下一轮。排队期间允许编辑、撤回或显式打断。收到后按交付顺序在原回合显示用户气泡，保留原始文字与发送时间。配置变更、引用和批注继续按独立回合发送。⌘↵ 保留立即打断。

### 5. 单轮在场自适应 `Say` + `Detail` 统一双原语、唤醒轨与单块过程折叠
- **统一两层视觉原语（退休独立第三概念 `Response`）**：
  - 全站会话与 `Hebi8 (_pa)` 统一收口为两层视觉原语：**`Say`（`.say-msg-body`）**承载 1–3 句自然口语对话气泡（语音模式下由 TTS 播报），**`Detail`（`TurnDetailBlock` / `.turn-response-card.turn-detail-card`）**承载全宽默认 100% 展开的结构化长内容（表格、代码块、分段拆解、`mermaid`、`orbit-ui`、`orbit-html`，无折叠状态机）。
  - **普通会话与 Hebi8 · 真人在场轮次 / 可行动订阅唤醒**：`human_present` 与 `hebi8_human`（以及 `subscribed_wakeup` 与 `hebi8_patrol`）共用完全一致的 `<turn_presence>` 核心指令正文（仅保留持久化 `mode="..."` 标识），明确解绑 **`Say`（`bus_say(to="user", body=...)`）** 与 **`Detail`（原生流式收尾正文或独立纯 `detail`）**——严禁单次 `bus_say` 同包 `body` + 长 `detail`，亦不在 `Detail` 前置复读式总结 `Say`。短气泡用 `bus_say(to="user", body=...)`（`>=3` 步首拍并行定调、中途关键拐点、语音播报，或无需 `Detail` 的短答复并加 `end=true` 收口折叠尾部寒暄）；Text Mode 下的收尾结构化长内容（表格、代码、分段拆解、`mermaid`、`orbit-ui`、`orbit-html`）直接在回合末尾以原生 Markdown 60ms 实时流式输出为全宽 `Detail`（不包进 `bus_say`，不进 `bus_read` 热待命）；仅中途可视化块或 Voice Mode 伴随视觉块使用不带 `body` 的纯 `bus_say(to="user", detail=...)`（Voice Mode 先单独发 `body` 让 TTS 零延迟起播，再单独发 `detail`；绝不折叠同轮先前的 `detail` 块，亦不在 `<turn_presence>` 中强制输出 `Done.`）。
  - **普通会话 · 订阅态后台唤醒（`subscribed_wakeup`）**：当用户已订阅该会话（`humanSubscribed = true`）且由定时/订阅/回执/总线触发后台唤醒时（排除子会话首轮、Review Gate 系统驱动轮次与显式委派任务轮次），Agent 从用户接收视角判断：无值得打扰的进展时保持零发言静默，且 `AttemptSucceeded` 不推进 `"completed"` 人类通知水线与 Hebi8 未读收件箱；有可汇报进展、异常或需拍板事项时通过 `bus_say(to="user", body=...)`（或独立纯 `detail`）按需精准通知；前端自动将不被分割线打断的连续静默检查折合为单行 `后台检查 · N 次无新动态`。每轮的 `turnPresenceMode` 在派发时持久化锁死于 `attempts` 表，事后开关订阅铃铛绝不改变历史轮次渲染。
  - **全站系统通知收敛与去页内浮层**：彻底移除后台/其他会话新消息的页内顶部 Toast 浮层（页内 `<Toast />` 仅服务于复制、保存、请求报错等主动操作反馈），统一走系统原生通知（桌面端 `h8o-client` 优先走 `OrbitDesktop.ShowNotification` 原生 OS 通知并支持点击聚焦直达目标会话，普通浏览器走 Web `Notification`）。订阅通知水线严格收敛为仅用户点进会话页可直接看到或需处理的三类事件：非空可见 `Say` / `Detail`（`reply`）、独立于 `bus_say` 的非空标准回复（`completed`，以 `bus_say` 收口或无面向用户正文的轮次不重复/空弹）、以及真实阻塞中的审批/提问卡（`action_required`）；后台失败/租约过期保留 `StatusMark` 与 `task_blocked` 收件箱但不弹系统通知。
  - **普通会话 · 无人值守轮次（`unattended`）**（子会话首轮、Review Gate 驱动、显式委派及未订阅会话后台唤醒且无中途人类插话）：不发碎碎念 `Say`，保持 `[单行唤醒/入站轨] -> [单块折叠过程] -> [共享 TurnDetailBlock 全宽展示]`；若运行中途收到人类消息插话进场，立即动态升级为 `bus_say(to="user", body=...)` 实时同步 + 回合末尾流式 `Detail` 模式。
- **时间线子会话历史锚定与右侧时间轴统一**：
  - 子会话折叠块严格按 `resolveChildAnchorAttemptId` 锚定：`delegatedByAttemptId` 命中则绑定对应轮次，否则按 `startedAt <= child.createdAt` 就近锚定到历史诞生轮次（回退首轮），绝不挂到 `isLast` 随后续轮次沉底；Review Gate 首次派生 `reviewer` 时自动继承 `worker` 的 `delegatedByAttemptId`（或回退父任务最新轮次）。
  - 非 PA 的 `.turn-response-card` 底部右侧补齐低对比等宽时间戳（`.turn-response-time.mono`）；`WakeupRail`、`InboundCommRail` 收起态与 `ProcessGroup`（左轨内边距 `10px`，右侧 `[.proc-timer.mono] [.proc-chev]` 与 `.comm-trail` 对齐）统一将时间/耗时对齐至右侧同一纵向视觉轴线。
- **视觉主次反转、全会话左侧 `Say` 头像、紧凑内嵌时间戳、跨日日期胶囊与智能引用条**：
  - **`Say` 左对齐柔和对话气泡与全会话段尾头像**：彻底去掉 `"实时"` 与 `"答复"` 标签及厚重强调底色框（仅迟到补录保留 `"迟到记录"`），`.say-msg-body` 采用左对齐 `fit-content` 柔和气泡（`color-mix(in srgb, var(--raised) 78%, var(--panel))`、`1px solid var(--line2)`、零发光阴影；桌面主列 `max-width: 68%`、常规 `82%`、移动端 `92%`），时间戳（含 ` · 已编辑` / ` · 已打断`）收敛内嵌至气泡右下角。全站所有会话（普通会话、订阅会话、语音会话与 `Hebi8`）中，不被人类输入、全宽 `Detail` 卡、过程折叠块、日期分割或 `>= 5 分钟` 间隔打断的连续 `Say` 气泡收紧至 `4px` 间距并配分组圆角，仅在每段最底部一条 `Say` 气泡的左侧外边距留白槽（桌面端不挤压 `760px` 正文宽度；移动端与窄抽屉为不裁切的弹性左槽）锚定一次 `28×28` `<CompanionAvatar />`。
  - **跨日日期分割胶囊（`.tl-date-divider`）**：每当跨轮次或单轮内部的有效正时间戳跨越本地自然日边界时，居中插入克制的日期胶囊（`今天` / `昨天` / `M月D日` / 跨年 `YYYY年M月D日`，`role="separator"`）。
  - **TG 风格内嵌引用条（`smart_non_adjacent`）与 `inp_*` 锚点绑定**：取代旧的 `"查看引用"` 胶囊；在气泡顶部内嵌 `2.5px` 强调左轨 + 发送者 + 单行摘要的 `<BubbleQuoteBar />`（点击定位并 `.is-anchor-flash` 高亮），并遵循 **`smart_non_adjacent`** 策略——当回复紧邻上一条可见消息且中间无穿插气泡时自动省略冗余引用条；同时将触发追问轮次的 `inp_*` 绑定至 `.it.u[data-input-id]`，确保跳转不丢锚点。
  - **`｜` 折叠界面提交与划词 `+ 引用要点`（零新增后端表）**：前端确定性解析 `[界面交互操作]` / `[界面交互调整]` / `[引用要点]` 结构化段落：纯 UI 点击/同步提交收敛为单行 `｜ 界面选择 · <摘要> HH:mm ✓/✓✓` 可展开细轨（不渲染整块对话气泡）；混合正文与界面调整/引用要点时剥离原括号标记，在 `.ub` 顶部收折为 `｜` 折叠条（展开可逐项查看或点击定位原消息）。在可写会话的助手 `Say` / `Detail` 正文上划选非空文本时，弹出轻量 `+ 引用要点` 浮钮，点击暂存至会话级 `Composer` 芯片（`已划选 N 处引用要点`，可展开/逐条移除），发送时自动拼装 `[引用要点]\n> <摘录> (ref: <sourceEventId>)`。
  - **`Detail` 共享全宽表面（`TurnDetailBlock`）与前端强制升格硬门禁（`shouldForceDetailSurface`）**：普通会话与非语音 `Hebi8 (_pa)` 的收尾原生流式 ACP 正文以及 `bus_say.detail`（含紧贴 `Say` 下方的附着态 `.is-attached` 同样补齐底部右侧时间戳与编辑/打断标记）均共用同一全宽低刺激 `TurnDetailBlock`（`.turn-response-card.turn-detail-card`，`1px solid var(--line)` 细边、`color-mix(in srgb, var(--raised) 52%, transparent)` 微底色、`10px` 圆角、`14px 16px` 内边距、零发光阴影、零折叠开关；仅原生语音轮次的短回退 `msg` 保留 `.say-msg`）。前端 `shouldForceDetailSurface(text)`（`web/src/lib/segments.ts`）作为零后端改动的纯确定性门禁，凡 `bus_say(body)` 或语音态非迟到 `msg` 命中以下任一条件即自动升格为全宽 `TurnDetailBlock`（`isBubble: false`，零窄气泡包裹；若同时带有 `detail` 则双块全宽衔接展示，完整保留 `replyTo` 引用跳转、`editedAt`/`data-interrupted`、`查看运行/推理` 触发器及 `Hebi8` `#/t/<taskId>` 跨目录跳转卡）：超过 `280` 个 Unicode 码位、非空行数 `>= 5`、存在 `#`–`######` 标题、GFM 表格（分隔行或连续两行 `|...|`）、```` ``` ```` / `~~~` 围栏块、水平分隔线、`>= 4` 行列表项或 `{{ui:` 行内控件。
  - **Inline `ReactionBar` retired**: Hover reaction capsules, `POST /api/tasks/{taskId}/reactions`, and the two-phase reaction outbox are retired full-stack (historical `bus.reaction` event rows remain parse-safe in timeline projections).
- **唤醒彻底退出真人 `.u` 气泡（全站统一）**：`.u` / `.u-injected` 严格只渲染真人原话；一切总线/系统唤醒（`timer`、`direct_message`、`feed_alert`、`wake_gate` 等）统一渲染为低刺激单行可展开 **`WakeupRail`**（`1.5px` 细左轨 `<details>`，按类型显示 `定时唤醒` / `消息唤醒` / `订阅唤醒` / `门闩唤醒` / `事件唤醒` + 清洗掉样板头后的单行摘要与时间）；子会话及非人类创建的委派首轮渲染为委派入站轨。
- **单块过程折叠与回复选择一致性**：
  - 每回合只保留一个过程入口（遇到回合中途人类 `.u-injected` 插话则分段）。思考、工具、过程文字和收尾短句按时间顺序合并，回合结束自动收起，重开后刷新保持选择。历史正式答复永久可见。
  - 前后端严格保持同一回复选择契约（不再为普通会话与 `Hebi8` 维护分支折叠逻辑）：在同一人类输入纪元内，回复优先级为 `finalSay > finalText > prose > say`——显式 `bus_say(end=true)`（`final_answer`）及其本纪元 `end=true` `edit_of` 锁定本纪元并折叠尾部原始 ACP 寒暄；非终态 `bus_say` 与本纪元非打断 `edit_of` 清空先前的 `prose`/`finalText`，且在存在本纪元 `say` 时任意工作边界（`acp.tool_call`、`acp.thought_batch`、`acp.compact_done`、非人类 `queue.updated`）同样清空工具前散落 `prose`/`finalText`，从而既防止中途杂念在 `Done.` 收尾时反超 `say`，又让回合末尾的原生 Markdown 正文自首块起 60ms 实时流式呈现为全宽 `Detail`；针对人类输入前旧气泡（`target.seq < epochStartSeq`）的跨输入 `edit_of`（如带 `~~删除线~~` 的旧话勘误）仅原地更新旧气泡与回退锚点，绝不抢占本轮新回复或折叠输入后的新正文；`edit_of` 载荷省略 `detail` 键时保留原有 `detail`（仅显式传入空字符串或空白 `detail` 时清空，`viewCache` 缓存快照同步保留 `detail` / `editedByAttemptId` / `interrupted`）；仅匹配大小写无关的独立 `Done` / `Done.` 静默收尾词一律静默折叠（不吞 `"OK"` / `"Yes"` / 数字等真实短答复）；出现回合中途人类输入时开启新候选纪元，仅在输入后无任何新回复时回退到输入前候选；存在 `replyEventIds[attemptId]` 时严格按锚点匹配（若历史持久化锚点误指 `Done.` 则自动跳过并回退恢复本纪元 `bus_say` 锚点，真实非 `Done.` 历史锚点继续完整保留），不提前把分页前缀标成结果。
  - **流式过程组、单轴展开与有界详情查看**：
    - **外层收起姿态与简洁标题**：运行中默认保持外层折叠，首排展示轻量单色旋转指示 + 当前活动步骤标题（或 `思考中…`）与右侧 `[异常重置/耗时/箭头]`（彻底移除 `读 3 · 改 1 · 命令 2` 计数串），次排展示最新完整有效思考段落（跳过 agy 占位句与未闭合标题）；完成后收起标题精简为 `思考 · N 步` / `N 步操作` / `已思考` / `进展`（与右侧 `Hebi8RunInspector` 同步）。
    - **单轴直展与纯单色微图标**：展开外层过程块（或在 `Hebi8RunInspector` 中查看）时，所有思考与进展文字按时间序**直接完整展开**为 Markdown 正文（不设逐条思考折叠与「展开全部思考」按钮，且保持 `orbit-ui` / `orbit-html` 静态惰性）；工具行取消中文动词列与左侧箭头，统一采用 `14px` 纯单色 `13px` Lucide 微图标槽（`FileText` / `FilePen` / `Terminal` / `Search` / `Globe` / `GitBranch` / `Wrench`），全部正文左缘与图标左缘严格对齐至同一 X 轴（可点行使用 `-6px` 水平负出血悬停底色），展开箭头统一位于行尾右侧，展开子面板（连续读取合并为 `已读 N 个文件`、行内代码差异、命令输出、工具参数/输出）与工具文字左缘（`22px`）齐平。
    - **点击查看有界详情与优先 Orbit 内预览**：Runner 侧对 `acp.tool_call` / `acp.tool_call_update` 提取有界结构化详情（`kind` / `locations` / `command` / `exitCode` / `diff` & `diffStats` / 非读工具 `output` / `args`；成功读文件严禁把文件内容写入事件流）。左键点击读取文件行或编辑行「预览文件」优先在 Orbit 内打开 `FilePreviewModal` 并定位行号（右键保留 `FileContextMenu`）；编辑行展示 `+N −M` 并支持点击展开行内差异；命令行等宽展示命令、仅在非零退出时行尾弱化标注 `exit N`（零红色错误提示框）并支持点击展开可滚动输出与复制；历史无详情行保持静态无死箭头。`acp.compact_done` 与历史已完成 `session.rollover`（`status === "done"`）继续展示静默时间线标记，已处理审批不附在回答末尾。
- **独立人类气泡与全站统一 `✓` / `✓✓` 回执（退役语音合并与「已并入」）**：
  - **全站统一独立气泡与内嵌回执**：退役连续语音气泡拼接合并与外部 `"· 已并入"` 文案。所有人类发送、回合内注入与排队待发消息（含文本与语音）均保持独立右对齐气泡，连续同发言人气泡收紧至 `4px` 间距并采用分组圆角；每条气泡右下角内嵌等宽 `HH:mm` 与 Telegram 风格单/双勾回执——单勾 **`✓`**（`var(--muted)`，`data-read-receipt="sent"`）表示待发/未派发排队中（保留悬停打断/编辑/排序/撤回），被模型读取或已派发/回合内并入后即升为双勾 **`✓✓`**（`var(--accent)`，`data-read-receipt="read"`）。
  - **语音对话态隐藏内联推理与右侧按需 `<Hebi8RunInspector>`**：所有语音轮次（`attempt.voiceMode`、`voice_prewarm` 或含 `voiceMode` 回合内输入）以及当前会话纯语音通话开启期间，隐藏主对话流内的 `<ProcessGroup>` 与 `.it.running`（运行中展示带左侧头像的左对齐轻呼吸打字点气泡，保留 `TurnDetailBlock`、子会话通信轨与审批/表单卡片；通话挂断后后续纯键盘工程轮次恢复标准 `ProcessGroup`），支持**点击 `查看推理`** 或 **长按助手 `Say` 气泡（`~420ms`，位移 `> 8px`/提前松手/右键/点击交互控件/划词选区自动取消）** 在 `SessionPage` 右侧分屏（与子会话抽屉和交互画布互斥）打开共享 `<Hebi8RunInspector>` 查阅本轮思考与工具调用。

---

## 五、一等子会话最终规范（v4）

### 1. 左侧栏方案 A 固化 + 展开稳定性 + 条件状态穿透
- **方案 A 视觉骨架**：保持 248px（窄窗 220px）侧栏呼吸感，彻底废除 `[↳ N]` 粗胶囊与彩色圆点；父行左侧留白槽内放极淡 `› / ⌄` 轻箭头（悬停、展开或子会话活跃时显现），**0px 挤占父标题宽度**；展开子行仅保留 `1px` 细竖线 + `26px` 紧凑纯标题 + 行尾单槽 `StatusMark`。
- **展开稳定性铁律（防列表跳位）**：
  - 进入完整子会话页时，侧栏自动展开其父会话分支；
  - 随后切换到其他会话时，**绝不自动折叠**已展开的子树（防止侧栏会话行上下 Y 坐标位移跳动导致误点与视觉不适）。
- **状态穿透按折叠态严格区分**：
  - **父树折叠时**：子会话最高优先级状态（`failed > approval > running > ready > resting`）向上穿透汇总到父行尾 `StatusMark`；其中失败子会话的红色 `!`（`failed`）在右侧子会话列表、分屏抽屉与展开子行上始终保留，但一旦用户查看过该失败子会话（`seenReadyVersion >= readyVersion`），即停止继续向上穿透到折叠父会话与总览/项目列表（若后续重跑再次失败推进 `readyVersion`，则重新穿透提醒）；
  - **父树已展开时**：父行尾仅显示**父会话自身状态**，不再重复穿透子会话的审批或异常微标（子行自身已清晰呈现，避免视觉重复）。

### 2. 单层子会话边界（禁止孙会话，最大层级 = 1）
- [Wave 3A](ade-roadmap-and-pipeline-spec.md#wave-3a) 在未归档的普通顶层会话右栏提供行内「新建」，零子会话也可用。审查员由 Hub 在同一父会话下派生。批次进度、审查轮次、前置跳转与只读直达消息预览放在右栏子行标题下，侧栏和右栏的行尾均只保留一个 `StatusMark`。
- 子会话**严禁继续向下派生孙会话**（树深上限锁定为 1 层）。
- 子会话仅支持在**同级子会话之间协作与通信**；抽屉与时间线不再保留任何孙会话面包屑或向下派发入口。

### 3. 精简入口与分屏 / 完整页收口
- **删除父会话顶栏子会话下拉入口**及常驻厚横条 `SubsessionStrip`；统一通过侧栏方案 A 与时间线内的通信轨打开分屏或进入子会话。
- **右侧无遮罩可拖拽分屏抽屉（`340–680px`）**：
  - 单行 **`40px` 顶栏**：左侧为自绘轻标题下拉切换同级子会话（**严禁原生 `<select>`**）；右侧采用直观的 **`Maximize2` 放大图标**（进入完整子会话页）与 `×` 关闭图标；
  - 内含完整子会话对话流、内联审批放行卡片、同构等高 `Composer`（追问 / `⌘↵` 实时打断 / 停止 / 切配置），且与 `Source Review` 切换互不丢失状态。
- **完整子会话页**：
  - `父会话 / 子会话` 直接融进 `PageHeader` 第一行单行面包屑（**严禁叠层 `.parent-crumb-bar`**）；
  - **删除顶栏多余的「分屏」返回按钮**（用户可直接经左侧导航树或顶部面包屑返回主会话）。

### 4. 统一跨会话通信极简方向语言
- 彻底删除「同级会话通信」「跨线程同步」「来自子会话」「已回传摘要」等冗余说明文字与徽标。
- 全站普通会话间的派发、同级协作与子会话回传（`child_result`）统一为同源低刺激细轨：
  - **发出（派发 / 外发消息）**：**`1.5px` 中性灰左轨 + `↗` 外发轻图标** + 目标标题 + 行尾单槽 `StatusMark`（整批均静息时自然收合）；
  - **收到（回传 / `child_result` / 接收消息）**：**`1.5px` 低饱和淡强调左轨 + `↵` 回折轻图标** + 一行摘要（默认折叠，点击展开干净格式化 Markdown，**严禁裸吐 `<pre>` 系统唤醒词**）。
- 底层原生 subagent / swarm 成员仅在元信息末标注极淡纯文本「内置」，抽屉内给单行静默提示条。
- **紧凑 `RightCard`「协作子会话」与总线统一收口（退休 `BoardPanel`）**：
  - 默认展示全部活跃/需关注子会话（处于运行/排队/等待审批或资源态、存在活跃 Attempt、非空 `StatusMark` 或未关闭 `hop_ttl_circuit_breaker` 告警）加上按更新时间倒序的最近 **3** 个已完成子会话；更早已完成子会话折叠至底部单行按钮 `展开更早 N 个已完成` / `收起更早已完成`（切换任务自动复位，`ContextSection` 徽标仍显示真实总数）。
  - 删除子会话行底部的常驻 token 统计行（冷恢复与 token 明细仅保留在行按钮 `title` 悬停提示中）；`ReviewGate` 细字本地化展示为 `审查 R.../N · 已通过 / 已移交终验 / 审查中 / 修订中 / 仲裁中 / 待审查`，已收敛并移交父线程终验的 `escalated` 子会话不再强加 `needs-you` 图标。
  - 彻底退休独立共享消息板面板（`BoardPanel`、`消息板 →` 及 Composer `@member` 看板劫持），所有跨会话异步协作与回执统一经 Session Bus（`busd`）与上述 `↗ / ↵` 通信细轨呈现；打开只读原生子代理流（`WorkerStream`）时隐藏交互式 `Composer` 并展示单行只读提示。

---

## 六、Hebi8 / PA 最终规范

### 1. `Say` + `Detail` 对话流、静默巡检自动折叠与跨目录跳转卡片
- **C2C `Say` + Full-Width Streaming `Detail` & On-Demand Run Inspector**: `Hebi8` (`_pa`) unifies with normal sessions across both primitives: short conversational bubbles render via `bus_say(to="user", body=...)` (with in-place `editOf` updates and ` · 已编辑` timestamps), while concluding native ACP Markdown and detail-only `bus_say(detail=...)` render as always-open full-width `TurnDetailBlock` (carrying the `查看运行` footer trigger, zero collapse toggles, and zero inline `ProcessGroup` or `.running` rows in the main stream; only native Voice Mode fallback speech stays `.say-msg`; a subtle left typing pill shows while live, and tool/thought steps plus hidden background branch receipts open on demand in the right-dock `查看运行` `Hebi8RunInspector`; busy `Composer` keeps direct `Enter` send via `inject`/`queue` with empty-input quiet Stop).
- **连续静默后台巡检自动折叠**：非人类唤醒且全程 `0` 条 `bus_say(to="user")`、无人类插话、无待处理审批/表单/交付物的已完成后台巡检或 `child_result` 轮次，其内部收尾文本自动归入过程块，且不被 `FoldDividerBar` 打断的连续 1 次或多次静默轮次自动聚合为单行低刺激折叠块（`后台巡检 · N 次无新动态` + 时间范围，点击展开查看内部各轮唤醒轨与过程）。
- **Hidden Background Branches (`orbit_spawn_child`) vs Explicit Cross-Directory Jump Cards**: `Hebi8` (`_pa`) can dispatch depth-1 hidden background child sessions (`orbit_spawn_child`) that stay invisible across `Sidebar`, `HomePage`, `ProjectPage`, `ArchivedPage`, project `active_count`/`blocked_count`, `OpenInboxItems`, and jump cards; cross-directory jump cards render strictly for top-level non-PA sessions explicitly linked (`#/t/<taskId>`) in visible non-late `bus_say` (`body`/`detail`) or native `Detail` (`msg`) replies. Automatic Hebi8 turn/token fold and top-bar fold-suggestion nag are disabled (manual `POST /api/hebi8/fold` remains in the tree drawer).

### 2. 日常关闭「书桌」（`Hebi8Desk`）与子分身可拖拽分屏收口
- **顶栏右上单枚克制「书桌」图标**：永久移除输入框正上方的 `.h8-prompt-bar` / `.h8-inbox-bar`，同时收敛原有顶栏多枚工具图标为**单枚「书桌」开关**（`CardIcon`，冷启动始终默认关闭、不持久化开关态；仅持久化内部各层格的折叠偏好 `orbit.hebi8DeskCollapsed`）。图标旁仅保留单一静默提醒位：有未读会话或未解除总线告警时显示扁平计数微标（为 `0` 时隐去）；否则若有活跃/异常委派分身则展示单槽 `StatusMark`；全静息时纯留白、零发光 `box-shadow`。
- **纵向层架式右侧「书桌」（`Hebi8Desk`）**：与可拖拽 `ChildSessionDrawer` 分屏、`Hebi8RunInspector`、`HtmlSurfaceStage` 共享同一右侧互斥槽位（上报 `setRightSlotOccupied`，支持 `Escape` 与背景点击关闭），内部分 4 档可折叠层格（`ContextSection`，默认全展开）：
  1. **「手头委派」**：展示 Hebi8 派出的 depth-1 隐身子分身（沿用活跃/异常置顶 + 最近 3 个已完成 + `展开更早 N 个已完成` 规则；跨项目委派在 `.child-relations` 轻量展示目标项目名，`.frow` 严守 `[标题, StatusMark]` 双子元素与单槽微标）；点击任意子分身直接切入可拖拽分屏 `<ChildSessionDrawer>`（顶栏左侧附 `返回书桌` 返回键，保持主/子 Composer 严格等高与 `TrymenT` 视差联动），且**全局仍严格隐藏于 `Sidebar` / `HomePage` / `ProjectPage` / `ArchivedPage` / `信箱` 与主时间线 `↗/↵` 轨之外**；
  2. **「信箱」**：数据源为 `GET /api/hebi8/inbox?all=1`，层格标题行提供 `全部已阅`，内部展示未解除总线告警（一键 `消除`）与 `未读 / 最近已读` 切换、单行 `已阅` 及直达 `#/t/<taskId>`（不隐式标读）；休眠（`Umbra`）与断连（`Coasting`）下保持可读与跳转，禁用所有写入操作；
  3. **「定时与唤醒」**（按需显现）：复用 `TaskWakeBindingsSection`（`excludeSystemTopics` 自动过滤 `hebi8:inbox`、`workspace:presence` 系统主题），仅当 Hebi8 挂有活跃定时、非系统唤醒订阅或待触发门闩时显现，为 `0` 时完全隐去；
  4. **「脉络与节点树」**：收敛 `GoalTrailPanel`、顶部 `HEAD · 当前活跃段` 的纵向 Git-Tree 及层格头手动 `折叠当前段`，点击节点或时间线 `FoldDividerBar`（自动展开书桌与树层格）在书桌底部弹出可关闭的 `.h8-detail-sheet` 详情面板。
- **单轮「查看运行」子任务直达分屏**：在 `Hebi8RunInspector` 的「后台子任务」列表中，点击任意子任务本体即可切入可拖拽 `<ChildSessionDrawer>` 分屏查看其完整对话、推理与工具过程，同级独立的 `停止` 按钮保持原位可用且不嵌套。
- **主线监听攒批阈值（设置 → 主线助手）**：在 `SettingsCompanionSection` 提供 `监听攒批阈值`（`wakeBatchThreshold`，默认 `3`，范围 `1–20`：`1` 表示每单即醒，`3` 表示默认攒满 3 单或在途监听归零时合并唤醒）。

### 3. 纵向 Git-Tree 上下文节点树（收于书桌「脉络与节点树」层格）
- **标准 `git log --graph` 方向**：**`HEAD · 当前活跃段` 固定置顶，沿左侧主干轨道线越往下越旧**，上方伴随可展开的 `GoalTrailPanel` 目标链。
- **默认全部折叠**：所有历史合并节点打开时**默认全部折叠**。
- **极简节点行**：彻底移除节点顶行冗余的「置顶」徽标与内部节点 ID（仅保留干净的类型标签与段/轮计数）；彻底移除底部无意义的操作提示文字。
- **两类交互清晰分离**：
  - 点击折叠节点旁专门的**展开图标 `› / ⌄`**，沿分支线展开/收起下层原始片段；
  - 点击**节点本体**，在书桌下方弹出可关闭（`×`）的节点详情面板。
- **手动折叠收进层格顶行**：手动「折叠当前段」动作收进「脉络与节点树」层格顶行，且执行折叠后 `HEAD` 轮数归零，防止连续空折。

---

## 七、项目设置、Agent 接入、网络容灾与桌面端生命周期规范

### 1. 项目设置与 Codex 风格目录选择器
- **去掉冗余默认策略**：删除项目设置顶部的默认目录隔离策略切换，仅保留新建线程页的 **`Worktree`** 开关。
- **Part 与路径独立可编辑/可删除**：每个组成部分（Part）及每条设备路径均提供独立编辑与删除按钮；删完某 Part 下的最后一条路径时**保留该 Part 并展示空态**，仅在点击 Part 自身的删除键时移除整组。
- **Codex 风格统一目录选择器**（`+ 添加组成部分` 与「浏览他机目录 / 选择设备目录」共用）：
  - 默认打开服务端返回的 home 或允许根目录。多根设备在设备行和路径栏之间显示可横向滚动的根切换条，按路径分段最长匹配标记当前根。
  - 手输、确认或初始路径越界时可显式授权该目录。休眠禁写，成功后重读一次并等待确认。若本机限制仍阻止访问，提供机器设置链接。
  - 顶部仅保留**单行可点击路径面包屑 / 就地可编辑路径导航栏**（含 `↑` 返回上级与手动输入即时校验）；
  - 下方为清爽的上下目录列表，保证鼠标点选、双击进入子目录与键盘导航（`↑↓ / Enter / Backspace`）的选中路径结果 **100% 一致**。

### 2. Agent 接入去两步化（v4.1 · `#1`，引导页与设置页统一）
- **废除两步安装摩擦**：在首次引导页（Onboarding Step 1）与设置页（机器卡片内 `Agent` 列表）中，彻底去掉「先去终端装全局主 CLI、再回 Orbit 装 ACP 适配器」的两步割裂流程。
- **统一单步隔离一键安装**：
  - 无论目标在线设备是否已在全局 `PATH` 安装主 CLI（涵盖原 `not_installed` 与 `missing_bridge` 两类未就绪态），行尾均直接提供低刺激单步按钮 **`一键安装`**；
  - 在 `Agent` 区块标题旁或引导副文配单行克制说明：**`隔离安装在 Orbit 私有目录，不影响原 CLI`**（纯 muted 小字，不画花哨徽章或警示条）；
  - 点击 **`一键安装`** 后进入行内安装态（`隔离安装至 Orbit 私有目录…` + 禁用态 `安装中…`）；
  - **安装后平滑衔接登录态**：若已复用现有凭证则直接转为 `ready`（版本号 · 模型数 + 绿色 `✓`）；若尚未登录则直接进入 **`已安装，未登录`** 态，原位提供 **`复制登录命令`** 与 **`重新检测`**，检测通过即转为 `ready`；
  - 设备离线时按钮保持清晰禁用态并附 `title="设备离线"`。

### 3. 网络与机器管理、全节点真实延迟与故障接管（v4.1 · `#3a`）
- **全节点真实延迟统一展示**：左下角工作区弹窗（`MachinesPopover`）、设置页「主控顺位」与「机器与 Agent」设备卡片、以及引导页本机卡片，均对**所有在线节点**统一展示真实 RTT（由 Hub 对各在线 Runner WS 连接周期 Ping 测得，对应 `MachineView.LatencyMs` / JSON `latencyMs?: number`，最小 `1ms`，未测或离线省略），彻底消除“仅本机显示毫秒数、其他在线机器只写‘在线’”的割裂感：
  - **`< 60ms`**：低刺激绿（`var(--ok)`），如 `2ms` / `12ms`；
  - **`>= 60ms` 或 `degraded`**：低刺激琥珀（`var(--warn)`），如 `68ms` / `148ms`；
  - **在线首轮探测尚未返回（`latencyMs` 省略 / 未定义）**：优雅回退极淡 `在线`（不硬写 `0ms`）；
  - **离线**：统一显示 `离线 · <相对时间>`（`var(--faint)`）。
- **所有非本机设备完整可管理与两步删除**：点击任意设备卡片（含离线、受限 `worker`、`yaml` 与 `ssh_outbound` 远端节点）均可原位展开管理面板，离线时仍可编辑显示名称、SSH 别名（远端设备）、目录白名单与角色（在线依赖的 Agent 探测/测试/安装按钮在离线时展示清晰禁用态与「设备离线」提示）；除本机 `local_ws` 节点外，所有非本机设备均提供**原地两步确认移除**（首次点击切为红色「确认移除」，再次点击执行删除，点击外部复位）。
- **故障接管横幅可关闭**：顶栏故障接管提示条右侧增加 **`×` 关闭按钮**（读完即可关闭，左下角连接态仍常驻提示；移动端同步）。
- **左下角直连本机图标化与工作区弹窗极简化**：当本机直连本地节点时，去掉「直连」文字，改用简洁的**直连本机图标**（悬停提示「直连本机」）；左下工作区弹窗（`MachinesPopover`）全在线节点展示真实延迟，底部保持紧凑简洁，**不额外堆砌「本机核心后台常驻 · 关窗不中断任务」等自解释描述文案**。

### 3. 添加机器两步递进配对（先 8 位配对码，握手后再 6 位指纹）
- **Step 1（发起配对，默认首屏）**：打开「添加机器」弹窗后选择角色（`完整设备` / `受限节点`），首屏优先突出展示 **8 位一次性配对码**（支持一键复制）以及 **`h8o join <url> <code>`** 一键复制命令，供新设备主动连入；此阶段**不提前展示 6 位指纹**，也不放冗余二维码。
- **Step 2（新设备握手，待核准）**：收到新设备连接握手请求后，自动切入核准阶段，展示待加入设备名称、系统与角色摘要，以及两端 **6 位安全指纹核对** 与 `[拒绝]` / `[批准加入]` 操作（支持返回配对码）。

### 4. Agent 单步隔离安装与 Orbit 内置通用 ACP 登录流
- **单步隔离安装**：首次接入与设置页的 Agent 管理去除“先装全局主 CLI 再装适配器”的两步摩擦，未安装项提供单步「一键安装」并隔离安装至 Orbit 私有目录，不影响系统原有 CLI。
- **Orbit 内置通用 ACP 登录流（5 适配器覆盖 + URL 与多字段表单共存）**：
  - 支持在 `needs_login` 态点击「登录」或在 `ready` 态点击「重新登录 / 切换凭据」（用于切换账号、轮换 API Key 或为 `Pi` / `OpenCode` 添加额外 Provider 凭据）；`ready` 态开启认证卡时绝不立即自动关闭，仅在会话进入 `authenticated` 或外部登录使探针由 `needs_login → ready` 时自动收敛；
  - 点击后在当前详情区**原位轻量展开认证卡**（沿用 `2.5px` 扁平强调左轨，零弹窗轰炸、零阴影）：
    - 存在多种授权方式时提供轻巧分段切换（如 `OAuth` / `API Key`）；
    - OAuth 授权块（**`在浏览器打开授权 ↗`** + **`复制链接`** + **一次性设备码**一键复制）在任意非终态下均可见，**即使进入 `input_required` 或携带结构化 `form` 也保持与表单同屏共存**；
    - 支持结构化多字段 `form`（`text` / `secret` / `select`）并通过 `{ content }` 提交，同时兼容既有 `apiKey` / `code` / `acceptsCode` 交互；所有密钥输入仅暂存内存并在提交/切换/卸载时立即清空；
    - 认证卡右下角保留极淡的次级「终端命令」复制兜底。

### 5. 本机核心与 `h8o` CLI 设置（去自解释副标题 · 默认已安装态）
- 设置页底部「本机核心与 CLI」分组标题保持清爽，**不附带「桌面端 Client 与后台 Core 生命周期解耦」等自解释副标题**；行内保留后台运行态与两步原地确认的「停止本机服务」。
- 桌面端首次启动默认自动安装 CLI 至 `~/.local/bin/h8o`，因此设置页 `命令行工具（h8o）` 行**默认呈现「已安装 ✓」状态**（展示安装路径、版本号与轻量 `h8o doctor` 复制入口）；仅当检测到未安装或已移除时，才呈现「安装 `h8o`」补装按钮。

### 4. 主节点切换（主控交接 · v4.1 · `#3b`）受控交互流
- **极简顺位行结构保持不变**：主控顺位列表不显示排序号数字、不堆砌上移/下移按钮；每行左侧保留极克制的拖拽手柄图标（`GripVertical`），中间展示角色图标、节点名与当前主控/接管轻注，右侧展示真实 RTT 与轻量操作：
  - 仅调整第 2 位及以后顺位，或将**离线 `full` 节点**置顶（`↑ 置顶`）：仅静默更新容灾顺位 `dutyPriority`（离线节点提示「上线后按顺位接管」），不中断当前在线主控；
  - 将另一台**在线 `full` 节点**拖至首位，或点击其右侧轻量按钮 **`设为主控`**：走显式受控交接接口（`POST /api/network/handover`，与仅调序的 `PATCH dutyPriority` 解耦），并在「主控顺位」卡片底部原位展开一条 `2.5px` 扁平左轨面板（无遮罩重弹窗、不破坏行高结构），覆盖完整五态闭环：
    1. **轻确认态（`confirm`，强调色左轨）**：展示 `原主控 → 目标节点`（如 `hub-node → mac-node`），一行简明说明「将安全快照迁移主库并自动重连全部在线节点，交接期间短暂暂停新任务派发（约 2–5 秒）」，提供 **`取消`** + **`确认切换`**。
    2. **活跃任务阻断态（`blocked`，琥珀左轨）**：预检发现当前存在运行中任务时温和阻断（绝不强杀活跃 Agent），列出阻塞会话标题与所在节点并说明原因，提供 **`取消`** + **`重新预检`**。
    3. **交接进行态（`transferring`，强调色左轨）**：锁定顺位行拖拽与操作，低刺激三步静态进度依次推进：`① 冻结原主控写入并生成 WAL 一致快照` → `② 传输快照并在目标节点激活新主控` → `③ 广播 hub.migrated 并自动重连全部在线节点`。
    4. **失败回滚态（`rollback`，暗红左轨）**：若目标节点激活超时或校验失败，自动回滚至原主控并恢复写入，清晰展示失败原因且保证现有节点连接不中断，提供 **`关闭`** + **`重试交接`**。
    5. **切换完成落位态（`completed`，绿色左轨）**：目标节点立即落位首位并点亮主控皇冠图标（`crown`），原主控退居热备顺位，全网在线节点自动重连并刷新延迟；卡片底部展示可点 `×` 关闭的轻提示（如「主控已切换至 `mac-node` · 4/5 台在线节点已自动重连」）。

### 5. 桌面端后台常驻与 `h8o` CLI 入口（v4.1 · `#6 + #7`）
- **严守极简边界**：不新增一级导航、不引入托盘/底栏红绿大胶囊或冗余常驻横幅。
- **Client / Core 生命周期解耦心智模型（`#6`）**：
  - 关闭桌面端 `Orbit.app` 窗口（或仅退出前端窗口）只关闭客户端界面，本机后台 Core（Hub / Runner）与运行中的 Agent 任务默认继续后台常驻运行；
  - 左下角工作区弹窗（`MachinesPopover`）底部仅在本地托管核心运行时追加极淡单行注记（`本机核心后台常驻 · 关窗不中断任务`）；
  - 显式停止后台服务统一收口在桌面端系统菜单栏（`退出并停止后台服务`）及设置页底部新增的轻量两行区块 **`本机核心与 CLI`** → **`后台常驻运行`**（右侧展示 `常驻中` 极淡文本 + 原地两步确认按钮 `停止本机服务` / `确认停止`，停止后可一键 `启动本机服务`）。
- **`h8o` 命令行工具入口（`#7`）**：
  - 在设置页 **`本机核心与 CLI`** 第二行提供 **`命令行工具（h8o）`**：
    - 未安装态：单行说明「安装 `h8o` 至 `PATH`（`~/.local/bin` 或 `/usr/local/bin`），在终端管理任务、子会话与节点配对」+ 低刺激单步按钮 **`一键安装 h8o`**；
    - 已安装态：仅展示路径与版本号（如 `已就绪 · /usr/local/bin/h8o · v0.3.1`）、绿色 `✓` 与轻量 **`h8o doctor`** 复制按钮。

---

## 八、工程落地映射与不可破坏基线

- **主要前端改造落点（`web/src/`）**：
  - `web/src/components/Sidebar.tsx`, `PageHeader.tsx` & `web/src/components/MobileTabs.tsx`：桌面 5 项主导航、移动端一级页 4 个底栏入口（进入会话/项目/管道/归档/设置等二级栈式页或弹起软键盘时自动隐藏底栏并消除双重 `safe-area`，顶栏提供 `<` 返回、侧滑项目会话抽屉与单行按需展开会话信息）、Standalone PWA 清单与动态状态栏配色、**`Hebi8` 导航项行尾单槽 `StatusMark`（未读蓝点与进页消点，移动端底栏同步）**、左下角已归档入口、项目组 `12px` 间距 + `1px` 分隔线 + 文件夹微标 + 会话 `8px` 内缩、行尾两步原地归档、方案 A 展收稳定性与条件状态穿透、左下直连图标。
  - `web/src/pages/HomePage.tsx` & `web/src/pages/ArchivedPage.tsx`：总览顶栏留白 + **明确排除 Hebi8（`_pa`）仅显示项目与自由对话线程** + `9px` 圆角扁平左弧贴边（无光晕）；已归档搜索、项目与执行机器筛选、排序和扁平列表。
  - `web/src/pages/OnboardingPage.tsx` & `web/src/components/AgentList.tsx`：**去两步化单步隔离 `一键安装`**（配私有目录说明、安装中态、安装后未登录直达登录引导 + 重新检测、离线禁用态）与引导页本机实时延迟展示。
  - `web/src/components/MachinesPopover.tsx`：**全节点真实 RTT 分档展示（`<60ms` 绿 / `>=60ms` 琥珀 / 探测中 `在线` / 离线相对时间）**与本地托管核心极淡常驻提示。
  - `web/src/session/Composer.tsx` & `web/src/pages/NewThreadPage.tsx`：桌面端统一 `[媒体] · [Agent] · [Model] · [Effort] · [权限图标]` + 单一 `14px` Lody 圆环百分比微标与向上详情浮层（移动端 `< 768px` 收敛为单行紧凑胶囊输入条 + 底部半屏运行、媒体与引用配置面板）+ 粘贴/拖拽/选图多媒体上传与行内 `@` / `/ref` 对话引用触发 + 空态 `disabled` 发送键 + 无芯片态分屏严格等高同构 + 新建页 `Worktree` 固定文案与提交清芯片。
  - `web/src/session/SessionPage.tsx`, `RightCard.tsx`, `ChildSessionDrawer.tsx`, `Turn.tsx`, `Segments.tsx` and the IDE and folder controls preserve the clean session header, single-level tree, one process disclosure, permanent prose and directional communication rails.
  - `web/src/windows/ReviewOverlay.tsx` & `web/src/windows/CodeReviewPane.tsx`：统一/分栏 Diff + 高亮、`Checkpoint` 发送前撤销、`×` 关闭键、全宽行内批注卡片。
  - `web/src/pages/PAPage.tsx`, `web/src/components/Hebi8Desk.tsx`, `web/src/components/Hebi8Inbox.tsx`, `web/src/components/Hebi8RunInspector.tsx`, `web/src/components/Hebi8LineDrawer.tsx`, `web/src/components/TaskWakeBindingsSection.tsx` & `web/src/session/useSplitDrawerGeometry.ts`: Pure C2C `Say` + full-width `Detail` stream with `editOf` in-place revisions, single default-closed top-right `书桌` drawer (`手头委派` / `信箱` / conditional `定时与唤醒` / `脉络与节点树`), clickable sub-sessions into resizable split `ChildSessionDrawer` (from both `书桌` and single-turn `查看运行`), and explicit-link cross-directory jump cards.
  - `web/src/pages/ProjectPage.tsx`、`web/src/components/DirBrowseModal.tsx`、`web/src/pages/SettingsPage.tsx`：去冗余默认隔离策略、Part/路径独立编辑删除、Codex 风格目录选择器、主控顺位左侧简洁拖拽手柄调序 + **全节点真实 RTT + 主控交接五态受控面板（轻确认/活跃任务阻断/三步交接/失败回滚/完成落位）**、全量非本机离线/YAML/SSH 设备展开管理与两步删除、**底部极简「本机核心与 CLI」区块（后台常驻停启 + `h8o` 一键安装）**、故障横幅 `×` 关闭。
- **Live review** — Exercise the production React tree at `?preview=1`. Change fixtures in `web/src/preview/` when the underlying contract changes. The historical external Ryugi mockups are retired.
- **Window and ambient state** — `mygo.TitleBarHiddenInset` shares a continuous slate or paper surface with the app. A1 separates regions with fading filaments. The TrymenT dial shows a date, shifts to a dashed track during roaming and stops during local rest.
- **Media and reading** — Keep immutable images stable through reconnects. Open full-resolution images inside the page, use download links to save, and allow wide HTML and document previews. During rest, retain drafts, prior turns and review navigation.
- **不可破坏的底层能力**：保留一等子会话协议基线（`parent_task_id`、内置 5 工具 stdio MCP `h8o mcp-serve`、`h8o child` CLI、`child_result` 持久异步唤醒、跨机 steer；同时在业务层约束最大层级 = 1）、Hebi8 Fold-Rollover 后端存储、3 层 Project 模型、普通文件夹轻量快照与 SSH Config 解析。

---

## 9. Subsequent interaction requirements

A1 defines current spacing, orbital phase glyphs, ghost-pill control treatments and desktop insets. See the [acceptance checklist](./ade-a1-visual-and-preview-spec.md#verification).

### ACP 斜杠命令、行内 `@` / `/ref` 引用与显式压缩反馈
- Composer 输入以 `/` 开头时在输入框上方显示 ACP 当前会话命令与 Orbit 内置命令（`/ref`），按名称去重；方向键、Tab、Enter 与鼠标选择均插入 `/名称 `，Esc 关闭，输入法选字不触发选择。
- 选中 `/ref`（或输入 `/ref <关键词>` / 句首或空白后输入 `@<关键词>`）在输入框上方弹出无遮罩检索菜单，列出可检索对话用于切换 `refIds`（上限 6 个）并自动剥离触发词；浮动命令与引用菜单不改变既有 Composer 底栏与分屏等高规则。
- 用户显式发送 `/compact` 且 ACP 正常结束时，即使没有正文，也显示一条简短完成反馈；失败则显示失败反馈。仅 `agy` 的纯 `/compact` 附加默认保留重点指令。

### Settings Workbench Seven-Section Layout, Dual-Axis Agent Workbench & Fleet Updates (v4.4+)
- Settings (`设置`) uses a floating modal with a desktop left rail (`>= 780px`) and mobile top sticky tabs (`< 780px`) organized into 7 sections (`general | companion | audio | network | agents | machines | updates`; global linear session rollover and `SettingsSessionSection` are retired):
  1. **常规与外观** (`general`): workspace name, network ID copy, theme, locale, desktop notifications, default IDE, desktop network switch & logout;
  2. **主线助手** (`companion`): Hebi8 display name, avatar upload/reset, and watch batching threshold (`wakeBatchThreshold`);
  3. **音频与语音** (`audio`): dictation engine, custom vocabulary, ASR polish, and TTS spoken output;
  4. **网络与主控** (`network`): duty priority drag ordering & handover panel, Tailscale external access, LAN discovery, logged-in client devices;
  5. **Agent** (`agents`, deep-link `#/settings?section=agents&machine=<id|_global>&adapter=<adapter>`): single-axis 760px Agent workbench following strict `Lunar Umbra` A1 discipline (zero nested bordered cards, zero status pills, open `1px` fading hairlines):
     - **Local-first default landing & left-nav attention dot**: when no explicit `machine` param is provided, the scope defaults to the local machine (`effectiveLocalId`) rather than `_global` (while keeping `通用默认` first in the top scope bar), and the default adapter lands on the first attention item (`needs_login` / `error` / `missing_bridge`, else first `ready`). Any online execution machine with an enabled `needs_login` or `error` agent surfaces a `set-nav-dot` on the left-nav `Agent` item;
     - **Top scope bar + horizontal 5-adapter tablist**: switching between `通用默认` and machine pills preserves the user's selected adapter, and caches unsaved non-secret form drafts per `scope::adapter` in memory across tab/scope switches (ephemeral secrets are never cached or persisted). Each adapter tab carries at most one trailing `<StatusMark>` (`ready`, `needs_login -> needs-you`, `error -> failed`, `installing/checking -> running`, blank when resting);
     - **Runtime status header (`AgentStatusHeader`) separated from the Save form**: houses the immediate `允许调度` toggle, at most 3 high-frequency header controls (primary install/login/re-login action, `实测可用性` 1-token `livePrompt` live check, and `更多操作` menu for handshake check / re-probe / managed upgrade), clear diagnostic states (`missing_main_cli`, `missing_bridge`, `missing_npm` disabling install with prerequisite hint, `needs_login`, and `error` retaining `重新登录 / 切换凭据`), active credential provenance (`authProviders` with one-click per-provider `移除` via `POST .../auth/logout` or env summary fallback), and a persistent `lastTest` block (timestamp, handshake vs live inference verdict, model, and full wrapped/expandable error details);
     - **Global defaults, sparse inheritance & per-machine model candidates**: `_global` edits `defaultModel`, `defaultEffort`, `systemPrompt`, `maxLiveWorkers`, and `通用环境变量`. Machine scopes suggest only that machine's `probe.models` (excluding `unavailableModels` with `?` details), display `继承自通用默认` / `恢复默认`, support clearing readable URL env vars into `unsetEnv`, tuck restricted-worker non-inheritance guidance into `<OrbitUiInfo>` (`?`), highlight `保存` only when form drafts are dirty, and hide `AgentPrefillMenu` when zero sources exist;
     - **Persistent unmount-safe ACP auth (`useAgentAuthFlow` + `AgentAuthCard`)**: unmounting `AgentAuthCard` or closing the Settings modal never cancels an active backend auth session (returning to the same `machineId + adapter` automatically restores it from `agentAuthSessionsById`); only explicit user cancel or `切换其他登录方式` terminates the session. Supports simultaneous OAuth link/device code + multi-field `form`, read-only monospace CLI `outputTail` fallback (missing device code / slow start / error), accurate API Key detection (`保存凭据` / `保存中…`, unknown `input_required` defaults to code/callback URL), and one-line callback guidance for `agy` and `claude`;
  6. **机器与目录** (`machines`, backward-compatible deep-link `#/settings?machine=<id>`): device pairing, alias/role/SSH alias, Passkey elevation, compact Agent readiness summary row whose `管理 Agent →` and clickable `待登录` count deep-link directly to `#/settings?section=agents&machine=<id>&adapter=<firstAttentionAdapter>` (slim `<AgentList />` in `#/onboarding` and `PairDialog` reuses `useAgentAuthFlow` and deep-links via `详细配置 →`), `MachineMcpBlock`, Codex-style `~` directory allowlist picker, and expandable non-local machines with two-step removal;
  7. **版本与更新** (`updates`): GitHub Releases auto-check, release notes, unified fleet version table (local desktop `.app`/`h8o-client` + Hub + Runners), per-node & coordinated two-step fleet update, and desktop `本机核心与 CLI`.

### Serving host and update navigation

The workspace menu, Network and Machines use one controller identity. A pure Hub has a separate orbital row with alias editing and a direct handover link. The network view also shows its platform, version and copyable origin. Other online full nodes remain eligible for handover even when no local Runner exists. The confirmation explains that the old pure Hub will stop writing.

Settings accepts `section=general|companion|audio|network|agents|machines|updates` in the hash (`section=agents&machine=<id|_global>&adapter=<adapter>` targets the Agent workbench scope and adapter; `?machine=<id>` without `section=agents` retains machine-card expansion under `machines`). A native update check uses the one-shot `check=1` flag. The two-step fleet confirmation includes the local application when an eligible desktop asset exists and completes across page changes. See [fleet updates](../architecture/fleet-update.md#coordinated-desktop-updates).

### Local-first presence adaptation, OS notifications & local IDE handoff (v0.3.21–v0.3.22+)

- **Per-attempt presence adaptation (unbundled `Say` + native streaming `Detail`)**:
  - Human-participated turns (`<turn_presence mode="human_present">` and `hebi8_human`, sharing the exact same inner directive) unbundle short 1–3 sentence `bus_say(to="user", body=...)` bubbles (`.say-msg-body`: max-width `68%` desktop main, `82%` split drawer, `92%` mobile; Voice Mode TTS speaks `spoken`/`body` first before any separate `bus_say(detail=...)`) from full-width `Detail` (`TurnDetailBlock`), streaming concluding Text Mode structured Markdown directly at turn end at 60ms without a `bus_say` wrapper. Within any human-input epoch, reply priority is `finalSay > finalText > prose > say`: `bus_say(end=true)` folds trailing epilogues, work boundaries and in-epoch non-interrupted `edit_of` clear pre-tool/pre-edit chatter, `Done` / `Done.` always fold silently, and non-final `bus_say` yields to concluding native streaming `Detail` across both normal sessions and non-voice `Hebi8`.
  - Unattended turns render quiet `WakeupRail` / `InboundCommRail` + folded `ProcessGroup` + full-width `TurnDetailBlock`.
  - Non-human wakeups (`timer`, `direct_message`, `feed_alert`, `wake_gate`, delegated initial) MUST NEVER render inside human `.u` speech bubbles; silent `subscribed_wakeup` / `hebi8_patrol` turns (sharing the exact same inner directive) collapse into quiet process disclosures.
  - Non-voice `Hebi8` (`_pa`) renders conversational `Say` bubbles via `bus_say(to="user", body=...)` and full-width `TurnDetailBlock` for concluding native streaming `Detail` / detail-only `bus_say(detail=...)` (zero inline `ProcessGroup`/`.running` rows, supporting `bus_say` `edit_of`/`editOf` in-place updates, on-demand `查看运行` inspection of steps and hidden background children, `#/t/<taskId>` cross-dir jump cards from both visible non-late `busReply` and `msg`, and direct `Enter` busy send; Voice Mode fallback `msg` stays `.say-msg`), and auto-folds consecutive silent background patrol / `child_result` turns.
- **OS-native-only notifications & zero zombie approval marks**:
  - Orbit uses OS system notifications exclusively (`mygo.NewNotification` in `h8o-client` and Web `Notification` in browsers) with zero in-page Toast / note panel overlays.
  - Notifications fire strictly for subscribed (`humanSubscribed=true`) sessions when a page-visible `Say`, visible non-Say `Response`, or live blocking pending `Approval`/`Elicitation` arrives.
  - Cancelled RPCs (`<-ctx.Done()`), decided approvals, and terminal attempts immediately clear pending approval records, roll back cancelled watermarks, and revoke stale `action_required` notifications so finished turns never leave zombie `needs-you` icons.
- **Direct local IDE handoff & bounded folder change strip**:
  - When `h8o-client` (via authoritative desktop-injected local runner identity) and the session workspace share the same machine, IDE links open local filesystem paths directly without routing through Tailscale Remote-SSH; `preferredIde` syncs globally across sessions.
  - Long plain-folder change strips display total file counts, constrain height with internal scrolling, and persist expand/collapse state across sessions.
