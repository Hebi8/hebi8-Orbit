// @vitest-environment happy-dom
globalThis.IS_REACT_ACT_ENVIRONMENT = true;
import { act, createElement } from 'react';
import { QueryClient } from '@tanstack/react-query';
import { expect, it, vi } from 'vitest';
import { GoalTrailPanel } from '../src/components/GoalTrailPanel';
import { collectInvalidations } from '../src/hooks/useRealtimeSync';
import { api } from '../src/lib/api';
import { createPreviewApi, installPreviewApi } from '../src/preview/api';
import { Composer } from '../src/session/Composer';
import { RolloverDivider } from '../src/session/RolloverDivider';
import { mountWithQuery } from './support/queryView.mjs';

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
          tags: ['Orbit', 'orbit', 'ADE', 'Writing', 'T5', 'T6', 'T7', 'T8'],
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

it('keeps goal, reaction and fold previews offline', async () => {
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

it('invalidates goals on a new attempt', () => {
  // 1. collectInvalidations refreshes task-goals on attempt.started (for fork_new_session goal parking)
  const invKeys = collectInvalidations([
    { kind: 'attempt.started', taskId: 'tsk_reset', attemptId: 'att_new', projectId: 'orbit', payload: {} },
  ]);
  expect(invKeys).toContainEqual(['task-goals', 'tsk_reset']);
});
