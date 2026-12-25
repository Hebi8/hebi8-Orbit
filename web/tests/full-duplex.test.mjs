// @vitest-environment happy-dom
import { createElement, act } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { vi } from 'vitest';
import { RunningActionControls, resolveRunningFollowupMode, runningComposerPlaceholder } from '../src/session/RunningActionControls';
import { QueueBubbles } from '../src/session/QueueBubbles';
import { Segments } from '../src/session/Segments';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

test('RunningActionControls defaults to inject and falls back to queue when inject is disabled', async () => {
  expect(resolveRunningFollowupMode('inject', true)).toBe('inject');
  expect(resolveRunningFollowupMode('inject', false)).toBe('queue');
  expect(runningComposerPlaceholder('inject', true)).toContain('无损插话');
  expect(runningComposerPlaceholder('steer', true)).toContain('立即打断');

  const sent = [];
  let selected = 'inject';
  const host = document.createElement('div');
  document.body.appendChild(host);
  const root = createRoot(host);

  await act(async () => {
    root.render(
      createElement(RunningActionControls, {
        hasPayload: true,
        canInjectInTurn: true,
        selectedMode: selected,
        onSelectMode: (m) => { selected = m; },
        isStopping: false,
        cancelPending: false,
        sendPending: false,
        onCancel: () => {},
        onSend: (m) => sent.push(m),
      }),
    );
  });

  const mainBtn = host.querySelector('.running-send-main');
  expect(mainBtn.dataset.runningSendMode).toBe('inject');
  await act(async () => mainBtn.click());
  expect(sent).toEqual(['inject']);

  await act(async () => root.unmount());
  host.remove();
});

test('QueueBubbles shows pending inject state with one-click hard interrupt', async () => {
  const qc = new QueryClient();
  const host = document.createElement('div');
  document.body.appendChild(host);
  const root = createRoot(host);

  const items = [
    {
      inputId: 'inp_inj',
      taskId: 'tsk_1',
      projectId: 'proj_1',
      kind: 'followup',
      source: 'human',
      body: 'also verify edge cases',
      payload: { mode: 'inject' },
      position: 1,
      state: 'queued',
      createdAt: 1000,
      updatedAt: 1000,
    },
    {
      inputId: 'inp_q',
      taskId: 'tsk_1',
      projectId: 'proj_1',
      kind: 'followup',
      source: 'human',
      body: 'run benchmarks next turn',
      payload: { mode: 'queue' },
      position: 2,
      state: 'queued',
      createdAt: 2000,
      updatedAt: 2000,
    },
  ];

  await act(async () => {
    root.render(
      createElement(
        QueryClientProvider,
        { client: qc },
        createElement(QueueBubbles, {
          taskId: 'tsk_1',
          items,
          busy: true,
          editingId: null,
          onEdit: vi.fn(),
        }),
      ),
    );
  });

  const injectRow = host.querySelector('[data-pending-input-id="inp_inj"]');
  const queueRow = host.querySelector('[data-pending-input-id="inp_q"]');
  expect(injectRow.dataset.pendingMode).toBe('inject');
  expect(injectRow.textContent).toContain('待并入…');
  expect(injectRow.querySelector('.qa.interrupt-now')?.textContent).toContain('立即打断');
  expect(queueRow.dataset.pendingMode).toBe('queue');
  expect(queueRow.textContent).toContain('下一轮发出');

  await act(async () => root.unmount());
  host.remove();
});

test('Segments splits work blocks across injected human input and marks mid-turn bus_say spoken rail', async () => {
  const host = document.createElement('div');
  const root = createRoot(host);
  const segs = [
    { kind: 'work', key: 'w1', startedAt: 1000, endedAt: 1500, items: [{ kind: 'tool', key: 't1', step: { id: 't1', name: 'read', title: 'a.go', status: 'completed', verb: '读取', seq: 1 } }] },
    { kind: 'busReply', key: 'b1', eventId: 'ev_b1', seq: 2, createdAt: 1600, text: 'Checked a.go, updating now.' },
    { kind: 'input', key: 'in1', input: { inputId: 'inp_1', attemptId: 'att_1', seq: 3, createdAt: 1700, body: 'keep API backwards compatible', mechanism: 'agy_hook' } },
    { kind: 'work', key: 'w2', startedAt: 1800, endedAt: 2200, items: [{ kind: 'tool', key: 't2', step: { id: 't2', name: 'edit', title: 'b.go', status: 'completed', verb: '编辑', seq: 4 } }] },
    { kind: 'msg', key: 'm1', eventId: 'ev_m1', seq: 5, createdAt: 2300, text: 'All done.' },
  ];

  const qc = new QueryClient();
  await act(async () => {
    root.render(
      createElement(
        QueryClientProvider,
        { client: qc },
        createElement(Segments, { segs, taskId: 'tsk_1', live: false }),
      ),
    );
  });

  expect(host.querySelectorAll('.proc-summary')).toHaveLength(2);
  const injected = host.querySelector('[data-input-id="inp_1"]');
  expect(injected.dataset.injectedState).toBe('injected');
  expect(injected.dataset.injectMechanism).toBe('agy_hook');
  expect(injected.textContent).toContain('已并入');

  const spoken = host.querySelector('[data-event-id="ev_b1"]');
  expect(spoken.dataset.duplexRail).toBe('spoken');
  expect(spoken.textContent).toContain('Checked a.go, updating now.');
  expect(spoken.textContent).not.toContain('实时');
  expect(spoken.textContent).not.toContain('答复');

  await act(async () => root.unmount());
});
