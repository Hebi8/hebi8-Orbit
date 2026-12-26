// @vitest-environment happy-dom
import { createElement, act } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient } from '@tanstack/react-query';
import { ApprovalNotice } from '../src/components/ApprovalNotice';
import { hhmm } from '../src/lib/format';
import { buildSegments } from '../src/lib/segments';
import { readTimeline, saveTimeline, setStoredClientToken } from '../src/lib/viewCache';
import { Segments } from '../src/session/Segments';
import { makeTask } from './support/sessionFixtures.ts';
import { streamAttempt, streamMessage, streamTimeline } from './support/attemptStream.mjs';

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
  expect(host.textContent).toContain('已并入');
  expect(host.querySelector('.react-host')).toBeNull();
  act(() => root.unmount());
});

test('bus_say editOf updates bubble in place with edited label and survives viewCache snapshot round-trip', async () => {
  const createdAt = Date.UTC(2026, 11, 26, 10, 15);
  const editedAt = Date.UTC(2026, 11, 26, 10, 19);
  const rawEvents = [
    streamMessage({ seq: 1, eventId: 'evt_say_1', taskId: 'tsk-pa', attemptId: 'att_1', projectId: '_pa', payload: { source: 'bus_say', text: '先记一下，稍后补全' }, createdAt }),
    { seq: 2, eventId: 'evt_tc_1', streamId: 'att_1', taskId: 'tsk-pa', attemptId: 'att_1', projectId: '_pa', actorKind: 'agent', actorId: 'agy', kind: 'acp.tool_call', visibility: 'raw_acp', payload: { toolCallId: 'tc_1', name: 'read', title: 'notes.md', status: 'completed' }, createdAt: createdAt + 1000 },
    streamMessage({ seq: 3, eventId: 'evt_say_1_rev', taskId: 'tsk-pa', attemptId: 'att_1', projectId: '_pa', payload: { source: 'bus_say', editOf: 'evt_say_1', phase: 'final_answer', replyTo: 'inp_1', text: '已核对完成，全部通过。' }, createdAt: editedAt }),
  ];

  setStoredClientToken('client-test');
  const qc = new QueryClient();
  const tl = streamTimeline({
    task: makeTask({ taskId: 'tsk-pa', projectId: '_pa', title: 'Hebi8' }),
    attempts: [streamAttempt({ attemptId: 'att_1', taskId: 'tsk-pa', projectId: '_pa', attemptNo: 1, state: 'succeeded' })],
  });
  qc.setQueryData(['attempt-raw', 'att_1'], rawEvents);
  saveTimeline(tl, qc);
  const restored = readTimeline('tsk-pa');
  expect(restored?.events.map((e) => e.kind)).toEqual(['acp.message_batch', 'acp.message_batch']);
  expect(restored?.events[1].payload).toMatchObject({ source: 'bus_say', editOf: 'evt_say_1', phase: 'final_answer', replyTo: 'inp_1' });

  const segs = buildSegments(restored.events);
  const host = document.createElement('div');
  const root = createRoot(host);
  try {
    await act(async () => root.render(createElement(Segments, { segs, isPA: true, taskId: 'tsk-pa' })));
    const bubbles = host.querySelectorAll('.say-msg.bus-reply-seg');
    expect(bubbles).toHaveLength(1);
    expect(bubbles[0].getAttribute('data-event-id')).toBe('evt_say_1');
    expect(bubbles[0].querySelector('.say-msg-body')?.textContent).toContain('已核对完成，全部通过。');
    expect(bubbles[0].querySelector('.say-msg-body')?.textContent).not.toContain('先记一下');
    const timeEl = bubbles[0].querySelector('.say-msg-time');
    expect(timeEl?.textContent).toBe(`${hhmm(createdAt)} · 已编辑`);
    expect(timeEl?.getAttribute('title')).toContain(hhmm(editedAt));
    expect(host.querySelector('.proc-summary')).toBeNull();
  } finally {
    await act(async () => root.unmount());
    qc.clear();
    localStorage.clear();
  }
});

test('non-PA ProcessGroup preserves expanded thought and read-group state across collapse and reopen without rendering collapsed steps DOM', async () => {
  const host = document.createElement('div');
  const root = createRoot(host);
  const work = {
    kind: 'work',
    key: 'w-persist',
    startedAt: 1000,
    endedAt: 4000,
    items: [
      { kind: 'thought', key: 'th-1', text: 'Investigate module boundaries and state lifecycle.' },
      { kind: 'tool', key: 'tc-r1', step: { id: 'tc-r1', name: 'read', title: 'src/a.ts', status: 'completed', verb: '读取', seq: 2 } },
      { kind: 'tool', key: 'tc-r2', step: { id: 'tc-r2', name: 'read', title: 'src/b.ts', status: 'completed', verb: '读取', seq: 3 } },
    ],
  };

  try {
    await act(async () => root.render(createElement(Segments, { segs: [work], isPA: false })));
    // Collapsed by default: zero .proc-steps and zero .proc-body DOM.
    expect(host.querySelector('.proc-steps')).toBeNull();
    expect(host.querySelector('.proc-body')).toBeNull();

    // Open outer ProcessGroup, expand both thought and read-group.
    await act(async () => host.querySelector('.proc-summary').click());
    expect(host.querySelector('.proc-steps')).not.toBeNull();

    const stepButtons = host.querySelectorAll('.proc-steps .proc-step-button');
    expect(stepButtons).toHaveLength(2);
    await act(async () => stepButtons[0].click());
    await act(async () => stepButtons[1].click());
    expect(host.querySelector('.proc-thought-full')?.textContent).toBe('Investigate module boundaries and state lifecycle.');
    expect(host.querySelectorAll('.proc-read-files li')).toHaveLength(2);

    // Collapse outer ProcessGroup: zero .proc-steps DOM while collapsed.
    await act(async () => host.querySelector('.proc-summary').click());
    expect(host.querySelector('.proc-steps')).toBeNull();
    expect(host.querySelector('.proc-body')).toBeNull();

    // Re-open outer ProcessGroup: both thought and read-group stay expanded.
    await act(async () => host.querySelector('.proc-summary').click());
    expect(host.querySelector('.proc-thought-full')?.textContent).toBe('Investigate module boundaries and state lifecycle.');
    expect(host.querySelectorAll('.proc-read-files li')).toHaveLength(2);
    const reopenedButtons = host.querySelectorAll('.proc-steps .proc-step-button');
    expect(reopenedButtons[0].getAttribute('aria-expanded')).toBe('true');
    expect(reopenedButtons[1].getAttribute('aria-expanded')).toBe('true');
  } finally {
    await act(async () => root.unmount());
  }
});
