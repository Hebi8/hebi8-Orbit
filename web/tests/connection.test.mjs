// @vitest-environment happy-dom
import { act, createElement as h } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { api } from '../src/lib/api';
import { MachinesPopover } from '../src/components/MachinesPopover';
import { useHubLatency } from '../src/hooks/useHubLatency';
import { useRealtimeSync } from '../src/hooks/useRealtimeSync';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;
let root, host, qc, sockets, hidden;

class Socket {
  static OPEN = 1;
  readyState = 0;
  messages = [];
  constructor(url) { this.url = url; sockets.push(this); }
  open() { this.readyState = 1; this.onopen(); }
  send(raw) { this.messages.push(JSON.parse(raw)); }
  close() { this.readyState = 2; }
  frame(data) { this.onmessage({ data: JSON.stringify(data) }); }
}

function Connection({ seq }) {
  useRealtimeSync(seq);
  return null;
}

function Latency() {
  useHubLatency(true);
  return h(MachinesPopover, { machines: [], defaultWorkspaceName: 'Workspace' });
}

const tick = (ms) => act(async () => vi.advanceTimersByTimeAsync(ms));
const render = (view) => act(async () => root.render(h(QueryClientProvider, { client: qc }, view)));

beforeEach(() => {
  vi.useFakeTimers();
  vi.spyOn(api, 'listMachines').mockResolvedValue([]);
  hidden = vi.spyOn(document, 'hidden', 'get').mockReturnValue(false);
  vi.spyOn(navigator, 'onLine', 'get').mockReturnValue(true);
  store.setState({ wsStatus: 'live', lastSeq: 0, hubLatency: undefined, wsReconnectSeq: 0 });
  sockets = [];
  vi.stubGlobal('WebSocket', Socket);
  qc = new QueryClient();
  host = document.createElement('div');
  document.body.appendChild(host);
  root = createRoot(host);
});

afterEach(async () => {
  await act(async () => root.unmount());
  qc.clear();
  host.remove();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

test('watchdog counts every frame, probes after 30 seconds and resumes from the last applied sequence', async () => {
  await render(h(Connection, { seq: 7 }));
  const first = sockets[0];
  first.open();
  for (const frame of [
    { type: 'replay', events: [] }, { type: 'replay_end', replayHeadSeq: 8 },
    { type: 'event', event: { seq: 9, kind: 'task.updated' } },
    { type: 'watch_ack', attemptIds: [] }, { type: 'ping' },
  ]) {
    await tick(29_999);
    expect(first.messages).toEqual([]);
    first.frame(frame);
  }
  await tick(30_000);
  expect(first.messages).toEqual([{ type: 'ping' }]);
  await tick(9_999);
  first.frame({ type: 'pong' });
  await tick(30_000);
  expect(first.messages).toHaveLength(2);
  expect(sockets).toHaveLength(1);
  await tick(10_000);
  expect(first.readyState).toBe(2);
  expect(sockets).toHaveLength(2);
  expect(sockets[1].url).toContain('sinceSeq=9');
  first.onclose();
  first.frame({ type: 'event', event: { seq: 99, kind: 'task.updated' } });
  sockets[1].open();
  sockets[1].frame({ type: 'replay_end', replayHeadSeq: 12 });
  expect(store.getState().lastSeq).toBe(12);
  expect(store.getState().wsReconnectSeq).toBe(1);
  await tick(10_000);
  expect(sockets).toHaveLength(2);
});

test.each(['online', 'visibilitychange'])('%s interrupts backoff and immediately sends a wake ping with a 2 second deadline', async (event) => {
  const wake = () => (event === 'online' ? window : document).dispatchEvent(new Event(event));
  await render(h(Connection, { seq: 3 }));
  sockets[0].open();
  sockets[0].onclose();
  if (event === 'visibilitychange') {
    hidden.mockReturnValue(true);
    wake();
    expect(sockets).toHaveLength(1);
    hidden.mockReturnValue(false);
  }
  wake();
  expect(sockets).toHaveLength(2);
  const next = sockets[1];
  next.open();
  wake();
  expect(next.messages).toEqual([{ type: 'ping' }]);
  expect(store.getState().wsWakeVerifying).toBe(true);
  wake();
  expect(next.messages).toEqual([{ type: 'ping' }]);
  await tick(1_999);
  expect(sockets).toHaveLength(2);
  await tick(1);
  expect(sockets).toHaveLength(3);
  expect(store.getState().wsWakeVerifying).toBe(false);
  expect(sockets[2].url).toContain('sinceSeq=3');
  await render(h(Connection, { seq: undefined }));
  wake();
  await tick(60_000);
  expect(sockets).toHaveLength(3);
});

function simulateProbes(...results) {
  const get = vi.fn(() => {
    const sample = results.shift();
    if (sample === null) return Promise.reject(new TypeError('unreachable'));
    return new Promise((resolve) => setTimeout(() => resolve({ ok: true }), sample));
  });
  vi.stubGlobal('fetch', get);
  return get;
}

test('the workspace uses median RTT and confirms isolated slow or failed probes over a live socket', async () => {
  const http = simulateProbes(200, 400, 210, 950, 230, null, null, 800, 901, 905);
  await render(h(Latency));
  await tick(200);
  expect(store.getState().hubLatency).toBe(200);
  expect(host.querySelector('.ws-dot.good')).not.toBeNull();
  await tick(15_200);
  expect(store.getState().hubLatency).toBe(300);
  await tick(14_810);
  expect(store.getState().hubLatency).toBe(210);
  await tick(16_139);
  expect(http).toHaveBeenCalledTimes(4);
  expect(store.getState().hubLatency).toBe(210);
  await tick(231);
  expect(store.getState().hubLatency).toBe(230);
  await tick(13_420);
  expect(store.getState().hubLatency).toBe(230);
  await tick(400);
  expect(store.getState().hubLatency).toBeNull();
  expect(host.querySelector('.ws-dot.off')).not.toBeNull();
  await tick(15_400);
  expect(store.getState().hubLatency).toBe(800);
  expect(host.querySelector('.ws-dot.good')).not.toBeNull();
  await tick(16_406);
  expect(store.getState().hubLatency).toBe(905);
  expect(host.querySelector('.ws-dot.mid')).not.toBeNull();
});

test('unhealthy links bypass confirmation and going offline cancels pending work', async () => {
  const http = simulateProbes(180, 900, 220, null, 300);
  await render(h(Latency));
  await tick(180);
  store.setState({ wsStatus: 'reconnecting' });
  await tick(15_720);
  expect(store.getState().hubLatency).toBe(900);
  store.setState({ wsStatus: 'live' });
  await tick(14_320);
  expect(store.getState().hubLatency).toBe(220);
  await tick(14_780);
  await act(async () => window.dispatchEvent(new Event('offline')));
  await tick(1_000);
  expect(http).toHaveBeenCalledTimes(4);
  expect(store.getState().hubLatency).toBeNull();
  await act(async () => window.dispatchEvent(new Event('online')));
  await act(async () => window.dispatchEvent(new Event('offline')));
  await tick(300);
  expect(store.getState().hubLatency).toBeNull();
});
