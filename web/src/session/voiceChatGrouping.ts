import { useEffect, useMemo, useRef, type PointerEvent as ReactPointerEvent } from 'react';
import type {
  AttemptView,
  ChildResultMeta,
  EventRecord,
  InTurnInput,
  PendingInput,
  PromptAttachment,
  TaskTimelineResponse,
} from '../generated/protocol';
import { PA_PROJECT_ID, isAttemptLive } from '../lib/format';
import { extractPromptAttachments } from '../lib/mediaUpload';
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

/** Joins consecutive voice clauses with natural newlines, skipping blank segments. */
export function joinVoiceClauses(parts: readonly string[]): string {
  return parts
    .map((p) => p.trim())
    .filter((p) => p.length > 0)
    .join('\n');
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

/** True for non-PA turns that render in Voice C2C mode (hidden inline reasoning + single growing bubbles). */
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
 * shared between `Turn.tsx` rendering and `partitionPendingVoiceInputs` queue fusion.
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

/** Shared attempt segment + reply projection used by both `Turn.tsx` and queue partitioning. */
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

export interface CoalescedVoiceInputGroup {
  kind: 'voiceInputGroup';
  key: string;
  inputIds: string[];
  body: string;
  createdAt: number;
  voiceOrigin: boolean;
  hasFusedPending: boolean;
  fusedPending: PendingInput[];
  mechanism?: string;
}

export type RenderableSegment = Segment | CoalescedVoiceInputGroup;

export interface VoiceTimelinePlanInput {
  projectedSegs: readonly Segment[];
  isVoiceChat: boolean;
  hasInitialHumanBubble: boolean;
  initialPromptText: string;
  initialStartedAt: number;
  initialVoiceMode: boolean;
  fusedPendingInputs: readonly PendingInput[];
}

export interface VoiceTimelinePlan {
  initialBubbleText: string;
  initialAbsorbedInputIds: string[];
  initialBubbleTime: number;
  initialVoiceOrigin: boolean;
  initialHasFusedPending: boolean;
  initialFusedPending: PendingInput[];
  renderSegs: RenderableSegment[];
}

/**
 * Deterministically coalesces consecutive human voice inputs (ignoring hidden `work` segments
 * between clauses) into a single growing bubble per human conversational beat, and optionally
 * fuses trailing unconsumed `voiceMode` pending inputs onto the turn's open trailing bubble.
 */
export function buildVoiceTimelinePlan({
  projectedSegs,
  isVoiceChat,
  hasInitialHumanBubble,
  initialPromptText,
  initialStartedAt,
  initialVoiceMode,
  fusedPendingInputs,
}: VoiceTimelinePlanInput): VoiceTimelinePlan {
  if (!isVoiceChat && fusedPendingInputs.length === 0) {
    return {
      initialBubbleText: initialPromptText,
      initialAbsorbedInputIds: [],
      initialBubbleTime: initialStartedAt,
      initialVoiceOrigin: initialVoiceMode,
      initialHasFusedPending: false,
      initialFusedPending: [],
      renderSegs: projectedSegs as RenderableSegment[],
    };
  }

  const absorbedInputs: InTurnInput[] = [];
  const absorbedSegKeys = new Set<string>();
  if (hasInitialHumanBubble) {
    for (const s of projectedSegs) {
      if (s.kind === 'work') continue;
      if (s.kind === 'input') {
        absorbedInputs.push(s.input);
        absorbedSegKeys.add(s.key);
        continue;
      }
      break;
    }
  }

  const initialParts: string[] = [initialPromptText, ...absorbedInputs.map((x) => x.body)];
  const initialAbsorbedInputIds: string[] = absorbedInputs.map((x) => x.inputId);
  let initialVoiceOrigin = initialVoiceMode || absorbedInputs.some((x) => x.voiceMode === true);
  let initialBubbleTime =
    absorbedInputs.length > 0 ? absorbedInputs[absorbedInputs.length - 1].createdAt : initialStartedAt;
  let initialHasFusedPending = false;
  let initialFusedPending: PendingInput[] = [];

  const renderSegs: RenderableSegment[] = [];
  let activeGroup: CoalescedVoiceInputGroup | null = null;
  let hasNonWorkAfterInitial = false;

  for (const s of projectedSegs) {
    if (absorbedSegKeys.has(s.key)) continue;
    if (s.kind === 'work') {
      renderSegs.push(s);
      continue;
    }
    hasNonWorkAfterInitial = true;
    if (s.kind === 'input') {
      if (activeGroup) {
        activeGroup.body = joinVoiceClauses([activeGroup.body, s.input.body]);
        activeGroup.inputIds.push(s.input.inputId);
        activeGroup.createdAt = s.input.createdAt || activeGroup.createdAt;
        activeGroup.voiceOrigin = activeGroup.voiceOrigin || Boolean(s.input.voiceMode);
      } else {
        activeGroup = {
          kind: 'voiceInputGroup',
          key: s.key,
          inputIds: [s.input.inputId],
          body: s.input.body.trim(),
          createdAt: s.input.createdAt,
          voiceOrigin: Boolean(s.input.voiceMode),
          hasFusedPending: false,
          fusedPending: [],
          mechanism: s.input.mechanism,
        };
        renderSegs.push(activeGroup);
      }
      continue;
    }
    activeGroup = null;
    renderSegs.push(s);
  }

  if (fusedPendingInputs.length > 0) {
    if (activeGroup) {
      activeGroup.body = joinVoiceClauses([activeGroup.body, ...fusedPendingInputs.map((p) => p.body)]);
      activeGroup.inputIds.push(...fusedPendingInputs.map((p) => p.inputId));
      activeGroup.createdAt =
        fusedPendingInputs[fusedPendingInputs.length - 1].createdAt || activeGroup.createdAt;
      activeGroup.voiceOrigin = true;
      activeGroup.hasFusedPending = true;
      activeGroup.fusedPending = [...fusedPendingInputs];
    } else if (hasInitialHumanBubble && !hasNonWorkAfterInitial) {
      initialParts.push(...fusedPendingInputs.map((p) => p.body));
      initialAbsorbedInputIds.push(...fusedPendingInputs.map((p) => p.inputId));
      initialBubbleTime =
        fusedPendingInputs[fusedPendingInputs.length - 1].createdAt || initialBubbleTime;
      initialVoiceOrigin = true;
      initialHasFusedPending = true;
      initialFusedPending = [...fusedPendingInputs];
    }
  }

  return {
    initialBubbleText: joinVoiceClauses(initialParts),
    initialAbsorbedInputIds,
    initialBubbleTime,
    initialVoiceOrigin,
    initialHasFusedPending,
    initialFusedPending,
    renderSegs,
  };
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

/** Filters a voice pending group down to concrete items eligible for steer/edit/delete actions. */
export function resolveActionableVoicePendingItems(
  items: readonly PendingInput[],
  busy: boolean,
): PendingInput[] {
  return items.filter(
    (it) => !it.inputId.startsWith('optimistic-') && !isVoicePendingSteeringInFlight(it, busy),
  );
}

export function isCoalesceableVoicePendingItem(
  item: PendingInput,
  editingId: string | null,
): boolean {
  const delegatedFromId =
    typeof item.payload?.delegatedFromTaskId === 'string' ? item.payload.delegatedFromTaskId : '';
  return (
    item.source === 'human' &&
    !delegatedFromId &&
    item.payload?.voiceMode === true &&
    editingId !== item.inputId
  );
}

export interface PartitionPendingVoiceInputsParams {
  tl: TaskTimelineResponse;
  lastAttempt?: AttemptView;
  lastAttemptHidden: boolean;
  lastAttemptRaw?: readonly EventRecord[];
  pendingInputs: readonly PendingInput[];
  editingId: string | null;
  voiceCallActiveForTask: boolean;
}

/**
 * Splits `pendingInputs` into:
 * - `fusedForLastTurn`: leading consecutive unconsumed voice items that fuse directly onto the
 *   latest live turn's open human voice bubble (no assistant reply after that bubble);
 * - `remainingPendingInputs`: everything still rendered by `<QueueBubbles>`.
 */
export function partitionPendingVoiceInputs({
  tl,
  lastAttempt,
  lastAttemptHidden,
  lastAttemptRaw,
  pendingInputs,
  editingId,
  voiceCallActiveForTask,
}: PartitionPendingVoiceInputsParams): {
  fusedForLastTurn: PendingInput[];
  remainingPendingInputs: PendingInput[];
} {
  if (
    pendingInputs.length === 0 ||
    !lastAttempt ||
    lastAttemptHidden ||
    !isAttemptLive(lastAttempt.state)
  ) {
    return { fusedForLastTurn: [], remainingPendingInputs: [...pendingInputs] };
  }

  const cls = classifyTurnPrompt(lastAttempt, tl);
  const { projectedSegs } = projectAttemptSegments(lastAttempt, tl, lastAttemptRaw, cls);

  let lastBubbleState: 'none' | 'human_voice' | 'human_typed' | 'assistant' = 'none';
  if (cls.hasInitialHumanBubble) {
    lastBubbleState = lastAttempt.voiceMode || voiceCallActiveForTask ? 'human_voice' : 'human_typed';
  }
  for (const s of projectedSegs) {
    if (s.kind === 'work') continue;
    if (s.kind === 'input') {
      const isVoiceInput =
        s.input.voiceMode === true ||
        voiceCallActiveForTask ||
        Boolean(lastAttempt.voiceMode) ||
        lastAttempt.triggerKind === 'voice_prewarm';
      lastBubbleState = isVoiceInput ? 'human_voice' : 'human_typed';
    } else if (s.kind === 'busReply' || s.kind === 'msg') {
      lastBubbleState = 'assistant';
    } else {
      lastBubbleState = 'none';
    }
  }

  if (lastBubbleState !== 'human_voice') {
    return { fusedForLastTurn: [], remainingPendingInputs: [...pendingInputs] };
  }

  const fusedForLastTurn: PendingInput[] = [];
  let splitIdx = 0;
  for (; splitIdx < pendingInputs.length; splitIdx++) {
    const item = pendingInputs[splitIdx];
    if (!isCoalesceableVoicePendingItem(item, editingId)) break;
    if (item.payload?.mode === 'queue') break;
    if (extractPromptAttachments(item.payload).length > 0) break;
    if (!item.body.trim()) break;
    fusedForLastTurn.push(item);
  }

  return {
    fusedForLastTurn,
    remainingPendingInputs: pendingInputs.slice(splitIdx),
  };
}

export type QueueBubbleEntry =
  | { kind: 'single'; item: PendingInput; index: number }
  | {
      kind: 'voiceGroup';
      items: PendingInput[];
      firstIndex: number;
      body: string;
      attachments: PromptAttachment[];
    };

/** Groups consecutive non-editing `voiceMode` pending inputs into single solid bubbles in QueueBubbles. */
export function groupQueueVoiceBubbles(
  items: readonly PendingInput[],
  editingId: string | null,
): QueueBubbleEntry[] {
  const entries: QueueBubbleEntry[] = [];
  for (let i = 0; i < items.length; i++) {
    const item = items[i];
    if (!isCoalesceableVoicePendingItem(item, editingId)) {
      entries.push({ kind: 'single', item, index: i });
      continue;
    }
    const atts = extractPromptAttachments(item.payload);
    const prev = entries[entries.length - 1];
    if (prev && prev.kind === 'voiceGroup') {
      prev.items.push(item);
      prev.body = joinVoiceClauses([prev.body, item.body]);
      if (atts.length > 0) prev.attachments.push(...atts);
    } else {
      entries.push({
        kind: 'voiceGroup',
        items: [item],
        firstIndex: i,
        body: item.body.trim(),
        attachments: [...atts],
      });
    }
  }
  return entries;
}

/**
 * Reorders visible `QueueBubbles` entries against the full pending queue, keeping fused
 * voice items pinned in their original positions so `api.reorderQueue` never pushes omitted
 * fused items to the tail.
 */
export function computeReorderedPendingIds(
  entries: readonly QueueBubbleEntry[],
  fullItems: readonly PendingInput[],
  entryIndex: number,
  direction: 'up' | 'down',
): string[] | null {
  const targetIndex = direction === 'up' ? entryIndex - 1 : entryIndex + 1;
  if (entryIndex < 0 || targetIndex < 0 || targetIndex >= entries.length) return null;

  const reorderedEntries = [...entries];
  [reorderedEntries[entryIndex], reorderedEntries[targetIndex]] = [
    reorderedEntries[targetIndex],
    reorderedEntries[entryIndex],
  ];

  const entryIds = (entry: QueueBubbleEntry): string[] =>
    entry.kind === 'single' ? [entry.item.inputId] : entry.items.map((x) => x.inputId);

  const visibleIdSet = new Set(entries.flatMap(entryIds));
  const nextVisibleIds = reorderedEntries
    .flatMap(entryIds)
    .filter((id) => !id.startsWith('optimistic-'));

  const result: string[] = [];
  let visCursor = 0;
  for (const item of fullItems) {
    if (item.inputId.startsWith('optimistic-')) continue;
    if (visibleIdSet.has(item.inputId)) {
      if (visCursor < nextVisibleIds.length) {
        result.push(nextVisibleIds[visCursor++]);
      }
    } else {
      result.push(item.inputId);
    }
  }
  while (visCursor < nextVisibleIds.length) {
    result.push(nextVisibleIds[visCursor++]);
  }
  return result;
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
