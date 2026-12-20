// @vitest-environment happy-dom
import { createElement as h, act } from 'react';
import { QueryClientProvider } from '@tanstack/react-query';
import { api } from '../src/lib/api';
import {
  useTimeline, getAttemptRawSyncController,
  noteTaskTimelineRequiredSeq, reconcileConfirmedBootTimelines, seedTimelineAttemptRaw,
} from '../src/hooks/queries';
import { useRealtimeSync } from '../src/hooks/useRealtimeSync';
import { attemptWatchRegistry } from '../src/lib/attemptStream';
import { SessionConversation } from '../src/session/SessionConversation';
import { makeTask } from './support/sessionFixtures.ts';
import { streamView, streamTimeline, streamAttempt, streamMessage } from './support/attemptStream.mjs';

test('a stale timeline cannot mark a newer partial turn complete', async () => {
  const { client, host, root } = streamView();
  vi.spyOn(api, 'listAllTasks').mockResolvedValue([]);
  vi.spyOn(api, 'listApprovals').mockResolvedValue([]);

  const events500 = Array.from({ length: 500 }, (_, i) => streamMessage({
    seq: i + 1, eventId: `sup-e-${i + 1}`, taskId: 'tsk-sup', attemptId: 'sup-a1', projectId: 'orbit',
    payload: { text: i === 0 ? 'head ' : '' },
  }));

  const tlRequests = [];
  const getTimeline = vi.spyOn(api, 'getTaskTimeline').mockImplementation((_id, opts) => {
    const deferred = Promise.withResolvers();
    tlRequests.push({ opts, resolve: deferred.resolve });
    return deferred.promise;
  });

  vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (_aid, afterSeq) => {
    if (afterSeq === 500) {
      return {
        events: [
          streamMessage({
            seq: 501, eventId: 'sup-e-501', taskId: 'tsk-sup', attemptId: 'sup-a1', projectId: 'orbit',
            payload: { text: 'mid ' },
          }),
          streamMessage({
            seq: 502, eventId: 'sup-e-502', taskId: 'tsk-sup', attemptId: 'sup-a1', projectId: 'orbit',
            payload: { text: 'FINAL_PROSE_502' },
          }),
        ],
      };
    }
    return { events: [] };
  });

  const baseTask = makeTask({
    taskId: 'tsk-sup', projectId: 'orbit', title: 'Superseded Timeline', goal: 'g',
    requiredCapability: 'code', createdAt: 100, updatedAt: 900,
  });

  // Pre-seed initial empty timeline data so mount launches refetch #0 ({ inlineRecentRaw: true })
  // and subsequent invalidateQueries cancels refetch #0 and launches concurrent refetch #1.
  client.setQueryData(['task-timeline', 'tsk-sup'], streamTimeline({ snapshotSeq: 1, task: baseTask, attempts: [] }));

  function SupWrap() {
    const tlq = useTimeline('tsk-sup');
    if (!tlq.data) return null;
    return h(SessionConversation, { taskId: 'tsk-sup', tl: tlq.data });
  }

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SupWrap)));
    });
    expect(tlRequests).toHaveLength(1);
    expect(tlRequests[0].opts).toEqual({ inlineRecentRaw: true });

    // Cancel request #0 and launch concurrent request #1; resolve newer request #1 (snapshotSeq=502, complete=false) FIRST,
    // then resolve stale request #0 (snapshotSeq=499, complete=true) SECOND.
    await act(async () => {
      void client.invalidateQueries({ queryKey: ['task-timeline', 'tsk-sup'] });
    });
    expect(tlRequests).toHaveLength(2);
    expect(tlRequests[1].opts).toEqual({ inlineRecentRaw: true });

    const newerPayload = streamTimeline({
      snapshotSeq: 502, task: baseTask,
      attempts: [streamAttempt({
        attemptId: 'sup-a1', taskId: 'tsk-sup', attemptNo: 1, triggerKind: 'initial', promptText: 'g',
        startedAt: 100, finishedAt: 800,
      })],
      recentAttemptRaw: { 'sup-a1': events500 }, attemptRawComplete: { 'sup-a1': false },
    });
    const olderPayload = {
      ...newerPayload,
      snapshotSeq: 499,
      attempts: [{ ...newerPayload.attempts[0], state: 'running', finishedAt: undefined }],
      recentAttemptRaw: { 'sup-a1': events500.slice(0, 499) },
      attemptRawComplete: { 'sup-a1': true },
    };

    await act(async () => {
      tlRequests[1].resolve(newerPayload);
    });
    await act(async () => {
      tlRequests[0].resolve(olderPayload);
    });
    // Also test direct out-of-order seedTimelineAttemptRaw call from a concurrent caller
    await act(async () => {
      seedTimelineAttemptRaw(client, olderPayload);
    });

    await vi.waitFor(() => expect(host.textContent).toContain('FINAL_PROSE_502'));

    // Subsequent in-session metadata invalidation (e.g. acp.usage / approval update) while mounted MUST omit inlineRecentRaw!
    await act(async () => {
      void client.invalidateQueries({ queryKey: ['task-timeline', 'tsk-sup'] });
    });
    expect(tlRequests).toHaveLength(3);
    expect(tlRequests[2].opts).toBeUndefined();
    await act(async () => {
      tlRequests[2].resolve({ ...newerPayload, snapshotSeq: 510, recentAttemptRaw: undefined, attemptRawComplete: undefined });
    });
    expect(getTimeline).toHaveBeenCalledTimes(3);

    // Background WS updates on unrelated watched attempts must not disturb settled sync state.
    const sync = getAttemptRawSyncController(client);
    await act(async () => {
      client.setQueryData(['attempt-raw', 'unrelated-bg-attempt'], [
        streamMessage({ seq: 999, eventId: 'bg-1', attemptId: 'unrelated-bg-attempt', payload: { text: 'bg' } }),
      ]);
      sync.markNeedsCatchup('unrelated-bg-attempt', 1000);
    });
    expect(sync.isCaughtUp('sup-a1')).toBe(true);
    expect(host.textContent).toContain('FINAL_PROSE_502');
  } finally {
    await act(async () => root.unmount());
    client.clear();
  }
});

test('timeline loading reconciles concurrent WebSocket events and new turns', async () => {
  const sockets = [];
  class Socket {
    static OPEN = 1;
    readyState = 1;
    constructor() { sockets.push(this); }
    close() {}
    send() {}
    frame(msg) { this.onmessage({ data: JSON.stringify(msg) }); }
  }
  vi.stubGlobal('WebSocket', Socket);

  const { client, host, root } = streamView();
  vi.spyOn(api, 'listAllTasks').mockResolvedValue([]);
  vi.spyOn(api, 'listApprovals').mockResolvedValue([]);

  const baseTask = makeTask({
    taskId: 'tsk-cold', projectId: 'orbit', title: 'Cold Race', goal: 'g0',
    requiredCapability: 'code', createdAt: 100, updatedAt: 500,
  });

  const makeAttempt = (no, state = 'succeeded') => streamAttempt({
    attemptId: `cold-a${no}`, taskId: 'tsk-cold', attemptNo: no, promptText: `cp-${no}`, state,
    startedAt: no * 100, finishedAt: state === 'succeeded' ? no * 100 + 50 : undefined,
  });

  const makeRaw = (no, seq) => streamMessage({
    seq, eventId: `ce-${no}`, taskId: 'tsk-cold', attemptId: `cold-a${no}`, projectId: 'orbit',
    payload: { text: `REPLY_COLD_${no};` },
  });

  const tlCalls = [];
  vi.spyOn(api, 'getTaskTimeline').mockImplementation((id, opts) => {
    const d = Promise.withResolvers();
    tlCalls.push({ id, opts, resolve: d.resolve });
    return d.promise;
  });

  const rawGates = new Map();
  vi.spyOn(api, 'getAttemptRaw').mockImplementation((aid) => {
    const d = Promise.withResolvers();
    rawGates.set(aid, d);
    return d.promise;
  });

  function ColdApp() {
    useRealtimeSync(999);
    const tlq = useTimeline('tsk-cold');
    if (!tlq.data) return 'loading';
    return h(SessionConversation, { taskId: 'tsk-cold', tl: tlq.data });
  }

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(ColdApp)));
    });
    await act(async () => {
      sockets[0].onopen();
      sockets[0].frame({ type: 'replay_end', replayHeadSeq: 999 });
    });
    expect(tlCalls).toHaveLength(1);
    expect(tlCalls[0].opts).toEqual({ inlineRecentRaw: true });

    // While initial cold timeline request #0 (captured at snapshotSeq=1000) is still pending,
    // attempt #2 starts (seq=1005) and finishes (seq=1010) over WS!
    await act(async () => {
      sockets[0].frame({ type: 'event', event: { seq: 1005, taskId: 'tsk-cold', attemptId: 'cold-a2', projectId: 'orbit', kind: 'attempt.started', visibility: 'timeline', payload: {} } });
      sockets[0].frame({ type: 'event', event: { seq: 1010, taskId: 'tsk-cold', attemptId: 'cold-a2', projectId: 'orbit', kind: 'attempt.finished', visibility: 'timeline', payload: {} } });
    });

    // Resolve request #0 with stale snapshotSeq=1000 (missing cold-a2)
    await act(async () => {
      tlCalls[0].resolve(streamTimeline({
        snapshotSeq: 1000, task: baseTask, attempts: [makeAttempt(1)],
        recentAttemptRaw: { 'cold-a1': [makeRaw(1, 1000)] }, attemptRawComplete: { 'cold-a1': true },
      }));
    });

    // useTimeline MUST automatically schedule a catchup refetch (#1) with inlineRecentRaw=true!
    await vi.waitFor(() => expect(tlCalls).toHaveLength(2));
    expect(tlCalls[1].opts).toEqual({ inlineRecentRaw: true });

    await act(async () => {
      tlCalls[1].resolve(streamTimeline({
        snapshotSeq: 1010, task: baseTask, attempts: [makeAttempt(1), makeAttempt(2)],
        recentAttemptRaw: { 'cold-a1': [makeRaw(1, 1000)], 'cold-a2': [makeRaw(2, 1008)] },
        attemptRawComplete: { 'cold-a1': true, 'cold-a2': true },
      }));
    });
    await vi.waitFor(() => expect(host.textContent).toContain('REPLY_COLD_2;'));

    // Now while mounted, a 3rd running attempt appears (seq=1020) followed by acp.usage (seq=1025) BEFORE cold-a3's first /raw finishes:
    // BOTH active in-session timeline refetches MUST omit inlineRecentRaw!
    await act(async () => {
      sockets[0].frame({ type: 'event', event: { seq: 1020, taskId: 'tsk-cold', attemptId: 'cold-a3', projectId: 'orbit', kind: 'attempt.started', visibility: 'timeline', payload: {} } });
    });
    await vi.waitFor(() => expect(tlCalls).toHaveLength(3));
    expect(tlCalls[2].opts).toBeUndefined();
    await act(async () => {
      tlCalls[2].resolve(streamTimeline({
        snapshotSeq: 1020, task: { ...baseTask, state: 'running', activeAttemptId: 'cold-a3' },
        attempts: [makeAttempt(1), makeAttempt(2), makeAttempt(3, 'running')],
      }));
    });
    // Wait until cold-a3's initial /raw request is actually in flight (data still undefined), then send acp.usage:
    await vi.waitFor(() => expect(rawGates.has('cold-a3')).toBe(true));
    await act(async () => {
      sockets[0].frame({ type: 'event', event: { seq: 1025, taskId: 'tsk-cold', attemptId: 'cold-a3', projectId: 'orbit', kind: 'acp.usage', visibility: 'timeline', payload: {} } });
    });
    await vi.waitFor(() => expect(tlCalls).toHaveLength(4));
    expect(tlCalls[3].opts).toBeUndefined();
    await act(async () => {
      tlCalls[3].resolve(streamTimeline({
        snapshotSeq: 1025, task: { ...baseTask, state: 'running', activeAttemptId: 'cold-a3' },
        attempts: [makeAttempt(1), makeAttempt(2), makeAttempt(3, 'running')],
      }));
      rawGates.get('cold-a3')?.resolve({ events: [makeRaw(3, 1022)] });
    });
    await vi.waitFor(() => expect(host.textContent).toContain('REPLY_COLD_3;'));
  } finally {
    await act(async () => root.unmount());
    client.clear();
    attemptWatchRegistry.forget('cold-a3');
    vi.unstubAllGlobals();
  }
});

test('a confirmed bootstrap refreshes only cached placeholder timelines', async () => {
  const { client, host, root } = streamView();

  // Uncached task IDs must not allocate or trigger any timeline query
  noteTaskTimelineRequiredSeq(client, 'uncached-ghost-task', 999);
  reconcileConfirmedBootTimelines(client, 999);
  expect(client.getQueryCache().find({ queryKey: ['task-timeline', 'uncached-ghost-task'] })).toBeUndefined();

  let seq = 40;
  const getTl = vi.spyOn(api, 'getTaskTimeline').mockImplementation(async (id) => streamTimeline({
    snapshotSeq: seq,
    task: makeTask({
      taskId: id, projectId: 'orbit', title: id, goal: 'g', requiredCapability: 'code', createdAt: 1,
      updatedAt: 2,
    }),
    attempts: [],
  }));

  class Socket {
    static OPEN = 1;
    readyState = 1;
    send() {}
    close() {}
  }
  vi.stubGlobal('WebSocket', Socket);

  function EarlyBootApp({ bootSeq }) {
    useRealtimeSync(bootSeq);
    const tl = useTimeline('tsk-early', false);
    return String(tl.data?.snapshotSeq ?? 'pending');
  }

  try {
    // 1. Mount while bootstrap is still an unconfirmed placeholder (bootSeq = undefined): timeline resolves at snapshotSeq=40.
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(EarlyBootApp, { bootSeq: undefined })));
    });
    await vi.waitFor(() => expect(host.textContent).toBe('40'));
    expect(getTl).toHaveBeenCalledTimes(1);

    // 2. Authoritative bootstrap finishes at snapshotSeq=55 -> useRealtimeSync reconciles tsk-early up to 55!
    seq = 55;
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(EarlyBootApp, { bootSeq: 55 })));
    });
    await vi.waitFor(() => expect(host.textContent).toBe('55'));
    expect(getTl).toHaveBeenCalledTimes(2);
  } finally {
    await act(async () => root.unmount());
    client.clear();
    vi.unstubAllGlobals();
  }
});
