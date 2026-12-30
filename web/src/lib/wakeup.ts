import type { AttemptView, ChildResultMeta, EventRecord, TaskTimelineResponse } from '../generated/protocol.ts';
import { isApprovalTerminal } from './approvalCache.ts';
import { PA_PROJECT_ID, isAttemptLive } from './format.ts';
import { buildSegments, mergeTurnSegmentEvents, selectTurnReply } from './segments.ts';

/** Parses a leading `[Bus Wakeup · <reason>]` or `[Bus Spawn · <reason>]` header if present. */
export function parseBusWakePrompt(raw?: string): { reason: string; matched: boolean } {
  const text = (raw ?? '').trim();
  const match = text.match(/^\[Bus (?:Wakeup|Spawn)(?:\s*[·:-]\s*([^\]]+))?\]/i);
  if (!match) return { reason: '', matched: false };
  return { reason: (match[1] ?? '').trim(), matched: true };
}

/** Reports whether an attempt was triggered by a bus or system wakeup (excluding manual imports and pure child results). */
export function isBusOrSystemWakeup(attempt: AttemptView, promptText?: string): boolean {
  if (attempt.triggerKind === 'manual_import') return false;
  if (attempt.busWakeReason?.trim() || attempt.busWakeTicketId?.trim()) return true;
  const raw = promptText ?? attempt.promptText ?? '';
  if (parseBusWakePrompt(raw).matched) return true;
  if (attempt.initiatorActorKind === 'system' && attempt.triggerKind !== 'child_result') return true;
  return false;
}

/** Reports whether an attempt was initiated without a human present (wakeup, child receipt, or delegated run). */
export function isNonHumanWakeupAttempt(attempt: AttemptView, promptText?: string): boolean {
  if (attempt.triggerKind === 'manual_import') return false;
  if (attempt.triggerKind === 'child_result') return true;
  if (attempt.childResult || (attempt.childResults && attempt.childResults.length > 0)) return true;
  if (isBusOrSystemWakeup(attempt, promptText)) return true;
  if (attempt.initiatorActorKind && attempt.initiatorActorKind !== 'human') return true;
  return false;
}

/** Reports whether an attempt is a non-human delegated/assigned initial turn (e.g. child task or PA dispatch). */
export function isDelegatedInitialAttempt(attempt: AttemptView, promptText?: string): boolean {
  if (attempt.triggerKind === 'manual_import' || attempt.triggerKind === 'child_result') return false;
  if (isBusOrSystemWakeup(attempt, promptText)) return false;
  return Boolean(attempt.initiatorActorKind && attempt.initiatorActorKind !== 'human');
}

/** Maps a bus wake reason to its concise Chinese rail label. */
export function wakeupReasonLabel(reason?: string): string {
  const r = (reason ?? '').trim().toLowerCase();
  if (!r) return '事件唤醒';
  if (r === 'child_result') return '后台回传';
  if (r.includes('timer') || r.includes('schedule') || r.includes('cron')) return '定时唤醒';
  if (r.includes('wake_gate') || r.includes('gate') || r.includes('barrier')) return '门闩唤醒';
  if (r.includes('feed') || r.includes('rss') || r.includes('sub') || r.includes('topic')) return '订阅唤醒';
  if (r.includes('direct_message') || r.includes('message') || r.includes('mail') || r.includes('reply') || r.includes('mention')) {
    return '消息唤醒';
  }
  return '事件唤醒';
}

/**
 * Strips bus envelope headers, section boilerplate (`Direct messages:`), and `(msg_id=...)` noise
 * to produce a single-line summary for the collapsed WakeupRail and clean Markdown for expansion.
 */
export function cleanWakeupPrompt(raw?: string): { summary: string; bodyMd: string } {
  const text = (raw ?? '').trim();
  if (!text) return { summary: '', bodyMd: '' };

  const cleanedLines: string[] = [];
  let strippedHeader = false;
  for (const line of text.split('\n')) {
    const trimmed = line.trim();
    if (!strippedHeader && /^\[Bus (?:Wakeup|Spawn)[^\]]*\](?:\s*\[URGENT\])?$/i.test(trimmed)) {
      strippedHeader = true;
      continue;
    }
    if (/^(?:Direct messages|Subscribed feed alerts|Subscribed feeds|Feed items|Wakeup summary):$/i.test(trimmed)) {
      continue;
    }
    cleanedLines.push(line.replace(/\s*\(msg_id=[^)]+\)/gi, ''));
  }

  const bodyMd = cleanedLines
    .join('\n')
    .replace(/^\s*\n+/, '')
    .replace(/\n{3,}/g, '\n\n')
    .trim();

  let summary = '';
  for (const line of bodyMd.split('\n')) {
    const trimmed = line.trim();
    if (!trimmed || /^From:\s/i.test(trimmed)) continue;
    const stripped = trimmed
      .replace(/^[-*]\s+/, '')
      .replace(/^\[from\s+[^\]]+\]\s*/i, '')
      .replace(/^from\s+\S+(?:\s+\[urgent\])?\s*:\s*/i, '')
      .replace(/\s*\[(?:正文未自动注入|claim_check:[^\]]*)\]/gi, '')
      .replace(/^[#>*\s]+/, '')
      .replace(/[`*_~]/g, '')
      .trim();
    if (!stripped) continue;
    summary = stripped;
    break;
  }

  return { summary, bodyMd: bodyMd || text };
}

function isSilentPrewarmReplyText(text: string): boolean {
  const t = text.trim().toLowerCase();
  return t === '' || t === 'done' || t === 'done.';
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
 * Uses `attempt.replyKind` from Store when present for instant Frame-1 hiding; falls back to
 * `rawComplete` when `replyKind` is absent so real historical `bus_say` replies are never masked.
 */
export function isEmptyVoicePrewarmAttempt(
  attempt: AttemptView,
  tl: TaskTimelineResponse,
  rawEvents?: readonly EventRecord[],
  rawComplete = true,
): boolean {
  if (attempt.triggerKind !== 'voice_prewarm') return false;
  if (attempt.replyKind === 'bus_say' || attempt.replyKind === 'prose') return false;
  if (hasVoicePrewarmVisibleEvidence(attempt, tl, rawEvents)) return false;
  if (!isAttemptLive(attempt.state) && !rawComplete && attempt.replyKind !== 'none') return false;
  return true;
}

/** Reports whether an event list contains any `bus_say` message batch for the target attempt. */
export function hasBusSayEvent(events: readonly EventRecord[] | undefined, attemptId?: string): boolean {
  if (!events || events.length === 0) return false;
  return events.some(
    (ev) =>
      (!attemptId || ev.attemptId === attemptId) &&
      ev.kind === 'acp.message_batch' &&
      ev.payload?.source === 'bus_say',
  );
}

/**
 * Reports whether a completed Hebi8 (_pa) or subscribed_wakeup background attempt is a silent
 * check eligible for consecutive quiet folding: non-human wakeup, confirmed zero `bus_say`
 * (and, for `subscribed_wakeup`, zero substantive non-silent prose), no mid-turn human inputs,
 * no delegations, and no approvals or deliveries.
 */
export function isSilentBackgroundWakeupTurn(
  attempt: AttemptView,
  tl: TaskTimelineResponse,
  cachedRaw: readonly EventRecord[] | undefined,
  rawComplete?: boolean,
): boolean {
  const isPA = tl.task.projectId === PA_PROJECT_ID;
  const isSubscribedWakeup = attempt.turnPresenceMode === 'subscribed_wakeup';
  if (!isPA && !isSubscribedWakeup) return false;
  if (attempt.state !== 'succeeded' || isAttemptLive(attempt.state)) return false;
  if (!isNonHumanWakeupAttempt(attempt)) return false;

  if (attempt.replyKind === 'bus_say') return false;
  if (hasBusSayEvent(cachedRaw, attempt.attemptId) || hasBusSayEvent(tl.events, attempt.attemptId)) {
    return false;
  }
  if (!isPA && isSubscribedWakeup) {
    if (attempt.replyKind === 'prose') return false;
    const baseRaw =
      cachedRaw && cachedRaw.length > 0
        ? cachedRaw.filter((e) => !e.attemptId || e.attemptId === attempt.attemptId)
        : tl.events.filter((e) => e.attemptId === attempt.attemptId && e.kind === 'acp.message_batch');
    if (baseRaw.length > 0) {
      const segs = buildSegments(
        mergeTurnSegmentEvents(baseRaw, tl.events, attempt.attemptId),
        tl.inTurnInputs?.filter((inp) => inp.attemptId === attempt.attemptId),
      );
      if (selectTurnReply(segs, false)) return false;
    }
  }

  const isComplete =
    rawComplete === true ||
    attempt.replyKind !== undefined ||
    (rawComplete === undefined && tl.attemptRawComplete?.[attempt.attemptId] === true);
  if (!isComplete) return false;
  if ((tl.inTurnInputs ?? []).some((inp) => inp.attemptId === attempt.attemptId)) {
    return false;
  }
  if (
    tl.approvals.some(
      (ap) => ap.attemptId === attempt.attemptId && (ap.kind === 'acp_elicitation' || !isApprovalTerminal(ap.state)),
    )
  ) {
    return false;
  }
  if (attempt.outputDeliveryId || tl.deliveries.some((d) => d.attemptId === attempt.attemptId)) {
    return false;
  }
  if (attempt.folderChanges && attempt.folderChanges.files.length > 0) {
    return false;
  }
  if (
    !isPA &&
    (tl.events.some((e) => e.kind === 'delegation.sent' && e.attemptId === attempt.attemptId) ||
      (tl.children ?? []).some((c) => c.delegatedByAttemptId === attempt.attemptId))
  ) {
    return false;
  }
  return true;
}

/**
 * Indexes full unclipped `task.child_receipt` bodies from timeline events by childAttemptId,
 * (msgId, childTaskId), and msgId for reuse across Turn rails and Hebi8 Run Inspector.
 */
export function indexChildReceiptBodies(events: readonly EventRecord[]): Map<string, string> {
  const map = new Map<string, string>();
  for (const ev of events) {
    if (ev.kind !== 'task.child_receipt') continue;
    const p = (ev.payload ?? {}) as {
      msgId?: string;
      childAttemptId?: string;
      body?: string;
      bodiesByAttemptId?: Record<string, string>;
      bodiesByChildTaskId?: Record<string, string>;
      childResults?: ChildResultMeta[];
    };
    const body = typeof p.body === 'string' ? p.body.trim() : '';
    const msgId = typeof p.msgId === 'string' ? p.msgId : '';
    if (p.bodiesByAttemptId && typeof p.bodiesByAttemptId === 'object') {
      for (const [aid, b] of Object.entries(p.bodiesByAttemptId)) {
        if (aid && typeof b === 'string' && b.trim()) map.set(`att:${aid}`, b.trim());
      }
    }
    if (p.bodiesByChildTaskId && typeof p.bodiesByChildTaskId === 'object') {
      for (const [cid, b] of Object.entries(p.bodiesByChildTaskId)) {
        if (cid && typeof b === 'string' && b.trim() && msgId) {
          map.set(`msgTask:${msgId}:${cid}`, b.trim());
        }
      }
    }
    if (body) {
      if (typeof p.childAttemptId === 'string' && p.childAttemptId && !map.has(`att:${p.childAttemptId}`)) {
        map.set(`att:${p.childAttemptId}`, body);
      }
      if (msgId && (!Array.isArray(p.childResults) || p.childResults.length <= 1) && !map.has(`msg:${msgId}`)) {
        map.set(`msg:${msgId}`, body);
      }
    }
  }
  return map;
}

/** Resolves the best display body for a ChildResultMeta using indexed timeline receipts and summary fallbacks. */
export function resolveChildReceiptBody(
  cr: ChildResultMeta | null | undefined,
  receiptBodyByKey: ReadonlyMap<string, string>,
  fallbackText = '',
): string {
  if (cr?.childAttemptId && receiptBodyByKey.has(`att:${cr.childAttemptId}`)) {
    return receiptBodyByKey.get(`att:${cr.childAttemptId}`)!;
  }
  if (cr?.msgId && cr?.childTaskId && receiptBodyByKey.has(`msgTask:${cr.msgId}:${cr.childTaskId}`)) {
    return receiptBodyByKey.get(`msgTask:${cr.msgId}:${cr.childTaskId}`)!;
  }
  if (cr?.msgId && receiptBodyByKey.has(`msg:${cr.msgId}`)) {
    return receiptBodyByKey.get(`msg:${cr.msgId}`)!;
  }
  if (cr?.summary?.trim()) return cr.summary.trim();
  if (cr?.errorDetail?.trim()) return cr.errorDetail.trim();
  return fallbackText;
}

export interface StandaloneChildReceiptItem {
  key: string;
  createdAt: number;
  meta: ChildResultMeta;
  fullBody: string;
}

/** Partitions standalone `task.child_receipt` events not covered by attempt-owned receipts into chronological slots. */
export function partitionStandaloneChildReceipts(
  projectId: string,
  attempts: readonly AttemptView[],
  events: readonly EventRecord[],
): {
  standaloneReceiptsBeforeAttemptId: Map<string, StandaloneChildReceiptItem[]>;
  tailStandaloneReceipts: StandaloneChildReceiptItem[];
} {
  const before = new Map<string, StandaloneChildReceiptItem[]>();
  const tail: StandaloneChildReceiptItem[] = [];
  if (projectId === PA_PROJECT_ID) {
    return { standaloneReceiptsBeforeAttemptId: before, tailStandaloneReceipts: tail };
  }
  const coveredAttemptIds = new Set<string>();
  const coveredMsgTaskKeys = new Set<string>();
  for (const att of attempts) {
    const list =
      att.childResults && att.childResults.length > 0
        ? att.childResults
        : att.childResult
          ? [att.childResult]
          : [];
    for (const cr of list) {
      if (cr.childAttemptId) coveredAttemptIds.add(cr.childAttemptId);
      if (cr.msgId && cr.childTaskId) coveredMsgTaskKeys.add(`${cr.msgId}:${cr.childTaskId}`);
    }
  }
  const items: StandaloneChildReceiptItem[] = [];
  const seenKeys = new Set<string>();
  for (const ev of events) {
    if (ev.kind !== 'task.child_receipt') continue;
    const p = (ev.payload ?? {}) as {
      msgId?: string;
      body?: string;
      bodiesByAttemptId?: Record<string, string>;
      bodiesByChildTaskId?: Record<string, string>;
      childResult?: ChildResultMeta;
      childResults?: ChildResultMeta[];
    };
    const metas =
      Array.isArray(p.childResults) && p.childResults.length > 0
        ? p.childResults
        : p.childResult
          ? [p.childResult]
          : [];
    const fallbackBody = typeof p.body === 'string' ? p.body.trim() : '';
    for (let idx = 0; idx < metas.length; idx++) {
      const cr = metas[idx];
      if (!cr || !cr.childTaskId) continue;
      const msgId = cr.msgId || p.msgId || '';
      if (cr.childAttemptId && coveredAttemptIds.has(cr.childAttemptId)) continue;
      if (msgId && coveredMsgTaskKeys.has(`${msgId}:${cr.childTaskId}`)) continue;
      const dedupKey = cr.childAttemptId || `${ev.eventId}:${idx}`;
      if (seenKeys.has(dedupKey)) continue;
      seenKeys.add(dedupKey);
      const byAtt = cr.childAttemptId ? p.bodiesByAttemptId?.[cr.childAttemptId]?.trim() : '';
      const byTask = p.bodiesByChildTaskId?.[cr.childTaskId]?.trim() || '';
      const fullBody =
        byAtt ||
        byTask ||
        (metas.length === 1 && fallbackBody ? fallbackBody : '') ||
        cr.summary?.trim() ||
        cr.errorDetail?.trim() ||
        fallbackBody;
      items.push({
        key: dedupKey,
        createdAt: ev.createdAt,
        meta: msgId && !cr.msgId ? { ...cr, msgId } : cr,
        fullBody,
      });
    }
  }
  for (const item of items) {
    const nextAtt = attempts.find((a) => a.startedAt > item.createdAt);
    if (nextAtt) {
      const list = before.get(nextAtt.attemptId) ?? [];
      list.push(item);
      before.set(nextAtt.attemptId, list);
    } else {
      tail.push(item);
    }
  }
  return { standaloneReceiptsBeforeAttemptId: before, tailStandaloneReceipts: tail };
}

/**
 * Returns up to `limit` tail attempts that are visible conversation turns (excluding folded silent
 * background patrols and confirmed-empty `voice_prewarm` standby shells), matching Store `InlineRecentRaw`.
 */
export function selectVisibleTailAttempts(
  tl: TaskTimelineResponse | undefined,
  limit: number,
  getCachedRaw?: (attemptId: string) => readonly EventRecord[] | undefined,
): AttemptView[] {
  const attempts = tl?.attempts;
  if (!tl || !attempts || attempts.length === 0 || limit <= 0) return [];
  const selected: AttemptView[] = [];
  for (let i = attempts.length - 1; i >= 0 && selected.length < limit; i--) {
    const a = attempts[i];
    const cached = getCachedRaw ? getCachedRaw(a.attemptId) : tl.recentAttemptRaw?.[a.attemptId];
    const rawComplete = tl.attemptRawComplete?.[a.attemptId];
    if (isEmptyVoicePrewarmAttempt(a, tl, cached, rawComplete === true)) continue;
    if (isSilentBackgroundWakeupTurn(a, tl, cached, rawComplete)) continue;
    selected.push(a);
  }
  selected.reverse();
  return selected;
}

export type ProjectedTimelineEntry<TDivider = unknown> =
  | {
      kind: 'turn';
      key: string;
      attempt: AttemptView;
      index: number;
      beforeReceipts: StandaloneChildReceiptItem[];
      afterDividers: TDivider[];
    }
  | {
      kind: 'silentPatrol';
      key: string;
      items: { attempt: AttemptView; index: number }[];
      beforeReceipts: StandaloneChildReceiptItem[];
      afterDividers: TDivider[];
    };

/**
 * Groups consecutive silent background wakeups into stable `silentPatrol` entries (keyed by the
 * tail/newest attemptId in each run so reverse historical hydration never remounts the group)
 * and hides empty `voice_prewarm` standby shells.
 */
export function projectTimelineWakeupEntries<TDivider = unknown>(params: {
  tl: TaskTimelineResponse;
  isPA: boolean;
  standaloneReceiptsBeforeAttemptId: ReadonlyMap<string, StandaloneChildReceiptItem[]>;
  foldDividersByAttemptId: ReadonlyMap<string, TDivider[]>;
  getCachedRaw: (attemptId: string) => readonly EventRecord[] | undefined;
  isAttemptRawComplete: (attemptId: string) => boolean;
}): {
  timelineEntries: ProjectedTimelineEntry<TDivider>[];
  patrolGroupByAttemptId: Map<string, string>;
  hiddenAttemptIds: Set<string>;
  hiddenVoicePrewarmProbes: AttemptView[];
  extraTailReceipts: StandaloneChildReceiptItem[];
} {
  const {
    tl,
    isPA,
    standaloneReceiptsBeforeAttemptId,
    foldDividersByAttemptId,
    getCachedRaw,
    isAttemptRawComplete,
  } = params;

  const entries: ProjectedTimelineEntry<TDivider>[] = [];
  const groupByAttempt = new Map<string, string>();
  const hiddenIds = new Set<string>();
  const rawProbes: AttemptView[] = [];
  let carriedBeforeReceipts: StandaloneChildReceiptItem[] = [];
  let currentPatrol: Extract<ProjectedTimelineEntry<TDivider>, { kind: 'silentPatrol' }> | null = null;

  const flushPatrol = () => {
    if (currentPatrol) {
      const tailAttemptId = currentPatrol.items[currentPatrol.items.length - 1].attempt.attemptId;
      currentPatrol.key = `patrol-${tailAttemptId}`;
      for (const item of currentPatrol.items) {
        groupByAttempt.set(item.attempt.attemptId, currentPatrol.key);
      }
      entries.push(currentPatrol);
      currentPatrol = null;
    }
  };

  for (let i = 0; i < tl.attempts.length; i++) {
    const a = tl.attempts[i];
    const ownBeforeReceipts = standaloneReceiptsBeforeAttemptId.get(a.attemptId) ?? [];
    const beforeReceipts =
      carriedBeforeReceipts.length > 0 ? [...carriedBeforeReceipts, ...ownBeforeReceipts] : ownBeforeReceipts;
    const afterDividers = foldDividersByAttemptId.get(a.attemptId) ?? [];

    const needsRawCheck =
      a.triggerKind === 'voice_prewarm' || isPA || a.turnPresenceMode === 'subscribed_wakeup';
    const cachedRawForAttempt = needsRawCheck ? getCachedRaw(a.attemptId) : undefined;

    if (a.triggerKind === 'voice_prewarm') {
      const prewarmLive = isAttemptLive(a.state);
      const prewarmRawComplete = !prewarmLive && isAttemptRawComplete(a.attemptId);
      const confirmedEmpty = isEmptyVoicePrewarmAttempt(a, tl, cachedRawForAttempt, prewarmRawComplete);
      const pendingRawHydration =
        !prewarmLive &&
        !confirmedEmpty &&
        !prewarmRawComplete &&
        !hasVoicePrewarmVisibleEvidence(a, tl, cachedRawForAttempt);
      if (confirmedEmpty || pendingRawHydration) {
        hiddenIds.add(a.attemptId);
        if (prewarmLive || pendingRawHydration) {
          rawProbes.push(a);
        }
        carriedBeforeReceipts = beforeReceipts;
        if (afterDividers.length > 0 && entries.length > 0) {
          entries[entries.length - 1].afterDividers = [
            ...entries[entries.length - 1].afterDividers,
            ...afterDividers,
          ];
        }
        continue;
      }
    }
    carriedBeforeReceipts = [];

    const hasBeforeBarrier = beforeReceipts.length > 0;
    const canFoldSilent = isPA || a.turnPresenceMode === 'subscribed_wakeup';
    const rawComplete = canFoldSilent ? isAttemptRawComplete(a.attemptId) : false;
    const isSilent = canFoldSilent && isSilentBackgroundWakeupTurn(a, tl, cachedRawForAttempt, rawComplete);

    if (isSilent) {
      if (hasBeforeBarrier) {
        flushPatrol();
      }
      if (!currentPatrol) {
        currentPatrol = {
          kind: 'silentPatrol',
          key: `patrol-${a.attemptId}`,
          items: [{ attempt: a, index: i }],
          beforeReceipts,
          afterDividers: [],
        };
      } else {
        currentPatrol.items.push({ attempt: a, index: i });
      }
      if (afterDividers.length > 0) {
        currentPatrol.afterDividers = afterDividers;
        flushPatrol();
      }
      continue;
    }

    flushPatrol();
    entries.push({
      kind: 'turn',
      key: a.attemptId,
      attempt: a,
      index: i,
      beforeReceipts,
      afterDividers,
    });
  }
  flushPatrol();

  return {
    timelineEntries: entries,
    patrolGroupByAttemptId: groupByAttempt,
    hiddenAttemptIds: hiddenIds,
    hiddenVoicePrewarmProbes: rawProbes,
    extraTailReceipts: carriedBeforeReceipts,
  };
}
