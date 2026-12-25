// @vitest-environment happy-dom
globalThis.IS_REACT_ACT_ENVIRONMENT = true;
import { act, createElement } from 'react';
import { QueryClient } from '@tanstack/react-query';
import { expect, it, vi } from 'vitest';
import { ReactionBar } from '../src/components/ReactionBar';
import { BUS_KEY, busScope, hydrateAttemptRawUntilEvent } from '../src/hooks/queries';
import { api } from '../src/lib/api';
import { aggregateReactions, buildSegments } from '../src/lib/segments';
import { createPreviewApi } from '../src/preview/api';
import { Segments } from '../src/session/Segments';
import { Turn } from '../src/session/Turn';
import { mountWithQuery } from './support/queryView.mjs';

it('renders de-labeled Say flow, merged chunk data-event-ids, reply anchor, and omits inline ReactionBar from Segments', () => {
  const segs = buildSegments([
    {
      seq: 1,
      eventId: 'evt_th_1',
      streamId: 'task:tsk_1',
      projectId: 'orbit',
      taskId: 'tsk_1',
      attemptId: 'att_1',
      actorKind: 'agent',
      actorId: 'agy',
      kind: 'acp.thought_batch',
      visibility: 'raw_acp',
      payload: { text: '核对进度' },
      createdAt: 1_700_000_000_000,
    },
    {
      seq: 2,
      eventId: 'evt_bus_mid',
      streamId: 'task:tsk_1',
      projectId: 'orbit',
      taskId: 'tsk_1',
      attemptId: 'att_1',
      actorKind: 'agent',
      actorId: 'agy',
      kind: 'acp.message_batch',
      visibility: 'raw_acp',
      payload: { text: '中途阶段播报\n\n', source: 'bus_say', replyTo: 'msg_orig_9' },
      createdAt: 1_700_000_003_000,
    },
    {
      seq: 3,
      eventId: 'evt_final_prose',
      streamId: 'task:tsk_1',
      projectId: 'orbit',
      taskId: 'tsk_1',
      attemptId: 'att_1',
      actorKind: 'agent',
      actorId: 'agy',
      kind: 'acp.message_batch',
      visibility: 'raw_acp',
      payload: { text: '最终完整回复' },
      createdAt: 1_700_000_006_000,
    },
    {
      seq: 4,
      eventId: 'evt_final_prose_chunk2',
      streamId: 'task:tsk_1',
      projectId: 'orbit',
      taskId: 'tsk_1',
      attemptId: 'att_1',
      actorKind: 'agent',
      actorId: 'agy',
      kind: 'acp.message_batch',
      visibility: 'raw_acp',
      payload: { text: '（续篇）' },
      createdAt: 1_700_000_007_000,
    },
  ]);

  const onJump = vi.fn();
  const view = mountWithQuery(
    createElement(Segments, {
      segs,
      live: false,
      taskId: 'tsk_1',
      onJumpToAnchor: onJump,
      jumpFallbackByEventId: { evt_bus_mid: 'human:owner: 原始跨目录提问摘要' },
    }),
  );

  try {
    const sayRows = view.container.querySelectorAll('.bus-reply-seg');
    expect(sayRows).toHaveLength(1);
    expect(sayRows[0].textContent).toContain('中途阶段播报');
    expect(sayRows[0].textContent).not.toContain('实时');
    expect(sayRows[0].textContent).not.toContain('答复');
    expect(view.container.textContent).toContain('原始跨目录提问摘要');

    // Merged prose row renders as formal Response card and exposes data-event-ids covering non-initial chunk
    const mergedProseNode = view.container.querySelector('[data-event-id="evt_final_prose"]');
    expect(mergedProseNode?.classList.contains('turn-response-card')).toBe(true);
    expect(mergedProseNode?.getAttribute('data-event-ids')).toBe('evt_final_prose evt_final_prose_chunk2');

    // Inline ReactionBar is intentionally removed from Segments message stream
    expect(view.container.querySelector('.react-chip')).toBeNull();
    expect(view.container.querySelector('[data-reaction-target]')).toBeNull();

    const anchorBtn = view.container.querySelector('.bus-reply-anchor');
    expect(anchorBtn).toBeTruthy();
    act(() => anchorBtn.click());
    expect(onJump).toHaveBeenCalledWith('msg_orig_9', 'evt_bus_mid');
  } finally {
    view.unmount();
  }
});

it('retains standalone ReactionBar actionId retry/retirement and aggregateReactions behavior', async () => {
  const calls = [];
  let shouldFail = true;
  vi.spyOn(api, 'postTaskReaction').mockImplementation(async (tid, req) => {
    calls.push({ tid, ...req });
    if (shouldFail) throw new Error('network transient');
    return {
      msgId: `msg_r_${calls.length}`,
      deduplicated: false,
      event: {
        seq: 90 + calls.length,
        eventId: `evt_r_${calls.length}`,
        streamId: `task:${tid}`,
        projectId: '_pa',
        taskId: tid,
        actorKind: 'human',
        actorId: 'owner',
        kind: 'bus.reaction',
        visibility: 'timeline',
        payload: { ...req, sender: 'human', msgId: `msg_r_${calls.length}` },
        createdAt: Date.now(),
      },
    };
  });

  const makeSummary = (humanThumbActive) =>
    aggregateReactions([
      {
        seq: 10,
        eventId: 'ev_ag_1',
        streamId: 'task:tsk_1',
        projectId: '_pa',
        taskId: 'tsk_1',
        actorKind: 'agent',
        actorId: 'agy',
        kind: 'bus.reaction',
        visibility: 'timeline',
        payload: { targetId: 'evt_bus_mid', emoji: '👀', active: true, sender: 'agent' },
        createdAt: 1_700_000_010_000,
      },
      ...(typeof humanThumbActive === 'boolean'
        ? [
            {
              seq: humanThumbActive ? 20 : 30,
              eventId: humanThumbActive ? 'ev_ws_add' : 'ev_ws_undo',
              streamId: 'task:tsk_1',
              projectId: '_pa',
              taskId: 'tsk_1',
              actorKind: 'human',
              actorId: 'owner',
              kind: 'bus.reaction',
              visibility: 'timeline',
              payload: { targetId: 'evt_bus_mid', emoji: '👍', active: humanThumbActive, sender: 'human' },
              createdAt: 1_700_000_020_000,
            },
          ]
        : []),
    ]).get('evt_bus_mid');

  const view = mountWithQuery(
    createElement(ReactionBar, {
      taskId: 'tsk_1',
      targetId: 'evt_bus_mid',
      summary: makeSummary(undefined),
    }),
  );

  try {
    expect(view.container.querySelectorAll('.react-chip.has-agent').length).toBeGreaterThan(0);

    const thumbBtn = view.container.querySelector('.react-chip');
    expect(thumbBtn).toBeTruthy();
    await act(async () => {
      thumbBtn.click();
    });
    expect(calls).toHaveLength(1);
    const firstActionId = calls[0].actionId;
    expect(thumbBtn.classList.contains('is-active')).toBe(false);

    view.rerender(
      createElement(ReactionBar, {
        taskId: 'tsk_1',
        targetId: 'evt_bus_mid',
        summary: makeSummary(true),
      }),
    );
    expect(thumbBtn.classList.contains('is-active')).toBe(true);

    shouldFail = false;
    await act(async () => {
      thumbBtn.click();
    });
    expect(calls).toHaveLength(2);
    expect(calls[1].active).toBe(false);

    view.rerender(
      createElement(ReactionBar, {
        taskId: 'tsk_1',
        targetId: 'evt_bus_mid',
        summary: makeSummary(false),
      }),
    );

    await act(async () => {
      thumbBtn.click();
    });
    expect(calls).toHaveLength(3);
    expect(calls[2].active).toBe(true);
    expect(calls[2].actionId).not.toBe(firstActionId);
  } finally {
    view.unmount();
  }
});

it('disables standalone ReactionBar when backplane reports busStatus.enabled=false and hydrates paginated raw events cleanly', async () => {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  const fakeBoot = {
    workspaceName: 'orbit-dev',
    setup: { discoveryId: 'disc-1', hubOrigin: 'https://hub.example.ts.net:8443' },
  };
  const scopedKey = [...busScope(fakeBoot), 'backplane', { includeSettled: false, feedLimit: 30, ticketLimit: 50 }];
  qc.setQueryData(scopedKey, {
    sampledAt: Date.now(),
    busStatus: { enabled: false, healthy: false, managed: false },
    unavailable: [],
  });
  expect(scopedKey[0]).toBe(BUS_KEY);

  const view = mountWithQuery(
    createElement(ReactionBar, {
      taskId: 'tsk_2',
      targetId: 'evt_p1',
    }),
    qc,
  );

  try {
    const chip = view.container.querySelector('.react-chip');
    expect(chip?.hasAttribute('disabled')).toBe(true);
    expect(chip?.getAttribute('title')).toContain('会话总线未启用');

    qc.setQueryData(['attempt-raw', 'att_long'], [
      {
        seq: 999,
        eventId: 'evt_ws_live_tail',
        streamId: 'task:tsk_2',
        projectId: 'orbit',
        taskId: 'tsk_2',
        attemptId: 'att_long',
        actorKind: 'agent',
        actorId: 'agy',
        kind: 'acp.message_batch',
        visibility: 'raw_acp',
        payload: { text: '实时尾帧' },
        createdAt: 999000,
      },
    ]);

    vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (_aid, afterSeq, limit) => {
      if (afterSeq === 0) {
        const page1 = Array.from({ length: limit }, (_, idx) => ({
          seq: idx + 1,
          eventId: `evt_p1_${idx + 1}`,
          streamId: 'task:tsk_2',
          projectId: 'orbit',
          taskId: 'tsk_2',
          attemptId: 'att_long',
          actorKind: 'agent',
          actorId: 'agy',
          kind: 'acp.thought_batch',
          visibility: 'raw_acp',
          payload: { text: '.' },
          createdAt: 1000 + idx,
        }));
        return { events: page1 };
      }
      return {
        events: [
          {
            seq: 501,
            eventId: 'evt_target_501',
            streamId: 'task:tsk_2',
            projectId: 'orbit',
            taskId: 'tsk_2',
            attemptId: 'att_long',
            actorKind: 'agent',
            actorId: 'agy',
            kind: 'acp.message_batch',
            visibility: 'raw_acp',
            payload: { text: '第 501 帧命中目标锚点' },
            createdAt: 501000,
          },
        ],
      };
    });

    const hit = await hydrateAttemptRawUntilEvent(qc, 'att_long', 'evt_target_501', { live: true });
    expect(hit?.eventId).toBe('evt_target_501');
    const mergedCache = qc.getQueryData(['attempt-raw', 'att_long']);
    expect(mergedCache.some((e) => e.eventId === 'evt_ws_live_tail')).toBe(true);
    expect(mergedCache.some((e) => e.eventId === 'evt_target_501')).toBe(true);
  } finally {
    view.unmount();
  }
});

it('scopes standalone ReactionBar bus freshness to active workspace, retains latch across stale cache, and recovers on newer bootstrap', async () => {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  const activeBoot = {
    workspaceName: 'ws-active',
    busEnabled: false,
    setup: { discoveryId: 'disc-active', hubOrigin: 'https://active.orbit.example:8443' },
  };
  const foreignBoot = {
    workspaceName: 'ws-foreign',
    busEnabled: true,
    setup: { discoveryId: 'disc-foreign', hubOrigin: 'https://foreign.orbit.example:8443' },
  };

  const foreignBpKey = [...busScope(foreignBoot), 'backplane', { includeSettled: false }];
  const activeBpKey = [...busScope(activeBoot), 'backplane', { includeSettled: false }];
  qc.setQueryData(foreignBpKey, {
    sampledAt: Date.now() + 50_000,
    busStatus: { enabled: true, healthy: true, managed: true },
    unavailable: [],
  });
  qc.setQueryData(
    activeBpKey,
    {
      sampledAt: 1_000,
      busStatus: { enabled: true, healthy: true, managed: true },
      unavailable: [],
    },
    { updatedAt: 1_000 },
  );
  qc.setQueryData(['bootstrap'], activeBoot, { updatedAt: 2_000 });

  const view = mountWithQuery(
    createElement(ReactionBar, { taskId: 'tsk_r2', targetId: 'evt_r2_p1' }),
    qc,
  );
  try {
    const chip = view.container.querySelector('.react-chip');
    expect(chip?.hasAttribute('disabled')).toBe(true);

    act(() => {
      qc.setQueryData(['bootstrap'], { ...activeBoot, busEnabled: true }, { updatedAt: 3_000 });
    });
    expect(chip?.hasAttribute('disabled')).toBe(false);

    const { ApiError } = await import('../src/lib/api');
    vi.spyOn(api, 'postTaskReaction').mockRejectedValueOnce(
      new ApiError(503, 'ERR_BUS_UNAVAILABLE', 'bus unavailable'),
    );
    await act(async () => {
      chip.click();
    });
    expect(chip?.hasAttribute('disabled')).toBe(true);

    act(() => {
      qc.setQueryData(['bootstrap'], { ...activeBoot, busEnabled: true }, { updatedAt: 4_000 });
    });
    expect(chip?.hasAttribute('disabled')).toBe(false);
  } finally {
    view.unmount();
  }
});

it('keeps Turn free of inline ReactionBar even on archived sessions while rendering the archived answer', async () => {
  const boot = await createPreviewApi().bootstrap();
  const archivedQc = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  archivedQc.setQueryData(['bootstrap'], { ...boot, busEnabled: true });
  archivedQc.setQueryData(['attempt-raw', 'att_arch_1'], [
    {
      seq: 1,
      eventId: 'evt_arch_prose',
      streamId: 'task:tsk_arch',
      projectId: 'orbit',
      taskId: 'tsk_arch',
      attemptId: 'att_arch_1',
      actorKind: 'agent',
      actorId: 'agy',
      kind: 'acp.message_batch',
      visibility: 'raw_acp',
      payload: { text: '已归档会话的历史回复' },
      createdAt: 2000,
    },
  ]);
  const archivedTl = {
    task: {
      ...boot.activeTasks[0],
      taskId: 'tsk_arch',
      state: 'done',
      archivedAt: 3000,
    },
    attempts: [
      {
        attemptId: 'att_arch_1',
        taskId: 'tsk_arch',
        attemptNo: 1,
        adapter: 'agy',
        state: 'succeeded',
        promptText: '测试归档历史回复',
        startedAt: 1500,
        finishedAt: 2500,
      },
    ],
    events: [],
    approvals: [],
    deliveries: [],
    queue: [],
  };
  const turnView = mountWithQuery(
    createElement(Turn, {
      tl: archivedTl,
      attempt: archivedTl.attempts[0],
      index: 0,
      total: 1,
      boot: { ...boot, busEnabled: true },
      displayOnly: false,
    }),
    archivedQc,
  );
  try {
    expect(turnView.container.querySelector('.turn-response-card.turn-answer')?.textContent).toContain('已归档会话的历史回复');
    expect(turnView.container.querySelectorAll('.react-chip')).toHaveLength(0);
  } finally {
    turnView.unmount();
  }
});

it('closes the live disclosure on completion and renders formal Response card without inline reactions', () => {
  const events = [
    { seq: 1, eventId: 'th', kind: 'acp.thought_batch', payload: { text: 'Check the file' } },
    { seq: 2, eventId: 'note', kind: 'acp.message_batch', payload: { text: 'Checking progress', phase: 'commentary' } },
    { seq: 3, eventId: 'call', kind: 'acp.tool_call', payload: { toolCallId: 'tc', title: 'read', status: 'completed' } },
  ];
  const render = (live) => createElement(Segments, { taskId: 't', live, segs: buildSegments(events) });
  const view = mountWithQuery(render(true));
  try {
    const { container } = view;
    act(() => container.querySelector('.proc-summary').click());
    expect(container.querySelector('.proc-progress').textContent).toContain('Checking progress');
    expect(container.querySelector('[data-reaction-target]')).toBeNull();
    events.push({ seq: 4, eventId: 'reply', kind: 'acp.message_batch', payload: { text: 'Checks passed' } });
    view.rerender(render(false));
    expect(container.querySelectorAll('.proc-summary')).toHaveLength(1);
    expect(container.querySelector('.proc-summary').getAttribute('aria-expanded')).toBe('false');
    expect(container.textContent).not.toContain('Checking progress');
    expect(container.querySelector('.turn-response-card.turn-answer').textContent).toContain('Checks passed');
    expect(container.querySelector('[data-reaction-target]')).toBeNull();
    act(() => container.querySelector('.proc-summary').click());
    view.rerender(render(false));
    expect(container.querySelector('.proc-body')).toBeTruthy();
    expect(container.querySelector('.proc-body .react-chip')).toBeNull();
  } finally { view.unmount(); }
});

it('keeps Say flow and folds provider epilogue in Hebi8 without Response cards or tag labels', () => {
  const segs = buildSegments([
    { seq: 1, eventId: 'start', kind: 'acp.message_batch', payload: { text: 'Initial notes' } },
    { seq: 2, eventId: 'say', kind: 'acp.message_batch', payload: { source: 'bus_say', text: 'First update' } },
    { seq: 3, eventId: 'answer', kind: 'acp.message_batch', payload: { source: 'bus_say', phase: 'final_answer', text: 'All done' } },
    { seq: 4, eventId: 'echo', kind: 'acp.message_batch', payload: { text: 'Provider echo' } },
  ]);
  const view = mountWithQuery(createElement(Segments, { taskId: 'pa', segs, isPA: true }));
  try {
    const { container } = view;
    expect(container.querySelectorAll('.say-msg.bus-reply-seg')).toHaveLength(2);
    expect(container.querySelectorAll('.turn-response-card')).toHaveLength(0);
    expect(container.querySelectorAll('.turn-answer')).toHaveLength(1);
    expect(container.querySelector('.turn-answer').dataset.eventId).toBe('answer');
    expect(container.textContent).not.toMatch(/Initial notes|Provider echo|实时|答复/);
    expect(container.querySelectorAll('[data-reaction-target]')).toHaveLength(0);
  } finally { view.unmount(); }
});

it('keeps late Say and prose readable without promoting them', () => {
  const segs = buildSegments([
    { seq: 1, eventId: 'original', kind: 'acp.message_batch', payload: { text: 'Original result' } },
    { seq: 2, eventId: 'replay', kind: 'acp.message_batch', payload: {
      source: 'bus_say', phase: 'final_answer', late_arrival: true, text: 'Replayed Say',
    } },
    { seq: 3, eventId: 'late', kind: 'acp.message_batch', payload: { text: 'Late prose', late_arrival: true } },
  ]);
  const view = mountWithQuery(createElement(Segments, { taskId: 't', segs }));
  try {
    const { container } = view;
    expect(container.querySelector('.turn-answer').dataset.eventId).toBe('original');
    const lateRows = [...container.querySelectorAll('[aria-label="迟到记录"]')];
    expect(lateRows).toHaveLength(2);
    expect(lateRows[0].textContent).toContain('Replayed Say');
    expect(lateRows[1].textContent).toContain('Late prose');
    expect(container.querySelector('[data-reaction-target]')).toBeNull();
  } finally { view.unmount(); }
});
