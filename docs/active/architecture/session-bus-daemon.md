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
- **独立 Module 孵化与宿主解耦**：`busd/` 与 [desktop/](../../../desktop) 同级，拥有独立 `busd/go.mod`，**对 `internal/hub` 与 `internal/runner` 零 Go 代码耦合**。`busd` 只负责信箱、事件接入、定时调度与唤醒票据（`wake_tickets`）；「如何拉起休眠会话」通过正向租约拉取契约（`WakeDriver`）交还宿主（`h8o-hub`、`hebi8` 或其他运行时），日后可零改动拆分为独立的 `h8*` 家族基础仓库。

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
        MCP["h8o-busd mcp-serve\n严格 4 工具 stdio MCP"]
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
    MCP <-->|"say / read / news\nsubscribe (含 cron 兜底)"| Ingress

    OrbitHub <-->|"正向出站 claim / ack / nack"| WakeQ
    OtherHost <-->|"正向出站 claim / ack / nack"| WakeQ
```

### 2.1 核心边界与网络硬约束

1. **纯 Go 零 CGO 与独立存储**：使用 `ncruces/go-sqlite3`（`CGO_ENABLED=0`），维持单写连接池（`MaxOpenConns=1` + `_txlock=immediate`）与独立只读连接池（`query_only(1)`）；默认数据路径 `~/.local/share/hebi8-orbit/busd/bus.db`，默认本机套接字 `~/.local/share/hebi8-orbit/busd/busd.sock`（权限 `0600`，目录 `0700`）。
2. **兼容单向网络隔离（Outbound Claim First）**：
   - 在含公网单向隔离节点（如 `deploy-vps` 禁止反连家庭内网机器）或跨 NAT 拓扑下，`busd` **绝不假设能反向直连宿主或远端机器**；
   - 唤醒投递以 **`wake_tickets` 正向出站长轮询认领（`POST /v1/wake/claim` + `ack` / `nack`）** 为唯一权威投递机制；同机共部署时可选用 loopback 本地通知加速唤醒，但底层仍经同一租约状态机确认。
3. **保护上游 Agent 工具预算**：`h8o-busd mcp-serve` 严格锁定 **4 个工具**（`bus_say`、`bus_read`、`bus_news`、`bus_subscribe`，其中 `bus_subscribe` 统一承载事件订阅与 `action="cron"` 定时兜底，`bus_schedule` 仅保留隐藏执行别名），Schema 紧凑无冗余字段，保护 `agy` 20k eager 工具上下文预算。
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

## 4. Agent 侧接口：4 工具 stdio MCP 与极速 Hook 探针

### 4.1 调用者身份强绑定（防跨会话伪造）

`h8o-busd mcp-serve` 与 `h8o-busd hook-check` 启动时通过环境变量（或命令行参数）注入当前会话身份：

- `ORBIT_BUS_SOCK`（本机默认 `~/.local/share/hebi8-orbit/busd/busd.sock`）或 `ORBIT_BUS_URL`（跨机 HTTP 地址，如 `https://orbit.example.ts.net/bus`）；
- `ORBIT_BUS_TOKEN`（阶段一为 Daemon Bearer Token；会话级受限 HMAC/Delegate Token 属于阶段二 Hub/Runner 宿主桥接能力）；
- `ORBIT_BUS_MAILBOX`（当前会话唯一信箱 ID，如 `task:01JXYZ...`）。

MCP 工具 Schema **不暴露 `from_mailbox_id` 参数**；阶段一由 `h8o-busd mcp-serve` 启动时强制绑定 `ORBIT_BUS_MAILBOX` 写入发送方与定时归属身份（配合 TCP 侧 Daemon Bearer 鉴权），阶段二接入 Orbit Runner 代理后再叠加会话级受限凭证校验。

### 4.2 严格 4 工具 MCP 目录（`h8o-busd mcp-serve`）

同时支持标准换行分隔 JSON-RPC 2.0 与 `Content-Length` 帧封装（`bus_schedule` 不再列于 `tools/list`，仅在 `tools/call` 中保留为隐藏执行别名）：

| 工具名 | 参数概览 | 行为与语义 |
|---|---|---|
| `bus_say` | `to` (`string`, required, target `mailbox_id` or `"user"`), `body` (`string`, required unless `detail` is set for `to="user"`), `detail` (`string?`, `to="user"` mid-turn or Voice Mode full-width block; omit `body` for detail-only), `edit_of` (`string?`, built-in Orbit MCP / Runner delegate only: `evt_...` of an earlier `to="user"` `bus_say` bubble in the same task to edit in place), `reply_to` (`string?`, referenced `msg_id` / inbound human anchor), `end` (`bool?`, built-in Orbit MCP `to="user"` concluding-reply marker that folds trailing epilogue prose), `priority` (`"normal"`\|`"urgent"`), `idempotency_key` (`string?`) | Send a direct message to a target session or `"user"` mid-turn without ending the attempt. In `human_present` / `hebi8_human` turns, unbundle `body` and `detail` (never bundle `body` + long `detail` in one call, and never prepend a redundant summary `Say` before `Detail`): use `bus_say(to="user", body=...)` for 1–3 sentence live bubbles (upfront framing in parallel with first tools on `>=3`-step work, genuine mid-turn pivots, Voice Mode speech before any separate `bus_say(detail=...)`, or short concluding replies with `end=true`), stream concluding structured/long-form Text Mode `Detail` directly as final ACP Markdown at turn end (live 60ms streaming), and use detail-only `bus_say(to="user", detail=...)` for mid-turn visual blocks while work continues. Reserve `edit_of` strictly for factual corrections preserving GFM strikethrough (`~~old claim~~ → verified fact`, with TTS skipping crossed-out spans); Hub normalizes chained edits to the root `origEventId`, appends an immutable `acp.message_batch` revision on the target attempt, updates reply projection in place, and broadcasts/replays cross-attempt revisions over WS. Keep `reply_to` omitted on linear replies; set it when answering an older message or disambiguating multi-message bursts (human `_pa` turns inject `<inbound_message id="..." />` into `promptOverride`). |
| `bus_read` | `limit` (`int?`, 默认 `20`, 上限 `100`), `include_read` (`bool?`, 默认 `false`), `msg_id` (`string?`), `wait_ms` (`int?`, `0..60000`, built-in Orbit MCP / Runner delegate bounded standby wait when empty) | 读取当前信箱的未读（或最近）直达消息，原子将本次返回的未读消息标为 `read` 并消解仅关联这些消息的待发唤醒票据。In Orbit built-in MCP, optional `wait_ms` holds the turn open on an empty mailbox (e.g., `45000` in Voice Mode, `20000` in conversational turns without uncommitted file edits) until a human `inject` or woken peer/child message arrives or standby is released; Hub forces `wait_ms=0` on `ack`/`include_read`/`msg_id`, cancelled/steered attempts, and `unattended`/`hebi8_patrol`/`subscribed_wakeup` turns. |
| `bus_news` | `topic_id` (`string?`, 留空聚合全部已订阅主题), `limit` (`int?`, 默认 `30`, 上限 `100`), `peek` (`bool?`, 默认 `false`) | 按当前信箱的 `cursor_seq` 拉取增量环境流条目（RSS、共享看板、Webhook 事件、周期简报）。`peek=false` 时原子推进各主题游标。 |
| `bus_subscribe` | `action` (`"list"`\|`"subscribe"`\|`"add_rss"`\|`"post_topic"`\|`"unsubscribe"`\|`"cron"`；内置 Orbit MCP 另含 `"add_github"`；支持别名 `"schedule"`/`"timer"`/`"cancel_cron"`/`"cancel_schedule"`/`"cancel"`), `topic_id` (`string?`), `feed_url` (`string?`), `repo` (`string?`, Orbit `add_github`), `events` (`string[]?`, Orbit `add_github`), `poll_interval_sec` (`int?`), `wake_mode` (`"never"`\|`"match"`\|`"always"`), `wake_filter` (`string?`), `title` (`string?`), `summary` (`string?`), `dedup_key` (`string?`), `schedule_id` (`string?`), `target_kind` (`"direct"`\|`"topic"`), `target_id` (`string?`), `rule_kind` (`"once"`\|`"interval"`\|`"cron"`, 缺省自动推断), `delay_sec` (`int?`), `run_at` (`string?`, RFC3339), `interval_sec` (`int?`), `cron_expr` (`string?`), `timezone` (`string?`, IANA 时区，默认 `"UTC"`), `priority` (`"normal"`\|`"urgent"`), `body` (`string?`), `max_runs` (`int?`) | 唯一唤醒与订阅入口，按 **`webhook -> rss -> github (Orbit) -> cron (兜底)`** 优先级管理订阅、事件源与绑定当前信箱生命周期的定时提醒。`action="list"` 同步返回可用源（`sources`）、当前订阅（`subscriptions`）与活跃定时（`schedules`）；`action="unsubscribe"` 仅传 `schedule_id` 时取消对应定时；`once` 到期投递后自动标记 `completed`，当前会话归档或取消时名下活跃定时自动清理。 |

**MCP 回包捎带（Unread Piggyback）**：除 `bus_read` 外，其余 3 个工具（及隐藏别名 `bus_schedule`）成功返回时，若当前信箱存在 `unread > 0` 的直达消息，均在 MCP `result.content[0].text` 所编码的 JSON 对象顶层附加 `"unread_direct": N` 与一行 `"unread_hint": "You have N unread direct message(s); call bus_read to inspect."`。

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

- `GET /v1/healthz`：真探活——执行 `SELECT 1` 校验 SQLite 读写池健康（吸取外部守护进程「库卡死但 `healthz` 仍返 `200`」的根因教训，库异常时必须返回 `503`），并返回当前进程 `pid` 与启动参数 `--instance-id` 传入的 `instance_id`。
- `POST /v1/mailboxes/upsert`、`GET /v1/mailboxes/list`：注册/更新信箱元数据、唤醒策略与生命周期（`active` / `archived` / `cancelled`），以及只读列举信箱（支持 `host_id` / `lifecycle` 过滤）。
- `POST /v1/mailboxes/presence`：宿主上报会话 `running` / `idle` / `detached` 状态切换（含 `running|detached -> idle` 未覆盖未读自动转唤醒票据）。
- `POST /v1/messages/say`、`POST /v1/messages/read`：直达消息收发（`read` 含单页 `2 MiB` 字节预算分页，仅将实际返回的条目置 `read`；支持 `peek: true` 只读检视未读消息）。
- `GET /v1/hook/check?mailbox_id=...`：极速未读探针（在冷却允许时原子更新 `last_reminded_at` 与 `notified_count`；支持 `peek=1` 只读查询）。
- `POST /v1/news/pull`、`POST /v1/subscriptions/upsert`、`POST /v1/subscriptions/delete`、`GET /v1/subscriptions/list`：订阅管理、只读列举与增量游标拉取（`pull` 含单页 `2 MiB` 字节预算分页，仅对实际返回的条目推进游标）。
- `POST /v1/events/ingest`：统一外部事件/Webhook 投递口（支持投向 `topic_id` 带 `dedup_key` 去重，或直投 `to_mailbox_id` 带 `idempotency_key`）。
- `POST /v1/rss/upsert`、`GET /v1/rss/list`、`POST /v1/rss/poll-now`：RSS 2.0 / Atom 1.0 源管理与手动触发抓取。
- `POST /v1/schedules/create`、`GET /v1/schedules/list`、`POST /v1/schedules/cancel`：定时与 Cron 管理。
- `POST /v1/wake/claim`、`GET /v1/wake/list`：宿主正向认领到期队头 `wake_tickets`（支持 `wait_ms <= 30000` 长轮询，每次成功认领原子返回递增 `lease_seq`）及只读队列查询。
- `POST /v1/wake/inspect`：校验有效租约（`state='leased'`、`lease_seq` 与 `lease_owner`）后，**零状态修改**只读返回该票据 `msg_ids_json` 中当前仍为 `unread` 的全部直达消息与 `feed_seqs_json` 中当前仍未消费（`item_seq > cursor_seq` 且不在 `subscription_consumed_items` 中、且订阅 `active=1`）的 feed 条目。
- `POST /v1/wake/ack`、`POST /v1/wake/nack`：强制校验 `state = 'leased'`、`lease_seq`（`<= 0` 返 `400`）与 `lease_owner`（不匹配返 `409`）；`ack` 支持 `consume_items: true`（或显式子集 `consumed_msg_ids`/`consumed_feed_seqs`）在同一写事务内原子标已读并记录 `subscription_consumed_items`，仅沿连续已消费前缀推进 `subscriptions.cursor_seq`（不吞同主题更早的普通未读条目）；`nack` 带退避延迟归还（已全部消费的票据直接置 `skipped`）。
- `POST /v1/messages/ack`：按 `msg_ids` 或 `idempotency_keys` 精确标读指定直达消息并顺手清理已全消费的待唤醒票据。
- `POST /v1/admin/fence` 与 `GET /v1/admin/snapshot`（兼容 `POST /v1/admin/snapshot`）：`fence` 在主备交接快照期间冻结所有写接口（返回 `503`）并暂停后台定时/RSS 轮询；`GET /v1/admin/snapshot` 在单写者连接上执行 `VACUUM INTO` 临时文件并将一致性 SQLite 快照字节直接流式传回调用方（本地 Socket 与异机 `--bus-url` 通用）后立即清理临时文件。

---

### 5.1 ADE Wave 2 administration

The [backplane contract](../ux/ade-roadmap-and-pipeline-spec.md#api) is available through the authenticated Hub API. The browser never connects to the daemon. The MCP `tools/list` catalog exposes 9 tools for Orbit (5 `orbit_*` child tools + 4 `bus_*` tools, unifying cron/timers inside `bus_subscribe`) and 4 for standalone `h8o-busd`, while retaining `bus_schedule` as a hidden `tools/call` execution alias routed through the existing `bus-schedule` Runner delegate.

| Hub request under `/api/v1/bus` | Daemon operations and guarantees |
|---|---|
| `GET /backplane?includeSettled=0&feedLimit=30&ticketLimit=50` | One health probe and six concurrent reads (`wake`, `mailboxes`, `subscriptions`, `schedules?state=active`, `topics/recent`, `rss`) share a 3 s deadline. The response includes local presence, gates, barriers, active edges, alerts, `schedules` (enriched with task/project titles, never `null`), `counts.githubFailing` (Hub SQLite), and existing Runner samples. Disabled or unhealthy daemons leave Hub-owned projections intact. Failed sections appear in `unavailable` with unknown counts omitted. A Hub database failure returns `500 ERR_BUS_BACKPLANE`. |
| `GET /messages/peek?mailboxId=…` | Forces `POST /v1/messages/read` with `peek:true`. Page unread messages after `afterSeq` (default 0, `limit` 1–100, default 20), or specify only `msgId` for an exact lookup including read messages. `remainingUnread` counts the entire mailbox. Only this inspection fetches message bodies for the backplane. |
| `GET /subscriptions` | Uses `GET /v1/subscriptions/list` with `mailbox_id` or `all=1&host_id=orbit-hub` for active mailboxes. `include_inactive=1` includes inactive subscriptions. The Hub filters `topic_id` exactly. No mailbox registration, notification, ACK or cursor movement occurs. |
| `POST /alerts/resolve` | Hub SQLite write (`ResolveBusAlertRequest{alertKey?, taskId?}` → `ResolveBusAlertResponse{resolvedCount}`). Closes matching open `hop_ttl_circuit_breaker` / `wake_ticket_dead_letter` / `bg_wake_circuit_breaker` inbox items and broadcasts `bus.state_changed` (`alertResolved: true`); `POST /v1/bus/read` also auto-resolves hop alerts for messages marked read. |
| `DELETE /rss/{sourceId}` | Proxies `POST /v1/rss/delete` with `source_id`. Fencing blocks the write. A single transaction removes only the source and notifies the poller after commit. In-flight polls recheck the source inside the ingestion transaction. Topics, items, subscriptions, cursors, sparse consumption and tickets survive. |

The Hub enriches sampled wake tickets with optional `feedTitles` and `runs`. Titles come from matching item sequences in the same feed sample. A direct wake uses the matching `bus_wake` receipt and task. Spawned work uses the first attempt of each matching system-created task in that project, keyed by ticket and item. Each run exposes the task ID, attempt ID, state and optional title. Acknowledging a ticket confirms delivery only. The UI shows execution outcomes only for these linked attempts. This projection reads no message bodies and advances no cursors.

The daemon serves the following projections through its read pool, including while fenced.

- `GET /v1/wake/list?view=backplane&host_id=orbit-hub` counts pending, leased and failed tickets before sampling in one transaction. Each group has its own `limit` (1–200, default 50). Pending and leased use FIFO order. Failed tickets and the optional merged `acked`/`skipped` group (`include_settled=1`) use newest update and highest sequence first. The view excludes `state` and `mailbox_id` filters.
- `GET /v1/mailboxes/list?lifecycle=active&host_id=orbit-hub&stats=1` includes physical `unread_direct` counts, including silent messages and zeroes. Subscription lag excludes individually consumed items beyond the cursor.
- `GET /v1/topics/recent` returns global summaries by descending item sequence (`limit` 1–100, default 30). `GET /v1/rss/list?enabled_only=1` supplies the count of sources with at least three consecutive failures.

Webhook administration stores [typed spawn options](data-model-and-contracts.md#webhook-spawn-options) in the Hub database. The public HMAC ingress remains `POST /api/hooks/{source}`. When `X-GitHub-Event` is present (`workflow_run`, `check_suite`, `release`, `pull_request`, `issues`, `push`), the receiver extracts concise titles, summaries, `html_url`, `severity` (`urgent` for `failure`/`timed_out`/`cancelled`, else `info`), and structured `event`/`action`/`status` variables for `fact_template` (and default structured facts) while preserving generic JSON webhooks unchanged.

### 5.2 Zero-config GitHub ETag polling sources & `subscribed_wakeup` notifications

- **Built-in GitHub ETag sources (`github_sources`)**: Managed via authenticated Hub endpoints `GET /api/v1/bus/github`, `POST /api/v1/bus/github` (upsert and `action="poll_now"`), `DELETE /api/v1/bus/github/{sourceId}` (subject to default-deny worker token restrictions like `/api/v1/bus/webhooks`), and CLI `h8o bus github` (`gh`). Within `bus_subscribe`, `action="add_github"` (and `action="subscribe"` on `github:<owner>/<repo>` with `wake_mode="match"|"always"`) auto-ensures an enabled `inbox` `github_sources` row strictly for workspace-registered Orbit project repos or pre-existing `inbox` sources (rejecting arbitrary unregistered repos with `403 ERR_GITHUB_REPO_UNREGISTERED` on `add_github`, and attaching `source_active: false` + `warning` on `subscribe` when no poller covers the topic). The Hub polls selected endpoints (`workflow_runs`, `releases`, `pulls`) with `If-None-Match` conditional requests (`304 Not Modified` consumes zero GitHub API quota). Authentication discovers local `GITHUB_TOKEN` -> `GH_TOKEN` -> cached `gh auth token` in memory (never written to SQLite), silently falling back to anonymous public access. First polls establish baseline cursors with zero historical flooding; Actions runs key both cursor and dedup state by `(run_id, run_attempt)` so re-runs notify cleanly; subsequent new events route to `inbox` (`/v1/events/ingest`, `topic_kind="custom"`) or `immediate` (`bus.Say`) and signal matching `wake_gates`. Partial multi-endpoint or delivery failures preserve prior ETags and cursors until all endpoints succeed, and polls whose source row was concurrently edited or deleted discard stale results atomically without overwriting updated cursors. Sources with `>= 3` consecutive failures surface in `BusBackplaneResponse.Counts.GitHubFailing` and the Pipelines `待处理` view.
- **Per-attempt `subscribed_wakeup` presence & on-demand human notifications**: Each attempt persists `turn_presence_mode` (`human_present` | `subscribed_wakeup` | `unattended` | `hebi8_human` | `hebi8_patrol`) at creation/dispatch so toggling the UI subscription bell never mutates historical turns. Non-PA background wakeups on subscribed tasks (excluding child initial attempts, `review_gate:*` turns, and explicit delegated sibling/parent turns) run in `subscribed_wakeup` mode with a compact `<turn_presence>` directive (`<= 280` chars; budget reserve uses the max across all presence modes to stay strictly within `WorkingViewMaxTotalUnits = 5,000`). Silent `subscribed_wakeup` / `hebi8_patrol` completions (0 `bus_say(to="user")` and 0 mid-turn human inputs) suppress `"completed"` human notifications and skip dirtying Hebi8's unread inbox; `bus_say(to="user")`, `approval.requested`, and terminal failure states always notify immediately.

---

## 6. 与 Orbit 既有机制及规划中内嵌 Terminal 的衔接路线

### 6.1 与 `h8o-hub` / `h8o-runner` 的分阶段平滑集成（零退化基线）

1. **阶段一（已落地：独立 Module 就位）**：
   - 全部守护进程实现收敛在独立目录 `busd/`（`github.com/Hebi8/hebi8-Orbit/busd`），产出单二进制 `bin/h8o-busd`；与主仓库 `go.mod` 双向保持零 Go package import 耦合。
2. **阶段二（当前已落地：Hub 宿主桥接、跨机零端口暴露与排队去重闭环）**：
   - **同机 Sidecar 自动托管、父进程看护与崩溃重启隔离**：
     - `h8o-busd up --parent-pid <pid> --instance-id <id>` 看护父进程（Unix 每 `2s` `syscall.Kill(pid, 0)` + 直接父进程变更检测；Windows 一次性 `OpenProcess(SYNCHRONIZE, ...)` 持有同一进程内核句柄 `WaitForSingleObject` 等待，彻底消除 PID 复用误判），防止宿主被 `SIGKILL` 时残留孤儿 `h8o-busd`；
     - `h8o-hub` 通过 [bus_bridge.go](../../../internal/hub/bus_bridge.go) 严格在 Standby Gate（`gate.Active()`）放行后的 `Server.StartMaintenance` 中自动托管同目录 `h8o-busd`（支持 `--bus-bin` / `--bus-socket` / `--bus-url` / `--bus-token` / `--disable-bus` 启动参数与 `hub.yaml` 对应字段）：Unix 走 `<DataDir>/busd/busd.sock`，Windows 走 loopback 随机端口 + Bearer Token，日志落 `<DataDir>/logs/busd.log`；托管拉起前清理/等待旧崩溃残留 Socket 并校验 `/v1/healthz` 的 `instance_id` 精确匹配新实例；主备 Hub 交接进入围栏时同步调用 `POST /v1/admin/fence` 冻结源端 `busd` 写入，再经 `GET /v1/admin/snapshot` 流式拉回一致的 `data/busd/bus.db` 纳入交接包（支持异机 `--bus-url`）；若交接失败回滚则同步解围栏，`WakeClaimLoop` 暂停而非退出协程立即自动恢复；`Server.Shutdown()`（含正常退出、主备降级 `Demoted` 与自更新重启）中优雅停止 `WakeClaimLoop` 并 `SIGTERM`（3s 后兜底 `Kill`）回收子进程。
   - **跨机零端口暴露接入（`Runner Socket <-> Hub <-> busd`）**：
     - `h8o-runner` 本机 Unix Socket 暴露 `/delegate/bus-{say,read,news,subscribe,schedule,hook-check}` 及只读别名 `/bus/hook-check`（请求上限 `4 MiB`，响应读取上限 `32 MiB`）：有 `X-Orbit-Delegate-Token` 时复用活跃 Attempt 强校验并注入权威 `callerTaskId`/`callerAttemptId`；真实 Agent `PostToolUse` Hook 子进程仅继承 `ORBIT_RUNNER_SOCK` 无 `ORBIT_DELEGATE_TOKEN` 时，`h8o bus hook-check` 自动携带 `cwd`（及可选 `ORBIT_TASK_ID`），由 Runner 在内存中按工作目录最长前缀严格匹配唯一活跃 Attempt（无匹配或歧义静默返空）；
     - `plan` 等只读模式下放行 `bus-read`、`bus-news`、`bus-hook-check` 以及 `bus-subscribe`/`bus-schedule` 的 `action="list"`，拒绝其余写操作（`403`）；
     - `h8o mcp-serve`（[internal/mcpserver](../../../internal/mcpserver/server.go)）收敛至 **9 个工具**（5 个 `orbit_*` 子会话工具 + 4 个 `bus_*` 会话总线工具，将定时/Cron 合入 `bus_subscribe` 并保留 `bus_schedule` 为隐藏执行别名），并在 Runner 的 `orbitBuiltinMCPTools` 中自动免弹窗放行（`bus_read` / `bus_news` 标为只读）；
     - 除 `bus_read` 外，会话经 `/api/runner/delegate/*` 调用任何 `orbit_*` 或 `bus_*` 工具成功返回时，若调用方信箱经 Orbit Store 核对后存在有效未读直达消息，Hub 自动在顶层 JSON 附带 `"unread_direct"` 与 `"unread_hint"`；Hook 预览与提醒跨页扫描（`after_seq`）并立即精确标读清理已撤回/已派发的陈旧 `pending_input:*` 镜像（防超过 100 条撤回镜像遮蔽后续真实消息），同时实时取用编辑后的最新正文；
     - Hub 认证路由暴露 `/api/v1/bus/{status,say,read,news,subscribe,ingest,rss,schedule}`，终端 CLI 新增 `h8o bus` 子命令组（会话内自动走本机 Runner Socket，会话外自动走 Hub REST；`h8o bus hook-check` 硬钳制 `<= 150ms` Fail-Open，`exit 0` + `0` 字节 stdout）。
   - **会话生命周期同步、中途发言与排队去重闭环**：
     - Orbit Task `tsk_...` 统一映射 `busd` 信箱 `task:<taskID>`（`host_kind="orbit"`, `host_id="orbit-hub"`），所有状态跃迁出口（含派发、终态、`ReconcileRunnerHello` 重连对账）统一通过按 `taskID` 串行化的 `BusBridge.SyncTaskFromStore` 从 SQLite 权威同步，彻底杜绝快速结束 Attempt 竞态回写卡死；父会话归档/恢复/删除同步级联整棵子会话树所有信箱；
     - 在当前会话中，MCP 的 `bus_say(to="user", body=..., end=true)`（或 `items=["...", "..."]` 连发最多 8 条非空短句，`body` 与 `items` 同传时 `body` 作为首条，`end=true` 仅标在末条上）和 CLI 的 `h8o bus say --to user --body ... --end` 将该条 `Say` 标记为本纪元正式收尾答复（`finalSay`，折叠尾部模型寒暄），仍由 ACP 结束当前回合；未传 `end=true` 的前导/中途 `bus_say` 则在回合末尾让位于原生 60ms 流式 `Detail`（优先级 `finalSay > finalText > prose > say`，且工作边界自动清空工具前杂念）。前端对活跃回合连续到达的多条短 `Say` 以 `1.3s` 节拍逐条弹出并保持零高度抖动的 Telegram 式输入微指示（历史快照 0ms 直出，新 `input` 或终局 `Detail` 到来时立即冲刷）。该标志仅供用户目标使用，回复引用与阶段经本地 Outbox 断线重放后保持不变。
     - `bus_say(to="user")` 不进 `busd` 队列，直接向当前活跃 Attempt 写入 `EventACPMessageBatch`（`visibility="raw_acp"`, `source="bus_say"`）并广播；`bus_say(to="@parent" | "tsk_...")` 校验目标存在且未归档后投递 `busd` 并在发送方时间线写入 `EventDelegationSent`；
     - 运行中的普通会话和 Hebi8 共享人工追问通道。无路由、模型、批注、引用或 Steer 覆写的追问先在 Orbit 排队，再镜像到当前信箱。人工追问使用 `urgent` 和 `no_wake`，同类按发送顺序排在自动消息前面。未读取时由原生队列处理下一轮。显式打断仍走 Steer。排队镜像不触发额外唤醒。
     - 代理的 `bus-read` 请求通过 `hold_pending` 保留待发项的未读镜像。只对默认未读页先排人工追问，带游标的查看、历史回读、精确消息查询和唤醒票据不改变顺序。MCP 和会话内 CLI 发送 `defer_ack`，将 `input_receipts` 与正文拆开，完整写出工具结果后才用同一委托接口回传 `ack`。确认绑定当前任务、回合、信箱消息 ID 与正文摘要。Hub 在事务内复核编辑、撤回、取消与 Steer 状态，只消费仍匹配的输入，再精确标读镜像。重复确认不生成第二条时间线记录。未升级的客户端以 Hub 成功写出 HTTP 响应为确认边界。
     - 写出前中断可重新读取，未确认的输入留给下一轮。跨进程传输不承诺恰好一次，工具已收到但确认未抵达时优先保留追问。常规历史消息仍可经 `include_read` 或 `msg_id` 查看。
     - **Bounded Continuous-Turn Standby (`bus_read(wait_ms=0..60000)`)**: To avoid post-`bus_say` turn-close overhead and preserve hot KV caches during active conversations (`agy`, `claude`, `codex`), `bus_read` accepts an optional `wait_ms` (`0..60000`; `45000` in Voice Mode, `20000` after brief 1–3 sentence Q&A turns closed via `bus_say(end=true)` without pending file-edit delivery or concluding native `Detail` reports). Both MCP `SocketBackend` and Runner `postHubDelegate` replace the fixed 30s HTTP client timeout with a per-call `30s + wait_ms` context deadline when `wait_ms > 0`, while keeping `bus_say` untouched (`<50ms`, preserving Category A offline outbox fallback). Hub maintains an ephemeral in-memory standby registry keyed by `taskID` (zero new SQLite tables/columns, zero new HTTP routes) and always releases `lockTaskMailbox` before sleeping. Before reading (initial and post-wake), Hub mirrors eligible queued `inject` inputs idempotently via `pending_input:<id>` so `agy`/`codex`/`claude` deliver through the existing 2-phase `Receipts -> confirmInTurnInputs` path with single-delivery suppression (skipping `_session/steering` double-push on `codex`/`claude` and avoiding `PreInvocation` double-drain on `agy`). Woken direct `bus.Say` / child receipts wake standby immediately; `POST /api/tasks/{taskId}/voice-interrupt` with `{releaseStandby: true}` (fired on Voice Call hangup with zero SQLite writes) as well as `cancel`, `steer`, `archive`, and `queue` follow-ups break standby in `<10ms` returning empty messages. Hub enforces `wait_ms=0` on `ack`, `include_read`, `msg_id`, inactive/cancelled/steered attempts, and `unattended`/`hebi8_patrol`/`subscribed_wakeup` modes.
     - `WakeClaimLoop(host_id="orbit-hub")` 按 `taskID` 持有与 `bus_read` 共用的互斥锁，认领到期唤醒票后先调只读 `/v1/wake/inspect` 精确拉取本票真实直达消息与未消费 feed 条目（若已全部消费或仅含 `pending_input:*` 镜像则直接 `AckWake(consume_items=true)` 不发空唤醒；若目标 Task 刚启动活跃 Attempt 则同步 `presence="running"` 并 `NackWake` 留给活跃回合处理），再携带绑定到新 `attemptID` 的 `bus_wake:<ticket_id>` 原子幂等凭据调用 `followupTaskWithTrigger`（若未派发前因 `ERR_HEBI8_OPENING` 等失败走 `FailUndispatchedAttempt`，同一写事务回滚删除该 `bus_wake` 凭据确保 `NackWake` 后可重试），**仅在提交成功（2xx）后**调用 `AckWake(consume_items=true)` 原子标已读并按连续前缀推进订阅游标，提交失败则 `NackWake` 保持消息与游标完整无损。
   - **子会话回执**。Hub 在 `child_parent_notifications` 固定单次或批次的 `receipt_batch_key`，用同一键向父信箱幂等投递，并在 Hub 写事务内确认通知、追加 `task.child_receipt`。总线暂时不可用时保留待投递项。显式关闭总线的部署沿用直接追问路径。
     - 运行中只提示未读和消息引用。空闲时，仅有子回执的票据合并为一次 `child_result`，混有其他消息时沿用 `followup`。Agent 可用 `bus_read(msg_id=...)` 取回完整内容，时间线可独立展开。
     - 用户停止时以 `attempts.cancel_requested` 和 `cancel_reason_kind='human'` 为准，保留普通回执并禁止自动唤醒。按回合序号找到下一次普通回合，以 Hub 的 `started_at` 区分恢复前后的回执。Steer 不计为用户停止。
   - **Runner 托管后台命令单次唤醒（`h8o bg`，零改动 `busd/`）**：`h8o-runner` 托管的长耗时后台命令退出或超时后经 `POST /api/runner/bg/complete` 投递单条幂等直达消息（`from_mailbox_id="system:bg_job"`, `idempotency_key="bg_exit:<jobId>"`, `meta.kind="bg_job_exit"`）到 `task:<taskId>`。Hub 在 `tasks.bg_wake_jobs_json` 独立追踪连续后台唤醒上限（**`8` 次**，人类追问/Steer/重试/审批决定重置为 `[]`），并将系统信封 `auto_hop_count` 钳制在 `[1, 4]`（保留原有跨会话跳数而不误判为 `0`），在不改动 `busd/` 与 `WakeClaimLoop` 核心 5 跳熔断逻辑的前提下放行第 1..8 次后台唤醒、在第 9 次置 `no_wake=true` 并记录 `task_blocked` 告警；任务运行期通过 `h8o bg status/logs` 读取终态作业时由 Runner 调 `POST /api/runner/bg/ack` 标读消票并释放对应额度，避免 `running -> idle` 重复唤醒。

### 6.2 构建、跨平台发布与 Fleet 自更新联动

- **构建、CI 与发布（阶段二已全链路打通）**：
  - 根目录 [Makefile](../../../Makefile) 的 `build`、`build-bus`、`build-all` 均以 `CGO_ENABLED=0` 静态构建 `h8o-busd`；`test-bus` 纳入 [ci.yml](../../../.github/workflows/ci.yml) 与 [release.yml](../../../.github/workflows/release.yml) 验证门禁；
  - [release.yml](../../../.github/workflows/release.yml) 在 Unix Release 归档（`linux/darwin × amd64/arm64`）与 [scripts/package-mac-app.sh](../../../scripts/package-mac-app.sh) 在 macOS `hebi8-Orbit.app/Contents/Resources/bin/h8o-busd` 中同步打包并签名 `h8o-busd`。
- **Fleet 自更新联动（阶段二已落地）**：
  - `h8o-busd` 启动时固化 canonical 可执行文件路径，收到 `SIGTERM` / `SIGINT` 或父进程消失后有序关闭监听、排空在途请求并安全关库；
  - [internal/updater/updater.go](../../../internal/updater/updater.go) 提供 `ArchiveContainsBinary` 与支持首次增量安装新伴随二进制的原子 `InstallBinaries`（失败回滚时同步清理新建文件）；
  - `h8o-hub`（[internal/hub/updater.go](../../../internal/hub/updater.go)）与 `h8o-runner`（[internal/runner/updater.go](../../../internal/runner/updater.go)）在 `self_update` 检测到新版发布包包含 `h8o-busd` 时自动将其原子替换/安装到同目录，随 `h8o-hub` 重启无缝切至新版 `h8o-busd`；同时在正式版 `h8o-hub` 首次跨代升级启动且同目录缺少 `h8o-busd` 时提供后台 SHA-256 校验自愈补装并自动拉起 `BusBridge`；[scripts/install.sh](../../../scripts/install.sh) `--all` 同步安装 `h8o-busd`。对不含 `h8o-busd` 的旧归档或单测归档则向后兼容跳过。

### 6.3 与规划中「Orbit 内嵌 Terminal」的正交分工

Orbit 后续补齐内嵌 Terminal 时，与 `busd` 保持清晰的双平面正交，不混用通道：

- **交互式字节流平面（Terminal PTY Plane）**：由目标机器上的 `h8o-runner` 直接在当前会话隔离 `worktree_path` / 普通文件夹 `cwd` 下分配原生 PTY，经 Runner <-> Hub 二进制 WS 通道低延迟透传至前端按需展开的底部抽屉（默认收起，不挤占现行 v4 对话区、`RightCard` 与分屏子会话布局）。用于人手即时敲命令、跑单测、看实时日志。
- **异步事件平面（`busd` Event Plane）**：用户在内嵌 Terminal 中启动的长耗时脚本、后台 dev server 监控或 Git hook，可通过一行 `h8o-busd say --to task:<id> "..."` 或 `h8o-busd ingest --topic ...` 将结构化结果投回会话信箱或 `news` 流——让「人手终端操作」与「Agent 异步感知唤醒」自然闭环。

### 6.4 Wave 1–3 生产能力全景（已全量落地）

在阶段二基础桥接之上，Orbit 已完成 Wave 1–3 全链路生产化收口（纯 Go `CGO_ENABLED=0`，SQLite 单写者 WAL + `BEGIN IMMEDIATE`，保持 `h8o mcp-serve` 严格 **9 个内置工具** [含 `bus_schedule` 隐藏别名] 与 v4 前端布局零退化）：

#### Wave 1：防环、信封、跨适配器增量上下文与断网补传
- **不可伪造信封与 Hop-TTL 熔断**：所有经 Hub 代理进入 `busd` 的消息均由 Hub 权威注入 `meta.orbit_envelope`（`tier`、`role`、`project_id`、`trace_id`、`auto_hop_count`），Agent 无法伪造；`WakeClaimLoop` 在 `auto_hop_count >= 5` 时熔断拦截并将消息标记 `no_wake=true`（保留 `unread` 供人工核查，写入 `bus.alert` 事件），人类直发操作重置跳数为 `0`；单票反复 `nack` 超限后进入死信（`state='failed'`）解除队头阻塞。
- **跨适配器 `<cross_adapter_delta>`**：同一 Task 切换底层执行器（如 `agy` → `codex` / `claude`）时，仅增量注入上次切换后新增的可见轮次与交付摘要，避免全量回灌烧穿上下文。
- **静默广播与主人在线状态**：`@all` / `@alls` 扇出默认 `no_wake=true` 静默落箱（显式 `wake: true` 受目标数与权限门禁约束）；`workspace_presence` 表维护全局在线态（`online` / `busy` / `away` / `sleeping`），经 `GET/PUT /api/v1/bus/presence` 管理，并同步向 `workspace:presence` 主题写入零唤醒保留事件。
- **Claim Check 按需拉全文与 Runner 断网补传**：单条直达消息超过 `1600` runes 或单票超过 `8000` runes 时，自动折叠并附带 `bus_read(msg_id=...)` 指针（支持按 `msg_id` 精确读全文且不误伤其余未读）；跨机 `h8o-runner` 侧内置 SQLite `bus_spool` 断网缓冲队列，Hub 断联恢复后按 `idempotency_key` 幂等补发，零消息丢失。

#### Wave 2：受控唤醒有向图、Fan-in Barrier、Review Gate 与外部门闩
- **受控单向唤醒有向图（`wakeup_edges`）、监听攒批唤醒与 `@root` 紧急直通环**：
  - `tasks` 表记录 `root_task_id`、`settle_policy`、`barrier_group`、`after_task_id`；`Hebi8` (`_pa`) 创建顶层项目会话时通过 `delegatedByTaskId` + `notifyUpstream: true` 登记 `kind='delegation'` 边（保持 `parent_task_id=""` 严守 v4 不变式），普通正常完工回执按 `CompanionSettingsView.wakeBatchThreshold`（默认 `3`，范围 `1..20`）在 Hub 侧缓冲攒批，达到阈值或在途监听归零时合并单次唤醒 `Hebi8`（失败/阻塞/紧急直通不攒批；若已消费完缓冲回执则丢弃多余的合成 `delegation_batch_flush` 提醒防空醒）。
  - Agent 间直达消息与定时唤醒严格校验有向白名单（本人、`Hebi8`、直属父子、同父兄弟、或 `wakeup_edges` 中的有效边），越权跨任务返回 `403 ERR_WAKEUP_PATH_FORBIDDEN`。
  - 叶子子会话遇阻可用 `to="@root"` + `priority="urgent"` 0ms 穿透门闩直达 `root_task_id`（非叶子返回 `400 ERR_ROOT_LOOP_LEAF_ONLY`，非 `urgent` 返回 `400 ERR_ROOT_LOOP_REQUIRES_URGENT`），并自动幂等激活 `kind='root_return'` 双向边构成根⇄叶闭环；存在未解锁 `review_gate` 或活跃下游 `pipeline` 边时，普通优先级 `@parent` 消息自动附带 `no_wake=true` 静默落箱。
  - 子会话支持 `after_task_id` 串行/扇出流水线（前置成功且门闩通过后压住前置单条父唤醒并携带交付物启动下游；前置失败/取消/升级时级联取消未启动的下游）。
  - **关键状态机护栏（R2 收口）**：
    - `attempts.wave2_settled`（终态原子置 `0`，全部 Wave 2 编排持久化后置 `1`）由 `RecoverPendingOrchestration` 启动及巡检幂等补跑，彻底消除终态提交后进程重启的丢失窗口；
    - 人类 Steer 换轮过渡窗口（`active_attempt_id != ''`、`pending_steer_input_id != ''` 或 `pending_queue_drain == 1`）内严禁级联取消下游流水线任务；
    - 归档尚未启动（`state='queued'`、0 次 Attempt）且含有效 `pipeline` 入边的任务时，同事务将其置为 `cancelled`，防止后续 `Unarchive` 留下无入边僵尸任务卡死 Barrier；
    - 扇出流水线（`A -> B` 且 `A -> C`）单个下游启动失败时，在失败写事务内为该下游自身写入持久化 `child_parent_notifications`（`pipeline_start_failed:<childTaskID>`），独立上报父会话且耐受 `needs_verification` 延迟投递；
    - 增量迁移列索引（`bus_delivered`、`pending_step`、`wave2_settled`）严格在 `ensureColumnTx` / 表结构迁移完成后创建，保障旧库平滑零报错升级。
- **同批并行子会话 Fan-in Barrier**：
  - Agent 派发子会话默认 `settle_policy="barrier"`（`barrier_group` 默认为派发回合 `delegated_by_attempt_id`），人手 REST 默认 `immediate`。
  - `ProcessPendingChildNotifications` 在全部同组兄弟收敛或任一兄弟失败/需核对/审查升级时，将已就绪结果合并为一条信箱回执。每批用固定成员生成去重键，按 §6.1 的消费与唤醒规则处理。
- **Hub 托管 `Worker ⇄ Reviewer` 有界门闩环与 1-Shot 第三方异构仲裁（`task_review_gates`）**：
  - 子会话可声明 `reviewGate`（`adapter`/`model`/`effort`/`rubric`/`maxRounds` [默认 2 轮、上限 3 轮]、以及 `allowedFiles`、`closedDecisions`、`arbiter: {disabled, adapter, model, effort}`），由 Hub 状态机在同父下派生/复用深度为 1 的兄弟 `reviewer`（`notify_parent=false`），通过 `<review_verdict status="approved|changes_requested">` 驱动零父唤醒自修订、通过解锁（发 `review:<workerTaskId>=approved` 事实信号）或超轮直接升级、争议仲裁后一次性呈报父会话。
  - **Objective Delivery Anatomy, `allowedFiles` Boundary Check & De-Biased Final Check**: Hub inspects changed files from `gitops.ComputeMirrorDiffStats` (or plain-folder `attempts.folder_changes_json`) to attach a compact 4–8 line `DeliveryAnatomy` and `BoundaryViolations` (for files outside `allowedFiles`) to Reviewer prompts, Arbiter prompts, `ChildResultMeta`, and Parent receipt bodies (`客观变更骨架` and `第三方异构仲裁` render before `结论摘要:`). Parent wakeup badges are de-biased to `[Review Gate: CONVERGED by <reviewer> (round N) · 待主线程终验]` or `[Review Gate: ESCALATED (round N) · ARBITRATED by <arbiter> (<ruling>)]` (or `[Review Gate: ESCALATED after N round(s)]` without an arbiter).
  - **Worker `<review_dispute>` & 1-Shot 3rd-Party Heterogeneous `Arbiter`**: During a revision round (`state='revising'`), if a blocking review demand conflicts with `closedDecisions` or `allowedFiles`, the Worker may emit `<review_dispute>...</review_dispute>` instead of bloating code. An explicit Worker `<review_dispute>` transitions `task_review_gates` to `state='arbitrating'` (`pending_step='spawn_arbiter'`, crash-recovered by `RecoverPendingOrchestration`, treated as locked alongside `active`/`in_review`/`revising`), spawning at most **1 read-only turn** of a depth-1 sibling `arbiter` (`notify_parent=false`, auto-selecting an online adapter distinct from both Worker and Reviewer in `[claude, agy, codex]` order, defaulting `claude` arbiters to `model="opus"` and `thought_level="high"` when unspecified, falling back to an adapter distinct from Reviewer on 2-adapter machines, and failing open directly to `escalated` if no arbiter route is online); ordinary Reviewer `changes_requested` verdicts at `current_round >= max_rounds` without `<review_dispute>` escalate directly to Parent without spawning an Arbiter. The Arbiter never loops back to Worker or Reviewer; upon emitting `<arbiter_verdict ruling="uphold_worker|uphold_reviewer|split">...</arbiter_verdict>` (or failing), Hub transitions the gate to `escalated` and wakes Parent once with all three perspectives.
  - `task_review_gates` 通过 `pending_step`、`revise_input_id` 与 `revise_attempt_id` 精确绑定第 2+ 轮修订对应的预期输入/Attempt（在排队消费、回合内 `bus_read` 销队或 Steer 接替时同步更新），避免被修订入队前已在跑的旧人工追问 Attempt 抢先消耗审查轮次。
- **`spawn:<projectId>`、`WakeGate` 与 HMAC Webhook 接入**：
  - `WakeClaimLoop` 原生处理虚拟信箱 `spawn:<projectId>`，按 `idempotencyKey="bus_wake:<ticketId>:m:<msgId>"`（或 `:f:<itemSeq>`）逐条原子创建全新顶层项目会话（严禁 `ssh_deploy`）；当正文超过 `64 KiB` 时，先将 100% 未截断原文持久化到 `<DataDir>/blobs/<aa>/<bb>/<sha256>` 并登记 `delivery_blobs`，在截断到 `64 KiB` 的 `Goal` 尾部显式附上磁盘路径与 `/api/blobs/<sha256>` 指针，零静默丢尾。
  - `wake_gates` 支持多事实联合门闩（`task:<taskId>=<state>`、`review:<workerTaskId>=approved`、手动/事件/Webhook 信号）与 `not_during_presence` 联动，人回在线（`PUT /api/v1/bus/presence`）时自动重估触发；当监听的未满足 `task:<id>=succeeded` 或 `review:<id>=approved` 对应任务进入不可恢复终态失败/过期/取消（含建门前已秒败竞态）时，自动失败短路（`meta.short_circuited=true`，附带 `error_code`/`error_detail` 唤醒回传；若已有直属子会话 `notify_parent_on_finish=1` 或活跃 `delegation` 唤醒边则置 `no_wake=true` 防双醒）。
  - `POST /api/hooks/{source}` 提供免会话 Cookie 的窄入口 Webhook，强校验 `X-Orbit-Signature-256` / `X-Hub-Signature-256` HMAC-SHA256（`401 ERR_WEBHOOK_SIGNATURE`，body 上限 `2 MiB`），支持 `inbox`（零唤醒写主题 + 游标积攒）与 `immediate`（直达目标会话或 `spawn:<projectId>`），管理接口 `GET /api/v1/bus/webhooks` 永不回显明文密钥。

#### Wave 3：`Hebi8` 人类隐式参与订阅 Inbox 与全表无损主备交接
- **隐式参与登记（`human_participated_tasks`）与零空醒原则**：
  - 凡人类亲自参与过的会话——包括① `Hebi8`（`_pa` 主对话，用于人类桌面系统通知与侧栏未读提醒，但严格排除在 `ListHebi8Inbox` 与 `GetHebi8ActivitySummary` 之外）及人类创建的全部顶层会话；② 人类亲自回复 / 排队 / 编辑排队 / Steer / 审批 / 批注过的任意子会话（`parent_task_id != ""`）——在同一写事务内自动幂等登记进 `human_participated_tasks`；由父 Agent 自主派生且人类从未亲自交互过的纯后台子会话不自动塞入，且 `hebi8_patrol` 静默巡检回合不推进人类未读通知，保持高信噪比。
  - 全程严守 **`wake_mode = "never"` 与 `suppress_wake: true`（零后台空醒）**：已登记任务产生关键跃迁（`attempt.finished`、`delivery.published`、`approval.requested`、`task.blocked`、`task.cancelled`、`task.state_changed` 转 `failed`/`waiting_resource`、`queue.updated` `dispatch_blocked`）时原子推进 `last_event_seq` 与紧凑 `last_summary`，并在 `BusBridge` 启用时以 `suppress_wake: true` 镜像写入 `busd` 主题 `hebi8:inbox`（自动将 `Hebi8` 主信箱订阅维护为 `wake_mode="never"`、`wake_filter=""`，保留 `urgent` 级别供 UI 与人工展开查阅，**0 后台空醒、0 偷跑额度**）。仅当会话间存在显式监听边——直属父子 `orbit_spawn_child`（`notify_parent=true`）、`h8o tasks new --watch` / `notifyUpstream: true` 登记的 `delegation` 边、或显式 `WakeGate`——才在完工或终态失败时单次唤醒监听方；`Hebi8` 发起的顶层非 `_pa` 任务同样登记入 `human_participated_tasks`，任务归档/恢复/删除同步维护 `active` 与行清理。
- **API、CLI 与低开销 `<hebi8_participated_inbox>` 注入**：
  - `GetHebi8ActivitySummary` and `ListHebi8Inbox` share the unified top-level eligibility predicate (`human_subscribed = 1`, active/fired `delegation` edge, or `feed_alert`-woken/spawned top-level non-`_pa` tasks), strictly excluding unsubscribed child sessions and `Hebi8`'s hidden background child sessions (`parent.project_id == "_pa"`).
  - 提供认证接口 `GET /api/hebi8/inbox`（`?all=1` 返回未读项、最近 30 条已读项以及未解除总线告警 `alerts`，按需审批/阻塞/失败 > 已触发委派 > 待评审排序）、`POST /api/hebi8/inbox/ack`（支持 `upToSeq` / `taskIds`）、`POST /api/v1/bus/alerts/resolve`（一键消除未解除总线告警）与终端命令 `h8o hebi8 inbox [--ack] [--all] [--up-to-seq <seq>] [--task <id>] [--json]`。前端 `PAPage` 通过顶栏「信箱」图标按钮在右侧互斥抽屉内呈现（移除 Composer 上方的「快速汇总」与折叠信箱条）。
  - 手动已阅按行提交 `{taskIds:[taskId],upToSeq:lastEventSeq}`，整批提交 `{upToSeq:maxEventSeq}`。主库在写事务内按任务推进至 `MIN(last_event_seq, H)`，保留并发的 H+1。跳转、预览与已阅均不发送汇总或唤醒会话。
  - 人类在 `Hebi8` 发起非斜杠对话时，`decorateAttemptPromptWithMeta` 注入上限 2400 runes 的 `<hebi8_participated_inbox>` 摘要。仅在驱动实际观测到提示词输出、审批或对应终态后确认已展示条目。裸 `running`、预热用量、预算省略和派发前失败均不算已阅。
  - 两条路径共用镜像游标规则。Hub 以 `peek=true` 按 `item_seq` 升序分页，扫描范围覆盖此前已确认的最高水位。对范围内仍在参与信箱的任务，逐条比对 `payload.event_seq` 与该任务的 `hebi8_ack_seq`，包括水位为 0 的任务。首条未确认消息阻断后续推进。例如 A101、B102、A103、B104 交错到达时，只确认 A103 仍须保留 B102 及后续条目。再整批确认到 102 时，镜像可越过已确认的 A103，停在 B104 前。
  - 已归档、已删除或退出参与信箱的任务，其旧镜像条目不再阻断连续前缀。跳过这些条目不修改任务本身的已阅水位。恢复归档后主库仍可显示原未读项，镜像游标不倒退，订阅保持 `wake_mode="never"`（`wake_filter=""`）。
- **全表无损主备交接核验（`internal/handover`）**：
  - `handover.Bundle`（`VACUUM INTO` `orbit.sqlite` + 围栏冻结流式拉取 `busd/bus.db` + `blobs/` 等目录）→ `handover.Extract` → `handover.Configure`（自动重定位 `delivery_blobs.storage_path` 等路径并保留 `busBin` 等本地运行配置）→ 目标 Hub `store.Open` + `StartMaintenance` 全链路无损保留全部 6 张 Wave 1–3 表（`workspace_presence`、`wakeup_edges`、`task_review_gates`、`wake_gates`、`webhook_sources`、`human_participated_tasks`）及 `bus.db`（`no_wake` 消息、`schedules`、`subscriptions`），并在目标 Hub 启动后自动恢复投递未完成的 `wakeup_edges`、`wake_gates` 与未结算 `attempts`。
