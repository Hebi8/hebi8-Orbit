// @vitest-environment happy-dom
import { createElement, act } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { vi } from 'vitest';
import { api } from '../src/lib/api';
import { composerDrafts } from '../src/lib/drafts';
import { Composer } from '../src/session/Composer';
import { RunningActionControls, resolveRunningFollowupMode, runningComposerPlaceholder } from '../src/session/RunningActionControls';
import { QueueBubbles } from '../src/session/QueueBubbles';
import { Segments } from '../src/session/Segments';
import { SessionConversation } from '../src/session/SessionConversation';
import { useWorkbenchStore } from '../src/store/useWorkbenchStore';
import { makeChild, makeTask } from './support/sessionFixtures.ts';
import { streamAttempt, streamMessage, streamTimeline } from './support/attemptStream.mjs';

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
  expect(injectRow.dataset.pendingStatus).toBe('待并入…');
  expect(injectRow.querySelector('[data-read-receipt="sent"]')?.getAttribute('title')).toBe('待并入…');
  expect(injectRow.querySelector('.qb-float-acts .qa.interrupt-now')?.textContent).toContain('立即打断');
  expect(queueRow.dataset.pendingMode).toBe('queue');
  expect(queueRow.dataset.pendingStatus).toBe('下一轮发出');
  expect(queueRow.querySelector('[data-read-receipt="sent"]')?.getAttribute('title')).toBe('下一轮发出');
  expect(queueRow.querySelector('.qb-foot')).toBeNull();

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
  expect(injected.textContent).not.toContain('已并入');
  expect(injected.querySelector('[data-read-receipt="read"]')).not.toBeNull();

  const spoken = host.querySelector('[data-event-id="ev_b1"]');
  expect(spoken.dataset.duplexRail).toBe('spoken');
  expect(spoken.textContent).toContain('Checked a.go, updating now.');
  expect(spoken.textContent).not.toContain('实时');
  expect(spoken.textContent).not.toContain('答复');

  await act(async () => root.unmount());
});

test('busy isPA Composer uses direct C2C send and quiet stop while non-PA preserves RunningActionControls and ProcessGroup', async () => {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const boot = {
    projects: [
      { projectId: '_pa', displayName: 'Hebi8', repoIdentity: '_pa', defaultBranch: 'master', mirrorBarePath: '', defaultCapability: 'primary-dev', defaultAdapter: 'agy', ideScheme: 'cursor', anchors: {}, activeTaskCount: 0, blockedTaskCount: 0, archived: false, updatedAt: 1000 },
      { projectId: 'orbit', displayName: 'hebi8-orbit', repoIdentity: 'github.com/example/orbit', defaultBranch: 'master', mirrorBarePath: '', defaultCapability: 'primary-dev', defaultAdapter: 'agy', ideScheme: 'cursor', anchors: {}, activeTaskCount: 1, blockedTaskCount: 0, archived: false, updatedAt: 1000 },
    ],
    machines: [
      { machineId: 'hub-node', displayName: 'hub-node', transportMode: 'local_ws', status: 'online', capabilities: ['primary-dev'], adapters: ['agy'], agents: [{ adapter: 'agy', state: 'ready', enabled: true, defaultModel: 'gemini-test' }], resources: {}, updatedAt: 1000 },
    ],
    openInboxItems: [],
    activeTasks: [],
    paThreads: [],
    paState: { paId: 'default', lastReadEventSeq: 0, focusPointers: [], updatedAt: 1000 },
    snapshotSeq: 100,
  };
  const paBusy = makeTask({ taskId: 'tsk-pa-busy', projectId: '_pa', title: 'Hebi8', state: 'running', activeAttemptId: 'att-pa-live' });
  const regBusy = makeTask({ taskId: 'tsk-regular-busy', projectId: 'orbit', title: 'Regular ADE Task', state: 'running', activeAttemptId: 'att-reg-live' });
  const setTextareaValue = (el, value) => {
    Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set.call(el, value);
    el.dispatchEvent(new Event('input', { bubbles: true }));
  };

  vi.spyOn(api, 'listAllTasks').mockResolvedValue([]);
  const followupSpy = vi.spyOn(api, 'followup').mockImplementation(async (taskId, body) => ({
    task: taskId === paBusy.taskId ? paBusy : regBusy,
    pendingInput: {
      inputId: 'inp_sent_1', taskId, projectId: taskId === paBusy.taskId ? '_pa' : 'orbit',
      kind: 'followup', source: 'human', body: body.message, payload: { mode: body.mode },
      position: 1, state: 'queued', createdAt: 1000, updatedAt: 1000,
    },
  }));
  const cancelSpy = vi.spyOn(api, 'cancelTask').mockResolvedValue({ immediateState: 'cancelled' });

  const host = document.createElement('div');
  document.body.appendChild(host);
  const root = createRoot(host);
  try {
    await act(async () => root.render(createElement(QueryClientProvider, { client: qc }, createElement(Composer, { task: paBusy, members: [], editing: null, onEditDone: () => {}, machines: boot.machines, projects: boot.projects }))));
    const ta = host.querySelector('textarea');
    expect(ta.getAttribute('placeholder')).toBe('发消息给 Hebi8…');
    expect(host.querySelector('.running-send-group')).toBeNull();

    await act(async () => host.querySelector('.send-icon-btn.is-stop').click());
    expect(cancelSpy).toHaveBeenCalledExactlyOnceWith('tsk-pa-busy', 'stopped from composer');
    useWorkbenchStore.setState({ toast: null });

    await act(async () => setTextareaValue(ta, '顺便帮我看一下 PR 评论'));
    expect(host.querySelector('.send-icon-btn.is-stop')).toBeNull();
    expect(host.querySelector('.running-send-group')).toBeNull();
    await act(async () => ta.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })));
    expect(followupSpy).toHaveBeenCalledWith('tsk-pa-busy', expect.objectContaining({ message: '顺便帮我看一下 PR 评论', mode: 'inject' }));
    expect(useWorkbenchStore.getState().toast).toBeNull();

    await act(async () => composerDrafts.set('tsk-pa-busy', { text: '带引用的追问', refIds: ['tsk-other'], attachments: [] }));
    await act(async () => ta.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })));
    expect(followupSpy).toHaveBeenLastCalledWith('tsk-pa-busy', expect.objectContaining({ message: '带引用的追问', mode: 'queue' }));
    expect(useWorkbenchStore.getState().toast).toBeNull();

    // Non-PA busy Composer preserves RunningActionControls dropdown and queue toast.
    await act(async () => root.render(createElement(QueryClientProvider, { client: qc }, createElement(Composer, { task: regBusy, members: [], editing: null, onEditDone: () => {}, machines: boot.machines, projects: boot.projects }))));
    const regTa = host.querySelector('textarea');
    expect(regTa.getAttribute('placeholder')).toContain('无损插话');
    await act(async () => setTextareaValue(regTa, 'Check edge case'));
    expect(host.querySelector('.running-send-group')).not.toBeNull();
    expect(host.querySelector('.running-mode-toggle')).not.toBeNull();
    await act(async () => composerDrafts.set('tsk-regular-busy', { text: 'Queue check', refIds: ['tsk-other'], attachments: [] }));
    await act(async () => regTa.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })));
    expect(useWorkbenchStore.getState().toast?.text).toBe('已留到下轮，本轮结束后发出');

    // Non-PA conversation keeps ProcessGroup, Response card, and OutboundCommTrack.
    const regTl = streamTimeline({
      task: makeTask({ taskId: 'tsk-reg', projectId: 'orbit', title: 'Regular Session', state: 'in_review' }),
      children: [makeChild({ taskId: 'tsk-reg-child', parentTaskId: 'tsk-reg', delegatedByAttemptId: 'reg-att-1', projectId: 'orbit', title: 'Regular Worker', state: 'running', createdAt: 1200 })],
      attempts: [streamAttempt({ attemptId: 'reg-att-1', taskId: 'tsk-reg', projectId: 'orbit', attemptNo: 1, promptText: 'Build feature', state: 'succeeded', startedAt: 1000, finishedAt: 2000 })],
      recentAttemptRaw: {
        'reg-att-1': [
          { seq: 1, eventId: 'ev-r-tc', streamId: 'reg-att-1', taskId: 'tsk-reg', attemptId: 'reg-att-1', projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.tool_call', visibility: 'raw_acp', payload: { toolCallId: 'tc_r1', name: 'read', title: 'index.ts', status: 'completed' }, createdAt: 1100 },
          streamMessage({ seq: 2, eventId: 'ev-r-ans', taskId: 'tsk-reg', attemptId: 'reg-att-1', projectId: 'orbit', payload: { text: 'Implemented feature cleanly.', phase: 'final_answer' }, createdAt: 1900 }),
        ],
      },
      attemptRawComplete: { 'reg-att-1': true },
    });
    qc.setQueryData(['task-goals', 'tsk-reg'], { goalTrail: [] });
    qc.setQueryData(['attempt-raw', 'reg-att-1'], regTl.recentAttemptRaw['reg-att-1']);
    await act(async () => root.render(createElement(QueryClientProvider, { client: qc }, createElement(SessionConversation, { taskId: 'tsk-reg', tl: regTl, boot, displayOnly: true }))));
    expect(host.querySelectorAll('.proc-summary')).toHaveLength(1);
    expect(host.querySelectorAll('.turn-response-card.turn-answer')).toHaveLength(1);
    expect(host.querySelectorAll('.comm-track.is-out')).toHaveLength(1);
    expect(host.querySelector('.pa-run-btn')).toBeNull();
  } finally {
    vi.restoreAllMocks();
    localStorage.clear();
    useWorkbenchStore.setState({ toast: null, stoppingTaskIds: {}, stoppingAttemptByTask: {}, previewPhase: null });
    composerDrafts.clear('tsk-pa-busy');
    composerDrafts.clear('tsk-regular-busy');
    await act(async () => root.unmount());
    qc.clear();
    host.remove();
  }
});
