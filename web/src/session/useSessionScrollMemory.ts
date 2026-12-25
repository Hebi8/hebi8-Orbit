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
  anchorOffset: number;
  scrollTop: number;
  lastSeenSeq: number;
}

export const AT_BOTTOM_THRESHOLD_PX = 100;
export const NEW_REPLY_BELOW_FOLD_PX = 24;
export const MAX_SCROLL_MEMORY_ENTRIES = 100;
const SCROLL_SAVE_THROTTLE_MS = 140;
const HUMAN_ACK_DEBOUNCE_MS = 320;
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
        const rec = v as Partial<SessionScrollSnapshot>;
        cache.set(k, {
          atBottom: Boolean(rec.atBottom),
          anchorId: typeof rec.anchorId === 'string' && rec.anchorId ? rec.anchorId : undefined,
          anchorOffset: typeof rec.anchorOffset === 'number' && Number.isFinite(rec.anchorOffset) ? rec.anchorOffset : 0,
          scrollTop: typeof rec.scrollTop === 'number' && Number.isFinite(rec.scrollTop) ? Math.max(0, rec.scrollTop) : 0,
          lastSeenSeq:
            typeof rec.lastSeenSeq === 'number' && Number.isFinite(rec.lastSeenSeq) && rec.lastSeenSeq > 0
              ? Math.trunc(rec.lastSeenSeq)
              : 0,
        });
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
    const normalized: SessionScrollSnapshot = {
      atBottom: Boolean(snap.atBottom),
      anchorId: snap.anchorId || undefined,
      anchorOffset: Number.isFinite(snap.anchorOffset) ? Math.round(snap.anchorOffset * 100) / 100 : 0,
      scrollTop: Number.isFinite(snap.scrollTop) ? Math.max(0, Math.round(snap.scrollTop)) : 0,
      lastSeenSeq: Number.isFinite(snap.lastSeenSeq) && snap.lastSeenSeq > 0 ? Math.trunc(snap.lastSeenSeq) : 0,
    };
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

/**
 * Finds the `[data-turn-anchor]` node closest to the viewport top edge of `stage`
 * and returns a full reading-position snapshot.
 */
export function captureStageScrollSnapshot(
  stage: HTMLElement,
  prevLastSeenSeq: number,
  currentNotifySeq: number,
): SessionScrollSnapshot {
  const distFromBottom = stage.scrollHeight - stage.scrollTop - stage.clientHeight;
  const atBottom = distFromBottom < AT_BOTTOM_THRESHOLD_PX;
  const stageTop = stage.getBoundingClientRect().top;
  const nodes = stage.querySelectorAll<HTMLElement>('[data-turn-anchor]');

  let bestNode: HTMLElement | null = null;
  let bestAbsDist = Number.POSITIVE_INFINITY;

  // Prefer a turn straddling the top edge of the stage (actively being read).
  for (const node of nodes) {
    const rect = node.getBoundingClientRect();
    if (rect.top <= stageTop + 8 && rect.bottom > stageTop) {
      bestNode = node;
      break;
    }
  }
  if (!bestNode) {
    for (const node of nodes) {
      const rect = node.getBoundingClientRect();
      if (rect.bottom > stageTop) {
        bestNode = node;
        break;
      }
    }
  }
  if (!bestNode) {
    for (const node of nodes) {
      const rect = node.getBoundingClientRect();
      const absDist = Math.abs(rect.top - stageTop);
      if (absDist < bestAbsDist) {
        bestAbsDist = absDist;
        bestNode = node;
      }
    }
  }

  const anchorId = bestNode?.getAttribute('data-turn-anchor') || undefined;
  const anchorOffset = bestNode ? Math.round((bestNode.getBoundingClientRect().top - stageTop) * 100) / 100 : 0;
  const lastSeenSeq = atBottom ? Math.max(prevLastSeenSeq, currentNotifySeq) : prevLastSeenSeq;

  return {
    atBottom,
    anchorId,
    anchorOffset,
    scrollTop: Math.max(0, Math.round(stage.scrollTop)),
    lastSeenSeq,
  };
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

/**
 * Restores `stage.scrollTop` preferentially by matching `[data-turn-anchor]` relative offset,
 * falling back to `saved.scrollTop` when the anchor is not currently mounted.
 */
export function restoreStageScrollSnapshot(stage: HTMLElement, saved: SessionScrollSnapshot): boolean {
  if (saved.anchorId) {
    const anchorEl = findTurnAnchorElement(stage, saved.anchorId);
    if (anchorEl) {
      const curOffset = anchorEl.getBoundingClientRect().top - stage.getBoundingClientRect().top;
      const targetTop = Math.max(0, stage.scrollTop + (curOffset - saved.anchorOffset));
      stage.scrollTop = targetTop;
      return true;
    }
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
  displayOnly = false,
  compact = false,
}: UseSessionScrollMemoryOptions): UseSessionScrollMemoryResult {
  const qc = useQueryClient();
  const reviewCovered = useWorkbenchStore((s) => s.review !== null);
  const memoryKey = sessionScrollMemoryKey(taskId, worker);

  const stickRef = useRef(true);
  const lastSeenSeqRef = useRef(0);
  const notifySeqRef = useRef(humanNotifySeq);
  notifySeqRef.current = humanNotifySeq;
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
    (stage: HTMLDivElement | null, saved: SessionScrollSnapshot | undefined, currentSeq: number, isPlaceholder: boolean) => {
      const hasUnreadWhileAway = Boolean(!isPlaceholder && saved && currentSeq > saved.lastSeenSeq);
      const shouldStick = !saved || (saved.atBottom && !hasUnreadWhileAway);

      if (shouldStick) {
        stickRef.current = true;
        activeRestoreTargetRef.current = null;
        lastSeenSeqRef.current = isPlaceholder
          ? (saved?.lastSeenSeq ?? 0)
          : Math.max(saved?.lastSeenSeq ?? 0, currentSeq);
        setIsAtBottom(true);
        setHasNewReplies(false);
        if (stage) {
          programmaticScrollRef.current = true;
          stage.scrollTop = stage.scrollHeight;
          scheduleClearProgrammatic();
          latestSnapshotRef.current = captureStageScrollSnapshot(stage, lastSeenSeqRef.current, lastSeenSeqRef.current);
        } else {
          latestSnapshotRef.current = {
            atBottom: true,
            anchorOffset: 0,
            scrollTop: 0,
            lastSeenSeq: lastSeenSeqRef.current,
          };
        }
        return;
      }

      stickRef.current = false;
      lastSeenSeqRef.current = saved!.lastSeenSeq;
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

  // Restore saved reading position (or stick to bottom) on mount / session switch, and save on leave.
  useLayoutEffect(() => {
    const stage = stageRef.current;
    const inner = tlRef.current;
    const saved = loadSessionScrollSnapshot(memoryKey);
    const isPlaceholder = displayOnlyRef.current;

    initialSavedRef.current = saved;
    hydratedRealRef.current = !isPlaceholder;
    userScrolledRef.current = false;
    lastAckedSeqRef.current = 0;
    clearSmoothScroll();

    applyInitialPosition(stage, saved, notifySeqRef.current, isPlaceholder);

    // Stop auto-recalibration or smooth-scroll suppression immediately on real user scroll input.
    const onUserScrollInput = (e: Event) => {
      if (e.type === 'pointerdown' && e.target !== stage) return;
      userScrolledRef.current = true;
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
              return;
            }
            // Never pull to bottom when stickRef is false; recalibrate saved anchor/scrollTop
            // while historical prose or worker stream hydrates until the user interacts.
            if (!userScrolledRef.current && activeRestoreTargetRef.current) {
              programmaticScrollRef.current = true;
              restoreStageScrollSnapshot(st, activeRestoreTargetRef.current);
              scheduleClearProgrammatic();
            }
            const dist = st.scrollHeight - st.scrollTop - st.clientHeight;
            if (dist >= AT_BOTTOM_THRESHOLD_PX) {
              setIsAtBottom(false);
            }
          })
        : null;
    if (ro && inner) {
      ro.observe(inner);
    }

    return () => {
      if (saveTimerRef.current !== undefined) {
        window.clearTimeout(saveTimerRef.current);
        saveTimerRef.current = undefined;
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

      // If leaving while still showing stale placeholder data and user never scrolled, keep original saved memory intact.
      if (!hydratedRealRef.current && !userScrolledRef.current) {
        return;
      }

      const liveStage = stageRef.current ?? stage;
      let finalSnap: SessionScrollSnapshot | null = null;
      if (!userScrolledRef.current && activeRestoreTargetRef.current) {
        finalSnap = activeRestoreTargetRef.current;
      } else if (liveStage && liveStage.isConnected) {
        const captured = captureStageScrollSnapshot(liveStage, lastSeenSeqRef.current, notifySeqRef.current);
        if (!userScrolledRef.current && latestSnapshotRef.current && liveStage.scrollHeight === 0 && liveStage.clientHeight === 0) {
          finalSnap = latestSnapshotRef.current;
        } else {
          finalSnap = {
            ...captured,
            atBottom: stickRef.current && captured.atBottom,
            lastSeenSeq:
              stickRef.current && hydratedRealRef.current
                ? Math.max(lastSeenSeqRef.current, notifySeqRef.current)
                : lastSeenSeqRef.current,
          };
        }
      } else {
        finalSnap = latestSnapshotRef.current;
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
    applyInitialPosition(stageRef.current, initialSavedRef.current, humanNotifySeq, false);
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
    const snap = captureStageScrollSnapshot(el, lastSeenSeqRef.current, effectiveNotifySeq);
    stickRef.current = snap.atBottom;
    lastSeenSeqRef.current = snap.lastSeenSeq;
    latestSnapshotRef.current = snap;
    setIsAtBottom(snap.atBottom);
    if (snap.atBottom) {
      setHasNewReplies(false);
    }

    if (saveTimerRef.current === undefined) {
      saveTimerRef.current = window.setTimeout(() => {
        saveTimerRef.current = undefined;
        if (latestSnapshotRef.current) {
          saveSessionScrollSnapshot(memoryKey, latestSnapshotRef.current);
        }
      }, SCROLL_SAVE_THROTTLE_MS);
    }
  }, [clearSmoothScroll, memoryKey, stageRef]);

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

      const snap: SessionScrollSnapshot = {
        atBottom: true,
        anchorId: latestSnapshotRef.current?.anchorId,
        anchorOffset: 0,
        scrollTop: st.scrollHeight,
        lastSeenSeq: lastSeenSeqRef.current,
      };
      latestSnapshotRef.current = snap;
      saveSessionScrollSnapshot(memoryKey, snap);
    }

    sendHumanAckNow();
  }, [memoryKey, sendHumanAckNow, stageRef]);

  return {
    onScroll,
    showScrollToBottom: !isAtBottom,
    hasNewReplies,
    scrollToBottom,
  };
}
