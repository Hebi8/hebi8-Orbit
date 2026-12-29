# 从零引导、多机配对与 Agent 配置闭环设计规范（hebi8-Orbit）

> **定稿日期**：2026-11-25  
> **配套参考**：Orbit v4 全量 UX 定稿（[subsession-ux-v4-spec.md](../ux/subsession-ux-v4-spec.md)）与早期 v2 归档（[ux-design-spec-v2.md](../../archive/ux-design-spec-v2.md)）  
> **目标**：打通「零门槛进入（本机一键起跑 / 加入已有网络） → 多机一次性配对动态注册 → 每机 Agent 自动探测/体检/安装桥接/配置 → 选项目与自然进入主工作台」完整闭环，同时保持对既有静态 YAML 配置与 SQLite 数据的 100% 无损向后兼容。

---

## 一、借鉴原则与克制裁剪

### 保留并落地到 Orbit 的成熟设计

| 设计模式 | Orbit 落点 |
|---|---|
| 无账号体系、本机优先；持有凭据即成员 | Desktop 首次启动默认「就在这台机器用」零输入一键起跑；多机用一次性配对码换长期凭据 |
| 配对弹窗：一条可复制命令 + 倒计时 + 实时等待「已连接」后衔接配置 | `PairDialog` + `/ws/client` 推送 `pairing.updated` / `machine.state_changed` |
| 每台机器上报自身 Agent 运行时与版本，支持按白名单固定版本远程安装桥接组件 | `AgentProbe`（`ready / needs_login / missing_bridge / not_installed / error / disabled / checking / installing`）+ `runner.install_bridge` |
| 能力位门控：旧版节点不发新控制帧，避免悬空等待 | `hello.capabilities` / `welcome.capabilities` 声明 `agents.v1` / `fs.v1` |
| 低刺激状态表达：静息态不打标、只标异常，延迟用安静墨色 | 严格沿用 Orbit v2 单槽 `StatusMark` 与 `MachinesPopover` 视觉语言 |
| 配置改完热生效、不重启进程 | SQLite 动态表 + `runner.config` WS 帧热应用（惰性启停驱动，存量任务不受影响） |
| 失败可重试、凭据与原文不进共享状态 | `AgentProbe` 只带脱敏摘要与 `hintCode`，绝不透传 token 或授权 URL |

`claude` / `codex` / `pi` 主 CLI 缺席不阻止私有 ACP 适配器安装（`opencode` 亦支持单步隔离安装）：只要本机有 `npm`，Runner 即可将固定版本包装入 `<dataDir>/acp-adapters`，不改系统 bin 或全局配置。缺桥或未安装时 `hintCode=missing_bridge`/`not_installed` 表示可安装，`hintCode=missing_npm` 表示先安装 npm。Hub 对在线 Runner 的 WebSocket 定期 Ping/Pong，测得的往返毫秒数仅在连接存活且测量成功后通过 `MachineView.latencyMs` 返回；离线或未测量时省略。

### 明确砍掉（保持 Orbit 轻量纯 Go 单二进制定位）

- E2EE / TLS-PSK 密钥交接（传输加密由本机 loopback 与 Tailscale Serve 负责；暂缓储备的对等网 mTLS 设计见 [peer-mesh-and-v3-spec.md](../../parked/peer-mesh-and-v3-spec.md)）
- CRDT 多副本同步
- Standby 自动故障转移与 Hub 热迁移
- 多租户 / 组织 / 计费
- 成员间 OAuth / GitHub Token / env 凭据搬运表、自更新通道
- 周边非 ACP CLI 工具（如 `h8s`/`gh`/任意自定义 `customClis`）通用包管理面板与后台静默自动升级（仅管理 5 个 ACP 会话适配器的双轨路径、单向掩码 Env 与显式手动按需更新）
- 成员直连终端 / 文件传输通道
- 引导动画、音效、Tour 导览、冗余引导仪式步骤

---

## 二、核心现状约束与兼容性红线

1. **Loopback 不可直接当信任依据**：`h8o-hub` 强绑定 loopback（`ValidateListenAddr`），Tailscale Serve 反代进来的远程请求 `RemoteAddr` 同样是 `127.0.0.1`。认证逻辑必须以显式凭据（Bearer client token / `Tailscale-User-Login` / `X-Orbit-Dev-Token`）为准，不靠 `RemoteAddr` 跳过校验。
2. **YAML 与 DB 和平共存，Hub / UI 绝不回写 YAML**：
   - `machines.yaml` 与 `projects.yaml` 继续完整兼容；
   - 新增 SQLite 动态表存放：配对码、动态注册机器、机器多凭据（支持为 `machines.yaml` 中已有但尚缺 `tokenHash` 的节点补发凭据）、客户端 Token、每机 Agent 稀疏覆盖配置、UI 添加的动态项目、全局 `hub_settings`；
   - 运行时有效注册表 `effective = YAML ∪ SQLite DB`，同 ID 时 YAML 显式字段优先且在 UI 显示锁定（尝试覆盖返回 `409 ERR_FILE_MANAGED`）；非 YAML 托管字段（`enabled`、`displayAlias`、`defaultModel`、动态凭据、实时探针结果等）可自由读写。
3. **无损迁移**：Schema 迁移仅做 `CREATE TABLE IF NOT EXISTS` 与 `ALTER TABLE ADD COLUMN`，升级前自动 `VACUUM INTO` 热备份 `orbit.sqlite`。若迁移时已有任务、非 `_scratch` 项目或 `≥2` 台静态机器，自动写入 `onboarding_done (reason="migrated")`，老环境升级后绝不拦截进引导页。
4. **ACP 托管包固定版本白名单与按需更新**：
   - Claude 桥接：`@agentclientprotocol/claude-agent-acp@0.112.0`（手动按需更新 `^0.112.0`）
   - Codex 桥接：`@agentclientprotocol/codex-acp@2.16.0`（手动按需更新 `^2.16.0`）
   - OpenCode（单轨 CLI + ACP）：`opencode-ai@1.19.6`（手动按需更新 `^1.19.6`；本地 Ollama 借道入口之一）
   - Pi（双轨主 CLI + ACP 桥）：`@earendil-works/pi-coding-agent@1.12.0` + `@wenzewoo/pi-acp@0.3.6`（手动按需更新 `^1.12.0` / `^0.3.6`；本地 Ollama 借道入口之一）
   - 全部装进 Orbit 自管目录 `<dataDir>/acp-adapters`（`npm install --prefix ... --no-global --no-audit --no-fund`），不做全局 `npm -g` 污染，一律直调 `exec` 不经 shell；通过 `POST /api/machines/{id}/agents/{adapter}/install`（请求体 `{ "upgrade": true }`）显式手动触发按需更新（仅在 `probe.canInstall && probe.managedInstalled` 时开放，不做周期静默自动升级）。

The Codex and Pi probes/drivers honor explicit Main CLI overrides (`mainCliBin` in `machines.yaml` or Hub settings) and adapter-specific bindings (`CODEX_PATH`, `PI_ACP_PI_PACKAGE_DIR`). Dual-track binary resolution follows two strict priority chains:
- **Main CLI (`mainCliBin`)**: `CLI flag` (single-track only) → `machines.yaml` `mainCliBin` (single-track falls back to `bin`) → Hub settings `mainCliBin` (single-track falls back to `bin`) → system login-shell `PATH` (excluding `<dataDir>/acp-adapters/node_modules/.bin`) → private `<dataDir>/acp-adapters/node_modules/.bin`.
- **ACP Bridge (`bin`)**: single-track (`agy`, `opencode`) shares the Main CLI chain; dual-track (`claude`, `codex`, `pi`) resolves `CLI flag` → `machines.yaml` `bin` → Hub settings `bin` → private `<dataDir>/acp-adapters/node_modules/.bin` → system login-shell `PATH`.

For Codex auto-discovery without an explicit `mainCliBin` or `CODEX_PATH`, the Runner uses the local CLI if the managed bridge has no bundled version or the local version is at least as new. For Pi, `PI_ACP_PI_PACKAGE_DIR` resolves the `@earendil-works/pi-coding-agent` package root from the resolved `pi` executable (symlink-resolved walk-up) with fallback to `<dataDir>/acp-adapters/node_modules/@earendil-works/pi-coding-agent`. Main CLI versions are cached by executable identity. Probes include effort variants from `models.availableModels` across models, and the Runner applies the model before any effort setting so the bridge can advertise model-specific options.

---

## 三、四阶段端到端闭环架构

### 阶段一：零门槛入口与网络初始化

- **Desktop 首启（`desktop/setup.html`）两张卡**：
  1. **就在这台机器用（默认推荐）**：
     - 附着优先：先探 `127.0.0.1:<port>/api/health` 与单实例文件锁 `hub.lock`，若本机已有 Orbit Hub 运行（如用户级 systemd 服务）则直接附着不另起进程；
     - 否则自动执行幂等初始化（生成 `hub.yaml` + 本机 `local_ws` 机器与 `runner.token`）并拉起本机常驻 `h8o-hub` + `h8o-runner`（独立进程组 + `flock` 防双开）；关闭客户端窗口或 `Cmd+Q` 后 Core 继续运行。客户端通过私有 PID 文件和进程启动标识恢复管理，菜单可查看、启动、停止及重启服务。macOS 关闭最后一个窗口后可从 Dock 重新打开；首启补齐 `~/.local/bin/h8o` 指向应用内 CLI 的软链，已有其他命令时保留原文件；
     - Desktop 用 `devToken` 调用 `POST /api/auth/handoff` 换取 30 秒一次性 `code`，加载 `http://127.0.0.1:<port>/#/auth/<code>`；SPA 换取 `ock_` 客户端 Token 存入 `localStorage` 并 `replaceState` 抹掉 hash 中的 `code`，全程免填 URL 与 Token。
  2. **配对加入其他网络**：
     - 单个输入框智能识别三种输入：`h8o join https://<hub> K7QM-2XPA` 整行、`https://<hub>/#/join/K7QM-2XPA` 链接、或纯 Hub 地址；
     - 勾选「同时把本机加入对方网络作为执行节点」：调用 `POST /api/pairing/claim` 一次同时签发 `clientToken`（写进 `client.yaml`）与 `runnerToken`（写进 `runner.yaml` + `runner.token`），随即拉起本机 `h8o-runner` 并等待上线后自动通过 handoff 进入主工作台；
     - 若只填纯 Hub 地址（无配对码）：沿用原 Tailscale Serve 直连行为。
- **平滑升级为多机共享**：在设置页「网络与机器」点击「开启多机共享」，探测本机 `tailscale` CLI 与 `tailscale serve status --json`（不覆盖已有非 Orbit 443 映射），确认后执行 `tailscale serve --bg` 并将新 Origin / 当前 Tailscale Login 写入 DB `hub_settings`（与 `hub.yaml` 取并集生效，不改 YAML）。

### 阶段二：多机配对与动态注册协议

- **配对 API**：
  - `POST /api/pairing/codes`（human 写权限）：`{ scope: "runner"|"client"|"both", bindMachineId?, ttlSec? }` → `{ id, code: "XXXX-XXXX", expiresAt, joinCommand, joinLink }`（明文 code 仅回显一次，库里仅存 SHA-256；40 bit Crockford Base32，最多 5 个并发有效码）。
  - `GET /api/pairing/codes/{id}`：查询 `pending | claimed | expired | revoked` 及已配对 `machineId` / 在线态。
  - `DELETE /api/pairing/codes/{id}`：吊销配对码。
  - `POST /api/pairing/claim`（免常规登录，以配对码本身为凭据）：拒绝任何带 `Origin` 的浏览器请求，要求 `X-Orbit-Request: 1`；若带 `Tailscale-User-Login` 且白名单非空则必须命中白名单；全局限速（10 次/分 → `429`，1 小时累计失败 50 次熔断 15 分钟）；原子 `UPDATE ... WHERE code_hash=? AND state='pending' AND expires_at>?` 防重放；支持 `bindMachineId` 为既有 YAML 机器补凭据，否则在 `registry_machines` 动态注册并返回 `ort_` / `ock_` token。
  - `POST /api/auth/handoff`（需有效认证）→ `{ code, expiresAt(30s) }`；`POST /api/auth/handoff/claim` → `{ clientToken }`（允许浏览器同源调用以换取 `ock_` token）。
- **认证优先级（`authenticate()`）**：
  1. `Authorization: Bearer ock_...`（查询 `client_tokens` 哈希且未吊销；**无效直接 401，不向下回落**）；
     配置白名单时一并校验传入的 `Tailscale-User-Login`。配对客户端写入无需 `X-Orbit-Request`，脚本可省略 `Origin`。Hub 仍拒绝跨站写入并校验传入的来源。
  2. `X-Orbit-Dev-Token` / `DevOpen`（loopback 限定，写入仍要求 `X-Orbit-Request: 1`）。
  - `ort_` 仅用于 `/ws/runner` 与 `/api/blobs`，且 `verifyRunnerAuth` 同时校验 YAML `tokenHash` 与 DB `machine_credentials`（任一匹配即通过）。

### 阶段三：每机 Agent 自动探测、体检与热配置

- **Runner 探测管线**：
  - 启动时抓取登录 shell `PATH`（`$SHELL -lic 'printf %s "$PATH"'`，3s 超时，解决 LaunchAgent/systemd 缺 fnm/nvm/homebrew 路径问题）；
  - 按上述双轨优先级分别解析主 CLI（`mainCli` / `mainCliVersion`）与 ACP Bridge（`bridgeBin` / `bridgeVersion`），并在 `AgentProbe` 上报 `canInstall`、`managedInstalled` 与排序去重后的单向掩码键名 `envKeys`；
  - 判定状态：`disabled` / `not_installed` / `missing_bridge`（缺少 Claude/Codex/Pi ACP 桥接） / `error`（ACP `initialize` 或显式路径缺失失败） / `ready`（`initialize` 成功）；`needs_login` 由探测、主动测试或真实 attempt 鉴权报错触发；
  - `runner.hello` 与 `runner.agents_report` 上报完整 `[]AgentProbe`（后台巡检按主 CLI、桥接二进制 `stat` 指纹、绑定包目录与单 Agent `Env` 哈希懒复用 `ready`/`needs_login` 缓存、零额外子进程，仅在指纹或配置变更、显式 `probe`/`test_agent`/`install_bridge` 或登录完成后触发实机子进程探测；Agent 额度同样不在 Runner 后台周期轮询，仅在进程首启基线、对应 Adapter 回合结束及用户打开额度详情浮层/手动刷新 `POST /api/machines/{id}/quotas/refresh` 时按 Adapter 懒采集并按 `FetchedAt` 单调合并）；Hub 下发 `runner.config` 热更新驱动配置，下发 `runner.rpc`（`probe | probe_quotas | test_agent | install_bridge | list_dirs | check_repo`）接收 `runner.rpc_result`。
- **管理 REST API**：
  - `GET /api/machines`、`PATCH /api/machines/{id}`、`DELETE /api/machines/{id}`
  - 全局通用默认：`GET /api/agents/defaults`（`BootstrapResponse.agentDefaults` 亦下发初始视图）、`PATCH /api/agents/defaults/{adapter}`（管理 `_global` 作用域的 `defaultModel`、`defaultEffort`、`systemPrompt`、`maxLiveWorkers`、`setEnv`/`unsetEnv` 与 `copyEnvFrom`/`copyEnvKeys`，禁止写入 `enabled`/`bin`/`mainCliBin`/`args`）。完整设备（`role=full`）按稀疏覆盖规则自动继承 `_global`（`AgentProbe` 返回 `inheritedFields`、`overriddenFields`、`inheritedEnvKeys`）；受限节点（`role=worker` 或 `ssh_outbound`）仅继承非密钥字段与通过严格校验的公开端点地址（`readableEnv`），**绝不自动继承 `_global` 密钥环境变量**。
  - `POST /api/machines/{id}/agents/probe`、`POST /api/machines/{id}/agents/{adapter}/test`、`POST /api/machines/{id}/agents/{adapter}/install`（支持 `{ "upgrade": true }` 按需更新）、`PATCH /api/machines/{id}/agents/{adapter}`（支持 `enabled`、`bin`、`mainCliBin`、`defaultModel`、`defaultEffort`、`systemPrompt`、`maxLiveWorkers`、单向掩码增量 `setEnv` / `unsetEnv` 及跨配置服务端同值复制 `copyEnvFrom` / `copyEnvKeys`；传空串或 `0` 清除本机覆盖恢复继承 `_global`；键名须匹配 `^[A-Za-z_][A-Za-z0-9_]{0,127}$` 并拦截 `PATH`、`ORBIT_*`、`LD_PRELOAD`、`LD_LIBRARY_PATH`、`DYLD_*`、`NODE_OPTIONS`、`BASH_ENV`、`ENV`、`ZDOTDIR`；`readableEnv` 仅透出后缀为 `_BASE_URL`/`_URL`/`_HOST`/`_ENDPOINT` 且不含敏感子串的纯 HTTP(S) URL 或 `host:port`，密钥零明文回显，前端仅在内存中暂存并随保存/切换作用域/卸载立即清空）
  - 内置 Agent 登录认证流（能力位 `agent_auth.v1`）：
    - `POST /api/machines/{machineId}/agents/{adapter}/auth/start`（可选 `methodId`，支持在 `needs_login` 与 `ready` 态重新登录 / 切换凭据）
    - `GET /api/machines/{machineId}/agents/{adapter}/auth/{sessionId}`
    - `POST /api/machines/{machineId}/agents/{adapter}/auth/{sessionId}/input`（提交 `methodId` / `code` / `apiKey` 或结构化多字段 `content: Record<string, string>`）
    - `POST /api/machines/{machineId}/agents/{adapter}/auth/{sessionId}/cancel`
  - `GET /api/machines/{id}/dirs?path=...`（限定 `$HOME` 子树、防 symlink 越界、最多 500 目录项，标出 `isGitRepo`）
  - `GET/PATCH /api/network/settings`、`POST /api/network/tailscale-enable`
    - The Hub probes Tailscale in the background at startup. Bootstrap reads the last inspection immediately and schedules one refresh when it is missing or at least 60 seconds old. Without the CLI it uses the saved origin as a display hint. Settings reuses an inspection for 30 seconds. `GET /api/network/settings?refresh=1` and changes to Serve run a synchronous inspection and update the cache.
  - `POST /api/projects`（经在线机器 `check_repo` 校验后动态注册 `source='ui'` 项目，自动建 bare mirror）、`DELETE /api/projects/{id}`（仅限 `source='ui'`）
  - `POST /api/onboarding/complete`

### 内置 Agent 登录认证协议与安全边界（`agent_auth.v1`）

为了免去切换远端终端手工敲登录命令的摩擦，Orbit 在 Hub ↔ Runner 控制面上提供纯 Go（`CGO_ENABLED=0`）内置交互登录流，覆盖 `agy`、`claude`、`codex`、`opencode`、`pi` 五个受管会话适配器（终端兜底命令分别为 `agy login`、`claude`、`codex login`、`opencode auth login`、`pi-acp --terminal-login`）：

1. **状态机、单调版本与协议契约（单真源 `internal/protocol/agent_auth.go`）**：
   - 会话状态 `AgentAuthStatus`：`starting` → `auth_methods`（可选） → `authorization` / `input_required` → `authenticated` | `cancelled` | `error`；每次状态推进携带严格单调递增的 `version` 与当前 `selectedMethodId`。`AgentAuthSessionView` 支持同时携带 `authorizationUrl`、`userCode` 与结构化多字段 `form`（`AgentAuthForm`，字段类型 `text | secret | select`），前端通过 `SubmitAgentAuthInputRequest.content` 回传表单键值；OAuth 浏览器链接与设备码在任何非终态下（包括 `input_required` 且附带 `form` 时）均与表单同屏共存，且在 `ready` 态发起重新登录/切换凭据时不会误触发自动关闭。Hub 按 `(machineId, adapter, sessionId)` 复合键隔离缓存并在同一串行发布入口内完成版本比较、缓存更新、非持久化 WS 入队与 SQLite 落盘，防止晚到响应覆盖较新状态或并发乱序；`GET .../auth/{sessionId}` 严格只读，绝不静默推进缓存吞掉后续 Runner 推送。
   - 控制面 RPC（`runner.rpc`）：`agent_auth_start`、`agent_auth_status`、`agent_auth_input`、`agent_auth_cancel`，所有响应均强制核对返回的 `machineId`、`adapter`、`sessionId` 与请求一致；异步进度推送帧：`runner.agent_auth_update`。
   - **实时与持久化分离**：活跃会话的完整 UI 视图（含 `authorizationUrl`、`userCode`、`authMethods`）仅保存在内存态，并通过非持久化的 `/ws/client` 实时帧（`type="agent_auth"`）与 `GET .../auth/{sessionId}` 返回；SQLite 历史 `events` 表中的 `agent.auth_updated` 仅持久化最小非敏感元数据（`sessionId`、`machineId`、`adapter`、`status`、`version`、`updatedAt`），绝不落盘授权链接、设备码或诊断原文。
2. **Runner 双路径执行引擎（`internal/runner/agent_auth.go`）**：
   - **单机单适配器原子串行与进程树清理**：启动前先检查该 `adapter` 当前是否已启用（已禁用直接拒绝，绝不回退 CLI）；同一台机器的同一个 `adapter` 同时仅允许 1 个活跃登录会话；新会话启动前先取消并等待旧会话在宽限期内退出（超时仍未退出则返回冲突错误，绝不双开）；进程登记与取消/超时/`Close()` 共享原子锁，且无论正常退出还是取消都在回收前对所拥有的进程组做最终清理，防止后代进程残留。Unix 下通过 `Setpgid` + 负 PGID 信号回收进程组；Windows 下通过纯 Go Job Object（`CreateJobObject` + `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` + `AssignProcessToJobObject` + `TerminateJobObject`，不可用时带 3s 超时回退 `taskkill /T /F /PID` 与 `Process.Kill`）终止进程树。
   - **路径一（ACP 原生 & 受控 Terminal 认证探测）**：认证专用 ACP 连接与 `AgentManager` 重探 ACP 连接均在读取任何字节前即静音 SDK logger（`gatedReader` + `slog.DiscardHandler`），并声明 `auth.terminal=true` 以同时发现原生 `agent` 与受控 `terminal` 认证方式；对 `claude-agent-acp@0.112.0` 的 `terminal` 方式直接使用已解析的私有桥接二进制执行 `--cli auth login`（无全局 `claude` CLI 也可完整登录）；对 Codex 的 API Key 选项直接映射为 `input_required` 并走私有 `.bin/codex`（回退 PATH）的 `codex login --with-api-key` + `stdin` 喂入，不直接调用无环境变量必失败的 ACP `authenticate`。
   - **路径二（受控 CLI / OAuth 设备码回退流）**：当 ACP 未返回可用认证方式时，回退至受控 CLI 登录入口：`codex login --device-auth` / `--with-api-key`、`claude auth login --claudeai` / `--console`（无全局 `claude` 时自动回退私有桥 `claude-agent-acp --cli auth login ...`）、`agy acp --login`；增量剥离 ANSI/VT 控制符并解析结构化 `authorizationUrl`、`userCode`、`expiresInSeconds` 与 `acceptsCode`。
   - **重探确认驱动 `authenticated`**：认证进程正常退出或 ACP 认证完成后，Runner 自动清空该适配器能力缓存并按最新 `ConfigRev` 调用 `AgentManager` 重探（若探测期间配置版本漂移则自动按新版本重探）并上报 `runner.agents_report`；**仅当最新配置版本下的重探实际确认 `probe.State == ready` 时**才发布 `authenticated` 状态，重探回调缺失、配置禁用、仍为 `needs_login` 或探测出错均返回受控错误码（`auth_adapter_disabled` / `auth_reprobe_needs_login` / `auth_reprobe_failed`）。
3. **安全与脱敏红线**：
   - **单用户人工专属准入边界**　所有 `/api/machines/{id}/agents/{adapter}/auth*` 接口沿用上述客户端鉴权与写保护。服务端校验 `actorKind == human`，拒绝 `ort_` Runner 令牌、Unix socket delegate 令牌、`pa`/`runner`/`agent`/`system` 上下文及 delegate/runner 代理请求头，同时拒绝 `ssh_outbound` 机器、离线 Runner、缺少 `agent_auth.v1` 能力的旧 Runner 及非法 `adapter`。
   - **共享严格 URL 白名单（`protocol.ValidateAgentAuthURL`）**：Runner 与 Hub 共用同一套按 `adapter` + `selectedMethodId` 精确限定的 scheme、host+默认端口、精确 path、**允许 query 键白名单**与嵌套 `redirect_uri` 回调白名单（例如 Claude 订阅 `claude.ai/oauth/authorize`、Claude Console `platform.claude.com/oauth/authorize`、Codex `auth.openai.com/codex/device` & `/oauth/authorize`、Antigravity `accounts.google.com/o/oauth2/auth` & `/o/oauth2/v2/auth`，以及受控 loopback 回调）；非白名单参数、开放重定向、URL/query 解析失败、存在 `#fragment`、带 userinfo 或非常规端口均立即拒绝。
   - **零外部原文与零凭据留痕**：子进程 stdout/stderr 原始输出、ACP 原始报错文本（包括登录后自动重探产生的 `AgentProbe.Detail`）以及用户提交的 `apiKey` / `code` 严禁写入日志、REST 错误、SQLite `events`/`machines.agents_json`、WS 帧或 `AgentAuthSessionView`；对外统一只输出 Orbit 定义的受控 `errorCode` 与固定中文文案。

### 阶段四：顺滑衔接「开始使用」

- `BootstrapResponse` 包含 `setup: { needsOnboarding, readyAgents, onlineMachines, currentMachineId, workspaceName, tailscaleShare }`。
- Web 引导（`#/onboarding`）最多两步（仅在 `needsOnboarding` 为真且落地 `#/` 时触发）：
  1. **这台机器上的 Agent**：展示本机（及已加入节点）的 Antigravity / Claude Code / Codex / OpenCode / Pi 状态（双轨就绪紧凑展示 `CLI v<main> · Bridge v<bridge> · <N> 个模型`），保持引导页轻量，提供按 `canInstall` 一键安装、登录、连通性测试、重新检查与「添加其他机器」配对弹窗；
  2. **加一个项目（可选）**：选在线机器 → 浏览/粘贴目录 → 校验 Git 仓库一键添加，或点「先自由对话」直接进入。
- 新建线程页（`#/new`）升级：
  - 支持直观选择目标机器（仅在多机或自由对话/项目多锚点时显出）与该机就绪的 Agent（未就绪项置灰并在 `title` 提示原因）；
  - 智能预选顺序：项目锚定机器 → 本项目上次选择 → 当前客户端所属机器 → 第一台有就绪 Agent 的在线机器；
  - 若全网无就绪 Agent，顶部给出一行低刺激提示「还没有可用的 Agent · 去设置」。
- 工作台设置页（`#/settings`）：由左侧栏底部设置入口或左下角 `MachinesPopover` 直达，采用五分区导航（`常规与外观` / `网络与主控` / `Agent` / `机器与目录` / `版本与更新`）：
  - 独立 **`Agent`** 一级分区（`#/settings?section=agents&machine=<id|_global>`）提供零滚动双轴工作台：顶部横向作用域栏（`通用默认` `_global` + 各执行机器）切换时保持左侧固定 5 适配器导轨（`Antigravity` / `Claude Code` / `Codex` / `OpenCode` / `Pi`）选中项不变，右侧单页平铺展示默认模型、默认思考档位、Agent 附加提示词、并发上限、非敏感 URL 可读与掩码环境变量、双轨路径、跨机/全局预填（跨系统自动跳过二进制路径，支持服务端 `copyEnvFrom` 零明文复制密钥）与 5 适配器通用内置 ACP 登录卡；
  - **`机器与目录`**（`#/settings?machine=<id>` 向后兼容直达）集中管理设备配对、别名/SSH 别名、角色（`full`/`worker`）、Passkey 提权、`MachineMcpBlock` 与目录白名单，展开卡内提供紧凑 Agent 摘要与 `管理 Agent →` 快捷跳转（`#/onboarding` 与配对弹窗继续复用轻量 `<AgentList />`）。

---

## 四、CLI 与桌面端收口

- **CLI 子命令**（与 Web 共用同一套配对与配置 API）：
  - `h8o up [--no-runner] [--managed|--service]`：本机幂等初始化并启动 Hub + Runner
  - `h8o pair [--runner|--client|--both] [--machine <id>] [--no-wait]`：生成配对码并实时等待节点上线
  - `h8o join <hub> <code>` / `h8o join '<整行或链接>' [--no-runner] [--name <id>] [--service]`：零手动配置入网
  - `h8o discover`：手动扫描 Tailscale / 局域网可用 hebi8/orbit 实例
  - `h8o agents [list|check|test|install|enable|disable] ...`
  - `h8o machines [ls|rename|rm]`
  - `h8o projects add [dir] [--machine <id>] [--name <name>]`
  - `h8o service [install|uninstall|status] [hub|runner]`（支持 Linux systemd user `h8o-hub.service`/`h8o-runner.service` 与 macOS LaunchAgent `io.github.hebi8.h8o-hub`/`io.github.hebi8.h8o-runner`）
  - `h8o bg [run|ls|status|logs|kill]`：在活跃会话中启动并管理 Runner 托管后台进程组（支持 `--timeout` / `--label` / `--tail`，退出后自动单次唤醒原会话）
  - `h8o init`：向后保留所有旧 flag，交互菜单收敛为 `[1] 本机起跑` / `[2] 加入已有网络` / `[3] 添加项目`
- **Desktop (`desktop/`)**：
  - `scripts/package-mac-app.sh` 同时打包 `h8o-hub`、`h8o-runner`、`h8o` 到 `hebi8-Orbit.app/Contents/Resources/bin/`，并内置 `assets/icons/AppIcon.icns`，令 `hebi8-Orbit.app` 开箱即用无外置依赖；
  - `desktop/setup.html` 采用干净两卡（使用本机工作区 / 配对加入其他网络），全流程人话文案，无内部术语泄漏。
- **iOS Companion (`ios/`)**:
  - Optional zero-dependency SwiftUI + `WKWebView` shell (iOS 16+) that embeds the existing `web/` mobile UI (`isIosShell()` = true, `isDesktopShell()` = false) while persisting OS microphone TCC permission across cold starts and keeping active Voice Mode calls alive in the background (`UIBackgroundModes: audio`).
  - Native `HubSetupView` accepts a plain Hub URL, `#/join/<code>` link, or `h8o join ...` command; when a pairing code is present it redeems `POST /api/auth/pair-client` (`X-Orbit-Request: 1`) and seeds `localStorage['orbit.clientToken']` strictly on the matching Hub origin via an `atDocumentStart` main-frame script, then clears the seed script upon confirmation.
  - Exposes `window.webkit.messageHandlers.orbitIos` (`openSetup`) and intercepts `orbit-desktop://setup` so Settings and `BootError` network-switch buttons (`canOpenHostSetup()`) return to `HubSetupView`, while external links and `/arm/*` Passkey WebAuthn paths open in Safari via `UIApplication.shared.open`.
  - Tracked Xcode config (`ios/Base.xcconfig`, `ios/Orbit.xcodeproj`) keeps `DEVELOPMENT_TEAM` empty and uses `io.github.hebi8.orbit-ios`; local device signing lives in gitignored `ios/Local.xcconfig` (`scripts/build-ios.sh sim|test|device`).

### Desktop startup and local helpers

- A configured remote workspace opens directly at `/?orbitDesktop=1&desktopHelper=<port>` while its opted-in Runner starts in the background. Activation and the Hebi8 shortcut use the direct URL too. Explicit joins, network switches, local starts, migrations and external browser launches keep the one-use handoff URL.
- On missing credentials or a bootstrap 401, the WebView can request one automatic handoff per page load. The loopback `POST /api/local-auth/handoff` exchanges the selected profile's credentials with that Hub within four seconds. Only the code reaches the WebView, which claims it through `POST /api/auth/handoff/claim` and stores the returned client token and machine identity.
- Managed PID records include the OS process identity and the version from `--version`. Before reusing a managed Hub or Runner, the desktop checks the installed binary. A known target version replaces a mismatched or unversioned managed process. A Hub with no matching process identity stays externally managed.
- WebView downloads keep the unique name chosen by mygo in Downloads. Completion and failure emit `orbit:desktop-download`. The loopback `POST /api/local-downloads/reveal` accepts a clean absolute path to an existing regular file contained in Downloads. Both helper routes enforce the current Hub or setup origin and require `X-Orbit-Request: 1` on POST.
