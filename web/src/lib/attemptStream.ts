import type { EventRecord } from '../generated/protocol';

const STREAMABLE_RAW_ACP_KINDS = new Set<string>([
  'acp.message_batch',
  'acp.thought_batch',
  'acp.tool_call',
  'acp.tool_call_update',
]);

export const ATTEMPT_RAW_PAGE_SIZE = 500;
export const ATTEMPT_RAW_MAX_PAGES_PER_PASS = 20;
export const TIMELINE_INLINE_RECENT_TURNS = 6;
export const HISTORICAL_RAW_CONCURRENCY = 2;

/** Reports whether an EventRecord is a live raw_acp streaming frame merged directly into ['attempt-raw', attemptId]. */
export function isStreamableRawACPEvent(ev: Pick<EventRecord, 'kind' | 'attemptId'>): boolean {
  return !!ev.attemptId && STREAMABLE_RAW_ACP_KINDS.has(ev.kind);
}

/**
 * Merges incoming attempt raw events into an existing seq-sorted cache list:
 * - Deduplicates by monotonic `seq` (and `eventId` when present).
 * - Preserves strict ascending `seq` order.
 * - Returns the exact `prev` reference when no new events were added (avoids redundant React re-renders).
 */
export function mergeAttemptRawEvents(
  prev: readonly EventRecord[] | undefined,
  incoming: readonly EventRecord[],
): EventRecord[] {
  if (incoming.length === 0) {
    return prev ? (prev as EventRecord[]) : [];
  }
  const base = prev ?? [];
  if (base.length === 0) {
    return dedupeAndSortBySeq(incoming);
  }

  // Fast path: incoming is strictly newer and already ascending (normal live streaming).
  const lastPrevSeq = base[base.length - 1].seq;
  let fastAppend = true;
  let cursor = lastPrevSeq;
  for (let i = 0; i < incoming.length; i++) {
    const seq = incoming[i].seq;
    if (seq <= cursor) {
      fastAppend = false;
      break;
    }
    cursor = seq;
  }
  if (fastAppend) {
    return [...base, ...incoming];
  }

  const bySeq = new Map<number, EventRecord>();
  const seenEventIds = new Set<string>();
  for (const ev of base) {
    bySeq.set(ev.seq, ev);
    if (ev.eventId) seenEventIds.add(ev.eventId);
  }

  let changed = false;
  for (const ev of incoming) {
    if (bySeq.has(ev.seq)) continue;
    if (ev.eventId && seenEventIds.has(ev.eventId)) continue;
    bySeq.set(ev.seq, ev);
    if (ev.eventId) seenEventIds.add(ev.eventId);
    changed = true;
  }
  if (!changed) {
    return base as EventRecord[];
  }
  return [...bySeq.values()].sort((a, b) => a.seq - b.seq);
}

function dedupeAndSortBySeq(events: readonly EventRecord[]): EventRecord[] {
  const bySeq = new Map<number, EventRecord>();
  const seenEventIds = new Set<string>();
  for (const ev of events) {
    if (bySeq.has(ev.seq)) continue;
    if (ev.eventId && seenEventIds.has(ev.eventId)) continue;
    bySeq.set(ev.seq, ev);
    if (ev.eventId) seenEventIds.add(ev.eventId);
  }
  return [...bySeq.values()].sort((a, b) => a.seq - b.seq);
}

export interface AttemptHttpSyncState {
  /** Highest seq continuously covered by sequential HTTP GET /api/attempts/:id/raw pages or complete timeline inline snapshot (NEVER advanced by WS frames). */
  httpCursor: number;
  /** True only after an HTTP pass or complete timeline inline snapshot covers all raw frames with no pending catchup bump. */
  caughtUp: boolean;
  /** True once an HTTP `/raw` pass reached a `< pageSize` EOF page without any subsequent catchup invalidation. */
  paginatedComplete: boolean;
  /** True when the latest complete snapshot came from TaskTimelineResponse.recentAttemptRaw and has not yet been consumed by an initial live mount. */
  timelineSeeded: boolean;
  /** Highest timeline snapshotSeq applied via seedFromTimeline so superseded older snapshots never regress cursor or completion state. */
  lastSeededSnapshotSeq: number;
  /** Incremented whenever watch_ack or WS reconnect requires an HTTP catchup pass starting from httpCursor. */
  catchupGen: number;
  /** Records the `catchupGen` of the latest failed HTTP pass (`-1` when none) so transient errors settle without infinite loops until the next catchup bump. */
  failedGen: number;
  /** Error captured on `failedGen` so re-seeding or live WS cache updates cannot mask an unrecovered pagination failure. */
  lastError?: unknown;
  /** Highest Hub seq observed via watch_ack / reconnect that HTTP must cover through. */
  requiredSeq: number;
}

export type AttemptRawSyncListener = (attemptId?: string) => void;

export interface AttemptRawSyncController {
  getState: (attemptId: string) => AttemptHttpSyncState;
  hasState: (attemptId: string | undefined) => boolean;
  isCaughtUp: (attemptId: string | undefined) => boolean;
  isSettled: (attemptId: string | undefined) => boolean;
  isCaughtUpThrough: (attemptId: string | undefined, targetSeq: number) => boolean;
  isFailedCurrentGen: (attemptId: string | undefined) => boolean;
  getFailedError: (attemptId: string | undefined) => unknown;
  subscribe: (listener: AttemptRawSyncListener) => () => void;
  seedFromTimeline: (
    attemptId: string,
    events: readonly EventRecord[],
    complete: boolean,
    snapshotSeq?: number,
    immutable?: boolean,
  ) => void;
  consumeTimelineSeed: (attemptId: string | undefined) => boolean;
  rewindCursor: (attemptId: string) => void;
  markNeedsCatchup: (attemptId: string, targetSeq?: number) => void;
  reset: (attemptId: string) => void;
  clear: () => void;
  fetchNextPass: (
    attemptId: string,
    fetchPage: (attemptId: string, afterSeq: number, limit: number) => Promise<{ events?: EventRecord[] }>,
    opts?: { pageSize?: number; maxPages?: number },
  ) => Promise<{ fetched: EventRecord[]; httpCursor: number; needsMore: boolean }>;
}

const DEFAULT_MAX_TRACKED_ATTEMPTS = 10_000;

export interface AttemptRawSyncControllerOptions {
  maxTrackedAttempts?: number;
  hasData?: (id: string) => boolean;
}

/**
 * Maintains strictly contiguous HTTP pagination cursors per attemptId, completely isolated from
 * high-seq live WS pushes:
 * - WS events merge directly into the cache WITHOUT advancing `httpCursor`, so gaps between
 *   an initial HTTP fetch and a later `watch_ack` are always filled cleanly from `httpCursor`.
 * - Long attempts exceeding `maxPages * pageSize` frames stay `caughtUp = false` and return
 *   `needsMore = true` so callers schedule continuation passes until a short page is reached.
 * - `reset(attemptId)` drops cursor state when React Query GCs/removes the cached query so reopening
 *   always rehydrates from `afterSeq=0`, while `rewindCursor(attemptId)` rewinds `httpCursor` on an
 *   empty cache without losing in-flight state identity or pending `requiredSeq` / `catchupGen`.
 */
export function createAttemptRawSyncController(
  optsOrHasData?: ((id: string) => boolean) | AttemptRawSyncControllerOptions,
): AttemptRawSyncController {
  const opts: AttemptRawSyncControllerOptions =
    typeof optsOrHasData === 'function' ? { hasData: optsOrHasData } : (optsOrHasData ?? {});
  const maxTracked = Math.max(1, opts.maxTrackedAttempts ?? DEFAULT_MAX_TRACKED_ATTEMPTS);
  const hasData = opts.hasData ?? (() => true);
  const states = new Map<string, AttemptHttpSyncState>();
  const listeners = new Set<AttemptRawSyncListener>();

  const notify = (attemptId?: string) => {
    for (const fn of listeners) fn(attemptId);
  };

  const evictIfNeeded = (keepId: string) => {
    if (states.size <= maxTracked) return;
    // Prefer evicting oldest already-caught-up entries so active incomplete cursors are never dropped first.
    for (const [id, entry] of states) {
      if (id !== keepId && entry.caughtUp) {
        states.delete(id);
        if (states.size <= maxTracked) return;
      }
    }
    for (const id of states.keys()) {
      if (id !== keepId) {
        states.delete(id);
        if (states.size <= maxTracked) return;
      }
    }
  };

  const getState = (attemptId: string): AttemptHttpSyncState => {
    let st = states.get(attemptId);
    if (!st) {
      st = {
        httpCursor: 0,
        caughtUp: false,
        paginatedComplete: false,
        timelineSeeded: false,
        lastSeededSnapshotSeq: 0,
        catchupGen: 0,
        failedGen: -1,
        lastError: undefined,
        requiredSeq: 0,
      };
      states.set(attemptId, st);
      evictIfNeeded(attemptId);
    }
    return st;
  };

  return {
    getState,
    hasState(attemptId: string | undefined) {
      return !!attemptId && states.has(attemptId);
    },
    isCaughtUp(attemptId: string | undefined) {
      if (!attemptId) return false;
      const st = states.get(attemptId);
      return !!st?.caughtUp;
    },
    isSettled(attemptId: string | undefined) {
      // Only a completed HTTP pass or complete inline timeline seed sets caughtUp. A WS-only
      // cache, failed continuation, or pending catchup must never suppress the next mount's fetch.
      if (!attemptId) return false;
      const st = states.get(attemptId);
      return !!st && st.caughtUp && st.failedGen !== st.catchupGen && hasData(attemptId);
    },
    isCaughtUpThrough(attemptId: string | undefined, targetSeq: number) {
      if (!attemptId) return false;
      const st = states.get(attemptId);
      if (!st || !st.caughtUp) return false;
      return targetSeq > 0 ? st.httpCursor >= targetSeq : true;
    },
    isFailedCurrentGen(attemptId: string | undefined) {
      if (!attemptId) return false;
      const st = states.get(attemptId);
      return !!st && st.failedGen === st.catchupGen;
    },
    getFailedError(attemptId: string | undefined) {
      if (!attemptId) return undefined;
      const st = states.get(attemptId);
      if (!st || st.failedGen !== st.catchupGen) return undefined;
      return st.lastError;
    },
    subscribe(listener: AttemptRawSyncListener) {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },
    seedFromTimeline(
      attemptId: string,
      events: readonly EventRecord[],
      complete: boolean,
      snapshotSeq = 0,
      immutable = false,
    ) {
      if (!attemptId) return;
      const st = getState(attemptId);
      if (snapshotSeq > 0) {
        if (st.lastSeededSnapshotSeq > snapshotSeq) {
          return;
        }
        st.lastSeededSnapshotSeq = snapshotSeq;
      }
      const prevCaughtUp = st.caughtUp;
      const prevFailed = st.failedGen;
      let maxSeq = 0;
      for (const ev of events) {
        if (ev.seq > maxSeq) maxSeq = ev.seq;
      }
      const coveredSeq = complete && snapshotSeq > maxSeq ? snapshotSeq : maxSeq;
      const prevCursor = st.httpCursor;
      if (coveredSeq > st.httpCursor) {
        st.httpCursor = coveredSeq;
      }
      if (complete) {
        // A complete snapshot only certifies EOF through coveredSeq; never mark caughtUp if we have
        // already observed higher-seq raw events or an unfulfilled watch_ack / reconnect requiredSeq.
        if (coveredSeq >= prevCursor && st.httpCursor >= st.requiredSeq) {
          st.caughtUp = true;
          st.timelineSeeded = true;
          st.failedGen = -1;
          st.lastError = undefined;
        } else if (st.httpCursor < st.requiredSeq) {
          st.caughtUp = false;
          st.paginatedComplete = false;
          st.timelineSeeded = false;
        }
      } else {
        // Preserve completed cursor progress when a timeline refresh re-sends a truncated 500-frame
        // prefix for an immutable attempt whose full tail was already paginated to EOF.
        const alreadyPaginated =
          immutable &&
          st.caughtUp &&
          st.paginatedComplete &&
          st.httpCursor >= maxSeq &&
          st.httpCursor >= st.requiredSeq;
        if (!alreadyPaginated) {
          st.caughtUp = false;
          st.paginatedComplete = false;
          st.timelineSeeded = false;
        }
      }
      if (st.caughtUp !== prevCaughtUp || st.failedGen !== prevFailed) {
        notify(attemptId);
      }
    },
    consumeTimelineSeed(attemptId: string | undefined) {
      if (!attemptId) return false;
      const st = states.get(attemptId);
      if (!st || !st.timelineSeeded || !st.caughtUp) return false;
      st.timelineSeeded = false;
      return true;
    },
    rewindCursor(attemptId: string) {
      if (!attemptId) return;
      const st = states.get(attemptId);
      if (!st) return;
      if (
        st.httpCursor > 0 ||
        st.caughtUp ||
        st.paginatedComplete ||
        st.timelineSeeded ||
        st.lastSeededSnapshotSeq > 0
      ) {
        const prevCaughtUp = st.caughtUp;
        st.httpCursor = 0;
        st.caughtUp = false;
        st.paginatedComplete = false;
        st.timelineSeeded = false;
        st.lastSeededSnapshotSeq = 0;
        if (prevCaughtUp) {
          notify(attemptId);
        }
      }
    },
    markNeedsCatchup(attemptId: string, targetSeq = 0) {
      if (!attemptId) return;
      const st = getState(attemptId);
      st.caughtUp = false;
      st.paginatedComplete = false;
      st.timelineSeeded = false;
      st.catchupGen += 1;
      st.failedGen = -1;
      st.lastError = undefined;
      if (targetSeq > st.requiredSeq) {
        st.requiredSeq = targetSeq;
      }
      notify(attemptId);
    },
    reset(attemptId: string) {
      if (!attemptId) return;
      if (states.delete(attemptId)) {
        notify(attemptId);
      }
    },
    clear() {
      if (states.size > 0) {
        states.clear();
        notify();
      }
    },
    async fetchNextPass(attemptId, fetchPage, passOpts) {
      const pageSize = passOpts?.pageSize ?? ATTEMPT_RAW_PAGE_SIZE;
      const maxPages = passOpts?.maxPages ?? ATTEMPT_RAW_MAX_PAGES_PER_PASS;
      const st = getState(attemptId);
      st.timelineSeeded = false;
      const startGen = st.catchupGen;
      const startRequiredSeq = st.requiredSeq;
      let cursor = st.httpCursor;
      const fetched: EventRecord[] = [];
      let hitPageBudget = false;

      try {
        for (let page = 0; page < maxPages; page++) {
          const res = await fetchPage(attemptId, cursor, pageSize);
          if (states.get(attemptId) !== st) {
            // Cache was GC'd or reset while this pass was in flight; discard stale cursor progress.
            return { fetched: [], httpCursor: 0, needsMore: true };
          }
          const evs = res.events ?? [];
          for (const ev of evs) {
            if (ev.seq > cursor) {
              fetched.push(ev);
              cursor = ev.seq;
            }
          }
          if (evs.length < pageSize) {
            hitPageBudget = false;
            break;
          }
          hitPageBudget = true;
        }
      } catch (err) {
        if (states.get(attemptId) === st && st.catchupGen === startGen) {
          st.failedGen = startGen;
          st.lastError = err;
          notify(attemptId);
        }
        throw err;
      }

      if (states.get(attemptId) !== st) {
        return { fetched: [], httpCursor: 0, needsMore: true };
      }

      if (cursor > st.httpCursor) {
        st.httpCursor = cursor;
      }
      const needsMore = hitPageBudget || st.catchupGen !== startGen;
      if (!needsMore && startRequiredSeq > st.httpCursor) {
        st.httpCursor = startRequiredSeq;
      }
      const prevCaughtUp = st.caughtUp;
      const prevFailed = st.failedGen;
      st.caughtUp = !needsMore;
      st.paginatedComplete = !needsMore;
      st.timelineSeeded = false;
      st.failedGen = -1;
      st.lastError = undefined;
      if (st.caughtUp !== prevCaughtUp || prevFailed !== -1) {
        notify(attemptId);
      }
      return {
        fetched,
        httpCursor: st.httpCursor,
        needsMore,
      };
    },
  };
}

export interface AttemptRawCachedQueryLike {
  queryKey: readonly unknown[];
  isActive?: () => boolean;
  getObserversCount?: () => number;
}

export interface AttemptRawQueryCacheLike {
  find?: (filters: { queryKey: readonly unknown[]; exact?: boolean }) => AttemptRawCachedQueryLike | undefined;
  subscribe: (
    listener: (event: { type: string; query: AttemptRawCachedQueryLike }) => void,
  ) => () => void;
}

export interface AttemptRawQueryClientLike {
  getQueryData: <T = unknown>(queryKey: readonly unknown[]) => T | undefined;
  getQueryCache: () => AttemptRawQueryCacheLike;
  cancelQueries?: (
    filters: { queryKey: readonly unknown[]; exact?: boolean },
    options?: { revert?: boolean; silent?: boolean },
  ) => Promise<void>;
}

export interface BoundAttemptRawSync {
  controller: AttemptRawSyncController;
  unsubscribe: () => void;
  fetchAndMergePass: (
    attemptId: string,
    fetchPage: (attemptId: string, afterSeq: number, limit: number) => Promise<{ events?: EventRecord[] }>,
    opts?: { pageSize?: number; maxPages?: number; live?: boolean; signal?: AbortSignal },
  ) => Promise<{ merged: EventRecord[]; fetched: EventRecord[]; httpCursor: number; needsMore: boolean }>;
}

interface HistoricalQueueWaiter {
  attemptId: string;
  observerDriven: boolean;
  wake: () => void;
  abort: (reason?: unknown) => void;
}

function makeAbortError(reason?: unknown): Error {
  if (reason instanceof Error) return reason;
  const err = new Error(typeof reason === 'string' && reason ? reason : 'Aborted');
  err.name = 'AbortError';
  return err;
}

/**
 * Binds an AttemptRawSyncController to a React Query QueryClient so GC eviction / manual removal /
 * cache clearing of `['attempt-raw', attemptId]` ALWAYS resets `httpCursor = 0` and `caughtUp = false`,
 * and enforces a shared QueryClient-wide historical `/raw` concurrency ceiling (`<= HISTORICAL_RAW_CONCURRENCY`)
 * across split parent/child views, overlays, and resumed offline requests while letting live turns bypass queueing.
 */
export function bindAttemptRawSyncToQueryClient(
  qc: AttemptRawQueryClientLike,
  opts?: { maxTrackedAttempts?: number; historicalConcurrency?: number },
): BoundAttemptRawSync {
  const controller = createAttemptRawSyncController({
    ...opts,
    hasData: (id) => qc.getQueryData(['attempt-raw', id]) !== undefined,
  });
  const maxHistorical = Math.max(1, opts?.historicalConcurrency ?? HISTORICAL_RAW_CONCURRENCY);
  let activeHistorical = 0;
  const historicalQueue: HistoricalQueueWaiter[] = [];

  const hasActiveObserver = (attemptId: string): boolean => {
    const q = qc.getQueryCache().find?.({ queryKey: ['attempt-raw', attemptId], exact: true });
    if (!q) return false;
    if (typeof q.isActive === 'function') return q.isActive();
    if (typeof q.getObserversCount === 'function') return q.getObserversCount() > 0;
    return false;
  };

  const dropQueuedWaitersForAttempt = (attemptId: string, onlyObserverDriven = false) => {
    let dropped = false;
    for (let i = historicalQueue.length - 1; i >= 0; i--) {
      const waiter = historicalQueue[i];
      if (waiter.attemptId === attemptId && (!onlyObserverDriven || waiter.observerDriven)) {
        historicalQueue.splice(i, 1);
        waiter.abort('Historical observer became inactive');
        dropped = true;
      }
    }
    if (dropped && typeof qc.cancelQueries === 'function') {
      void qc.cancelQueries({ queryKey: ['attempt-raw', attemptId], exact: true }, { revert: true, silent: true });
    }
  };

  const acquireHistoricalSlot = async (attemptId: string, observerDriven: boolean, signal?: AbortSignal) => {
    if (signal?.aborted) {
      throw makeAbortError(signal.reason);
    }
    if (observerDriven && !hasActiveObserver(attemptId)) {
      throw makeAbortError('Historical observer became inactive');
    }
    if (activeHistorical < maxHistorical) {
      activeHistorical++;
      return;
    }
    await new Promise<void>((resolve, reject) => {
      const onSignalAbort = () => {
        const idx = historicalQueue.indexOf(waiter);
        if (idx >= 0) historicalQueue.splice(idx, 1);
        reject(makeAbortError(signal?.reason));
      };
      const waiter: HistoricalQueueWaiter = {
        attemptId,
        observerDriven,
        wake: () => {
          signal?.removeEventListener('abort', onSignalAbort);
          resolve();
        },
        abort: (reason) => {
          signal?.removeEventListener('abort', onSignalAbort);
          reject(makeAbortError(reason));
        },
      };
      if (signal) {
        signal.addEventListener('abort', onSignalAbort, { once: true });
      }
      historicalQueue.push(waiter);
    });
  };

  const releaseHistoricalSlot = () => {
    while (historicalQueue.length > 0) {
      const next = historicalQueue.shift()!;
      if (next.observerDriven && !hasActiveObserver(next.attemptId)) {
        next.abort('Historical observer became inactive');
        if (typeof qc.cancelQueries === 'function') {
          void qc.cancelQueries({ queryKey: ['attempt-raw', next.attemptId], exact: true }, { revert: true, silent: true });
        }
        continue;
      }
      next.wake();
      return;
    }
    activeHistorical = Math.max(0, activeHistorical - 1);
  };

  const unsubscribe = qc.getQueryCache().subscribe((event) => {
    const key = event.query?.queryKey;
    if (!Array.isArray(key) || key[0] !== 'attempt-raw' || typeof key[1] !== 'string' || !key[1]) {
      return;
    }
    const aid = key[1];
    if (event.type === 'removed') {
      dropQueuedWaitersForAttempt(aid, false);
      controller.reset(aid);
      return;
    }
    if (event.type === 'observerRemoved' || event.type === 'observerOptionsUpdated') {
      const active =
        typeof event.query.isActive === 'function'
          ? event.query.isActive()
          : typeof event.query.getObserversCount === 'function'
            ? event.query.getObserversCount() > 0
            : true;
      if (!active) {
        dropQueuedWaitersForAttempt(aid, true);
      }
    }
  });

  return {
    controller,
    unsubscribe,
    async fetchAndMergePass(attemptId, fetchPage, passOpts) {
      const useHistoricalGate = !passOpts?.live;
      const observerDriven = useHistoricalGate && hasActiveObserver(attemptId);
      if (useHistoricalGate) {
        await acquireHistoricalSlot(attemptId, observerDriven, passOpts?.signal);
      }
      try {
        if (passOpts?.signal?.aborted) {
          throw makeAbortError(passOpts.signal.reason);
        }
        if (observerDriven && !hasActiveObserver(attemptId)) {
          throw makeAbortError('Historical observer became inactive');
        }
        // Defensive sync check: if query data was cleared (`setQueryData(..., undefined)` / `resetQueries`)
        // without a `removed` event, rewind httpCursor to 0 while preserving state identity and requiredSeq.
        if (qc.getQueryData<EventRecord[]>(['attempt-raw', attemptId]) === undefined) {
          controller.rewindCursor(attemptId);
        } else if (controller.consumeTimelineSeed(attemptId)) {
          const seeded = qc.getQueryData<EventRecord[]>(['attempt-raw', attemptId])!;
          return {
            merged: seeded,
            fetched: [],
            httpCursor: controller.getState(attemptId).httpCursor,
            needsMore: false,
          };
        }
        const res = await controller.fetchNextPass(attemptId, fetchPage, passOpts);
        // Re-read cache after async fetch so live WS chunks that landed in-flight are never overwritten.
        const latest = qc.getQueryData<EventRecord[]>(['attempt-raw', attemptId]);
        const merged = mergeAttemptRawEvents(latest, res.fetched);
        return { ...res, merged };
      } finally {
        if (useHistoricalGate) {
          releaseHistoricalSlot();
        }
      }
    },
  };
}

export type WatchAttemptListener = (attemptIds: string[]) => void;

export interface AttemptWatchRegistry {
  getIds: () => string[];
  retain: (attemptId: string) => () => void;
  forget: (attemptId: string) => void;
  subscribe: (listener: WatchAttemptListener) => () => void;
}

/**
 * Reference-counted registry of live attemptIds currently displayed across the UI
 * (main session, split child drawer, Hebi8, ReviewOverlay).
 */
export function createAttemptWatchRegistry(): AttemptWatchRegistry {
  // Positive counts pin visible attempts. Idle entries stay in recency order.
  const entries = new Map<string, { count: number }>();
  const listeners = new Set<WatchAttemptListener>();
  const getIds = () => [...entries.keys()].sort();
  const notify = () => {
    const ids = getIds();
    for (const fn of listeners) fn(ids);
  };
  const trim = () => {
    let changed = false;
    for (const [id, entry] of entries) {
      if (entries.size <= 5) break;
      if (entry.count === 0) changed = entries.delete(id) || changed;
    }
    return changed;
  };

  return {
    getIds,
    forget(id) {
      if (entries.delete(id)) notify();
    },
    retain(id) {
      if (!id.trim()) return () => {};
      const existing = entries.get(id);
      const entry = existing ?? { count: 0 };
      entry.count++;
      entries.delete(id);
      entries.set(id, entry);
      if (trim() || !existing) notify();
      let released = false;
      return () => {
        if (released || entries.get(id) !== entry) return;
        released = true;
        entry.count--;
        if (trim()) notify();
      };
    },
    subscribe(listener: WatchAttemptListener) {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },
  };
}

export const attemptWatchRegistry = createAttemptWatchRegistry();
