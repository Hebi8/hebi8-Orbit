// @vitest-environment happy-dom
globalThis.IS_REACT_ACT_ENVIRONMENT = true;
import { act, createElement } from 'react';
import { QueryClient } from '@tanstack/react-query';
import { expect, it, vi } from 'vitest';
import { GoalTrailPanel } from '../src/components/GoalTrailPanel';
import { collectInvalidations } from '../src/hooks/useRealtimeSync';
import { api } from '../src/lib/api';
import { createPreviewApi } from '../src/preview/api';
import { mountWithQuery } from './support/queryView.mjs';
import { forbidNetwork } from './support/noNetwork.mjs';

forbidNetwork();

it('displays the current goal from the task trail', async () => {
  const preview = createPreviewApi(Date.UTC(2026, 11, 15, 2, 48));
  vi.spyOn(api, 'getTaskGoals').mockImplementation((id) => preview.getTaskGoals(id));
  const view = mountWithQuery(createElement(GoalTrailPanel, { taskId: 'lunar' }));
  try {
    await vi.waitFor(() => {
      expect(view.container.textContent).toContain('切换网络时，让我能接着读刚才的内容。');
    });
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

it('invalidates goals on a new attempt', () => {
  const invKeys = collectInvalidations([
    { kind: 'attempt.started', taskId: 'tsk_reset', attemptId: 'att_new', projectId: 'orbit', payload: {} },
  ]);
  expect(invKeys).toContainEqual(['task-goals', 'tsk_reset']);
});

it('supports collapsed-header quick start and pivot with IME guard and read-only disabling', async () => {
  let trailState = { activeGoalId: '', goalTrail: [] };
  vi.spyOn(api, 'getTaskGoals').mockImplementation(async () => trailState);
  const updateSpy = vi.spyOn(api, 'updateTaskGoals').mockImplementation(async (_id, req) => {
    trailState = req.action === 'start'
      ? { activeGoalId: 'goal_a', goalTrail: [{ id: 'goal_a', title: req.title, state: 'active', updatedAt: 1000 }] }
      : {
          activeGoalId: 'goal_b',
          goalTrail: [
            { id: 'goal_a', title: '打通入口闭环', state: 'pivoted', updatedAt: 1000 },
            { id: 'goal_b', title: req.title, state: 'active', previousGoalId: req.goalId, updatedAt: 2000 },
          ],
        };
    return trailState;
  });

  const view = mountWithQuery(createElement(GoalTrailPanel, { taskId: 'tsk_goal_quick' }));
  try {
    await vi.waitFor(() => expect(view.container.querySelector('.goal-trail-hd-acts button')).toBeTruthy());
    const findHdBtn = (label) => [...view.container.querySelectorAll('.goal-trail-hd-acts button')].find((b) => b.textContent?.trim() === label);
    expect(findHdBtn('转向')).toBeUndefined();

    await act(async () => findHdBtn('新目标').click());
    const startInput = view.container.querySelector('input');
    await act(async () => {
      Object.getOwnPropertyDescriptor(Object.getPrototypeOf(startInput), 'value').set.call(startInput, '  打通入口闭环  ');
      startInput.dispatchEvent(new Event('input', { bubbles: true }));
      startInput.dispatchEvent(new Event('compositionstart', { bubbles: true }));
      startInput.dispatchEvent(new Event('compositionend', { bubbles: true }));
      const ev = new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true });
      startInput.dispatchEvent(ev);
      expect(ev.defaultPrevented).toBe(true);
    });
    expect(updateSpy).not.toHaveBeenCalled();

    await act(async () => view.container.querySelector('form.goal-trail-form').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true })));
    expect(updateSpy).toHaveBeenCalledWith('tsk_goal_quick', { action: 'start', title: '打通入口闭环' });

    await vi.waitFor(() => expect(findHdBtn('转向')).toBeTruthy());
    await act(async () => {
      view.container.querySelector('.goal-trail-toggle').click();
    });
    await act(async () => findHdBtn('转向').click());
    const pivotInput = view.container.querySelector('input');
    await act(async () => {
      Object.getOwnPropertyDescriptor(Object.getPrototypeOf(pivotInput), 'value').set.call(pivotInput, '转向后目标');
      pivotInput.dispatchEvent(new Event('input', { bubbles: true }));
      view.container.querySelector('form.goal-trail-form').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    });
    expect(updateSpy).toHaveBeenLastCalledWith('tsk_goal_quick', { action: 'pivot', goalId: 'goal_a', title: '转向后目标' });
  } finally {
    view.unmount();
  }

  const roView = mountWithQuery(createElement(GoalTrailPanel, { taskId: 'tsk_goal_quick', displayOnly: true }));
  try {
    await vi.waitFor(() => expect(roView.container.querySelectorAll('.goal-trail-hd-acts button').length).toBe(2));
    expect([...roView.container.querySelectorAll('.goal-trail-hd-acts button')].every((b) => b.disabled)).toBe(true);
  } finally {
    roView.unmount();
  }
});

it('renders pending goal proposal even when collapsed and handles confirm, dismiss, and read-only states', async () => {
  const preview = createPreviewApi(Date.UTC(2026, 11, 15, 2, 48));
  const proposed = await preview.updateTaskGoals('lunar', {
    action: 'pivot',
    title: '改为聚焦弱网恢复验证',
    propose: true,
  });
  expect(proposed.activeGoalId).toBe('goal_initial');
  expect(proposed.goalTrail).toHaveLength(1);
  expect(proposed.pendingProposal).toMatchObject({
    action: 'pivot',
    title: '改为聚焦弱网恢复验证',
    targetGoalId: 'goal_initial',
  });
  await expect(preview.updateTaskGoals('lunar', { action: 'park', propose: true }))
    .rejects.toMatchObject({ status: 400 });

  vi.spyOn(api, 'getTaskGoals').mockImplementation((id) => preview.getTaskGoals(id));
  const updateSpy = vi.spyOn(api, 'updateTaskGoals').mockImplementation((id, req) => preview.updateTaskGoals(id, req));

  const view = mountWithQuery(createElement(GoalTrailPanel, { taskId: 'lunar' }));
  try {
    await vi.waitFor(() => {
      expect(view.container.querySelector('.goal-trail-proposal')).not.toBeNull();
    });
    // Trail body stays collapsed while proposal banner is visible.
    expect(view.container.querySelector('.goal-trail-body')).toBeNull();
    expect(view.container.querySelector('.goal-trail-proposal').textContent).toContain('建议转向');
    expect(view.container.querySelector('.goal-trail-proposal').textContent).toContain('改为聚焦弱网恢复验证');

    const findPropBtn = (label) =>
      [...view.container.querySelectorAll('.goal-trail-proposal-acts button')].find((b) => b.textContent?.trim() === label);

    await act(async () => findPropBtn('忽略').click());
    expect(updateSpy).toHaveBeenCalledWith('lunar', { action: 'dismiss_proposal' });
    await vi.waitFor(() => {
      expect(view.container.querySelector('.goal-trail-proposal')).toBeNull();
    });

    // Re-propose a start proposal and confirm it.
    await preview.updateTaskGoals('lunar', { action: 'start', title: '核对桌面端热更新', propose: true });
  } finally {
    view.unmount();
  }

  const roView = mountWithQuery(createElement(GoalTrailPanel, { taskId: 'lunar', displayOnly: true }));
  try {
    await vi.waitFor(() => expect(roView.container.querySelector('.goal-trail-proposal')).not.toBeNull());
    expect([...roView.container.querySelectorAll('.goal-trail-proposal-acts button')].every((b) => b.disabled)).toBe(true);
  } finally {
    roView.unmount();
  }

  const confirmView = mountWithQuery(createElement(GoalTrailPanel, { taskId: 'lunar' }));
  try {
    await vi.waitFor(() => expect(confirmView.container.querySelector('.goal-trail-proposal')).not.toBeNull());
    expect(confirmView.container.querySelector('.goal-trail-proposal').textContent).toContain('建议新目标');
    const confirmBtn = [...confirmView.container.querySelectorAll('.goal-trail-proposal-acts button')].find((b) => b.textContent?.trim() === '确认');
    await act(async () => confirmBtn.click());
    expect(updateSpy).toHaveBeenLastCalledWith('lunar', { action: 'start', title: '核对桌面端热更新' });
    await vi.waitFor(() => {
      expect(confirmView.container.querySelector('.goal-trail-proposal')).toBeNull();
      expect(confirmView.container.querySelector('.goal-trail-cur').textContent).toBe('核对桌面端热更新');
    });
  } finally {
    confirmView.unmount();
  }
});
