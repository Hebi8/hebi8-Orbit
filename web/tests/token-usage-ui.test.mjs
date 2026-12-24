// @vitest-environment happy-dom
import { createElement, act } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { Turn } from '../src/session/Turn';
import { Composer } from '../src/session/Composer';
import { ChildSessionRow } from '../src/session/ChildSessionRow';
import { createPreviewApi } from '../src/preview/api';

function makeTimeline(attempt, extraEvents = []) {
  return {
    task: {
      taskId: 'tsk_tu',
      projectId: 'orbit',
      title: 'Token usage test',
      goal: 'check usage',
      requiredCapability: 'code',
      preferredAdapter: 'claude',
      state: attempt.state === 'succeeded' ? 'in_review' : 'cancelled',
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
      ...extraEvents,
      {
        seq: extraEvents.length + 1,
        eventId: 'ev_ans',
        streamId: 'tsk_tu',
        taskId: 'tsk_tu',
        attemptId: attempt.attemptId,
        actorKind: 'agent',
        actorId: 'claude',
        kind: 'acp.message_batch',
        visibility: 'timeline',
        payload: { text: 'hello', phase: 'final_answer' },
        createdAt: 1500,
      },
    ],
    replyEventIds: { [attempt.attemptId]: 'ev_ans' },
    boardMembers: [],
    sources: [],
  };
}

function makeProcessEvents(attemptId) {
  return [
    {
      seq: 1,
      eventId: 'ev_th',
      streamId: attemptId,
      taskId: 'tsk_tu',
      attemptId,
      actorKind: 'runner',
      actorId: 'hub-node',
      kind: 'acp.thought_batch',
      visibility: 'raw_acp',
      payload: { text: 'Inspecting warm prefix cache' },
      createdAt: 1100,
    },
    {
      seq: 2,
      eventId: 'ev_tc',
      streamId: attemptId,
      taskId: 'tsk_tu',
      attemptId,
      actorKind: 'runner',
      actorId: 'hub-node',
      kind: 'acp.tool_call',
      visibility: 'raw_acp',
      payload: { toolCallId: 'tc_1', name: 'read', title: 'src/lib/format.ts', status: 'completed' },
      createdAt: 1250,
    },
  ];
}

async function renderTurn(attempt, extraEvents = []) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  });
  const host = document.createElement('div');
  document.body.appendChild(host);
  const root = createRoot(host);
  const tl = makeTimeline(attempt, extraEvents);
  const prevFetch = globalThis.fetch;
  globalThis.fetch = async (url) => {
    const reqUrl = String(url);
    if (reqUrl.includes(`/api/attempts/${encodeURIComponent(attempt.attemptId)}/raw`)) {
      return new Response(
        JSON.stringify({ attemptId: attempt.attemptId, events: extraEvents }),
        {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        },
      );
    }
    throw new Error(`Unexpected fetch: ${reqUrl}`);
  };
  if (extraEvents.length > 0) {
    qc.setQueryData(['attempt-raw', attempt.attemptId], tl.events);
  }
  try {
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
            rawEnabled: extraEvents.length > 0,
          }),
        ),
      );
    });
  } catch (err) {
    await act(async () => root.unmount());
    qc.clear();
    globalThis.fetch = prevFetch;
    host.remove();
    throw err;
  }
  return {
    host,
    unmount: async () => {
      try {
        await act(async () => root.unmount());
      } finally {
        qc.clear();
        globalThis.fetch = prevFetch;
        host.remove();
      }
    },
  };
}

test('Turn omits token usage element when attempt.tokenUsage is null, undefined, or all-zero', async () => {
  for (const tokenUsage of [undefined, null, {}, { input: 0, output: 0 }]) {
    const view = await renderTurn({
      attemptId: 'att_none',
      taskId: 'tsk_tu',
      projectId: 'orbit',
      attemptNo: 1,
      machineId: 'hub-node',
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

test('Turn renders anomaly labels inline on done-line while keeping intentional reset labels in tooltip', async () => {
  for (const state of ['cancelled', 'failed', 'needs_verification']) {
    const view = await renderTurn({
      attemptId: `att_${state}`,
      taskId: 'tsk_tu',
      projectId: 'orbit',
      attemptNo: 2,
      machineId: 'hub-node',
      adapter: 'claude',
      triggerKind: 'followup',
      state,
      startedAt: 1000,
      finishedAt: 2000,
      sessionResetReason: 'resume_fallback',
      tokenUsage: {
        input: 18400,
        cachedRead: 12000,
        cachedWrite: 500,
        output: 1250,
        thought: 320,
      },
    });
    const el = view.host.querySelector('.done-line [data-token-usage]');
    expect(el).not.toBeNull();
    expect(el.textContent).toContain('冷恢复 · in 18.4k · cache read 12k / write 500 · out 1.3k (320 thought)');
    expect(el.getAttribute('title')).toBe(
      '冷恢复 (resume_fallback) · in 18400 · cache read 12000 / write 500 · out 1250 (320 thought)',
    );
    await view.unmount();
  }

  const intentional = await renderTurn({
    attemptId: 'att_cross_cancelled',
    taskId: 'tsk_tu',
    projectId: 'orbit',
    attemptNo: 3,
    machineId: 'hub-node',
    adapter: 'codex',
    triggerKind: 'followup',
    state: 'cancelled',
    startedAt: 1000,
    finishedAt: 2000,
    sessionResetReason: 'cross_adapter',
    tokenUsage: { input: 9200, output: 140 },
  });
  const intEl = intentional.host.querySelector('.done-line [data-token-usage]');
  expect(intEl).not.toBeNull();
  expect(intEl.textContent).not.toContain('跨栈接力');
  expect(intEl.textContent).toContain('in 9.2k · out 140');
  expect(intEl.getAttribute('title')).toBe('跨栈接力 (cross_adapter) · in 9200 · out 140');
  await intentional.unmount();
});

test('Turn folds routine warm token usage inside ProcessGroup and avoids duplicate anomaly text when expanded', async () => {
  const warm = await renderTurn(
    {
      attemptId: 'att_warm_proc',
      taskId: 'tsk_tu',
      projectId: 'orbit',
      attemptNo: 2,
      machineId: 'hub-node',
      adapter: 'claude',
      triggerKind: 'followup',
      state: 'succeeded',
      startedAt: 1000,
      finishedAt: 2000,
      tokenUsage: { input: 3200, cachedRead: 48000, output: 610 },
    },
    makeProcessEvents('att_warm_proc'),
  );
  expect(warm.host.querySelector('.proc-summary').textContent).toContain('过程 · 思考与 1 步调用');
  expect(warm.host.querySelector('[data-token-usage]')).toBeNull();
  await act(async () => warm.host.querySelector('.proc-summary').click());
  const warmExpanded = warm.host.querySelector('.proc-body .proc-token-meta[data-token-usage]');
  expect(warmExpanded).not.toBeNull();
  expect(warmExpanded.textContent).toBe('in 3.2k · cache read 48k · out 610');
  await warm.unmount();

  const cold = await renderTurn(
    {
      attemptId: 'att_cold_proc',
      taskId: 'tsk_tu',
      projectId: 'orbit',
      attemptNo: 3,
      machineId: 'hub-node',
      adapter: 'claude',
      triggerKind: 'followup',
      state: 'succeeded',
      startedAt: 1000,
      finishedAt: 2000,
      sessionResetReason: 'resume_fallback',
      tokenUsage: { input: 96400, cachedWrite: 91000, output: 840 },
    },
    makeProcessEvents('att_cold_proc'),
  );
  const collapsedBadges = cold.host.querySelectorAll('[data-token-usage]');
  expect(collapsedBadges).toHaveLength(1);
  expect(collapsedBadges[0].classList.contains('proc-reset-meta')).toBe(true);
  expect(collapsedBadges[0].textContent).toBe('冷恢复 · in 96.4k · cache write 91k · out 840');
  expect(cold.host.querySelector('.proc-summary').textContent).toContain('过程 · 思考与 1 步调用');
  await act(async () => cold.host.querySelector('.proc-summary').click());
  expect(cold.host.querySelector('.proc-summary .proc-reset-meta')).toBeNull();
  const expandedBadges = cold.host.querySelectorAll('[data-token-usage]');
  expect(expandedBadges).toHaveLength(1);
  expect(expandedBadges[0].classList.contains('proc-token-meta')).toBe(true);
  expect(expandedBadges[0].classList.contains('is-anomaly')).toBe(true);
  await cold.unmount();
});

test('Turn uses zero-height hover caption on process-less warm turns without permanent .it.umeta blocks', async () => {
  const cw = await renderTurn({
    attemptId: 'att_cw',
    taskId: 'tsk_tu',
    projectId: 'orbit',
    attemptNo: 1,
    machineId: 'hub-node',
    adapter: 'claude',
    triggerKind: 'initial',
    state: 'succeeded',
    startedAt: 1000,
    finishedAt: 2000,
    tokenUsage: { cachedWrite: 18 },
  });
  expect(cw.host.querySelector('.it.umeta[data-token-usage]')).toBeNull();
  const hoverEl = cw.host.querySelector('.turn-token-hover.hover-meta[data-token-usage]');
  expect(hoverEl).not.toBeNull();
  expect(hoverEl.textContent).toBe('in 0 · cache write 18 · out 0');
  await cw.unmount();
});

test('Composer telemetry popover, ChildSessionRow, and preview rollups stay synchronized without altering slot counts', async () => {
  const preview = createPreviewApi();
  const beforeLunar = await preview.getTaskTimeline('lunar');
  expect(beforeLunar.tokenUsage.childCount).toBe(5);
  expect(beforeLunar.tokenUsage.coldResetCount).toBe(1);
  await preview.spawnChild('lunar', { goal: '新增预览子会话核对汇总' });
  const afterLunar = await preview.getTaskTimeline('lunar');
  expect(afterLunar.tokenUsage.childCount).toBe(6);

  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const host = document.createElement('div');
  document.body.appendChild(host);
  const root = createRoot(host);
  const task = makeTimeline({
    attemptId: 'att_1',
    state: 'succeeded',
  }).task;

  await act(async () => {
    root.render(
      createElement(
        QueryClientProvider,
        { client: qc },
        createElement(
          'div',
          null,
          createElement(Composer, {
            task,
            members: [],
            editing: null,
            onEditDone: () => {},
            contextUsage: { used: 68000, size: 200000, updatedAt: 2000 },
            tokenUsage: beforeLunar.tokenUsage,
          }),
          createElement(ChildSessionRow, {
            child: beforeLunar.children.find((c) => c.taskId === 'reviewer'),
            siblings: beforeLunar.children,
            mark: 'ready',
            onOpen: () => {},
          }),
        ),
      ),
    );
  });

  const childButton = host.querySelector('.child-row .frow');
  expect(childButton.children).toHaveLength(2);
  expect(childButton.lastElementChild.classList.contains('smark')).toBe(true);
  const childMeta = host.querySelector('.child-relations [data-child-token-usage]');
  expect(childMeta).not.toBeNull();
  expect(childMeta.textContent).toBe('冷恢复 1 · in 24.6k · cache write 19k · out 540');

  const telBtn = host.querySelector('.tel-btn');
  expect(telBtn.textContent).toBe('34%');
  await act(async () => telBtn.click());

  const rollup = document.body.querySelector('[data-task-token-rollup]');
  expect(rollup).not.toBeNull();
  expect(rollup.querySelector('[data-rollup-cold-resets]').textContent).toBe('冷恢复 1 次');
  expect(rollup.querySelector('[data-rollup-row="self"]').textContent).toContain('本会话');
  expect(rollup.querySelector('[data-rollup-row="self"]').textContent).toContain('in 21k');
  expect(rollup.querySelector('[data-rollup-row="children"]').textContent).toContain('子会话 (5)');
  expect(rollup.querySelector('[data-rollup-row="total"]').textContent).toContain('in 72.7k');

  await act(async () => root.unmount());
  host.remove();
});
