export const STAGE2_LABELS = {
  queuedUndispatched: 'Hub 已入账 · 等待送达 Runner…',
  stopping: '停止指令已记录 · 等待 Runner 进程退出…',
  steerQueued: '已设为优先插话 · 等待当前轮响应切换',
  approvalSubmitting: '提交确认中…',
  approvalPendingDelivery: 'Hub 已记录 · 等待送达 Runner…',
  approvalUncertain: 'Hub 已记录 · 投递状态待核验，请确认执行结果',
  boardMentionQueued: '留言已入账 · 提及唤醒将按队列投递',
  inboxAcking: '确认同步中…',
  pipelineReconciling: '已入账 · 同步中…',
  pipelineApplied: '已生效',
} as const;

const MAX_TERMINATED_ATTEMPTS = 200;
const recentlyTerminatedAttempts = new Set<string>();

/** Records an attemptId observed as terminal over WS so a late cancelTask HTTP reply cannot re-arm stopping. */
export function recordAttemptTerminated(attemptId: string | undefined | null): void {
  if (!attemptId) return;
  if (recentlyTerminatedAttempts.has(attemptId)) return;
  if (recentlyTerminatedAttempts.size >= MAX_TERMINATED_ATTEMPTS) {
    const oldest = recentlyTerminatedAttempts.values().next().value;
    if (oldest !== undefined) recentlyTerminatedAttempts.delete(oldest);
  }
  recentlyTerminatedAttempts.add(attemptId);
}

export function hasAttemptTerminated(attemptId: string | undefined | null): boolean {
  return Boolean(attemptId && recentlyTerminatedAttempts.has(attemptId));
}

export function resetCommandReceiptsForTests(): void {
  recentlyTerminatedAttempts.clear();
}

export function isAttemptQueuedUndispatched(
  attempt: { state?: string | null; dispatchedAt?: number | null } | undefined | null,
): boolean {
  if (!attempt) return false;
  const st = attempt.state;
  return (st === 'queued' || st === 'leased' || st === 'preparing') &&
    (attempt.dispatchedAt === undefined || attempt.dispatchedAt === null || attempt.dispatchedAt <= 0);
}

export function isTerminalAttemptState(state: string | undefined | null): boolean {
  return state === 'succeeded' || state === 'failed' || state === 'cancelled' || state === 'interrupted' || state === 'expired';
}

export function isTerminalTaskState(state: string | undefined | null): boolean {
  return state === 'completed' || state === 'failed' || state === 'cancelled' || state === 'done';
}

export function shouldArmStoppingForAttempt(opts: {
  targetAttemptId?: string | null;
  currentAttemptId?: string | null;
  taskState?: string | null;
  attempts?: ReadonlyArray<{ attemptId?: string; state?: string | null }>;
}): boolean {
  if (isTerminalTaskState(opts.taskState)) return false;
  const target = opts.targetAttemptId ?? null;
  if (target) {
    if (hasAttemptTerminated(target)) return false;
    if (opts.currentAttemptId && opts.currentAttemptId !== target) return false;
    const match = opts.attempts?.find((a) => a.attemptId === target);
    if (match && isTerminalAttemptState(match.state)) return false;
  }
  return true;
}

export function shouldClearStopping(
  taskState: string | undefined | null,
  attempts: ReadonlyArray<{ state?: string | null }> | undefined,
): boolean {
  if (isTerminalTaskState(taskState)) return true;
  if (!attempts || attempts.length === 0) return false;
  return !attempts.some((a) => a.state === 'running' || a.state === 'queued' || a.state === 'leased' || a.state === 'preparing');
}

export function dispatchReceiptToast(dispatched: boolean | undefined, dispatchedText: string): string {
  return dispatched === false ? STAGE2_LABELS.queuedUndispatched : dispatchedText;
}
