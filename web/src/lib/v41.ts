import type {
  AgentAuthSessionView,
  AgentAuthStatus,
  BootstrapResponse,
  HandoverBlocker,
  HubHandoverResponse,
  HubHostView,
  InboxItemView,
  MachineView,
  TaskSummary,
} from '../generated/protocol';
import {
  PA_PROJECT_ID,
  inboxItemsMark,
  indexInboxByTask,
  isAttemptLive,
  isChildStateLive,
  mergeSessionMarks,
  relTime,
  sessionMark,
  type SeenTaskMap,
  type SessionMark,
} from './format.ts';

/** #8: Identifies Hebi8 / PA virtual project items that must be excluded from global Home overview. */
export function isHebi8Project(projectId?: string | null): boolean {
  return projectId === PA_PROJECT_ID;
}

export function filterNonHebi8Tasks<T extends { projectId: string }>(tasks: readonly T[]): T[] {
  return tasks.filter((t) => !isHebi8Project(t.projectId));
}

export function filterNonHebi8Inbox<T extends { projectId: string }>(items: readonly T[]): T[] {
  return items.filter((it) => !isHebi8Project(it.projectId));
}

/** Picks the fresher TaskSummary snapshot strictly by (version, readyVersion, updatedAt). */
export function pickNewerTaskSnapshot(a: TaskSummary, b: TaskSummary): TaskSummary {
  const va = Number.isFinite(a.version) ? a.version : 0;
  const vb = Number.isFinite(b.version) ? b.version : 0;
  if (va !== vb) return vb > va ? b : a;
  const ra = Number.isFinite(a.readyVersion) ? a.readyVersion : 0;
  const rb = Number.isFinite(b.readyVersion) ? b.readyVersion : 0;
  if (ra !== rb) return rb > ra ? b : a;
  const ua = Number.isFinite(a.updatedAt) ? a.updatedAt : 0;
  const ub = Number.isFinite(b.updatedAt) ? b.updatedAt : 0;
  return ub > ua ? b : a;
}

/**
 * #8: Computes the single-slot StatusMark for the Sidebar / Mobile `Hebi8` nav item.
 * Merges `bootstrap.activeTasks` and cached `hebi8MainTask` by newest snapshot version so a stale cache
 * can never overwrite a newer completed `ready` state back to `running`.
 * When `isViewingHebi8` is true, an unread `ready` blue dot immediately resolves to `null`.
 */
export function resolveHebi8NavMark(
  boot: Pick<BootstrapResponse, 'activeTasks' | 'openInboxItems'>,
  seenTasks: SeenTaskMap,
  options?: {
    hebi8MainTask?: TaskSummary | null;
    isViewingHebi8?: boolean;
  },
): SessionMark {
  const inboxByTask = indexInboxByTask(boot.openInboxItems);
  const paTasksById = new Map<string, TaskSummary>();
  const upsert = (t: TaskSummary) => {
    const prev = paTasksById.get(t.taskId);
    paTasksById.set(t.taskId, prev ? pickNewerTaskSnapshot(prev, t) : t);
  };
  for (const t of boot.activeTasks) {
    if (isHebi8Project(t.projectId) && !t.parentTaskId) {
      upsert(t);
    }
  }
  const mainTask = options?.hebi8MainTask;
  if (mainTask && isHebi8Project(mainTask.projectId)) {
    upsert(mainTask);
  }

  let best: SessionMark = null;
  for (const t of paTasksById.values()) {
    best = mergeSessionMarks(best, sessionMark(t, inboxByTask.get(t.taskId), seenTasks));
    if (t.humanSubscribed && t.humanUnread) {
      if (t.humanNotifyKind === 'action_required') {
        if (isChildStateLive(t.state) || isAttemptLive(t.activeAttemptState)) {
          best = mergeSessionMarks(best, 'needs-you');
        }
      } else {
        best = mergeSessionMarks(best, 'ready');
      }
    }
  }

  const orphanPAInbox: InboxItemView[] = [];
  for (const it of boot.openInboxItems) {
    if (!isHebi8Project(it.projectId)) continue;
    if (it.taskId && paTasksById.has(it.taskId)) continue;
    orphanPAInbox.push(it);
  }
  if (orphanPAInbox.length > 0) {
    best = mergeSessionMarks(best, inboxItemsMark(orphanPAInbox, seenTasks));
  }

  if (options?.isViewingHebi8 && best === 'ready') {
    return null;
  }
  return best;
}

/** #3a: Semantic latency grading for all online machines using real `MachineView.latencyMs`. */
export type MachineLatencyTone = 'good' | 'mid' | 'off';

export interface MachineLatencyDisplay {
  tone: MachineLatencyTone;
  label: string;
  latencyMs: number | null;
  hasLatency: boolean;
}

export function resolveMachineLatency(
  machine: Pick<MachineView, 'status' | 'latencyMs' | 'lastSeenAt'>,
  options?: { offlineRelative?: boolean; emptyOnlineLabel?: string },
): MachineLatencyDisplay {
  const offlineRelative = options?.offlineRelative ?? true;
  if (machine.status === 'offline') {
    const suffix = offlineRelative && machine.lastSeenAt ? ` · ${relTime(machine.lastSeenAt)}` : '';
    return {
      tone: 'off',
      label: `离线${suffix}`,
      latencyMs: null,
      hasLatency: false,
    };
  }
  const raw = machine.latencyMs;
  if (typeof raw === 'number' && Number.isFinite(raw) && raw > 0) {
    const ms = Math.max(1, Math.round(raw));
    const tone: MachineLatencyTone = machine.status === 'degraded' || ms >= 60 ? 'mid' : 'good';
    return {
      tone,
      label: `${ms}ms`,
      latencyMs: ms,
      hasLatency: true,
    };
  }
  return {
    tone: machine.status === 'degraded' ? 'mid' : 'good',
    label: machine.status === 'degraded' ? '高延迟' : (options?.emptyOnlineLabel ?? '在线'),
    latencyMs: null,
    hasLatency: false,
  };
}

/** #10: Composite key isolating in-app agent auth sessions strictly per (machineId, adapter, sessionId). */
export function agentAuthSessionKey(machineId: string, adapter: string, sessionId: string): string {
  return `${machineId}::${adapter}::${sessionId}`;
}

export function isAgentAuthTerminal(status: AgentAuthStatus): boolean {
  return status === 'authenticated' || status === 'cancelled' || status === 'error';
}

function isControlledLoopbackHost(hostname: string): boolean {
  const low = hostname.trim().toLowerCase();
  return low === 'localhost' || low === '127.0.0.1' || low === '::1' || low === '[::1]';
}

/**
 * #10: Strictly validates OAuth authorization URLs before rendering clickable links.
 * Allows only `https://` URLs or controlled `http://` loopback URLs, rejecting credentials and script/data schemes.
 */
export function isSafeAuthAuthorizationUrl(raw?: string | null): boolean {
  const trimmed = (raw ?? '').trim();
  if (!trimmed) return false;
  try {
    const u = new URL(trimmed);
    if (u.username || u.password || !u.hostname) return false;
    if (u.protocol === 'https:') return true;
    if (u.protocol === 'http:') return isControlledLoopbackHost(u.hostname);
    return false;
  } catch {
    return false;
  }
}

/**
 * #10: Monotonically merges incoming AgentAuthSessionView updates strictly within one (machineId, adapter, sessionId) slot.
 * Stale/out-of-order frames with `version <= prev.version` or mismatched session identities are rejected.
 */
export function mergeAgentAuthSession(
  prev: AgentAuthSessionView | null | undefined,
  incoming: AgentAuthSessionView,
): AgentAuthSessionView {
  if (!prev) return incoming;
  if (
    prev.machineId !== incoming.machineId ||
    prev.adapter !== incoming.adapter ||
    prev.sessionId !== incoming.sessionId
  ) {
    return prev;
  }
  if (incoming.version <= prev.version) {
    return prev;
  }
  return incoming;
}

/** #3b: Identifies the machine actually hosting the current Hub (`transportMode === 'local_ws'`). */
export function resolveActualHubMachine(machines: readonly MachineView[]): MachineView | undefined {
  return machines.find((m) => m.transportMode === 'local_ws');
}

export function resolveHubControllerId(machines: readonly MachineView[], hubHost?: HubHostView | null): string {
  return resolveActualHubMachine(machines)?.machineId || hubHost?.machineId || '';
}

/** #3b: Validates a hub migration origin URL (strictly matching desktop `safeMigrationURL` policy). */
export function isSafeMigrationOrigin(raw?: string | null): boolean {
  const trimmed = (raw ?? '').trim();
  if (!trimmed) return false;
  try {
    const u = new URL(trimmed);
    if (u.username || u.password || !u.hostname) return false;
    if (u.search || u.hash) return false;
    if (u.pathname !== '' && u.pathname !== '/') return false;
    if (u.protocol === 'https:') return true;
    if (u.protocol === 'http:') return isControlledLoopbackHost(u.hostname);
    return false;
  } catch {
    return false;
  }
}

export type HandoverPhase =
  | 'confirm'
  | 'blocked'
  | 'transferring'
  | 'busy'
  | 'rejected'
  | 'rolled_back'
  | 'commit_pending'
  | 'unknown'
  | 'completed';

export interface HandoverUIState {
  phase: HandoverPhase;
  fromMachineId: string;
  targetMachineId: string;
  preflightPassed?: boolean;
  blockers?: HandoverBlocker[];
  reason?: string;
  errorDetail?: string;
  newHubUrl?: string;
  handoverId?: string;
}

export interface HandoverCallResult {
  ok: boolean;
  status: number;
  blocked: boolean;
  networkError?: boolean;
  rollback?: boolean;
  response?: HubHandoverResponse;
  code?: string;
  message?: string;
}

/**
 * #3b: Strict, truthful state transition mapper for POST /api/network/handover responses.
 * Never misclassifies busy / rejected / commit_pending / network-unknown errors as "rolled_back".
 */
export function mapHandoverResultToState(
  base: Pick<HandoverUIState, 'fromMachineId' | 'targetMachineId'>,
  result: HandoverCallResult,
  options?: { dryRun?: boolean },
): HandoverUIState {
  const safeUrl = isSafeMigrationOrigin(result.response?.newHubUrl) ? result.response!.newHubUrl : undefined;

  if (result.ok && result.response?.ready) {
    if (options?.dryRun) {
      return {
        phase: 'confirm',
        fromMachineId: base.fromMachineId,
        targetMachineId: base.targetMachineId,
        preflightPassed: true,
        newHubUrl: safeUrl,
      };
    }
    return {
      phase: 'completed',
      fromMachineId: base.fromMachineId,
      targetMachineId: base.targetMachineId,
      newHubUrl: safeUrl,
      handoverId: result.response.handoverId,
    };
  }

  const code = (result.code ?? '').trim();
  const detailBase = result.message || result.response?.reason || '';
  const errorDetail = code && detailBase && !detailBase.startsWith(code) ? `${code}: ${detailBase}` : detailBase || code;

  if (result.blocked || code === 'ERR_HANDOVER_ACTIVE_TASKS') {
    return {
      phase: 'blocked',
      fromMachineId: base.fromMachineId,
      targetMachineId: base.targetMachineId,
      blockers: result.response?.blockers ?? [],
      reason: result.response?.reason || result.message || '当前存在运行中任务，暂不可切换主控',
    };
  }

  if (result.status === 409 && code === 'ERR_HANDOVER_BUSY') {
    return {
      phase: 'busy',
      fromMachineId: base.fromMachineId,
      targetMachineId: base.targetMachineId,
      errorDetail: errorDetail || '已有主控切换正在进行中，请稍后刷新查看结果',
    };
  }

  if (code === 'ERR_HANDOVER_COMMIT_PENDING' || code === 'ERR_HANDOVER_FENCED') {
    return {
      phase: 'commit_pending',
      fromMachineId: base.fromMachineId,
      targetMachineId: base.targetMachineId,
      errorDetail: errorDetail || '源主控写入已封锁，交接提交状态待确认，请检查目标节点状态',
    };
  }

  // Any remaining failure during `dryRun: true` preflight (including 500 ERR_HANDOVER_PREFLIGHT)
  // never freezes writes or enters handover -> strictly classify as `rejected`, never `rolled_back`.
  if (options?.dryRun || code === 'ERR_HANDOVER_PREFLIGHT' || result.status === 400 || result.status === 409) {
    return {
      phase: 'rejected',
      fromMachineId: base.fromMachineId,
      targetMachineId: base.targetMachineId,
      errorDetail: errorDetail || '预检未通过，未进入主控交接',
    };
  }

  if (
    result.rollback === true ||
    code === 'ERR_HANDOVER_FAILED' ||
    code === 'ERR_HANDOVER_SNAPSHOT' ||
    code === 'ERR_HANDOVER_PREPARE'
  ) {
    return {
      phase: 'rolled_back',
      fromMachineId: base.fromMachineId,
      targetMachineId: base.targetMachineId,
      errorDetail: errorDetail || '目标节点激活未完成，原主控已安全回滚并恢复写入',
    };
  }

  return {
    phase: 'unknown',
    fromMachineId: base.fromMachineId,
    targetMachineId: base.targetMachineId,
    errorDetail: errorDetail || '网络连接中断或服务状态未知，请刷新页面或检查目标节点状态',
  };
}

/**
 * #3b: Prevents a late failing HTTP response (e.g. old Hub closing during demotion)
 * from overwriting a WS-confirmed `completed` handover state for the same target.
 */
export function reconcileHandoverState(
  prev: HandoverUIState | null,
  next: HandoverUIState,
): HandoverUIState {
  if (
    prev &&
    prev.phase === 'completed' &&
    prev.targetMachineId === next.targetMachineId &&
    next.phase !== 'completed'
  ) {
    return prev;
  }
  return next;
}

/**
 * #3b: Converges an in-flight or uncertain handover (`transferring`, `unknown`, `commit_pending`)
 * to `completed` when a matching WS `hub.migrated` frame arrives.
 */
export function applyHubMigrationToHandover(
  prev: HandoverUIState | null,
  migration: { handoverId?: string; targetMachineId?: string; newHubUrl?: string } | null,
): HandoverUIState | null {
  if (!prev || !migration) return prev;
  if (
    prev.phase !== 'transferring' &&
    prev.phase !== 'unknown' &&
    prev.phase !== 'commit_pending'
  ) {
    return prev;
  }
  if (migration.targetMachineId && migration.targetMachineId !== prev.targetMachineId) {
    return prev;
  }
  const safeUrl = isSafeMigrationOrigin(migration.newHubUrl) ? migration.newHubUrl : prev.newHubUrl;
  return {
    phase: 'completed',
    fromMachineId: prev.fromMachineId,
    targetMachineId: prev.targetMachineId,
    newHubUrl: safeUrl,
    handoverId: migration.handoverId || prev.handoverId,
  };
}

/** #10: Guard preventing an unmounted/stale install callback from auto-starting agent auth. */
export function shouldAutoStartAuthAfterInstall(params: {
  mounted: boolean;
  installOpSeq: number;
  currentOpSeq: number;
  installMachineId: string;
  currentMachineId: string;
  installAdapter: string;
  currentAdapter: string;
  probeState?: string;
}): boolean {
  return (
    params.mounted &&
    params.installOpSeq === params.currentOpSeq &&
    params.installMachineId === params.currentMachineId &&
    params.installAdapter === params.currentAdapter &&
    params.probeState === 'needs_login'
  );
}

/** #6 + #7: Strict port validation (`/^\d{1,5}$/`, 1..65535) for `?desktopHelper=<port>`. */
export function parseDesktopHelperPort(raw: string | null | undefined): number | null {
  if (typeof raw !== 'string' || !/^\d{1,5}$/.test(raw)) return null;
  const port = Number(raw);
  return Number.isInteger(port) && port >= 1 && port <= 65535 ? port : null;
}

/** #6 + #7: Loopback desktop helper contract types & URL builder. */
export interface LocalCoreHelperStatus {
  running: boolean;
  hubRunning: boolean;
  runnerRunning: boolean;
  cliInstalled: boolean;
  cliPath?: string;
  cliVersion?: string;
}

export function buildDesktopHelperEndpoint(
  port: number,
  path: '/api/local-core' | '/api/local-core/stop' | '/api/local-core/start' | '/api/install-cli' | '/api/local-update/status' | '/api/local-update/apply'
    | '/api/local-auth/handoff' | '/api/local-downloads/reveal' | '/api/local-ide/open' | '/api/local-fs/reveal',
): string | null {
  if (!Number.isInteger(port) || port <= 0 || port > 65535) return null;
  return `http://127.0.0.1:${port}${path}`;
}

export function parseLocalCoreHelperResponse(raw: unknown): LocalCoreHelperStatus {
  const obj = (raw && typeof raw === 'object' ? raw : {}) as Record<string, unknown>;
  const hubRunning = Boolean(obj.hubRunning);
  const runnerRunning = Boolean(obj.runnerRunning);
  return {
    running: typeof obj.running === 'boolean' ? obj.running : hubRunning || runnerRunning,
    hubRunning,
    runnerRunning,
    cliInstalled: Boolean(obj.cliInstalled),
    cliPath: typeof obj.cliPath === 'string' && obj.cliPath.trim() ? obj.cliPath.trim() : undefined,
    cliVersion: typeof obj.cliVersion === 'string' && obj.cliVersion.trim() ? obj.cliVersion.trim() : undefined,
  };
}
