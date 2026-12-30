import { useSyncExternalStore } from 'react';
import type { ContextInputRecord, EventRecord, InTurnInput } from '../generated/protocol';
import { formatStagedOrbitUiAdjustments, type StagedOrbitUiAdjustment } from './orbitUi';
import { shouldForceDetailSurface, type Segment } from './segments';

// ============================================================================
// Structured Human Prompt Parsing & Formatting
// ([界面交互操作] / [界面交互调整] / [引用要点])
// ============================================================================

export interface UiSubmissionItem {
  label: string;
  value: string;
  raw: string;
}

export interface ParsedUiSubmission {
  kind: 'action' | 'adjustments';
  actionLabel?: string;
  items: UiSubmissionItem[];
}

export interface ParsedReviewPoint {
  excerpt: string;
  refId?: string;
}

export interface ParsedStructuredHumanPrompt {
  prose: string;
  uiSubmission: ParsedUiSubmission | null;
  reviewPoints: ParsedReviewPoint[];
  hasStructuredBlocks: boolean;
}

const ACTION_HEAD_RE = /^\[界面交互操作\](?:\s+(.*))?$/;
const ADJUST_HEAD_RE = /^\[界面交互调整\]\s*$/;
const REVIEW_HEAD_RE = /^\[引用要点\]\s*$/;
const BULLET_RE = /^\s*-\s+(.+)$/;
const QUOTE_LINE_RE = /^\s*>\s?(.*)$/;
const REF_SUFFIX_RE = /\s*\(ref:\s*([A-Za-z0-9_.:~-]+)\)\s*$/;
const FENCE_RE = /^\s*(`{3,}|~{3,})/;

function parseBulletItem(rawText: string): UiSubmissionItem {
  const raw = rawText.trim();
  const colonMatch = /^([^:：]+)\s*[:：]\s*(.*)$/.exec(raw);
  if (colonMatch) {
    return {
      label: colonMatch[1].trim(),
      value: colonMatch[2].trim(),
      raw,
    };
  }
  return { label: raw, value: '', raw };
}

/**
 * Deterministically extracts `[界面交互操作]`, `[界面交互调整]`, and `[引用要点]`
 * blocks from a human prompt while leaving ordinary Markdown prose and fenced code untouched.
 */
export function parseStructuredHumanPrompt(rawBody: string): ParsedStructuredHumanPrompt {
  if (!rawBody || (!rawBody.includes('[界面交互') && !rawBody.includes('[引用要点]'))) {
    return { prose: rawBody || '', uiSubmission: null, reviewPoints: [], hasStructuredBlocks: false };
  }

  const normalized = rawBody.replace(/\r\n?/g, '\n');
  const lines = normalized.split('\n');
  const proseLines: string[] = [];

  let uiSubmission: ParsedUiSubmission | null = null;
  const reviewPoints: ParsedReviewPoint[] = [];
  let inFence: string | null = null;

  const mergeUiSubmission = (
    kind: 'action' | 'adjustments',
    actionLabel: string | undefined,
    items: UiSubmissionItem[],
  ) => {
    if (!uiSubmission) {
      uiSubmission = {
        kind,
        ...(actionLabel ? { actionLabel } : {}),
        items: [...items],
      };
      return;
    }
    if (kind === 'action') {
      uiSubmission.kind = 'action';
      if (actionLabel) uiSubmission.actionLabel = actionLabel;
    }
    uiSubmission.items.push(...items);
  };

  for (let i = 0; i < lines.length; ) {
    const line = lines[i];
    const fenceMatch = FENCE_RE.exec(line);
    if (fenceMatch) {
      const marker = fenceMatch[1][0];
      if (!inFence) {
        inFence = marker;
      } else if (inFence === marker) {
        inFence = null;
      }
      proseLines.push(line);
      i += 1;
      continue;
    }
    if (inFence) {
      proseLines.push(line);
      i += 1;
      continue;
    }

    const actionMatch = ACTION_HEAD_RE.exec(line);
    if (actionMatch) {
      const actionLabel = (actionMatch[1] ?? '').trim();
      const items: UiSubmissionItem[] = [];
      let j = i + 1;
      while (j < lines.length) {
        const b = BULLET_RE.exec(lines[j]);
        if (!b) break;
        items.push(parseBulletItem(b[1]));
        j += 1;
      }
      if (actionLabel || items.length > 0) {
        mergeUiSubmission('action', actionLabel || undefined, items);
        i = j;
        continue;
      }
    }

    if (ADJUST_HEAD_RE.test(line)) {
      const items: UiSubmissionItem[] = [];
      let j = i + 1;
      while (j < lines.length) {
        const b = BULLET_RE.exec(lines[j]);
        if (!b) break;
        items.push(parseBulletItem(b[1]));
        j += 1;
      }
      if (items.length > 0) {
        mergeUiSubmission('adjustments', undefined, items);
        i = j;
        continue;
      }
    }

    if (REVIEW_HEAD_RE.test(line)) {
      const points: ParsedReviewPoint[] = [];
      let j = i + 1;
      while (j < lines.length) {
        const q = QUOTE_LINE_RE.exec(lines[j]);
        if (!q) break;
        const body = q[1].trim();
        if (body) {
          const refMatch = REF_SUFFIX_RE.exec(body);
          const refId = refMatch?.[1]?.trim() || undefined;
          const excerpt = refMatch ? body.slice(0, refMatch.index).trim() : body;
          if (excerpt) {
            points.push({ excerpt, ...(refId ? { refId } : {}) });
          }
        }
        j += 1;
      }
      if (points.length > 0) {
        reviewPoints.push(...points);
        i = j;
        continue;
      }
    }

    proseLines.push(line);
    i += 1;
  }

  const hasStructuredBlocks = uiSubmission !== null || reviewPoints.length > 0;
  if (!hasStructuredBlocks) {
    return { prose: rawBody, uiSubmission: null, reviewPoints: [], hasStructuredBlocks: false };
  }

  const prose = proseLines
    .join('\n')
    .replace(/\n{3,}/g, '\n\n')
    .trim();

  return {
    prose,
    uiSubmission,
    reviewPoints,
    hasStructuredBlocks,
  };
}

/** Summarizes a UI submission into a compact single-line label for collapsible `｜` rails and quote bars. */
export function formatUiSubmissionSummary(ui: ParsedUiSubmission): string {
  if (ui.kind === 'action' && ui.actionLabel) {
    return ui.items.length > 0 ? `${ui.actionLabel} · ${ui.items.length} 项` : ui.actionLabel;
  }
  return `${ui.items.length} 项调整`;
}

// ============================================================================
// Task-Scoped Staged Review Points Store (Text-Selection `+ 引用要点`)
// ============================================================================

export interface StagedReviewPoint {
  id: string;
  taskId: string;
  sourceEventId?: string;
  excerpt: string;
  createdAt: number;
}

const EMPTY_REVIEW_POINTS: readonly StagedReviewPoint[] = [];

export function formatReviewPointsBlock(points: readonly Pick<StagedReviewPoint, 'excerpt' | 'sourceEventId'>[]): string {
  if (points.length === 0) return '';
  const lines = points
    .map((pt) => {
      const clean = pt.excerpt.replace(/\r?\n+/g, ' ').replace(/\s+/g, ' ').trim();
      if (!clean) return '';
      const ref = pt.sourceEventId?.trim();
      return ref ? `> ${clean} (ref: ${ref})` : `> ${clean}`;
    })
    .filter(Boolean);
  if (lines.length === 0) return '';
  return `[引用要点]\n${lines.join('\n')}`;
}

export function composeHumanPromptWithBlocks(
  prose: string,
  stagedUi: readonly StagedOrbitUiAdjustment[],
  stagedReviewPoints: readonly Pick<StagedReviewPoint, 'excerpt' | 'sourceEventId'>[],
): string {
  const parts: string[] = [];
  const trimmed = prose.trim();
  if (trimmed) parts.push(trimmed);
  const reviewBlock = formatReviewPointsBlock(stagedReviewPoints);
  if (reviewBlock) parts.push(reviewBlock);
  const uiBlock = formatStagedOrbitUiAdjustments(stagedUi);
  if (uiBlock) parts.push(uiBlock);
  return parts.join('\n\n');
}

function createReviewPointsStore() {
  const byTask = new Map<string, StagedReviewPoint[]>();
  const listeners = new Set<() => void>();
  let seq = 0;

  const emit = () => {
    for (const fn of listeners) fn();
  };

  return {
    subscribe(listener: () => void): () => void {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },

    getStaged(taskId: string): readonly StagedReviewPoint[] {
      if (!taskId) return EMPTY_REVIEW_POINTS;
      return byTask.get(taskId) ?? EMPTY_REVIEW_POINTS;
    },

    add(
      taskId: string,
      input: { sourceEventId?: string; excerpt: string },
    ): StagedReviewPoint | null {
      if (!taskId) return null;
      const cleanExcerpt = input.excerpt
        .replace(/\r?\n+/g, ' ')
        .replace(/\s+/g, ' ')
        .trim();
      if (!cleanExcerpt) return null;
      const cleanEventId = input.sourceEventId?.trim() || undefined;
      const current = byTask.get(taskId) ?? [];
      const duplicate = current.find(
        (item) => item.excerpt === cleanExcerpt && item.sourceEventId === cleanEventId,
      );
      if (duplicate) return duplicate;

      const created: StagedReviewPoint = {
        id: `rp_${++seq}_${Date.now()}`,
        taskId,
        ...(cleanEventId ? { sourceEventId: cleanEventId } : {}),
        excerpt: cleanExcerpt,
        createdAt: Date.now(),
      };
      byTask.set(taskId, [...current, created]);
      emit();
      return created;
    },

    remove(taskId: string, id: string): void {
      const current = byTask.get(taskId);
      if (!current) return;
      const next = current.filter((item) => item.id !== id);
      if (next.length === current.length) return;
      if (next.length === 0) byTask.delete(taskId);
      else byTask.set(taskId, next);
      emit();
    },

    clear(taskId: string): void {
      if (!byTask.delete(taskId)) return;
      emit();
    },

    restore(taskId: string, items: readonly StagedReviewPoint[]): void {
      if (!taskId || items.length === 0) return;
      const current = byTask.get(taskId) ?? [];
      const existingIds = new Set(current.map((item) => item.id));
      const merged = [
        ...items.filter((item) => !existingIds.has(item.id)),
        ...current,
      ];
      byTask.set(taskId, merged);
      emit();
    },

    resetForTests(): void {
      byTask.clear();
      seq = 0;
      emit();
    },
  };
}

export const reviewPointsStore = createReviewPointsStore();

export function useStagedReviewPoints(taskId: string): readonly StagedReviewPoint[] {
  return useSyncExternalStore(
    reviewPointsStore.subscribe,
    () => reviewPointsStore.getStaged(taskId),
  );
}

// ============================================================================
// Cross-Day Calendar Helpers
// ============================================================================

/** Returns a local YYYY-MM-DD key for valid positive epoch ms timestamps, or empty string otherwise. */
export function localCalendarDayKey(ts?: number | null): string {
  if (typeof ts !== 'number' || !Number.isFinite(ts) || ts <= 0) return '';
  const d = new Date(ts);
  if (Number.isNaN(d.getTime())) return '';
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`;
}

/** Formats a cross-day timeline pill (`今天` / `昨天` / `M月D日` / `YYYY年M月D日`). */
export function formatDateDividerLabel(ts: number, nowTs = Date.now()): string {
  const d = new Date(ts);
  const now = new Date(nowTs);
  const startOfTarget = new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime();
  const startOfToday = new Date(now.getFullYear(), now.getMonth(), now.getDate()).getTime();
  const diffDays = Math.round((startOfToday - startOfTarget) / 86_400_000);
  if (diffDays === 0) return '今天';
  if (diffDays === 1) return '昨天';
  if (d.getFullYear() === now.getFullYear()) {
    return `${d.getMonth() + 1}月${d.getDate()}日`;
  }
  return `${d.getFullYear()}年${d.getMonth() + 1}月${d.getDate()}日`;
}

// ============================================================================
// Attempt Input ID Binding & Quote Index Helpers (`smart_non_adjacent`)
// ============================================================================

/**
 * Collects turn-spawning followup `inp_*` / `msg_*` IDs bound to an attempt's head bubble,
 * explicitly excluding mid-turn consumed inputs (`consumedInTurn`, `bus_read`, or `inTurnInputs`)
 * while seeding optional server-provided `attempt.inputIds` first and merging `task_context_inputs` fallback records.
 */
export function resolveAttemptInputIds(
  attemptId: string,
  events: readonly EventRecord[],
  inTurnInputs?: readonly InTurnInput[],
  contextInputs?: readonly ContextInputRecord[],
  attemptInputIds?: readonly string[],
): string[] {
  if (!attemptId) return [];
  const excludedInTurn = new Set<string>();
  for (const inp of inTurnInputs ?? []) {
    const id = inp.inputId?.trim();
    if (id) excludedInTurn.add(id);
  }
  for (const ev of events) {
    if (ev.kind !== 'queue.updated' || !ev.payload) continue;
    if (ev.payload.consumedInTurn === true || ev.actorId === 'bus_read') {
      for (const raw of [ev.payload.inputId, ev.payload.input_id]) {
        if (typeof raw === 'string' && raw.trim()) excludedInTurn.add(raw.trim());
      }
    }
  }
  const ids: string[] = [];
  const push = (val: unknown) => {
    if (typeof val !== 'string') return;
    const clean = val.trim();
    if (clean && !excludedInTurn.has(clean) && !ids.includes(clean)) ids.push(clean);
  };
  for (const id of attemptInputIds ?? []) {
    push(id);
  }
  for (const ev of events) {
    const p = ev.payload;
    if (!p) continue;
    if (ev.kind === 'queue.updated' && p.dispatchedAttemptId === attemptId) {
      if (p.consumedInTurn === true || ev.actorId === 'bus_read') continue;
      push(p.inputId);
      push(p.input_id);
      push(p.msgId);
      push(p.msg_id);
    } else if (ev.kind === 'attempt.started' && ev.attemptId === attemptId) {
      push(p.inputId);
      push(p.input_id);
      push(p.msgId);
      push(p.msg_id);
    }
  }
  for (const rec of contextInputs ?? []) {
    if (rec.attemptId === attemptId) {
      push(rec.inputId);
    }
  }
  return ids;
}

const INPUT_REF_RE = /^inp[_-]/i;

/** Stable sorted key of `inp_*` quote references missing from the local timeline quote index. */
export function unresolvedInputRefsKey(
  replyRefs: ReadonlySet<string>,
  byRef?: ReadonlyMap<string, TimelineQuoteEntry>,
): string {
  if (replyRefs.size === 0) return '';
  const missing: string[] = [];
  for (const ref of replyRefs) {
    if (INPUT_REF_RE.test(ref) && !byRef?.has(ref)) {
      missing.push(ref);
    }
  }
  return missing.length > 0 ? missing.sort().join(',') : '';
}

export interface TimelineQuoteEntry {
  authorLabel: string;
  excerpt: string;
  anchorId: string;
  orderIdx: number;
}

export interface TimelineQuoteIndex {
  byRef: ReadonlyMap<string, TimelineQuoteEntry>;
  orderByEventId: ReadonlyMap<string, number>;
}

/** Strips markdown/structured wrappers to produce a clean 1-line quote excerpt. */
export function summarizeQuoteText(rawText: string, maxChars = 110): string {
  const parsed = parseStructuredHumanPrompt(rawText);
  let base = parsed.prose;
  if (!base && parsed.uiSubmission) {
    base = `界面选择 · ${formatUiSubmissionSummary(parsed.uiSubmission)}`;
  } else if (!base && parsed.reviewPoints.length > 0) {
    base = parsed.reviewPoints[0].excerpt;
  }
  const clean = base
    .replace(/```[\s\S]*?```/g, ' [代码] ')
    .replace(/\{\{ui:[^}]*\}\}/g, '')
    .replace(/\[([^\]]+)\]\([^)]+\)/g, '$1')
    .replace(/^[#>*\-\s]+/gm, '')
    .replace(/[`*~]/g, '')
    .replace(/(^|\s)_+|_+(\s|$)/g, '$1$2')
    .replace(/\s+/g, ' ')
    .trim();
  if (!clean) return '引用消息';
  return clean.length > maxChars ? `${clean.slice(0, maxChars - 1)}…` : clean;
}

/**
 * Policy `smart_non_adjacent`: suppress redundant `reply_to` quote bars when replying directly
 * to the immediately preceding visible message with zero intervening bubbles.
 */
export function shouldShowQuoteBar(
  replyTo: string | undefined,
  selfEventId: string | undefined,
  quoteIndex?: TimelineQuoteIndex,
): boolean {
  const ref = replyTo?.trim();
  if (!ref) return false;
  if (!quoteIndex || !selfEventId) return true;
  const selfOrder = quoteIndex.orderByEventId.get(selfEventId);
  const target = quoteIndex.byRef.get(ref);
  if (selfOrder === undefined || !target || target.orderIdx < 0) return true;
  return selfOrder - target.orderIdx !== 1;
}

// ============================================================================
// Say & User Tight-Grouping Cluster Computation (5-minute gap ceiling)
// ============================================================================

export const CLUSTER_GAP_MS = 5 * 60 * 1000;

export type BubbleClusterPos = 'single' | 'first' | 'middle' | 'last';

export interface ClusterNodeInput {
  key: string;
  role: 'say' | 'user' | 'other';
  timestamp?: number;
  breaksBefore?: boolean;
  breaksAfter?: boolean;
}

export interface ClusterNodeMeta {
  pos: BubbleClusterPos;
  isFirst: boolean;
  isLast: boolean;
  showAvatar: boolean;
}

/**
 * Groups consecutive same-speaker bubbles (`say` or `user`) unbroken by other elements,
 * date dividers, attached Detail cards, or >= 5 minute gaps. Anchors the left avatar once
 * to the last (bottom) bubble of each `say` cluster.
 */
export function computeBubbleClusters(
  nodes: readonly ClusterNodeInput[],
): Map<string, ClusterNodeMeta> {
  const result = new Map<string, ClusterNodeMeta>();
  const isClusterable = (role: ClusterNodeInput['role']) => role === 'say' || role === 'user';

  const canJoin = (prev: ClusterNodeInput, curr: ClusterNodeInput): boolean => {
    if (!isClusterable(prev.role) || prev.role !== curr.role) return false;
    if (prev.breaksAfter || curr.breaksBefore) return false;
    const tPrev = prev.timestamp ?? 0;
    const tCurr = curr.timestamp ?? 0;
    if (tPrev > 0 && tCurr > 0 && Math.abs(tCurr - tPrev) >= CLUSTER_GAP_MS) {
      return false;
    }
    return true;
  };

  let i = 0;
  while (i < nodes.length) {
    const start = nodes[i];
    if (!isClusterable(start.role)) {
      i += 1;
      continue;
    }
    let end = i;
    while (end + 1 < nodes.length && canJoin(nodes[end], nodes[end + 1])) {
      end += 1;
    }
    const len = end - i + 1;
    for (let j = i; j <= end; j++) {
      const isFirst = j === i;
      const isLast = j === end;
      const pos: BubbleClusterPos =
        len === 1 ? 'single' : isFirst ? 'first' : isLast ? 'last' : 'middle';
      result.set(nodes[j].key, {
        pos,
        isFirst,
        isLast,
        showAvatar: nodes[j].role === 'say' && isLast,
      });
    }
    i = end + 1;
  }

  return result;
}

export interface TurnSegmentLayoutInput {
  visible: readonly Segment[];
  workByKey: ReadonlyMap<string, Extract<Segment, { kind: 'work' }>>;
  reply?: Extract<Segment, { kind: 'msg' | 'busReply' }>;
  live: boolean;
  hideInlineProcess: boolean;
  renderMsgAsSay: boolean;
  attemptFinishedAt?: number | null;
  initialDayKey?: string;
  leadingUserTimestamp?: number;
  hasTrailingTypingBubble?: boolean;
}

export interface TurnSegmentLayout {
  dayBreakBefore: Map<string, number>;
  clusterMap: Map<string, ClusterNodeMeta>;
  leadingUserPos: BubbleClusterPos;
  trailingTypingPos: BubbleClusterPos;
}

/**
 * Single shared layout pass computing intra-turn cross-day dividers and bubble cluster boundaries
 * across the optional leading human bubble, projected segments, and optional trailing typing bubble.
 */
export function computeTurnSegmentLayout(input: TurnSegmentLayoutInput): TurnSegmentLayout {
  const {
    visible,
    workByKey,
    reply,
    live,
    hideInlineProcess,
    renderMsgAsSay,
    attemptFinishedAt,
    initialDayKey,
    leadingUserTimestamp,
    hasTrailingTypingBubble = false,
  } = input;

  const dayBreakBefore = new Map<string, number>();
  const nodes: ClusterNodeInput[] = [];
  if (leadingUserTimestamp !== undefined) {
    nodes.push({
      key: '__leading_user__',
      role: 'user',
      timestamp: leadingUserTimestamp,
    });
  }
  let runningDay = initialDayKey ?? '';

  for (const s of visible) {
    if (s.kind === 'work') {
      if (hideInlineProcess) continue;
      const group = workByKey.get(s.key);
      if (!group || (group.items.length === 0 && !live)) continue;
      nodes.push({ key: s.key, role: 'other' });
      continue;
    }
    if (s.kind === 'input') {
      const ts = s.input.createdAt;
      const day = localCalendarDayKey(ts);
      const crossed = Boolean(day && runningDay && day !== runningDay);
      if (crossed) dayBreakBefore.set(s.key, ts);
      if (day) runningDay = day;
      const parsed = parseStructuredHumanPrompt(s.input.body);
      const pureUi = !parsed.prose && Boolean(parsed.uiSubmission) && parsed.reviewPoints.length === 0;
      nodes.push({
        key: s.key,
        role: pureUi ? 'other' : 'user',
        timestamp: ts,
        breaksBefore: crossed,
      });
      continue;
    }
    if (s.kind === 'busReply') {
      const hasText = s.text.trim().length > 0;
      const hasDetail = (s.detail?.trim() ?? '').length > 0;
      if (!hasText && !hasDetail) continue;
      const ts = s.createdAt;
      const day = localCalendarDayKey(ts);
      const crossed = Boolean(day && runningDay && day !== runningDay);
      if (crossed) dayBreakBefore.set(s.key, ts);
      if (day) runningDay = day;
      const forceDetail = hasText && shouldForceDetailSurface(s.text);
      nodes.push({
        key: s.key,
        role: hasText && !forceDetail ? 'say' : 'other',
        timestamp: ts,
        breaksBefore: crossed,
        breaksAfter: hasDetail,
      });
      continue;
    }
    if (s.kind === 'msg') {
      const effectiveSay = renderMsgAsSay && (Boolean(s.late) || !shouldForceDetailSurface(s.text));
      const ts = effectiveSay
        ? s.createdAt || 0
        : !s.late
          ? (s === reply && attemptFinishedAt ? attemptFinishedAt : s.createdAt) || s.createdAt || attemptFinishedAt || 0
          : s.createdAt || 0;
      const day = localCalendarDayKey(ts);
      const crossed = Boolean(day && runningDay && day !== runningDay);
      if (crossed) dayBreakBefore.set(s.key, ts);
      if (day) runningDay = day;
      nodes.push({
        key: s.key,
        role: effectiveSay ? 'say' : 'other',
        timestamp: s.createdAt ?? ts,
        breaksBefore: crossed,
      });
      continue;
    }
    nodes.push({ key: s.key, role: 'other' });
  }
  if (hasTrailingTypingBubble) {
    nodes.push({ key: '__trailing_typing__', role: 'say', timestamp: 0 });
  }

  const clusterMap = computeBubbleClusters(nodes);
  return {
    dayBreakBefore,
    clusterMap,
    leadingUserPos: clusterMap.get('__leading_user__')?.pos ?? 'single',
    trailingTypingPos: clusterMap.get('__trailing_typing__')?.pos ?? 'single',
  };
}

/** Merges consecutive work segments within each human-input epoch into one group per turn slice. */
export function buildTurnWorkMap(visible: readonly Segment[]): {
  workByKey: Map<string, Extract<Segment, { kind: 'work' }>>;
  lastWorkKey: string;
} {
  const workByKey = new Map<string, Extract<Segment, { kind: 'work' }>>();
  let current: Extract<Segment, { kind: 'work' }> | null = null;
  let lastWorkKey = '';
  for (const s of visible) {
    if (s.kind === 'input') {
      current = null;
      continue;
    }
    if (s.kind !== 'work') continue;
    if (!current) {
      current = { ...s, items: [...s.items] };
      workByKey.set(s.key, current);
      lastWorkKey = s.key;
    } else {
      current.items.push(...s.items);
      current.endedAt = s.endedAt;
    }
  }
  return { workByKey, lastWorkKey };
}
