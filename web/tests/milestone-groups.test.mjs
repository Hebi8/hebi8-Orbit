// @vitest-environment happy-dom
globalThis.IS_REACT_ACT_ENVIRONMENT = true;
import { act, createElement } from 'react';
import { expect, it, vi } from 'vitest';
import { api } from '../src/lib/api';
import { createPreviewApi } from '../src/preview/api';
import { ChildTaskForm } from '../src/session/ChildTaskForm';
import {
  buildMilestoneWakeGateFacts,
  buildSiblingMilestoneBatchPreset,
  clampNodeTags,
  correlateSegmentsForGoal,
} from '../src/session/milestonePreset';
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

it('correlates Hebi8 segments by goal active intervals and enforces tag/barrier milestone presets', () => {
  const mkSeg = (id, seq, fromMs, toMs) => ({
    v: 1,
    id,
    kind: 'segment',
    seq,
    coversFrom: new Date(fromMs).toISOString(),
    coversTo: new Date(toMs).toISOString(),
    coversFromMs: fromMs,
    coversToMs: toMs,
    level: 0,
    title: id,
    summaryQuality: 'llm',
    createdAt: new Date(toMs).toISOString(),
    createdAtMs: toMs,
  });
  const segs = [
    mkSeg('seg_1', 1, 1000, 2000),
    mkSeg('seg_2', 2, 2500, 3500),
    mkSeg('seg_3', 3, 4000, 5000),
    mkSeg('seg_4', 4, 5500, 6500),
  ];

  expect(
    correlateSegmentsForGoal(
      { id: 'goal_late', title: 'Late', state: 'active', updatedAt: 7000, startSeq: 90, activeIntervals: [{ fromSeq: 90, fromMs: 7000 }] },
      segs,
    ),
  ).toEqual([]);
  expect(
    correlateSegmentsForGoal(
      { id: 'goal_span', title: 'Long', state: 'done', updatedAt: 6600, startSeq: 1, endSeq: 80, activeIntervals: [{ fromSeq: 1, toSeq: 80, fromMs: 900, toMs: 6600 }] },
      segs,
    ),
  ).toEqual(['seg_1', 'seg_2', 'seg_3', 'seg_4']);
  expect(
    correlateSegmentsForGoal(
      {
        id: 'goal_resumed', title: 'Resumed', state: 'active', updatedAt: 5600, startSeq: 1,
        activeIntervals: [{ fromSeq: 1, toSeq: 20, fromMs: 900, toMs: 2100 }, { fromSeq: 60, fromMs: 5600 }],
      },
      segs,
    ),
  ).toEqual(['seg_1', 'seg_4']);

  expect(clampNodeTags(['#Orbit', 'orbit', 'ADE', 'Writing', 'bus', 'goals', 'ring', 'overflow'])).toEqual([
    'Orbit', 'ADE', 'Writing', 'bus', 'goals', 'ring',
  ]);
  expect(buildMilestoneWakeGateFacts('tsk_worker_1', true)).toEqual([
    'task:tsk_worker_1=succeeded',
    'review:tsk_worker_1=approved',
  ]);
  expect(buildMilestoneWakeGateFacts('task:tsk_worker_1', false)).toEqual(['task:tsk_worker_1=succeeded']);
  expect(buildSiblingMilestoneBatchPreset('grp_ms_1')).toEqual({
    settlePolicy: 'barrier',
    barrierGroup: 'grp_ms_1',
    notifyParent: true,
  });
});
