import { useCallback, useEffect, useRef, useState, useSyncExternalStore } from 'react';
import { useQueryClient, type Query, type QueryClient } from '@tanstack/react-query';
import type { BootstrapResponse, BusBackplaneResponse, ReactionEmoji, TaskTimelineResponse } from '../generated/protocol';
import { BUS_KEY, busScope, useWorkReadOnly } from '../hooks/queries';
import { ApiError, api, errMsg, workOffline } from '../lib/api';
import type { TargetReactionSummary } from '../lib/segments';
import { toast, useResting, useWorkbenchStore } from '../store/useWorkbenchStore';

const EMOJIS: readonly ReactionEmoji[] = ['👍', '👀', '❌'];

function makeActionId(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return `act_${crypto.randomUUID().replace(/-/g, '').slice(0, 16)}`;
  }
  return `act_${Date.now().toString(36)}_${Math.random().toString(36).slice(2, 10)}`;
}

// Monotonic per-Query update sequence so same-millisecond updates in tests/runtime still order deterministically.
const queryTouchSeq = new WeakMap<object, number>();
const trackedCaches = new WeakSet<object>();
let nextTouchSeq = 1;

function ensureBusCacheTracking(qc: QueryClient): void {
  const cache = qc.getQueryCache();
  if (trackedCaches.has(cache)) return;
  trackedCaches.add(cache);
  cache.subscribe((ev) => {
    if (ev.type === 'updated' && ev.action?.type === 'success' && ev.query) {
      const k = ev.query.queryKey;
      if (Array.isArray(k) && (k[0] === BUS_KEY || k[0] === 'bootstrap')) {
        queryTouchSeq.set(ev.query, ++nextTouchSeq);
      }
    }
  });
}

export interface WorkspaceBusObservation {
  disabled: boolean;
  enabledKnown: boolean;
  latestObservedAt: number;
  latestTouchSeq: number;
  bootUpdatedAt: number;
  bootUpdateCount: number;
  bootTouchSeq: number;
  bpSampledAt: number;
  bpUpdatedAt: number;
  bpUpdateCount: number;
  bpTouchSeq: number;
}

export function inspectWorkspaceBusObservation(qc: QueryClient): WorkspaceBusObservation {
  ensureBusCacheTracking(qc);
  const cache = qc.getQueryCache();

  const bootQuery = cache.find<BootstrapResponse>({ queryKey: ['bootstrap'], exact: true });
  const boot = bootQuery?.state.data;
  const bootEnabled = typeof boot?.busEnabled === 'boolean' ? boot.busEnabled : undefined;
  const bootUpdatedAt = bootQuery?.state.dataUpdatedAt ?? 0;
  const bootUpdateCount = bootQuery?.state.dataUpdateCount ?? 0;
  const bootTouchSeq = bootQuery ? (queryTouchSeq.get(bootQuery) ?? 0) : 0;

  const scopePrefix = boot ? busScope(boot) : ([BUS_KEY] as const);
  const bpQueries = cache.findAll({ queryKey: scopePrefix });

  let bestBpQuery: Query<BusBackplaneResponse> | undefined;
  let bpEnabled: boolean | undefined;
  let bpSampledAt = 0;
  let bpUpdatedAt = 0;
  let bpUpdateCount = 0;
  let bpTouchSeq = 0;

  for (const q of bpQueries) {
    const key = q.queryKey;
    if (!Array.isArray(key) || !key.includes('backplane')) continue;
    const data = q.state.data as BusBackplaneResponse | undefined;
    if (!data?.busStatus || typeof data.busStatus.enabled !== 'boolean') continue;
    const sampled = typeof data.sampledAt === 'number' && Number.isFinite(data.sampledAt) ? data.sampledAt : 0;
    const updated = q.state.dataUpdatedAt ?? 0;
    const touch = queryTouchSeq.get(q) ?? 0;

    const isNewer =
      !bestBpQuery ||
      sampled > bpSampledAt ||
      (sampled === bpSampledAt && (updated > bpUpdatedAt || (updated === bpUpdatedAt && touch > bpTouchSeq)));
    if (isNewer) {
      bestBpQuery = q as Query<BusBackplaneResponse>;
      bpEnabled = data.busStatus.enabled;
      bpSampledAt = sampled;
      bpUpdatedAt = updated;
      bpUpdateCount = q.state.dataUpdateCount ?? 0;
      bpTouchSeq = touch;
    }
  }

  let authoritativeEnabled: boolean | undefined;
  let latestObservedAt = 0;
  let latestTouchSeq = 0;

  if (bpEnabled !== undefined && bootEnabled !== undefined) {
    const bpEffectiveAt = Math.max(bpUpdatedAt, bpSampledAt);
    const bootIsNewer =
      bootUpdatedAt > bpEffectiveAt ||
      (bootUpdatedAt === bpEffectiveAt && bootTouchSeq > bpTouchSeq);
    if (bootIsNewer) {
      authoritativeEnabled = bootEnabled;
      latestObservedAt = bootUpdatedAt;
      latestTouchSeq = bootTouchSeq;
    } else {
      authoritativeEnabled = bpEnabled;
      latestObservedAt = bpEffectiveAt;
      latestTouchSeq = bpTouchSeq;
    }
  } else if (bpEnabled !== undefined) {
    authoritativeEnabled = bpEnabled;
    latestObservedAt = Math.max(bpUpdatedAt, bpSampledAt);
    latestTouchSeq = bpTouchSeq;
  } else if (bootEnabled !== undefined) {
    authoritativeEnabled = bootEnabled;
    latestObservedAt = bootUpdatedAt;
    latestTouchSeq = bootTouchSeq;
  }

  return {
    disabled: authoritativeEnabled === false,
    enabledKnown: authoritativeEnabled !== undefined,
    latestObservedAt,
    latestTouchSeq,
    bootUpdatedAt,
    bootUpdateCount,
    bootTouchSeq,
    bpSampledAt,
    bpUpdatedAt,
    bpUpdateCount,
    bpTouchSeq,
  };
}

interface BusLatchSnapshot {
  bootUpdatedAt: number;
  bootUpdateCount: number;
  bootTouchSeq: number;
  bpSampledAt: number;
  bpUpdatedAt: number;
  bpUpdateCount: number;
  bpTouchSeq: number;
}

function hasNewerPositiveBusObservation(obs: WorkspaceBusObservation, latch: BusLatchSnapshot): boolean {
  if (!obs.enabledKnown || obs.disabled) return false;
  const newerBoot =
    obs.bootUpdatedAt > latch.bootUpdatedAt ||
    obs.bootUpdateCount > latch.bootUpdateCount ||
    obs.bootTouchSeq > latch.bootTouchSeq;
  const newerBp =
    obs.bpSampledAt > latch.bpSampledAt ||
    obs.bpUpdatedAt > latch.bpUpdatedAt ||
    obs.bpUpdateCount > latch.bpUpdateCount ||
    obs.bpTouchSeq > latch.bpTouchSeq;
  return newerBoot || newerBp;
}

export function useReactionTouchOpen() {
  const [touchOpen, setTouchOpen] = useState(false);
  const timerRef = useRef<number | undefined>(undefined);

  useEffect(() => () => window.clearTimeout(timerRef.current), []);

  const onPointerDown = (e: React.PointerEvent) => {
    if (e.pointerType !== 'touch') return;
    window.clearTimeout(timerRef.current);
    timerRef.current = window.setTimeout(() => {
      setTouchOpen((v) => !v);
    }, 420);
  };
  const cancelHold = () => {
    window.clearTimeout(timerRef.current);
  };

  return {
    touchOpen,
    setTouchOpen,
    holdProps: {
      onPointerDown,
      onPointerUp: cancelHold,
      onPointerCancel: cancelHold,
      onPointerMove: cancelHold,
    },
  };
}

export function ReactionBar({
  taskId,
  targetId,
  summary,
  displayOnly = false,
  touchOpen = false,
}: {
  taskId: string;
  targetId: string;
  summary?: TargetReactionSummary;
  displayOnly?: boolean;
  touchOpen?: boolean;
}) {
  const qc = useQueryClient();
  const resting = useResting();
  const offline = useWorkbenchStore(workOffline) || globalThis.navigator?.onLine === false;
  const readOnly = useWorkReadOnly(displayOnly);
  const [busLatch, setBusLatch] = useState<BusLatchSnapshot | null>(null);

  const subscribeBusState = useCallback(
    (onStoreChange: () => void) => {
      ensureBusCacheTracking(qc);
      return qc.getQueryCache().subscribe((ev) => {
        if (ev.type !== 'updated' && ev.type !== 'removed') return;
        const k = ev.query?.queryKey;
        if (Array.isArray(k) && (k[0] === BUS_KEY || k[0] === 'bootstrap')) {
          onStoreChange();
        }
      });
    },
    [qc],
  );
  const busObsStamp = useSyncExternalStore(
    subscribeBusState,
    () => {
      const o = inspectWorkspaceBusObservation(qc);
      return `${o.disabled ? 1 : 0}:${o.enabledKnown ? 1 : 0}:${o.latestObservedAt}:${o.latestTouchSeq}`;
    },
    () => '0:0:0:0',
  );
  const cacheBusDisabled = busObsStamp.startsWith('1:');
  useEffect(() => {
    if (!busLatch) return;
    const obs = inspectWorkspaceBusObservation(qc);
    if (hasNewerPositiveBusObservation(obs, busLatch)) {
      setBusLatch(null);
    }
  }, [busLatch, busObsStamp, qc]);

  const obsNow = busLatch ? inspectWorkspaceBusObservation(qc) : undefined;
  const latchStillActive = Boolean(busLatch && obsNow && !hasNewerPositiveBusObservation(obsNow, busLatch));
  const busDisabled = cacheBusDisabled || latchStillActive;
  const submitDisabled = readOnly || busDisabled;

  const [optimistic, setOptimistic] = useState<Partial<Record<ReactionEmoji, boolean>>>({});
  const [inFlight, setInFlight] = useState<Partial<Record<ReactionEmoji, boolean>>>({});
  const retryActionIdsRef = useRef<Map<string, string>>(new Map());

  // Clear optimistic override and retire any retry actionIds whose target state already arrived via WS/timeline.
  useEffect(() => {
    setOptimistic({});
    const serverActive = new Set<ReactionEmoji>(summary?.humanActive ?? []);
    for (const emoji of EMOJIS) {
      if (serverActive.has(emoji)) {
        retryActionIdsRef.current.delete(`${targetId}:${emoji}:1`);
      } else {
        retryActionIdsRef.current.delete(`${targetId}:${emoji}:0`);
      }
    }
  }, [summary, targetId]);

  const humanSet = new Set<ReactionEmoji>(summary?.humanActive ?? []);
  for (const emoji of EMOJIS) {
    const ov = optimistic[emoji];
    if (typeof ov === 'boolean') {
      if (ov) humanSet.add(emoji);
      else humanSet.delete(emoji);
    }
  }
  const agentList = summary?.agentActive ?? [];
  const hasAnyActive = humanSet.size > 0 || agentList.length > 0;

  const toggleEmoji = async (emoji: ReactionEmoji) => {
    if (submitDisabled || inFlight[emoji]) return;
    const nextActive = !humanSet.has(emoji);
    // Any superseding opposite action retires obsolete retry IDs for the prior direction.
    retryActionIdsRef.current.delete(`${targetId}:${emoji}:${nextActive ? '0' : '1'}`);
    const retryKey = `${targetId}:${emoji}:${nextActive ? '1' : '0'}`;
    const actionId = retryActionIdsRef.current.get(retryKey) ?? makeActionId();
    retryActionIdsRef.current.set(retryKey, actionId);

    setOptimistic((prev) => ({ ...prev, [emoji]: nextActive }));
    setInFlight((prev) => ({ ...prev, [emoji]: true }));
    try {
      const res = await api.postTaskReaction(taskId, {
        targetId,
        emoji,
        active: nextActive,
        actionId,
      });
      retryActionIdsRef.current.delete(retryKey);
      qc.setQueryData<TaskTimelineResponse>(['task-timeline', taskId], (prev) => {
        if (!prev) return prev;
        const hasInEvents = prev.events.some((e) => e.eventId === res.event.eventId || e.seq === res.event.seq);
        const nextEvents = hasInEvents ? prev.events : [...prev.events, res.event];
        const nextReactionEvents = prev.reactionEvents
          ? prev.reactionEvents.some((e) => e.eventId === res.event.eventId || e.seq === res.event.seq)
            ? prev.reactionEvents
            : [...prev.reactionEvents, res.event]
          : prev.reactionEvents;
        return { ...prev, events: nextEvents, reactionEvents: nextReactionEvents };
      });
    } catch (e) {
      if (e instanceof ApiError) {
        if (e.code === 'ERR_ACTION_CONFLICT') {
          retryActionIdsRef.current.delete(retryKey);
        } else if (e.code === 'ERR_BUS_UNAVAILABLE') {
          const snap = inspectWorkspaceBusObservation(qc);
          setBusLatch({
            bootUpdatedAt: snap.bootUpdatedAt,
            bootUpdateCount: snap.bootUpdateCount,
            bootTouchSeq: snap.bootTouchSeq,
            bpSampledAt: snap.bpSampledAt,
            bpUpdatedAt: snap.bpUpdatedAt,
            bpUpdateCount: snap.bpUpdateCount,
            bpTouchSeq: snap.bpTouchSeq,
          });
        }
      }
      // Roll back optimistic state while keeping actionId in retryActionIdsRef for idempotent retry.
      setOptimistic((prev) => {
        const next = { ...prev };
        delete next[emoji];
        return next;
      });
      toast(errMsg(e), 'err');
    } finally {
      setInFlight((prev) => ({ ...prev, [emoji]: false }));
    }
  };

  const disabledReason = busDisabled
    ? '会话总线未启用'
    : offline
      ? '离线状态暂不可提交反馈'
      : resting
        ? '休眠静默期间不可提交反馈'
        : undefined;

  return (
    <div
      className={`react-bar ${hasAnyActive ? 'has-active' : ''} ${touchOpen ? 'is-touch-open' : ''}`}
      role="group"
      aria-label="消息表情反馈"
      data-reaction-target={targetId}
    >
      {EMOJIS.map((emoji) => {
        const isActive = humanSet.has(emoji);
        const agentReplied = agentList.includes(emoji);
        const busy = Boolean(inFlight[emoji]);
        return (
          <button
            key={emoji}
            type="button"
            className={`react-chip ${isActive ? 'is-active' : ''} ${agentReplied ? 'has-agent' : ''}`}
            disabled={submitDisabled || busy}
            aria-pressed={isActive}
            aria-label={`${isActive ? '撤销' : '发送'} ${emoji} 反馈${agentReplied ? '（Agent 已回应）' : ''}`}
            title={
              disabledReason ||
              (isActive ? `点击撤销 ${emoji}` : `发送 ${emoji}（静默入箱，不唤醒）`) +
                (agentReplied ? ` · Agent 已回应 ${emoji}` : '')
            }
            onClick={() => void toggleEmoji(emoji)}
          >
            <span>{emoji}</span>
            {agentReplied && <span className="react-agent-mark">Agent</span>}
          </button>
        );
      })}
    </div>
  );
}
