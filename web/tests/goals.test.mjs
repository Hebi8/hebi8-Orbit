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
