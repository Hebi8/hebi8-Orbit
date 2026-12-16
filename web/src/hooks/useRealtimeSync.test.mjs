// @vitest-environment happy-dom
import { act, createElement as h } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { collectInvalidations, useRealtimeSync } from './useRealtimeSync';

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
