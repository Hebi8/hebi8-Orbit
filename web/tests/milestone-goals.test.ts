import assert from 'node:assert/strict';
import test from 'node:test';
import type { GoalEntry, Hebi8LineNode, SessionRolloverRunView } from '../src/generated/protocol.ts';
import {
  buildMilestoneWakeGateFacts,
  buildSiblingMilestoneBatchPreset,
  clampNodeTags,
  correlateSegmentsForGoal,
} from '../src/session/milestonePreset.ts';

test('correlateSegmentsForGoal matches exact active intervals across Hebi8 segments and linear rollover covered work', () => {
  const mkSeg = (id: string, seq: number, fromMs: number, toMs: number): Hebi8LineNode => ({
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

  const segs: Hebi8LineNode[] = [
    mkSeg('seg_1', 1, 1000, 2000),
    mkSeg('seg_2', 2, 2500, 3500),
    mkSeg('seg_3', 3, 4000, 5000),
    mkSeg('seg_4', 4, 5500, 6500),
  ];

  const lateActiveGoal: GoalEntry = {
    id: 'goal_late',
    title: 'New goal after folds',
    state: 'active',
    updatedAt: 7000,
    startSeq: 90,
    activeIntervals: [{ fromSeq: 90, fromMs: 7000 }],
  };
  assert.deepEqual(correlateSegmentsForGoal(lateActiveGoal, segs, []), []);

  const multiSpanGoal: GoalEntry = {
    id: 'goal_span',
    title: 'Long goal',
    state: 'done',
    updatedAt: 6600,
    startSeq: 1,
    endSeq: 80,
    activeIntervals: [{ fromSeq: 1, toSeq: 80, fromMs: 900, toMs: 6600 }],
  };
  assert.deepEqual(correlateSegmentsForGoal(multiSpanGoal, segs, []), ['seg_1', 'seg_2', 'seg_3', 'seg_4']);

  const resumedGoal: GoalEntry = {
    id: 'goal_resumed',
    title: 'Paused and resumed',
    state: 'active',
    updatedAt: 5600,
    startSeq: 1,
    activeIntervals: [
      { fromSeq: 1, toSeq: 20, fromMs: 900, toMs: 2100 },
      { fromSeq: 60, fromMs: 5600 },
    ],
  };
  assert.deepEqual(correlateSegmentsForGoal(resumedGoal, segs, []), ['seg_1', 'seg_4']);

  const runs: SessionRolloverRunView[] = [
    {
      runId: 'rov_1',
      trigger: 'auto',
      status: 'done',
      generation: 2,
      nodeId: 'n_0002',
      anchorCreatedAt: 2200,
      updatedAt: 2300,
      firstSeq: 25,
      lastSeq: 27,
    },
    {
      runId: 'rov_2',
      trigger: 'auto',
      status: 'done',
      generation: 3,
      nodeId: 'n_0003',
      anchorCreatedAt: 5200,
      updatedAt: 5300,
      firstSeq: 55,
      lastSeq: 57,
    },
    {
      runId: 'rov_3',
      trigger: 'manual',
      status: 'done',
      generation: 4,
      nodeId: 'n_0004',
      anchorCreatedAt: 6800,
      updatedAt: 6900,
      firstSeq: 85,
      lastSeq: 87,
    },
  ];
  assert.deepEqual(correlateSegmentsForGoal(lateActiveGoal, [], runs), []);
  assert.deepEqual(correlateSegmentsForGoal(resumedGoal, [], runs), ['n_0002', 'n_0004']);

  // Intervening explicit session reset (/reset) between n_0002 (lastSeq 27) and n_0003 (coveredFromSeq 42..54):
  // pre-reset goal active only during seq 30..38 MUST NOT correlate with post-reset rollover n_0003!
  const preResetOnlyGoal: GoalEntry = {
    id: 'goal_pre_reset',
    title: 'Before /reset',
    state: 'parked',
    updatedAt: 3600,
    startSeq: 30,
    endSeq: 38,
    activeIntervals: [{ fromSeq: 30, toSeq: 38, fromMs: 3100, toMs: 3600 }],
  };
  const postResetGoal: GoalEntry = {
    id: 'goal_post_reset',
    title: 'After /reset',
    state: 'active',
    updatedAt: 4500,
    startSeq: 44,
    activeIntervals: [{ fromSeq: 44, fromMs: 4500 }],
  };
  const runsWithReset: SessionRolloverRunView[] = [
    {
      runId: 'rov_before_reset',
      trigger: 'auto',
      status: 'done',
      generation: 2,
      nodeId: 'n_0002',
      anchorCreatedAt: 2200,
      updatedAt: 2300,
      firstSeq: 25,
      lastSeq: 27,
      coveredFromSeq: 1,
      coveredToSeq: 24,
    },
    {
      runId: 'rov_after_reset',
      trigger: 'manual',
      status: 'done',
      generation: 3,
      nodeId: 'n_0003',
      anchorCreatedAt: 5200,
      updatedAt: 5300,
      firstSeq: 55,
      lastSeq: 57,
      coveredFromSeq: 42,
      coveredToSeq: 54,
    },
  ];
  assert.deepEqual(correlateSegmentsForGoal(preResetOnlyGoal, [], runsWithReset), []);
  assert.deepEqual(correlateSegmentsForGoal(postResetGoal, [], runsWithReset), ['n_0003']);
});

test('clampNodeTags and milestone presets enforce <= 6 deduplicated tags and non-polling barrier/gate contracts', () => {
  assert.deepEqual(
    clampNodeTags(['#Orbit', 'orbit', 'ADE', 'Writing', 'bus', 'goals', 'ring', 'overflow']),
    ['Orbit', 'ADE', 'Writing', 'bus', 'goals', 'ring'],
  );
  assert.deepEqual(buildMilestoneWakeGateFacts('tsk_worker_1', true), [
    'task:tsk_worker_1=succeeded',
    'review:tsk_worker_1=approved',
  ]);
  assert.deepEqual(buildMilestoneWakeGateFacts('task:tsk_worker_1', false), [
    'task:tsk_worker_1=succeeded',
  ]);
  const sib = buildSiblingMilestoneBatchPreset('grp_ms_1');
  assert.deepEqual(sib, {
    settlePolicy: 'barrier',
    barrierGroup: 'grp_ms_1',
    notifyParent: true,
  });
});
