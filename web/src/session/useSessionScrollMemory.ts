import { useCallback, useEffect, useLayoutEffect, useRef, useState, type RefObject } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { api } from '../lib/api';
import { humanNotifications } from '../lib/humanNotifications';
import { patchHumanNotifyAcrossCaches } from '../lib/realtimeInvalidations';
import { workspaceKey } from '../preview/mode';
import { useWorkbenchStore } from '../store/useWorkbenchStore';

export interface SessionScrollSnapshot {
  atBottom: boolean;
  anchorId?: string;
  anchorKind?: 'read' | 'turn';
  anchorOffset: number;
  scrollTop: number;
  lastSeenSeq: number;
  lastSeenEventSeq?: number;
}

export interface VisibleReadAnchor {
  seq: number;
  eventId: string;
}

export const AT_BOTTOM_THRESHOLD_PX = 100;
export const MAX_SCROLL_MEMORY_ENTRIES = 10;
const SCROLL_SAVE_THROTTLE_MS = 140;
const HUMAN_ACK_DEBOUNCE_MS = 320;
const READ_SYNC_DEBOUNCE_MS = 320;
const REMOTE_RESTORE_TOP_OFFSET_PX = 16;
const STORAGE_KEY_BASE = 'orbit.sessionScrollMemory.v1';

export type StorageLike = Pick<Storage, 'getItem' | 'setItem' | 'removeItem'>;

function defaultStorage(): StorageLike | null {
  try {
    return typeof localStorage !== 'undefined' ? localStorage : null;
  } catch {
    return null;
  }
}

export function sessionScrollMemoryKey(taskId: string, worker?: string): string {
  return `${taskId}:${worker ?? ''}`;
}

export function createSessionScrollStore(
  getStorage: () => StorageLike | null = defaultStorage,
  storageKey: string = workspaceKey(STORAGE_KEY_BASE),
  maxEntries = MAX_SCROLL_MEMORY_ENTRIES,
) {
  let hydrated = false;
  let cache = new Map<string, SessionScrollSnapshot>();

  const normalize = (rec: Partial<SessionScrollSnapshot>): SessionScrollSnapshot => {
    const lastSeenEventSeq =
      typeof rec.lastSeenEventSeq === 'number' && Number.isFinite(rec.lastSeenEventSeq) && rec.lastSeenEventSeq > 0
        ? Math.trunc(rec.lastSeenEventSeq)
        : undefined;
    const anchorKind = rec.anchorKind === 'read' ? 'read' : undefined;
    return {
      atBottom: Boolean(rec.atBottom),
      anchorId: typeof rec.anchorId === 'string' && rec.anchorId ? rec.anchorId : undefined,
      ...(anchorKind ? { anchorKind } : {}),
      anchorOffset:
        typeof rec.anchorOffset === 'number' && Number.isFinite(rec.anchorOffset)
          ? Math.round(rec.anchorOffset * 100) / 100
          : 0,
      scrollTop:
        typeof rec.scrollTop === 'number' && Number.isFinite(rec.scrollTop) ? Math.max(0, Math.round(rec.scrollTop)) : 0,
      lastSeenSeq:
        typeof rec.lastSeenSeq === 'number' && Number.isFinite(rec.lastSeenSeq) && rec.lastSeenSeq > 0
          ? Math.trunc(rec.lastSeenSeq)
          : 0,
      ...(lastSeenEventSeq ? { lastSeenEventSeq } : {}),
    };
  };

  const hydrate = () => {
    if (hydrated) return;
    hydrated = true;
    cache = new Map();
    const st = getStorage();
    if (!st) return;
    try {
      const raw = st.getItem(storageKey);
      if (!raw) return;
      const parsed = JSON.parse(raw) as unknown;
      if (!Array.isArray(parsed)) return;
      for (const entry of parsed) {
        if (!Array.isArray(entry) || entry.length !== 2) continue;
        const [k, v] = entry as [unknown, unknown];
        if (typeof k !== 'string' || !k || !v || typeof v !== 'object') continue;
        cache.set(k, normalize(v as Partial<SessionScrollSnapshot>));
      }
      while (cache.size > maxEntries) {
        const oldest = cache.keys().next().value;
        if (oldest === undefined) break;
        cache.delete(oldest);
      }
    } catch {
      // ignore corrupted storage
    }
  };

  const persist = () => {
    const st = getStorage();
    if (!st) return;
    try {
      st.setItem(storageKey, JSON.stringify([...cache.entries()]));
    } catch {
      // ignore storage quota errors
    }
  };

  const get = (key: string): SessionScrollSnapshot | undefined => {
    if (!key) return undefined;
    hydrate();
    const found = cache.get(key);
    return found ? { ...found } : undefined;
  };

  const set = (key: string, snap: SessionScrollSnapshot) => {
    if (!key) return;
    hydrate();
    const normalized = normalize(snap);
    cache.delete(key);
    cache.set(key, normalized);
    while (cache.size > maxEntries) {
      const oldest = cache.keys().next().value;
      if (oldest === undefined) break;
      cache.delete(oldest);
    }
    persist();
  };

  const reset = (clearStorage = false) => {
    hydrated = false;
    cache = new Map();
    if (clearStorage) {
      try {
        getStorage()?.removeItem(storageKey);
      } catch {
        // ignore
      }
    }
  };

  const size = () => {
    hydrate();
    return cache.size;
  };

  return { get, set, reset, size };
}

const sharedScrollStore = createSessionScrollStore();

export function loadSessionScrollSnapshot(key: string): SessionScrollSnapshot | undefined {
  return sharedScrollStore.get(key);
}

export function saveSessionScrollSnapshot(key: string, snap: SessionScrollSnapshot): void {
  sharedScrollStore.set(key, snap);
}

export function resetSessionScrollMemory(clearStorage = false): void {
  sharedScrollStore.reset(clearStorage);
}

function hasMeasuredRect(el: HTMLElement): boolean {
  const r = el.getBoundingClientRect();
  return r.height > 0 || r.width > 0;
}

function parsePositiveSeq(raw: string | null): number {
  if (!raw) return 0;
  const n = Number(raw);
  return Number.isFinite(n) && n > 0 ? Math.trunc(n) : 0;
}

/** Finds the highest `data-read-seq` element currently visible within `stage`'s viewport. */
export function findHighestVisibleReadAnchor(stage: HTMLElement): VisibleReadAnchor | null {
  const stageRect = stage.getBoundingClientRect();
  if (stageRect.height <= 0 && stage.clientHeight <= 0) return null;
  const viewTop = stageRect.top;
  const viewBottom = stageRect.height > 0 ? stageRect.bottom : stageRect.top + stage.clientHeight;
  const nodes = stage.querySelectorAll<HTMLElement>('[data-read-seq]');
  let best: VisibleReadAnchor | null = null;
  for (const node of nodes) {
    const seq = parsePositiveSeq(node.getAttribute('data-read-seq'));
    if (seq <= 0) continue;
    const rect = node.getBoundingClientRect();
    if (rect.height <= 0 && rect.width <= 0) continue;
    if (rect.bottom <= viewTop || rect.top >= viewBottom) continue;
    const eventId = (
      node.getAttribute('data-read-event-id') ||
      node.getAttribute('data-read-anchor') ||
      node.getAttribute('data-event-id') ||
      ''
    ).trim();
    if (!best || seq > best.seq || (seq === best.seq && !best.eventId && eventId)) {
      best = { seq, eventId };
    }
  }
  return best;
}

/** Finds the highest `data-read-seq` element mounted anywhere inside `stage` (regardless of scroll). */
export function findLatestReadAnchorInStage(stage: HTMLElement): VisibleReadAnchor | null {
  const nodes = stage.querySelectorAll<HTMLElement>('[data-read-seq]');
  let best: VisibleReadAnchor | null = null;
  for (const node of nodes) {
    const seq = parsePositiveSeq(node.getAttribute('data-read-seq'));
    if (seq <= 0) continue;
    const eventId = (
      node.getAttribute('data-read-event-id') ||
      node.getAttribute('data-read-anchor') ||
      node.getAttribute('data-event-id') ||
      ''
    ).trim();
    if (!best || seq > best.seq || (seq === best.seq && !best.eventId && eventId)) {
      best = { seq, eventId };
    }
  }
  return best;
}

/**
 * Locates a read anchor element matching `eventId` via `[data-read-anchor]` or `[data-event-id]`.
 */
export function findReadAnchorElement(stage: HTMLElement, anchorId: string): HTMLElement | null {
  const clean = anchorId.trim();
  if (!clean) return null;
  for (const node of stage.querySelectorAll<HTMLElement>('[data-read-anchor]')) {
    if (node.getAttribute('data-read-anchor') === clean) return node;
  }
  for (const node of stage.querySelectorAll<HTMLElement>('[data-event-id]')) {
    if (node.getAttribute('data-event-id') === clean) return node;
  }
  for (const node of stage.querySelectorAll<HTMLElement>('[data-event-ids]')) {
    const ids = (node.getAttribute('data-event-ids') ?? '').split(/\s+/);
    if (ids.includes(clean)) return node;
  }
  return null;
}

function findReadAnchorByMaxSeq(stage: HTMLElement, targetSeq: number): HTMLElement | null {
  if (targetSeq <= 0) return null;
  let bestEl: HTMLElement | null = null;
  let bestSeq = 0;
  for (const node of stage.querySelectorAll<HTMLElement>('[data-read-seq]')) {
    const seq = parsePositiveSeq(node.getAttribute('data-read-seq'));
    if (seq > 0 && seq <= targetSeq && seq >= bestSeq) {
      bestSeq = seq;
      bestEl = node;
    }
  }
  return bestEl;
}

function findTurnAnchorElement(stage: HTMLElement, anchorId: string): HTMLElement | null {
  if (!anchorId) return null;
  const nodes = stage.querySelectorAll<HTMLElement>('[data-turn-anchor]');
  for (const node of nodes) {
    if (node.getAttribute('data-turn-anchor') === anchorId) {
      return node;
    }
  }
  return null;
}

function pickAnchorNode(nodes: HTMLElement[], stageTop: number): HTMLElement | null {
  let bestNode: HTMLElement | null = null;
  let bestAbsDist = Number.POSITIVE_INFINITY;

  // Prefer an anchor straddling the top edge of the stage (actively being read).
  for (const node of nodes) {
    const rect = node.getBoundingClientRect();
    if (rect.top <= stageTop + 8 && rect.bottom > stageTop) {
      return node;
    }
  }
  for (const node of nodes) {
    const rect = node.getBoundingClientRect();
    if (rect.bottom > stageTop) {
      return node;
    }
  }
  for (const node of nodes) {
    const rect = node.getBoundingClientRect();
    const absDist = Math.abs(rect.top - stageTop);
    if (absDist < bestAbsDist) {
      bestAbsDist = absDist;
      bestNode = node;
    }
  }
  return bestNode;
}

/**
 * Finds the `[data-read-anchor]` (falling back to `[data-turn-anchor]`) node closest to the viewport
 * top edge of `stage` and returns a full fine-grained reading-position snapshot.
 */
export function captureStageScrollSnapshot(
  stage: HTMLElement,
  prevLastSeenSeq: number,
  currentNotifySeq: number,
  prevLastSeenEventSeq = 0,
): SessionScrollSnapshot {
  const distFromBottom = stage.scrollHeight - stage.scrollTop - stage.clientHeight;
  const atBottom = distFromBottom < AT_BOTTOM_THRESHOLD_PX;
  const stageTop = stage.getBoundingClientRect().top;

  const measuredReadNodes = [...stage.querySelectorAll<HTMLElement>('[data-read-anchor]')].filter(hasMeasuredRect);
  const useReadAnchor = measuredReadNodes.length > 0;
  const candidateNodes = useReadAnchor
    ? measuredReadNodes
    : [...stage.querySelectorAll<HTMLElement>('[data-turn-anchor]')];

  const bestNode = pickAnchorNode(candidateNodes, stageTop);
  const anchorId = bestNode
    ? (useReadAnchor ? bestNode.getAttribute('data-read-anchor') : bestNode.getAttribute('data-turn-anchor')) || undefined
    : undefined;
  const anchorOffset = bestNode ? Math.round((bestNode.getBoundingClientRect().top - stageTop) * 100) / 100 : 0;
  const lastSeenSeq = atBottom ? Math.max(prevLastSeenSeq, currentNotifySeq) : prevLastSeenSeq;

  const visibleRead = findHighestVisibleReadAnchor(stage);
  const latestRead = atBottom ? findLatestReadAnchorInStage(stage) : null;
  const lastSeenEventSeq = Math.max(prevLastSeenEventSeq, visibleRead?.seq ?? 0, latestRead?.seq ?? 0);

  return {
    atBottom,
    anchorId,
    ...(useReadAnchor && anchorId ? { anchorKind: 'read' as const } : {}),
    anchorOffset,
    scrollTop: Math.max(0, Math.round(stage.scrollTop)),
    lastSeenSeq,
    ...(lastSeenEventSeq > 0 ? { lastSeenEventSeq } : {}),
  };
}

/**
 * Restores `stage.scrollTop` preferentially by matching `[data-read-anchor]` / `[data-event-id]`
 * or `[data-turn-anchor]` relative pixel offset, falling back to `saved.scrollTop`.
 */
export function restoreStageScrollSnapshot(stage: HTMLElement, saved: SessionScrollSnapshot): boolean {
  let anchorEl: HTMLElement | null = null;
  if (saved.anchorId) {
    if (saved.anchorKind === 'read') {
      anchorEl = findReadAnchorElement(stage, saved.anchorId) ?? findTurnAnchorElement(stage, saved.anchorId);
    } else {
      anchorEl = findTurnAnchorElement(stage, saved.anchorId) ?? findReadAnchorElement(stage, saved.anchorId);
    }
  }
  if (!anchorEl && saved.anchorKind === 'read' && saved.lastSeenEventSeq && saved.lastSeenEventSeq > 0) {
    anchorEl = findReadAnchorByMaxSeq(stage, saved.lastSeenEventSeq);
  }
  if (anchorEl) {
    const curOffset = anchorEl.getBoundingClientRect().top - stage.getBoundingClientRect().top;
    const targetTop = Math.max(0, stage.scrollTop + (curOffset - saved.anchorOffset));
    stage.scrollTop = targetTop;
    return true;
  }
  stage.scrollTop = Math.max(0, saved.scrollTop);
  return false;
}

export interface UseSessionScrollMemoryOptions {
  taskId: string;
  worker?: string;
  stageRef: RefObject<HTMLDivElement | null>;
  tlRef: RefObject<HTMLDivElement | null>;
  attemptCount: number;
  humanSubscribed?: boolean;
  humanUnread?: boolean;
  humanNotifySeq?: number;
  remoteSeenEventSeq?: number;
  remoteSeenEventId?: string;
  displayOnly?: boolean;
  compact?: boolean;
}

export interface UseSessionScrollMemoryResult {
  onScroll: () => void;
  showScrollToBottom: boolean;
  hasNewReplies: boolean;
  scrollToBottom: () => void;
}

export function useSessionScrollMemory({
  taskId,
  worker,
  stageRef,
  tlRef,
  attemptCount,
  humanSubscribed = false,
  humanUnread = false,
  humanNotifySeq = 0,
  remoteSeenEventSeq = 0,
  remoteSeenEventId = '',
  displayOnly = false,
  compact = false,
}: UseSessionScrollMemoryOptions): UseSessionScrollMemoryResult {
  const qc = useQueryClient();
  const reviewCovered = useWorkbenchStore((s) => s.review !== null);
  const storeSeenCursor = useWorkbenchStore((s) => s.seenEvents[taskId]);
  const memoryKey = sessionScrollMemoryKey(taskId, worker);

  const effectiveRemoteSeenSeq = Math.max(storeSeenCursor?.seq ?? 0, remoteSeenEventSeq || 0);
  const effectiveRemoteSeenEventId =
    storeSeenCursor && storeSeenCursor.seq >= (remoteSeenEventSeq || 0)
      ? storeSeenCursor.eventId || remoteSeenEventId || ''
      : remoteSeenEventId || storeSeenCursor?.eventId || '';

  const stickRef = useRef(true);
  const lastSeenSeqRef = useRef(0);
  const lastSeenEventSeqRef = useRef(0);
  const lastSyncedEventSeqRef = useRef(0);
  const notifySeqRef = useRef(humanNotifySeq);
  notifySeqRef.current = humanNotifySeq;
  const remoteSeenRef = useRef({ seq: effectiveRemoteSeenSeq, eventId: effectiveRemoteSeenEventId });
  remoteSeenRef.current = { seq: effectiveRemoteSeenSeq, eventId: effectiveRemoteSeenEventId };
  const unreadRef = useRef(humanUnread);
  unreadRef.current = humanUnread;
  const subscribedRef = useRef(humanSubscribed);
  subscribedRef.current = humanSubscribed;
  const displayOnlyRef = useRef(displayOnly);
  displayOnlyRef.current = displayOnly;

  const initialSavedRef = useRef<SessionScrollSnapshot | undefined>(undefined);
  const hydratedRealRef = useRef(false);
  const activeRestoreTargetRef = useRef<SessionScrollSnapshot | null>(null);
  const userScrolledRef = useRef(false);
  const programmaticScrollRef = useRef(false);
  const programmaticTimerRef = useRef<number | undefined>(undefined);
  const scrollingToBottomRef = useRef(false);
  const smoothScrollTimerRef = useRef<number | undefined>(undefined);
  const saveTimerRef = useRef<number | undefined>(undefined);
  const readSyncTimerRef = useRef<number | undefined>(undefined);
  const latestSnapshotRef = useRef<SessionScrollSnapshot | null>(null);
  const lastAckedSeqRef = useRef(0);

  const [isAtBottom, setIsAtBottom] = useState(true);
  const [hasNewReplies, setHasNewReplies] = useState(false);

  const scheduleClearProgrammatic = useCallback((ms = 0) => {
    if (programmaticTimerRef.current !== undefined) {
      window.clearTimeout(programmaticTimerRef.current);
      programmaticTimerRef.current = undefined;
    }
    if (ms > 0) {
      programmaticTimerRef.current = window.setTimeout(() => {
        programmaticTimerRef.current = undefined;
        programmaticScrollRef.current = false;
      }, ms);
    } else if (typeof window !== 'undefined' && typeof window.requestAnimationFrame === 'function') {
      window.requestAnimationFrame(() => {
        programmaticScrollRef.current = false;
      });
    } else {
      programmaticScrollRef.current = false;
    }
  }, []);

  const clearSmoothScroll = useCallback(() => {
    scrollingToBottomRef.current = false;
    if (smoothScrollTimerRef.current !== undefined) {
      window.clearTimeout(smoothScrollTimerRef.current);
      smoothScrollTimerRef.current = undefined;
    }
  }, []);

  const flushVisibleReadEventNow = useCallback(
    (preferLatest = false) => {
      if (displayOnly || compact || worker || reviewCovered || !hydratedRealRef.current) return;
      if (typeof document !== 'undefined' && document.visibilityState !== 'visible') return;
      const stage = stageRef.current;
      if (!stage) return;
      const anchor = preferLatest
        ? (findLatestReadAnchorInStage(stage) ?? findHighestVisibleReadAnchor(stage))
        : findHighestVisibleReadAnchor(stage);
      if (!anchor || anchor.seq <= 0) return;
      const nextObservedSeq = Math.max(lastSeenEventSeqRef.current, anchor.seq);
      lastSeenEventSeqRef.current = nextObservedSeq;
      // Keep the restored/latest snapshot's local watermark in lockstep with what this device just
      // observed/synced, preserving the original pixel anchor so reopening never mistakes our own sync
      // for another device having read further ahead.
      if (activeRestoreTargetRef.current && nextObservedSeq > (activeRestoreTargetRef.current.lastSeenEventSeq ?? 0)) {
        const liveTop = stage.scrollHeight > 0 ? Math.max(0, Math.round(stage.scrollTop)) : activeRestoreTargetRef.current.scrollTop;
        const mergedTarget: SessionScrollSnapshot = {
          ...activeRestoreTargetRef.current,
          scrollTop: liveTop,
          lastSeenEventSeq: nextObservedSeq,
        };
        activeRestoreTargetRef.current = mergedTarget;
        latestSnapshotRef.current = mergedTarget;
        saveSessionScrollSnapshot(memoryKey, mergedTarget);
      } else if (latestSnapshotRef.current && nextObservedSeq > (latestSnapshotRef.current.lastSeenEventSeq ?? 0)) {
        const mergedSnap: SessionScrollSnapshot = {
          ...latestSnapshotRef.current,
          lastSeenEventSeq: nextObservedSeq,
        };
        latestSnapshotRef.current = mergedSnap;
        saveSessionScrollSnapshot(memoryKey, mergedSnap);
      }
      if (anchor.seq <= lastSyncedEventSeqRef.current) return;
      lastSyncedEventSeqRef.current = anchor.seq;
      useWorkbenchStore.getState().markTaskSeenEvent(taskId, anchor.seq, anchor.eventId || undefined);
    },
    [compact, displayOnly, memoryKey, reviewCovered, stageRef, taskId, worker],
  );

  const scheduleReadEventSync = useCallback(() => {
    if (displayOnly || compact || worker || reviewCovered || !hydratedRealRef.current) return;
    if (typeof document !== 'undefined' && document.visibilityState !== 'visible') return;
    if (readSyncTimerRef.current !== undefined) {
      window.clearTimeout(readSyncTimerRef.current);
    }
    readSyncTimerRef.current = window.setTimeout(() => {
      readSyncTimerRef.current = undefined;
      flushVisibleReadEventNow(false);
    }, READ_SYNC_DEBOUNCE_MS);
  }, [compact, displayOnly, flushVisibleReadEventNow, reviewCovered, worker]);

  const scheduleReadEventSyncRef = useRef(scheduleReadEventSync);
  scheduleReadEventSyncRef.current = scheduleReadEventSync;

  const sendHumanAckNow = useCallback(() => {
    if (displayOnly || compact || worker || reviewCovered) return;
    if (!subscribedRef.current || !unreadRef.current) return;
    const seq = notifySeqRef.current;
    if (seq <= 0 || seq <= lastAckedSeqRef.current) return;
    if (typeof document !== 'undefined' && document.visibilityState !== 'visible') return;
    lastAckedSeqRef.current = seq;
    void api
      .ackTaskHumanNotify(taskId, seq)
      .then((res) => {
        patchHumanNotifyAcrossCaches(qc, res);
        humanNotifications.markNotified(taskId, res.humanAckSeq > 0 ? res.humanAckSeq : seq);
      })
      .catch(() => {
        if (lastAckedSeqRef.current === seq) {
          lastAckedSeqRef.current = 0;
        }
      });
  }, [compact, displayOnly, qc, reviewCovered, taskId, worker]);

  const applyInitialPosition = useCallback(
    (
      stage: HTMLDivElement | null,
      saved: SessionScrollSnapshot | undefined,
      currentSeq: number,
      isPlaceholder: boolean,
      remoteSeq: number,
      remoteEventId: string,
    ) => {
      const localEventSeq = saved?.lastSeenEventSeq ?? 0;
      const useRemoteFallback = !isPlaceholder && remoteSeq > 0 && (!saved || remoteSeq > localEventSeq);

      if (useRemoteFallback) {
        const latestInStage = stage ? findLatestReadAnchorInStage(stage) : null;
        const remoteCoversLatest = Boolean(latestInStage && remoteSeq >= latestInStage.seq && !(currentSeq > remoteSeq));
        if (remoteCoversLatest) {
          stickRef.current = true;
          activeRestoreTargetRef.current = null;
          lastSeenSeqRef.current = Math.max(saved?.lastSeenSeq ?? 0, currentSeq);
          lastSeenEventSeqRef.current = Math.max(remoteSeq, latestInStage?.seq ?? 0);
          setIsAtBottom(true);
          setHasNewReplies(false);
          if (stage) {
            programmaticScrollRef.current = true;
            stage.scrollTop = stage.scrollHeight;
            scheduleClearProgrammatic();
            latestSnapshotRef.current = captureStageScrollSnapshot(
              stage,
              lastSeenSeqRef.current,
              lastSeenSeqRef.current,
              lastSeenEventSeqRef.current,
            );
          }
          return;
        }

        const remoteTarget: SessionScrollSnapshot = {
          atBottom: false,
          anchorId: remoteEventId || undefined,
          anchorKind: 'read',
          anchorOffset: REMOTE_RESTORE_TOP_OFFSET_PX,
          scrollTop: 0,
          lastSeenSeq: Math.max(saved?.lastSeenSeq ?? 0, remoteSeq),
          lastSeenEventSeq: remoteSeq,
        };
        stickRef.current = false;
        lastSeenSeqRef.current = remoteTarget.lastSeenSeq;
        lastSeenEventSeqRef.current = remoteSeq;
        activeRestoreTargetRef.current = remoteTarget;
        latestSnapshotRef.current = remoteTarget;

        let hideNonUnreadPill = false;
        const hasNewerAfterRemote = Boolean(
          (latestInStage && latestInStage.seq > remoteSeq) || currentSeq > remoteSeq || unreadRef.current,
        );
        if (stage) {
          programmaticScrollRef.current = true;
          restoreStageScrollSnapshot(stage, remoteTarget);
          scheduleClearProgrammatic();
          const dist = stage.scrollHeight - stage.scrollTop - stage.clientHeight;
          hideNonUnreadPill =
            !hasNewerAfterRemote &&
            stage.scrollHeight > 0 &&
            stage.clientHeight > 0 &&
            dist < AT_BOTTOM_THRESHOLD_PX;
        }
        setIsAtBottom(hideNonUnreadPill);
        setHasNewReplies(hasNewerAfterRemote);
        return;
      }

      const hasUnreadWhileAway = Boolean(!isPlaceholder && saved && currentSeq > saved.lastSeenSeq);
      const shouldStick = !saved || (saved.atBottom && !hasUnreadWhileAway);

      if (shouldStick) {
        stickRef.current = true;
        activeRestoreTargetRef.current = null;
        lastSeenSeqRef.current = isPlaceholder
          ? (saved?.lastSeenSeq ?? 0)
          : Math.max(saved?.lastSeenSeq ?? 0, currentSeq);
        lastSeenEventSeqRef.current = Math.max(localEventSeq, remoteSeq);
        setIsAtBottom(true);
        setHasNewReplies(false);
        if (stage) {
          programmaticScrollRef.current = true;
          stage.scrollTop = stage.scrollHeight;
          scheduleClearProgrammatic();
          latestSnapshotRef.current = captureStageScrollSnapshot(
            stage,
            lastSeenSeqRef.current,
            lastSeenSeqRef.current,
            lastSeenEventSeqRef.current,
          );
          if (latestSnapshotRef.current.lastSeenEventSeq) {
            lastSeenEventSeqRef.current = Math.max(lastSeenEventSeqRef.current, latestSnapshotRef.current.lastSeenEventSeq);
          }
        } else {
          latestSnapshotRef.current = {
            atBottom: true,
            anchorOffset: 0,
            scrollTop: 0,
            lastSeenSeq: lastSeenSeqRef.current,
            ...(lastSeenEventSeqRef.current > 0 ? { lastSeenEventSeq: lastSeenEventSeqRef.current } : {}),
          };
        }
        return;
      }

      stickRef.current = false;
      lastSeenSeqRef.current = saved!.lastSeenSeq;
      lastSeenEventSeqRef.current = Math.max(localEventSeq, remoteSeq);
      activeRestoreTargetRef.current = saved!;
      latestSnapshotRef.current = saved!;

      let hideNonUnreadPill = false;
      if (stage) {
        programmaticScrollRef.current = true;
        restoreStageScrollSnapshot(stage, saved!);
        scheduleClearProgrammatic();
        const dist = stage.scrollHeight - stage.scrollTop - stage.clientHeight;
        hideNonUnreadPill =
          !hasUnreadWhileAway &&
          !unreadRef.current &&
          stage.scrollHeight > 0 &&
          stage.clientHeight > 0 &&
          dist < AT_BOTTOM_THRESHOLD_PX;
      }

      // Never flip stickRef back to true when restoring !atBottom or unread-while-away,
      // so asynchronous content hydration / ResizeObserver cannot yank past new replies.
      setIsAtBottom(hideNonUnreadPill);
      setHasNewReplies(hasUnreadWhileAway || (!isPlaceholder && unreadRef.current));
    },
    [scheduleClearProgrammatic],
  );

  // Restore saved reading position (or cross-device seenEventId fallback / stick to bottom) on mount / session switch.
  useLayoutEffect(() => {
    const stage = stageRef.current;
    const inner = tlRef.current;
    const saved = loadSessionScrollSnapshot(memoryKey);
    const isPlaceholder = displayOnlyRef.current;
    const remote = remoteSeenRef.current;

    initialSavedRef.current = saved;
    hydratedRealRef.current = !isPlaceholder;
    userScrolledRef.current = false;
    lastAckedSeqRef.current = 0;
    lastSyncedEventSeqRef.current = remote.seq;
    clearSmoothScroll();

    applyInitialPosition(stage, saved, notifySeqRef.current, isPlaceholder, remote.seq, remote.eventId);

    const onUserScrollInput = (e: Event) => {
      if (e.type === 'pointerdown' && e.target !== stage) return;
      userScrolledRef.current = true;
      programmaticScrollRef.current = false;
      activeRestoreTargetRef.current = null;
      if (scrollingToBottomRef.current) {
        clearSmoothScroll();
      }
    };
    const onTouchStart = () => {
      if (scrollingToBottomRef.current) {
        clearSmoothScroll();
      }
    };
    stage?.addEventListener('wheel', onUserScrollInput, { passive: true });
    stage?.addEventListener('touchmove', onUserScrollInput, { passive: true });
    stage?.addEventListener('touchstart', onTouchStart, { passive: true });
    stage?.addEventListener('pointerdown', onUserScrollInput, { passive: true });

    const ro =
      typeof ResizeObserver === 'function'
        ? new ResizeObserver(() => {
            const st = stageRef.current;
            if (!st) return;
            if (stickRef.current) {
              programmaticScrollRef.current = true;
              st.scrollTop = st.scrollHeight;
              scheduleClearProgrammatic();
              scheduleReadEventSyncRef.current();
              return;
            }
            if (!userScrolledRef.current && activeRestoreTargetRef.current) {
              programmaticScrollRef.current = true;
              restoreStageScrollSnapshot(st, activeRestoreTargetRef.current);
              scheduleClearProgrammatic();
            }
            const dist = st.scrollHeight - st.scrollTop - st.clientHeight;
            if (dist >= AT_BOTTOM_THRESHOLD_PX) {
              setIsAtBottom(false);
            }
            scheduleReadEventSyncRef.current();
          })
        : null;
    if (ro && inner) {
      ro.observe(inner);
    }

    // Observe same-turn streaming / delayed raw hydration additions or seq updates so visible
    // read-event anchors sync even when attemptCount does not change or ResizeObserver does not fire.
    const mo =
      typeof MutationObserver === 'function' && inner
        ? new MutationObserver(() => {
            scheduleReadEventSyncRef.current();
          })
        : null;
    if (mo && inner) {
      mo.observe(inner, { childList: true, subtree: true, attributes: true, attributeFilter: ['data-read-seq'] });
    }

    return () => {
      if (saveTimerRef.current !== undefined) {
        window.clearTimeout(saveTimerRef.current);
        saveTimerRef.current = undefined;
      }
      if (readSyncTimerRef.current !== undefined) {
        window.clearTimeout(readSyncTimerRef.current);
        readSyncTimerRef.current = undefined;
      }
      if (programmaticTimerRef.current !== undefined) {
        window.clearTimeout(programmaticTimerRef.current);
        programmaticTimerRef.current = undefined;
      }
      clearSmoothScroll();
      stage?.removeEventListener('wheel', onUserScrollInput);
      stage?.removeEventListener('touchmove', onUserScrollInput);
      stage?.removeEventListener('touchstart', onTouchStart);
      stage?.removeEventListener('pointerdown', onUserScrollInput);
      ro?.disconnect();
      mo?.disconnect();

      if (!hydratedRealRef.current && !userScrolledRef.current) {
        return;
      }

      const liveStage = stageRef.current ?? stage;
      const mergedObservedSeq = Math.max(lastSeenEventSeqRef.current, lastSyncedEventSeqRef.current);
      let finalSnap: SessionScrollSnapshot | null = null;
      if (!userScrolledRef.current && activeRestoreTargetRef.current) {
        const liveTop =
          liveStage && liveStage.isConnected && liveStage.scrollHeight > 0
            ? Math.max(0, Math.round(liveStage.scrollTop))
            : activeRestoreTargetRef.current.scrollTop;
        const targetEventSeq = Math.max(activeRestoreTargetRef.current.lastSeenEventSeq ?? 0, mergedObservedSeq);
        finalSnap = {
          ...activeRestoreTargetRef.current,
          scrollTop: liveTop,
          ...(targetEventSeq > 0 ? { lastSeenEventSeq: targetEventSeq } : {}),
        };
      } else if (liveStage && liveStage.isConnected) {
        const captured = captureStageScrollSnapshot(
          liveStage,
          lastSeenSeqRef.current,
          notifySeqRef.current,
          mergedObservedSeq,
        );
        if (
          !userScrolledRef.current &&
          latestSnapshotRef.current &&
          liveStage.scrollHeight === 0 &&
          liveStage.clientHeight === 0
        ) {
          const prevEventSeq = Math.max(latestSnapshotRef.current.lastSeenEventSeq ?? 0, mergedObservedSeq);
          finalSnap = {
            ...latestSnapshotRef.current,
            ...(prevEventSeq > 0 ? { lastSeenEventSeq: prevEventSeq } : {}),
          };
        } else {
          const finalEventSeq = Math.max(mergedObservedSeq, captured.lastSeenEventSeq ?? 0);
          finalSnap = {
            ...captured,
            atBottom: stickRef.current && captured.atBottom,
            lastSeenSeq:
              stickRef.current && hydratedRealRef.current
                ? Math.max(lastSeenSeqRef.current, notifySeqRef.current)
                : lastSeenSeqRef.current,
            ...(finalEventSeq > 0 ? { lastSeenEventSeq: finalEventSeq } : {}),
          };
        }
      } else if (latestSnapshotRef.current) {
        const fallbackEventSeq = Math.max(latestSnapshotRef.current.lastSeenEventSeq ?? 0, mergedObservedSeq);
        finalSnap = {
          ...latestSnapshotRef.current,
          ...(fallbackEventSeq > 0 ? { lastSeenEventSeq: fallbackEventSeq } : {}),
        };
      }
      if (finalSnap) {
        saveSessionScrollSnapshot(memoryKey, finalSnap);
      }
    };
  }, [memoryKey, stageRef, tlRef, applyInitialPosition, clearSmoothScroll, scheduleClearProgrammatic]);

  // Re-evaluate restore once the first real timeline replaces placeholder data (if user hasn't scrolled).
  useLayoutEffect(() => {
    if (displayOnly || hydratedRealRef.current) return;
    hydratedRealRef.current = true;
    if (userScrolledRef.current) {
      if (!stickRef.current && (humanUnread || humanNotifySeq > lastSeenSeqRef.current)) {
        setHasNewReplies(true);
      }
      return;
    }
    const remote = remoteSeenRef.current;
    lastSyncedEventSeqRef.current = Math.max(lastSyncedEventSeqRef.current, remote.seq);
    applyInitialPosition(stageRef.current, initialSavedRef.current, humanNotifySeq, false, remote.seq, remote.eventId);
  }, [displayOnly, humanNotifySeq, humanUnread, memoryKey, stageRef, applyInitialPosition]);

  // Recalibrate saved anchor/scrollTop if turns mount asynchronously before user interacts.
  useLayoutEffect(() => {
    const target = activeRestoreTargetRef.current;
    const stage = stageRef.current;
    if (!target || !stage || userScrolledRef.current || stickRef.current) return;
    programmaticScrollRef.current = true;
    restoreStageScrollSnapshot(stage, target);
    scheduleClearProgrammatic();
  }, [attemptCount, memoryKey, stageRef, scheduleClearProgrammatic]);

  // Track incoming high-signal replies arriving while viewing the session.
  useEffect(() => {
    if (displayOnly || !hydratedRealRef.current) return;
    if (stickRef.current) {
      if (humanNotifySeq > lastSeenSeqRef.current) {
        lastSeenSeqRef.current = humanNotifySeq;
        if (latestSnapshotRef.current) {
          latestSnapshotRef.current = {
            ...latestSnapshotRef.current,
            lastSeenSeq: lastSeenSeqRef.current,
          };
        }
      }
      setHasNewReplies(false);
    } else if (humanUnread || humanNotifySeq > lastSeenSeqRef.current) {
      setHasNewReplies(true);
    }
  }, [displayOnly, humanNotifySeq, humanUnread]);

  // Debounced visible read-event anchor sync on mount, attempt hydration, focus, and tab visibility return.
  useEffect(() => {
    if (displayOnly || !hydratedRealRef.current || compact || worker || reviewCovered) return;
    scheduleReadEventSync();
    document.addEventListener('visibilitychange', scheduleReadEventSync);
    window.addEventListener('focus', scheduleReadEventSync);
    return () => {
      if (readSyncTimerRef.current !== undefined) {
        window.clearTimeout(readSyncTimerRef.current);
        readSyncTimerRef.current = undefined;
      }
      document.removeEventListener('visibilitychange', scheduleReadEventSync);
      window.removeEventListener('focus', scheduleReadEventSync);
    };
  }, [attemptCount, compact, displayOnly, memoryKey, reviewCovered, scheduleReadEventSync, worker]);

  // Debounced in-presence auto human-ack when visible and at bottom.
  useEffect(() => {
    if (displayOnly || !hydratedRealRef.current || compact || worker || reviewCovered) return;
    if (!humanSubscribed || !humanUnread || humanNotifySeq <= 0 || !isAtBottom) return;
    if (humanNotifySeq <= lastAckedSeqRef.current) return;

    let timer: number | undefined;
    const scheduleAck = () => {
      if (typeof document !== 'undefined' && document.visibilityState !== 'visible') return;
      if (timer !== undefined) window.clearTimeout(timer);
      timer = window.setTimeout(() => {
        timer = undefined;
        sendHumanAckNow();
      }, HUMAN_ACK_DEBOUNCE_MS);
    };

    scheduleAck();
    document.addEventListener('visibilitychange', scheduleAck);
    window.addEventListener('focus', scheduleAck);
    return () => {
      if (timer !== undefined) window.clearTimeout(timer);
      document.removeEventListener('visibilitychange', scheduleAck);
      window.removeEventListener('focus', scheduleAck);
    };
  }, [
    compact,
    displayOnly,
    humanNotifySeq,
    humanSubscribed,
    humanUnread,
    isAtBottom,
    reviewCovered,
    sendHumanAckNow,
    worker,
  ]);

  const onScroll = useCallback(() => {
    const el = stageRef.current;
    if (!el) return;
    if (programmaticScrollRef.current) return;

    const dist = el.scrollHeight - el.scrollTop - el.clientHeight;
    if (scrollingToBottomRef.current) {
      if (dist < AT_BOTTOM_THRESHOLD_PX) {
        clearSmoothScroll();
      } else {
        return;
      }
    }

    userScrolledRef.current = true;
    activeRestoreTargetRef.current = null;

    const effectiveNotifySeq = hydratedRealRef.current ? notifySeqRef.current : lastSeenSeqRef.current;
    const snap = captureStageScrollSnapshot(el, lastSeenSeqRef.current, effectiveNotifySeq, lastSeenEventSeqRef.current);
    stickRef.current = snap.atBottom;
    lastSeenSeqRef.current = snap.lastSeenSeq;
    if (snap.lastSeenEventSeq && snap.lastSeenEventSeq > lastSeenEventSeqRef.current) {
      lastSeenEventSeqRef.current = snap.lastSeenEventSeq;
    }
    latestSnapshotRef.current = snap;
    setIsAtBottom(snap.atBottom);
    if (snap.atBottom) {
      setHasNewReplies(false);
    }

    scheduleReadEventSync();

    if (saveTimerRef.current === undefined) {
      saveTimerRef.current = window.setTimeout(() => {
        saveTimerRef.current = undefined;
        if (latestSnapshotRef.current) {
          saveSessionScrollSnapshot(memoryKey, latestSnapshotRef.current);
        }
      }, SCROLL_SAVE_THROTTLE_MS);
    }
  }, [clearSmoothScroll, memoryKey, scheduleReadEventSync, stageRef]);

  const scrollToBottom = useCallback(() => {
    const st = stageRef.current;
    userScrolledRef.current = true;
    activeRestoreTargetRef.current = null;
    stickRef.current = true;
    if (hydratedRealRef.current) {
      lastSeenSeqRef.current = Math.max(lastSeenSeqRef.current, notifySeqRef.current);
    }
    setIsAtBottom(true);
    setHasNewReplies(false);

    if (st) {
      scrollingToBottomRef.current = true;
      if (smoothScrollTimerRef.current !== undefined) {
        window.clearTimeout(smoothScrollTimerRef.current);
      }
      smoothScrollTimerRef.current = window.setTimeout(() => {
        scrollingToBottomRef.current = false;
        smoothScrollTimerRef.current = undefined;
      }, 900);

      if (typeof st.scrollTo === 'function') {
        st.scrollTo({ top: st.scrollHeight, behavior: 'smooth' });
      } else {
        st.scrollTop = st.scrollHeight;
      }

      const latestRead = findLatestReadAnchorInStage(st);
      if (latestRead && latestRead.seq > lastSeenEventSeqRef.current) {
        lastSeenEventSeqRef.current = latestRead.seq;
      }
      const snap: SessionScrollSnapshot = {
        atBottom: true,
        anchorId: latestRead?.eventId || latestSnapshotRef.current?.anchorId,
        ...(latestRead?.eventId ? { anchorKind: 'read' as const } : {}),
        anchorOffset: 0,
        scrollTop: st.scrollHeight,
        lastSeenSeq: lastSeenSeqRef.current,
        ...(lastSeenEventSeqRef.current > 0 ? { lastSeenEventSeq: lastSeenEventSeqRef.current } : {}),
      };
      latestSnapshotRef.current = snap;
      saveSessionScrollSnapshot(memoryKey, snap);
    }

    flushVisibleReadEventNow(true);
    sendHumanAckNow();
  }, [flushVisibleReadEventNow, memoryKey, sendHumanAckNow, stageRef]);

  return {
    onScroll,
    showScrollToBottom: !isAtBottom,
    hasNewReplies,
    scrollToBottom,
  };
}
