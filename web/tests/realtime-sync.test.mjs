// @vitest-environment happy-dom
import { act, createElement as h } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { collectInvalidations, useRealtimeSync } from '../src/hooks/useRealtimeSync';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

const childUpdate = (state, openApprovalCount = 0) => ({
  kind: 'task.child_updated', taskId: 'parent', projectId: 'orbit',
  payload: { childTaskId: 'child', state, currentStep: 'Read project', openApprovalCount },
});

test('intermediate child steps only refresh the parent projections', () => {
  const keys = collectInvalidations([childUpdate('running'), childUpdate('running')]);
  expect(keys).toEqual([['task-timeline', 'parent'], ['task-children', 'parent']]);
});

test.each([
  childUpdate('waiting_approval'), childUpdate('waiting_resource'), childUpdate('running', 1),
  childUpdate('failed'), childUpdate('done'), childUpdate('in_review'), childUpdate('cancelled'),
  { ...childUpdate('running'), kind: 'task.child_spawned' },
])('refreshes global views for $kind $payload.state $payload.openApprovalCount', (event) => {
  const keys = collectInvalidations([event]);
  for (const prefix of ['bootstrap', 'hebi8-main', 'all-tasks', 'project-tasks']) {
    expect(keys).toContainEqual([prefix]);
  }
  expect(keys).toContainEqual(['task-timeline', 'child']);
});

let root, qc, socket, invalidate, seq;
function Sync() {
  useRealtimeSync(0);
  return null;
}
const send = (msg) => socket.onmessage({ data: JSON.stringify(msg) });
const emit = (kind, payload = {}) => send({ type: 'event', event: {
  kind, seq: ++seq, taskId: 'main', attemptId: 'attempt', projectId: 'orbit', payload,
} });
const tick = (ms) => act(async () => vi.advanceTimersByTimeAsync(ms));
const callsFor = (prefix) => invalidate.mock.calls.filter(([filter]) => filter.queryKey[0] === prefix);

beforeEach(() => {
  vi.useFakeTimers();
  seq = 0;
  vi.stubGlobal('WebSocket', class {
    static OPEN = 1;
    readyState = 1;
    constructor() { socket = this; }
    send() {}
    close() {}
  });
});

async function mount() {
  root = createRoot(document.createElement('div'));
  qc = new QueryClient();
  invalidate = vi.spyOn(qc, 'invalidateQueries');
  await act(async () => root.render(h(QueryClientProvider, { client: qc }, h(Sync))));
  socket.onopen();
  send({ type: 'replay_end' });
}

afterEach(async () => {
  if (root) await act(async () => root.unmount());
  root = undefined;
  qc?.clear();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  vi.useRealTimers();
});

test('applies raw and approval data synchronously, deduplicates multiple frames per 120ms window', async () => {
  await mount();
  const key = ['task-timeline', 'main'];
  const approvals = [{ approvalId: 'a', state: 'pending' }, { approvalId: 'other', state: 'pending' }];
  qc.setQueryData(key, { approvals });
  qc.setQueryData(['approvals', 'recent'], approvals);
  emit('acp.message_batch', { text: 'reply' });
  expect(qc.getQueryData(['attempt-raw', 'attempt'])[0].payload.text).toBe('reply');
  emit('approval.decided', { approvalId: 'a', state: 'approved_pending_delivery', selectedOptionId: 'allow' });
  expect(qc.getQueryData(key).approvals[0]).toMatchObject({ state: 'approved_pending_delivery', selectedOptionId: 'allow' });
  await tick(70);
  emit('approval.consumed', { approvalId: 'a', state: 'consumed_allowed' });
  emit('approval.expired', { approvalId: 'other', newState: 'expired' });
  expect(qc.getQueryData(key).approvals.map((a) => a.state)).toEqual(['consumed_allowed', 'expired']);
  expect(qc.getQueryData(['approvals', 'recent'])[0].selectedOptionId).toBe('allow');
  await tick(49);
  expect(invalidate).not.toHaveBeenCalled();
  await tick(1);
  for (const key of ['bootstrap', 'task-timeline', 'task-children', 'approvals', 'all-tasks', 'hebi8-main']) {
    expect(callsFor(key)).toHaveLength(1);
  }
  emit('task.updated');
  await tick(120);
  expect(callsFor('bootstrap')).toHaveLength(2);
});

test('flushes before reconnect and on cleanup without a second delayed flush', async () => {
  await mount();
  emit('task.updated');
  socket.onclose();
  expect(callsFor('bootstrap')).toHaveLength(1);
  await tick(1000);
  socket.onopen();
  send({ type: 'replay', events: [{ seq: ++seq, taskId: 'main', kind: 'task.updated' }] });
  send({ type: 'replay_end', replayHeadSeq: seq });
  expect(callsFor('bootstrap')).toHaveLength(2);
  emit('task.updated');
  await act(async () => root.unmount());
  root = undefined;
  expect(callsFor('bootstrap')).toHaveLength(3);
  await tick(500);
  expect(callsFor('bootstrap')).toHaveLength(3);
});

test('one WS batch reconciles decision authority, promotion, view and participation within 250ms', async () => {
  await mount();
  emit('context.decision');
  emit('context.decision');
  await tick(120);
  for (const prefix of ['context-decisions', 'working-view']) {
    expect(callsFor(prefix).map(([f]) => f.queryKey)).toEqual([[prefix, 'main']]);
  }
  expect(callsFor('hebi8-inbox')).toHaveLength(0);
  invalidate.mockClear();
  emit('attempt.started');
  emit('attempt.finished');
  emit('approval.requested');
  emit('queue.updated', { action: 'dispatch_blocked' });
  await tick(249);
  for (const prefix of ['context-decisions', 'context-inputs', 'working-view', 'hebi8-inbox', 'hebi8-main']) {
    expect(callsFor(prefix)).toHaveLength(1);
  }
});

test('only the first observed Hebi8 output refreshes injected inbox ACKs, never preflight usage', async () => {
  await mount();
  const output = (kind, attemptId = 'turn') => send({ type: 'event', event: {
    kind, seq: ++seq, taskId: 'hebi8', attemptId, projectId: '_pa', visibility: 'raw_acp', payload: {},
  } });
  output('acp.usage');
  await tick(120);
  expect(callsFor('hebi8-inbox')).toHaveLength(0);
  output('acp.thought_batch');
  await tick(120);
  expect(callsFor('hebi8-inbox')).toHaveLength(1);
  output('acp.tool_call');
  output('acp.message_batch');
  await tick(250);
  expect(callsFor('hebi8-inbox')).toHaveLength(1);
  output('acp.message_batch', 'next');
  await tick(120);
  expect(callsFor('hebi8-inbox')).toHaveLength(2);
});

test('streamed tokens do not scan task lists and broader invalidations subsume per-project keys', async () => {
  const parent = vi.fn();
  expect(collectInvalidations([{ kind: 'acp.message_batch', taskId: 'main', attemptId: 'a' }], parent)).toEqual([]);
  expect(parent).not.toHaveBeenCalled();
  await mount();
  emit('attempt.started');
  emit('task.child_spawned', { childTaskId: 'child' });
  await tick(120);
  expect(callsFor('project-tasks').map(([filter]) => filter.queryKey)).toEqual([['project-tasks']]);
});

test('task.renamed immediately patches cached sidebar/header titles and invalidates task queries', async () => {
  await mount();
  qc.setQueryData(['bootstrap'], {
    activeTasks: [{ taskId: 'main', projectId: 'orbit', title: 'Initial prompt...' }],
    projects: [],
    machines: [],
    openInboxItems: [],
  });
  qc.setQueryData(['all-tasks'], [{ taskId: 'main', projectId: 'orbit', title: 'Initial prompt...' }]);
  qc.setQueryData(['task-timeline', 'main'], {
    task: { taskId: 'main', projectId: 'orbit', title: 'Initial prompt...' },
    attempts: [],
    pendingInputs: [],
    deliveries: [],
    annotations: [],
    approvals: [],
    sources: [],
    events: [],
  });

  emit('task.renamed', { taskId: 'main', title: 'Auto Renamed Session' });
  expect(qc.getQueryData(['bootstrap']).activeTasks[0].title).toBe('Auto Renamed Session');
  expect(qc.getQueryData(['all-tasks'])[0].title).toBe('Auto Renamed Session');
  expect(qc.getQueryData(['task-timeline', 'main']).task.title).toBe('Auto Renamed Session');

  await tick(120);
  expect(callsFor('bootstrap')).toHaveLength(1);
  expect(callsFor('task-timeline')).toHaveLength(1);
});
