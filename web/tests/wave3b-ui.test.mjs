// @vitest-environment happy-dom
globalThis.IS_REACT_ACT_ENVIRONMENT = true;
import { act, createElement } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { GoalTrailPanel } from '../src/components/GoalTrailPanel';
import { collectInvalidations } from '../src/hooks/useRealtimeSync';
import { BUS_KEY, busScope, hydrateAttemptRawUntilEvent } from '../src/hooks/queries';
import { api } from '../src/lib/api';
import { aggregateReactions, buildSegments } from '../src/lib/segments';
import { createPreviewApi, installPreviewApi } from '../src/preview/api';
import { ChildTaskForm } from '../src/session/ChildTaskForm';
import { Composer } from '../src/session/Composer';
import { RolloverDivider } from '../src/session/RolloverDivider';
import { Segments } from '../src/session/Segments';
import { Turn } from '../src/session/Turn';
import { useWorkbenchStore } from '../src/store/useWorkbenchStore';

function mountWithQuery(el, existingQc) {
  const container = document.createElement('div');
  document.body.appendChild(container);
  const qc =
    existingQc ??
    new QueryClient({
      defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
    });
  const root = createRoot(container);
  act(() => {
    root.render(createElement(QueryClientProvider, { client: qc }, el));
  });
  return {
    container,
    qc,
    rerender(nextEl) {
      act(() => {
        root.render(createElement(QueryClientProvider, { client: qc }, nextEl));
      });
    },
    unmount() {
      act(() => root.unmount());
      container.remove();
    },
  };
}

afterEach(() => {
  vi.restoreAllMocks();
  useWorkbenchStore.setState({
    curfew: { enabled: false, timeHHMM: '23:30', resumeHHMM: '07:30' },
    wsConnected: true,
    hubReachable: true,
  });
});

describe('Wave 3B UI: mid-turn busReply, ReactionBar, GoalTrailPanel, RolloverDivider, and 14px empty ring', () => {
  it('renders independent busReply bubble, merged chunk data-event-ids, reuses actionId on transient failure, and retires stale actionId after WS commit + undo', async () => {
    const segs = buildSegments([
      {
        seq: 1,
        eventId: 'evt_th_1',
        streamId: 'task:tsk_1',
        projectId: '_pa',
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
        projectId: '_pa',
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
        projectId: '_pa',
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
        projectId: '_pa',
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

    const makeReactions = (humanThumbActive) =>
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
          payload: { targetId: 'evt_final_prose', emoji: '👀', active: true, sender: 'agent' },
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
      ]);

    const view = mountWithQuery(
      createElement(Segments, {
        segs,
        live: false,
        taskId: 'tsk_1',
        reactions: makeReactions(undefined),
        onJumpToAnchor: onJump,
        jumpFallbackByEventId: { evt_bus_mid: 'human:owner: 原始跨目录提问摘要' },
      }),
    );

    try {
      expect(view.container.querySelectorAll('.bus-reply-bubble')).toHaveLength(1);
      expect(view.container.textContent).toContain('中途阶段播报');
      expect(view.container.textContent).toContain('原始跨目录提问摘要');

      // Merged prose row exposes data-event-ids covering non-initial chunk
      const mergedProseNode = view.container.querySelector('[data-event-id="evt_final_prose"]');
      expect(mergedProseNode?.getAttribute('data-event-ids')).toBe('evt_final_prose evt_final_prose_chunk2');

      const anchorBtn = view.container.querySelector('.bus-reply-anchor');
      expect(anchorBtn).toBeTruthy();
      act(() => anchorBtn.click());
      expect(onJump).toHaveBeenCalledWith('msg_orig_9', 'evt_bus_mid');

      // Agent reverse reaction badge renders on final prose ReactionBar
      expect(view.container.querySelectorAll('.react-chip.has-agent').length).toBeGreaterThan(0);

      // 1. Click 👍 on busReply: fails before commit -> rolls back optimistic state; retry reuses actionId
      const thumbBtn = view.container.querySelector('.bus-reply-seg .react-chip');
      expect(thumbBtn).toBeTruthy();
      await act(async () => {
        thumbBtn.click();
      });
      expect(calls).toHaveLength(1);
      const firstActionId = calls[0].actionId;
      expect(thumbBtn.classList.contains('is-active')).toBe(false);

      // Simulate lost HTTP response where WS actually delivered the add (humanThumbActive=true), then user undoes and re-adds!
      view.rerender(
        createElement(Segments, {
          segs,
          live: false,
          taskId: 'tsk_1',
          reactions: makeReactions(true),
          onJumpToAnchor: onJump,
        }),
      );
      expect(thumbBtn.classList.contains('is-active')).toBe(true);

      // Undo succeeds
      shouldFail = false;
      await act(async () => {
        thumbBtn.click();
      });
      expect(calls).toHaveLength(2);
      expect(calls[1].active).toBe(false);

      view.rerender(
        createElement(Segments, {
          segs,
          live: false,
          taskId: 'tsk_1',
          reactions: makeReactions(false),
          onJumpToAnchor: onJump,
        }),
      );

      // Second add MUST NOT reuse the retired firstActionId!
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

  it('disables ReactionBar when workspace-scoped backplane query reports busStatus.enabled=false and hydrates paginated raw events cleanly', async () => {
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

    const segs = buildSegments([
      {
        seq: 1,
        eventId: 'evt_p1',
        streamId: 'task:tsk_2',
        projectId: 'orbit',
        taskId: 'tsk_2',
        attemptId: 'att_1',
        actorKind: 'agent',
        actorId: 'agy',
        kind: 'acp.message_batch',
        visibility: 'raw_acp',
        payload: { text: '测试禁用总线按钮态' },
        createdAt: 1000,
      },
    ]);

    const view = mountWithQuery(
      createElement(Segments, {
        segs,
        live: false,
        taskId: 'tsk_2',
      }),
      qc,
    );

    try {
      const chip = view.container.querySelector('.react-chip');
      expect(chip?.hasAttribute('disabled')).toBe(true);
      expect(chip?.getAttribute('title')).toContain('会话总线未启用');

      // Verify paginated hydrateAttemptRawUntilEvent merges pages past 500 frames and preserves concurrent WS frames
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

  it('renders GoalTrailPanel transitions, RolloverDivider node details with <= 6 tags, and 14px empty context ring + —', async () => {
    const preview = createPreviewApi(Date.UTC(2026, 11, 15, 2, 48));
    vi.spyOn(api, 'getTaskGoals').mockImplementation((id) => preview.getTaskGoals(id));
    vi.spyOn(api, 'updateTaskGoals').mockImplementation((id, req) => preview.updateTaskGoals(id, req));

    const view = mountWithQuery(
      createElement(
        'div',
        null,
        createElement(GoalTrailPanel, { taskId: 'lunar' }),
        createElement(RolloverDivider, {
          item: {
            runId: 'rov_w3b',
            trigger: 'manual',
            status: 'done',
            generation: 2,
            title: '完成协议与存储换代',
            tags: ['Orbit', 'orbit', 'ADE', 'Wave3B', 'T5', 'T6', 'T7', 'T8'],
            summary: '保留活跃目标并切换到第 2 代实例。',
            usedBefore: 160_000,
            usedAfter: 12_000,
            anchorCreatedAt: 1000,
            updatedAt: 2000,
            lastSeq: 5,
          },
        }),
        createElement(Composer, {
          task: {
            taskId: 'lunar',
            projectId: 'orbit',
            title: 'Session',
            goal: 'Goal',
            requiredCapability: 'code',
            preferredAdapter: 'agy',
            state: 'in_review',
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
          members: [],
          editing: null,
          onEditDone: () => {},
          contextUsage: null,
        }),
      ),
    );

    try {
      await vi.waitFor(() => {
        expect(view.container.textContent).toContain('切换网络时，让我能接着读刚才的内容。');
      });

      const dividerBtn = view.container.querySelector('.rollover-label.is-clickable');
      expect(dividerBtn).toBeTruthy();
      act(() => dividerBtn.click());
      expect(view.container.textContent).toContain('保留活跃目标并切换到第 2 代实例。');
      expect(view.container.querySelectorAll('.rollover-detail .h8-tag')).toHaveLength(6);

      const telBtn = view.container.querySelector('.tel-btn');
      expect(telBtn?.getAttribute('data-tel-mode')).toBe('context');
      expect(telBtn?.querySelector('svg')?.getAttribute('viewBox')).toBe('0 0 14 14');
      expect(telBtn?.textContent).toBe('—');
    } finally {
      view.unmount();
    }
  });

  it('keeps Wave 3B preview methods 100% network-zero under ?preview=1', async () => {
    const net = vi.spyOn(globalThis, 'fetch');
    const live = { ...api };
    try {
      installPreviewApi();
      const goals = await api.getTaskGoals('hebi8');
      expect(goals.activeGoalId).toBeTruthy();
      const pivoted = await api.updateTaskGoals('hebi8', { action: 'pivot', title: '核对折叠圆环与表态预览' });
      expect(pivoted.goalTrail.at(-1)?.title).toBe('核对折叠圆环与表态预览');
      const r1 = await api.postTaskReaction('hebi8', {
        targetId: 'event-1',
        emoji: '👍',
        active: true,
        actionId: 'prev-act-1',
      });
      const r2 = await api.postTaskReaction('hebi8', {
        targetId: 'event-1',
        emoji: '👍',
        active: true,
        actionId: 'prev-act-1',
      });
      expect(r1.deduplicated).toBe(false);
      expect(r2.deduplicated).toBe(true);
      await api.foldHebi8();
      expect((await api.getTaskTimeline('hebi8')).contextUsage).toBeNull();
      expect(net).not.toHaveBeenCalled();
    } finally {
      Object.assign(api, live);
    }
  });

  it('scopes ReactionBar bus freshness to active workspace, retains latch across stale cache, and recovers on newer bootstrap or backplane', async () => {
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

    // Foreign workspace has an enabled backplane, and active workspace has an OLDER stale enabled backplane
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
    // Newer bootstrap says busEnabled=false -> MUST override stale enabled backplane & ignore foreign workspace!
    qc.setQueryData(['bootstrap'], activeBoot, { updatedAt: 2_000 });

    const segs = buildSegments([
      {
        seq: 1,
        eventId: 'evt_r2_p1',
        streamId: 'task:tsk_r2',
        projectId: 'orbit',
        taskId: 'tsk_r2',
        attemptId: 'att_r2',
        actorKind: 'agent',
        actorId: 'agy',
        kind: 'acp.message_batch',
        visibility: 'raw_acp',
        payload: { text: '测试工作区总线新鲜度与锁存恢复' },
        createdAt: 1000,
      },
    ]);

    const view = mountWithQuery(
      createElement(Segments, { segs, live: false, taskId: 'tsk_r2' }),
      qc,
    );
    try {
      const chip = view.container.querySelector('.react-chip');
      expect(chip?.hasAttribute('disabled')).toBe(true);

      // Newer bootstrap reports busEnabled=true -> enables chip
      act(() => {
        qc.setQueryData(['bootstrap'], { ...activeBoot, busEnabled: true }, { updatedAt: 3_000 });
      });
      expect(chip?.hasAttribute('disabled')).toBe(false);

      // Post reaction hits ERR_BUS_UNAVAILABLE -> latches disabled despite existing enabled cache entries!
      const { ApiError } = await import('../src/lib/api');
      vi.spyOn(api, 'postTaskReaction').mockRejectedValueOnce(
        new ApiError(503, 'ERR_BUS_UNAVAILABLE', 'bus unavailable'),
      );
      await act(async () => {
        chip.click();
      });
      expect(chip?.hasAttribute('disabled')).toBe(true);

      // Bootstrap-only recovery (newer positive bootstrap observation without backplane) clears the latch!
      act(() => {
        qc.setQueryData(['bootstrap'], { ...activeBoot, busEnabled: true }, { updatedAt: 4_000 });
      });
      expect(chip?.hasAttribute('disabled')).toBe(false);
    } finally {
      view.unmount();
    }
  });

  it('rejects stale GoalTrailPanel pivot submission when active goal changed remotely while form was open', async () => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
    });
    vi.spyOn(api, 'getTaskGoals').mockResolvedValue({
      activeGoalId: 'goal_a',
      goalTrail: [
        {
          id: 'goal_a',
          title: '目标 A',
          state: 'active',
          updatedAt: 1000,
        },
      ],
    });
    const updateSpy = vi.spyOn(api, 'updateTaskGoals').mockResolvedValue({
      activeGoalId: 'goal_c',
      goalTrail: [],
    });

    const view = mountWithQuery(
      createElement(GoalTrailPanel, { taskId: 'tsk_pivot', defaultOpen: true }),
      qc,
    );
    try {
      await vi.waitFor(() => {
        expect(view.container.textContent).toContain('目标 A');
      });

      const buttons = [...view.container.querySelectorAll('button')];
      const pivotBtn = buttons.find((b) => b.textContent?.trim() === '转向');
      expect(pivotBtn).toBeTruthy();
      await act(async () => {
        pivotBtn.click();
      });

      const input = view.container.querySelector('input[aria-label="转向后的新目标标题"]');
      expect(input).toBeTruthy();
      await act(async () => {
        Object.getOwnPropertyDescriptor(Object.getPrototypeOf(input), 'value').set.call(input, '本想从 A 转向的目标');
        input.dispatchEvent(new Event('input', { bubbles: true }));
      });

      // Another device parks Goal A (or activates Goal B) while pivot form is open!
      await act(async () => {
        qc.setQueryData(['task-goals', 'tsk_pivot'], {
          activeGoalId: 'goal_b',
          goalTrail: [
            { id: 'goal_a', title: '目标 A', state: 'parked', updatedAt: 1500 },
            { id: 'goal_b', title: '远端新目标 B', state: 'active', updatedAt: 1600 },
          ],
        });
      });
      await vi.waitFor(() => {
        expect(view.container.textContent).toContain('远端新目标 B');
      });

      const form = view.container.querySelector('form.goal-trail-form');
      const submitBtn = view.container.querySelector('form.goal-trail-form button[type="submit"]');
      expect(form).toBeTruthy();
      expect(submitBtn?.disabled).toBe(false);
      await act(async () => {
        form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
      });

      // MUST NOT mutate Goal B or fall back to action='start'!
      expect(updateSpy).not.toHaveBeenCalled();
      expect(view.container.querySelector('form.goal-trail-form')).toBeNull();
    } finally {
      view.unmount();
    }
  });

  it('allocates fresh milestone batch groups by default, invalidates task-goals on attempt.started, and disables reaction chips on archived sessions', async () => {
    // 1. collectInvalidations refreshes task-goals on attempt.started (for fork_new_session goal parking)
    const invKeys = collectInvalidations([
      { kind: 'attempt.started', taskId: 'tsk_reset', attemptId: 'att_new', projectId: 'orbit', payload: {} },
    ]);
    expect(invKeys).toContainEqual(['task-goals', 'tsk_reset']);

    // 2. ChildTaskForm generates a fresh batch group when input is left blank (ignoring failed/settled sibling batches),
    // and only joins an active in-flight batch when explicitly selected.
    const preview = createPreviewApi();
    const boot = await preview.bootstrap();
    const parentTask = {
      taskId: 'tsk_parent_m',
      projectId: boot.projects.find((p) => !p.projectId.startsWith('_')).projectId,
      title: 'Parent Task',
      goal: 'Coordinate',
      state: 'running',
      createdAt: 1000,
      updatedAt: 1000,
    };
    const siblings = [
      {
        taskId: 'tsk_sib_failed',
        parentTaskId: parentTask.taskId,
        projectId: parentTask.projectId,
        title: 'Old Failed Batch Sibling',
        goal: 'Old failed batch',
        state: 'failed',
        settlePolicy: 'barrier',
        barrierGroup: 'batch-failed-old',
        createdAt: 1000,
        updatedAt: 1100,
      },
      {
        taskId: 'tsk_sib_live',
        parentTaskId: parentTask.taskId,
        projectId: parentTask.projectId,
        title: 'Live Batch Sibling',
        goal: 'Running batch',
        state: 'running',
        activeAttemptId: 'att_live_1',
        settlePolicy: 'barrier',
        barrierGroup: 'batch-active-live',
        createdAt: 1200,
        updatedAt: 1300,
      },
    ];
    const spawnedBodies = [];
    vi.spyOn(api, 'spawnChild').mockImplementation(async (_pid, body) => {
      spawnedBodies.push(body);
      return { task: { ...parentTask, taskId: `tsk_new_${spawnedBodies.length}` } };
    });

    const formView = mountWithQuery(
      createElement(ChildTaskForm, {
        boot,
        parent: parentTask,
        siblings,
        gates: [],
        readOnly: false,
        onClose: () => {},
      }),
    );
    try {
      const goalBox = formView.container.querySelector('textarea[aria-label="子会话目标"]');
      const milestoneCheckbox = formView.container.querySelector('.child-milestone-toggle input[type="checkbox"]');
      await act(async () => {
        Object.getOwnPropertyDescriptor(Object.getPrototypeOf(goalBox), 'value').set.call(goalBox, '独立新批次任务');
        goalBox.dispatchEvent(new Event('input', { bubbles: true }));
        milestoneCheckbox.click();
      });
      // Failed batch MUST NOT appear in quick-join suggestions; active batch MUST appear
      const quickJoinText = formView.container.querySelector('[aria-label="可加入的进行中批次"]')?.textContent ?? '';
      expect(quickJoinText).not.toContain('batch-failed-old');
      expect(quickJoinText).toContain('batch-active-live');

      // Submit with blank batch input -> fresh group generated (neither batch-failed-old nor batch-active-live)!
      const formEl = formView.container.querySelector('form.child-form');
      await act(async () => {
        formEl.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
      });
      expect(spawnedBodies).toHaveLength(1);
      expect(spawnedBodies[0].settlePolicy).toBe('barrier');
      expect(spawnedBodies[0].barrierGroup).toMatch(/^milestone-/);
      expect(spawnedBodies[0].barrierGroup).not.toBe('batch-failed-old');
      expect(spawnedBodies[0].barrierGroup).not.toBe('batch-active-live');

      // Explicit click on quick-join button -> joins batch-active-live!
      const joinBtn = [...formView.container.querySelectorAll('[aria-label="可加入的进行中批次"] button')].find((b) =>
        b.textContent?.includes('batch-active-live'),
      );
      await act(async () => {
        joinBtn.click();
      });
      await act(async () => {
        formEl.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
      });
      expect(spawnedBodies).toHaveLength(2);
      expect(spawnedBodies[1].barrierGroup).toBe('batch-active-live');
    } finally {
      formView.unmount();
    }

    // 3. Turn propagates archivedAt to Segments so reaction chips are disabled on archived sessions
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
        ...parentTask,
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
          promptText: '测试归档只读反应栏',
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
      const chips = [...turnView.container.querySelectorAll('.react-chip')];
      expect(chips.length).toBeGreaterThan(0);
      expect(chips.every((c) => c.hasAttribute('disabled'))).toBe(true);
    } finally {
      turnView.unmount();
    }
  });
});
