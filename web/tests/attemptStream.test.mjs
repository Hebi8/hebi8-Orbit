// @vitest-environment happy-dom
import { createElement as h, act } from 'react';
import { QueryClientProvider } from '@tanstack/react-query';
import { api } from '../src/lib/api';
import {
  useAttemptRaw, useTimeline, useHebi8Main, getAttemptRawSyncController,
  scheduleAttemptRawCatchup, seedTimelineAttemptRaw,
} from '../src/hooks/queries';
import { useRealtimeSync } from '../src/hooks/useRealtimeSync';
import { attemptWatchRegistry, createAttemptWatchRegistry } from '../src/lib/attemptStream';
import { createPreviewApi } from '../src/preview/api';
import { streamView, streamMessage } from './support/attemptStream.mjs';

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
  const { client, host, root } = streamView({ staleTime: 60_000 });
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
    expect(timeline).toHaveBeenCalledTimes(finished || reconnect ? 2 : 1);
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
    vi.unstubAllGlobals();
    vi.useRealTimers();
  }
});

test('inline turns fetch only the missing page after 500 raw events', async () => {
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
  const { client, host, root } = streamView({ staleTime: 60_000 });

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

  const partialPage1 = Array.from({ length: 500 }, (_, idx) => streamMessage({
    seq: idx + 1, eventId: `ev-p-${idx + 1}`, attemptId: 'att-partial',
    payload: { text: `p${idx + 1}` },
  }));

  const loadRaw = vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (aid, afterSeq) => {
    if (aid === 'att-partial' && afterSeq === 500) {
      return {
        events: [
          streamMessage({ seq: 501, eventId: 'ev-p-501', attemptId: 'att-partial', payload: { text: 'p501' } }),
        ],
      };
    }
    if (aid === 'att-live' && afterSeq === 600) {
      return {
        events: [
          streamMessage({ seq: 602, eventId: 'ev-live-602', attemptId: 'att-live', payload: { text: '+gap' } }),
        ],
      };
    }
    return { events: [] };
  });

  vi.spyOn(api, 'getTaskTimeline').mockResolvedValue({
    snapshotSeq: 600,
    attempts: [],
    recentAttemptRaw: {
      'att-done': [streamMessage({
        seq: 550, eventId: 'e1', attemptId: 'att-done', payload: { text: 'done-prose' }, createdAt: 1,
      })],
      'att-live': [streamMessage({
        seq: 580, eventId: 'e2', attemptId: 'att-live', payload: { text: 'live-start' }, createdAt: 2,
      })],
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
    vi.unstubAllGlobals();
  }
});

test('timeline metadata omits raw events unless the caller opts in', async () => {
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

test('initial timeline data preserves the watch cursor and in-flight response', async () => {
  const { client, host, root } = streamView();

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
      events: [streamMessage({ seq: 2, eventId: 'ev-2', attemptId: aid, payload: { text: 'second' }, createdAt: 20 })],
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
          'live-race': [streamMessage({
            seq: 1, eventId: 'ev-1', attemptId: 'live-race', payload: { text: 'first' }, createdAt: 10,
          })],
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
          streamMessage({
            seq: 1, eventId: 'ev-1', attemptId: 'live-race', payload: { text: 'first' }, createdAt: 10,
          }),
          streamMessage({
            seq: 2, eventId: 'ev-2', attemptId: 'live-race', payload: { text: 'second' }, createdAt: 20,
          }),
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
  }
});
