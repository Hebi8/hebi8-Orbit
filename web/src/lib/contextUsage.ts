import type {
  ContextUsage,
  EventRecord,
  SessionRolloverStatus,
  TaskTimelineResponse,
} from '../generated/protocol.ts';

/**
 * Validates that a ContextUsage sample has usable window size and non-negative used tokens.
 */
export function isValidContextUsageSample(cu: ContextUsage | null | undefined): cu is ContextUsage {
  if (!cu) return false;
  return (
    typeof cu.size === 'number' &&
    Number.isFinite(cu.size) &&
    cu.size > 0 &&
    typeof cu.used === 'number' &&
    Number.isFinite(cu.used) &&
    cu.used >= 0
  );
}

/**
 * Filters a task timeline's contextUsage to the active generation/session instance only.
 * Late usage arriving from an attempt before the latest Hebi8 fold or completed (:renew done)
 * linear rollover is suppressed so the 14px ring stays empty (—) until the new instance samples.
 */
export function resolveActiveGenerationContextUsage(tl: TaskTimelineResponse | undefined): ContextUsage | null {
  if (!tl || !isValidContextUsageSample(tl.contextUsage)) return null;
  const cu = tl.contextUsage;
  const attemptById = new Map(tl.attempts.map((a) => [a.attemptId, a]));
  const srcAttempt = cu.attemptId ? attemptById.get(cu.attemptId) : undefined;

  if (srcAttempt?.triggerKind === 'rollover_seal') {
    return null;
  }

  let maxFoldedAttemptNo = 0;
  let latestFoldSeq = 0;
  let latestFoldMs = 0;
  let latestDoneRolloverAnchorMs = 0;
  let latestDoneRolloverSeq = 0;

  for (const ev of tl.events) {
    if (ev.kind === 'hebi8.folded') {
      const endNo = typeof ev.payload?.endAttemptNo === 'number' ? ev.payload.endAttemptNo : 0;
      if (endNo > maxFoldedAttemptNo) maxFoldedAttemptNo = endNo;
      if (ev.seq > latestFoldSeq) latestFoldSeq = ev.seq;
      if (ev.createdAt > latestFoldMs) latestFoldMs = ev.createdAt;
    } else if (ev.kind === 'session.rollover') {
      const st = typeof ev.payload?.status === 'string' ? ev.payload.status : '';
      if (st === 'done') {
        if (ev.createdAt > latestDoneRolloverAnchorMs) latestDoneRolloverAnchorMs = ev.createdAt;
        if (ev.seq > latestDoneRolloverSeq) latestDoneRolloverSeq = ev.seq;
      }
    }
  }

  for (const run of tl.rolloverRuns ?? []) {
    if (run.status === 'done') {
      if (run.updatedAt > latestDoneRolloverAnchorMs) latestDoneRolloverAnchorMs = run.updatedAt;
      if (run.lastSeq > latestDoneRolloverSeq) latestDoneRolloverSeq = run.lastSeq;
    }
  }

  if (maxFoldedAttemptNo > 0 && srcAttempt && srcAttempt.attemptNo <= maxFoldedAttemptNo) {
    return null;
  }
  if (latestFoldMs > 0 && cu.updatedAt > 0 && cu.updatedAt < latestFoldMs) {
    return null;
  }
  if (latestFoldSeq > 0 && !srcAttempt && cu.attemptId && (!cu.updatedAt || (latestFoldMs > 0 && cu.updatedAt < latestFoldMs))) {
    return null;
  }
  if (latestDoneRolloverAnchorMs > 0) {
    if (cu.updatedAt > 0 && cu.updatedAt < latestDoneRolloverAnchorMs) {
      return null;
    }
    if (srcAttempt) {
      const finishedAt = srcAttempt.finishedAt ?? 0;
      if (finishedAt > 0 && finishedAt <= latestDoneRolloverAnchorMs && srcAttempt.triggerKind !== 'rollover_renew') {
        return null;
      }
    }
  }
  return cu;
}

/**
 * Synchronously resets cached timeline contextUsage in the exact same frame as a successful
 * manual Hebi8 fold (POST /api/hebi8/fold or live WS hebi8.folded).
 * Never regresses a cached timeline snapshot whose snapshotSeq already covers foldEvent.seq.
 */
export function applyHebi8FoldToTimelineCache(
  prev: TaskTimelineResponse | undefined,
  foldEvent?: EventRecord,
): TaskTimelineResponse | undefined {
  if (!prev) return prev;
  if (foldEvent && typeof prev.snapshotSeq === 'number' && prev.snapshotSeq >= foldEvent.seq) {
    return prev;
  }
  const nextEvents =
    foldEvent && !prev.events.some((e) => e.eventId === foldEvent.eventId || e.seq === foldEvent.seq)
      ? [...prev.events, foldEvent]
      : prev.events;
  return {
    ...prev,
    contextUsage: null,
    events: nextEvents,
  };
}

/**
 * Synchronously updates cached timeline generation & contextUsage ONLY when a linear session
 * rollover completes `:renew` (`status === 'done'`) and is newer than `prev.snapshotSeq`.
 * Failed/interrupted rollovers, `:seal`-only (`sealing` / `sealed` / `switching`), and replayed
 * events already covered by `prev.snapshotSeq` NEVER clear newer usage.
 */
export function applyRolloverEventToTimelineCache(
  prev: TaskTimelineResponse | undefined,
  ev: EventRecord,
): { next: TaskTimelineResponse | undefined; switchedGeneration: boolean } {
  if (!prev || ev.kind !== 'session.rollover') {
    return { next: prev, switchedGeneration: false };
  }
  if (typeof prev.snapshotSeq === 'number' && prev.snapshotSeq >= ev.seq) {
    return { next: prev, switchedGeneration: false };
  }
  const p = ev.payload ?? {};
  const status = (typeof p.status === 'string' ? p.status.trim() : '') as SessionRolloverStatus;
  const runId = typeof p.runId === 'string' ? p.runId.trim() : '';
  const generation =
    typeof p.generation === 'number' && Number.isFinite(p.generation) && p.generation > 0
      ? Math.floor(p.generation)
      : prev.rollover?.generation ?? 1;

  const hasEvent = prev.events.some((e) => (ev.eventId && e.eventId === ev.eventId) || e.seq === ev.seq);
  const nextEvents = hasEvent ? prev.events : [...prev.events, ev];

  if (status !== 'done') {
    return {
      next: {
        ...prev,
        events: nextEvents,
        rollover: prev.rollover
          ? {
              ...prev.rollover,
              status: status || prev.rollover.status,
              pendingSwitch: status === 'sealed' ? true : status === 'failed' || status === 'interrupted' ? false : prev.rollover.pendingSwitch,
              activeRunId: status === 'sealing' || status === 'switching' ? runId || prev.rollover.activeRunId : undefined,
            }
          : prev.rollover,
      },
      switchedGeneration: false,
    };
  }

  return {
    next: {
      ...prev,
      contextUsage: null,
      events: nextEvents,
      rollover: {
        generation,
        pendingSwitch: false,
        status: 'done',
      },
    },
    switchedGeneration: true,
  };
}
