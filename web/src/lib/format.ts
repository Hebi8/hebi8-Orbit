import type {
  ApprovalState,
  AttemptState,
  BoardMemberState,
  ChildTaskView,
  InboxItemView,
  PendingInputSource,
  SessionResetReason,
  TaskState,
  TaskSummary,
  TokenUsage,
  TriggerKind,
} from '../generated/protocol';

export const SCRATCH_PROJECT_ID = '_scratch';
export const PA_PROJECT_ID = '_pa';

export function isVirtualProject(projectId?: string | null): boolean {
  return projectId === SCRATCH_PROJECT_ID || projectId === PA_PROJECT_ID;
}

export function shortSha(sha?: string | null): string {
  return sha ? sha.slice(0, 7) : '';
}

export function basename(p?: string | null): string {
  if (!p) return '';
  const parts = p.replace(/\/+$/, '').split('/');
  return parts[parts.length - 1] ?? '';
}

export function hhmm(ts?: number | null): string {
  if (!ts) return '';
  const d = new Date(ts);
  return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`;
}

export function relTime(ts?: number | null): string {
  if (!ts) return '';
  const diff = Date.now() - ts;
  if (diff < 60_000) return '刚刚';
  if (diff < 3_600_000) return `${Math.floor(diff / 60_000)} 分钟前`;
  if (diff < 86_400_000) return `${Math.floor(diff / 3_600_000)} 小时前`;
  const d = new Date(ts);
  return `${d.getMonth() + 1}-${String(d.getDate()).padStart(2, '0')}`;
}

/**
 * Low-stimulus 6-state single-channel session mark:
 *   failed > needs-you > running > ready > armed > null (resting/quiet = blank).
 * Never rendered as visible status prose; hint text is strictly for title / aria-label.
 */
export type SessionMark = 'failed' | 'needs-you' | 'running' | 'ready' | 'armed' | null;

const ROLLUP_RANK: Record<Exclude<SessionMark, null>, number> = {
  failed: 0,
  'needs-you': 1,
  running: 2,
  ready: 3,
  armed: 4,
};

/** Display sort order on Home & Project lists: actionable marks above hairline, running below, armed/resting last. */
export function displayMarkRank(m: SessionMark): number {
  switch (m) {
    case 'failed':
      return 0;
    case 'needs-you':
      return 1;
    case 'ready':
      return 2;
    case 'running':
      return 3;
    case 'armed':
      return 4;
    default:
      return 5;
  }
}

export function indexInboxByTask(items: readonly InboxItemView[]): Map<string, InboxItemView[]> {
  const map = new Map<string, InboxItemView[]>();
  for (const it of items) {
    if (!it.taskId) continue;
    const list = map.get(it.taskId);
    if (list) list.push(it);
    else map.set(it.taskId, [it]);
  }
  return map;
}

/** Map of taskId -> latest seen Hub monotonic watermark (`tasks.ready_version`) for read/unread blue-dot semantics. */
export type SeenTaskMap = Readonly<Record<string, number>>;

/**
 * Computes the Hub-authoritative monotonic ready watermark for a task/child:
 * strictly uses Hub's `tasks.ready_version` (and `inbox.readyVersion` for open `delivery_review` items),
 * which advances ONLY on real reviewable outputs (attempt succeeded, delivery published, plain-folder promote,
 * review reopened) — never on archive/unarchive and completely immune to browser or Runner clock skew.
 */
/**
 * Returns strictly the rendered timeline snapshot's own `readyVersion` watermark (never boosted by
 * fresher `inboxByTask` or summary lists whose newer prose has not yet rendered in the open timeline).
 */
export function renderedTimelineWatermark(task?: { readyVersion?: number | null } | null): number {
  const rv = task?.readyVersion;
  return typeof rv === 'number' && Number.isFinite(rv) && rv > 0 ? Math.trunc(rv) : 0;
}

export function effectiveReadyWatermark(
  task: { readyVersion?: number | null },
  inboxItems?: readonly InboxItemView[],
): number {
  let wm =
    typeof task.readyVersion === 'number' && Number.isFinite(task.readyVersion) && task.readyVersion > 0
      ? task.readyVersion
      : 0;
  if (inboxItems) {
    for (const it of inboxItems) {
      if (
        it.category === 'delivery_review' &&
        typeof it.readyVersion === 'number' &&
        Number.isFinite(it.readyVersion) &&
        it.readyVersion > wm
      ) {
        wm = it.readyVersion;
      }
    }
  }
  return wm;
}

/** Computes the monotonic seen watermark combining local store/storage and Hub's shared `seenReadyVersion`. */
export function effectiveSeenWatermark(
  taskId: string | undefined,
  seenTasks?: SeenTaskMap,
  serverSeenReadyVersion?: number | null,
): number {
  const localW = taskId && seenTasks ? (seenTasks[taskId] ?? 0) : 0;
  const srvW =
    typeof serverSeenReadyVersion === 'number' && Number.isFinite(serverSeenReadyVersion) && serverSeenReadyVersion > 0
      ? serverSeenReadyVersion
      : 0;
  return Math.max(localW, srvW);
}

/** Reports whether a `ready` (blue-dot) status is still unread given `seenTasks` and optional Hub `seenReadyVersion`. */
export function isReadyUnseen(
  taskId: string | undefined,
  readyWatermark: number,
  seenTasks?: SeenTaskMap,
  serverSeenReadyVersion?: number | null,
): boolean {
  if (!taskId) return true;
  if (!seenTasks && (serverSeenReadyVersion ?? 0) <= 0) return true;
  const seenWatermark = effectiveSeenWatermark(taskId, seenTasks, serverSeenReadyVersion);
  if (readyWatermark <= 0) return seenWatermark <= 0;
  return seenWatermark < readyWatermark;
}

/**
 * Reports whether a child task is settled (not running/queued/waiting/failed and has no open approvals/blocks),
 * so viewing its parent session may mark the child's ready state as seen together with the parent.
 */
export function isChildFinishedForParentRead(
  child: Pick<TaskSummary, 'state'> & { openApprovalCount?: number; activeAttemptState?: AttemptState | null },
  inboxItems?: readonly InboxItemView[],
): boolean {
  if (
    child.state === 'running' ||
    child.state === 'queued' ||
    child.state === 'waiting_approval' ||
    child.state === 'waiting_resource' ||
    child.state === 'failed'
  ) {
    return false;
  }
  if (
    child.activeAttemptState === 'leased' ||
    child.activeAttemptState === 'preparing' ||
    child.activeAttemptState === 'waiting_resource' ||
    child.activeAttemptState === 'running' ||
    child.activeAttemptState === 'swarm_monitoring' ||
    child.activeAttemptState === 'waiting_approval' ||
    child.activeAttemptState === 'failed' ||
    child.activeAttemptState === 'expired' ||
    child.activeAttemptState === 'needs_verification'
  ) {
    return false;
  }
  if (
    inboxItems?.some(
      (it) =>
        it.category === 'task_blocked' ||
        it.category === 'memory_conflict',
    )
  ) {
    return false;
  }
  return true;
}

/**
 * Computes the deterministic batch of Hub-watermark seen entries when a user views a parent session:
 * marks the parent itself AND every currently finished child session with their exact Hub version watermark
 * (never browser `Date.now()`).
 */
export function collectParentSeenEntries(
  parentTask: Pick<TaskSummary, 'taskId'> & { readyVersion?: number | null },
  children: ReadonlyArray<
    Pick<TaskSummary, 'taskId' | 'state'> & {
      readyVersion?: number | null;
      openApprovalCount?: number;
      activeAttemptState?: AttemptState | null;
    }
  >,
  inboxByTask: ReadonlyMap<string, InboxItemView[]>,
): Array<{ taskId: string; watermark: number }> {
  const byId = new Map<string, number>();
  const add = (taskId: string, watermark: number) => {
    if (!taskId || !Number.isFinite(watermark) || watermark <= 0) return;
    const prev = byId.get(taskId) ?? 0;
    if (watermark > prev) byId.set(taskId, watermark);
  };

  add(parentTask.taskId, renderedTimelineWatermark(parentTask));
  for (const child of children) {
    const childInbox = inboxByTask.get(child.taskId);
    if (!isChildFinishedForParentRead(child, childInbox)) continue;
    add(child.taskId, effectiveReadyWatermark(child, childInbox));
  }

  return [...byId.entries()].map(([taskId, watermark]) => ({ taskId, watermark }));
}

export function inboxItemsMark(
  items?: readonly InboxItemView[],
  seenTasks?: SeenTaskMap,
): SessionMark {
  if (!items || items.length === 0) return null;
  let best: SessionMark = null;
  for (const it of items) {
    let m: SessionMark = null;
    if (it.category === 'approval_pending' || it.category === 'memory_conflict' || it.category === 'task_blocked') {
      m = 'needs-you';
    } else if (it.category === 'delivery_review') {
      if (isReadyUnseen(it.taskId, it.readyVersion ?? 0, seenTasks, it.seenReadyVersion)) {
        m = 'ready';
      }
    }
    best = mergeSessionMarks(best, m);
  }
  return best;
}

function maxInboxSeenWatermark(inboxItems?: readonly InboxItemView[]): number {
  let max = 0;
  if (inboxItems) {
    for (const it of inboxItems) {
      if (typeof it.seenReadyVersion === 'number' && it.seenReadyVersion > max) {
        max = it.seenReadyVersion;
      }
    }
  }
  return max;
}

function isTaskActiveForApproval(
  state: TaskState,
  activeAttemptState?: AttemptState | null,
): boolean {
  return isChildStateLive(state) || isAttemptLive(activeAttemptState);
}

export function sessionMark(
  t: Pick<TaskSummary, 'state' | 'activeAttemptState'> &
    Partial<Pick<TaskSummary, 'taskId' | 'readyVersion' | 'seenReadyVersion'>> & {
      suppressWaitingApproval?: boolean;
    },
  inboxItems?: readonly InboxItemView[],
  seenTasks?: SeenTaskMap,
): SessionMark {
  if (
    t.state === 'failed' ||
    t.activeAttemptState === 'failed' ||
    t.activeAttemptState === 'expired'
  ) {
    return 'failed';
  }
  const canHavePendingApproval = isTaskActiveForApproval(t.state, t.activeAttemptState);
  const hasApprovalOrBlock = inboxItems?.some(
    (it) =>
      (it.category === 'approval_pending' && canHavePendingApproval && !t.suppressWaitingApproval) ||
      it.category === 'task_blocked' ||
      it.category === 'memory_conflict',
  );
  if (
    hasApprovalOrBlock ||
    (canHavePendingApproval &&
      !t.suppressWaitingApproval &&
      (t.state === 'waiting_approval' || t.activeAttemptState === 'waiting_approval')) ||
    t.activeAttemptState === 'needs_verification'
  ) {
    return 'needs-you';
  }
  if (
    t.state === 'running' ||
    t.state === 'queued' ||
    t.state === 'waiting_resource' ||
    t.activeAttemptState === 'leased' ||
    t.activeAttemptState === 'preparing' ||
    t.activeAttemptState === 'waiting_resource' ||
    t.activeAttemptState === 'running' ||
    t.activeAttemptState === 'swarm_monitoring'
  ) {
    return 'running';
  }
  if (t.state === 'in_review' || inboxItems?.some((it) => it.category === 'delivery_review')) {
    const srvSeen = Math.max(t.seenReadyVersion ?? 0, maxInboxSeenWatermark(inboxItems));
    return isReadyUnseen(t.taskId, effectiveReadyWatermark(t, inboxItems), seenTasks, srvSeen) ? 'ready' : null;
  }
  return null;
}

export function mergeSessionMarks(...marks: SessionMark[]): SessionMark {
  let best: SessionMark = null;
  for (const m of marks) {
    if (!m) continue;
    if (!best || ROLLUP_RANK[m] < ROLLUP_RANK[best]) best = m;
  }
  return best;
}

/** Derives the single trailing StatusMark for a ChildTaskView. */
export function childSessionMark(
  child: Pick<ChildTaskView, 'state' | 'openApprovalCount'> &
    Partial<Pick<ChildTaskView, 'taskId' | 'readyVersion' | 'seenReadyVersion'>> & {
      suppressWaitingApproval?: boolean;
    },
  inboxItems?: readonly InboxItemView[],
  seenTasks?: SeenTaskMap,
): SessionMark {
  if (child.state === 'failed') return 'failed';
  const canHavePendingApproval = isChildStateLive(child.state);
  const hasApprovalOrBlock = inboxItems?.some(
    (it) =>
      (it.category === 'approval_pending' && canHavePendingApproval && !child.suppressWaitingApproval) ||
      it.category === 'task_blocked' ||
      it.category === 'memory_conflict',
  );
  if (
    (canHavePendingApproval &&
      !child.suppressWaitingApproval &&
      (child.openApprovalCount > 0 || child.state === 'waiting_approval')) ||
    hasApprovalOrBlock
  ) {
    return 'needs-you';
  }
  if (child.state === 'running' || child.state === 'queued' || child.state === 'waiting_resource') {
    return 'running';
  }
  if (child.state === 'in_review' || inboxItems?.some((it) => it.category === 'delivery_review')) {
    const srvSeen = Math.max(child.seenReadyVersion ?? 0, maxInboxSeenWatermark(inboxItems));
    return isReadyUnseen(child.taskId, effectiveReadyWatermark(child, inboxItems), seenTasks, srvSeen) ? 'ready' : null;
  }
  return null;
}

/** Reports whether a failed task's current `readyVersion` watermark has not yet been viewed by the user. */
export function isTaskFailureUnseen(
  t: Partial<Pick<TaskSummary, 'taskId' | 'readyVersion' | 'seenReadyVersion'>>,
  inboxItems?: readonly InboxItemView[],
  seenTasks?: SeenTaskMap,
): boolean {
  const srvSeen = Math.max(t.seenReadyVersion ?? 0, maxInboxSeenWatermark(inboxItems));
  return isReadyUnseen(t.taskId, effectiveReadyWatermark(t, inboxItems), seenTasks, srvSeen);
}

/** Rolls child-task marks up onto their root thread so a collapsed parent row draws at most one mark. */
export function rootSessionMark(
  root: TaskSummary,
  allTasks: readonly TaskSummary[],
  inboxByTask: ReadonlyMap<string, InboxItemView[]>,
  seenTasks?: SeenTaskMap,
): SessionMark {
  let best = sessionMark(root, inboxByTask.get(root.taskId), seenTasks);
  for (const child of allTasks) {
    if (child.parentTaskId === root.taskId) {
      const childInbox = inboxByTask.get(child.taskId);
      let childMark = sessionMark(child, childInbox, seenTasks);
      if (childMark === 'failed' && !isTaskFailureUnseen(child, childInbox, seenTasks)) {
        childMark = null;
      }
      best = mergeSessionMarks(best, childMark);
    }
  }
  if ((root.pendingChildApprovals ?? 0) > 0) {
    best = mergeSessionMarks(best, 'needs-you');
  }
  if ((root.activeChildCount ?? 0) > 0) {
    best = mergeSessionMarks(best, 'running');
  }
  return best;
}

/** Formats token counts compactly (e.g. 18400 -> "18.4k", 200000 -> "200k", 1000000 -> "1M"). */
export function formatTokenCount(n: number): string {
  if (!Number.isFinite(n) || n <= 0) return '0';
  if (n >= 1_000_000) {
    const m = n / 1_000_000;
    return `${Number.isInteger(m) ? m : m.toFixed(1).replace(/\.0$/, '')}M`;
  }
  if (n >= 100_000) return `${Math.round(n / 1_000)}k`;
  if (n >= 1_000) {
    const k = n / 1_000;
    return `${k.toFixed(1).replace(/\.0$/, '')}k`;
  }
  return String(Math.round(n));
}

function nonNegativeInt(n?: number | null): number {
  return typeof n === 'number' && Number.isFinite(n) && n > 0 ? Math.round(n) : 0;
}

/**
 * Formats per-attempt ACP PromptResponse.Usage into compact display text and exact tooltip breakdown.
 * Matches Go CLI formatting: renders normalized `input`, optional cache read/write, and `output` with
 * non-additive `thought` annotation. Suppresses empty all-zero objects (`{}`) to avoid `in 0 · out 0` noise.
 */
export function formatTokenUsage(u?: TokenUsage | null): { text: string; title: string } | null {
  if (!u) return null;
  const input = nonNegativeInt(u.input);
  const output = nonNegativeInt(u.output);
  const cachedRead = nonNegativeInt(u.cachedRead);
  const cachedWrite = nonNegativeInt(u.cachedWrite);
  const thought = nonNegativeInt(u.thought);
  if (input === 0 && output === 0 && cachedRead === 0 && cachedWrite === 0 && thought === 0) {
    return null;
  }

  const fmtLine = (fmt: (n: number) => string): string => {
    const parts: string[] = [`in ${fmt(input)}`];
    if (cachedRead > 0 && cachedWrite > 0) {
      parts.push(`cache read ${fmt(cachedRead)} / write ${fmt(cachedWrite)}`);
    } else if (cachedRead > 0) {
      parts.push(`cache read ${fmt(cachedRead)}`);
    } else if (cachedWrite > 0) {
      parts.push(`cache write ${fmt(cachedWrite)}`);
    }
    if (thought > 0) {
      parts.push(`out ${fmt(output)} (${fmt(thought)} thought)`);
    } else {
      parts.push(`out ${fmt(output)}`);
    }
    return parts.join(' · ');
  };

  return {
    text: fmtLine(formatTokenCount),
    title: fmtLine((n) => String(n)),
  };
}

export function formatSessionResetReason(reason?: SessionResetReason | null): string | null {
  switch (reason) {
    case 'resume_fallback':
      return '冷恢复';
    case 'worktree_switched':
      return '目录切换';
    case 'cross_adapter':
      return '跨栈接力';
    case 'rollover':
      return '上下文换代';
    case 'new_session':
      return '新会话';
    default:
      return null;
  }
}

export function isUnexpectedSessionReset(reason?: SessionResetReason | null): boolean {
  return reason === 'resume_fallback' || reason === 'worktree_switched';
}

export interface TurnTokenMeta {
  text: string;
  title: string;
  usageText: string | null;
  resetLabel: string | null;
  isAnomaly: boolean;
}

export function formatTurnTokenMeta(
  u?: TokenUsage | null,
  resetReason?: SessionResetReason | null,
): TurnTokenMeta | null {
  const usage = formatTokenUsage(u);
  const resetLabel = formatSessionResetReason(resetReason);
  if (!usage && !resetLabel) return null;
  const isAnomaly = isUnexpectedSessionReset(resetReason);
  if (usage && resetLabel) {
    return {
      text: `${resetLabel} · ${usage.text}`,
      title: `${resetLabel} (${resetReason}) · ${usage.title}`,
      usageText: usage.text,
      resetLabel,
      isAnomaly,
    };
  }
  if (resetLabel) {
    return {
      text: resetLabel,
      title: `${resetLabel} (${resetReason})`,
      usageText: null,
      resetLabel,
      isAnomaly,
    };
  }
  return {
    text: usage!.text,
    title: usage!.title,
    usageText: usage!.text,
    resetLabel: null,
    isAnomaly: false,
  };
}

/** Strictly for `title` / `aria-label` tooltips — never rendered inline in visible prose. */
export function sessionMarkHint(m: SessionMark): string {
  switch (m) {
    case 'failed':
      return '出错了';
    case 'needs-you':
      return '等你确认';
    case 'running':
      return '进行中';
    case 'ready':
      return '有新产出';
    case 'armed':
      return '挂有定时或外部唤醒';
    default:
      return '';
  }
}

/** Mobile Home tab dot lights up ONLY for urgent non-Hebi8 human intervention (`failed` or `needs-you`). */
export function hasUrgentSession(
  inboxItems: readonly InboxItemView[],
  activeTasks: readonly TaskSummary[],
  seenTasks?: SeenTaskMap,
): boolean {
  const nonPAInbox = inboxItems.filter((it) => it.projectId !== PA_PROJECT_ID);
  const byTask = indexInboxByTask(nonPAInbox);
  const suppressedChildIds = new Set<string>();
  for (const t of activeTasks) {
    if (t.projectId === PA_PROJECT_ID) continue;
    const taskInbox = byTask.get(t.taskId);
    const m = sessionMark(t, taskInbox, seenTasks);
    if (m === 'failed' && t.parentTaskId && !isTaskFailureUnseen(t, taskInbox, seenTasks)) {
      suppressedChildIds.add(t.taskId);
      continue;
    }
    if (m === 'failed' || m === 'needs-you') return true;
  }
  for (const it of nonPAInbox) {
    if (it.taskId && suppressedChildIds.has(it.taskId)) continue;
    if (it.category === 'approval_pending' || it.category === 'task_blocked' || it.category === 'memory_conflict') {
      return true;
    }
  }
  return false;
}

export function isTaskBusy(t: Pick<TaskSummary, 'activeAttemptId'>): boolean {
  return !!t.activeAttemptId;
}

export function attemptStateLabel(s: AttemptState): string {
  const m: Record<AttemptState, string> = {
    leased: '准备中',
    preparing: '准备工作区',
    waiting_resource: '等待资源',
    running: '进行中',
    swarm_monitoring: '协作进行中',
    waiting_approval: '等你确认',
    succeeded: '完成',
    needs_verification: '中途中断',
    failed: '出错了',
    expired: '已过期',
    cancelled: '已停止',
  };
  return m[s] ?? s;
}

export function isAttemptLive(s?: AttemptState | null): boolean {
  return (
    s === 'leased' ||
    s === 'preparing' ||
    s === 'waiting_resource' ||
    s === 'running' ||
    s === 'swarm_monitoring' ||
    s === 'waiting_approval'
  );
}

export function triggerLabel(k: TriggerKind): string {
  const m: Record<TriggerKind, string> = {
    initial: '初始目标',
    followup: '追问',
    annotation_batch: '批注包',
    retry: '重试',
    deploy: '部署',
    workspace_import: '导入工作区',
    manual_import: '手动导入',
    child_result: '子会话回传',
    rollover_seal: '会话交接整理',
    rollover_renew: '会话节点切换',
  };
  return m[k] ?? k;
}

export function isChildStateLive(s: TaskState): boolean {
  return s === 'running' || s === 'queued' || s === 'waiting_approval' || s === 'waiting_resource';
}

export function childStateDot(s: TaskState, openApprovals = 0): 'approval' | 'run' | 'done' | 'bad' | 'idle' {
  if (isChildStateLive(s) && (openApprovals > 0 || s === 'waiting_approval')) return 'approval';
  if (s === 'running' || s === 'queued' || s === 'waiting_resource') return 'run';
  if (s === 'done' || s === 'in_review') return 'done';
  if (s === 'failed' || s === 'cancelled') return 'bad';
  return 'idle';
}

export function childStateLabel(s: TaskState, openApprovals = 0): string {
  if (isChildStateLive(s) && openApprovals > 0) return '待审批';
  const m: Record<TaskState, string> = {
    queued: '排队中',
    waiting_resource: '等待资源',
    running: '运行中',
    waiting_approval: '待审批',
    in_review: '待审阅',
    done: '已完成',
    failed: '失败',
    cancelled: '已停止',
  };
  return m[s] ?? s;
}

export function sourceLabel(s: PendingInputSource): string {
  const m: Record<PendingInputSource, string> = {
    human: '你',
    diff_drawer: '批注',
    ryugi: '批注',
    pa: 'Hebi8',
    agent: '协作',
    system: '系统',
  };
  return m[s] ?? s;
}

export function approvalStateLabel(s: ApprovalState): string {
  const m: Record<ApprovalState, string> = {
    pending: '等你确认',
    approved_pending_delivery: '已批准 · 送达中',
    rejected_pending_delivery: '已拒绝 · 送达中',
    consumed_allowed: '已批准',
    consumed_rejected: '已拒绝',
    uncertain: '结果未知',
    expired: '已过期',
  };
  return m[s] ?? s;
}

export function memberDot(s: BoardMemberState): string {
  switch (s) {
    case 'working':
      return 'run';
    case 'waiting':
      return 'wait';
    case 'killed':
      return 'block';
    default:
      return 'idle';
  }
}

export function memberStateLabel(s: BoardMemberState): string {
  const m: Record<BoardMemberState, string> = { working: '进行中', waiting: '等待中', stopped: '已停止', killed: '已终止' };
  return m[s] ?? s;
}

export function fullTaskTitle(t: Pick<TaskSummary, 'title' | 'goal' | 'taskId'>): string {
  return (t.title || '').trim() || (t.goal || '').trim().split('\n')[0] || t.taskId;
}

export function taskTitle(t: Pick<TaskSummary, 'title' | 'goal' | 'taskId'>): string {
  const s = fullTaskTitle(t);
  return s.length > 80 ? `${s.slice(0, 80)}…` : s;
}

/** Human-readable copy for busy exclusive machine resources (no raw mono resource keys). */
export function humanResourceLabel(key: string, state: string, reason?: string): string {
  const k = key.toLowerCase();
  if (k === 'macos_gui') return reason || 'macOS 锁屏中';
  if (k === 'xcode_sim') return reason ? `iOS 模拟器占用 · ${reason}` : 'iOS 模拟器占用';
  if (k === 'chrome_logged_in') return reason ? `浏览器占用 · ${reason}` : '登录态浏览器占用';
  if (reason) return reason;
  return `${key} (${state})`;
}

/** Extracts a human-readable command / target preview from an approval payload. */
export function approvalPreview(payload: Record<string, unknown> | undefined | null): string {
  if (!payload) return '';
  const pick = (obj: Record<string, unknown>, keys: string[]): string => {
    for (const k of keys) {
      const v = obj[k];
      if (typeof v === 'string' && v.trim()) return v;
      if (Array.isArray(v) && v.every((x) => typeof x === 'string') && v.length) return (v as string[]).join(' ');
    }
    return '';
  };
  const direct = pick(payload, ['command', 'cmd', 'commandLine', 'script', 'title', 'path', 'url']);
  if (direct) return direct;
  for (const nestKey of ['rawInput', 'input', 'toolCall', 'params']) {
    const nest = payload[nestKey];
    if (nest && typeof nest === 'object' && !Array.isArray(nest)) {
      const v = pick(nest as Record<string, unknown>, ['command', 'cmd', 'title', 'path', 'url']);
      if (v) return v;
    }
  }
  try {
    const s = JSON.stringify(payload);
    if (s === '{}') return '';
    return s.length > 400 ? `${s.slice(0, 400)}…` : s;
  } catch {
    return '';
  }
}

export function toolVerb(name: string, title: string): string {
  const s = `${name} ${title}`.toLowerCase();
  if (/(edit|write|patch|replace|create_file|apply)/.test(s)) return '编辑';
  if (/(read|view|open|cat )/.test(s)) return '读取';
  if (/(grep|search|find|glob|list)/.test(s)) return '搜索';
  if (/(run|bash|exec|shell|command|terminal|test)/.test(s)) return '运行';
  if (/(fetch|http|browse|web)/.test(s)) return '获取';
  if (/(post_message|board|spawn|swarm|invoke)/.test(s)) return '协作';
  return '工具';
}

/**
 * Strips any parenthetical role/tag description from machine display names
 * (e.g. "dev-node (Primary Hub & Dev)" -> "dev-node") so machine names stand cleanly on their own.
 */
export function cleanMachineName(m?: { displayName?: string; machineId: string } | null): string {
  if (!m) return '';
  const raw = (m.displayName || m.machineId || '').trim();
  const stripped = raw.replace(/\s*[（(][^）)]*[）)]\s*$/g, '').trim();
  return stripped || m.machineId;
}

export function isImagePath(p?: string | null): boolean {
  if (!p) return false;
  return /\.(png|jpe?g|gif|webp|svg|avif|bmp)$/i.test(p.trim());
}

export type ArtifactDisplayKind = 'design' | 'markdown' | 'docx' | 'pptx' | 'spreadsheet' | 'file';

export function classifyArtifactKind(pathOrLocator?: string | null): ArtifactDisplayKind {
  const low = (pathOrLocator || '').trim().toLowerCase();
  if (low.startsWith('artboard/') || low.startsWith('html/') || low.startsWith('whiteboard/')) return 'design';
  if (low.startsWith('slides/') || /\.(pptx?|key)$/.test(low)) return 'pptx';
  if (low.startsWith('document/') || /\.(md|markdown)$/.test(low)) return 'markdown';
  if (/\.(docx?)$/.test(low)) return 'docx';
  if (/\.(xlsx?|csv)$/.test(low)) return 'spreadsheet';
  return 'file';
}

export function artifactShortLabel(kind: string): string {
  switch (kind) {
    case 'design':
      return 'Ryugi';
    case 'markdown':
      return 'MD';
    case 'docx':
      return 'DOCX';
    case 'pptx':
      return 'PPTX';
    case 'spreadsheet':
      return 'XLSX';
    default:
      return 'File';
  }
}

export function artifactFilterLabel(kind: string): string {
  switch (kind) {
    case 'design':
      return '设计画板';
    case 'markdown':
      return 'Markdown';
    case 'pptx':
      return 'PPT';
    case 'docx':
      return 'Word';
    case 'spreadsheet':
      return '表格';
    case 'file':
      return '文件';
    default:
      return '全部';
  }
}
