import { isPreview } from '../preview/mode';
import { useEffect, useRef } from 'react';
import { useQueryClient, type QueryClient } from '@tanstack/react-query';
import { ApprovalStateValues } from '../generated/protocol';
import type {
  BootstrapResponse,
  EventRecord,
  HubMigratedFrame,
  ListChildrenResponse,
  TaskSummary,
  TaskTimelineResponse,
  WSClientMessage,
  WSServerMessage,
} from '../generated/protocol';
import { api, getStoredClientToken, getStoredDevToken, isDesktopShell } from '../lib/api';
import { patchApproval } from '../lib/approvalCache';
import { applyHebi8FoldToTimelineCache, applyRolloverEventToTimelineCache } from '../lib/contextUsage';
import { attemptWatchRegistry, isStreamableRawACPEvent, mergeAttemptRawEvents } from '../lib/attemptStream';
import { PA_PROJECT_ID } from '../lib/format';
import { isSafeMigrationOrigin } from '../lib/v41';
import { toast, useWorkbenchStore } from '../store/useWorkbenchStore';
import {
  BUS_KEY,
  getAttemptRawSyncController,
  noteTaskTimelineRequiredSeq,
  reconcileConfirmedBootTimelines,
  refreshBus,
  scheduleAttemptRawCatchup,
} from './queries';

const strField = (payload: Record<string, unknown> | undefined, key: string): string => {
  const v = payload?.[key];
  return typeof v === 'string' ? v : '';
};

const strListField = (payload: Record<string, unknown> | undefined, key: string): string[] => {
  const v = payload?.[key];
  if (!Array.isArray(v)) return [];
  return v.filter((item): item is string => typeof item === 'string' && item.length > 0);
};

function findCachedParentTaskId(queryClient: QueryClient | undefined, taskId: string): string {
  if (!queryClient || !taskId) return '';
  const tl = queryClient.getQueryData<TaskTimelineResponse>(['task-timeline', taskId]);
  if (tl?.task?.parentTaskId) return tl.task.parentTaskId;
  if (tl?.parentSummary?.taskId) return tl.parentSummary.taskId;

  const boot = queryClient.getQueryData<BootstrapResponse>(['bootstrap']);
  const fromBoot = boot?.activeTasks?.find((t) => t.taskId === taskId);
  if (fromBoot?.parentTaskId) return fromBoot.parentTaskId;

  const childQueries = queryClient.getQueriesData<ListChildrenResponse>({ queryKey: ['task-children'] });
  for (const [, data] of childQueries) {
    if (data?.children?.some((c) => c.taskId === taskId)) {
      return data.parentTaskId;
    }
  }

  const allTaskQueries = queryClient.getQueriesData<TaskSummary[]>({ queryKey: ['all-tasks'] });
  for (const [, list] of allTaskQueries) {
    const match = list?.find((t) => t.taskId === taskId);
    if (match?.parentTaskId) return match.parentTaskId;
  }

  const projTaskQueries = queryClient.getQueriesData<TaskSummary[]>({ queryKey: ['project-tasks'] });
  for (const [, list] of projTaskQueries) {
    const match = list?.find((t) => t.taskId === taskId);
    if (match?.parentTaskId) return match.parentTaskId;
  }

  return '';
}

/**
 * Maps a batch of committed events to the precise set of TanStack Query keys that must be refreshed.
 * Exported separately so the mapping stays a pure function of the event list (with optional parent resolver).
 */
export function collectInvalidations(
  events: EventRecord[],
  resolveParentTaskId?: (taskId: string) => string,
): unknown[][] {
  const keys = new Map<string, unknown[]>();
  const add = (...key: unknown[]) => {
    if (key.some((k) => k === '' || k === undefined)) return;
    keys.set(JSON.stringify(key), key);
  };

  for (const ev of events) {
    const pid = ev.projectId ?? '';
    const tid = ev.taskId ?? '';
    const aid = ev.attemptId ?? '';
    const p = ev.payload ?? {};
    const kind = ev.kind;
    if (ev.visibility === 'inbox') add('bootstrap');

    if (kind === 'task.seen_updated') {
      continue;
    }
    if (kind === 'task.child_receipt') {
      add('task-timeline', tid);
      add(BUS_KEY);
      continue;
    }
    if (kind === 'context.decision') {
      add('context-decisions', tid);
      add('working-view', tid);
      continue;
    }

    // Streaming frames never need a parent lookup through the task lists.
    if (kind.startsWith('acp.')) {
      const streamable = isStreamableRawACPEvent(ev);
      if (kind === 'acp.usage' || kind === 'acp.commands_update' || kind === 'acp.compact_done') {
        add('task-timeline', tid);
      } else if (!streamable) {
        add('attempt-raw', aid);
      }
      if (strField(p, 'workerName') || !streamable) add('worker-stream', tid);
      continue;
    }

    const deliveryId = strField(p, 'deliveryId');
    const childTaskId = strField(p, 'childTaskId');
    const parentTaskId = strField(p, 'parentTaskId') || (tid && resolveParentTaskId ? resolveParentTaskId(tid) : '');

    if (kind === 'task.child_updated' && ev.visibility !== 'inbox' &&
        (p.state === 'running' || p.state === 'queued' || (!p.state && p.currentStep)) &&
        !p.openApprovalCount) {
      // The parent owns the current-step projection. State and approval transitions
      // also arrive on the child's own attempt and approval streams.
      add('task-timeline', tid || parentTaskId);
      add('task-children', tid || parentTaskId);
      continue;
    }

    if (/^(bus|task|attempt|approval|delivery)\./.test(kind)) add(BUS_KEY);

    // A dispatched input can promote a worker. Streaming ACP frames never change the ledger.
    if (kind === 'attempt.started' || kind === 'queue.updated' || kind === 'attempt.finished') {
      add('context-decisions', tid);
      add('context-inputs', tid);
      if (kind === 'attempt.started') add('task-goals', tid);
    }
    if (/^(task|attempt|approval|delivery|queue)\./.test(kind) || kind === 'hebi8.folded' || kind === 'session.rollover') {
      add('working-view', tid);
      if (parentTaskId) add('working-view', parentTaskId);
    }
    if (kind === 'attempt.finished' || kind === 'attempt.state_changed' || kind === 'delivery.published' ||
        kind === 'queue.updated' || kind.startsWith('approval.') || kind.startsWith('task.')) {
      add('hebi8-inbox');
      add('hebi8-main');
    }

    if (kind === 'task.child_spawned' || kind === 'task.child_updated') {
      add('task-timeline', tid);
      add('task-children', tid);
      if (childTaskId) {
        add('task-timeline', childTaskId);
        add('task-children', childTaskId);
      }
      if (parentTaskId) {
        add('task-timeline', parentTaskId);
        add('task-children', parentTaskId);
      }
      add('hebi8-main');
      add('all-tasks');
      add('project-tasks');
      add('bootstrap');
      continue;
    }

    if (kind.startsWith('task.')) {
      add('task-timeline', tid);
      add('task-children', tid);
      if (parentTaskId) {
        add('task-timeline', parentTaskId);
        add('task-children', parentTaskId);
      }
      if (kind === 'task.source_added' || kind === 'task.source_removed') continue;
      add('hebi8-main');
      add('bootstrap');
      add('project-tasks', pid);
      add('all-tasks');
      add('archived-tasks');
      add('global-artifacts');
      if (kind === 'task.project_bound') {
        add('project-tasks', strField(p, 'fromProjectId'));
        add('project-tasks', strField(p, 'toProjectId'));
      }
      continue;
    }
    if (kind.startsWith('attempt.')) {
      add('task-timeline', tid);
      add('task-children', tid);
      add('attempt-raw', aid);
      add('project-tasks', pid);
      add('all-tasks');
      if (parentTaskId) {
        add('task-timeline', parentTaskId);
        add('task-children', parentTaskId);
      }
      add('hebi8-main');
      add('bootstrap');
      if (kind === 'attempt.started') {
        add('delivery');
      }
      for (const did of strListField(p, 'deliveryIds')) add('delivery', did);
      for (const did of strListField(p, 'revertedDeliveryIds')) add('delivery', did);
      continue;
    }
    if (kind.startsWith('resource.')) {
      add('bootstrap');
      add('task-timeline', tid);
      add('project-tasks', pid);
      if (parentTaskId) {
        add('task-timeline', parentTaskId);
        add('task-children', parentTaskId);
      }
      continue;
    }
    if (kind === 'delegation.sent') {
      add('task-timeline', tid);
      const targetTaskId = strField(p, 'targetTaskId');
      if (targetTaskId) add('task-timeline', targetTaskId);
      continue;
    }
    if (kind === 'delivery.review_reopened' || kind === 'delivery.review_completed') {
      if (deliveryId) add('delivery', deliveryId);
      else add('delivery');
      add('task-timeline', tid);
      if (parentTaskId) {
        add('task-timeline', parentTaskId);
        add('task-children', parentTaskId);
      }
      add('project-tasks', pid);
      add('all-tasks');
      add('hebi8-main');
      add('bootstrap');
      continue;
    }
    if (kind.startsWith('delivery.')) {
      add('delivery', deliveryId);
      add('delivery-diff', deliveryId);
      add('task-timeline', tid);
      if (parentTaskId) {
        add('task-timeline', parentTaskId);
        add('task-children', parentTaskId);
      }
      add('project-tasks', pid);
      add('all-tasks');
      add('global-artifacts');
      add('hebi8-main');
      add('bootstrap');
      continue;
    }
    if (
      kind === 'machine.state_changed' ||
      kind === 'machine.agents_updated' ||
      kind === 'agent.auth_updated' ||
      kind === 'pairing.updated'
    ) {
      add('bootstrap');
      add('machines');
      if (kind === 'machine.state_changed') add('fleet-updates');
      continue;
    }
    if (kind === 'project.changed' || kind === 'network.settings_changed') {
      add('bootstrap');
      add('network-settings');
      continue;
    }
    if (kind.startsWith('annotation.')) {
      add('delivery', deliveryId);
      add('delivery', strField(p, 'resolutionDeliveryId'));
      for (const did of strListField(p, 'deliveryIds')) add('delivery', did);
      add('task-timeline', tid);
      add('project-tasks', pid);
      add('global-artifacts');
      add('bootstrap');
      continue;
    }
    if (kind.startsWith('approval.')) {
      add('approvals');
      add('task-timeline', tid);
      add('task-children', tid);
      add('project-tasks', pid);
      add('all-tasks');
      if (parentTaskId) {
        add('task-timeline', parentTaskId);
        add('task-children', parentTaskId);
      }
      add('hebi8-main');
      add('bootstrap');
      continue;
    }
    if (kind.startsWith('deploy.')) {
      add('task-timeline', tid);
      add('bootstrap');
      continue;
    }
    if (kind === 'session.rollover' || (kind as string) === 'session_context_rollover') {
      add('task-timeline', tid);
      continue;
    }
    if (kind === 'queue.updated') {
      add('task-timeline', tid);
      add('project-tasks', pid);
      add('bootstrap');
      const action = strField(p, 'action');
      if (action === 'enqueued' || action === 'steered' || action === 'annotation_batch_queued') {
        add('delivery');
      }
      for (const did of strListField(p, 'deliveryIds')) add('delivery', did);
      const dispatchedAttempt = strField(p, 'dispatchedAttemptId');
      if (dispatchedAttempt) add('attempt-raw', dispatchedAttempt);
      continue;
    }
    if (kind === 'board.message_posted') {
      add('task-board', tid);
      add('task-timeline', tid);
      if (parentTaskId) {
        add('task-board', parentTaskId);
        add('task-timeline', parentTaskId);
      }
      add('worker-stream', tid);
      continue;
    }
    if (kind === 'board.member_updated') {
      add('task-board', tid);
      add('task-timeline', tid);
      add('task-children', tid);
      add('worker-stream', tid);
      add('project-tasks', pid);
      add('bootstrap');
      continue;
    }
    if (kind === 'pa.turn' || kind === 'pa.thread_created' || kind === 'pa.action_executed') {
      add('pa-threads');
      add('pa-thread');
      add('bootstrap');
      continue;
    }
    if (kind === 'hebi8.folded') {
      add('task-timeline', tid);
      add('hebi8-main');
      add('hebi8-line');
      add('bootstrap');
      continue;
    }
    if (kind === 'bus.reaction') {
      add('task-timeline', tid);
      add(BUS_KEY);
      continue;
    }
    if (kind === 'context.goal') {
      add('task-goals', tid);
      add('working-view', tid);
      continue;
    }
  }
  return [...keys.values()];
}

function applyApprovalEvent(qc: QueryClient, ev: EventRecord) {
  if (!ev.taskId || !['approval.decided', 'approval.consumed', 'approval.expired'].includes(ev.kind)) return;
  const approvalId = strField(ev.payload, 'approvalId');
  if (!approvalId) return;
  const state = ApprovalStateValues.find((s) => s === (ev.payload.state ?? ev.payload.newState));
  if (!state) return;
  const option = strField(ev.payload, 'selectedOptionId');
  patchApproval(qc, ev.taskId, approvalId, (a) => ({ ...a, state, selectedOptionId: option || a.selectedOptionId }));
}

function batchInvalidations(queryClient: QueryClient) {
  const pending = new Map<string, unknown[]>();
  const maxSeqByKey = new Map<string, number>();
  let timer: number | undefined;
  const flush = () => {
    window.clearTimeout(timer);
    timer = undefined;
    for (const [serialized, queryKey] of pending.entries()) {
      if (queryKey.length > 1 && pending.has(JSON.stringify([queryKey[0]]))) continue;
      if (queryKey[0] === 'attempt-raw' && typeof queryKey[1] === 'string' &&
          getAttemptRawSyncController(queryClient).isSettled(queryKey[1])) continue;
      if (queryKey[0] === 'task-timeline' && queryKey.length === 2 && typeof queryKey[1] === 'string') {
        const reqSeq = maxSeqByKey.get(serialized) ?? 0;
        const cachedTl = reqSeq > 0 ? queryClient.getQueryData<TaskTimelineResponse>(queryKey) : undefined;
        if (typeof cachedTl?.snapshotSeq === 'number' && cachedTl.snapshotSeq >= reqSeq) continue;
      }
      void queryClient.invalidateQueries({ queryKey }, { cancelRefetch: queryKey[0] !== 'attempt-raw' });
    }
    pending.clear();
    maxSeqByKey.clear();
  };
  const enqueue = (keys: unknown[][], targetSeq = 0) => {
    for (const key of keys) {
      if (key[0] === 'attempt-raw' && typeof key[1] === 'string') {
        // A remount during the batching window must still catch the final frames through targetSeq.
        getAttemptRawSyncController(queryClient).markNeedsCatchup(key[1], targetSeq);
      } else if (key[0] === 'task-timeline' && typeof key[1] === 'string' && targetSeq > 0) {
        noteTaskTimelineRequiredSeq(queryClient, key[1], targetSeq);
      }
      const serialized = JSON.stringify(key);
      pending.set(serialized, key);
      if (targetSeq > (maxSeqByKey.get(serialized) ?? 0)) {
        maxSeqByKey.set(serialized, targetSeq);
      }
    }
    if (pending.size && timer === undefined) timer = window.setTimeout(flush, 120);
  };
  return { enqueue, flush };
}

/**
 * Maintains a persistent, gapless WebSocket stream seeded ONCE from the initial bootstrap snapshotSeq:
 * - The effect depends only on `bootstrapReady` (boolean), NOT on `snapshotSeq`, so subsequent
 *   bootstrap invalidations/refetches never disconnect WS or skip events.
 * - Replay frames are buffered until `replay_end`; live frames that race the replay are buffered and
 *   de-duplicated by seq against `lastAppliedSeqRef`.
 * - Reconnects always carry `lastAppliedSeqRef.current`.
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
    // Reconcile any timelines started early from a saved bootstrap placeholder before WS begins at initialSeqRef.
    reconcileConfirmedBootTimelines(queryClient, initialSeqRef.current);
    if (isPreview) {
      setWSStatus('live');
      return;
    }

    if (lastAppliedSeqRef.current < initialSeqRef.current) {
      lastAppliedSeqRef.current = initialSeqRef.current;
      setLastSeq(initialSeqRef.current);
    }

    let cancelled = false;
    let ws: WebSocket | null = null;
    let retryTimer: number | null = null;
    let watchdog: number | undefined;
    let lastFrameAt = 0;
    let probing = false;
    let backoffMs = 1000;
    let hasConnectedOnce = false;
    let needsReconnectCatchup = false;
    let observedHebi8Attempt = '';
    const invalidations = batchInvalidations(queryClient);
    let busTimer: number | undefined;
    const queueBusRefresh = () => {
      if (busTimer !== undefined) return;
      if (document.hidden) {
        void refreshBus(queryClient); // Only mark dirty until the observers become visible.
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

      const rawByAttempt = new Map<string, EventRecord[]>();
      for (const ev of fresh) {
        applyApprovalEvent(queryClient, ev);
        if (typeof ev.kind === 'string' && ev.kind.startsWith('arm.')) {
          void queryClient.invalidateQueries({ queryKey: ['machines'] });
          if (typeof window !== 'undefined') {
            window.dispatchEvent(new CustomEvent('orbit:arm-updated', { detail: ev }));
          }
          continue;
        }
        if (ev.taskId && ev.kind === 'hebi8.folded') {
          const curTl = queryClient.getQueryData<TaskTimelineResponse>(['task-timeline', ev.taskId]);
          const coveredBySnapshot = typeof curTl?.snapshotSeq === 'number' && curTl.snapshotSeq >= ev.seq;
          if (!coveredBySnapshot) {
            void queryClient.cancelQueries({ queryKey: ['task-timeline', ev.taskId] });
            queryClient.setQueryData<TaskTimelineResponse>(['task-timeline', ev.taskId], (prev) =>
              applyHebi8FoldToTimelineCache(prev, ev),
            );
          }
        } else if (ev.taskId && ev.kind === 'session.rollover') {
          const curTl = queryClient.getQueryData<TaskTimelineResponse>(['task-timeline', ev.taskId]);
          const coveredBySnapshot = typeof curTl?.snapshotSeq === 'number' && curTl.snapshotSeq >= ev.seq;
          if (!coveredBySnapshot) {
            if (ev.payload?.status === 'done') {
              void queryClient.cancelQueries({ queryKey: ['task-timeline', ev.taskId] });
            }
            queryClient.setQueryData<TaskTimelineResponse>(['task-timeline', ev.taskId], (prev) =>
              applyRolloverEventToTimelineCache(prev, ev).next,
            );
          }
        } else if (ev.kind === 'task.seen_updated') {
          const rawEntries = Array.isArray(ev.payload?.entries) ? ev.payload.entries : [];
          const parsedEntries: Array<{ taskId: string; watermark: number }> = [];
          for (const item of rawEntries) {
            if (!item || typeof item !== 'object') continue;
            const rec = item as { taskId?: unknown; readyVersion?: unknown };
            if (typeof rec.taskId === 'string' && typeof rec.readyVersion === 'number' && rec.readyVersion > 0) {
              parsedEntries.push({ taskId: rec.taskId, watermark: rec.readyVersion });
            }
          }
          if (parsedEntries.length > 0) {
            useWorkbenchStore.getState().ingestRemoteSeenTasks(parsedEntries);
            queryClient.setQueryData<BootstrapResponse>(['bootstrap'], (prev) => {
              if (!prev) return prev;
              const nextSeen = { ...(prev.seenTasks ?? {}) };
              let changed = false;
              for (const { taskId, watermark } of parsedEntries) {
                if (watermark > (nextSeen[taskId] ?? 0)) {
                  nextSeen[taskId] = watermark;
                  changed = true;
                }
              }
              if (!changed) return prev;
              const activeTasks = prev.activeTasks.map((t) => {
                const w = nextSeen[t.taskId] ?? 0;
                return w > (t.seenReadyVersion ?? 0) ? { ...t, seenReadyVersion: w } : t;
              });
              return { ...prev, seenTasks: nextSeen, activeTasks };
            });
          }
        } else if (ev.taskId && ev.kind === 'task.child_receipt') {
          queryClient.setQueryData<TaskTimelineResponse>(['task-timeline', ev.taskId], (prev) => {
            if (!prev) return prev;
            const exists = prev.events.some((x) => (ev.eventId && x.eventId === ev.eventId) || x.seq === ev.seq);
            return exists ? prev : { ...prev, events: [...prev.events, ev] };
          });
        } else if (ev.taskId && ev.kind === 'bus.reaction') {
          queryClient.setQueryData<TaskTimelineResponse>(['task-timeline', ev.taskId], (prev) => {
            if (!prev) return prev;
            const hasInEvents = prev.events.some((x) => (ev.eventId && x.eventId === ev.eventId) || x.seq === ev.seq);
            const hasInReactions = prev.reactionEvents?.some((x) => (ev.eventId && x.eventId === ev.eventId) || x.seq === ev.seq) ?? false;
            if (hasInEvents && (!prev.reactionEvents || hasInReactions)) return prev;
            return {
              ...prev,
              events: hasInEvents ? prev.events : [...prev.events, ev],
              reactionEvents: prev.reactionEvents && !hasInReactions ? [...prev.reactionEvents, ev] : prev.reactionEvents,
            };
          });
        }
        if (ev.attemptId && ev.kind === 'attempt.finished') {
          attemptWatchRegistry.forget(ev.attemptId);
        }
        if (isStreamableRawACPEvent(ev) && ev.attemptId) {
          // The Hub can ACK its injected inbox on the first observed output, before turn end.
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

      const keys = collectInvalidations(fresh, (taskId) => findCachedParentTaskId(queryClient, taskId));
      if (keys.some(([key]) => key === BUS_KEY)) queueBusRefresh();
      invalidations.enqueue(keys.filter(([key]) => key !== BUS_KEY), lastAppliedSeqRef.current);
    };

    const scheduleReconnect = () => {
      if (cancelled) return;
      setWSStatus('reconnecting');
      const delay = backoffMs;
      backoffMs = Math.min(10000, backoffMs * 2);
      retryTimer = window.setTimeout(() => {
        retryTimer = null;
        void connect();
      }, delay);
    };

    const disconnect = (socket: WebSocket, expired = false) => {
      if (ws !== socket) return;
      invalidations.flush();
      window.clearTimeout(watchdog);
      ws = null;
      if (hasConnectedOnce) needsReconnectCatchup = true;
      if (expired) {
        // A half-open TCP stream may also stall the WebSocket closing handshake.
        socket.close();
        void connect();
      } else {
        scheduleReconnect();
      }
    };

    const probe = (socket: WebSocket, timeout: number) => {
      if (probing) return;
      probing = true;
      window.clearTimeout(watchdog);
      watchdog = window.setTimeout(checkIdle, timeout);
      socket.send(JSON.stringify({ type: 'ping' } satisfies WSClientMessage));
    };

    // Reschedule at the next idle boundary instead of rearming a timer for every streamed token.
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

    const resume = () => {
      if (!ws && retryTimer !== null) {
        window.clearTimeout(retryTimer);
        retryTimer = null;
        backoffMs = 1000;
        void connect();
      } else if (ws?.readyState === WebSocket.OPEN && Date.now() - lastFrameAt >= 10_000) {
        probe(ws, 10_000);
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
      setWSStatus(hasConnectedOnce || backoffMs > 1000 ? 'reconnecting' : 'connecting');

      const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
      let qs = `sinceSeq=${lastAppliedSeqRef.current}`;
      // Browsers cannot attach Bearer / X-Orbit-Dev-Token headers to WS handshakes;
      // obtain a short-lived single-use ticket via POST /api/ws-ticket first.
      if (getStoredClientToken() || getStoredDevToken()) {
        try {
          const { ticket } = await api.createWSTicket();
          if (cancelled) return;
          if (ticket) qs += `&ticket=${encodeURIComponent(ticket)}`;
        } catch {
          scheduleReconnect();
          return;
        }
      }
      if (cancelled) return;

      const url = `${proto}//${window.location.host}/ws/client?${qs}`;

      let replaying = true;
      const replayBatch: EventRecord[] = [];
      const liveBuffer: EventRecord[] = [];

      const socket = new WebSocket(url);
      ws = socket;

      socket.onopen = () => {
        if (ws !== socket) return;
        backoffMs = 1000;
        hasConnectedOnce = true;
        lastFrameAt = Date.now();
        probing = false;
        watchdog = window.setTimeout(checkIdle, 30_000);
        setWSStatus('live');
        const watched = attemptWatchRegistry.getIds();
        if (watched.length > 0) {
          sendWatchedAttempts(watched);
        }
      };

      socket.onmessage = (evt) => {
        if (ws !== socket) return;
        lastFrameAt = Date.now();
        probing = false;
        try {
          const msg = JSON.parse(String(evt.data)) as WSServerMessage;
          if (msg.type === 'replay' && msg.events) {
            replayBatch.push(...msg.events);
          } else if (msg.type === 'replay_end') {
            replaying = false;
            applyEvents(replayBatch);
            if (typeof msg.replayHeadSeq === 'number' && msg.replayHeadSeq > lastAppliedSeqRef.current) {
              lastAppliedSeqRef.current = msg.replayHeadSeq;
              setLastSeq(msg.replayHeadSeq);
            }
            applyEvents(liveBuffer);
            replayBatch.length = 0;
            liveBuffer.length = 0;
            if (needsReconnectCatchup) {
              needsReconnectCatchup = false;
              invalidations.enqueue([['context-decisions'], ['context-inputs'], ['task-goals'], ['working-view'], ['hebi8-inbox'], ['hebi8-main']]);
              invalidations.flush();
              queueBusRefresh();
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
              applyEvents([msg.event]);
            }
          }
        } catch {
          // ignore malformed WS frames
        }
      };

      socket.onclose = () => disconnect(socket);

      socket.onerror = () => {
        socket.close();
      };
    };

    window.addEventListener('online', resume);
    document.addEventListener('visibilitychange', onVisibility);
    void connect();

    return () => {
      cancelled = true;
      invalidations.flush();
      unsubWatch();
      window.removeEventListener('online', resume);
      document.removeEventListener('visibilitychange', onVisibility);
      window.clearTimeout(watchdog);
      window.clearTimeout(busTimer);
      if (retryTimer !== null) {
        window.clearTimeout(retryTimer);
      }
      ws?.close();
      ws = null;
    };
  }, [bootstrapReady, queryClient, setLastSeq, setWSStatus]);
}
