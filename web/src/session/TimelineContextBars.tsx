import { useCallback, useEffect, useState, type ReactNode, type RefObject } from 'react';
import { createPortal } from 'react-dom';
import {
  AudioLines,
  ChevronRight,
  Clock,
  CornerUpLeft,
  Layers,
  MessageSquare,
  Quote,
  X,
} from 'lucide-react';
import type {
  AnnotationView,
  AttemptView,
  ContextInjectionKind,
  ContextInjectionMeta,
  ContextInputRecord,
  EventRecord,
  PromptAttachment,
  TaskTimelineResponse,
} from '../generated/protocol';
import { Md } from '../components/Md';
import { ADAPTER_LABELS } from '../lib/agentCaps';
import { hhmm, isAttemptLive } from '../lib/format';
import {
  formatDateDividerLabel,
  formatUiSubmissionSummary,
  localCalendarDayKey,
  parseStructuredHumanPrompt,
  resolveAttemptInputIds,
  reviewPointsStore,
  summarizeQuoteText,
  type BubbleClusterPos,
  type ParsedReviewPoint,
  type ParsedUiSubmission,
  type StagedReviewPoint,
  type TimelineQuoteEntry,
  type TimelineQuoteIndex,
} from '../lib/humanPromptBlocks';
import { orbitUiStore, type StagedOrbitUiAdjustment } from '../lib/orbitUi';
import { shouldForceDetailSurface } from '../lib/segments';
import { classifyTurnPrompt, isNativeVoiceTurn, projectAttemptSegments } from './voiceChatGrouping';

// ============================================================================
// Universal Receipt Tick (`✓` sent/queued, `✓✓` consumed/read)
// ============================================================================

/** Telegram-style single/double check receipt indicator for all human bubbles and UI rails. */
export function MessageReadTick({ state, label }: { state: 'sent' | 'read'; label?: string }) {
  if (state === 'sent') {
    const effectiveLabel = label || '已发送，等待模型读取';
    return (
      <span
        className="voice-read-tick is-sent"
        data-read-receipt="sent"
        role="img"
        aria-label={effectiveLabel}
        title={effectiveLabel}
      >
        <svg width="12.5" height="12.5" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
          <path d="M20 6 9 17l-5-5" />
        </svg>
      </span>
    );
  }
  const effectiveLabel = label || '模型已读';
  return (
    <span
      className="voice-read-tick is-read"
      data-read-receipt="read"
      role="img"
      aria-label={effectiveLabel}
      title={effectiveLabel}
    >
      <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
        <path d="M18 6 7 17l-5-5" />
        <path d="m22 10-7.5 7.5L13 16" />
      </svg>
    </span>
  );
}

// ============================================================================
// Cross-Day Date Divider Pill
// ============================================================================

export function DateDividerBar({
  timestamp,
  nowTs,
}: {
  timestamp: number;
  nowTs?: number;
}) {
  const label = formatDateDividerLabel(timestamp, nowTs);
  return (
    <div className="tl-date-divider" role="separator" aria-label={label}>
      <span className="tl-date-pill">{label}</span>
    </div>
  );
}

// ============================================================================
// Fold Divider & Silent Patrol Group (Extracted from SessionConversation.tsx)
// ============================================================================

export interface FoldDividerInfo {
  eventId: string;
  segmentId: string;
  title: string;
  turnCount: number;
  endAttemptId: string;
  endAttemptNo: number;
  foldedId: string;
  foldedCount: number;
}

export function parseFoldDivider(ev: EventRecord): FoldDividerInfo | null {
  if (ev.kind !== 'hebi8.folded') return null;
  const p = ev.payload ?? {};
  const segmentId = typeof p.segmentId === 'string' ? p.segmentId : '';
  if (!segmentId) return null;
  return {
    eventId: ev.eventId,
    segmentId,
    title: typeof p.title === 'string' ? p.title : '',
    turnCount: typeof p.turnCount === 'number' ? p.turnCount : 0,
    endAttemptId: (typeof p.endAttemptId === 'string' && p.endAttemptId) || ev.attemptId || '',
    endAttemptNo: typeof p.endAttemptNo === 'number' ? p.endAttemptNo : 0,
    foldedId: typeof p.foldedId === 'string' ? p.foldedId : '',
    foldedCount: typeof p.foldedCount === 'number' ? p.foldedCount : 0,
  };
}

export function FoldDividerBar({
  info,
  onOpenFoldNode,
}: {
  info: FoldDividerInfo;
  onOpenFoldNode?: (nodeId: string) => void;
}) {
  return (
    <div className="h8-fold-divider" role="separator" aria-label={`已折叠换代 ${info.segmentId}`}>
      <span className="h8-fold-line" aria-hidden="true" />
      <div className="h8-fold-pill">
        <button
          type="button"
          className="h8-fold-btn"
          title={info.title ? `${info.segmentId} · ${info.title}` : `查看 ${info.segmentId} 摘要`}
          onClick={() => onOpenFoldNode?.(info.segmentId)}
        >
          已折叠换代 · <span className="mono">{info.segmentId}</span>
          {info.turnCount > 0 ? ` · ${info.turnCount} 轮` : ''} · 点击查看摘要
        </button>
        {info.foldedId && (
          <button
            type="button"
            className="h8-fold-btn h8-fold-hi"
            title={`查看高层折叠节点 ${info.foldedId}`}
            onClick={() => onOpenFoldNode?.(info.foldedId)}
          >
            · 已合并 {info.foldedCount || 5} 段 → <span className="mono">{info.foldedId}</span>
          </button>
        )}
      </div>
      <span className="h8-fold-line" aria-hidden="true" />
    </div>
  );
}

export function SilentPatrolGroup({
  groupId,
  items,
  isPA,
  open,
  onToggle,
  renderTurn,
}: {
  groupId: string;
  items: { attempt: AttemptView; index: number }[];
  isPA: boolean;
  open: boolean;
  onToggle: () => void;
  renderTurn: (attempt: AttemptView, index: number) => ReactNode;
}) {
  const firstTime = hhmm(items[0].attempt.startedAt);
  const lastTime = hhmm(items[items.length - 1].attempt.startedAt);
  const timeRange = firstTime === lastTime ? firstTime : `${firstTime}–${lastTime}`;
  const labelPrefix = isPA ? '后台巡检' : '后台检查';
  return (
    <div
      id={groupId}
      className={`it silent-patrol-group${open ? ' is-open' : ''}`}
      data-silent-patrol-count={items.length}
    >
      <button
        type="button"
        className="comm-row is-in is-resting silent-patrol-row"
        aria-expanded={open}
        onClick={onToggle}
      >
        <span className="comm-dir-ico wakeup-ico" aria-hidden="true">
          <Clock size={12.5} strokeWidth={1.7} />
        </span>
        <span className="silent-patrol-lbl">{labelPrefix} · {items.length} 次无新动态</span>
        <span className="comm-trail">
          <span className="wakeup-time mono">{timeRange}</span>
          <span className="comm-chev" aria-hidden="true">
            <ChevronRight size={12} strokeWidth={1.7} />
          </span>
        </span>
      </button>
      {open && (
        <div className="silent-patrol-body">
          {items.map(({ attempt, index }) => renderTurn(attempt, index))}
        </div>
      )}
    </div>
  );
}

/** Reports attempt IDs whose events carry any non-empty `replyTo` anchor, plus all `replyTo` refs found. */
export function collectAttemptReplyMeta(
  tl: TaskTimelineResponse,
  getRawEvents: (attemptId: string) => readonly EventRecord[] | undefined,
): { attemptIds: Set<string>; replyRefs: Set<string> } {
  const attemptIds = new Set<string>();
  const replyRefs = new Set<string>();
  const scan = (aid: string, evs?: readonly EventRecord[]) => {
    if (!evs) return;
    for (const ev of evs) {
      if (ev.kind !== 'acp.message_batch') continue;
      const ref = typeof ev.payload?.replyTo === 'string' ? ev.payload.replyTo.trim() : '';
      if (ref) {
        if (aid) attemptIds.add(aid);
        replyRefs.add(ref);
      }
    }
  };
  for (const att of tl.attempts) {
    scan(att.attemptId, getRawEvents(att.attemptId));
  }
  for (const ev of tl.events) {
    if (ev.kind !== 'acp.message_batch') continue;
    const ref = typeof ev.payload?.replyTo === 'string' ? ev.payload.replyTo.trim() : '';
    if (ref) {
      if (ev.attemptId) attemptIds.add(ev.attemptId);
      replyRefs.add(ref);
    }
  }
  return { attemptIds, replyRefs };
}

/**
 * Resolves the timestamp of the last actually visible message rendered inside an attempt,
 * so hidden trailing events (thoughts, tools, `Done.`, or post-midnight `finishedAt` on a
 * succeeded turn whose final visible Say occurred before midnight) never swallow the next day's divider.
 */
export function resolveVisibleAttemptEndTs(
  att: AttemptView,
  tl: TaskTimelineResponse,
  rawEvents: readonly EventRecord[] | undefined,
): number {
  const startDay = localCalendarDayKey(att.startedAt);
  let maxCandidate = att.startedAt;
  if (att.finishedAt && att.finishedAt > maxCandidate) maxCandidate = att.finishedAt;
  for (const inp of tl.inTurnInputs ?? []) {
    if (inp.attemptId === att.attemptId && inp.createdAt > maxCandidate) maxCandidate = inp.createdAt;
  }
  for (const ev of rawEvents ?? []) {
    if (ev.createdAt > maxCandidate) maxCandidate = ev.createdAt;
  }
  for (const ev of tl.events) {
    if (ev.attemptId === att.attemptId && ev.createdAt > maxCandidate) maxCandidate = ev.createdAt;
  }
  // Fast-path: everything in this turn sits on the same local calendar day as startedAt.
  if (!startDay || localCalendarDayKey(maxCandidate) === startDay) {
    return att.startedAt;
  }

  const cls = classifyTurnPrompt(att, tl);
  const { segs, turnReply, projectedSegs } = projectAttemptSegments(att, tl, rawEvents, cls);
  const renderMsgAsSay = isNativeVoiceTurn(att, segs) && !cls.isNonHumanWakeup;

  let lastVisibleTs = att.startedAt;
  const advance = (ts?: number | null) => {
    if (typeof ts === 'number' && Number.isFinite(ts) && ts > 0) {
      lastVisibleTs = ts;
    }
  };

  for (const s of projectedSegs) {
    if (s.kind === 'input') {
      advance(s.input.createdAt);
    } else if (s.kind === 'busReply') {
      if (s.text.trim() || s.detail?.trim()) {
        advance(s.createdAt);
      }
    } else if (s.kind === 'msg') {
      const effectiveSay = renderMsgAsSay && (Boolean(s.late) || !shouldForceDetailSurface(s.text));
      const msgTs = effectiveSay
        ? s.createdAt || 0
        : !s.late
          ? (s === turnReply && att.finishedAt ? att.finishedAt : s.createdAt) || s.createdAt || att.finishedAt || 0
          : s.createdAt || 0;
      advance(msgTs);
    }
  }
  return lastVisibleTs;
}

export interface TimelineDateEntryInput {
  key: string;
  startTs: number;
  endTs: number;
}

/** Computes cross-day `.tl-date-divider` timestamps across visible timeline entries and tail pending items. */
export function computeTimelineDateDividers(
  entries: readonly TimelineDateEntryInput[],
  pendingCreatedAts: readonly number[],
): { entryDateDividers: Map<string, number>; tailPrevDayKey: string } {
  const dividers = new Map<string, number>();
  const allDays = new Set<string>();
  const recordTs = (ts?: number | null) => {
    const k = localCalendarDayKey(ts);
    if (k) allDays.add(k);
  };
  for (const entry of entries) {
    recordTs(entry.startTs);
    recordTs(entry.endTs);
  }
  for (const ts of pendingCreatedAts) recordTs(ts);

  const hasCrossDay = allDays.size >= 2;
  let prevDay = '';
  for (let i = 0; i < entries.length; i++) {
    const { key, startTs, endTs } = entries[i];
    const startDay = localCalendarDayKey(startTs);
    const endDay = localCalendarDayKey(endTs);
    if (startDay && ((i === 0 && hasCrossDay) || (prevDay && startDay !== prevDay))) {
      dividers.set(key, startTs);
    }
    prevDay = endDay || startDay || prevDay;
  }
  return { entryDateDividers: dividers, tailPrevDayKey: prevDay };
}

// ============================================================================
// Timeline Quote Index Builder & TG Inline Quote Bar
// ============================================================================

const MSG_ID_RE = /\bmsg_id=([A-Za-z0-9_.:-]+)/g;

export function buildTimelineQuoteIndex(params: {
  tl: TaskTimelineResponse;
  getRawEvents: (attemptId: string) => readonly EventRecord[] | undefined;
  hiddenAttemptIds: ReadonlySet<string>;
  assistantName: string;
  contextInputs?: readonly ContextInputRecord[];
}): TimelineQuoteIndex {
  const { tl, getRawEvents, hiddenAttemptIds, assistantName, contextInputs } = params;
  const byRef = new Map<string, TimelineQuoteEntry>();
  const orderByEventId = new Map<string, number>();
  let nextOrder = 0;

  const indexEntry = (refs: readonly (string | undefined)[], entry: TimelineQuoteEntry) => {
    for (const raw of refs) {
      const ref = raw?.trim();
      if (ref && !byRef.has(ref)) {
        byRef.set(ref, entry);
      }
    }
  };

  for (const attempt of tl.attempts) {
    if (hiddenAttemptIds.has(attempt.attemptId)) continue;
    const initialGoalFallback =
      attempt.triggerKind === 'initial' && !attempt.promptText?.trim() ? tl.task.goal : undefined;
    const cls = classifyTurnPrompt(attempt, tl, initialGoalFallback);
    const attemptInputIds = resolveAttemptInputIds(
      attempt.attemptId,
      tl.events,
      tl.inTurnInputs,
      contextInputs,
      attempt.inputIds,
    );

    if (cls.hasInitialHumanBubble) {
      const orderIdx = nextOrder++;
      const excerpt = summarizeQuoteText(
        cls.effectivePromptText || attempt.promptText || (attempt.triggerKind === 'initial' ? tl.task.goal : ''),
      );
      const anchorId = attemptInputIds[0] || attempt.attemptId;
      indexEntry([attempt.attemptId, ...attemptInputIds], {
        authorLabel: '你',
        excerpt,
        anchorId,
        orderIdx,
      });
    } else if (
      cls.effectivePromptText ||
      attempt.promptText ||
      attempt.childResult?.msgId ||
      (attempt.childResults && attempt.childResults.length > 0)
    ) {
      const rawPrompt = cls.effectivePromptText || attempt.promptText || '';
      const childResults =
        attempt.childResults && attempt.childResults.length > 0
          ? attempt.childResults
          : attempt.childResult
            ? [attempt.childResult]
            : [];
      for (const cr of childResults) {
        const crMsgId = cr.msgId?.trim();
        if (!crMsgId) continue;
        indexEntry([crMsgId], {
          authorLabel: cr.childTitle?.trim() || '子会话回传',
          excerpt: summarizeQuoteText(cr.summary || cr.errorDetail || rawPrompt),
          anchorId: crMsgId,
          orderIdx: -1,
        });
      }
      const msgIds: string[] = [];
      let m: RegExpExecArray | null;
      MSG_ID_RE.lastIndex = 0;
      while ((m = MSG_ID_RE.exec(rawPrompt)) !== null) {
        if (m[1]) msgIds.push(m[1]);
      }
      if (msgIds.length > 0) {
        const excerptSource = rawPrompt || childResults[0]?.summary || '';
        indexEntry(msgIds, {
          authorLabel: cls.hasChildResults ? '子会话回传' : '外部消息',
          excerpt: summarizeQuoteText(excerptSource),
          anchorId: attempt.attemptId,
          orderIdx: -1,
        });
      }
    }

    const rawEvents = getRawEvents(attempt.attemptId);
    const { projectedSegs } = projectAttemptSegments(
      attempt,
      tl,
      rawEvents,
      cls,
    );

    let assistantReplyCount = 0;
    for (const seg of projectedSegs) {
      if (seg.kind === 'input') {
        const orderIdx = nextOrder++;
        indexEntry([seg.input.inputId], {
          authorLabel: '你',
          excerpt: summarizeQuoteText(seg.input.body),
          anchorId: seg.input.inputId,
          orderIdx,
        });
      } else if (seg.kind === 'busReply') {
        const hasText = seg.text.trim().length > 0;
        const hasDetail = (seg.detail?.trim() ?? '').length > 0;
        if (!hasText && !hasDetail) continue;
        assistantReplyCount++;
        const orderIdx = nextOrder++;
        orderByEventId.set(seg.eventId, orderIdx);
        const excerpt = summarizeQuoteText(hasText ? seg.text : seg.detail ?? '');
        indexEntry([seg.eventId], {
          authorLabel: assistantName,
          excerpt,
          anchorId: seg.eventId,
          orderIdx,
        });
        if (hasText && hasDetail) {
          indexEntry([`${seg.eventId}~detail`], {
            authorLabel: assistantName,
            excerpt: summarizeQuoteText(seg.detail ?? ''),
            anchorId: `${seg.eventId}~detail`,
            orderIdx,
          });
        }
      } else if (seg.kind === 'msg') {
        assistantReplyCount++;
        const orderIdx = nextOrder++;
        const anchorId = seg.targetId || seg.eventIds?.[0] || seg.key;
        if (seg.targetId) orderByEventId.set(seg.targetId, orderIdx);
        for (const eid of seg.eventIds ?? []) {
          orderByEventId.set(eid, orderIdx);
        }
        indexEntry([seg.targetId, ...(seg.eventIds ?? []), seg.messageId], {
          authorLabel: assistantName,
          excerpt: summarizeQuoteText(seg.text),
          anchorId,
          orderIdx,
        });
      }
    }

    if (
      !isAttemptLive(attempt.state) &&
      attempt.replyKind !== 'none' &&
      rawEvents === undefined &&
      assistantReplyCount === 0
    ) {
      nextOrder++;
    }
  }

  for (const ev of tl.events) {
    if (ev.kind !== 'task.child_receipt') continue;
    const p = (ev.payload ?? {}) as {
      msgId?: string;
      body?: string;
      childResult?: { msgId?: string; childTitle?: string; summary?: string; errorDetail?: string };
      childResults?: Array<{ msgId?: string; childTitle?: string; summary?: string; errorDetail?: string }>;
    };
    const metas = Array.isArray(p.childResults) && p.childResults.length > 0 ? p.childResults : p.childResult ? [p.childResult] : [];
    const fallbackBody = typeof p.body === 'string' ? p.body : '';
    for (const cr of metas) {
      const msgId = (cr?.msgId || p.msgId || '').trim();
      if (!msgId) continue;
      indexEntry([msgId], {
        authorLabel: cr?.childTitle?.trim() || '子会话回传',
        excerpt: summarizeQuoteText(cr?.summary || cr?.errorDetail || fallbackBody),
        anchorId: msgId,
        orderIdx: -1,
      });
    }
  }

  for (const pending of tl.pendingInputs) {
    indexEntry([pending.inputId], {
      authorLabel: '你',
      excerpt: summarizeQuoteText(pending.body),
      anchorId: pending.inputId,
      orderIdx: -1,
    });
  }

  for (const rec of contextInputs ?? []) {
    if (!rec.inputId || byRef.has(rec.inputId)) continue;
    indexEntry([rec.inputId], {
      authorLabel: '你',
      excerpt: summarizeQuoteText(rec.rawBody),
      anchorId: rec.attemptId || rec.inputId,
      orderIdx: -1,
    });
  }

  return { byRef, orderByEventId };
}

/** Telegram-style inline quote bar rendered inside the top of assistant bubbles. */
export function BubbleQuoteBar({
  replyTo,
  fromEventId,
  quoteEntry,
  fallbackSummary,
  onJumpToAnchor,
}: {
  replyTo: string;
  fromEventId: string;
  quoteEntry?: TimelineQuoteEntry;
  fallbackSummary?: string;
  onJumpToAnchor?: (targetRef: string, fromEventId: string) => void;
}) {
  const author = quoteEntry?.authorLabel || '引用消息';
  const excerpt = quoteEntry?.excerpt || fallbackSummary || replyTo;
  const jumpTarget = quoteEntry?.anchorId || replyTo;
  return (
    <button
      type="button"
      className="bubble-quote-bar bus-reply-anchor"
      data-quote-ref={replyTo}
      title={`定位引用 ${replyTo}（不发送、不标读）`}
      onClick={(e) => {
        e.stopPropagation();
        onJumpToAnchor?.(jumpTarget, fromEventId);
      }}
    >
      <span className="bubble-quote-author ell">{author}</span>
      <span className="bubble-quote-excerpt ell">{excerpt}</span>
    </button>
  );
}

// ============================================================================
// Collapsible `｜` UI Submission Rail & In-Bubble Context Bars
// ============================================================================

export function UiSubmissionDetailsList({ ui }: { ui: ParsedUiSubmission }) {
  return (
    <ul className="ui-bar-kv-list">
      {ui.kind === 'action' && ui.actionLabel && ui.items.length === 0 && (
        <li className="ui-bar-kv-row">
          <span className="ui-bar-kv-k">操作</span>
          <span className="ui-bar-kv-v">{ui.actionLabel}</span>
        </li>
      )}
      {ui.items.map((item, idx) => (
        <li key={`${item.label}-${idx}`} className="ui-bar-kv-row">
          <span className="ui-bar-kv-k">{item.label}</span>
          {item.value && <span className="ui-bar-kv-v">{item.value}</span>}
        </li>
      ))}
    </ul>
  );
}

export function BubbleContextBars({
  uiSubmission,
  reviewPoints,
  sourceId,
  onJumpToAnchor,
}: {
  uiSubmission: ParsedUiSubmission | null;
  reviewPoints: readonly ParsedReviewPoint[];
  sourceId?: string;
  onJumpToAnchor?: (targetRef: string, fromEventId: string) => void;
}) {
  const [uiOpen, setUiOpen] = useState(false);
  const [rpOpen, setRpOpen] = useState(false);
  if (!uiSubmission && reviewPoints.length === 0) return null;

  return (
    <div className="bub-ctx-bars">
      {reviewPoints.length > 0 && (
        <div className={`bub-ctx-bar is-review-points${rpOpen ? ' is-open' : ''}`} data-review-points-bar="true">
          <button
            type="button"
            className="bub-ctx-bar-head"
            aria-expanded={rpOpen}
            onClick={() => setRpOpen((v) => !v)}
          >
            <span className="bub-ctx-bar-pipe" aria-hidden="true">｜</span>
            <span className="bub-ctx-bar-lbl">
              {reviewPoints.length === 1
                ? `引用要点 · ${reviewPoints[0].excerpt}`
                : `引用要点 · ${reviewPoints.length} 处`}
            </span>
            <ChevronRight size={11.5} strokeWidth={1.8} className="bub-ctx-bar-chev" aria-hidden="true" />
          </button>
          {rpOpen && (
            <ul className="bub-rp-list">
              {reviewPoints.map((rp, idx) => (
                <li key={`${rp.refId ?? 'rp'}-${idx}`} className="bub-rp-item">
                  <span className="bub-rp-excerpt">{rp.excerpt}</span>
                  {rp.refId && onJumpToAnchor && (
                    <button
                      type="button"
                      className="bub-rp-jump"
                      title={`定位引用 ${rp.refId}`}
                      onClick={() => onJumpToAnchor(rp.refId!, sourceId || `rp-${idx}`)}
                    >
                      <CornerUpLeft size={10.5} strokeWidth={1.8} aria-hidden="true" />
                      <span>定位</span>
                    </button>
                  )}
                </li>
              ))}
            </ul>
          )}
        </div>
      )}

      {uiSubmission && (
        <div className={`bub-ctx-bar is-ui-adjust${uiOpen ? ' is-open' : ''}`} data-ui-adjust-bar="true">
          <button
            type="button"
            className="bub-ctx-bar-head"
            aria-expanded={uiOpen}
            onClick={() => setUiOpen((v) => !v)}
          >
            <span className="bub-ctx-bar-pipe" aria-hidden="true">｜</span>
            <span className="bub-ctx-bar-lbl">
              界面调整 · {formatUiSubmissionSummary(uiSubmission)}
            </span>
            <ChevronRight size={11.5} strokeWidth={1.8} className="bub-ctx-bar-chev" aria-hidden="true" />
          </button>
          {uiOpen && <UiSubmissionDetailsList ui={uiSubmission} />}
        </div>
      )}
    </div>
  );
}

/** Pure 1-line `｜` collapsible rail for standalone UI click/sync submissions (no full chat bubble). */
export function PureUiSubmissionRail({
  ui,
  timestamp,
  receiptState,
  receiptLabel,
  inputId,
  inputIds,
  pendingInputId,
  pendingMode,
  pendingStatus,
  footer,
}: {
  ui: ParsedUiSubmission;
  timestamp?: number | null;
  receiptState: 'sent' | 'read';
  receiptLabel?: string;
  inputId?: string;
  inputIds?: string;
  pendingInputId?: string;
  pendingMode?: 'inject' | 'queue';
  pendingStatus?: string;
  footer?: ReactNode;
}) {
  const [open, setOpen] = useState(false);
  const timeStr = hhmm(timestamp);
  const summary = formatUiSubmissionSummary(ui);
  return (
    <div
      className={`it ui-submit-rail${open ? ' is-open' : ''}${pendingInputId ? ' is-pending-rail' : ''}`}
      data-ui-submission-rail="true"
      data-input-id={inputId || undefined}
      data-input-ids={inputIds || undefined}
      data-pending-input-id={pendingInputId || undefined}
      data-pending-mode={pendingMode || undefined}
      data-pending-status={pendingStatus || undefined}
    >
      <div className="ui-rail-card">
        <button
          type="button"
          className="ui-rail-head"
          aria-expanded={open}
          onClick={() => setOpen((v) => !v)}
        >
          <span className="ui-rail-pipe" aria-hidden="true">｜</span>
          <span className="ui-rail-text ell">界面选择 · {summary}</span>
          <span className="ui-rail-meta">
            {timeStr && <span className="umeta-time mono">{timeStr}</span>}
            <MessageReadTick state={receiptState} label={receiptLabel} />
            <ChevronRight size={11.5} strokeWidth={1.75} className="ui-rail-chev" aria-hidden="true" />
          </span>
        </button>
        {open && (
          <div className="ui-rail-body">
            <UiSubmissionDetailsList ui={ui} />
          </div>
        )}
      </div>
      {footer}
    </div>
  );
}

/** Shared inner content renderer for `.ub` / `.qb .bub` with collapsible `｜` bars and inline bottom-right meta. */
export function HumanBubbleInner({
  rawText,
  attachments,
  voiceOrigin = false,
  timestamp,
  receiptState,
  receiptLabel,
  sourceId,
  onJumpToAnchor,
}: {
  rawText: string;
  attachments?: readonly PromptAttachment[];
  voiceOrigin?: boolean;
  timestamp?: number | null;
  receiptState: 'sent' | 'read';
  receiptLabel?: string;
  sourceId?: string;
  onJumpToAnchor?: (targetRef: string, fromEventId: string) => void;
}) {
  const parsed = parseStructuredHumanPrompt(rawText);
  const timeStr = hhmm(timestamp);
  const hasProse = parsed.prose.length > 0;
  const hasBars = Boolean(parsed.uiSubmission || parsed.reviewPoints.length > 0);
  const showFlowMeta = !hasProse && (hasBars || (attachments && attachments.length > 0));

  return (
    <>
      {hasBars && (
        <BubbleContextBars
          uiSubmission={parsed.uiSubmission}
          reviewPoints={parsed.reviewPoints}
          sourceId={sourceId}
          onJumpToAnchor={onJumpToAnchor}
        />
      )}
      {hasProse && (
        <span className="bub-body-flow">
          {voiceOrigin && (
            <span className="voice-origin-ico" title="语音输入" aria-label="语音输入">
              <AudioLines size={12.5} strokeWidth={1.85} aria-hidden="true" />
            </span>
          )}
          <span className="bub-prose">{parsed.prose}</span>
          <span className="bub-meta-spacer" aria-hidden="true" />
        </span>
      )}
      <span
        className={`bub-inline-meta${showFlowMeta ? ' is-flow' : ''}`}
        data-inline-meta="true"
      >
        {timeStr && <span className="umeta-time mono">{timeStr}</span>}
        <MessageReadTick state={receiptState} label={receiptLabel} />
      </span>
    </>
  );
}

/** True when a human message is purely a UI click/adjustment submission with no prose, review points, or attachments. */
export function isPureUiSubmissionMessage(
  rawText: string,
  attachments?: readonly PromptAttachment[],
): ParsedUiSubmission | null {
  if (attachments && attachments.length > 0) return null;
  const parsed = parseStructuredHumanPrompt(rawText);
  if (!parsed.prose && parsed.uiSubmission && parsed.reviewPoints.length === 0) {
    return parsed.uiSubmission;
  }
  return null;
}

export function clusterPosClass(pos?: BubbleClusterPos): string {
  if (!pos || pos === 'single') return 'is-cluster-single';
  if (pos === 'first') return 'is-cluster-first';
  if (pos === 'middle') return 'is-cluster-mid';
  return 'is-cluster-last';
}

// ============================================================================
// Timeline Text-Selection `+ 引用要点` Floating Popover
// ============================================================================

const ASSISTANT_SURFACE_SELECTOR = '.say-msg-body, .turn-detail-card[data-detail-surface="true"]';
const EXCLUDED_SELECTION_SELECTOR = '.it.u, .qb, .composer, .bubble-quote-bar, .ui-submit-rail, .proc-details';

function findAssistantSurface(
  node: Node | null,
  tlRoot: HTMLElement,
): { surfaceEl: HTMLElement; sourceEventId?: string } | null {
  if (!node) return null;
  const el = node.nodeType === 1 ? (node as Element) : node.parentElement;
  if (!el || typeof el.closest !== 'function') return null;
  if (el.closest(EXCLUDED_SELECTION_SELECTOR)) return null;
  const surfaceEl = el.closest(ASSISTANT_SURFACE_SELECTOR) as HTMLElement | null;
  if (!surfaceEl || !tlRoot.contains(surfaceEl)) return null;
  const isDetailSurface = surfaceEl.getAttribute('data-detail-surface') === 'true';
  const sourceEventId =
    (isDetailSurface ? surfaceEl.getAttribute('data-read-anchor') : null) ||
    surfaceEl.getAttribute('data-event-id') ||
    surfaceEl.getAttribute('data-read-anchor') ||
    surfaceEl.getAttribute('data-detail-of') ||
    surfaceEl.getAttribute('data-read-event-id') ||
    surfaceEl.closest('[data-event-id]')?.getAttribute('data-event-id') ||
    surfaceEl.closest('[data-read-anchor]')?.getAttribute('data-read-anchor') ||
    surfaceEl.closest('[data-attempt-id]')?.getAttribute('data-attempt-id') ||
    undefined;
  return { surfaceEl, sourceEventId: sourceEventId?.trim() || undefined };
}

export function SelectionQuotePopover({
  taskId,
  tlRef,
  stageRef,
  enabled,
}: {
  taskId: string;
  tlRef: RefObject<HTMLDivElement | null>;
  stageRef: RefObject<HTMLDivElement | null>;
  enabled: boolean;
}) {
  const [pending, setPending] = useState<{
    excerpt: string;
    sourceEventId?: string;
    top: number;
    left: number;
  } | null>(null);

  const inspectSelection = useCallback(() => {
    if (!enabled || typeof window === 'undefined' || typeof window.getSelection !== 'function') {
      setPending(null);
      return;
    }
    const tlRoot = tlRef.current;
    if (!tlRoot) {
      setPending(null);
      return;
    }
    const sel = window.getSelection();
    if (!sel || sel.isCollapsed || sel.rangeCount === 0) {
      setPending(null);
      return;
    }
    const excerpt = sel.toString().replace(/\r?\n+/g, ' ').replace(/\s+/g, ' ').trim();
    if (!excerpt) {
      setPending(null);
      return;
    }
    let range: Range;
    try {
      range = sel.getRangeAt(0);
    } catch {
      setPending(null);
      return;
    }
    const startHit = findAssistantSurface(range.startContainer, tlRoot);
    const endHit = findAssistantSurface(range.endContainer, tlRoot);
    if (!startHit || !endHit) {
      setPending(null);
      return;
    }

    const rect =
      typeof range.getBoundingClientRect === 'function' ? range.getBoundingClientRect() : null;
    const fallbackRect =
      typeof startHit.surfaceEl.getBoundingClientRect === 'function'
        ? startHit.surfaceEl.getBoundingClientRect()
        : null;
    const box = rect && (rect.width > 0 || rect.height > 0 || rect.top > 0 || rect.left > 0) ? rect : fallbackRect;
    const vw = typeof window !== 'undefined' ? window.innerWidth || 1024 : 1024;
    const rawLeft = box ? box.left + box.width / 2 : 120;
    const rawTop = box ? (box.top > 48 ? box.top - 36 : box.bottom + 8) : 64;
    const left = Math.max(76, Math.min(vw - 76, Math.round(rawLeft)));
    const top = Math.max(8, Math.round(rawTop));

    setPending({
      excerpt,
      sourceEventId: startHit.sourceEventId || endHit.sourceEventId,
      top,
      left,
    });
  }, [enabled, tlRef]);

  useEffect(() => {
    setPending(null);
  }, [taskId, enabled]);

  useEffect(() => {
    if (!enabled || typeof document === 'undefined') return;
    const onSelectionChange = () => inspectSelection();
    const onMouseUp = () => inspectSelection();
    const onKeyUp = () => inspectSelection();
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setPending(null);
    };
    const onScroll = () => setPending(null);
    const tlRoot = tlRef.current;
    const stageEl = stageRef.current;

    document.addEventListener('selectionchange', onSelectionChange);
    tlRoot?.addEventListener('mouseup', onMouseUp);
    tlRoot?.addEventListener('keyup', onKeyUp);
    window.addEventListener('keydown', onKeyDown);
    stageEl?.addEventListener('scroll', onScroll, { passive: true });
    return () => {
      document.removeEventListener('selectionchange', onSelectionChange);
      tlRoot?.removeEventListener('mouseup', onMouseUp);
      tlRoot?.removeEventListener('keyup', onKeyUp);
      window.removeEventListener('keydown', onKeyDown);
      stageEl?.removeEventListener('scroll', onScroll);
    };
  }, [enabled, inspectSelection, tlRef, stageRef]);

  if (!enabled || !pending || typeof document === 'undefined') return null;

  return createPortal(
    <div
      className="selection-quote-popover"
      style={{ top: pending.top, left: pending.left }}
      role="toolbar"
      aria-label="划词引用操作"
    >
      <button
        type="button"
        className="selection-quote-btn"
        onMouseDown={(e) => e.preventDefault()}
        onClick={() => {
          reviewPointsStore.add(taskId, {
            sourceEventId: pending.sourceEventId,
            excerpt: pending.excerpt,
          });
          try {
            window.getSelection()?.removeAllRanges();
          } catch {
            // ignore synthetic selection errors
          }
          setPending(null);
        }}
      >
        <Quote size={11.5} strokeWidth={1.85} aria-hidden="true" />
        <span>+ 引用要点</span>
      </button>
    </div>,
    document.body,
  );
}

// ============================================================================
// Composer Attach Row Chips (Annotations + Staged Orbit UI + Staged Review Points)
// ============================================================================

export function ComposerAttachChips({
  taskId,
  openAnnotations,
  stagedUi,
  stagedReviewPoints,
  onOpenReview,
}: {
  taskId: string;
  openAnnotations: readonly AnnotationView[];
  stagedUi: readonly StagedOrbitUiAdjustment[];
  stagedReviewPoints: readonly StagedReviewPoint[];
  onOpenReview?: () => void;
}) {
  const [rpExpanded, setRpExpanded] = useState(false);

  useEffect(() => {
    if (stagedReviewPoints.length === 0) setRpExpanded(false);
  }, [stagedReviewPoints.length, taskId]);

  const hasAnnotations = openAnnotations.length > 0;
  const hasStagedUi = stagedUi.length > 0;
  const hasReviewPoints = stagedReviewPoints.length > 0;
  if (!hasAnnotations && !hasStagedUi && !hasReviewPoints) return null;

  return (
    <div className="composer-attach-wrap">
      <div className="composer-attach-row">
        {hasAnnotations && (
          <button
            type="button"
            className="attach-chip"
            title="发送将一并附带这些 Review 批注"
            onClick={() => onOpenReview?.()}
          >
            <MessageSquare size={12} strokeWidth={1.8} />
            <span>{openAnnotations.length} 条 Review 批注</span>
          </button>
        )}
        {hasStagedUi && (
          <span
            className="attach-chip orbit-ui-stage-chip"
            title={stagedUi.map((item) => `${item.label}: ${item.displayValue}`).join('\n')}
          >
            <span>已附带 {stagedUi.length} 项界面调整</span>
            <button
              type="button"
              className="orbit-ui-stage-clear"
              aria-label="清除界面调整"
              title="清除已暂存的界面调整"
              onClick={() => orbitUiStore.clearStaged(taskId)}
            >
              <X size={11} strokeWidth={2} aria-hidden="true" />
            </button>
          </span>
        )}
        {hasReviewPoints && (
          <span
            className={`attach-chip review-point-stage-chip${rpExpanded ? ' is-open' : ''}`}
            data-review-points-count={stagedReviewPoints.length}
            title={stagedReviewPoints.map((pt) => pt.excerpt).join('\n')}
          >
            <button
              type="button"
              className="review-point-stage-toggle"
              aria-expanded={rpExpanded}
              onClick={() => setRpExpanded((v) => !v)}
            >
              <Quote size={11} strokeWidth={1.85} aria-hidden="true" />
              <span>已划选 {stagedReviewPoints.length} 处引用要点</span>
              <ChevronRight size={11} strokeWidth={1.9} className="review-point-stage-chev" aria-hidden="true" />
            </button>
            <button
              type="button"
              className="orbit-ui-stage-clear"
              aria-label="清除全部引用要点"
              title="清除已划选的引用要点"
              onClick={() => reviewPointsStore.clear(taskId)}
            >
              <X size={11} strokeWidth={2} aria-hidden="true" />
            </button>
          </span>
        )}
      </div>
      {hasReviewPoints && rpExpanded && (
        <ul className="composer-rp-list" aria-label="已划选的引用要点列表">
          {stagedReviewPoints.map((pt) => (
            <li key={pt.id} className="composer-rp-item">
              <span className="composer-rp-pipe" aria-hidden="true">｜</span>
              <span className="composer-rp-text ell" title={pt.excerpt}>
                {pt.excerpt}
              </span>
              <button
                type="button"
                className="orbit-ui-stage-clear"
                aria-label={`移除引用要点 ${pt.excerpt.slice(0, 20)}`}
                onClick={() => reviewPointsStore.remove(taskId, pt.id)}
              >
                <X size={11} strokeWidth={2} aria-hidden="true" />
              </button>
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

// ============================================================================
// Context Injection Rail (Extracted from Turn.tsx)
// ============================================================================

const CONTEXT_INJECTION_LABELS: Record<ContextInjectionKind, string> = {
  cross_adapter: '已注入跨模型交接上下文',
  session_recovery: '已注入会话冷恢复上下文',
  hebi8_fold: '已注入主线折叠开场上下文',
};

const CONTEXT_INJECTION_REASON_LABELS: Record<string, string> = {
  resume_fallback: '续接回退',
  worktree_switched: '工作区切换',
  session_uninitialized: '首次冷启',
  uninitialized_session_recovery: '冷启恢复',
  cross_adapter: '切换模型',
};

export function extractAttemptContextInjection(
  events: readonly EventRecord[],
  attemptId: string,
): ContextInjectionMeta | null {
  for (let i = events.length - 1; i >= 0; i--) {
    const ev = events[i];
    if (ev.kind !== 'attempt.state_changed' || ev.attemptId !== attemptId) continue;
    const raw = ev.payload?.contextInjection;
    if (!raw || typeof raw !== 'object') continue;
    const obj = raw as Record<string, unknown>;
    const kind = obj.kind;
    if (kind !== 'cross_adapter' && kind !== 'session_recovery' && kind !== 'hebi8_fold') {
      continue;
    }
    const content = typeof obj.content === 'string' ? obj.content.trim() : '';
    if (!content) continue;
    const units =
      typeof obj.units === 'number' && Number.isFinite(obj.units) && obj.units > 0
        ? Math.round(obj.units)
        : Math.max(1, Math.ceil(new TextEncoder().encode(content).length / 3));
    const reason = typeof obj.reason === 'string' && obj.reason.trim() ? obj.reason.trim() : undefined;
    const targetAdapter =
      typeof obj.targetAdapter === 'string' && obj.targetAdapter.trim()
        ? (obj.targetAdapter.trim() as ContextInjectionMeta['targetAdapter'])
        : undefined;
    return {
      kind,
      ...(reason ? { reason } : {}),
      ...(targetAdapter ? { targetAdapter } : {}),
      units,
      content,
    };
  }
  return null;
}

/**
 * Ground-truth single-line collapsible timeline rail for runner-dispatched context injections
 * (`cross_adapter`, `session_recovery`, `hebi8_fold`).
 */
export function ContextInjectionRail({ injection }: { injection: ContextInjectionMeta }) {
  const label = CONTEXT_INJECTION_LABELS[injection.kind];
  const adapterLabel = injection.targetAdapter
    ? ADAPTER_LABELS[injection.targetAdapter] ?? injection.targetAdapter
    : '';
  const reasonLabel = injection.reason
    ? CONTEXT_INJECTION_REASON_LABELS[injection.reason] ?? injection.reason
    : '';
  const metaParts = [adapterLabel, reasonLabel].filter(Boolean);
  return (
    <details className="it ctx-inj-rail" data-context-injection={injection.kind}>
      <summary className="comm-row is-in is-resting ctx-inj-row">
        <span className="comm-dir-ico ctx-inj-ico" aria-hidden="true">
          <Layers size={12} strokeWidth={1.7} />
        </span>
        <span className="comm-ttl ctx-inj-lbl">{label}</span>
        {metaParts.length > 0 && <span className="comm-meta">{metaParts.join(' · ')}</span>}
        <span className="comm-trail">
          <span className="ctx-inj-units mono">{injection.units} units</span>
          <span className="comm-chev" aria-hidden="true">
            <ChevronRight size={12} strokeWidth={1.7} />
          </span>
        </span>
      </summary>
      <div className="comm-in-body ctx-inj-body">
        <Md text={injection.content} />
      </div>
    </details>
  );
}
