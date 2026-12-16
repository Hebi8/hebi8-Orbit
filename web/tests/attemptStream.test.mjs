// @vitest-environment happy-dom
import { createElement as h, act } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { api } from '../src/lib/api';
import { useAttemptRaw, useTimeline, useHebi8Main, getAttemptRawSyncController } from '../src/hooks/queries';
import { useRealtimeSync } from '../src/hooks/useRealtimeSync';
import { attemptWatchRegistry, createAttemptWatchRegistry } from '../src/lib/attemptStream';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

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
