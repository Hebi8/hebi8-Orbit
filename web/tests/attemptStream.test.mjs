// @vitest-environment happy-dom
import { createElement as h, act } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api } from '../src/lib/api';
import {
  useAttemptRaw,
  useTimeline,
  useHebi8Main,
  getAttemptRawSyncController,
  noteTaskTimelineRequiredSeq,
  reconcileConfirmedBootTimelines,
  scheduleAttemptRawCatchup,
  seedTimelineAttemptRaw,
} from '../src/hooks/queries';
import { useRealtimeSync } from '../src/hooks/useRealtimeSync';
import { attemptWatchRegistry, createAttemptRawSyncController, createAttemptWatchRegistry } from '../src/lib/attemptStream';
import { createPreviewApi } from '../src/preview/api';

import { forbidNetwork } from './support/noNetwork.mjs';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;
forbidNetwork();

// These observers mount alongside a conversation and are independent of raw streaming.
beforeEach(() => {
  vi.spyOn(api, 'getTaskGoals').mockResolvedValue({ goalTrail: [] });
  vi.spyOn(api, 'getHebi8Inbox').mockResolvedValue({ items: [], unreadCount: 0, maxEventSeq: 0 });
  vi.spyOn(api, 'markTasksSeen').mockResolvedValue({ seenTasks: {} });
});
afterEach(() => vi.restoreAllMocks());

test('visible attempts stay pinned and the five most recently viewed live attempts stay subscribed', () => {
  const registry = createAttemptWatchRegistry();
  const release = registry.retain('visible');
  for (const id of ['a', 'b', 'c', 'd', 'a', 'e']) registry.retain(id)();
  expect(registry.getIds()).toEqual(['a', 'c', 'd', 'e', 'visible']);
  release();
  registry.forget('a');
  expect(registry.getIds()).not.toContain('a');
});

function View({ id, live, hebi8 }) {
  useHebi8Main(hebi8);
  useTimeline(id);
  const raw = useAttemptRaw(id, { enabled: true, live });
  return raw.data?.map((ev) => ev.payload.text).join(' ');
}

function Session({ id, live, hebi8 }) {
  useRealtimeSync(0);
  return id ? h(View, { id, live, hebi8 }) : null;
}

test.each([
  ['main', false, false, false],
  ['child', false, false, false],
  ['pa', false, true, false],
  ['reconnect', false, false, true],
  ['live', true, false, false],
])('reopens %s from the contiguous HTTP cursor only when needed', async (id, live, finished, reconnect) => {
  vi.useFakeTimers();
  const tick = (ms) => act(async () => vi.advanceTimersByTimeAsync(ms));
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
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: 60_000 } } });
  const host = document.createElement('div');
  const root = createRoot(host);
  const draw = async (route, live) => act(async () => root.render(
    h(QueryClientProvider, { client }, h(Session, { id: route, live, hebi8: id === 'pa' })),
  ));
  const records = [{ seq: 1, payload: { text: 'first' } }];
  const load = vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (_aid, after) => ({
    events: records.filter((ev) => ev.seq > after),
  }));
  const timeline = vi.spyOn(api, 'getTaskTimeline').mockResolvedValue({ attempts: [] });
  vi.spyOn(api, 'getHebi8Main').mockResolvedValue({});
  try {
    await draw(id, live);
    await act(async () => {
      sockets[0].onopen();
      sockets[0].frame({ type: 'replay_end' });
    });
    await tick(1);
    expect(client.getQueryData(['attempt-raw', id])).toHaveLength(1);
    await draw(undefined, false);
    const sync = getAttemptRawSyncController(client);
    expect(sync.isSettled(id)).toBe(!live);
    records.push({ seq: 2, payload: { text: 'reply' } });
    if (finished) {
      sockets[0].frame({ type: 'event', event: { seq: 3, taskId: id, attemptId: id, kind: 'attempt.finished' } });
      expect(sync.isSettled(id)).toBe(false);
      expect(attemptWatchRegistry.getIds()).not.toContain(id);
    }
    if (reconnect) {
      attemptWatchRegistry.forget(id); // Dormant, outside the recent watch set.
      sockets[0].onclose();
      await tick(1000);
      expect(sockets).toHaveLength(2);
      sockets[1].onopen();
      sockets[1].frame({ type: 'replay_end', replayHeadSeq: 3 });
      expect(sync.isSettled(id)).toBe(false);
    }
    expect(load).toHaveBeenCalledTimes(1);
    await draw(id, false);
    await tick(125);
    const catchup = finished || reconnect || live;
    expect(host.textContent).toBe(catchup ? 'first reply' : 'first');
    expect(load.mock.calls.map((args) => args[1])).toEqual(catchup ? [0, 1] : [0]);
    expect(timeline).toHaveBeenCalledTimes(finished ? 2 : 1);
    expect(sync.isSettled(id)).toBe(true);
    await draw(undefined, false);
    await draw(id, false);
    await tick(125);
    expect(load).toHaveBeenCalledTimes(catchup ? 2 : 1);
    await draw(undefined, false);
    client.removeQueries({ queryKey: ['attempt-raw', id] });
    expect(sync.isSettled(id)).toBe(false);
    await draw(id, false);
    await tick(1);
    expect(load.mock.calls.at(-1)[1]).toBe(0);
    expect(host.textContent).toBe('first reply');
  } finally {
    await act(async () => root.unmount());
    client.clear();
    attemptWatchRegistry.forget(id);
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    vi.useRealTimers();
  }
});

import { PAPage } from '../src/pages/PAPage';
import { SessionConversation } from '../src/session/SessionConversation';

test('timeline inline recentAttemptRaw renders terminal & live turns with zero /raw RTTs, skips redundant watch_ack, and continues >500-frame pagination', async () => {
  const sockets = [];
  class Socket {
    static OPEN = 1;
    readyState = 1;
    sent = [];
    constructor() { sockets.push(this); }
    close() {}
    send(raw) { this.sent.push(JSON.parse(raw)); }
    frame(msg) { this.onmessage({ data: JSON.stringify(msg) }); }
  }
  vi.stubGlobal('WebSocket', Socket);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: 60_000 } } });
  const host = document.createElement('div');
  const root = createRoot(host);

  function InlineSession({ taskId }) {
    useRealtimeSync(100);
    const tl = useTimeline(taskId);
    const doneRaw = useAttemptRaw('att-done', { enabled: !!tl.data, live: false, immutable: true });
    const liveRaw = useAttemptRaw('att-live', { enabled: !!tl.data, live: true, immutable: false });
    const partialRaw = useAttemptRaw('att-partial', { enabled: !!tl.data, live: false, immutable: true });
    if (!tl.data) return 'loading';
    return [
      doneRaw.data?.map((e) => e.payload.text).join(''),
      liveRaw.data?.map((e) => e.payload.text).join(''),
      partialRaw.data?.length ?? 0,
    ].join('|');
  }

  const partialPage1 = Array.from({ length: 500 }, (_, idx) => ({
    seq: idx + 1,
    eventId: `ev-p-${idx + 1}`,
    streamId: 'att-partial',
    attemptId: 'att-partial',
    actorKind: 'runner',
    actorId: 'hub-node',
    kind: 'acp.message_batch',
    visibility: 'raw_acp',
    payload: { text: `p${idx + 1}` },
    createdAt: idx + 1,
  }));

  const loadRaw = vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (aid, afterSeq) => {
    if (aid === 'att-partial' && afterSeq === 500) {
      return {
        events: [
          {
            seq: 501,
            eventId: 'ev-p-501',
            streamId: 'att-partial',
            attemptId: 'att-partial',
            actorKind: 'runner',
            actorId: 'hub-node',
            kind: 'acp.message_batch',
            visibility: 'raw_acp',
            payload: { text: 'p501' },
            createdAt: 501,
          },
        ],
      };
    }
    if (aid === 'att-live' && afterSeq === 600) {
      return {
        events: [
          {
            seq: 602,
            eventId: 'ev-live-602',
            streamId: 'att-live',
            attemptId: 'att-live',
            actorKind: 'runner',
            actorId: 'hub-node',
            kind: 'acp.message_batch',
            visibility: 'raw_acp',
            payload: { text: '+gap' },
            createdAt: 602,
          },
        ],
      };
    }
    return { events: [] };
  });

  vi.spyOn(api, 'getTaskTimeline').mockResolvedValue({
    snapshotSeq: 600,
    attempts: [],
    recentAttemptRaw: {
      'att-done': [{ seq: 550, eventId: 'e1', streamId: 'att-done', attemptId: 'att-done', actorKind: 'runner', actorId: 'hub-node', kind: 'acp.message_batch', visibility: 'raw_acp', payload: { text: 'done-prose' }, createdAt: 1 }],
      'att-live': [{ seq: 580, eventId: 'e2', streamId: 'att-live', attemptId: 'att-live', actorKind: 'runner', actorId: 'hub-node', kind: 'acp.message_batch', visibility: 'raw_acp', payload: { text: 'live-start' }, createdAt: 2 }],
      'att-partial': partialPage1,
    },
    attemptRawComplete: {
      'att-done': true,
      'att-live': true,
      'att-partial': false,
    },
  });

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(InlineSession, { taskId: 'tsk-1' })));
    });
    sockets[0].onopen();
    sockets[0].frame({ type: 'replay_end', replayHeadSeq: 600 });

    await vi.waitFor(() => expect(host.textContent).toBe('done-prose|live-start|501'));

    // Only att-partial (complete=false) needed 1 continuation call starting at afterSeq=500;
    // att-done and att-live made ZERO /raw HTTP requests!
    expect(loadRaw.mock.calls.map(([aid, after]) => [aid, after])).toEqual([['att-partial', 500]]);

    // watch_ack with seq <= timeline snapshotSeq (600) MUST NOT trigger a redundant HTTP /raw request
    await act(async () => {
      sockets[0].frame({ type: 'watch_ack', attemptIds: ['att-live'], seq: 600 });
    });
    expect(loadRaw).toHaveBeenCalledTimes(1);

    // watch_ack with seq > httpCursor (605 > 600) DOES trigger gap catchup from afterSeq=600
    await act(async () => {
      sockets[0].frame({ type: 'watch_ack', attemptIds: ['att-live'], seq: 605 });
    });
    await vi.waitFor(() => expect(host.textContent).toBe('done-prose|live-start+gap|501'));
    expect(loadRaw.mock.calls.map(([aid, after]) => [aid, after])).toEqual([
      ['att-partial', 500],
      ['att-live', 600],
    ]);

    // Unmount and remount settled immutable turns -> ZERO /raw calls on return!
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, null));
    });
    const sync = getAttemptRawSyncController(client);
    expect(sync.isCaughtUp('att-done')).toBe(true);
    expect(sync.isCaughtUp('att-partial')).toBe(true);

    loadRaw.mockClear();
    vi.spyOn(api, 'getTaskTimeline').mockResolvedValue({ attempts: [] });
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(InlineSession, { taskId: 'tsk-1' })));
    });
    await vi.waitFor(() => expect(host.textContent).toContain('done-prose|'));
    expect(loadRaw.mock.calls.filter(([aid]) => aid === 'att-done' || aid === 'att-partial')).toEqual([]);
  } finally {
    await act(async () => root.unmount());
    client.clear();
    attemptWatchRegistry.forget('att-live');
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  }
});

test('PAPage uses boot.hebi8MainTaskId to fire timeline in parallel before getHebi8Main resolves', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const host = document.createElement('div');
  const root = createRoot(host);
  const mainDeferred = Promise.withResolvers();

  const getMain = vi.spyOn(api, 'getHebi8Main').mockReturnValue(mainDeferred.promise);
  const getTimeline = vi.spyOn(api, 'getTaskTimeline').mockResolvedValue({
    snapshotSeq: 50,
    task: {
      taskId: 'tsk-pa-main',
      projectId: '_pa',
      title: 'Hebi8',
      goal: '',
      requiredCapability: 'primary-dev',
      preferredAdapter: 'agy',
      state: 'done',
      openAnnotationCount: 0,
      deliveryCount: 0,
      queuedInputCount: 0,
      workerCount: 0,
      version: 1,
      readyVersion: 1,
      createdBy: 'human',
      createdAt: 1000,
      updatedAt: 2000,
    },
    attempts: [
      {
        attemptId: 'pa-a1',
        taskId: 'tsk-pa-main',
        projectId: '_pa',
        attemptNo: 1,
        machineId: 'hub-node',
        adapter: 'agy',
        triggerKind: 'followup',
        promptText: '今日待办',
        state: 'succeeded',
        startedAt: 1500,
        finishedAt: 1800,
      },
    ],
    deliveries: [],
    annotations: [],
    pendingInputs: [],
    approvals: [],
    sources: [],
    boardMembers: [],
    events: [],
    recentAttemptRaw: {
      'pa-a1': [
        {
          seq: 12,
          eventId: 'ev-pa-1',
          streamId: 'pa-a1',
          taskId: 'tsk-pa-main',
          attemptId: 'pa-a1',
          projectId: '_pa',
          actorKind: 'runner',
          actorId: 'hub-node',
          kind: 'acp.message_batch',
          visibility: 'raw_acp',
          payload: { text: '首屏直出主对话正文' },
          createdAt: 1600,
        },
      ],
    },
    attemptRawComplete: { 'pa-a1': true },
  });
  const getRaw = vi.spyOn(api, 'getAttemptRaw').mockResolvedValue({ events: [] });
  vi.spyOn(api, 'listAllTasks').mockResolvedValue([]);

  const boot = {
    hebi8MainTaskId: 'tsk-pa-main',
    projects: [{ projectId: '_pa', displayName: 'Hebi8', repoIdentity: '_pa', defaultBranch: 'master', mirrorBarePath: '', defaultCapability: 'primary-dev', defaultAdapter: 'agy', ideScheme: 'cursor', anchors: {}, activeTaskCount: 0, blockedTaskCount: 0, archived: false, updatedAt: 1000 }],
    machines: [{ machineId: 'hub-node', displayName: 'hub-node', transportMode: 'local_ws', status: 'online', capabilities: ['primary-dev'], resources: {}, updatedAt: 1000 }],
    openInboxItems: [],
    activeTasks: [],
    paThreads: [],
    paState: { paId: 'default', lastReadEventSeq: 0, focusPointers: [], updatedAt: 1000 },
    snapshotSeq: 50,
  };

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(PAPage, { boot })));
    });
    // Both requests fire concurrently; timeline renders full prose even BEFORE getHebi8Main resolves!
    expect(getMain).toHaveBeenCalledTimes(1);
    expect(getTimeline).toHaveBeenCalledWith('tsk-pa-main', { inlineRecentRaw: true });
    await vi.waitFor(() => expect(host.textContent).toContain('首屏直出主对话正文'));
    expect(getRaw).not.toHaveBeenCalled();

    mainDeferred.resolve({
      task: { taskId: 'tsk-pa-main', projectId: '_pa' },
      nodes: [],
      pins: [],
      lineSummary: { totalNodes: 0, segmentCount: 0, foldCount: 0, pinnedCount: 0, maxLevel: 0 },
      pendingTurnsSinceLastFold: 1,
      pendingCharsSinceLastFold: 20,
      updatedTopLevelTaskCount: 0,
    });
    await act(async () => { await mainDeferred.promise; });
  } finally {
    await act(async () => root.unmount());
    client.clear();
    vi.restoreAllMocks();
  }
});

test('SessionConversation hydrates older turns newest-to-oldest with bounded concurrency <= 2 and keeps all permanent prose', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const host = document.createElement('div');
  const root = createRoot(host);

  const attempts = Array.from({ length: 10 }, (_, idx) => {
    const no = idx + 1;
    return {
      attemptId: `a${no}`,
      taskId: 'tsk-long',
      projectId: 'orbit',
      attemptNo: no,
      machineId: 'hub-node',
      adapter: 'agy',
      triggerKind: no === 1 ? 'initial' : 'followup',
      promptText: `prompt-${no}`,
      state: 'succeeded',
      startedAt: no * 1000,
      finishedAt: no * 1000 + 500,
    };
  });

  const recentAttemptRaw = {};
  const attemptRawComplete = {};
  for (let no = 5; no <= 10; no++) {
    const aid = `a${no}`;
    recentAttemptRaw[aid] = [
      {
        seq: no * 10,
        eventId: `ev-${no}`,
        streamId: aid,
        taskId: 'tsk-long',
        attemptId: aid,
        projectId: 'orbit',
        actorKind: 'runner',
        actorId: 'hub-node',
        kind: 'acp.message_batch',
        visibility: 'raw_acp',
        payload: { text: `reply-${no}` },
        createdAt: no * 1000 + 100,
      },
    ];
    attemptRawComplete[aid] = true;
  }

  let inFlight = 0;
  let maxInFlight = 0;
  const callOrder = [];
  const gates = new Map();

  vi.spyOn(api, 'getAttemptRaw').mockImplementation((aid) => {
    callOrder.push(aid);
    inFlight++;
    if (inFlight > maxInFlight) maxInFlight = inFlight;
    const deferred = Promise.withResolvers();
    gates.set(aid, () => {
      inFlight--;
      const no = Number(aid.slice(1));
      deferred.resolve({
        events: [
          {
            seq: no * 10,
            eventId: `ev-${no}`,
            streamId: aid,
            taskId: 'tsk-long',
            attemptId: aid,
            projectId: 'orbit',
            actorKind: 'runner',
            actorId: 'hub-node',
            kind: 'acp.message_batch',
            visibility: 'raw_acp',
            payload: { text: `reply-${no}` },
            createdAt: no * 1000 + 100,
          },
        ],
      });
    });
    return deferred.promise;
  });

  const tl = {
    snapshotSeq: 200,
    task: {
      taskId: 'tsk-long',
      projectId: 'orbit',
      title: 'Long Session',
      goal: 'prompt-1',
      requiredCapability: 'code',
      preferredAdapter: 'agy',
      state: 'done',
      openAnnotationCount: 0,
      deliveryCount: 0,
      queuedInputCount: 0,
      workerCount: 0,
      version: 10,
      readyVersion: 10,
      createdBy: 'human',
      createdAt: 500,
      updatedAt: 11000,
    },
    attempts,
    deliveries: [],
    annotations: [],
    pendingInputs: [],
    approvals: [],
    sources: [],
    boardMembers: [],
    events: [],
    recentAttemptRaw,
    attemptRawComplete,
  };

  vi.spyOn(api, 'getTaskTimeline').mockResolvedValue(tl);

  function LongWrap() {
    const tlq = useTimeline('tsk-long');
    if (!tlq.data) return null;
    return h(SessionConversation, { taskId: 'tsk-long', tl: tlq.data });
  }

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(LongWrap)));
    });

    // Tail 6 turns (reply-5..reply-10) render immediately; only newest 2 older turns ({a3, a4}) fire initially!
    await vi.waitFor(() => {
      for (let no = 5; no <= 10; no++) {
        expect(host.textContent).toContain(`reply-${no}`);
      }
      expect([...callOrder].sort()).toEqual(['a3', 'a4']);
    });
    expect(maxInFlight).toBeLessThanOrEqual(2);

    // Finish a4 -> a2 fires next (strictly reverse order across batches: {a3,a4} -> a2 -> a1!)
    await act(async () => { gates.get('a4')(); });
    await vi.waitFor(() => expect(callOrder.slice(2)).toEqual(['a2']));
    expect(maxInFlight).toBeLessThanOrEqual(2);

    // Finish a3 -> a1 fires next
    await act(async () => { gates.get('a3')(); });
    await vi.waitFor(() => expect(callOrder.slice(2)).toEqual(['a2', 'a1']));
    expect(maxInFlight).toBeLessThanOrEqual(2);

    await act(async () => {
      gates.get('a2')();
      gates.get('a1')();
    });
    await vi.waitFor(() => {
      for (let no = 1; no <= 10; no++) {
        expect(host.textContent).toContain(`reply-${no}`);
      }
    });
  } finally {
    await act(async () => root.unmount());
    client.clear();
    vi.restoreAllMocks();
  }
});

test('SessionConversation hydrates all turns without stalling when cursor tracking exceeds maxTrackedAttempts', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const host = document.createElement('div');
  const root = createRoot(host);

  const sync = getAttemptRawSyncController(client);
  // Pre-fill the real 10,000-entry cursor tracker to capacity so every hydrated turn triggers LRU eviction past capacity.
  for (let bg = 1; bg <= 10_000; bg++) {
    sync.seedFromTimeline(`bg-evict-${bg}`, [{ seq: bg }], true, 10, true);
  }

  const total = 24;
  const attempts = Array.from({ length: total }, (_, idx) => {
    const no = idx + 1;
    return {
      attemptId: `evict-a${no}`,
      taskId: 'tsk-510',
      projectId: 'orbit',
      attemptNo: no,
      machineId: 'hub-node',
      adapter: 'agy',
      triggerKind: no === 1 ? 'initial' : 'followup',
      promptText: `p-${no}`,
      state: 'succeeded',
      startedAt: no * 100,
      finishedAt: no * 100 + 50,
    };
  });

  const recentAttemptRaw = {};
  const attemptRawComplete = {};
  for (let no = total - 5; no <= total; no++) {
    const aid = `evict-a${no}`;
    recentAttemptRaw[aid] = [
      {
        seq: no * 10,
        eventId: `ev-510-${no}`,
        streamId: aid,
        taskId: 'tsk-510',
        attemptId: aid,
        projectId: 'orbit',
        actorKind: 'runner',
        actorId: 'hub-node',
        kind: 'acp.message_batch',
        visibility: 'raw_acp',
        payload: { text: `prose-${no};` },
        createdAt: no * 100 + 10,
      },
    ];
    attemptRawComplete[aid] = true;
  }

  vi.spyOn(api, 'listAllTasks').mockResolvedValue([]);
  vi.spyOn(api, 'listApprovals').mockResolvedValue([]);

  let inFlight = 0;
  let maxInFlight = 0;
  vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (aid) => {
    inFlight++;
    if (inFlight > maxInFlight) maxInFlight = inFlight;
    // Simulate cursor-map eviction on already-hydrated mounted turns while their React Query data remains cached.
    if (aid === 'evict-a10') {
      sync.reset('evict-a20');
      sync.reset('evict-a19');
      sync.reset('evict-a18');
    }
    await Promise.resolve();
    inFlight--;
    const no = Number(aid.replace('evict-a', ''));
    return {
      events: [
        {
          seq: no * 10,
          eventId: `ev-510-${no}`,
          streamId: aid,
          taskId: 'tsk-510',
          attemptId: aid,
          projectId: 'orbit',
          actorKind: 'runner',
          actorId: 'hub-node',
          kind: 'acp.message_batch',
          visibility: 'raw_acp',
          payload: { text: `prose-${no};` },
          createdAt: no * 100 + 10,
        },
      ],
    };
  });

  vi.spyOn(api, 'getTaskTimeline').mockResolvedValue({
    snapshotSeq: 9000,
    task: {
      taskId: 'tsk-510',
      projectId: 'orbit',
      title: '510 Turns',
      goal: 'p-1',
      requiredCapability: 'code',
      preferredAdapter: 'agy',
      state: 'done',
      openAnnotationCount: 0,
      deliveryCount: 0,
      queuedInputCount: 0,
      workerCount: 0,
      version: 1,
      readyVersion: 1,
      createdBy: 'human',
      createdAt: 100,
      updatedAt: 90000,
    },
    attempts,
    deliveries: [],
    annotations: [],
    pendingInputs: [],
    approvals: [],
    sources: [],
    boardMembers: [],
    events: [],
    recentAttemptRaw,
    attemptRawComplete,
  });

  // Also unit-verify small cap eviction prefers evicting settled entries over incomplete ones.
  const tinySync = createAttemptRawSyncController({ maxTrackedAttempts: 2 });
  tinySync.markNeedsCatchup('incomplete-1', 50);
  tinySync.seedFromTimeline('settled-1', [{ seq: 10 }], true, 50, true);
  tinySync.markNeedsCatchup('incomplete-2', 50);
  expect(tinySync.hasState('incomplete-1')).toBe(true);
  expect(tinySync.hasState('incomplete-2')).toBe(true);
  expect(tinySync.hasState('settled-1')).toBe(false);

  function Wrap510() {
    const tlq = useTimeline('tsk-510');
    if (!tlq.data) return null;
    return h(SessionConversation, { taskId: 'tsk-510', tl: tlq.data });
  }

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(Wrap510)));
    });
    await vi.waitFor(() => {
      expect(host.textContent).toContain('prose-1;');
      expect(host.textContent).toContain('prose-24;');
      expect(host.textContent).not.toContain('载入过程…');
    });
    expect(host.textContent).toContain('prose-20;');
    expect(sync.hasState('bg-evict-1')).toBe(false);
    expect(sync.hasState('evict-a20')).toBe(false);
    expect(maxInFlight).toBeLessThanOrEqual(2);
  } finally {
    await act(async () => root.unmount());
    client.clear();
    vi.restoreAllMocks();
  }
});

test('truncated >500-frame tail turns preserve caughtUp state across timeline refreshes without blocking older history or refetching', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const host = document.createElement('div');
  const root = createRoot(host);

  const attempts = Array.from({ length: 10 }, (_, idx) => {
    const no = idx + 1;
    return {
      attemptId: `tr-a${no}`,
      taskId: 'tsk-trunc',
      projectId: 'orbit',
      attemptNo: no,
      machineId: 'hub-node',
      adapter: 'agy',
      triggerKind: no === 1 ? 'initial' : 'followup',
      promptText: `tp-${no}`,
      state: 'succeeded',
      startedAt: no * 1000,
      finishedAt: no * 1000 + 500,
    };
  });

  const makePrefix500 = (aid, baseSeq) =>
    Array.from({ length: 500 }, (_, i) => ({
      seq: baseSeq + i + 1,
      eventId: `${aid}-e-${i + 1}`,
      streamId: aid,
      taskId: 'tsk-trunc',
      attemptId: aid,
      projectId: 'orbit',
      actorKind: 'runner',
      actorId: 'hub-node',
      kind: 'acp.message_batch',
      visibility: 'raw_acp',
      payload: { text: i === 0 ? `head-${aid} ` : '' },
      createdAt: baseSeq + i + 1,
    }));

  const recentAttemptRaw = {};
  const attemptRawComplete = {};
  for (let no = 5; no <= 8; no++) {
    const aid = `tr-a${no}`;
    recentAttemptRaw[aid] = [
      {
        seq: no * 1000,
        eventId: `${aid}-e1`,
        streamId: aid,
        taskId: 'tsk-trunc',
        attemptId: aid,
        projectId: 'orbit',
        actorKind: 'runner',
        actorId: 'hub-node',
        kind: 'acp.message_batch',
        visibility: 'raw_acp',
        payload: { text: `ok-${aid}` },
        createdAt: no * 1000,
      },
    ];
    attemptRawComplete[aid] = true;
  }
  // Two tail turns (tr-a9, tr-a10) each exceed 500 frames (complete = false)
  recentAttemptRaw['tr-a9'] = makePrefix500('tr-a9', 9000);
  attemptRawComplete['tr-a9'] = false;
  recentAttemptRaw['tr-a10'] = makePrefix500('tr-a10', 10000);
  attemptRawComplete['tr-a10'] = false;

  const tlPayload = {
    snapshotSeq: 20000,
    task: {
      taskId: 'tsk-trunc',
      projectId: 'orbit',
      title: 'Truncated Tail',
      goal: 'tp-1',
      requiredCapability: 'code',
      preferredAdapter: 'agy',
      state: 'done',
      openAnnotationCount: 0,
      deliveryCount: 0,
      queuedInputCount: 0,
      workerCount: 0,
      version: 1,
      readyVersion: 1,
      createdBy: 'human',
      createdAt: 500,
      updatedAt: 11000,
    },
    attempts,
    deliveries: [],
    annotations: [],
    pendingInputs: [],
    approvals: [],
    sources: [],
    boardMembers: [],
    events: [],
    recentAttemptRaw,
    attemptRawComplete,
  };

  const getRaw = vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (aid, afterSeq) => {
    if (aid === 'tr-a9' && afterSeq === 9500) {
      return {
        events: [{ seq: 9501, eventId: 'tr-a9-tail', streamId: aid, taskId: 'tsk-trunc', attemptId: aid, projectId: 'orbit', actorKind: 'runner', actorId: 'hub-node', kind: 'acp.message_batch', visibility: 'raw_acp', payload: { text: 'tail-tr-a9' }, createdAt: 9501 }],
      };
    }
    if (aid === 'tr-a10' && afterSeq === 10500) {
      return {
        events: [{ seq: 10501, eventId: 'tr-a10-tail', streamId: aid, taskId: 'tsk-trunc', attemptId: aid, projectId: 'orbit', actorKind: 'runner', actorId: 'hub-node', kind: 'acp.message_batch', visibility: 'raw_acp', payload: { text: 'tail-tr-a10' }, createdAt: 10501 }],
      };
    }
    return {
      events: [{ seq: Number(aid.replace('tr-a', '')) * 10, eventId: `${aid}-hist`, streamId: aid, taskId: 'tsk-trunc', attemptId: aid, projectId: 'orbit', actorKind: 'runner', actorId: 'hub-node', kind: 'acp.message_batch', visibility: 'raw_acp', payload: { text: `hist-${aid}` }, createdAt: 100 }],
    };
  });

  vi.spyOn(api, 'getTaskTimeline').mockResolvedValue(tlPayload);

  function TruncWrap() {
    const tlq = useTimeline('tsk-trunc');
    if (!tlq.data) return null;
    return h(SessionConversation, { taskId: 'tsk-trunc', tl: tlq.data });
  }

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(TruncWrap)));
    });
    await vi.waitFor(() => {
      expect(host.textContent).toContain('tail-tr-a9');
      expect(host.textContent).toContain('tail-tr-a10');
      expect(host.textContent).toContain('hist-tr-a1');
    });

    const sync = getAttemptRawSyncController(client);
    expect(sync.isCaughtUp('tr-a9')).toBe(true);
    expect(sync.isCaughtUp('tr-a10')).toBe(true);

    // Simulate timeline refresh re-seeding the truncated 500-frame prefixes: caughtUp MUST remain true!
    getRaw.mockClear();
    await act(async () => {
      seedTimelineAttemptRaw(client, { ...tlPayload, snapshotSeq: 20050 });
    });
    expect(sync.isCaughtUp('tr-a9')).toBe(true);
    expect(sync.isCaughtUp('tr-a10')).toBe(true);
    expect(getRaw).not.toHaveBeenCalled();

    // Unmount and remount -> still zero redundant /raw refetches!
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, null));
    });
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(TruncWrap)));
    });
    await vi.waitFor(() => expect(host.textContent).toContain('tail-tr-a10'));
    expect(getRaw).not.toHaveBeenCalled();
  } finally {
    await act(async () => root.unmount());
    client.clear();
    vi.restoreAllMocks();
  }
});

test('reopening a cached conversation after WS reconnect enforces <= 2 concurrency while keeping cached prose visible', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const host = document.createElement('div');
  const root = createRoot(host);

  const count = 16;
  const attempts = Array.from({ length: count }, (_, idx) => {
    const no = idx + 1;
    return {
      attemptId: `rc-a${no}`,
      taskId: 'tsk-rc',
      projectId: 'orbit',
      attemptNo: no,
      machineId: 'hub-node',
      adapter: 'agy',
      triggerKind: no === 1 ? 'initial' : 'followup',
      promptText: `rc-p-${no}`,
      state: 'succeeded',
      startedAt: no * 100,
      finishedAt: no * 100 + 50,
    };
  });

  // Pre-seed all 16 turns as previously hydrated in cache, then simulate WS reconnect catchup invalidation.
  const sync = getAttemptRawSyncController(client);
  for (let no = 1; no <= count; no++) {
    const aid = `rc-a${no}`;
    const evs = [
      {
        seq: no * 10,
        eventId: `rc-ev-${no}`,
        streamId: aid,
        taskId: 'tsk-rc',
        attemptId: aid,
        projectId: 'orbit',
        actorKind: 'runner',
        actorId: 'hub-node',
        kind: 'acp.message_batch',
        visibility: 'raw_acp',
        payload: { text: `cached-prose-${no};` },
        createdAt: no * 100 + 10,
      },
    ];
    client.setQueryData(['attempt-raw', aid], evs);
    sync.seedFromTimeline(aid, evs, true, 500, true);
  }
  for (let no = 1; no <= count; no++) {
    scheduleAttemptRawCatchup(client, `rc-a${no}`, 800);
  }

  let inFlight = 0;
  let maxInFlight = 0;
  const gates = [];
  const getRaw = vi.spyOn(api, 'getAttemptRaw').mockImplementation(() => {
    inFlight++;
    if (inFlight > maxInFlight) maxInFlight = inFlight;
    const deferred = Promise.withResolvers();
    gates.push(() => {
      inFlight--;
      deferred.resolve({ events: [] });
    });
    return deferred.promise;
  });

  const tl = {
    snapshotSeq: 500,
    task: {
      taskId: 'tsk-rc',
      projectId: 'orbit',
      title: 'Reconnect Session',
      goal: 'rc-p-1',
      requiredCapability: 'code',
      preferredAdapter: 'agy',
      state: 'done',
      openAnnotationCount: 0,
      deliveryCount: 0,
      queuedInputCount: 0,
      workerCount: 0,
      version: 1,
      readyVersion: 1,
      createdBy: 'human',
      createdAt: 100,
      updatedAt: 5000,
    },
    attempts,
    deliveries: [],
    annotations: [],
    pendingInputs: [],
    approvals: [],
    sources: [],
    boardMembers: [],
    events: [],
  };

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-rc', tl })));
    });

    // Cached prose for all 16 turns stays immediately visible with ZERO loading spinners,
    // while stale background catchup refetches strictly obey HISTORICAL_RAW_CONCURRENCY = 2!
    for (let no = 1; no <= count; no++) {
      expect(host.textContent).toContain(`cached-prose-${no};`);
    }
    expect(host.textContent).not.toContain('载入过程…');
    expect(inFlight).toBe(2);
    expect(maxInFlight).toBe(2);

    while (gates.length > 0) {
      const batch = gates.splice(0, gates.length);
      await act(async () => {
        for (const release of batch) release();
      });
    }
    await vi.waitFor(() => {
      for (let no = 1; no <= count; no++) {
        expect(sync.isCaughtUp(`rc-a${no}`)).toBe(true);
      }
    });
    expect(getRaw).toHaveBeenCalledTimes(count);
    expect(maxInFlight).toBeLessThanOrEqual(2);
  } finally {
    await act(async () => root.unmount());
    client.clear();
    vi.restoreAllMocks();
  }
});

test('PAPage renders initialization error instead of infinite loading when getHebi8Main fails without boot.hebi8MainTaskId', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const host = document.createElement('div');
  const root = createRoot(host);

  vi.spyOn(api, 'getHebi8Main').mockRejectedValue(new Error('SQLITE_BUSY'));
  const getTimeline = vi.spyOn(api, 'getTaskTimeline');
  vi.spyOn(api, 'listAllTasks').mockResolvedValue([]);

  const freshBoot = {
    projects: [{ projectId: '_pa', displayName: 'Hebi8', repoIdentity: '_pa', defaultBranch: 'master', mirrorBarePath: '', defaultCapability: 'primary-dev', defaultAdapter: 'agy', ideScheme: 'cursor', anchors: {}, activeTaskCount: 0, blockedTaskCount: 0, archived: false, updatedAt: 1000 }],
    machines: [],
    openInboxItems: [],
    activeTasks: [],
    paThreads: [],
    paState: { paId: 'default', lastReadEventSeq: 0, focusPointers: [], updatedAt: 1000 },
    snapshotSeq: 1,
  };

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(PAPage, { boot: freshBoot })));
    });
    await vi.waitFor(() => {
      expect(host.textContent).toContain('载入 Hebi8 主对话失败：');
      expect(host.textContent).toContain('SQLITE_BUSY');
    }, { timeout: 2500 });
    expect(getTimeline).not.toHaveBeenCalled();
  } finally {
    await act(async () => root.unmount());
    client.clear();
    vi.restoreAllMocks();
  }
});

test('getTaskTimeline omits inlineRecentRaw for metadata callers and includes inlineRecentRaw=1 only when opted in', async () => {
  const fetchSpy = vi.fn(async () => ({
    ok: true,
    status: 200,
    json: async () => ({ attempts: [], events: [] }),
  }));
  vi.stubGlobal('fetch', fetchSpy);

  try {
    await api.getTaskTimeline('tsk-meta');
    expect(fetchSpy.mock.calls[0][0]).toBe('/api/tasks/tsk-meta/timeline?includeRaw=0');

    await api.getTaskTimeline('tsk-conv', { inlineRecentRaw: true });
    expect(fetchSpy.mock.calls[1][0]).toBe('/api/tasks/tsk-conv/timeline?includeRaw=0&inlineRecentRaw=1');

    const preview = createPreviewApi(Date.UTC(2026, 11, 15, 2, 48));
    const metaTl = await preview.getTaskTimeline('lunar');
    expect(metaTl.recentAttemptRaw).toBeUndefined();
    expect(metaTl.attemptRawComplete).toBeUndefined();

    const convTl = await preview.getTaskTimeline('lunar', { inlineRecentRaw: true });
    expect(convTl.recentAttemptRaw).toBeDefined();
    expect(convTl.attemptRawComplete).toBeDefined();
  } finally {
    vi.unstubAllGlobals();
  }
});

test('failed historical /raw fetch settles cleanly without infinite retry loop and retries only on explicit catchup signal', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const host = document.createElement('div');
  const root = createRoot(host);
  vi.spyOn(api, 'listAllTasks').mockResolvedValue([]);
  vi.spyOn(api, 'listApprovals').mockResolvedValue([]);

  const attempts = [1, 2, 3].map((no) => ({
    attemptId: `err-a${no}`,
    taskId: 'tsk-err',
    projectId: 'orbit',
    attemptNo: no,
    machineId: 'hub-node',
    adapter: 'agy',
    triggerKind: no === 1 ? 'initial' : 'followup',
    promptText: `ep-${no}`,
    state: 'succeeded',
    startedAt: no * 100,
    finishedAt: no * 100 + 50,
  }));

  let failA2 = true;
  const calls = [];
  vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (aid) => {
    calls.push(aid);
    if (aid === 'err-a2' && failA2) {
      throw new Error('transient 502');
    }
    return {
      events: [
        {
          seq: Number(aid.replace('err-a', '')) * 10,
          eventId: `${aid}-ev`,
          streamId: aid,
          taskId: 'tsk-err',
          attemptId: aid,
          projectId: 'orbit',
          actorKind: 'runner',
          actorId: 'hub-node',
          kind: 'acp.message_batch',
          visibility: 'raw_acp',
          payload: { text: `ok-${aid};` },
          createdAt: 100,
        },
      ],
    };
  });

  const tl = {
    snapshotSeq: 100,
    task: {
      taskId: 'tsk-err',
      projectId: 'orbit',
      title: 'Error Settle',
      goal: 'ep-1',
      requiredCapability: 'code',
      preferredAdapter: 'agy',
      state: 'done',
      openAnnotationCount: 0,
      deliveryCount: 0,
      queuedInputCount: 0,
      workerCount: 0,
      version: 1,
      readyVersion: 1,
      createdBy: 'human',
      createdAt: 100,
      updatedAt: 500,
    },
    attempts,
    deliveries: [],
    annotations: [],
    pendingInputs: [],
    approvals: [],
    sources: [],
    boardMembers: [],
    events: [],
  };

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-err', tl })));
    });
    await vi.waitFor(() => {
      expect(host.textContent).toContain('ok-err-a3;');
      expect(host.textContent).toContain('ok-err-a1;');
      expect(host.textContent).not.toContain('载入过程…');
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 40));
    });
    // err-a2 failed exactly ONCE (no infinite disable -> markNeedsCatchup retry loop!) and did not block err-a1.
    expect(calls.filter((x) => x === 'err-a2')).toHaveLength(1);

    // Explicit WS reconnect catchup signal retries err-a2 and recovers its prose.
    failA2 = false;
    await act(async () => {
      scheduleAttemptRawCatchup(client, 'err-a2', 120);
    });
    await vi.waitFor(() => expect(host.textContent).toContain('ok-err-a2;'));
    expect(calls.filter((x) => x === 'err-a2')).toHaveLength(2);
  } finally {
    await act(async () => root.unmount());
    client.clear();
    vi.restoreAllMocks();
  }
});

test('timeline seeding on an empty cache preserves pending watch_ack requiredSeq and in-flight raw responses', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const host = document.createElement('div');
  const root = createRoot(host);

  let resolveFirstRaw;
  const rawCalls = [];
  vi.spyOn(api, 'getAttemptRaw').mockImplementation((aid, afterSeq) => {
    rawCalls.push([aid, afterSeq]);
    if (rawCalls.length === 1) {
      return new Promise((r) => {
        resolveFirstRaw = r;
      });
    }
    return Promise.resolve({
      events: [{ seq: 2, eventId: 'ev-2', streamId: aid, attemptId: aid, actorKind: 'runner', actorId: 'hub-node', kind: 'acp.message_batch', visibility: 'raw_acp', payload: { text: 'second' }, createdAt: 20 }],
    });
  });

  function LiveProbe() {
    const r = useAttemptRaw('live-race', { live: true, enabled: true });
    return (r.data ?? []).map((e) => e.payload.text).join('+');
  }

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(LiveProbe)));
    });
    expect(rawCalls).toEqual([['live-race', 0]]);

    // watch_ack requires seq 2 while initial /raw is still in flight (cache is undefined),
    // followed by a slightly older timeline snapshot at snapshotSeq=1.
    await act(async () => {
      scheduleAttemptRawCatchup(client, 'live-race', 2);
      seedTimelineAttemptRaw(client, {
        snapshotSeq: 1,
        attempts: [{ attemptId: 'live-race', state: 'running' }],
        recentAttemptRaw: {
          'live-race': [{ seq: 1, eventId: 'ev-1', streamId: 'live-race', attemptId: 'live-race', actorKind: 'runner', actorId: 'hub-node', kind: 'acp.message_batch', visibility: 'raw_acp', payload: { text: 'first' }, createdAt: 10 }],
        },
        attemptRawComplete: { 'live-race': true },
      });
    });

    const sync = getAttemptRawSyncController(client);
    expect(sync.getState('live-race').requiredSeq).toBe(2);
    expect(sync.isCaughtUp('live-race')).toBe(false);

    await act(async () => {
      resolveFirstRaw({
        events: [
          { seq: 1, eventId: 'ev-1', streamId: 'live-race', attemptId: 'live-race', actorKind: 'runner', actorId: 'hub-node', kind: 'acp.message_batch', visibility: 'raw_acp', payload: { text: 'first' }, createdAt: 10 },
          { seq: 2, eventId: 'ev-2', streamId: 'live-race', attemptId: 'live-race', actorKind: 'runner', actorId: 'hub-node', kind: 'acp.message_batch', visibility: 'raw_acp', payload: { text: 'second' }, createdAt: 20 },
        ],
      });
    });

    await vi.waitFor(() => {
      expect(host.textContent).toBe('first+second');
      expect(sync.isCaughtUp('live-race')).toBe(true);
    });
  } finally {
    await act(async () => root.unmount());
    client.clear();
    attemptWatchRegistry.forget('live-race');
    vi.restoreAllMocks();
  }
});

test('superseded timeline refetches never mark newer >500-frame partial turns complete, metadata refetches omit inlineRecentRaw, and background WS streams do not rerender unrelated conversations', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const host = document.createElement('div');
  const root = createRoot(host);
  vi.spyOn(api, 'listAllTasks').mockResolvedValue([]);
  vi.spyOn(api, 'listApprovals').mockResolvedValue([]);

  const events500 = Array.from({ length: 500 }, (_, i) => ({
    seq: i + 1,
    eventId: `sup-e-${i + 1}`,
    streamId: 'sup-a1',
    taskId: 'tsk-sup',
    attemptId: 'sup-a1',
    projectId: 'orbit',
    actorKind: 'runner',
    actorId: 'hub-node',
    kind: 'acp.message_batch',
    visibility: 'raw_acp',
    payload: { text: i === 0 ? 'head ' : '' },
    createdAt: i + 1,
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
          { seq: 501, eventId: 'sup-e-501', streamId: 'sup-a1', taskId: 'tsk-sup', attemptId: 'sup-a1', projectId: 'orbit', actorKind: 'runner', actorId: 'hub-node', kind: 'acp.message_batch', visibility: 'raw_acp', payload: { text: 'mid ' }, createdAt: 501 },
          { seq: 502, eventId: 'sup-e-502', streamId: 'sup-a1', taskId: 'tsk-sup', attemptId: 'sup-a1', projectId: 'orbit', actorKind: 'runner', actorId: 'hub-node', kind: 'acp.message_batch', visibility: 'raw_acp', payload: { text: 'FINAL_PROSE_502' }, createdAt: 502 },
        ],
      };
    }
    return { events: [] };
  });

  const baseTask = {
    taskId: 'tsk-sup',
    projectId: 'orbit',
    title: 'Superseded Timeline',
    goal: 'g',
    requiredCapability: 'code',
    preferredAdapter: 'agy',
    state: 'done',
    openAnnotationCount: 0,
    deliveryCount: 0,
    queuedInputCount: 0,
    workerCount: 0,
    version: 1,
    readyVersion: 1,
    createdBy: 'human',
    createdAt: 100,
    updatedAt: 900,
  };

  // Pre-seed initial empty timeline data so mount launches refetch #0 ({ inlineRecentRaw: true })
  // and subsequent invalidateQueries cancels refetch #0 and launches concurrent refetch #1.
  client.setQueryData(['task-timeline', 'tsk-sup'], {
    snapshotSeq: 1,
    task: baseTask,
    attempts: [],
    deliveries: [],
    annotations: [],
    pendingInputs: [],
    approvals: [],
    sources: [],
    boardMembers: [],
    events: [],
  });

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

    const newerPayload = {
      snapshotSeq: 502,
      task: baseTask,
      attempts: [{ attemptId: 'sup-a1', taskId: 'tsk-sup', projectId: 'orbit', attemptNo: 1, machineId: 'hub-node', adapter: 'agy', triggerKind: 'initial', promptText: 'g', state: 'succeeded', startedAt: 100, finishedAt: 800 }],
      deliveries: [],
      annotations: [],
      pendingInputs: [],
      approvals: [],
      sources: [],
      boardMembers: [],
      events: [],
      recentAttemptRaw: { 'sup-a1': events500 },
      attemptRawComplete: { 'sup-a1': false },
    };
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
        { seq: 999, eventId: 'bg-1', streamId: 'unrelated-bg-attempt', attemptId: 'unrelated-bg-attempt', actorKind: 'runner', actorId: 'hub-node', kind: 'acp.message_batch', visibility: 'raw_acp', payload: { text: 'bg' }, createdAt: 999 },
      ]);
      sync.markNeedsCatchup('unrelated-bg-attempt', 1000);
    });
    expect(sync.isCaughtUp('sup-a1')).toBe(true);
    expect(host.textContent).toContain('FINAL_PROSE_502');
  } finally {
    await act(async () => root.unmount());
    client.clear();
    vi.restoreAllMocks();
  }
});

test('reconnect during final failed /raw retry reschedules new catchupGen without stalling older turns, and >500-frame continuation failure renders incomplete notice with working retry button across re-seed and remount', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: 1, retryDelay: 5 } } });
  const host = document.createElement('div');
  const root = createRoot(host);
  vi.spyOn(api, 'listAllTasks').mockResolvedValue([]);
  vi.spyOn(api, 'listApprovals').mockResolvedValue([]);

  const attempts = [1, 2, 3, 4].map((no) => ({
    attemptId: `rg-a${no}`,
    taskId: 'tsk-rg',
    projectId: 'orbit',
    attemptNo: no,
    machineId: 'hub-node',
    adapter: 'agy',
    triggerKind: no === 1 ? 'initial' : 'followup',
    promptText: `rgp-${no}`,
    state: 'succeeded',
    startedAt: no * 100,
    finishedAt: no * 100 + 50,
  }));

  const prefix500 = Array.from({ length: 500 }, (_, i) => ({
    seq: 4000 + i + 1,
    eventId: `rg4-${i + 1}`,
    streamId: 'rg-a4',
    taskId: 'tsk-rg',
    attemptId: 'rg-a4',
    projectId: 'orbit',
    actorKind: 'runner',
    actorId: 'hub-node',
    kind: 'acp.message_batch',
    visibility: 'raw_acp',
    payload: { text: i === 0 ? 'PREFIX_500 ' : '' },
    createdAt: 4000 + i + 1,
  }));

  const tl = {
    snapshotSeq: 5000,
    task: {
      taskId: 'tsk-rg',
      projectId: 'orbit',
      title: 'Retry Gen Race',
      goal: 'rgp-1',
      requiredCapability: 'code',
      preferredAdapter: 'agy',
      state: 'done',
      openAnnotationCount: 0,
      deliveryCount: 0,
      queuedInputCount: 0,
      workerCount: 0,
      version: 1,
      readyVersion: 1,
      createdBy: 'human',
      createdAt: 100,
      updatedAt: 900,
    },
    attempts,
    deliveries: [],
    annotations: [],
    pendingInputs: [],
    approvals: [],
    sources: [],
    boardMembers: [],
    events: [],
    recentAttemptRaw: { 'rg-a4': prefix500 },
    attemptRawComplete: { 'rg-a4': false },
  };

  seedTimelineAttemptRaw(client, tl);

  let allowA3Recovery = false;
  let allowA4Tail = false;
  const a3Gates = [];
  vi.spyOn(api, 'getAttemptRaw').mockImplementation((aid, afterSeq) => {
    if (aid === 'rg-a4' && afterSeq === 4500) {
      if (!allowA4Tail) return Promise.reject(new Error('tail 503'));
      return Promise.resolve({
        events: [{ seq: 4501, eventId: 'rg4-501', streamId: aid, taskId: 'tsk-rg', attemptId: aid, projectId: 'orbit', actorKind: 'runner', actorId: 'hub-node', kind: 'acp.message_batch', visibility: 'raw_acp', payload: { text: 'TAIL_501_OK;' }, createdAt: 4501 }],
      });
    }
    if (aid === 'rg-a3') {
      if (allowA3Recovery) {
        return Promise.resolve({
          events: [{ seq: 30, eventId: 'rg3-1', streamId: aid, taskId: 'tsk-rg', attemptId: aid, projectId: 'orbit', actorKind: 'runner', actorId: 'hub-node', kind: 'acp.message_batch', visibility: 'raw_acp', payload: { text: 'RECOVERED_A3;' }, createdAt: 30 }],
        });
      }
      const d = Promise.withResolvers();
      a3Gates.push(d);
      return d.promise;
    }
    return Promise.resolve({
      events: [{ seq: Number(aid.replace('rg-a', '')) * 10, eventId: `${aid}-1`, streamId: aid, taskId: 'tsk-rg', attemptId: aid, projectId: 'orbit', actorKind: 'runner', actorId: 'hub-node', kind: 'acp.message_batch', visibility: 'raw_acp', payload: { text: `OK_${aid};` }, createdAt: 10 }],
    });
  });

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-rg', tl })));
    });

    // Wait for rg-a3 initial attempt and rg-a4's retry failure
    await vi.waitFor(() => {
      expect(a3Gates.length).toBe(1);
      expect(host.textContent).toContain('PREFIX_500');
      expect(host.textContent).toContain('后续内容未完整载入：tail 503');
    });

    // Reject rg-a3 attempt #0 -> wait for retry #1 to start
    await act(async () => {
      a3Gates[0].reject(new Error('a3 fail 1'));
    });
    await vi.waitFor(() => expect(a3Gates.length).toBe(2));

    // Simulate WS reconnect catchup advancing catchupGen WHILE retry #1 is in flight, then reject retry #1!
    allowA3Recovery = true;
    await act(async () => {
      scheduleAttemptRawCatchup(client, 'rg-a3', 5100);
      a3Gates[1].reject(new Error('a3 fail 2'));
    });

    // rg-a3 must run a fresh pass for the new catchupGen (recovering RECOVERED_A3;), and older turns rg-a2 & rg-a1 must NOT stall!
    await vi.waitFor(() => {
      expect(host.textContent).toContain('RECOVERED_A3;');
      expect(host.textContent).toContain('OK_rg-a2;');
      expect(host.textContent).toContain('OK_rg-a1;');
    });

    // Re-seeding the timeline prefix AND unmounting/remounting MUST NOT clear rg-a4's failed continuation state!
    await act(async () => {
      seedTimelineAttemptRaw(client, { ...tl, snapshotSeq: 5050 });
      root.render(h(QueryClientProvider, { client }, null));
    });
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-rg', tl })));
    });
    expect(host.textContent).toContain('后续内容未完整载入：tail 503');

    // Click the inline "重试载入" button on rg-a4 to recover the missing >500-frame tail prose!
    allowA4Tail = true;
    const retryBtn = [...host.querySelectorAll('button')].find((b) => b.textContent.includes('重试载入'));
    expect(retryBtn).toBeDefined();
    await act(async () => {
      retryBtn.click();
    });
    await vi.waitFor(() => {
      expect(host.textContent).toContain('TAIL_501_OK;');
      expect(host.textContent).not.toContain('后续内容未完整载入');
    });
  } finally {
    await act(async () => root.unmount());
    client.clear();
    vi.restoreAllMocks();
  }
});

test('cold useTimeline reconciles WS attempt events arriving mid-flight and omits inlineRecentRaw when a new active turn starts', async () => {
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

  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const host = document.createElement('div');
  const root = createRoot(host);
  vi.spyOn(api, 'listAllTasks').mockResolvedValue([]);
  vi.spyOn(api, 'listApprovals').mockResolvedValue([]);

  const baseTask = {
    taskId: 'tsk-cold',
    projectId: 'orbit',
    title: 'Cold Race',
    goal: 'g0',
    requiredCapability: 'code',
    preferredAdapter: 'agy',
    state: 'done',
    openAnnotationCount: 0,
    deliveryCount: 0,
    queuedInputCount: 0,
    workerCount: 0,
    version: 1,
    readyVersion: 1,
    createdBy: 'human',
    createdAt: 100,
    updatedAt: 500,
  };

  const makeAttempt = (no, state = 'succeeded') => ({
    attemptId: `cold-a${no}`,
    taskId: 'tsk-cold',
    projectId: 'orbit',
    attemptNo: no,
    machineId: 'hub-node',
    adapter: 'agy',
    triggerKind: no === 1 ? 'initial' : 'followup',
    promptText: `cp-${no}`,
    state,
    startedAt: no * 100,
    finishedAt: state === 'succeeded' ? no * 100 + 50 : undefined,
  });

  const makeRaw = (no, seq) => ({
    seq,
    eventId: `ce-${no}`,
    streamId: `cold-a${no}`,
    taskId: 'tsk-cold',
    attemptId: `cold-a${no}`,
    projectId: 'orbit',
    actorKind: 'runner',
    actorId: 'hub-node',
    kind: 'acp.message_batch',
    visibility: 'raw_acp',
    payload: { text: `REPLY_COLD_${no};` },
    createdAt: seq,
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
      tlCalls[0].resolve({
        snapshotSeq: 1000,
        task: baseTask,
        attempts: [makeAttempt(1)],
        deliveries: [],
        annotations: [],
        pendingInputs: [],
        approvals: [],
        sources: [],
        boardMembers: [],
        events: [],
        recentAttemptRaw: { 'cold-a1': [makeRaw(1, 1000)] },
        attemptRawComplete: { 'cold-a1': true },
      });
    });

    // useTimeline MUST automatically schedule a catchup refetch (#1) with inlineRecentRaw=true!
    await vi.waitFor(() => expect(tlCalls).toHaveLength(2));
    expect(tlCalls[1].opts).toEqual({ inlineRecentRaw: true });

    await act(async () => {
      tlCalls[1].resolve({
        snapshotSeq: 1010,
        task: baseTask,
        attempts: [makeAttempt(1), makeAttempt(2)],
        deliveries: [],
        annotations: [],
        pendingInputs: [],
        approvals: [],
        sources: [],
        boardMembers: [],
        events: [],
        recentAttemptRaw: { 'cold-a1': [makeRaw(1, 1000)], 'cold-a2': [makeRaw(2, 1008)] },
        attemptRawComplete: { 'cold-a1': true, 'cold-a2': true },
      });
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
      tlCalls[2].resolve({
        snapshotSeq: 1020,
        task: { ...baseTask, state: 'running', activeAttemptId: 'cold-a3' },
        attempts: [makeAttempt(1), makeAttempt(2), makeAttempt(3, 'running')],
        deliveries: [],
        annotations: [],
        pendingInputs: [],
        approvals: [],
        sources: [],
        boardMembers: [],
        events: [],
      });
    });
    // Wait until cold-a3's initial /raw request is actually in flight (data still undefined), then send acp.usage:
    await vi.waitFor(() => expect(rawGates.has('cold-a3')).toBe(true));
    await act(async () => {
      sockets[0].frame({ type: 'event', event: { seq: 1025, taskId: 'tsk-cold', attemptId: 'cold-a3', projectId: 'orbit', kind: 'acp.usage', visibility: 'timeline', payload: {} } });
    });
    await vi.waitFor(() => expect(tlCalls).toHaveLength(4));
    expect(tlCalls[3].opts).toBeUndefined();
    await act(async () => {
      tlCalls[3].resolve({
        snapshotSeq: 1025,
        task: { ...baseTask, state: 'running', activeAttemptId: 'cold-a3' },
        attempts: [makeAttempt(1), makeAttempt(2), makeAttempt(3, 'running')],
        deliveries: [],
        annotations: [],
        pendingInputs: [],
        approvals: [],
        sources: [],
        boardMembers: [],
        events: [],
      });
      rawGates.get('cold-a3')?.resolve({ events: [makeRaw(3, 1022)] });
    });
    await vi.waitFor(() => expect(host.textContent).toContain('REPLY_COLD_3;'));
  } finally {
    await act(async () => root.unmount());
    client.clear();
    attemptWatchRegistry.forget('cold-a3');
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  }
});

test('shared QueryClient historical semaphore caps split parent+child views to <= 2 concurrent /raw requests while live turns bypass queueing and unmounted waiters are cancelled', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const host = document.createElement('div');
  const root = createRoot(host);
  vi.spyOn(api, 'listAllTasks').mockResolvedValue([]);
  vi.spyOn(api, 'listApprovals').mockResolvedValue([]);

  const buildTl = (prefix, liveTail = false) => {
    const attempts = Array.from({ length: 10 }, (_, idx) => {
      const no = idx + 1;
      const isLive = liveTail && no === 10;
      return {
        attemptId: `${prefix}-a${no}`,
        taskId: `tsk-${prefix}`,
        projectId: 'orbit',
        attemptNo: no,
        machineId: 'hub-node',
        adapter: 'agy',
        triggerKind: no === 1 ? 'initial' : 'followup',
        promptText: `${prefix}-p${no}`,
        state: isLive ? 'running' : 'succeeded',
        startedAt: no * 100,
        finishedAt: isLive ? undefined : no * 100 + 50,
      };
    });
    const recentAttemptRaw = {};
    const attemptRawComplete = {};
    for (let no = 5; no <= (liveTail ? 9 : 10); no++) {
      const aid = `${prefix}-a${no}`;
      recentAttemptRaw[aid] = [{ seq: no * 10, eventId: `${aid}-e`, streamId: aid, taskId: `tsk-${prefix}`, attemptId: aid, projectId: 'orbit', actorKind: 'runner', actorId: 'hub-node', kind: 'acp.message_batch', visibility: 'raw_acp', payload: { text: `${aid}-ok;` }, createdAt: 10 }];
      attemptRawComplete[aid] = true;
    }
    return {
      snapshotSeq: 900,
      task: {
        taskId: `tsk-${prefix}`,
        projectId: 'orbit',
        title: prefix,
        goal: 'g',
        requiredCapability: 'code',
        preferredAdapter: 'agy',
        state: liveTail ? 'running' : 'done',
        activeAttemptId: liveTail ? `${prefix}-a10` : undefined,
        openAnnotationCount: 0,
        deliveryCount: 0,
        queuedInputCount: 0,
        workerCount: 0,
        version: 1,
        readyVersion: 1,
        createdBy: 'human',
        createdAt: 100,
        updatedAt: 500,
      },
      attempts,
      deliveries: [],
      annotations: [],
      pendingInputs: [],
      approvals: [],
      sources: [],
      boardMembers: [],
      events: [],
      recentAttemptRaw,
      attemptRawComplete,
    };
  };

  const parentTl = buildTl('par', false);
  const childTl = buildTl('chi', true);
  const dropTl = buildTl('drp', false);
  seedTimelineAttemptRaw(client, parentTl);
  seedTimelineAttemptRaw(client, childTl);
  seedTimelineAttemptRaw(client, dropTl);

  let inFlightHistorical = 0;
  let maxInFlightHistorical = 0;
  const gates = [];
  const calledIds = [];
  let liveResolved = false;

  vi.spyOn(api, 'getAttemptRaw').mockImplementation((aid) => {
    calledIds.push(aid);
    if (aid === 'chi-a10') {
      liveResolved = true;
      return Promise.resolve({
        events: [{ seq: 910, eventId: 'chi-live', streamId: aid, taskId: 'tsk-chi', attemptId: aid, projectId: 'orbit', actorKind: 'runner', actorId: 'hub-node', kind: 'acp.message_batch', visibility: 'raw_acp', payload: { text: 'LIVE_BYPASS_OK;' }, createdAt: 910 }],
      });
    }
    inFlightHistorical++;
    if (inFlightHistorical > maxInFlightHistorical) maxInFlightHistorical = inFlightHistorical;
    const d = Promise.withResolvers();
    gates.push(() => {
      inFlightHistorical--;
      d.resolve({
        events: [{ seq: 1, eventId: `${aid}-e`, streamId: aid, taskId: 'tsk-par', attemptId: aid, projectId: 'orbit', actorKind: 'runner', actorId: 'hub-node', kind: 'acp.message_batch', visibility: 'raw_acp', payload: { text: `${aid}-ok;` }, createdAt: 1 }],
      });
    });
    return d.promise;
  });

  try {
    await act(async () => {
      root.render(
        h(
          QueryClientProvider,
          { client },
          h(SessionConversation, { key: 'par', taskId: 'tsk-par', tl: parentTl }),
          h(SessionConversation, { key: 'chi', taskId: 'tsk-chi', tl: childTl, inDrawer: true }),
          h(SessionConversation, { key: 'drp', taskId: 'tsk-drp', tl: dropTl, inDrawer: true }),
        ),
      );
    });

    // Live turn chi-a10 bypassed the historical semaphore immediately while historical concurrency stayed <= 2 across ALL conversations!
    await vi.waitFor(() => {
      expect(liveResolved).toBe(true);
      expect(host.textContent).toContain('LIVE_BYPASS_OK;');
      expect(inFlightHistorical).toBe(2);
    });
    expect(maxInFlightHistorical).toBeLessThanOrEqual(2);

    // Unmount tsk-drp while its historical turns (drp-a4, drp-a3) are waiting in the semaphore queue:
    // none of drp-a* should fire network /raw calls when slots free up!
    await act(async () => {
      root.render(
        h(
          QueryClientProvider,
          { client },
          h(SessionConversation, { key: 'par', taskId: 'tsk-par', tl: parentTl }),
          h(SessionConversation, { key: 'chi', taskId: 'tsk-chi', tl: childTl, inDrawer: true }),
        ),
      );
    });

    while (gates.length > 0) {
      const release = gates.shift();
      await act(async () => {
        release();
      });
      await act(async () => {
        await new Promise((r) => setTimeout(r, 0));
      });
      expect(maxInFlightHistorical).toBeLessThanOrEqual(2);
    }

    await vi.waitFor(() => {
      expect(host.textContent).toContain('par-a1-ok;');
      expect(host.textContent).toContain('chi-a1-ok;');
    });
    expect(calledIds.filter((id) => id.startsWith('drp-'))).toEqual([]);
    expect(maxInFlightHistorical).toBeLessThanOrEqual(2);
  } finally {
    await act(async () => root.unmount());
    client.clear();
    attemptWatchRegistry.forget('chi-a10');
    vi.restoreAllMocks();
  }
});

test('confirmed bootstrap snapshotSeq reconciles early placeholder-boot timelines and ignores uncached timeline trackers', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const host = document.createElement('div');
  const root = createRoot(host);

  // Uncached task IDs must not allocate or trigger any timeline query
  noteTaskTimelineRequiredSeq(client, 'uncached-ghost-task', 999);
  reconcileConfirmedBootTimelines(client, 999);
  expect(client.getQueryCache().find({ queryKey: ['task-timeline', 'uncached-ghost-task'] })).toBeUndefined();

  let seq = 40;
  const getTl = vi.spyOn(api, 'getTaskTimeline').mockImplementation(async (id) => ({
    snapshotSeq: seq,
    task: { taskId: id, projectId: 'orbit', title: id, goal: 'g', requiredCapability: 'code', preferredAdapter: 'agy', state: 'done', openAnnotationCount: 0, deliveryCount: 0, queuedInputCount: 0, workerCount: 0, version: 1, readyVersion: 1, createdBy: 'human', createdAt: 1, updatedAt: 2 },
    attempts: [],
    deliveries: [],
    annotations: [],
    pendingInputs: [],
    approvals: [],
    sources: [],
    boardMembers: [],
    events: [],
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
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  }
});
