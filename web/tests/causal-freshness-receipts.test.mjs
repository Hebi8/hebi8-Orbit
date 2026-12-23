import { QueryClient } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import {
  deriveFreshnessState,
  formatRelativeAge,
  getLastHttpHubSeq,
  getLastReadHubSeq,
  getLastWriteHubSeq,
  getObservedHubSeq,
  getSnapshotSummary,
  parseHubSeqHeader,
  recordHttpHubSeq,
  recordObservedHubSeq,
  reportSnapshotQuery,
  resetFreshnessForTests,
  unregisterSnapshot,
  nextHttpRequestStamp,
  withReadHubSeq,
  withResponseHubSeq,
} from '../src/lib/freshness.ts';
import {
  applyAuthoritativeApproval,
  approvalStateRank,
  findCachedApproval,
  isApprovalAwaitingOutcome,
  isApprovalPendingDelivery,
  isApprovalTerminal,
  isApprovalUncertain,
  mergeApprovalMonotonic,
  mergeApprovalsListMonotonic,
} from '../src/lib/approvalCache.ts';
import {
  hasAttemptTerminated,
  isAttemptQueuedUndispatched,
  recordAttemptTerminated,
  resetCommandReceiptsForTests,
  shouldArmStoppingForAttempt,
  shouldClearStopping,
  STAGE2_LABELS,
} from '../src/lib/commandReceipts.ts';
import {
  clearStoppingIfTerminalEvent,
  collectInvalidations,
  patchSeenTasksAcrossCaches,
} from '../src/lib/realtimeInvalidations.ts';
import { createSeenSyncClient } from '../src/lib/seenStorage.ts';
import { useWorkbenchStore } from '../src/store/useWorkbenchStore.ts';
import { BUS_KEY } from '../src/hooks/queries.ts';

function memoryStorage() {
  const map = new Map();
  return {
    get length() { return map.size; },
    key: (i) => [...map.keys()][i] ?? null,
    getItem: (k) => map.get(k) ?? null,
    setItem: (k, v) => { map.set(k, String(v)); },
    removeItem: (k) => { map.delete(k); },
  };
}

describe('causal freshness gate & hubSeq tracking', () => {
  beforeEach(() => {
    resetFreshnessForTests();
  });

  it('parses X-Orbit-Hub-Seq headers strictly and tracks observed hubSeq monotonically', () => {
    expect(parseHubSeqHeader('42')).toBe(42);
    expect(parseHubSeqHeader('0')).toBe(0);
    expect(parseHubSeqHeader('  108 ')).toBe(108);
    expect(parseHubSeqHeader('-1')).toBeNull();
    expect(parseHubSeqHeader('abc')).toBeNull();
    expect(parseHubSeqHeader(null)).toBeNull();

    recordHttpHubSeq(15);
    expect(getLastHttpHubSeq()).toBe(15);
    expect(getObservedHubSeq()).toBe(15);

    recordObservedHubSeq(10);
    expect(getObservedHubSeq()).toBe(15);

    recordObservedHubSeq(25);
    expect(getObservedHubSeq()).toBe(25);

    recordHttpHubSeq(20);
    expect(getLastHttpHubSeq()).toBe(20);
    expect(getObservedHubSeq()).toBe(25);
  });

  it('derives strict 3-state FreshnessState across cold placeholder, wake ping, reconcile, fallback, and preview', () => {
    expect(deriveFreshnessState({
      isPreview: true,
      wsStatus: 'reconnecting',
      wsReplaying: true,
      wsWakeVerifying: true,
      reconcilePendingCount: 2,
      hasInitialPlaceholder: true,
      hasFallbackSnapshot: true,
      oldestFallbackSavedAt: 1000,
    })).toEqual({ kind: 'verified' });

    expect(deriveFreshnessState({
      isPreview: false,
      wsStatus: 'live',
      wsReplaying: false,
      wsWakeVerifying: false,
      reconcilePendingCount: 0,
      hasInitialPlaceholder: true,
      hasFallbackSnapshot: false,
      oldestFallbackSavedAt: null,
    })).toEqual({ kind: 'verifying' });

    expect(deriveFreshnessState({
      isPreview: false,
      wsStatus: 'live',
      wsReplaying: false,
      wsWakeVerifying: true,
      reconcilePendingCount: 0,
      hasInitialPlaceholder: false,
      hasFallbackSnapshot: false,
      oldestFallbackSavedAt: null,
    })).toEqual({ kind: 'verifying' });

    expect(deriveFreshnessState({
      isPreview: false,
      wsStatus: 'live',
      wsReplaying: false,
      wsWakeVerifying: false,
      reconcilePendingCount: 1,
      hasInitialPlaceholder: false,
      hasFallbackSnapshot: false,
      oldestFallbackSavedAt: null,
    })).toEqual({ kind: 'verifying' });

    expect(deriveFreshnessState({
      isPreview: false,
      wsStatus: 'live',
      wsReplaying: true,
      wsWakeVerifying: false,
      reconcilePendingCount: 0,
      hasInitialPlaceholder: false,
      hasFallbackSnapshot: false,
      oldestFallbackSavedAt: null,
    })).toEqual({ kind: 'verifying' });

    expect(deriveFreshnessState({
      isPreview: false,
      wsStatus: 'live',
      wsReplaying: false,
      wsWakeVerifying: false,
      reconcilePendingCount: 0,
      hasInitialPlaceholder: false,
      hasFallbackSnapshot: true,
      oldestFallbackSavedAt: 123456,
    })).toEqual({ kind: 'snapshot', savedAt: 123456 });

    expect(deriveFreshnessState({
      isPreview: false,
      wsStatus: 'reconnecting',
      wsReplaying: false,
      wsWakeVerifying: false,
      reconcilePendingCount: 0,
      hasInitialPlaceholder: false,
      hasFallbackSnapshot: false,
      oldestFallbackSavedAt: null,
    })).toEqual({ kind: 'snapshot', savedAt: null });

    expect(deriveFreshnessState({
      isPreview: false,
      wsStatus: 'live',
      wsReplaying: false,
      wsWakeVerifying: false,
      reconcilePendingCount: 0,
      hasInitialPlaceholder: false,
      hasFallbackSnapshot: false,
      oldestFallbackSavedAt: null,
    })).toEqual({ kind: 'verified' });
  });

  it('tracks active snapshot queries and picks the oldest fallback timestamp', () => {
    reportSnapshotQuery('bootstrap', { mode: 'initial', savedAt: 5000 });
    expect(getSnapshotSummary()).toEqual({
      hasInitialPlaceholder: true,
      hasFallbackSnapshot: false,
      oldestFallbackSavedAt: null,
    });

    reportSnapshotQuery('task-timeline:t1', { mode: 'fallback', savedAt: 3000 });
    reportSnapshotQuery('project-tasks:p1', { mode: 'fallback', savedAt: 2000 });
    expect(getSnapshotSummary()).toEqual({
      hasInitialPlaceholder: true,
      hasFallbackSnapshot: true,
      oldestFallbackSavedAt: 2000,
    });

    reportSnapshotQuery('bootstrap', null);
    reportSnapshotQuery('task-timeline:t1', null);
    reportSnapshotQuery('project-tasks:p1', null);
    expect(getSnapshotSummary()).toEqual({
      hasInitialPlaceholder: false,
      hasFallbackSnapshot: false,
      oldestFallbackSavedAt: null,
    });
  });

  it('formats relative age cleanly', () => {
    const now = 1_000_000_000;
    expect(formatRelativeAge(now - 20_000, now)).toBe('刚刚');
    expect(formatRelativeAge(now - 120_000, now)).toBe('2 分钟前');
    expect(formatRelativeAge(now - 7_200_000, now)).toBe('2 小时前');
  });
});

describe('realtime invalidations & cross-device read convergence', () => {
  it('routes hebi8.inbox_acked and bus.state_changed to exact query keys', () => {
    const keys = collectInvalidations([
      { eventId: 'e1', seq: 1, kind: 'hebi8.inbox_acked', visibility: 'internal', payload: {} },
      { eventId: 'e2', seq: 2, kind: 'bus.state_changed', visibility: 'internal', payload: {} },
    ]);
    const serialized = keys.map((k) => JSON.stringify(k));
    expect(serialized).toContain(JSON.stringify(['hebi8-inbox']));
    expect(serialized).toContain(JSON.stringify(['hebi8-main']));
    expect(serialized).toContain(JSON.stringify(['bootstrap']));
    expect(serialized).toContain(JSON.stringify([BUS_KEY]));
  });

  it('patches seenReadyVersion across bootstrap, project-tasks, and all-tasks caches', () => {
    const qc = new QueryClient();
    qc.setQueryData(['bootstrap'], {
      workspaceName: 'w',
      machines: [],
      projects: [],
      openInboxItems: [],
      seenTasks: { t1: 1 },
      activeTasks: [{ taskId: 't1', seenReadyVersion: 1 }, { taskId: 't2', seenReadyVersion: 5 }],
    });
    qc.setQueryData(['project-tasks', 'p1'], [{ taskId: 't1', seenReadyVersion: 1 }]);
    qc.setQueryData(['all-tasks', '', '', 'active', 80, ''], [{ taskId: 't1', seenReadyVersion: 1 }]);

    patchSeenTasksAcrossCaches(qc, [{ taskId: 't1', watermark: 4 }, { taskId: 't2', watermark: 2 }]);

    expect(qc.getQueryData(['bootstrap']).seenTasks.t1).toBe(4);
    expect(qc.getQueryData(['bootstrap']).activeTasks[0].seenReadyVersion).toBe(4);
    expect(qc.getQueryData(['bootstrap']).activeTasks[1].seenReadyVersion).toBe(5);
    expect(qc.getQueryData(['project-tasks', 'p1'])[0].seenReadyVersion).toBe(4);
    expect(qc.getQueryData(['all-tasks', '', '', 'active', 80, ''])[0].seenReadyVersion).toBe(4);
  });

  it('forwards keepalive option during flushPending', async () => {
    const storage = memoryStorage();
    const sendToHub = vi.fn(async (entries) => Object.fromEntries(entries.map((e) => [e.taskId, e.readyVersion])));
    const client = createSeenSyncClient({ getStorage: () => storage, sendToHub });
    client.markLocalSeen([{ taskId: 't-ka', watermark: 3 }]);
    await client.flushPending({ keepalive: true });
    expect(sendToHub).toHaveBeenCalledWith([{ taskId: 't-ka', readyVersion: 3 }], { keepalive: true });
  });
});

describe('unified 3-stage command receipts & monotonic approval merge', () => {
  it('identifies undispatched queued attempts and clears stopping only on terminal state', () => {
    expect(isAttemptQueuedUndispatched({ state: 'queued' })).toBe(true);
    expect(isAttemptQueuedUndispatched({ state: 'queued', dispatchedAt: 0 })).toBe(true);
    expect(isAttemptQueuedUndispatched({ state: 'queued', dispatchedAt: 1700000000 })).toBe(false);
    expect(isAttemptQueuedUndispatched({ state: 'running' })).toBe(false);
    expect(STAGE2_LABELS.queuedUndispatched).toContain('等待送达 Runner');

    expect(shouldClearStopping('running', [{ state: 'running' }])).toBe(false);
    expect(shouldClearStopping('running', [{ state: 'cancelled' }])).toBe(true);
    expect(shouldClearStopping('cancelled', [{ state: 'running' }])).toBe(true);

    useWorkbenchStore.getState().setTaskStopping('t-stop', true);
    expect(useWorkbenchStore.getState().stoppingTaskIds['t-stop']).toBe(true);
    clearStoppingIfTerminalEvent({ eventId: 'e3', seq: 3, taskId: 't-stop', kind: 'attempt.state_changed', visibility: 'internal', payload: { state: 'cancelled' } });
    expect(useWorkbenchStore.getState().stoppingTaskIds['t-stop']).toBeUndefined();
  });

  it('enforces monotonic approval merging so late HTTP responses never overwrite WS terminal state or uncertain', () => {
    expect(approvalStateRank('pending')).toBe(0);
    expect(approvalStateRank('approved_pending_delivery')).toBe(1);
    expect(approvalStateRank('uncertain')).toBe(2);
    expect(approvalStateRank('consumed_allowed')).toBe(3);
    expect(approvalStateRank('expired')).toBe(3);
    expect(isApprovalPendingDelivery('approved_pending_delivery')).toBe(true);
    expect(isApprovalUncertain('uncertain')).toBe(true);
    expect(isApprovalTerminal('consumed_allowed')).toBe(true);
    expect(STAGE2_LABELS.approvalUncertain).toContain('待核验');

    const uncertain = { approvalId: 'ap1', taskId: 't1', state: 'uncertain', selectedOptionId: 'allow' };
    const stalePending = { approvalId: 'ap1', taskId: 't1', state: 'approved_pending_delivery', selectedOptionId: 'allow' };
    expect(mergeApprovalMonotonic(uncertain, stalePending).state).toBe('uncertain');

    const terminal = { approvalId: 'ap1', taskId: 't1', state: 'consumed_allowed', selectedOptionId: 'allow' };
    expect(mergeApprovalMonotonic(terminal, stalePending).state).toBe('consumed_allowed');

    const qc = new QueryClient();
    qc.setQueryData(['task-timeline', 't1'], { approvals: [stalePending] });
    qc.setQueryData(['approvals', 'recent'], [terminal]);
    expect(findCachedApproval(qc, 't1', 'ap1')?.state).toBe('consumed_allowed');
    const postMerge = applyAuthoritativeApproval(qc, stalePending);
    expect(postMerge.state).toBe('consumed_allowed');
    expect(qc.getQueryData(['task-timeline', 't1']).approvals[0].state).toBe('consumed_allowed');
  });

  it('separates lastReadHubSeq from lastWriteHubSeq for non-tautological convergence', async () => {
    const { hubSeq } = await withResponseHubSeq(async () => {
      recordHttpHubSeq(50, 'POST');
      return { ok: true };
    });
    expect(hubSeq).toBe(50);
    expect(getLastWriteHubSeq()).toBe(50);
    expect(getLastReadHubSeq()).toBe(0);
    expect(getLastReadHubSeq() >= 50).toBe(false);

    recordHttpHubSeq(49, 'GET');
    expect(getLastReadHubSeq()).toBe(49);
    expect(getLastReadHubSeq() >= 50).toBe(false);

    recordHttpHubSeq(52, 'GET');
    expect(getLastReadHubSeq()).toBe(52);
    expect(getLastReadHubSeq() >= 50).toBe(true);
  });

  it('tracks independent per-observer snapshot tokens without clobbering siblings', () => {
    reportSnapshotQuery('project-tasks:p1#obs1', { mode: 'fallback', savedAt: 1000 });
    reportSnapshotQuery('project-tasks:p1#obs2', { mode: 'fallback', savedAt: 2000 });
    expect(getSnapshotSummary().hasFallbackSnapshot).toBe(true);
    expect(getSnapshotSummary().oldestFallbackSavedAt).toBe(1000);

    unregisterSnapshot('project-tasks:p1#obs1');
    expect(getSnapshotSummary().hasFallbackSnapshot).toBe(true);
    expect(getSnapshotSummary().oldestFallbackSavedAt).toBe(2000);

    unregisterSnapshot('project-tasks:p1#obs2');
    expect(getSnapshotSummary().hasFallbackSnapshot).toBe(false);
  });

  it('does not clear parent stopping receipt on task.child_updated and preserves errored queries on seen patch', () => {
    useWorkbenchStore.getState().setTaskStopping('parent-1', true);
    clearStoppingIfTerminalEvent({
      eventId: 'e-child',
      seq: 10,
      taskId: 'parent-1',
      kind: 'task.child_updated',
      visibility: 'internal',
      payload: { state: 'completed' },
    });
    expect(useWorkbenchStore.getState().stoppingTaskIds['parent-1']).toBe(true);
    useWorkbenchStore.getState().setTaskStopping('parent-1', false);

    const qc = new QueryClient();
    qc.getQueryCache().build(qc, { queryKey: ['project-tasks', 'p-err'] }).setState({
      status: 'error',
      error: new Error('network down'),
      data: [{ taskId: 't-err', seenReadyVersion: 1 }],
    });
    patchSeenTasksAcrossCaches(qc, [{ taskId: 't-err', watermark: 9 }]);
    const st = qc.getQueryState(['project-tasks', 'p-err']);
    expect(st?.status).toBe('error');
    expect(st?.data[0].seenReadyVersion).toBe(1);
  });

  it('treats browserOffline and null hubLatency as snapshot state', () => {
    expect(deriveFreshnessState({
      isPreview: false,
      browserOnline: false,
      hubLatency: 12,
      wsStatus: 'live',
      wsReplaying: false,
      wsWakeVerifying: false,
      reconcilePendingCount: 0,
      hasInitialPlaceholder: false,
      hasFallbackSnapshot: false,
      oldestFallbackSavedAt: null,
    }).kind).toBe('snapshot');

    expect(deriveFreshnessState({
      isPreview: false,
      browserOnline: true,
      hubLatency: null,
      wsStatus: 'live',
      wsReplaying: false,
      wsWakeVerifying: false,
      reconcilePendingCount: 0,
      hasInitialPlaceholder: false,
      hasFallbackSnapshot: false,
      oldestFallbackSavedAt: null,
    }).kind).toBe('snapshot');
  });

  it('prevents WS-before-HTTP stop race from re-arming attempt A or blocking next attempt B', () => {
    resetCommandReceiptsForTests();
    useWorkbenchStore.getState().setTaskStopping('task-stop-race', false);

    // WS attempt.finished arrives for attempt-A BEFORE HTTP cancelTask resolves.
    clearStoppingIfTerminalEvent({
      eventId: 'ev-fin-a',
      seq: 20,
      taskId: 'task-stop-race',
      attemptId: 'attempt-A',
      kind: 'attempt.finished',
      visibility: 'internal',
      payload: { state: 'cancelled', attemptId: 'attempt-A' },
    });
    expect(hasAttemptTerminated('attempt-A')).toBe(true);
    expect(shouldArmStoppingForAttempt({
      targetAttemptId: 'attempt-A',
      currentAttemptId: 'attempt-A',
      taskState: 'running',
      attempts: [{ attemptId: 'attempt-A', state: 'running' }],
    })).toBe(false);

    // Even if attempt-B is already active, late stop reply for attempt-A must not arm stopping.
    expect(shouldArmStoppingForAttempt({
      targetAttemptId: 'attempt-A',
      currentAttemptId: 'attempt-B',
      taskState: 'running',
    })).toBe(false);

    // If stopping is armed for attempt-B, a late attempt.finished for attempt-A must not clear it.
    useWorkbenchStore.getState().setTaskStopping('task-stop-race', true, 'attempt-B');
    clearStoppingIfTerminalEvent({
      eventId: 'ev-fin-a-late',
      seq: 21,
      taskId: 'task-stop-race',
      attemptId: 'attempt-A',
      kind: 'attempt.finished',
      visibility: 'internal',
      payload: { state: 'cancelled', attemptId: 'attempt-A' },
    });
    expect(useWorkbenchStore.getState().stoppingTaskIds['task-stop-race']).toBe(true);
    expect(useWorkbenchStore.getState().stoppingAttemptByTask['task-stop-race']).toBe('attempt-B');

    // Finishing attempt-B clears stopping cleanly.
    clearStoppingIfTerminalEvent({
      eventId: 'ev-fin-b',
      seq: 22,
      taskId: 'task-stop-race',
      attemptId: 'attempt-B',
      kind: 'attempt.finished',
      visibility: 'internal',
      payload: { state: 'cancelled', attemptId: 'attempt-B' },
    });
    expect(useWorkbenchStore.getState().stoppingTaskIds['task-stop-race']).toBeUndefined();
    expect(useWorkbenchStore.getState().stoppingAttemptByTask['task-stop-race']).toBeUndefined();
    recordAttemptTerminated('attempt-B');
  });

  it('classifies uncertain approvals as awaiting outcome and merges timeline GET approvals monotonically', () => {
    expect(isApprovalAwaitingOutcome('pending')).toBe(false);
    expect(isApprovalAwaitingOutcome('approved_pending_delivery')).toBe(true);
    expect(isApprovalAwaitingOutcome('rejected_pending_delivery')).toBe(true);
    expect(isApprovalAwaitingOutcome('uncertain')).toBe(true);
    expect(isApprovalAwaitingOutcome('consumed_allowed')).toBe(false);

    const qc = new QueryClient();
    const wsUncertain = { approvalId: 'ap-get', taskId: 't-get', attemptId: 'a1', state: 'uncertain' };
    qc.setQueryData(['approvals', 'recent'], [wsUncertain]);
    const staleGet = [{ approvalId: 'ap-get', taskId: 't-get', attemptId: 'a1', state: 'pending' }];
    const merged = mergeApprovalsListMonotonic(qc, 't-get', staleGet);
    expect(merged[0].state).toBe('uncertain');
  });

  it('captures consecutive identical 2xx write and read hubSeq values cleanly', async () => {
    const first = await withResponseHubSeq(async () => {
      recordHttpHubSeq(77, 'POST');
      return 'one';
    });
    const second = await withResponseHubSeq(async () => {
      recordHttpHubSeq(77, 'POST');
      return 'two';
    });
    expect(first.hubSeq).toBe(77);
    expect(second.hubSeq).toBe(77);

    const read1 = await withReadHubSeq(async () => {
      recordHttpHubSeq(77, 'GET');
      return 'r1';
    });
    const read2 = await withReadHubSeq(async () => {
      recordHttpHubSeq(77, 'GET');
      return 'r2';
    });
    expect(read1.hubSeq).toBe(77);
    expect(read2.hubSeq).toBe(77);
    expect(read2.hubSeq >= second.hubSeq).toBe(true);

    // No read response during withReadHubSeq yields null.
    const noRead = await withReadHubSeq(async () => 'cached');
    expect(noRead.hubSeq).toBe(null);
  });

  it('scopes withReadHubSeq by matchPath so unrelated GETs never falsely converge pipeline writes', async () => {
    const { isBusApiPath } = await import('../src/pages/pipelines/shared.tsx');
    expect(isBusApiPath('/api/v1/bus/backplane?includeSettled=0')).toBe(true);
    expect(isBusApiPath('/api/v1/bus/webhooks')).toBe(true);
    expect(isBusApiPath('/api/bootstrap')).toBe(false);
    expect(isBusApiPath('/api/tasks')).toBe(false);

    // Only an unrelated /api/bootstrap GET resolves -> count=0, hubSeq=null.
    const unrelatedOnly = await withReadHubSeq(
      async () => {
        recordHttpHubSeq(999, 'GET', '/api/bootstrap');
      },
      { matchPath: isBusApiPath },
    );
    expect(unrelatedOnly.count).toBe(0);
    expect(unrelatedOnly.hubSeq).toBeNull();

    // Mixed concurrent GETs: minimum across matching bus paths governs convergence.
    const mixed = await withReadHubSeq(
      async () => {
        recordHttpHubSeq(120, 'GET', '/api/bootstrap');
        recordHttpHubSeq(105, 'GET', '/api/v1/bus/backplane');
        recordHttpHubSeq(98, 'GET', '/api/v1/bus/webhooks');
      },
      { matchPath: isBusApiPath },
    );
    expect(mixed.count).toBe(2);
    expect(mixed.hubSeq).toBe(98);
    expect(mixed.hubSeq >= 100).toBe(false);
  });

  it('forces active bus refetch and invalidates inactive bus queries when document.hidden is true', async () => {
    const { refreshBus, busScope } = await import('../src/hooks/queries.ts');
    const hadDocument = 'document' in globalThis;
    const prevDocument = globalThis.document;
    globalThis.document = { hidden: true };
    try {
      const qc = new QueryClient();
      const boot = { workspaceName: 'w', setup: { discoveryId: 'd1', hubOrigin: 'https://hub.example' } };
      const scope = busScope(boot);
      const activeKey = [...scope, 'webhooks'];
      const inactiveKey = [...scope, 'rss'];

      const activeFetch = vi.fn(async () => ({ webhooks: [] }));
      const inactiveFetch = vi.fn(async () => ({ sources: [] }));

      const unsub = qc.getQueryCache().subscribe(() => {});
      await qc.prefetchQuery({ queryKey: inactiveKey, queryFn: inactiveFetch });
      await qc.prefetchQuery({ queryKey: activeKey, queryFn: activeFetch });
      const { QueryObserver } = await import('@tanstack/react-query');
      const observer = new QueryObserver(qc, {
        queryKey: activeKey,
        queryFn: activeFetch,
        enabled: true,
        networkMode: 'always',
        staleTime: Infinity,
      });
      const unsubObs = observer.subscribe(() => {});
      expect(qc.getQueryCache().findAll({ queryKey: activeKey, type: 'active' }).length).toBe(1);

      activeFetch.mockClear();
      inactiveFetch.mockClear();

      // Default refreshBus skips refetch while hidden but still invalidates.
      await refreshBus(qc, boot);
      expect(activeFetch).toHaveBeenCalledTimes(0);
      expect(qc.getQueryState(activeKey)?.isInvalidated).toBe(true);
      expect(qc.getQueryState(inactiveKey)?.isInvalidated).toBe(true);

      // Forced post-write refreshBus refetches active query even while hidden.
      await refreshBus(qc, boot, { force: true });
      expect(activeFetch).toHaveBeenCalledTimes(1);
      expect(inactiveFetch).toHaveBeenCalledTimes(0);
      expect(qc.getQueryState(inactiveKey)?.isInvalidated).toBe(true);

      unsubObs();
      unsub();
    } finally {
      if (hadDocument) globalThis.document = prevDocument;
      else delete globalThis.document;
    }
  });
});

describe('pre-write in-flight GET requestStamp isolation', () => {
  it('ignores delayed pre-write GET responses that started before withReadHubSeq', async () => {
    const preWriteStamp = nextHttpRequestStamp();
    const res = await withReadHubSeq(
      async () => {
        const postWriteStamp = nextHttpRequestStamp();
        recordHttpHubSeq(98, 'GET', '/api/v1/bus/subscriptions', preWriteStamp);
        recordHttpHubSeq(105, 'GET', '/api/v1/bus/subscriptions', postWriteStamp);
      },
      { matchPath: (p) => p.startsWith('/api/v1/bus') },
    );
    expect(res.count).toBe(1);
    expect(res.hubSeq).toBe(105);
  });
});
