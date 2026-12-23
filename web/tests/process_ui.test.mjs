// @vitest-environment happy-dom
import { createElement } from 'react';
import { act } from 'react';
import { createRoot } from 'react-dom/client';
import { ApprovalNotice } from '../src/components/ApprovalNotice';
import { Segments } from '../src/session/Segments';

test('failed tool has no red error callout when collapsed or expanded', async () => {
  const host = document.createElement('div');
  const root = createRoot(host);
  const work = { kind: 'work', key: 'w1', startedAt: 1000, endedAt: 2000, items: [{ kind: 'tool', key: 't1', step: { id: 't1', name: 'shell', title: 'Exit 1', status: 'failed', verb: '运行', seq: 1 } }] };
  await act(async () => root.render(createElement(Segments, { segs: [work] })));
  expect(host.textContent).toContain('1 步调用');
  expect(host.innerHTML).not.toMatch(/有步骤出错|出错|bad-t|proc-step fail/);
  await act(async () => host.querySelector('.proc-summary').click());
  expect(host.textContent).toContain('Exit 1');
  expect(host.innerHTML).not.toMatch(/有步骤出错|出错|bad-t|proc-step fail/);
  await act(async () => root.unmount());
});

test('resolved approval notice renders nothing', () => {
  const host = document.createElement('div');
  const root = createRoot(host);
  act(() => root.render(createElement(ApprovalNotice, { approval: { state: 'consumed_allowed' } })));
  expect(host.innerHTML).toBe('');
  act(() => root.unmount());
});

test('live header stays fixed on expand and individual thought can close after expand all', async () => {
  const host = document.createElement('div');
  const root = createRoot(host);
  const work = { kind: 'work', key: 'w1', startedAt: Date.now() - 3000, endedAt: Date.now(), items: [
    { kind: 'thought', key: 'th1', text: 'First thought' },
    { kind: 'thought', key: 'th2', text: 'Second thought' },
    { kind: 'tool', key: 'tc1', step: { id: 'tc1', name: 'read', title: 'example.txt', status: 'in_progress', verb: '读取', seq: 3 } },
  ] };
  await act(async () => root.render(createElement(Segments, { segs: [work], live: true })));
  expect(host.querySelector('.proc-heading').textContent).toContain('运行中 example.txt');
  expect(host.querySelector('.proc-preview').textContent).toBe('Second thought');
  await act(async () => host.querySelector('.proc-summary').click());
  expect(host.querySelector('.proc-heading').textContent).toContain('运行中 example.txt');
  expect(host.querySelector('.proc-preview')).toBeNull();
  await act(async () => host.querySelector('.proc-directory-head button').click());
  expect(host.querySelectorAll('.proc-thought-full')).toHaveLength(2);
  await act(async () => host.querySelectorAll('.proc-steps .proc-step-button')[0].click());
  expect(host.querySelectorAll('.proc-thought-full')).toHaveLength(1);
  await act(async () => root.unmount());
});

test('compact, commands_update, and rollover events invalidate task-timeline and stay outside raw_acp stream allowlist', async () => {
  const { collectInvalidations } = await import('../src/hooks/useRealtimeSync');
  const { isStreamableRawACPEvent } = await import('../src/lib/attemptStream');
  for (const kind of ['acp.compact_done', 'session.rollover', 'session_context_rollover']) {
    const event = { kind, visibility: 'timeline', attemptId: 'att-test', taskId: 'tsk-test', payload: { status: 'completed' } };
    expect(isStreamableRawACPEvent(event)).toBe(false);
    expect(collectInvalidations([event])).toContainEqual(['task-timeline', 'tsk-test']);
  }
  const cmdsEvent = { kind: 'acp.commands_update', visibility: 'timeline', attemptId: 'att-test', taskId: 'tsk-test', payload: {} };
  expect(collectInvalidations([cmdsEvent])).toContainEqual(['task-timeline', 'tsk-test']);
});

test('useRealtimeSync invalidates fleet-updates on updates.changed WS frame', async () => {
  const { QueryClient, QueryClientProvider } = await import('@tanstack/react-query');
  const { useRealtimeSync } = await import('../src/hooks/useRealtimeSync');
  const sockets = [];
  const origWS = globalThis.WebSocket;
  class FakeWS {
    static OPEN = 1;
    readyState = 1;
    constructor(url) {
      this.url = url;
      sockets.push(this);
    }
    send() {}
    close() {
      this.readyState = 3;
    }
  }
  globalThis.WebSocket = FakeWS;
  const qc = new QueryClient();
  const invalidated = [];
  const origInvalidate = qc.invalidateQueries.bind(qc);
  qc.invalidateQueries = (opts) => {
    invalidated.push(opts?.queryKey);
    return origInvalidate(opts);
  };
  function Harness() {
    useRealtimeSync(10);
    return null;
  }
  const host = document.createElement('div');
  const root = createRoot(host);
  try {
    await act(async () =>
      root.render(createElement(QueryClientProvider, { client: qc }, createElement(Harness))),
    );
    expect(sockets.length).toBe(1);
    await act(async () => {
      sockets[0].onmessage?.({ data: JSON.stringify({ type: 'updates.changed', updates: { hubVersion: 'v0.3.3' } }) });
    });
    expect(invalidated).toContainEqual(['fleet-updates']);
  } finally {
    await act(async () => root.unmount());
    globalThis.WebSocket = origWS;
  }
});

test('acknowledged in-turn text remains a user message on replay with no reaction controls', async () => {
  const host = document.createElement('div');
  const root = createRoot(host);
  const input = { inputId: 'i1', body: '保留草稿和 **原始批注**', createdAt: 1000 };
  const segs = [{ kind: 'input', key: 'input-i1', input }];
  await act(async () => root.render(createElement(Segments, { segs, taskId: 't1' })));
  expect(host.querySelector('[data-input-id="i1"] .ub').textContent).toBe(input.body);
  expect(host.textContent).toContain('本轮已接收');
  expect(host.querySelector('.react-host')).toBeNull();
  act(() => root.unmount());
});
