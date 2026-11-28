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
  ['主会话切走再切回', 'main', false, false],
  ['子会话抽屉切走后整页点入', 'child', false, false],
  ['Hebi8 后台完成后点入', 'pa', true, false],
  ['WS 断线重连后切回', 'reconnect', false, true],
])('%s', async (_description, id, finished, reconnect) => {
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
    await draw(id, finished || reconnect);
    sockets[0].onopen();
    sockets[0].frame({ type: 'replay_end' });
    await vi.waitFor(() => expect(client.getQueryData(['attempt-raw', id])).toHaveLength(1));
    await draw(undefined, false);
    const sync = getAttemptRawSyncController(client);
    expect(sync.isCaughtUp(id)).toBe(false);
    // Simulate an already fresh inactive cache to independently verify event/reconnect invalidation.
    sync.getState(id).caughtUp = true;
    records.push({ seq: 2, payload: { text: 'reply' } });
    if (finished) {
      sockets[0].frame({ type: 'event', event: { seq: 3, taskId: id, attemptId: id, kind: 'attempt.finished' } });
      expect(sync.isCaughtUp(id)).toBe(false);
      expect(attemptWatchRegistry.getIds()).not.toContain(id);
    }
    if (reconnect) {
      attemptWatchRegistry.forget(id); // dormant, outside the recent watch set
      sockets[0].onclose();
      await vi.waitFor(() => expect(sockets.length).toBe(2), { timeout: 2500 });
      sockets[1].onopen();
      sockets[1].frame({ type: 'replay_end', replayHeadSeq: 3 });
      expect(sync.isCaughtUp(id)).toBe(false);
    }
    expect(load).toHaveBeenCalledTimes(1);
    await draw(id, false);
    await vi.waitFor(() => expect(host.textContent).toBe('first reply'));
    expect(load.mock.calls.map((args) => args[1])).toEqual([0, 1]);
    expect(timeline).toHaveBeenCalledTimes(2);
  } finally {
    await act(async () => root.unmount());
    client.clear();
    attemptWatchRegistry.forget(id);
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  }
});
