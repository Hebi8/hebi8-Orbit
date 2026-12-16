import type {
  EventRecord,
  SessionRolloverRunView,
  SessionRolloverStatus,
  SessionRolloverTrigger,
} from '../generated/protocol.ts';
import { clampNodeTags } from './milestonePreset.ts';

export interface RolloverDividerItem {
  runId: string;
  trigger: SessionRolloverTrigger;
  status: SessionRolloverStatus;
  generation: number;
  nodeId?: string;
  title?: string;
  tags?: string[];
  summary?: string;
  usedBefore?: number;
  usedAfter?: number;
  reason?: string;
  anchorCreatedAt: number;
  updatedAt: number;
  lastSeq: number;
}

const VALID_TRIGGERS = new Set<string>(['manual', 'auto', 'recovery']);
const VALID_STATUSES = new Set<string>(['sealing', 'sealed', 'switching', 'done', 'failed', 'interrupted']);

/**
 * Matches Lody's isSilentSessionRollover: auto/recovery runs cancelled or preempted before
 * switching should not clutter the timeline with an interrupted divider.
 */
export function isSilentSessionRollover(
  trigger: SessionRolloverTrigger | string | undefined,
  status: SessionRolloverStatus | string | undefined,
): boolean {
  return status === 'interrupted' && (trigger === 'auto' || trigger === 'recovery');
}

/**
 * Determines whether the /rollover slash command must be hidden in Composer's slash menu.
 * Only existing, active, ordinary ACP sessions are eligible (hidden on New Thread / standalone,
 * PA/Hebi8, ssh_deploy, manual, and archived sessions).
 */
export function shouldHideRolloverCommand(opts: {
  standalone?: boolean;
  isPA?: boolean;
  projectId?: string;
  preferredAdapter?: string;
  effectiveAdapter?: string;
  archivedAt?: number | null;
}): boolean {
  if (opts.standalone) return true;
  if (opts.isPA || opts.projectId === '_pa') return true;
  if (opts.archivedAt != null && opts.archivedAt > 0) return true;
  if (opts.preferredAdapter === 'ssh_deploy' || opts.preferredAdapter === 'manual') return true;
  if (opts.effectiveAdapter === 'ssh_deploy' || opts.effectiveAdapter === 'manual') return true;
  return false;
}

export function formatRolloverTokens(tokens?: number): string {
  if (typeof tokens !== 'number' || !Number.isFinite(tokens) || tokens <= 0) return '';
  if (tokens >= 1_000_000) {
    const m = tokens / 1_000_000;
    return `${m >= 10 ? Math.round(m) : Number(m.toFixed(1))}M`;
  }
  if (tokens >= 1_000) {
    return `${Math.round(tokens / 1_000)}K`;
  }
  return `${Math.round(tokens)}`;
}

export function parseSessionRolloverEvent(ev: EventRecord): RolloverDividerItem | null {
  if (ev.kind !== 'session.rollover') return null;
  const p = ev.payload ?? {};
  const runId = typeof p.runId === 'string' ? p.runId.trim() : '';
  const rawStatus = typeof p.status === 'string' ? p.status.trim() : '';
  if (!runId || !VALID_STATUSES.has(rawStatus)) return null;
  const rawTrigger = typeof p.trigger === 'string' ? p.trigger.trim() : 'manual';
  const trigger: SessionRolloverTrigger = VALID_TRIGGERS.has(rawTrigger)
    ? (rawTrigger as SessionRolloverTrigger)
    : 'manual';
  const generation = typeof p.generation === 'number' && Number.isFinite(p.generation) && p.generation > 0
    ? Math.floor(p.generation)
    : 1;
  const nodeId = typeof p.nodeId === 'string' && p.nodeId.trim() ? p.nodeId.trim() : undefined;
  const title = typeof p.title === 'string' && p.title.trim() ? p.title.trim() : undefined;
  const rawTags = Array.isArray(p.tags) ? p.tags.filter((t): t is string => typeof t === 'string') : undefined;
  const tags = rawTags ? clampNodeTags(rawTags) : undefined;
  const summary = typeof p.summary === 'string' && p.summary.trim() ? p.summary.trim() : undefined;
  const usedBefore = typeof p.usedBefore === 'number' && Number.isFinite(p.usedBefore) && p.usedBefore > 0
    ? p.usedBefore
    : undefined;
  const usedAfter = typeof p.usedAfter === 'number' && Number.isFinite(p.usedAfter) && p.usedAfter > 0
    ? p.usedAfter
    : undefined;
  const reason = typeof p.reason === 'string' && p.reason.trim() ? p.reason.trim() : undefined;

  return {
    runId,
    trigger,
    status: rawStatus as SessionRolloverStatus,
    generation,
    nodeId,
    title,
    tags: tags && tags.length > 0 ? tags : undefined,
    summary,
    usedBefore,
    usedAfter,
    reason,
    anchorCreatedAt: ev.createdAt,
    updatedAt: ev.createdAt,
    lastSeq: ev.seq,
  };
}

/**
 * Merges full-history TaskTimelineResponse.rolloverRuns (which survive past the 500-event
 * timeline page cap) with any live/recent session.rollover timeline events, deduplicated by
 * runId while preserving earliest anchorCreatedAt and suppressing silent interrupted auto runs.
 */
export function resolveSessionRolloverDividers(
  rolloverRuns: readonly SessionRolloverRunView[] | undefined,
  events: readonly EventRecord[],
): RolloverDividerItem[] {
  const byRunId = new Map<string, RolloverDividerItem>();
  if (rolloverRuns) {
    for (const run of rolloverRuns) {
      const runId = typeof run.runId === 'string' ? run.runId.trim() : '';
      if (!runId || !VALID_STATUSES.has(run.status)) continue;
      const trigger: SessionRolloverTrigger = VALID_TRIGGERS.has(run.trigger) ? run.trigger : 'manual';
      const generation = Number.isFinite(run.generation) && run.generation > 0 ? Math.floor(run.generation) : 1;
      const tags = run.tags ? clampNodeTags(run.tags) : [];
      byRunId.set(runId, {
        runId,
        trigger,
        status: run.status,
        generation,
        nodeId: run.nodeId?.trim() || undefined,
        title: run.title?.trim() || undefined,
        tags: tags.length > 0 ? tags : undefined,
        summary: run.summary?.trim() || undefined,
        usedBefore: typeof run.usedBefore === 'number' && run.usedBefore > 0 ? run.usedBefore : undefined,
        usedAfter: typeof run.usedAfter === 'number' && run.usedAfter > 0 ? run.usedAfter : undefined,
        reason: run.reason?.trim() || undefined,
        anchorCreatedAt: run.anchorCreatedAt,
        updatedAt: run.updatedAt,
        lastSeq: run.lastSeq,
      });
    }
  }
  for (const ev of events) {
    const item = parseSessionRolloverEvent(ev);
    if (!item) continue;
    const prev = byRunId.get(item.runId);
    if (!prev) {
      byRunId.set(item.runId, item);
      continue;
    }
    const isNewer = item.lastSeq >= prev.lastSeq;
    byRunId.set(item.runId, {
      runId: item.runId,
      trigger: isNewer ? item.trigger : prev.trigger,
      status: isNewer ? item.status : prev.status,
      generation: isNewer ? item.generation : prev.generation,
      nodeId: (isNewer ? item.nodeId : prev.nodeId) ?? prev.nodeId ?? item.nodeId,
      title: (isNewer ? item.title : prev.title) ?? prev.title ?? item.title,
      tags: (isNewer ? item.tags : prev.tags) ?? prev.tags ?? item.tags,
      summary: (isNewer ? item.summary : prev.summary) ?? prev.summary ?? item.summary,
      usedBefore: item.usedBefore ?? prev.usedBefore,
      usedAfter: item.usedAfter ?? prev.usedAfter,
      reason: isNewer
        ? (item.reason ?? (item.status === 'done' ? undefined : prev.reason))
        : (prev.reason ?? item.reason),
      anchorCreatedAt: Math.min(prev.anchorCreatedAt, item.anchorCreatedAt),
      updatedAt: Math.max(prev.updatedAt, item.updatedAt),
      lastSeq: Math.max(prev.lastSeq, item.lastSeq),
    });
  }

  return [...byRunId.values()]
    .filter((item) => !isSilentSessionRollover(item.trigger, item.status))
    .sort((a, b) => a.anchorCreatedAt - b.anchorCreatedAt || a.lastSeq - b.lastSeq);
}

/**
 * Deduplicates session.rollover timeline events by runId, preserving the earliest anchor timestamp
 * (so the divider remains positioned at the exact boundary between turns), keeping the latest status
 * and merged token counts, and suppressing silent interrupted auto/recovery runs.
 */
export function dedupeSessionRolloverEvents(events: readonly EventRecord[]): RolloverDividerItem[] {
  return resolveSessionRolloverDividers(undefined, events);
}

export function formatRolloverLabel(item: Pick<RolloverDividerItem, 'status' | 'generation' | 'usedBefore' | 'usedAfter'>): {
  text: string;
  meta: string;
} {
  const before = formatRolloverTokens(item.usedBefore);
  const after = formatRolloverTokens(item.usedAfter);
  switch (item.status) {
    case 'sealing':
      return { text: '正在整理会话交接上下文…', meta: '' };
    case 'sealed':
      return { text: '已准备好新会话节点（下条消息自动切换）', meta: before };
    case 'switching':
      return { text: `正在切换至第 ${item.generation} 代会话节点…`, meta: '' };
    case 'done': {
      const meta = before && after ? `${before} → ${after}` : after || before;
      return { text: `已切换新会话节点 · 第 ${item.generation} 代`, meta };
    }
    case 'failed':
      return { text: '会话节点切换失败（已回退）', meta: '' };
    case 'interrupted':
      return { text: '会话节点交接已中断', meta: '' };
  }
}
