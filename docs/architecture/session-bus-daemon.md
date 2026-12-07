# 异步会话信箱与事件唤醒守护进程（`busd`）架构契约

本文档定义 `hebi8-Orbit` 仓库内独立子模块 **`busd/`**（Go Module `github.com/Hebi8/hebi8-Orbit/busd`，二进制 `h8o-busd`）的架构边界、SQLite 数据模型、通信协议及与 Orbit 现有体系（及规划中的内嵌 Terminal）的协同演进规范。

---

## 1. 背景与核心设计动机

在多并发 Agent 开发环境（ADE）中，跨会话协作与运行中途纠偏通常面临两个结构性瓶颈：

1. **底层私有 `steer` 协议碎片化**：标准 ACP 仅覆盖基础会话生命周期（`prompt` / `cancel` / `resume`），未定义运行中无损插话（`steer`）、跨会话提醒或外部事件唤醒；若逐家适配私有协议（如 `codex app-server`、`claude stream-json` 等），上层编排器将被迫长期维护多套脆弱方言。
2. **多源外部事件缺乏统一节流与生命周期治理**：当引入父子/同级会话通信、定时任务（Timer / Cron）、RSS/Atom 订阅及外部 Webhook（CI / PR / 监控告警）后，若无统一的信箱分层与游标控制，极易退化为高频无效空醒（浪费配额与上下文）或会话归档后仍持续触发的僵尸定时。

`busd` 采用在 `hebi8` 主体运行时中已实测验证的 **Actor 异步信箱 + `say / read / news` 伪全双工模型**，从工具层与队列层彻底抹平底层 CLI 协议差异：

- **运行态（In-turn）伪全双工**：所有主流 Agent 在执行长任务期间均高频调用工具。入站消息先落入持久化信箱；通过 `<1ms` 的本地 `PostToolUse` / `PostInvocation` Hook 探针及 MCP 工具回包捎带（Piggyback），仅在有未读直达消息时注入一行极简提醒，由 Agent 自主调用 `bus_read` 读取并通过 `bus_say` 中途回话，**不打断当前推理循环、不依赖任何厂商私有 `steer` 接口**。
- **双通道信噪分离（`say/read` vs `news`）**：将必须即时关注的点对点消息（`direct_messages`）与环境订阅流（`topics` / `feed_items`）严格分离。订阅流默认仅推进去重存储、**不触发空醒**，由会话在活跃期间通过 `bus_news` 按游标增量拉取；仅显式配置匹配的告警项才升格为唤醒脉冲。
- **独立 Module 孵化与宿主解耦**：`busd/` 与 [desktop/](../../desktop) 同级，拥有独立 `busd/go.mod`，**对 `internal/hub` 与 `internal/runner` 零 Go 代码耦合**。`busd` 只负责信箱、事件接入、定时调度与唤醒票据（`wake_tickets`）；「如何拉起休眠会话」通过正向租约拉取契约（`WakeDriver`）交还宿主（`h8o-hub`、`hebi8` 或其他运行时），日后可零改动拆分为独立的 `h8*` 家族基础仓库。

---

## 2. 拓扑结构、单向隔离兼容与职责边界

```mermaid
flowchart LR
    subgraph Sources["外部与内生事件源"]
        User["用户 / GUI / CLI\n(中途纠偏 · 追问)"]
        Timer["内置调度器\n(once 自毁定时 · interval/cron)"]
        RSS["内置 RSS/Atom 采集器\n(ETag/Last-Modified · 去重)"]
        Webhook["外部 Webhook / 脚本\n(CI · GitHub · 告警)"]
    end

    subgraph BusDaemon["h8o-busd（纯 Go 单二进制 · 单写 SQLite WAL）"]
        Ingress["鉴权接入层\nUnix Socket + HTTP Bearer"]
        DirectQ["直达信箱 (direct_messages)\nsay ↔ read · 滑动窗口聚合"]
        FeedQ["订阅流 (topics / feed_items)\nnews · per-mailbox 游标"]
        WakeQ["唤醒票据队列 (wake_tickets)\n租约认领 · 按信箱队头隔离退避"]
    end

    subgraph ActiveSessions["运行态会话（任意 ACP / CLI Agent）"]
        Hook["h8o-busd hook-check\n无未读 0 输出 (<1ms)\n有未读注入 1 行提醒"]
        MCP["h8o-busd mcp-serve\n严格 5 工具 stdio MCP"]
    end

    subgraph Hosts["休眠唤醒宿主（正向出站拉取，兼容单向隔离）"]
        OrbitHub["h8o-hub WakeClaimLoop\n-> followupTaskWithTrigger"]
        OtherHost["hebi8 / 独立宿主\n-> 主干唤醒或 passive 模式"]
    end

    User --> Ingress
    Timer --> DirectQ
    Timer --> FeedQ
    RSS --> FeedQ
    Webhook --> Ingress
    Ingress --> DirectQ
    Ingress --> FeedQ

    DirectQ -->|"空闲态 & 防抖到期\n或 running->idle 未读兜底"| WakeQ
    FeedQ -->|"仅 wake_mode=always/match"| WakeQ

    Hook <-->|"Unix Socket / HTTP\n(150ms fail-open)"| DirectQ
    MCP <-->|"say / read / news\nsubscribe / schedule"| Ingress

    OrbitHub <-->|"正向出站 claim / ack / nack"| WakeQ
    OtherHost <-->|"正向出站 claim / ack / nack"| WakeQ
```

### 2.1 核心边界与网络硬约束

1. **纯 Go 零 CGO 与独立存储**：使用 `ncruces/go-sqlite3`（`CGO_ENABLED=0`），维持单写连接池（`MaxOpenConns=1` + `_txlock=immediate`）与独立只读连接池（`query_only(1)`）；默认数据路径 `~/.local/share/hebi8-orbit/busd/bus.db`，默认本机套接字 `~/.local/share/hebi8-orbit/busd/busd.sock`（权限 `0600`，目录 `0700`）。
2. **兼容单向网络隔离（Outbound Claim First）**：
   - 在含公网单向隔离节点（如 `deploy-vps` 禁止反连家庭内网机器）或跨 NAT 拓扑下，`busd` **绝不假设能反向直连宿主或远端机器**；
   - 唤醒投递以 **`wake_tickets` 正向出站长轮询认领（`POST /v1/wake/claim` + `ack` / `nack`）** 为唯一权威投递机制；同机共部署时可选用 loopback 本地通知加速唤醒，但底层仍经同一租约状态机确认。
3. **保护上游 Agent 工具预算**：`h8o-busd mcp-serve` 严格锁定 **5 个工具**（`bus_say`、`bus_read`、`bus_news`、`bus_subscribe`、`bus_schedule`），Schema 紧凑无冗余字段，保护 `agy` 20k eager 工具上下文预算。
4. **Hook 绝对零阻塞（Fail-Open & Zero-Noise）**：
   - 无未读直达消息（或处于提醒冷却窗口 `remind_cooldown_ms` 内）时，`h8o-busd hook-check` 必须以退出码 `0`、**`0` 字节标准输出**立即返回，产生 `0` token 开销；
   - 本机 Unix Socket IPC 往返 `<1ms`（含 CLI 进程冷启动总耗时约数毫秒）；硬超时严格钳制在 `(0, 150ms]` 内，若 Daemon 未启动、Unix Socket 不存在或请求超时，`hook-check` 一律静默退出 `0`（Fail-Open），绝不卡死或中断底层 Agent 的正常工具执行。

---

## 3. SQLite WAL 数据模型与状态机不变式

所有多表写入必须在 `BEGIN IMMEDIATE` 事务中原子执行。

### 3.1 核心表结构

| 表名 | 主键 / 唯一约束 | 核心字段与职责 |
|---|---|---|
| `mailboxes` | `mailbox_id TEXT PRIMARY KEY` | `title`, `host_kind` (`orbit`\|`hebi8`\|`standalone`), `host_id`, `machine_id`, `presence` (`idle`\|`running`\|`detached`), `lifecycle` (`active`\|`archived`\|`cancelled`), `wake_policy` (`auto`\|`urgent_only`\|`passive`), `debounce_ms` (默认 `1200`), `remind_cooldown_ms` (默认 `15000`), `last_reminded_at`, `created_at`, `updated_at`, `closed_at` |
| `direct_messages` | `msg_seq INTEGER PRIMARY KEY AUTOINCREMENT`, `UNIQUE(msg_id)`, 部分唯一 `UNIQUE(to_mailbox_id, idempotency_key)` | `msg_id` (ULID), `to_mailbox_id`, `from_mailbox_id`, `reply_to_msg_id`, `priority` (`normal`\|`urgent`), `body`, `meta_json`, `state` (`unread`\|`read`\|`expired`), `notified_count`, `last_notified_at`, `created_at`, `read_at` |
| `topics` | `topic_id TEXT PRIMARY KEY` | `kind` (`rss`\|`board`\|`webhook`\|`timer`\|`custom`), `title`, `description`, `created_at`, `updated_at` |
| `feed_items` | `item_seq INTEGER PRIMARY KEY AUTOINCREMENT`, `UNIQUE(topic_id, dedup_key)` | `item_id` (ULID), `topic_id`, `dedup_key` (防重复抓取/重放), `title`, `summary`, `url`, `severity` (`info`\|`important`\|`urgent`), `payload_json`, `published_at`, `created_at` |
| `subscriptions` | `PRIMARY KEY (mailbox_id, topic_id)` | `cursor_seq` (已消费到的最大 `item_seq`), `wake_mode` (`never` [默认]\|`match`\|`always`), `wake_filter` (关键字/严重度匹配表达式), `active` (`0`\|`1`), `created_at`, `updated_at` |
| `schedules` | `schedule_id TEXT PRIMARY KEY` | `owner_mailbox_id` (可空，绑定生命周期), `target_kind` (`direct`\|`topic`), `target_id` (`mailbox_id` 或 `topic_id`), `rule_kind` (`once`\|`interval`\|`cron`), `run_at_ms`, `interval_sec`, `cron_expr`, `timezone` (默认 `UTC`), `priority`, `title`, `body`, `meta_json`, `max_runs`, `run_count`, `last_run_at`, `next_run_at`, `state` (`active`\|`completed`\|`cancelled`), `created_at`, `updated_at` |
| `rss_sources` | `source_id TEXT PRIMARY KEY`, `UNIQUE(feed_url)` | `topic_id` (`rss:<source_id>`), `feed_url`, `title`, `poll_interval_sec` (`>= 60`, 默认 `900`), `etag`, `last_modified`, `last_polled_at`, `next_poll_at`, `consecutive_failures`, `last_error`, `enabled` (`0`\|`1`), `created_at`, `updated_at` |
| `wake_tickets` | `ticket_seq INTEGER PRIMARY KEY AUTOINCREMENT`, `UNIQUE(ticket_id)` | `ticket_id` (ULID), `host_id`, `mailbox_id`, `reason` (`direct_message`\|`turn_end_unread`\|`timer`\|`feed_alert`), `priority`, `summary`, `msg_ids_json`, `feed_seqs_json`, `state` (`pending`\|`leased`\|`acked`\|`skipped`\|`failed`), `lease_owner`, `lease_until_ms`, `lease_seq` (单调递增租约代次，每次成功 `claim` 原子 `+1` 用于 ABA 防护), `attempts`, `available_at_ms` (承载防抖窗口与退避时间), `last_error`, `created_at`, `updated_at` |

### 3.2 五条核心状态机不变式

1. **运行转空闲的未读零丢失闭环（`running -> idle` Race Guard）**：
   - 当会话处于 `presence = 'running'`（或 `'detached'`）时到达的直达消息，先标记为 `state = 'unread'` 等待 Hook / MCP 提醒，不立即派发唤醒票据（防与活跃回合撞车）。
   - 若该消息到达在「本轮最后一次工具调用之后、`end_turn` 之前」，Agent 本轮来不及调用 `bus_read`。因此宿主调用 `UpdatePresence(running|detached -> idle)` 时，**必须在同一写事务内检查该信箱是否仍有未被现有未结票（`pending`/`leased`）覆盖的 `state = 'unread'` 直达消息**：若有且 `lifecycle = 'active'`、`wake_policy` 允许唤醒，立即原子生成/合并一张 `reason = 'turn_end_unread'` 的 `wake_ticket`（`available_at_ms = now`），既确保零消息滞留又不重复出票。
2. **滑动窗口聚合与读后消票（Sliding Coalescing & Consumed-Cancels-Wake）**：
   - 空闲信箱收到 `priority = 'normal'` 直达消息时，首次出票与后续合并续窗的 `available_at_ms` 均严格受 `first_created_at + 5000ms` 硬上限约束（默认 `1.2s` 滑动防抖、上限 `5s`）；`priority = 'urgent'` 则立即将 `available_at_ms` 置为 `now`。
   - 统一消费复核：若一张未结票据关联的直达消息已全部读完且关联的 `feed_seqs` 也已全部被活跃订阅游标覆盖（或订阅已停用），在 `ReadDirectMessages`、`PullNews(peek=false)`、`NackWakeTicket` 与过期租约重领前统一将其原子置为 `skipped`（`all_items_consumed`），并唤醒被释放的下一张就绪队头票。
3. **按信箱队头隔离的唤醒租约与代次校验（Per-Mailbox FIFO HoL Isolation & Lease Epoch）**：
   - 按 `mailbox_id` 全局选出最早一张未结票（`state IN ('pending', 'leased')` 中 `MIN(ticket_seq)`）作为该信箱唯一队头；只有当该队头票属于目标 `host_id`、处于 `pending` 或租约过期（`leased AND lease_until_ms <= now`）且 `available_at_ms <= now` 时才可被 `POST /v1/wake/claim` 认领，绝不允许同信箱后续紧急票越过未结队头产生双租约；不同信箱的就绪队头票之间按 `priority` 优先、`ticket_seq ASC` 排序。
   - 每次成功 `claim` 原子推进 `lease_seq = lease_seq + 1`；`Ack`/`Nack` 必须校验 `state = 'leased'`、`lease_seq` 一致（`<= 0` 返 `400`）且与非空 `lease_owner` 一致（不匹配返 `409`）。信箱迁移 `host_id` 时同事务将 `pending`/`leased` 未结票迁往新 `host_id` 并重置 `leased` 票且推进 `lease_seq`。若某 `mailbox_id` 执行 `nack` 进入指数退避（`1s -> 2s -> 4s ... <= 60s`），**仅推迟该 `mailbox_id` 队头，绝不阻塞同 `host_id` 下其他就绪信箱**。
4. **一次性定时原子自毁（One-Shot Atomic Self-Complete）**：
   - `rule_kind = 'once'` 的定时到期触发时，向 `direct_messages`（及对应 `wake_tickets`）或 `feed_items` 写入事件的 SQL 与将 `schedules.state` 置为 `'completed'`、`next_run_at = NULL` **严格处于同一个 `BEGIN IMMEDIATE` 事务**。进程崩溃要么未投递保留重跑，要么已投递永久完成，不存在二次重复触发或残留僵尸定时。
5. **会话归档/取消的级联退订（Lifecycle Cascade Cleanup）**：
   - 当 `mailboxes.lifecycle` 被置为 `'archived'` 或 `'cancelled'`（对应 Orbit 侧会话归档或取消）时，同一事务原子执行：
     - `UPDATE schedules SET state = 'cancelled', next_run_at = NULL WHERE (owner_mailbox_id = ? OR (target_kind = 'direct' AND target_id = ?)) AND state = 'active'`；
     - `UPDATE subscriptions SET active = 0 WHERE mailbox_id = ?`；
     - `UPDATE wake_tickets SET state = 'skipped', last_error = 'mailbox closed' WHERE mailbox_id = ? AND state IN ('pending', 'leased')`。

---

## 4. Agent 侧接口：5 工具 stdio MCP 与极速 Hook 探针

### 4.1 调用者身份强绑定（防跨会话伪造）

`h8o-busd mcp-serve` 与 `h8o-busd hook-check` 启动时通过环境变量（或命令行参数）注入当前会话身份：

- `ORBIT_BUS_SOCK`（本机默认 `~/.local/share/hebi8-orbit/busd/busd.sock`）或 `ORBIT_BUS_URL`（跨机 HTTP 地址，如 `https://orbit.example.ts.net/bus`）；
- `ORBIT_BUS_TOKEN`（阶段一为 Daemon Bearer Token；会话级受限 HMAC/Delegate Token 属于阶段二 Hub/Runner 宿主桥接能力）；
- `ORBIT_BUS_MAILBOX`（当前会话唯一信箱 ID，如 `task:01JXYZ...`）。

MCP 工具 Schema **不暴露 `from_mailbox_id` 参数**；阶段一由 `h8o-busd mcp-serve` 启动时强制绑定 `ORBIT_BUS_MAILBOX` 写入发送方与定时归属身份（配合 TCP 侧 Daemon Bearer 鉴权），阶段二接入 Orbit Runner 代理后再叠加会话级受限凭证校验。

### 4.2 严格 5 工具 MCP 目录（`h8o-busd mcp-serve`）

同时支持标准换行分隔 JSON-RPC 2.0 与 `Content-Length` 帧封装：

| 工具名 | 参数概览 | 行为与语义 |
|---|---|---|
| `bus_say` | `to` (`string`, 必填，目标 `mailbox_id` 或 `"user"`), `body` (`string`, 必填), `reply_to` (`string?`, 引用 `msg_id`), `priority` (`"normal"`\|`"urgent"`), `idempotency_key` (`string?`) | 向目标会话或用户发送直达消息。运行中途调用可实时向外汇报或向兄弟/父会话发问，无需结束当前回合。遵循克制引用原则：常规顺聊留空 `reply_to`，仅隔层回旧话或分答多条来信时填写。 |
| `bus_read` | `limit` (`int?`, 默认 `20`, 上限 `100`), `include_read` (`bool?`, 默认 `false`) | 读取当前信箱的未读（或最近）直达消息，原子将本次返回的未读消息标为 `read` 并消解仅关联这些消息的待发唤醒票据。 |
| `bus_news` | `topic_id` (`string?`, 留空聚合全部已订阅主题), `limit` (`int?`, 默认 `30`, 上限 `100`), `peek` (`bool?`, 默认 `false`) | 按当前信箱的 `cursor_seq` 拉取增量环境流条目（RSS、共享看板、Webhook 事件、周期简报）。`peek=false` 时原子推进各主题游标。 |
| `bus_subscribe` | `action` (`"list"`\|`"subscribe"`\|`"unsubscribe"`\|`"add_rss"`\|`"post_topic"`), `topic_id` (`string?`), `feed_url` (`string?`), `poll_interval_sec` (`int?`), `wake_mode` (`"never"`\|`"match"`\|`"always"`), `wake_filter` (`string?`), `title` (`string?`), `summary` (`string?`), `dedup_key` (`string?`) | 管理当前信箱的订阅流、动态登记 RSS/Atom 源，或向共享主题（如 `board:<group_id>`）发布一条带去重键的事件。默认 `wake_mode="never"`（只攒 `news` 不唤醒）。 |
| `bus_schedule` | `action` (`"create"`\|`"list"`\|`"cancel"`), `schedule_id` (`string?`), `target_kind` (`"direct"`\|`"topic"`), `target_id` (`string?`, 默认当前信箱), `rule_kind` (`"once"`\|`"interval"`\|`"cron"`), `delay_sec` (`int?`), `run_at` (`string?`, RFC3339), `interval_sec` (`int?`), `cron_expr` (`string?`), `timezone` (`string?`, IANA 时区，默认 `"UTC"`), `priority` (`"normal"`\|`"urgent"`), `title` (`string?`), `body` (`string?`) | 创建、查看或取消绑定当前信箱生命周期的定时提醒。`once` 到期投递后自动标记 `completed`；当前会话归档或取消时名下活跃定时自动清理。 |

**MCP 回包捎带（Unread Piggyback）**：除 `bus_read` 外，其余 4 个工具成功返回时，若当前信箱存在 `unread > 0` 的直达消息，均在 MCP `result.content[0].text` 所编码的 JSON 对象顶层附加 `"unread_direct": N` 与一行 `"unread_hint": "You have N unread direct message(s); call bus_read to inspect."`。

### 4.3 Hook 未读探针契约（`h8o-busd hook-check`）

供 `agy`（`PostInvocation` / `PostToolUse`）与 `claude`（`PostToolUse`）配置为轻量本地钩子：

```sh
h8o-busd hook-check --format text         # 默认纯文本：无未读时 0 字节 stdout；有未读时输出单行提醒
h8o-busd hook-check --format claude-hook  # Claude/兼容 Hook JSON：无未读时 0 字节；有未读时输出 hookSpecificOutput.additionalContext
```

延迟与超时口径：本机 Unix Socket IPC 往返 `<1ms`（含 CLI 进程冷启动总耗时约数毫秒）；`--timeout` 硬钳制在 `(0, 150ms]` 内（`<=0` 或 `>150ms` 均钳制为 `150ms`），任何错误或超时一律静默 Fail-Open（`exit 0` + `0` 字节 stdout）。

冷却防刷屏规则：
- 若当前存在**从未提醒过**的新消息（`notified_count == 0`），**立即提醒**（不受冷却限制，保证新插话第一时间触达）；
- 若所有未读消息均已提醒过（`notified_count > 0`），仅当距离 `mailboxes.last_reminded_at` 超过 `remind_cooldown_ms`（默认 `15s`）时才再次提醒一次，避免密集连续调用内置工具时每步重复刷同一句提示。

---

## 5. Daemon HTTP / Unix Socket REST 契约

本地 Unix Socket（免 Token 或校验本地 UID/Token）与 TCP HTTP（强制 `Authorization: Bearer <token>`，常量时间比对 `subtle.ConstantTimeCompare`）共享同一套 `/v1/*` 路由：

- `GET /v1/healthz`：真探活——执行 `SELECT 1` 校验 SQLite 读写池健康（吸取外部守护进程「库卡死但 `healthz` 仍返 `200`」的根因教训，库异常时必须返回 `503`）。
- `POST /v1/mailboxes/upsert`、`GET /v1/mailboxes/list`：注册/更新信箱元数据、唤醒策略与生命周期（`active` / `archived` / `cancelled`），以及只读列举信箱（支持 `host_id` / `lifecycle` 过滤）。
- `POST /v1/mailboxes/presence`：宿主上报会话 `running` / `idle` / `detached` 状态切换（含 `running|detached -> idle` 未覆盖未读自动转唤醒票据）。
- `POST /v1/messages/say`、`POST /v1/messages/read`：直达消息收发（`read` 含单页 `2 MiB` 字节预算分页，仅将实际返回的条目置 `read`）。
- `GET /v1/hook/check?mailbox_id=...`：极速未读探针（在冷却允许时原子更新 `last_reminded_at` 与 `notified_count`；支持 `peek=1` 只读查询）。
- `POST /v1/news/pull`、`POST /v1/subscriptions/upsert`、`POST /v1/subscriptions/delete`、`GET /v1/subscriptions/list`：订阅管理、只读列举与增量游标拉取（`pull` 含单页 `2 MiB` 字节预算分页，仅对实际返回的条目推进游标）。
- `POST /v1/events/ingest`：统一外部事件/Webhook 投递口（支持投向 `topic_id` 带 `dedup_key` 去重，或直投 `to_mailbox_id` 带 `idempotency_key`）。
- `POST /v1/rss/upsert`、`GET /v1/rss/list`、`POST /v1/rss/poll-now`：RSS 2.0 / Atom 1.0 源管理与手动触发抓取。
- `POST /v1/schedules/create`、`GET /v1/schedules/list`、`POST /v1/schedules/cancel`：定时与 Cron 管理。
- `POST /v1/wake/claim`、`GET /v1/wake/list`：宿主正向认领到期队头 `wake_tickets`（支持 `wait_ms <= 30000` 长轮询，每次成功认领原子返回递增 `lease_seq`）及只读队列查询。
- `POST /v1/wake/ack`、`POST /v1/wake/nack`：强制校验 `state = 'leased'`、`lease_seq`（`<= 0` 返 `400`）与 `lease_owner`（不匹配返 `409`），确认完成或带退避延迟归还（已全部消费的票据直接置 `skipped`）。

---

## 6. 与 Orbit 既有机制及规划中内嵌 Terminal 的衔接路线

### 6.1 与 `h8o-hub` / `h8o-runner` 的分阶段平滑集成（零退化基线）

1. **阶段一（当前落地：独立 Module 就位，零侵入 `v0.3.3` 主干）**：
   - 全部实现收敛在独立目录 `busd/`（`github.com/Hebi8/hebi8-Orbit/busd`），产出单二进制 `bin/h8o-busd`；
   - 不改动 `cmd/h8o-hub`、`cmd/h8o-runner`、`internal/*` 及 `web/*` 现有代码，确保 `v0.3.3` 所有状态机、Rollover、自更新与 UI v4 零回归；任何本地或跨机 Agent 会话可直接挂载 `h8o-busd mcp-serve` 与 `h8o-busd hook-check` 独立使用。
2. **阶段二（Hub 宿主桥接与存量队列收敛）**：
   - `h8o up` 与 `desktop/` 本地托管器按需拉起同机 `h8o-busd`；
   - `h8o-hub` 启动一条后台 `WakeClaimLoop(host_id="orbit-hub")`，在 Task 创建/归档/取消与 Attempt 开始/结束时同步 `mailboxes` 状态，收到 `wake_ticket` 后复用既有 `followupTaskWithTrigger` 派发新一轮；
   - 远端 `h8o-runner` 通过现有本机 Unix Socket 代理将 `hook-check` / `mcp-serve` 请求复用 Runner->Hub WSS 隧道转发（零新增开放端口）；
   - 待稳定运行后，可将现行专用的 `child_parent_notifications`（[child_wakeup.go](../../internal/hub/child_wakeup.go)）与任务组共享 `board` 平滑收敛为 `busd` 的直达信箱与 `board:<root_task_id>` 主题。

### 6.2 构建、跨平台发布与 Fleet 自更新联动

- **构建联动（阶段一已落地）**：根目录 [Makefile](../../Makefile) 提供独立非侵入目标 `build-bus`（`CGO_ENABLED=0` 静态构建）、`test-bus`（在宿主 Go 竞态检测下运行 `go vet ./... && go test -race -count=1 ./...`），并在 `build-all` 中跨平台静态产出 `linux-amd64/h8o-busd`、`darwin-arm64/h8o-busd` 与 `windows-amd64/h8o-busd.exe`。
- **生命周期与自更新分阶段边界**：
  - **阶段一（当前已实现）**：启动时一次性解析 `os.Executable()` + `filepath.EvalSymlinks` 固化真实二进制路径；收到退出信号（`SIGINT`/`SIGTERM`）时按严格顺序取消根请求 `ctx` -> 关闭监听（`UnixListener.Close()` 自动单次 unlink 套接字）-> 排空后台调度器/RSS 轮询器与全部在途 HTTP Handler `WaitGroup` -> 关闭 SQLite WAL，确保绝不残留孤儿句柄或损坏 WAL。
  - **阶段二（接入 Fleet 自更新协议时补齐）**：与 [fleet-update.md](./fleet-update.md) 联动的自更新重启契约（包括 Linux `systemd` 下 `INVOCATION_ID != ""` 退出码 `75` 触发 `Restart=on-failure`、macOS `launchd` 退出码 `0` 及交互式自重启）将在阶段二随 Hub/Runner 宿主托管一并接入。

### 6.3 与规划中「Orbit 内嵌 Terminal」的正交分工

Orbit 后续补齐内嵌 Terminal 时，与 `busd` 保持清晰的双平面正交，不混用通道：

- **交互式字节流平面（Terminal PTY Plane）**：由目标机器上的 `h8o-runner` 直接在当前会话隔离 `worktree_path` / 普通文件夹 `cwd` 下分配原生 PTY，经 Runner <-> Hub 二进制 WS 通道低延迟透传至前端按需展开的底部抽屉（默认收起，不挤占现行 v4 对话区、`RightCard` 与分屏子会话布局）。用于人手即时敲命令、跑单测、看实时日志。
- **异步事件平面（`busd` Event Plane）**：用户在内嵌 Terminal 中启动的长耗时脚本、后台 dev server 监控或 Git hook，可通过一行 `h8o-busd say --to task:<id> "..."` 或 `h8o-busd ingest --topic ...` 将结构化结果投回会话信箱或 `news` 流——让「人手终端操作」与「Agent 异步感知唤醒」自然闭环。
