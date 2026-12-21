// @vitest-environment happy-dom
import { createElement, act } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { Turn } from '../src/session/Turn';

function makeTimeline(attempt) {
  return {
    task: {
      taskId: 'tsk_tu',
      projectId: 'orbit',
      title: 'Token usage test',
      goal: 'check usage',
      requiredCapability: 'code',
      preferredAdapter: 'claude',
      state: 'cancelled',
      openAnnotationCount: 0,
      queuedInputCount: 0,
      deliveryCount: 0,
      workerCount: 0,
      version: 1,
      readyVersion: 1,
      createdBy: 'human',
      createdAt: 1000,
      updatedAt: 2000,
    },
    attempts: [attempt],
    deliveries: [],
    annotations: [],
    approvals: [],
    pendingInputs: [],
    events: [
      {
        seq: 1,
        eventId: 'ev_1',
        streamId: 'tsk_tu',
        taskId: 'tsk_tu',
        attemptId: attempt.attemptId,
        actorKind: 'agent',
        actorId: 'claude',
        kind: 'acp.message_batch',
        visibility: 'timeline',
        payload: { text: 'hello' },
        createdAt: 1500,
      },
    ],
    boardMembers: [],
    sources: [],
  };
}

async function renderTurn(attempt) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const host = document.createElement('div');
  const root = createRoot(host);
  const tl = makeTimeline(attempt);
  await act(async () => {
    root.render(
      createElement(
        QueryClientProvider,
        { client: qc },
        createElement(Turn, {
          attempt,
          index: 0,
          isLast: true,
          tl,
          displayOnly: true,
          rawEnabled: false,
        }),
      ),
    );
  });
  return { host, unmount: () => act(async () => root.unmount()) };
}

test('Turn omits token usage element completely when attempt.tokenUsage is null or undefined', async () => {
  for (const tokenUsage of [undefined, null]) {
    const view = await renderTurn({
      attemptId: 'att_none',
      taskId: 'tsk_tu',
      projectId: 'orbit',
      attemptNo: 1,
      machineId: 'm1',
      adapter: 'claude',
      triggerKind: 'initial',
      state: 'succeeded',
      startedAt: 1000,
      finishedAt: 2000,
      tokenUsage,
    });
    expect(view.host.querySelector('[data-token-usage]')).toBeNull();
    await view.unmount();
  }
});

test('Turn renders token usage on non-succeeded cancelled/failed/needs_verification attempts', async () => {
  for (const state of ['cancelled', 'failed', 'needs_verification']) {
    const view = await renderTurn({
      attemptId: `att_${state}`,
      taskId: 'tsk_tu',
      projectId: 'orbit',
      attemptNo: 1,
      machineId: 'm1',
      adapter: 'claude',
      triggerKind: 'initial',
      state,
      startedAt: 1000,
      finishedAt: 2000,
      tokenUsage: {
        input: 18400,
        cachedRead: 12000,
        cachedWrite: 500,
        output: 1250,
        thought: 320,
      },
    });
    const el = view.host.querySelector('[data-token-usage]');
    expect(el).not.toBeNull();
    expect(el.textContent).toContain('in 18.4k · cache read 12k / write 500 · out 1.3k (320 thought)');
    expect(el.getAttribute('title')).toBe('in 18400 · cache read 12000 / write 500 · out 1250 (320 thought)');
    expect(view.host.querySelector('.done-line [data-token-usage]')).not.toBeNull();
    await view.unmount();
  }
});

test('Turn renders token usage on succeeded turn with cachedWrite-only and explicit zero object', async () => {
  const cw = await renderTurn({
    attemptId: 'att_cw',
    taskId: 'tsk_tu',
    projectId: 'orbit',
    attemptNo: 1,
    machineId: 'm1',
    adapter: 'claude',
    triggerKind: 'initial',
    state: 'succeeded',
    startedAt: 1000,
    finishedAt: 2000,
    tokenUsage: { cachedWrite: 18 },
  });
  const cwEl = cw.host.querySelector('[data-token-usage]');
  expect(cwEl).not.toBeNull();
  expect(cwEl.textContent).toBe('in 0 · cache write 18 · out 0');
  await cw.unmount();

  const zero = await renderTurn({
    attemptId: 'att_zero',
    taskId: 'tsk_tu',
    projectId: 'orbit',
    attemptNo: 2,
    machineId: 'm1',
    adapter: 'claude',
    triggerKind: 'followup',
    state: 'succeeded',
    startedAt: 1000,
    finishedAt: 2000,
    tokenUsage: {},
  });
  const zeroEl = zero.host.querySelector('[data-token-usage]');
  expect(zeroEl).not.toBeNull();
  expect(zeroEl.textContent).toBe('in 0 · out 0');
  await zero.unmount();
});
