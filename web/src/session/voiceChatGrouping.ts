import { useEffect, useMemo, useRef, type PointerEvent as ReactPointerEvent } from 'react';
import type {
  AttemptView,
  ChildResultMeta,
  EventRecord,
  PendingInput,
  TaskTimelineResponse,
} from '../generated/protocol';
import { PA_PROJECT_ID, isAttemptLive } from '../lib/format';
import {
  buildSegments,
  mergeTurnSegmentEvents,
  projectTurnMessages,
  selectTurnReply,
  type Segment,
} from '../lib/segments';
import {
  isBusOrSystemWakeup,
  isDelegatedInitialAttempt,
  isNonHumanWakeupAttempt,
} from '../lib/wakeup';
import { stripChildReceiptLinesFromMixedWakeup } from './CommRails';

export const LONG_PRESS_DELAY_MS = 420;
export const LONG_PRESS_MOVE_THRESHOLD_PX = 8;

const INTERACTIVE_TARGET_SELECTOR =
  'button, a, input, textarea, select, label, summary, [role="button"], [contenteditable="true"]';

function isSilentPrewarmReplyText(text: string): boolean {
  const t = text.trim();
  return t === '' || t === 'Done.' || t === 'Done';
}

function eventTextNonSilent(ev: EventRecord): boolean {
  const p = ev.payload ?? {};
  const source = typeof p.source === 'string' ? p.source : '';
  if (source === 'bus_say') {
    const body = typeof p.body === 'string' ? p.body : typeof p.text === 'string' ? p.text : '';
    const detail = typeof p.detail === 'string' ? p.detail : '';
    const spoken = typeof p.spoken === 'string' ? p.spoken : '';
    return Boolean(body.trim() || detail.trim() || spoken.trim());
  }
  const messages = Array.isArray(p.messages) ? p.messages : [];
  for (const m of messages) {
    if (!m || typeof m !== 'object') continue;
    const rec = m as Record<string, unknown>;
    if (rec.kind === 'thought' || rec.kind === 'tool_call' || rec.kind === 'tool_result') continue;
    const txt = typeof rec.text === 'string' ? rec.text : typeof rec.body === 'string' ? rec.body : '';
    if (!isSilentPrewarmReplyText(txt)) return true;
  }
  const direct = typeof p.text === 'string' ? p.text : typeof p.body === 'string' ? p.body : '';
  return !isSilentPrewarmReplyText(direct);
}

/**
 * Reports whether a `voice_prewarm` attempt already has any user-visible evidence
 * (prompt, injected human input, bus_say / non-"Done." prose, delivery, folder changes, or approval).
 */
export function hasVoicePrewarmVisibleEvidence(
  attempt: AttemptView,
  tl: TaskTimelineResponse,
  rawEvents?: readonly EventRecord[],
): boolean {
  if ((attempt.promptText ?? '').trim() !== '') return true;
  if (attempt.outputDeliveryId) return true;
  if ((attempt.folderChanges?.files?.length ?? 0) > 0) return true;
  if (tl.inTurnInputs?.some((inp) => inp.attemptId === attempt.attemptId)) return true;
  if (tl.approvals.some((ap) => ap.attemptId === attempt.attemptId)) return true;
  if (tl.deliveries.some((d) => d.attemptId === attempt.attemptId)) return true;
  for (const ev of tl.events) {
    if (ev.attemptId !== attempt.attemptId) continue;
    if (ev.kind === 'attempt.input_injected' || ev.kind === 'delivery.published') return true;
    if (ev.kind === 'acp.message_batch' && eventTextNonSilent(ev)) return true;
  }
  if (rawEvents) {
    for (const ev of rawEvents) {
      if (ev.attemptId && ev.attemptId !== attempt.attemptId) continue;
      if (ev.kind === 'attempt.input_injected') return true;
      if (ev.kind === 'acp.message_batch' && eventTextNonSilent(ev)) return true;
    }
  }
  return false;
}

/**
 * Reports whether a `voice_prewarm` attempt is a confirmed empty standby shell that must be hidden.
 * For terminal historical attempts whose raw stream has not finished loading (`rawComplete === false`),
 * returns `false` until raw hydration completes so real historical `bus_say` replies are never masked.
 */
export function isEmptyVoicePrewarmAttempt(
  attempt: AttemptView,
  tl: TaskTimelineResponse,
  rawEvents?: readonly EventRecord[],
  rawComplete = true,
): boolean {
  if (attempt.triggerKind !== 'voice_prewarm') return false;
  if (hasVoicePrewarmVisibleEvidence(attempt, tl, rawEvents)) return false;
  if (!isAttemptLive(attempt.state) && !rawComplete) return false;
  return true;
}

/** True when a turn itself originated from voice (attempt.voiceMode, voice_prewarm, or voice in-turn inputs). */
export function isNativeVoiceTurn(
  attempt: Pick<AttemptView, 'voiceMode' | 'triggerKind'>,
  segs: readonly Segment[],
): boolean {
  if (attempt.voiceMode) return true;
  if (attempt.triggerKind === 'voice_prewarm') return true;
  return segs.some((s) => s.kind === 'input' && s.input.voiceMode === true);
}

/** True when a turn participates in voice conversation mode (regardless of PA vs standard session). */
export function isVoiceTurnContext(
  attempt: Pick<AttemptView, 'voiceMode' | 'triggerKind'>,
  segs: readonly Segment[],
  voiceCallActiveForTask = false,
): boolean {
  return voiceCallActiveForTask || isNativeVoiceTurn(attempt, segs);
}

/** True for non-PA turns that render in Voice C2C mode (hidden inline reasoning + on-demand Run Inspector). */
export function isVoiceC2CTurn(
  attempt: Pick<AttemptView, 'voiceMode' | 'triggerKind'>,
  segs: readonly Segment[],
  opts: { isPA?: boolean; voiceCallActiveForTask?: boolean } = {},
): boolean {
  if (opts.isPA) return false;
  return isVoiceTurnContext(attempt, segs, Boolean(opts.voiceCallActiveForTask));
}

export interface TurnPromptClassification {
  isPA: boolean;
  isPureChildResultTurn: boolean;
  isChildResult: boolean;
  isPAChildResult: boolean;
  attemptChildResults: ChildResultMeta[];
  turnChildResults: ChildResultMeta[];
  hasChildResults: boolean;
  isVoicePrewarm: boolean;
  showNonReceiptPrompt: boolean;
  effectivePromptText: string;
  isBusWakeup: boolean;
  isNonHumanWakeup: boolean;
  isDelegatedInitial: boolean;
  delegatedFromId: string;
  delegatedRelation: string;
  hasInitialHumanBubble: boolean;
}

/**
 * Single source of truth for attempt prompt ownership & wakeup classification,
 * shared between `Turn.tsx` rendering and timeline quote indexing.
 */
export function classifyTurnPrompt(
  attempt: AttemptView,
  tl: TaskTimelineResponse,
  resolvedPromptText?: string,
): TurnPromptClassification {
  const isPA = tl.task.projectId === PA_PROJECT_ID;
  const isPureChildResultTurn = attempt.triggerKind === 'child_result';
  const attemptChildResults: ChildResultMeta[] =
    attempt.childResults && attempt.childResults.length > 0
      ? attempt.childResults
      : attempt.childResult
        ? [attempt.childResult]
        : [];
  const isChildResult = isPureChildResultTurn || attemptChildResults.length > 0;
  const isPAChildResult = isPA && isChildResult;
  const turnChildResults = isPA ? [] : attemptChildResults;
  const hasChildResults = turnChildResults.length > 0;
  const isVoicePrewarm = attempt.triggerKind === 'voice_prewarm';
  const promptText = resolvedPromptText ?? (attempt.promptText?.trim() ?? '');
  const hideEmptyVoicePrewarmPrompt =
    isVoicePrewarm &&
    !promptText &&
    !(attempt.attachments && attempt.attachments.length > 0) &&
    !(attempt.refTasks && attempt.refTasks.length > 0);
  const showNonReceiptPrompt = !hideEmptyVoicePrewarmPrompt && (isPA || !isPureChildResultTurn);
  const effectivePromptText =
    !isPA && hasChildResults && !isPureChildResultTurn
      ? stripChildReceiptLinesFromMixedWakeup(promptText)
      : promptText;

  let delegatedFromId = '';
  let delegatedRelation = '';
  if (!isPureChildResultTurn) {
    delegatedFromId = attempt.delegatedFromTaskId ?? '';
    delegatedRelation = attempt.delegatedRelation ?? '';
    if (!delegatedFromId) {
      const matchEv = tl.events.find((e) => {
        if (e.kind === 'attempt.started' && e.attemptId === attempt.attemptId) {
          return typeof e.payload?.delegatedFromTaskId === 'string' && e.payload.delegatedFromTaskId.length > 0;
        }
        if (e.kind === 'queue.updated' && e.payload?.dispatchedAttemptId === attempt.attemptId) {
          return typeof e.payload?.delegatedFromTaskId === 'string' && e.payload.delegatedFromTaskId.length > 0;
        }
        return false;
      });
      delegatedFromId = typeof matchEv?.payload?.delegatedFromTaskId === 'string' ? matchEv.payload.delegatedFromTaskId : '';
      delegatedRelation = typeof matchEv?.payload?.delegatedRelation === 'string' ? matchEv.payload.delegatedRelation : '';
    }
  }

  const isBusWakeup = isBusOrSystemWakeup(attempt, effectivePromptText);
  const isNonHumanWakeup = isNonHumanWakeupAttempt(attempt, effectivePromptText);
  const isDelegatedInitial = isDelegatedInitialAttempt(attempt, effectivePromptText);
  const hasInitialHumanBubble =
    !isPAChildResult &&
    showNonReceiptPrompt &&
    !(!isPA && Boolean(delegatedFromId)) &&
    !isBusWakeup &&
    !isDelegatedInitial;

  return {
    isPA,
    isPureChildResultTurn,
    isChildResult,
    isPAChildResult,
    attemptChildResults,
    turnChildResults,
    hasChildResults,
    isVoicePrewarm,
    showNonReceiptPrompt,
    effectivePromptText,
    isBusWakeup,
    isNonHumanWakeup,
    isDelegatedInitial,
    delegatedFromId,
    delegatedRelation,
    hasInitialHumanBubble,
  };
}

/** Shared attempt segment + reply projection used by `Turn.tsx` and quote index building. */
export function projectAttemptSegments(
  attempt: AttemptView,
  tl: TaskTimelineResponse,
  rawEvents: readonly EventRecord[] | undefined,
  cls: Pick<TurnPromptClassification, 'isPA' | 'isNonHumanWakeup'>,
): {
  segs: Segment[];
  turnReply: Extract<Segment, { kind: 'msg' | 'busReply' }> | undefined;
  projectedSegs: Segment[];
} {
  const live = isAttemptLive(attempt.state);
  const baseRaw =
    rawEvents && rawEvents.length > 0
      ? rawEvents
      : tl.events.filter((e) => e.attemptId === attempt.attemptId && e.kind === 'acp.message_batch');
  const segs = buildSegments(
    mergeTurnSegmentEvents(baseRaw, tl.events, attempt.attemptId),
    tl.inTurnInputs?.filter((input) => input.attemptId === attempt.attemptId),
  );
  const replyEventId = tl.replyEventIds?.[attempt.attemptId];
  const turnReply = selectTurnReply(segs, live, replyEventId);
  const projectedSegs = projectTurnMessages(segs, turnReply, live, {
    isPA: cls.isPA,
    isNonHumanWakeup: cls.isNonHumanWakeup,
    isSubscribedWakeup: attempt.turnPresenceMode === 'subscribed_wakeup',
  });
  return { segs, turnReply, projectedSegs };
}

export function isVoicePendingInject(item: PendingInput, busy: boolean): boolean {
  return (
    busy &&
    item.source === 'human' &&
    item.kind === 'followup' &&
    item.payload?.mode === 'inject'
  );
}

export function isVoicePendingSteeringInFlight(item: PendingInput, busy: boolean): boolean {
  return (
    isVoicePendingInject(item, busy) &&
    typeof item.payload?.steeringInFlightAttemptId === 'string' &&
    item.payload.steeringInFlightAttemptId.trim() !== ''
  );
}

function hasNonEmptyTextSelection(): boolean {
  if (typeof window === 'undefined' || typeof window.getSelection !== 'function') return false;
  return Boolean(window.getSelection()?.toString().trim());
}

export interface LongPressHandlers {
  onPointerDown?: (e: ReactPointerEvent<HTMLElement>) => void;
  onPointerMove?: (e: ReactPointerEvent<HTMLElement>) => void;
  onPointerUp?: (e: ReactPointerEvent<HTMLElement>) => void;
  onPointerCancel?: (e: ReactPointerEvent<HTMLElement>) => void;
  onPointerLeave?: (e: ReactPointerEvent<HTMLElement>) => void;
}

/**
 * Attaches a 420ms long-press gesture handler to assistant `Say` bubbles in Voice C2C turns
 * to open the right-dock Run Inspector without interfering with clicks, drags (>8px),
 * right-clicks, interactive controls, or text selection.
 */
export function useLongPressInspect(
  onTrigger?: () => void,
  delayMs = LONG_PRESS_DELAY_MS,
): LongPressHandlers {
  const triggerRef = useRef(onTrigger);
  triggerRef.current = onTrigger;

  const stateRef = useRef<{
    timer: ReturnType<typeof setTimeout> | null;
    pointerId: number | null;
    startX: number;
    startY: number;
  }>({ timer: null, pointerId: null, startX: 0, startY: 0 });

  const cancel = () => {
    const st = stateRef.current;
    if (st.timer !== null) {
      clearTimeout(st.timer);
      st.timer = null;
    }
    st.pointerId = null;
  };

  useEffect(() => cancel, []);

  return useMemo<LongPressHandlers>(() => {
    if (!onTrigger) return {};
    return {
      onPointerDown: (e: ReactPointerEvent<HTMLElement>) => {
        if (e.button !== 0) return;
        const target = e.target as Element | null;
        if (target && typeof target.closest === 'function' && target.closest(INTERACTIVE_TARGET_SELECTOR)) {
          return;
        }
        cancel();
        stateRef.current.pointerId = e.pointerId;
        stateRef.current.startX = e.clientX;
        stateRef.current.startY = e.clientY;
        stateRef.current.timer = setTimeout(() => {
          stateRef.current.timer = null;
          stateRef.current.pointerId = null;
          if (hasNonEmptyTextSelection()) return;
          triggerRef.current?.();
        }, delayMs);
      },
      onPointerMove: (e: ReactPointerEvent<HTMLElement>) => {
        const st = stateRef.current;
        if (st.timer === null) return;
        if (st.pointerId && e.pointerId && e.pointerId !== st.pointerId) return;
        const dx = e.clientX - st.startX;
        const dy = e.clientY - st.startY;
        if (Math.hypot(dx, dy) > LONG_PRESS_MOVE_THRESHOLD_PX) {
          cancel();
        }
      },
      onPointerUp: (e: ReactPointerEvent<HTMLElement>) => {
        const st = stateRef.current;
        if (st.pointerId && e.pointerId && e.pointerId !== st.pointerId) return;
        cancel();
      },
      onPointerCancel: () => cancel(),
      onPointerLeave: () => cancel(),
    };
  }, [Boolean(onTrigger), delayMs]);
}
