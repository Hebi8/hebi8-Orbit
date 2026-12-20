# hebi8-Orbit 文档索引

本目录归档 `hebi8-Orbit` 的全部架构设计、通信契约、UI/UX 规范与阶段性历史记录。所有文档均遵守公开仓库脱敏规范（见根目录 [AGENTS.md](../AGENTS.md)）。

## 当前有效架构文档（`architecture/`）

| 文档 | 内容摘要 |
|---|---|
| [overview-and-stack.md](architecture/overview-and-stack.md) | 系统总览、网络拓扑、四界单真源（4A）、纯 Go (`CGO_ENABLED=0`) + `mygo` 桌面壳技术栈、内置子会话 MCP/CLI 与仓库结构 |
| [data-model-and-contracts.md](architecture/data-model-and-contracts.md) | SQLite WAL Schema（三类生命周期拆表、复合外键、部分唯一索引）、防 GC 与配套备份、YAML 注册表、REST/WS 与统一有序 Outbox 契约 |
| [acp-runner-and-cross-machine.md](architecture/acp-runner-and-cross-machine.md) | 薄 ACP Runner 状态机、5 条 ACP Spike 硬边界、三适配器隔离层、零污染跨机 Git Checkpoint、Ryugi Sidecar 桥接、独占资源闸门与正向 SSH 部署协议 |
| [session-rollover.md](architecture/session-rollover.md) | 线状会话节点切换（Linear Session Rollover）：形态 B 懒切换（`:seal`/`:renew`）、冷降级、阈值公式、抢占与原子结算、工作树延续及 `GET/PUT /api/v1/settings/rollover` 契约 |
| [context-continuity.md](architecture/context-continuity.md) | 上下文连续性架构（Context Continuity v1）：可信输入归属与双向混排拆分、Worker/Interactive/Hebi8 分层与人类接管原子晋升、追加式 `context.decision` 与作用域级 `replaces`、`<= 5,000` units 统一新实例工作视图与只读 Bus/Git/h8s 衔接 |
| [ci-and-release.md](architecture/ci-and-release.md) | Branch policy, CI triggers, pre-release verification, release commands, job checks, packaging and checksums. |
| [fleet-update.md](architecture/fleet-update.md) | GitHub Releases 自动检查、全网 Runner/HUB 更新顺序、桌面端本地替换与重启契约 |
| [onboarding-and-machine-setup.md](architecture/onboarding-and-machine-setup.md) | 零门槛本机起跑、一次性配对码与动态注册、每机 Agent 自动探测/装桥/热配置、CLI (`h8o`) 与 `hebi8-Orbit.app` 收口 |
| [peer-mesh-and-v3-spec.md](architecture/peer-mesh-and-v3-spec.md) | 当前 SQLite 主节点交接（#3b）与 v3（Route X）去中心对等网（签名账本 + 确定性值班节点）、3 层 Project 模型（`Project → Part → Location`）、普通文件夹原位执行与对应 UI/交互规范（与 `ux/` 互为补充） |
| [session-bus-daemon.md](architecture/session-bus-daemon.md) | 独立子模块 `busd/`（`h8o-busd`）与 Wave 1–3 编排契约：`say / read` 伪全双工、`news` 游标订阅、`<1ms` Hook、跨适配器增量上下文与断网补传、受控唤醒有向图（`wakeup_edges` / Fan-in Barrier / `@root` 紧急环）、Hub 托管 `Worker ⇄ Reviewer` 门闩、`WakeGate` / `spawn:<projectId>` / HMAC Webhook、`Hebi8` 隐式参与零空醒 Inbox 与全表无损主备交接 |

## 当前有效 UX 规格（`ux/`）

| 文档 | 内容摘要 |
|---|---|
| [ade-roadmap-and-pipeline-spec.md](ux/ade-roadmap-and-pipeline-spec.md) | v0.3.7 之后的 ADE Wave 1–3 实施路线，含目录授权与来源锚点、Wave 2 五项导航和「管道与唤醒」待处理、自动化、运行记录和诊断预览、Hub / busd 只读运行态与管理接口增量、连续性和协作门控。[Wave 3C](ux/ade-roadmap-and-pipeline-spec.md#wave-3c) 优先处理 Runner 租约、回执合并唤醒和跨端已读同步。 |
| [ui-ux-and-pa-interface.md](ux/ui-ux-and-pa-interface.md) | 全局信息架构、5 个一级主页面交互模型、移动端 3-Tab 视图，以及全局 PA 旁路控制口协议与 8 个白名单接口 |
| [ux-design-spec-v2.md](ux/ux-design-spec-v2.md) | v2 视觉与交互定稿：低刺激单槽 `StatusMark`、对话内嵌附件 / 全局 `Artifacts` / 项目级 `Source Review`（Checkpoint Diff）三类边界、GitHub PR 风格行内评与纯图标 Composer |
| [ade-a1-visual-and-preview-spec.md](ux/ade-a1-visual-and-preview-spec.md) | Personal ADE appearance and verification. Lunar Umbra, fading filaments, hidden-inset desktop chrome, the TrymenT dial, immutable media, curfew, and live React preview routes. |
| [subsession-ux-v4-spec.md](ux/subsession-ux-v4-spec.md) | **v4 全量 UX 与一等子会话设计定稿**（收口 `orbit-ux-v4` 全部 60 条审阅结论：总览/侧栏/已归档、全站统一 Composer 与 Lody 单一微标、新建线程、可折叠 RightCard/IDE 铅笔编辑/全宽普通文件夹/Source Review/单块过程折叠、单层子会话与方案 A 展收及条件穿透、`↗/↵` 极简通信轨、Hebi8 无子会话与 `HEAD` 置顶 Git-Tree、项目设置与 Codex 风格目录选择器） |

> The v3 project and folder model remains in [the peer mesh specification](architecture/peer-mesh-and-v3-spec.md). A1 supersedes its earlier colored device icon treatment.

## 历史归档（`archive/`）

以下文档记录了早期阶段规划与实机降噪重审上下文，保留作决策溯源参考，具体行为以「当前有效」文档与现行代码为准：

| 文档 | 说明 |
|---|---|
| [roadmap-and-mvp-verification.md](archive/roadmap-and-mvp-verification.md) | V1 初期 Phase 0–3 分阶段路线图与黄金端到端/R1–R5 回归验收基准 |
| [ux-subtraction-review.md](archive/ux-subtraction-review.md) | V1.1 实机降噪减法评审记录（低刺激单槽 `StatusMark` 的确立过程） |
| [handoff-2026-11-25-ux-audit.md](archive/handoff-2026-11-25-ux-audit.md) | 2026-11-25 阶段性 UX 审计交接记录 |

## Live UI review

Run `pnpm --dir web dev` and open [the workbench preview](http://127.0.0.1:5173/?preview=1#/). Use [the route table and review checklist](ux/ade-a1-visual-and-preview-spec.md) to check real components with local fixtures. The historical hand-written Ryugi boards are retired and remain outside Git. Their retirement does not change Ryugi artifact support.
