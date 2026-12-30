import { isPreview } from '../preview/mode';
import { useEffect, useRef } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import type {
  BootstrapResponse,
  EventRecord,
  HubMigratedFrame,
  TaskTimelineResponse,
  WSClientMessage,
  WSServerMessage,
} from '../generated/protocol';
import { api, getStoredClientToken, getStoredDevToken, isDesktopShell } from '../lib/api';
import { applyHebi8FoldToTimelineCache } from '../lib/contextUsage';
import { attemptWatchRegistry, isStreamableRawACPEvent, mergeAttemptRawEvents } from '../lib/attemptStream';
import { PA_PROJECT_ID } from '../lib/format';
import { getLastReadHubSeq, getSnapshotSummary } from '../lib/freshness';
import {
  collectEffectiveHumanNotifySnapshots,
  humanNotifications,
  parseHumanNotifyEvent,
} from '../lib/humanNotifications';
import { stampLiveHtmlSurfaceEvent } from '../lib/htmlSurface';
import { isSafeMigrationOrigin } from '../lib/v41';
import {
  applyApprovalEvent,
  applyArmEvent,
  batchInvalidations,
  clearStoppingIfTerminalEvent,
  collectInvalidations,
  findCachedParentTaskId,
  patchHumanNotifyAcrossCaches,
  patchSeenTasksAcrossCaches,
  patchTaskTitleAcrossCaches,
} from '../lib/realtimeInvalidations';
import { toast, useWorkbenchStore } from '../store/useWorkbenchStore';
import {
  BUS_KEY,
  getAttemptRawSyncController,
  reconcileConfirmedBootTimelines,
  refreshBus,
  scheduleAttemptRawCatchup,
} from './queries';

export { collectInvalidations } from '../lib/realtimeInvalidations';

const WAKE_PING_DEADLINE_MS = 2_000;

const RECONNECT_RECONCILE_KEYS: readonly (readonly unknown[])[] = [
  ['bootstrap'],
  ['project-tasks'],
  ['all-tasks'],
  ['task-timeline'],
  ['approvals'],
  ['hebi8-inbox'],
  ['hebi8-main'],
  ['task-goals'],
];

/**
 * Maintains a persistent, gapless WebSocket stream seeded ONCE from the initial bootstrap snapshotSeq:
 * - Single-flight `connectGen` prevents concurrent connect()/visibilitychange() calls from leaking sockets.
 * - `wsReplaying` is held true from `onopen` until `replay_end` arrives.
 * - `wsWakeVerifying` covers the 0-2s post-wake `ping -> pong` blind window on focus/visible/online.
 * - `pong.seq` only advances `headHubSeq` (never treated as a gap error).
 * - `replay_end` invalidates & awaits active core query families while holding `reconcilePendingCount > 0`.
 */
export function useRealtimeSync(snapshotSeq: number | undefined) {
  const queryClient = useQueryClient();
  const setWSStatus = useWorkbenchStore((s) => s.setWSStatus);
  const setLastSeq = useWorkbenchStore((s) => s.setLastSeq);

  const initialSeqRef = useRef<number | null>(null);
  if (snapshotSeq !== undefined && initialSeqRef.current === null) {
    initialSeqRef.current = snapshotSeq;
  }

  const bootstrapReady = snapshotSeq !== undefined;
  const lastAppliedSeqRef = useRef<number>(0);

  useEffect(() => {
    if (!bootstrapReady || initialSeqRef.current === null) return;
    reconcileConfirmedBootTimelines(queryClient, initialSeqRef.current);
    const initialBoot = queryClient.getQueryData<BootstrapResponse>(['bootstrap']);
    humanNotifications.seedBaseline(initialSeqRef.current, initialBoot?.activeTasks);
    const store = useWorkbenchStore.getState();
    if (isPreview) {
      setWSStatus('live');
      store.setWSReplaying(false);
      store.setWSWakeVerifying(false);
      return;
    }

    if (lastAppliedSeqRef.current < initialSeqRef.current) {
      lastAppliedSeqRef.current = initialSeqRef.current;
      setLastSeq(initialSeqRef.current);
    }

    let cancelled = false;
    let connectGen = 0;
    let ws: WebSocket | null = null;
    let retryTimer: number | null = null;
    let watchdog: number | undefined;
    let wakeTimer: number | undefined;
    let lastFrameAt = 0;
    let probing = false;
    let backoffMs = 1000;
    let hasConnectedOnce = false;
    let needsReconnectCatchup = false;
    let observedHebi8Attempt = '';
    const invalidations = batchInvalidations(queryClient);
    let busTimer: number | undefined;

    const clearWakeVerify = () => {
      if (wakeTimer !== undefined) {
        window.clearTimeout(wakeTimer);
        wakeTimer = undefined;
      }
      useWorkbenchStore.getState().setWSWakeVerifying(false);
    };

    const queueBusRefresh = () => {
      if (busTimer !== undefined) return;
      if (document.hidden) {
        void refreshBus(queryClient);
        return;
      }
      busTimer = window.setTimeout(() => {
        busTimer = undefined;
        void refreshBus(queryClient);
      }, 250);
    };

    const sendWatchedAttempts = (attemptIds: string[]) => {
      if (!ws || ws.readyState !== WebSocket.OPEN) return;
      const msg: WSClientMessage = {
        type: 'watch_attempts',
        attemptIds,
      };
      try {
        ws.send(JSON.stringify(msg));
      } catch {
        // socket closing; reconnect handler will re-send watched attempts on open
      }
    };

    const unsubWatch = attemptWatchRegistry.subscribe(sendWatchedAttempts);

    const applyEvents = (events: EventRecord[]) => {
      if (events.length === 0) return;

      const sorted = [...events].sort((a, b) => a.seq - b.seq);
      const fresh: EventRecord[] = [];
      for (const ev of sorted) {
        if (ev.seq <= lastAppliedSeqRef.current) {
          continue;
        }
        lastAppliedSeqRef.current = ev.seq;
        fresh.push(ev);
      }
      if (fresh.length === 0) return;
      setLastSeq(lastAppliedSeqRef.current);
      useWorkbenchStore.getState().recordHeadHubSeq(lastAppliedSeqRef.current);

      const rawByAttempt = new Map<string, EventRecord[]>();
      for (const ev of fresh) {
        applyApprovalEvent(queryClient, ev);
        if (applyArmEvent(queryClient, ev)) {
          continue;
        }
        clearStoppingIfTerminalEvent(ev);
        if (ev.taskId && ev.kind === 'hebi8.folded') {
          const curTl = queryClient.getQueryData<TaskTimelineResponse>(['task-timeline', ev.taskId]);
          const coveredBySnapshot = typeof curTl?.snapshotSeq === 'number' && curTl.snapshotSeq >= ev.seq;
          if (!coveredBySnapshot) {
            void queryClient.cancelQueries({ queryKey: ['task-timeline', ev.taskId] });
            queryClient.setQueryData<TaskTimelineResponse>(['task-timeline', ev.taskId], (prev) =>
              applyHebi8FoldToTimelineCache(prev, ev),
            );
          }
        } else if (ev.taskId && ev.kind === 'task.renamed') {
          const nextTitle = typeof ev.payload?.title === 'string' ? ev.payload.title : '';
          if (nextTitle) {
            patchTaskTitleAcrossCaches(queryClient, ev.taskId, nextTitle);
          }
        } else if (ev.kind === 'task.human_notify_updated') {
          const snap = parseHumanNotifyEvent(ev);
          if (snap) {
            patchHumanNotifyAcrossCaches(queryClient, snap);
          }
        } else if (ev.kind === 'settings.companion_changed') {
          const displayName = typeof ev.payload?.displayName === 'string' && ev.payload.displayName.trim()
            ? ev.payload.displayName.trim()
            : 'Hebi8';
          const avatarSha256 = typeof ev.payload?.avatarSha256 === 'string' ? ev.payload.avatarSha256.trim() : '';
          const rawThreshold = ev.payload?.wakeBatchThreshold;
          const prevThreshold =
            useWorkbenchStore.getState().companionSettings?.wakeBatchThreshold ??
            queryClient.getQueryData<BootstrapResponse>(['bootstrap'])?.companionSettings?.wakeBatchThreshold;
          const wakeBatchThreshold =
            typeof rawThreshold === 'number' && Number.isFinite(rawThreshold) && rawThreshold >= 1
              ? Math.min(20, Math.trunc(rawThreshold))
              : prevThreshold;
          const updated = {
            displayName,
            ...(avatarSha256 ? { avatarSha256 } : {}),
            ...(wakeBatchThreshold !== undefined ? { wakeBatchThreshold } : {}),
          };
          useWorkbenchStore.getState().setCompanionSettings(updated);
          queryClient.setQueryData(['companion-settings'], updated);
          queryClient.setQueryData<BootstrapResponse>(['bootstrap'], (prev) =>
            prev ? { ...prev, companionSettings: updated } : prev,
          );
        } else if (ev.kind === 'task.seen_updated') {
          const rawEntries = Array.isArray(ev.payload?.entries) ? ev.payload.entries : [];
          const parsedEntries: Array<{
            taskId: string;
            watermark?: number;
            seenEventSeq?: number;
            seenEventId?: string;
          }> = [];
          for (const item of rawEntries) {
            if (!item || typeof item !== 'object') continue;
            const rec = item as {
              taskId?: unknown;
              readyVersion?: unknown;
              seenEventSeq?: unknown;
              seenEventId?: unknown;
            };
            if (typeof rec.taskId !== 'string' || !rec.taskId) continue;
            const watermark =
              typeof rec.readyVersion === 'number' && rec.readyVersion > 0 ? rec.readyVersion : undefined;
            const seenEventSeq =
              typeof rec.seenEventSeq === 'number' && rec.seenEventSeq > 0 ? Math.trunc(rec.seenEventSeq) : undefined;
            const seenEventId =
              typeof rec.seenEventId === 'string' && rec.seenEventId.trim() ? rec.seenEventId.trim() : undefined;
            if (watermark !== undefined || seenEventSeq !== undefined) {
              parsedEntries.push({
                taskId: rec.taskId,
                ...(watermark !== undefined ? { watermark } : {}),
                ...(seenEventSeq !== undefined ? { seenEventSeq, ...(seenEventId ? { seenEventId } : {}) } : {}),
              });
            }
          }
          if (parsedEntries.length > 0) {
            useWorkbenchStore.getState().ingestRemoteSeenTasks(parsedEntries);
            patchSeenTasksAcrossCaches(queryClient, parsedEntries);
          }
        } else if (ev.taskId && ev.kind === 'attempt.input_injected') {
          const p = ev.payload ?? {};
          const source = typeof p.source === 'string' ? p.source : '';
          const inputId = typeof p.inputId === 'string' ? p.inputId : '';
          const body = typeof p.body === 'string' ? p.body : '';
          const attemptId = ev.attemptId || (typeof p.attemptId === 'string' ? p.attemptId : '');
          const mechanism = typeof p.mechanism === 'string' ? p.mechanism : '';
          if (source === 'human' && inputId && attemptId) {
            queryClient.setQueryData<TaskTimelineResponse>(['task-timeline', ev.taskId], (prev) => {
              if (!prev) return prev;
              const pendingItem = prev.pendingInputs.find((x) => x.inputId === inputId);
              const nextPending = prev.pendingInputs.filter((x) => x.inputId !== inputId);
              const existingInTurn = prev.inTurnInputs ?? [];
              const alreadyInTurn = existingInTurn.some((x) => x.inputId === inputId);
              const resolvedBody = body || pendingItem?.body || '';
              const submittedAt =
                typeof p.createdAt === 'number' && p.createdAt > 0
                  ? p.createdAt
                  : pendingItem?.createdAt || ev.createdAt;
              const voiceMode = p.voiceMode === true || pendingItem?.payload?.voiceMode === true;
              const nextInTurn = alreadyInTurn
                ? existingInTurn
                : [
                    ...existingInTurn,
                    {
                      inputId,
                      attemptId,
                      seq: ev.seq,
                      createdAt: submittedAt,
                      body: resolvedBody,
                      ...(mechanism ? { mechanism } : {}),
                      ...(voiceMode ? { voiceMode: true } : {}),
                    },
                  ];
              const hasEv = prev.events.some((x) => (ev.eventId && x.eventId === ev.eventId) || x.seq === ev.seq);
              return {
                ...prev,
                pendingInputs: nextPending,
                inTurnInputs: nextInTurn,
                events: hasEv ? prev.events : [...prev.events, ev],
              };
            });
          }
        } else if (ev.taskId && ev.kind === 'task.child_receipt') {
          queryClient.setQueryData<TaskTimelineResponse>(['task-timeline', ev.taskId], (prev) => {
            if (!prev) return prev;
            const exists = prev.events.some((x) => (ev.eventId && x.eventId === ev.eventId) || x.seq === ev.seq);
            return exists ? prev : { ...prev, events: [...prev.events, ev] };
          });
        }
        if (ev.attemptId && ev.kind === 'attempt.finished') {
          attemptWatchRegistry.forget(ev.attemptId);
        }
        if (isStreamableRawACPEvent(ev) && ev.attemptId) {
          if (ev.projectId === PA_PROJECT_ID && ev.attemptId !== observedHebi8Attempt) {
            observedHebi8Attempt = ev.attemptId;
            invalidations.enqueue([['hebi8-main'], ['hebi8-inbox']]);
          }
          const list = rawByAttempt.get(ev.attemptId);
          if (list) list.push(ev);
          else rawByAttempt.set(ev.attemptId, [ev]);
        }
      }
      for (const [aid, incoming] of rawByAttempt) {
        queryClient.setQueryData<EventRecord[]>(['attempt-raw', aid], (prev) => mergeAttemptRawEvents(prev, incoming));
      }
      const { active: activeNotifySnaps, suppressed: suppressedNotifySnaps } = collectEffectiveHumanNotifySnapshots(fresh);
      for (const { taskId, seq } of suppressedNotifySnaps) {
        humanNotifications.markNotified(taskId, seq);
      }
      for (const snap of activeNotifySnaps) {
        humanNotifications.observe(snap);
      }

      const keys = collectInvalidations(fresh, (taskId) => findCachedParentTaskId(queryClient, taskId));
      if (keys.some(([key]) => key === BUS_KEY)) queueBusRefresh();
      invalidations.enqueue(
        keys.filter(([key]) => key !== BUS_KEY),
        lastAppliedSeqRef.current,
      );
    };

    const scheduleReconnect = () => {
      if (cancelled) return;
      clearWakeVerify();
      useWorkbenchStore.getState().setWSReplaying(false);
      setWSStatus('reconnecting');
      if (retryTimer !== null) return;
      const delay = backoffMs;
      backoffMs = Math.min(10000, backoffMs * 2);
      retryTimer = window.setTimeout(() => {
        retryTimer = null;
        void connect();
      }, delay);
    };

    const disconnect = (socket: WebSocket, expired = false) => {
      if (ws !== socket) return;
      connectGen += 1;
      invalidations.flush();
      window.clearTimeout(watchdog);
      clearWakeVerify();
      useWorkbenchStore.getState().setWSReplaying(false);
      ws = null;
      if (hasConnectedOnce) needsReconnectCatchup = true;
      if (expired) {
        try {
          socket.close();
        } catch {
          // ignore close error on dead socket
        }
        void connect();
      } else {
        scheduleReconnect();
      }
    };

    const probe = (socket: WebSocket, timeout: number, wakeVerify = false) => {
      if (wakeVerify) {
        useWorkbenchStore.getState().setWSWakeVerifying(true);
        if (wakeTimer !== undefined) window.clearTimeout(wakeTimer);
        wakeTimer = window.setTimeout(() => {
          wakeTimer = undefined;
          if (ws === socket) {
            disconnect(socket, true);
          }
        }, WAKE_PING_DEADLINE_MS);
      }
      if (!probing) {
        probing = true;
        window.clearTimeout(watchdog);
        watchdog = window.setTimeout(checkIdle, timeout);
        try {
          socket.send(JSON.stringify({ type: 'ping' } satisfies WSClientMessage));
        } catch {
          disconnect(socket, true);
        }
      }
    };

    const checkIdle = () => {
      if (ws?.readyState !== WebSocket.OPEN) return;
      const idle = Date.now() - lastFrameAt;
      if (probing || idle >= 40_000) {
        disconnect(ws, true);
      } else if (idle >= 30_000) {
        probe(ws, 40_000 - idle);
      } else {
        watchdog = window.setTimeout(checkIdle, 30_000 - idle);
      }
    };

    let activeReconcileTokens = 0;

    const releaseReconcileToken = () => {
      if (activeReconcileTokens <= 0) return;
      activeReconcileTokens -= 1;
      useWorkbenchStore.getState().adjustReconcilePending(-1);
    };

    const runReconnectReconcile = () => {
      activeReconcileTokens += 1;
      useWorkbenchStore.getState().adjustReconcilePending(1);
      const { flushedRoots, promises } = invalidations.flushWithPromises();
      const tasks: Promise<unknown>[] = [
        ...promises,
        ...RECONNECT_RECONCILE_KEYS
          .filter((queryKey) => !(typeof queryKey[0] === 'string' && flushedRoots.has(queryKey[0])))
          .map((queryKey) => queryClient.invalidateQueries({ queryKey, refetchType: 'active' })),
      ];
      if (!document.hidden && !flushedRoots.has(BUS_KEY)) {
        if (busTimer !== undefined) {
          window.clearTimeout(busTimer);
          busTimer = undefined;
        }
        tasks.push(refreshBus(queryClient));
      }
      void Promise.allSettled(tasks).finally(() => {
        releaseReconcileToken();
      });
    };

    const resume = () => {
      if (!ws && retryTimer !== null) {
        window.clearTimeout(retryTimer);
        retryTimer = null;
        backoffMs = 1000;
        void connect();
      } else if (ws?.readyState === WebSocket.OPEN) {
        probe(ws, WAKE_PING_DEADLINE_MS, true);
      }
    };
    const onVisibility = () => {
      if (!document.hidden) resume();
      else if (busTimer !== undefined) {
        window.clearTimeout(busTimer);
        busTimer = undefined;
        void refreshBus(queryClient);
      }
    };

    const connect = async () => {
      if (cancelled) return;
      const gen = ++connectGen;
      setWSStatus(hasConnectedOnce || backoffMs > 1000 ? 'reconnecting' : 'connecting');

      const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
      let qs = `sinceSeq=${lastAppliedSeqRef.current}`;
      if (getStoredClientToken() || getStoredDevToken()) {
        try {
          const { ticket } = await api.createWSTicket();
          if (cancelled || gen !== connectGen) return;
          if (ticket) qs += `&ticket=${encodeURIComponent(ticket)}`;
        } catch {
          if (cancelled || gen !== connectGen) return;
          scheduleReconnect();
          return;
        }
      }
      if (cancelled || gen !== connectGen) return;

      const url = `${proto}//${window.location.host}/ws/client?${qs}`;

      let replaying = true;
      const replayBatch: EventRecord[] = [];
      const liveBuffer: EventRecord[] = [];

      const socket = new WebSocket(url);
      ws = socket;

      socket.onopen = () => {
        if (cancelled || gen !== connectGen || ws !== socket) {
          try {
            socket.close();
          } catch {
            // ignore
          }
          return;
        }
        backoffMs = 1000;
        hasConnectedOnce = true;
        lastFrameAt = Date.now();
        probing = false;
        watchdog = window.setTimeout(checkIdle, 30_000);
        useWorkbenchStore.getState().setWSReplaying(true);
        setWSStatus('live');
        const watched = attemptWatchRegistry.getIds();
        if (watched.length > 0) {
          sendWatchedAttempts(watched);
        }
      };

      socket.onmessage = (evt) => {
        if (cancelled || gen !== connectGen || ws !== socket) return;
        lastFrameAt = Date.now();
        probing = false;
        try {
          const msg = JSON.parse(String(evt.data)) as WSServerMessage;
          if (msg.type === 'pong') {
            clearWakeVerify();
            // raw_acp frames advance Hub MaxEventSeq without client WS broadcast; never treat pong.seq > lastSeq as a gap.
            if (typeof msg.seq === 'number' && msg.seq >= 0) {
              useWorkbenchStore.getState().recordHeadHubSeq(msg.seq);
            }
            return;
          }
          if (msg.type === 'replay' && msg.events) {
            replayBatch.push(...msg.events);
          } else if (msg.type === 'replay_end') {
            replaying = false;
            useWorkbenchStore.getState().setWSReplaying(false);
            const hadReplayEvents = replayBatch.length > 0 || liveBuffer.length > 0;
            const headSeq = typeof msg.replayHeadSeq === 'number' ? msg.replayHeadSeq : msg.seq;
            if (typeof headSeq === 'number' && headSeq >= 0) {
              useWorkbenchStore.getState().recordHeadHubSeq(headSeq);
            }
            applyEvents([...replayBatch, ...liveBuffer]);
            if (typeof msg.replayHeadSeq === 'number' && msg.replayHeadSeq > lastAppliedSeqRef.current) {
              lastAppliedSeqRef.current = msg.replayHeadSeq;
              setLastSeq(msg.replayHeadSeq);
            }
            replayBatch.length = 0;
            liveBuffer.length = 0;
            const wasReconnect = needsReconnectCatchup;
            needsReconnectCatchup = false;
            const hasSeqGap = getLastReadHubSeq() > 0 && typeof headSeq === 'number' && headSeq > getLastReadHubSeq();
            if (wasReconnect || hadReplayEvents || hasSeqGap || getSnapshotSummary().hasFallbackSnapshot) {
              runReconnectReconcile();
            }
            if (wasReconnect) {
              useWorkbenchStore.getState().bumpWSReconnectSeq();
              const targetSeq = typeof msg.replayHeadSeq === 'number' ? msg.replayHeadSeq : 0;
              const attempts = new Set(attemptWatchRegistry.getIds());
              for (const query of queryClient.getQueryCache().findAll({ queryKey: ['attempt-raw'] })) {
                const aid = query.queryKey[1];
                if (typeof aid === 'string' && aid) attempts.add(aid);
              }
              for (const aid of attempts) {
                scheduleAttemptRawCatchup(queryClient, aid, targetSeq);
              }
            }
          } else if (msg.type === 'updates.changed') {
            void queryClient.invalidateQueries({ queryKey: ['fleet-updates'] });
          } else if (msg.type === 'agent_auth' && msg.agentAuth) {
            useWorkbenchStore.getState().applyAgentAuthSession(msg.agentAuth);
            if (msg.agentAuth.status === 'authenticated') {
              void queryClient.invalidateQueries({ queryKey: ['bootstrap'] });
              void queryClient.invalidateQueries({ queryKey: ['machines'] });
            }
          } else if (msg.type === 'hub.migrated') {
            const frame = msg as unknown as Partial<HubMigratedFrame>;
            const newHubUrl = typeof frame.newHubUrl === 'string' ? frame.newHubUrl.trim() : '';
            const targetMachineId = typeof frame.targetMachineId === 'string' ? frame.targetMachineId.trim() : '';
            const handoverId = typeof frame.handoverId === 'string' ? frame.handoverId.trim() : '';
            if (isSafeMigrationOrigin(newHubUrl)) {
              queueBusRefresh();
              useWorkbenchStore.getState().setHubMigration({
                handoverId,
                targetMachineId,
                newHubUrl,
                receivedAt: Date.now(),
              });
              void queryClient.invalidateQueries({ queryKey: ['bootstrap'] });
              void queryClient.invalidateQueries({ queryKey: ['network-settings'] });
              void queryClient.invalidateQueries({ queryKey: ['machines'] });
              if (isDesktopShell()) {
                toast(`主控已切换至 ${targetMachineId || newHubUrl}，客户端正在自动重连…`);
              } else {
                const targetUrl = `${newHubUrl.replace(/\/+$/, '')}/${window.location.hash || '#/'}`;
                toast(`主控已切换至 ${newHubUrl}`, 'info', {
                  label: '前往新主控',
                  onClick: () => {
                    window.location.assign(targetUrl);
                  },
                });
              }
            }
          } else if (/^(bus|task|attempt|approval|delivery)\./.test(msg.type)) {
            queueBusRefresh();
          } else if (msg.type === 'watch_ack') {
            const activeWatched = new Set(attemptWatchRegistry.getIds());
            const ackSeq = typeof msg.seq === 'number' ? msg.seq : 0;
            const sync = getAttemptRawSyncController(queryClient);
            for (const aid of msg.attemptIds ?? []) {
              if (activeWatched.has(aid) && !(ackSeq > 0 && sync.isCaughtUpThrough(aid, ackSeq))) {
                scheduleAttemptRawCatchup(queryClient, aid, ackSeq);
              }
            }
          } else if (msg.type === 'event' && msg.event) {
            if (replaying) {
              liveBuffer.push(msg.event);
            } else {
              stampLiveHtmlSurfaceEvent(msg.event);
              applyEvents([msg.event]);
            }
          }
        } catch {
          // ignore malformed WS frames
        }
      };

      socket.onclose = () => disconnect(socket);

      socket.onerror = () => {
        try {
          socket.close();
        } catch {
          // ignore
        }
      };
    };

    window.addEventListener('online', resume);
    window.addEventListener('focus', resume);
    document.addEventListener('visibilitychange', onVisibility);
    void connect();

    return () => {
      cancelled = true;
      connectGen += 1;
      invalidations.flush();
      unsubWatch();
      window.removeEventListener('online', resume);
      window.removeEventListener('focus', resume);
      document.removeEventListener('visibilitychange', onVisibility);
      window.clearTimeout(watchdog);
      clearWakeVerify();
      useWorkbenchStore.getState().setWSReplaying(false);
      window.clearTimeout(busTimer);
      if (retryTimer !== null) {
        window.clearTimeout(retryTimer);
      }
      ws?.close();
      ws = null;
      while (activeReconcileTokens > 0) releaseReconcileToken();
    };
  }, [bootstrapReady, queryClient, setLastSeq, setWSStatus]);
}
