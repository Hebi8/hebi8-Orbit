import { useEffect, useMemo, useRef, useState } from 'react';
import type { QueryClient } from '@tanstack/react-query';
import type { AttemptView, EventRecord, TaskTimelineResponse } from '../generated/protocol';
import { isApprovalTerminal } from '../lib/approvalCache';
import { isAttemptLive } from '../lib/format';
import { shouldForceDetailSurface, type Segment } from '../lib/segments';
import { classifyTurnPrompt, projectAttemptSegments } from './voiceChatGrouping';

/** Interval between consecutive paced live `Say` bubbles (Telegram-style 1.3s beat). */
export const LIVE_SAY_PACE_MS = 1300;

export const EMPTY_HIDDEN_SAY_IDS: ReadonlySet<string> = new Set<string>();

export interface LiveSayPacerState {
  taskId: string;
  initialized: boolean;
  activeAttemptId: string;
  liveSeenAttemptIds: Set<string>;
  revealedIds: Set<string>;
  interruptedHandledIds: Set<string>;
  queue: string[];
  queuedAttemptId: string;
  lastRevealAt: number;
  prevPendingInputIds: Set<string>;
}

export function createLiveSayPacerState(taskId: string): LiveSayPacerState {
  return {
    taskId,
    initialized: false,
    activeAttemptId: '',
    liveSeenAttemptIds: new Set<string>(),
    revealedIds: new Set<string>(),
    interruptedHandledIds: new Set<string>(),
    queue: [],
    queuedAttemptId: '',
    lastRevealAt: 0,
    prevPendingInputIds: new Set<string>(),
  };
}

function isPacedConversationalBusSay(seg: Segment): seg is Extract<Segment, { kind: 'busReply' }> {
  if (seg.kind !== 'busReply') return false;
  if (seg.late || seg.interrupted) return false;
  const hasText = seg.text.trim().length > 0;
  const hasDetail = (seg.detail?.trim() ?? '').length > 0;
  if (!hasText || hasDetail) return false;
  return !shouldForceDetailSurface(seg.text);
}

function collectAttemptProjectedSegments(
  att: AttemptView,
  tl: TaskTimelineResponse,
  getRawEvents: (attemptId: string) => readonly EventRecord[] | undefined,
): Segment[] {
  const cls = classifyTurnPrompt(att, tl);
  return projectAttemptSegments(att, tl, getRawEvents(att.attemptId), cls).projectedSegs;
}

function flushAllQueued(st: LiveSayPacerState): void {
  for (const id of st.queue) {
    st.revealedIds.add(id);
  }
  st.queue.length = 0;
  st.queuedAttemptId = '';
}

/**
 * Pure synchronous state reconciler for live `busReply` (`Say`) pacing:
 * - Initial mount / historical turns render 100% of existing bubbles at 0ms delay.
 * - During a live turn (and while its tail pacing queue drains right after turn completion),
 *   the 1st newly arriving `Say` bubble reveals immediately and subsequent rapid/batched `Say`
 *   bubbles queue at `LIVE_SAY_PACE_MS` (1300ms) intervals.
 * - Immediately flushes any queued `Say` bubbles whenever a new human input arrives,
 *   concluding native `Detail` / detail-block output begins, or an approval/error/interrupt occurs.
 */
export function reconcileLiveSayPacerState(
  st: LiveSayPacerState,
  tl: TaskTimelineResponse,
  getRawEvents: (attemptId: string) => readonly EventRecord[] | undefined,
  nowMs: number,
): { hiddenSayEventIds: ReadonlySet<string>; isPacingSay: boolean } {
  if (tl.task.archivedAt) {
    flushAllQueued(st);
    return { hiddenSayEventIds: EMPTY_HIDDEN_SAY_IDS, isPacingSay: false };
  }

  for (const att of tl.attempts) {
    if (isAttemptLive(att.state)) {
      st.liveSeenAttemptIds.add(att.attemptId);
    }
  }

  let hasNewPendingInput = false;
  const nextPendingIds = new Set<string>();
  for (const pi of tl.pendingInputs) {
    nextPendingIds.add(pi.inputId);
    if (st.initialized && !st.prevPendingInputIds.has(pi.inputId)) {
      hasNewPendingInput = true;
    }
  }
  st.prevPendingInputIds = nextPendingIds;

  if (!st.initialized) {
    st.initialized = true;
    st.activeAttemptId = tl.attempts[tl.attempts.length - 1]?.attemptId ?? '';
    for (const att of tl.attempts) {
      for (const seg of collectAttemptProjectedSegments(att, tl, getRawEvents)) {
        if (seg.kind === 'busReply') {
          st.revealedIds.add(seg.eventId);
          if (seg.interrupted) st.interruptedHandledIds.add(seg.eventId);
        }
      }
    }
    return { hiddenSayEventIds: EMPTY_HIDDEN_SAY_IDS, isPacingSay: false };
  }

  const lastAttempt = tl.attempts[tl.attempts.length - 1];
  if (!lastAttempt) {
    flushAllQueued(st);
    st.activeAttemptId = '';
    st.lastRevealAt = 0;
    return { hiddenSayEventIds: EMPTY_HIDDEN_SAY_IDS, isPacingSay: false };
  }

  if (st.activeAttemptId !== lastAttempt.attemptId) {
    flushAllQueued(st);
    st.activeAttemptId = lastAttempt.attemptId;
    st.lastRevealAt = 0;
  }

  if (st.queuedAttemptId && st.queuedAttemptId !== lastAttempt.attemptId) {
    flushAllQueued(st);
  }

  // Historical attempts that were never observed live while mounted always hydrate at 0ms.
  if (!st.liveSeenAttemptIds.has(lastAttempt.attemptId)) {
    for (const seg of collectAttemptProjectedSegments(lastAttempt, tl, getRawEvents)) {
      if (seg.kind === 'busReply') {
        st.revealedIds.add(seg.eventId);
        if (seg.interrupted) st.interruptedHandledIds.add(seg.eventId);
      }
    }
    flushAllQueued(st);
    return { hiddenSayEventIds: EMPTY_HIDDEN_SAY_IDS, isPacingSay: false };
  }

  const projectedSegs = collectAttemptProjectedSegments(lastAttempt, tl, getRawEvents);
  const terminalAbnormal =
    lastAttempt.state === 'failed' ||
    lastAttempt.state === 'cancelled' ||
    lastAttempt.state === 'expired' ||
    lastAttempt.state === 'waiting_approval' ||
    lastAttempt.state === 'waiting_resource';
  const hasOpenApproval = tl.approvals.some(
    (ap) => ap.attemptId === lastAttempt.attemptId && !isApprovalTerminal(ap.state),
  );
  const hasFreshInterrupt = projectedSegs.some(
    (s) => s.kind === 'busReply' && s.interrupted === true && !st.interruptedHandledIds.has(s.eventId),
  );

  if (terminalAbnormal || hasOpenApproval || hasFreshInterrupt) {
    for (const seg of projectedSegs) {
      if (seg.kind === 'busReply') {
        st.revealedIds.add(seg.eventId);
        if (seg.interrupted) st.interruptedHandledIds.add(seg.eventId);
      }
    }
    flushAllQueued(st);
    return { hiddenSayEventIds: EMPTY_HIDDEN_SAY_IDS, isPacingSay: false };
  }

  // Any human `input`, streaming/concluding `msg` Detail, or Detail-surface `busReply` acts as a
  // strict ordering barrier: every preceding `Say` bubble MUST flush immediately ahead of it.
  let lastBarrierIdx = -1;
  for (let i = 0; i < projectedSegs.length; i++) {
    const s = projectedSegs[i];
    if (s.kind === 'input' || s.kind === 'msg') {
      lastBarrierIdx = i;
    } else if (s.kind === 'busReply' && !isPacedConversationalBusSay(s)) {
      lastBarrierIdx = i;
    }
  }

  const liveBusReplyIds = new Set<string>();
  for (let i = 0; i < projectedSegs.length; i++) {
    const s = projectedSegs[i];
    if (s.kind !== 'busReply') continue;
    liveBusReplyIds.add(s.eventId);
    if (s.interrupted) st.interruptedHandledIds.add(s.eventId);

    if (hasNewPendingInput || i <= lastBarrierIdx || !isPacedConversationalBusSay(s)) {
      st.revealedIds.add(s.eventId);
      continue;
    }

    if (st.revealedIds.has(s.eventId) || st.queue.includes(s.eventId)) {
      continue;
    }

    const canRevealImmediately =
      st.queue.length === 0 &&
      (st.lastRevealAt <= 0 || nowMs - st.lastRevealAt >= LIVE_SAY_PACE_MS);
    if (canRevealImmediately) {
      st.revealedIds.add(s.eventId);
      st.lastRevealAt = nowMs;
    } else {
      st.queue.push(s.eventId);
      st.queuedAttemptId = lastAttempt.attemptId;
    }
  }

  if (hasNewPendingInput && st.queue.length > 0) {
    flushAllQueued(st);
  }

  if (st.queue.length > 0) {
    st.queue = st.queue.filter((id) => liveBusReplyIds.has(id) && !st.revealedIds.has(id));
    if (st.queue.length === 0) {
      st.queuedAttemptId = '';
    }
  }

  if (st.queue.length === 0) {
    return { hiddenSayEventIds: EMPTY_HIDDEN_SAY_IDS, isPacingSay: false };
  }
  return {
    hiddenSayEventIds: new Set<string>(st.queue),
    isPacingSay: true,
  };
}

export function advanceLiveSayPacerOneBeat(st: LiveSayPacerState, nowMs: number): boolean {
  if (st.queue.length === 0) return false;
  const nextId = st.queue.shift();
  if (!nextId) return false;
  st.revealedIds.add(nextId);
  st.lastRevealAt = nowMs;
  if (st.queue.length === 0) {
    st.queuedAttemptId = '';
  }
  return true;
}

export interface LiveSayPacerHookResult {
  hiddenSayEventIds: ReadonlySet<string>;
  isPacingSay: boolean;
  tailRawRev: number;
  paceRev: number;
}

export function useLiveSayPacer(params: {
  taskId: string;
  tl: TaskTimelineResponse;
  qc: QueryClient;
}): LiveSayPacerHookResult {
  const { taskId, tl, qc } = params;
  const stateRef = useRef<LiveSayPacerState | null>(null);
  if (!stateRef.current || stateRef.current.taskId !== taskId) {
    stateRef.current = createLiveSayPacerState(taskId);
  }

  const [tailRawRev, setTailRawRev] = useState(0);
  const [paceRev, setPaceRev] = useState(0);
  const lastAttemptId = tl.attempts[tl.attempts.length - 1]?.attemptId ?? '';

  useEffect(() => {
    if (!lastAttemptId) return;
    return qc.getQueryCache().subscribe((ev) => {
      if (ev.type !== 'updated' && ev.type !== 'removed') return;
      const key = ev.query?.queryKey;
      if (!Array.isArray(key) || key[0] !== 'attempt-raw' || key[1] !== lastAttemptId) return;
      setTailRawRev((n) => n + 1);
    });
  }, [qc, lastAttemptId]);

  const { hiddenSayEventIds, isPacingSay } = useMemo(() => {
    const st = stateRef.current!;
    const getRawEvents = (aid: string) =>
      qc.getQueryData<EventRecord[]>(['attempt-raw', aid]) ?? tl.recentAttemptRaw?.[aid];
    return reconcileLiveSayPacerState(st, tl, getRawEvents, Date.now());
  }, [taskId, tl, qc, tailRawRev, paceRev]);

  useEffect(() => {
    const st = stateRef.current;
    if (!st || st.queue.length === 0) return;
    const elapsed = st.lastRevealAt > 0 ? Math.max(0, Date.now() - st.lastRevealAt) : 0;
    const delayMs = Math.max(16, LIVE_SAY_PACE_MS - elapsed);
    const timer = setTimeout(() => {
      if (stateRef.current === st && advanceLiveSayPacerOneBeat(st, Date.now())) {
        setPaceRev((n) => n + 1);
      }
    }, delayMs);
    return () => clearTimeout(timer);
  }, [taskId, isPacingSay, paceRev, tailRawRev, tl]);

  return {
    hiddenSayEventIds,
    isPacingSay,
    tailRawRev,
    paceRev,
  };
}
