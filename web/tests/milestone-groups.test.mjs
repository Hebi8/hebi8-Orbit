// @vitest-environment happy-dom
globalThis.IS_REACT_ACT_ENVIRONMENT = true;
import { act, createElement } from 'react';
import { expect, it, vi } from 'vitest';
import { api } from '../src/lib/api';
import { createPreviewApi } from '../src/preview/api';
import { ChildTaskForm } from '../src/session/ChildTaskForm';
import { mountWithQuery } from './support/queryView.mjs';

it('creates independent milestone batches unless an active group is selected', async () => {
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
});
