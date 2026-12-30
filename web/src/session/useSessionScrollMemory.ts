import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type RefObject } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { api } from '../lib/api';
import { humanNotifications } from '../lib/humanNotifications';
import { patchHumanNotifyAcrossCaches } from '../lib/realtimeInvalidations';
import { useWorkbenchStore } from '../store/useWorkbenchStore';
import {
  applySubpixelBottomCompensation,
  AT_BOTTOM_THRESHOLD_PX,
  captureStageScrollSnapshot,
  clearSubpixelTopCompensation,
  computeSubpixelTopCompensation,
  createSessionScrollStore,
  findHighestVisibleReadAnchor,
  findLatestReadAnchorInStage,
  findReadAnchorElement,
  loadSessionScrollSnapshot,
  MAX_SCROLL_MEMORY_ENTRIES,
  resetSessionScrollMemory,
  restoreStageScrollSnapshot,
  saveSessionScrollSnapshot,
  sessionScrollMemoryKey,
  type SessionScrollSnapshot,
  type StorageLike,
  type VisibleReadAnchor,
} from './sessionScrollSnapshot';

export {
  applySubpixelBottomCompensation,
  AT_BOTTOM_THRESHOLD_PX,
  captureStageScrollSnapshot,
  clearSubpixelTopCompensation,
  computeSubpixelTopCompensation,
  createSessionScrollStore,
  findHighestVisibleReadAnchor,
  findLatestReadAnchorInStage,
  findReadAnchorElement,
  loadSessionScrollSnapshot,
  MAX_SCROLL_MEMORY_ENTRIES,
  resetSessionScrollMemory,
  restoreStageScrollSnapshot,
  saveSessionScrollSnapshot,
  sessionScrollMemoryKey,
  type SessionScrollSnapshot,
  type StorageLike,
  type VisibleReadAnchor,
};

const SCROLL_SAVE_THROTTLE_MS = 140;
const HUMAN_ACK_DEBOUNCE_MS = 320;
const READ_SYNC_DEBOUNCE_MS = 320;
const REMOTE_RESTORE_TOP_OFFSET_PX = 16;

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
  restoreTurnId?: string;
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
  const pendingRemoteHydrationRef = useRef<{ remoteSeq: number; remoteEventId: string } | null>(null);
  const userScrolledRef = useRef(false);
  const userInputUntilRef = useRef(0);
  const programmaticScrollRef = useRef(false);
  const lastProgrammaticTopRef = useRef<number | null>(null);
  const lastObservedDimsRef = useRef<{ scrollHeight: number; clientHeight: number }>({
    scrollHeight: 0,
    clientHeight: 0,
  });
  const programmaticTimerRef = useRef<number | undefined>(undefined);
  const scrollingToBottomRef = useRef(false);
  const smoothScrollTimerRef = useRef<number | undefined>(undefined);
  const saveTimerRef = useRef<number | undefined>(undefined);
  const readSyncTimerRef = useRef<number | undefined>(undefined);
  const latestSnapshotRef = useRef<SessionScrollSnapshot | null>(null);
  const lastAckedSeqRef = useRef(0);

  const [isAtBottom, setIsAtBottom] = useState(true);
  const [hasNewReplies, setHasNewReplies] = useState(false);
  const [restoreClearedForKey, setRestoreClearedForKey] = useState<string | null>(null);
  const [activeRestoreKey, setActiveRestoreKey] = useState(memoryKey);
  if (activeRestoreKey !== memoryKey) {
    setActiveRestoreKey(memoryKey);
    if (restoreClearedForKey !== null) {
      setRestoreClearedForKey(null);
     }
  }
  const isRestoreCleared = activeRestoreKey === memoryKey && restoreClearedForKey === memoryKey;
  const clearRestorePriority = useCallback(() => {
    setRestoreClearedForKey((prev) => (prev === memoryKey ? prev : memoryKey));
  }, [memoryKey]);
  const restoreTurnId = useMemo(() => {
    if (isRestoreCleared) return undefined;
    const saved = loadSessionScrollSnapshot(memoryKey);
    const localEventSeq = saved?.lastSeenEventSeq ?? 0;
    const useRemote = !displayOnly && effectiveRemoteSeenSeq > 0 && (!saved || effectiveRemoteSeenSeq > localEventSeq);
    if (useRemote) {
      return effectiveRemoteSeenEventId || undefined;
    }
    const hasUnreadWhileAway = Boolean(!displayOnly && saved && humanNotifySeq > saved.lastSeenSeq);
    const shouldStick = !saved || (saved.atBottom && !hasUnreadWhileAway);
    if (shouldStick || !saved) return undefined;
    return saved.turnAnchorId || saved.anchorId;
  }, [displayOnly, effectiveRemoteSeenEventId, effectiveRemoteSeenSeq, humanNotifySeq, isRestoreCleared, memoryKey]);

  const syncScrollManagedAttr = useCallback(
    (stage: HTMLElement | null) => {
      if (!stage) return;
      if (stickRef.current || activeRestoreTargetRef.current !== null) {
        stage.dataset.scrollManaged = 'true';
      } else {
        delete stage.dataset.scrollManaged;
        clearSubpixelTopCompensation(tlRef.current);
      }
    },
    [tlRef],
  );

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

  const writeProgrammaticScroll = useCallback(
    (stage: HTMLElement, apply: () => void) => {
      programmaticScrollRef.current = true;
      syncScrollManagedAttr(stage);
      apply();
      lastProgrammaticTopRef.current = stage.scrollTop;
      lastObservedDimsRef.current = {
        scrollHeight: stage.scrollHeight,
        clientHeight: stage.clientHeight,
      };
      scheduleClearProgrammatic();
    },
    [scheduleClearProgrammatic, syncScrollManagedAttr],
  );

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
        const hasUnreadNotifyAfterRemote = unreadRef.current && currentSeq > remoteSeq;
        const remoteCoversLatest = Boolean(
          latestInStage && remoteSeq >= latestInStage.seq && !hasUnreadNotifyAfterRemote,
        );
        if (remoteCoversLatest) {
          pendingRemoteHydrationRef.current = null;
          stickRef.current = true;
          activeRestoreTargetRef.current = null;
          clearRestorePriority();
          lastSeenSeqRef.current = Math.max(saved?.lastSeenSeq ?? 0, currentSeq);
          lastSeenEventSeqRef.current = Math.max(remoteSeq, latestInStage?.seq ?? 0);
          setIsAtBottom(true);
          setHasNewReplies(false);
          if (stage) {
            writeProgrammaticScroll(stage, () => {
              applySubpixelBottomCompensation(stage, tlRef.current);
              stage.scrollTop = stage.scrollHeight;
            });
            latestSnapshotRef.current = captureStageScrollSnapshot(
              stage,
              lastSeenSeqRef.current,
              lastSeenSeqRef.current,
              lastSeenEventSeqRef.current,
            );
          }
          return;
        }

        pendingRemoteHydrationRef.current = !latestInStage ? { remoteSeq, remoteEventId } : null;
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
          (latestInStage && latestInStage.seq > remoteSeq) || hasUnreadNotifyAfterRemote || unreadRef.current,
        );
        if (stage) {
          writeProgrammaticScroll(stage, () => {
            restoreStageScrollSnapshot(stage, remoteTarget, tlRef.current);
          });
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

      pendingRemoteHydrationRef.current = null;

      const hasUnreadWhileAway = Boolean(!isPlaceholder && saved && currentSeq > saved.lastSeenSeq);
      const shouldStick = !saved || (saved.atBottom && !hasUnreadWhileAway);

      if (shouldStick) {
        stickRef.current = true;
        activeRestoreTargetRef.current = null;
        clearRestorePriority();
        lastSeenSeqRef.current = isPlaceholder
          ? (saved?.lastSeenSeq ?? 0)
          : Math.max(saved?.lastSeenSeq ?? 0, currentSeq);
        lastSeenEventSeqRef.current = Math.max(localEventSeq, remoteSeq);
        setIsAtBottom(true);
        setHasNewReplies(false);
        if (stage) {
          writeProgrammaticScroll(stage, () => {
            applySubpixelBottomCompensation(stage, tlRef.current);
            stage.scrollTop = stage.scrollHeight;
          });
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
        writeProgrammaticScroll(stage, () => {
          restoreStageScrollSnapshot(stage, saved!, tlRef.current);
        });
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
    [clearRestorePriority, tlRef, writeProgrammaticScroll],
  );

  const reconcileHydratedRemoteRestore = useCallback((): boolean => {
    const pending = pendingRemoteHydrationRef.current;
    const st = stageRef.current;
    if (!pending || !st || userScrolledRef.current || !hydratedRealRef.current) return false;
    const latest = findLatestReadAnchorInStage(st);
    if (!latest) return false;
    pendingRemoteHydrationRef.current = null;
    const remote = remoteSeenRef.current;
    const effectiveSeq = Math.max(pending.remoteSeq, remote.seq);
    const effectiveId =
      remote.seq >= pending.remoteSeq ? remote.eventId || pending.remoteEventId : pending.remoteEventId;
    applyInitialPosition(st, initialSavedRef.current, notifySeqRef.current, false, effectiveSeq, effectiveId);
    return true;
  }, [applyInitialPosition, stageRef]);

  const reconcileHydratedRemoteRestoreRef = useRef(reconcileHydratedRemoteRestore);
  reconcileHydratedRemoteRestoreRef.current = reconcileHydratedRemoteRestore;

  // Restore saved reading position (or cross-device seenEventId fallback / stick to bottom) on mount / session switch.
  useLayoutEffect(() => {
    const stage = stageRef.current;
    const inner = tlRef.current;
    const saved = loadSessionScrollSnapshot(memoryKey);
    const isPlaceholder = displayOnlyRef.current;
    const remote = remoteSeenRef.current;

    initialSavedRef.current = saved;
    hydratedRealRef.current = !isPlaceholder;
    pendingRemoteHydrationRef.current = null;
    userScrolledRef.current = false;
    userInputUntilRef.current = 0;
    lastProgrammaticTopRef.current = null;
    lastObservedDimsRef.current = { scrollHeight: 0, clientHeight: 0 };
    lastAckedSeqRef.current = 0;
    lastSyncedEventSeqRef.current = remote.seq;
    clearSmoothScroll();

    applyInitialPosition(stage, saved, notifySeqRef.current, isPlaceholder, remote.seq, remote.eventId);

    const onUserScrollInput = (e: Event) => {
      if (e.type === 'pointerdown' && e.target !== stage) return;
      userInputUntilRef.current = Date.now() + 600;
      userScrolledRef.current = true;
      programmaticScrollRef.current = false;
      lastProgrammaticTopRef.current = null;
      activeRestoreTargetRef.current = null;
      pendingRemoteHydrationRef.current = null;
      clearRestorePriority();
      syncScrollManagedAttr(stage);
      if (scrollingToBottomRef.current) {
        clearSmoothScroll();
      }
    };
    const onScrollKeyDown = (e: KeyboardEvent) => {
      if (
        e.key !== 'PageUp' &&
        e.key !== 'PageDown' &&
        e.key !== 'Home' &&
        e.key !== 'End' &&
        e.key !== 'ArrowUp' &&
        e.key !== 'ArrowDown' &&
        e.key !== ' '
      ) {
        return;
      }
      const tgt = e.target as HTMLElement | null;
      if (
        tgt &&
        (tgt.tagName === 'INPUT' ||
          tgt.tagName === 'TEXTAREA' ||
          tgt.tagName === 'SELECT' ||
          tgt.isContentEditable)
      ) {
        return;
      }
      userInputUntilRef.current = Date.now() + 600;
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
    window.addEventListener('keydown', onScrollKeyDown, { passive: true });

    const ro =
      typeof ResizeObserver === 'function'
        ? new ResizeObserver(() => {
            const st = stageRef.current;
            if (!st) return;
            if (reconcileHydratedRemoteRestoreRef.current()) {
              scheduleReadEventSyncRef.current();
              return;
            }
            if (stickRef.current) {
              writeProgrammaticScroll(st, () => {
                applySubpixelBottomCompensation(st, tlRef.current);
                st.scrollTop = st.scrollHeight;
              });
              scheduleReadEventSyncRef.current();
              return;
            }
            if (!userScrolledRef.current && activeRestoreTargetRef.current) {
              writeProgrammaticScroll(st, () => {
                restoreStageScrollSnapshot(st, activeRestoreTargetRef.current!, tlRef.current);
              });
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
    // read-event anchors sync and pending remote-read bottom stickiness reconciles once raw mounts.
    const mo =
      typeof MutationObserver === 'function' && inner
        ? new MutationObserver(() => {
            if (
              !reconcileHydratedRemoteRestoreRef.current() &&
              !userScrolledRef.current &&
              !stickRef.current &&
              activeRestoreTargetRef.current &&
              stageRef.current
            ) {
              writeProgrammaticScroll(stageRef.current, () => {
                restoreStageScrollSnapshot(stageRef.current!, activeRestoreTargetRef.current!, tlRef.current);
              });
            }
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
      window.removeEventListener('keydown', onScrollKeyDown);
      ro?.disconnect();
      mo?.disconnect();

      if (!hydratedRealRef.current && !userScrolledRef.current) {
        clearSubpixelTopCompensation(inner);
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
      clearSubpixelTopCompensation(inner);
    };
  }, [memoryKey, stageRef, tlRef, applyInitialPosition, clearRestorePriority, clearSmoothScroll, syncScrollManagedAttr, writeProgrammaticScroll]);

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
    if (reconcileHydratedRemoteRestore()) return;
    const target = activeRestoreTargetRef.current;
    const stage = stageRef.current;
    if (!target || !stage || userScrolledRef.current || stickRef.current) return;
    writeProgrammaticScroll(stage, () => {
      restoreStageScrollSnapshot(stage, target, tlRef.current);
    });
  }, [attemptCount, memoryKey, stageRef, tlRef, writeProgrammaticScroll, reconcileHydratedRemoteRestore]);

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
    } else if (pendingRemoteHydrationRef.current && !humanUnread) {
      return;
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

    const hasRecentUserInput = Date.now() <= userInputUntilRef.current;
    const curTop = el.scrollTop;
    const curSH = el.scrollHeight;
    const curCH = el.clientHeight;
    const prevProgTop = lastProgrammaticTopRef.current;
    const prevDims = lastObservedDimsRef.current;

    if (!hasRecentUserInput) {
      // Ignore delayed scroll events matching our last programmatic scrollTop (e.g. WebKit post-rAF scroll delivery)
      // or streaming height growth where scrollTop itself did not move.
      if (prevProgTop !== null && Math.abs(curTop - prevProgTop) <= 2) {
        lastObservedDimsRef.current = { scrollHeight: curSH, clientHeight: curCH };
        return;
      }
      // Ignore browser layout scroll clamping when content shrinks while restoring an unread/historical anchor.
      if (
        !userScrolledRef.current &&
        activeRestoreTargetRef.current &&
        prevDims.scrollHeight > 0 &&
        curSH < prevDims.scrollHeight &&
        curTop >= Math.max(0, curSH - curCH) - 2
      ) {
        lastObservedDimsRef.current = { scrollHeight: curSH, clientHeight: curCH };
        return;
      }
    }

    const dist = curSH - curTop - curCH;
    if (scrollingToBottomRef.current) {
      if (dist < AT_BOTTOM_THRESHOLD_PX) {
        clearSmoothScroll();
      } else {
        return;
      }
    }

    userScrolledRef.current = true;
    lastProgrammaticTopRef.current = null;
    lastObservedDimsRef.current = { scrollHeight: curSH, clientHeight: curCH };
    activeRestoreTargetRef.current = null;
    pendingRemoteHydrationRef.current = null;
    clearRestorePriority();

    const effectiveNotifySeq = hydratedRealRef.current ? notifySeqRef.current : lastSeenSeqRef.current;
    const snap = captureStageScrollSnapshot(el, lastSeenSeqRef.current, effectiveNotifySeq, lastSeenEventSeqRef.current);
    stickRef.current = snap.atBottom;
    syncScrollManagedAttr(el);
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
  }, [clearRestorePriority, clearSmoothScroll, memoryKey, scheduleReadEventSync, stageRef, syncScrollManagedAttr]);

  const scrollToBottom = useCallback(() => {
    const st = stageRef.current;
    userScrolledRef.current = true;
    activeRestoreTargetRef.current = null;
    pendingRemoteHydrationRef.current = null;
    clearRestorePriority();
    stickRef.current = true;
    syncScrollManagedAttr(st);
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

      applySubpixelBottomCompensation(st, tlRef.current);
      if (typeof st.scrollTo === 'function') {
        st.scrollTo({ top: st.scrollHeight, behavior: 'smooth' });
      } else {
        st.scrollTop = st.scrollHeight;
      }
      lastProgrammaticTopRef.current = st.scrollTop;
      lastObservedDimsRef.current = {
        scrollHeight: st.scrollHeight,
        clientHeight: st.clientHeight,
      };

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
  }, [clearRestorePriority, flushVisibleReadEventNow, memoryKey, sendHumanAckNow, stageRef, syncScrollManagedAttr, tlRef]);

  return {
    onScroll,
    showScrollToBottom: !isAtBottom,
    hasNewReplies,
    scrollToBottom,
    restoreTurnId,
  };
}
