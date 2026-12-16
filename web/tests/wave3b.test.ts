import assert from 'node:assert/strict';
import test from 'node:test';
import type { EventRecord, GoalEntry, Hebi8LineNode, SessionRolloverRunView, TaskTimelineResponse } from '../src/generated/protocol.ts';
import {
  applyHebi8FoldToTimelineCache,
  applyRolloverEventToTimelineCache,
  resolveActiveGenerationContextUsage,
} from '../src/lib/contextUsage.ts';
import { aggregateReactions, buildSegments } from '../src/lib/segments.ts';
import {
  buildMilestoneWakeGateFacts,
  buildSiblingMilestoneBatchPreset,
  clampNodeTags,
  correlateSegmentsForGoal,
} from '../src/session/milestonePreset.ts';

function makeRawEvent(
  seq: number,
  eventId: string,
  kind: EventRecord['kind'],
  payload: Record<string, unknown>,
  createdAt = 1_700_000_000_000 + seq * 1000,
): EventRecord {
  return {
    seq,
    eventId,
    streamId: 'task:tsk_w3b',
    projectId: '_pa',
    taskId: 'tsk_w3b',
    attemptId: 'att_1',
    actorKind: 'agent',
    actorId: 'agy',
    kind,
    visibility: 'raw_acp',
    payload,
    createdAt,
  };
}

test('buildSegments separates mid-turn bus_say into independent chronological busReply deduplicated by eventId and tracks merged prose chunk eventIds', () => {
  const events: EventRecord[] = [
    makeRawEvent(3, 'evt_bus_1', 'acp.message_batch', {
      text: '中途先报个进度：索引已扫完。\n\n',
      source: 'bus_say',
      replyTo: 'msg_ref_42',
    }),
    makeRawEvent(1, 'evt_th_1', 'acp.thought_batch', { text: '先检查工作树与协议边界。' }),
    makeRawEvent(2, 'evt_tc_1', 'acp.tool_call', {
      toolCallId: 'tc_1',
      name: 'read',
      title: 'internal/hub/server.go',
      status: 'completed',
    }),
    makeRawEvent(3, 'evt_bus_1', 'acp.message_batch', {
      text: '中途先报个进度：索引已扫完。\n\n',
      source: 'bus_say',
      replyTo: 'msg_ref_42',
    }),
    makeRawEvent(4, 'evt_tc_2', 'acp.tool_call', {
      toolCallId: 'tc_2',
      name: 'edit',
      title: 'internal/hub/bus_handlers.go',
      status: 'completed',
    }),
    makeRawEvent(5, 'evt_prose_a', 'acp.message_batch', { text: '第一段正式回复。' }),
    makeRawEvent(6, 'evt_prose_b', 'acp.message_batch', { text: '补充结论。' }),
    makeRawEvent(7, 'evt_bus_2', 'acp.message_batch', {
      text: '第二条中途插话。\n\n',
      source: 'bus_say',
    }),
    makeRawEvent(8, 'evt_prose_c', 'acp.message_batch', { text: '收尾段落。' }),
  ];

  const segs = buildSegments(events);
  assert.deepEqual(
    segs.map((s) => s.kind),
    ['work', 'busReply', 'work', 'msg', 'busReply', 'msg'],
  );

  const allTools = segs
    .filter((s): s is Extract<(typeof segs)[number], { kind: 'work' }> => s.kind === 'work')
    .flatMap((s) => s.items.filter((i) => i.kind === 'tool'));
  assert.equal(allTools.length, 2);

  const b1 = segs[1];
  assert.equal(b1.kind, 'busReply');
  assert.equal(b1.eventId, 'evt_bus_1');
  assert.equal(b1.replyTo, 'msg_ref_42');
  assert.equal(b1.text, '中途先报个进度：索引已扫完。');

  const m1 = segs[3];
  assert.equal(m1.kind, 'msg');
  assert.equal(m1.targetId, 'evt_prose_a');
  assert.deepEqual(m1.eventIds, ['evt_prose_a', 'evt_prose_b']);
  assert.equal(m1.text, '第一段正式回复。补充结论。');

  const m2 = segs[5];
  assert.equal(m2.kind, 'msg');
  assert.equal(m2.targetId, 'evt_prose_c');
  assert.deepEqual(m2.eventIds, ['evt_prose_c']);
  assert.equal(m2.text, '收尾段落。');
});

test('aggregateReactions tracks latest (targetId, sender, emoji) state by seq including human undo and agent reverse reaction', () => {
  const mkReact = (seq: number, payload: Record<string, unknown>): EventRecord => ({
    seq,
    eventId: `ev_r_${seq}`,
    streamId: 'task:tsk_1',
    projectId: 'orbit',
    taskId: 'tsk_1',
    actorKind: payload.sender === 'agent' ? 'agent' : 'human',
    actorId: 'owner',
    kind: 'bus.reaction',
    visibility: 'timeline',
    payload,
    createdAt: 1000 + seq,
  });

  const map = aggregateReactions([
    mkReact(10, { targetId: 'evt_1', emoji: '👍', active: true, sender: 'human', actionId: 'a1' }),
    mkReact(12, { targetId: 'evt_1', emoji: '👀', active: true, sender: 'agent', replyToMsgId: 'm1' }),
    mkReact(9, { targetId: 'evt_1', emoji: '👍', active: false, sender: 'human', actionId: 'a0_older_seq' }),
    mkReact(15, { targetId: 'evt_1', emoji: '❌', active: true, sender: 'human', actionId: 'a2' }),
    mkReact(18, { targetId: 'evt_1', emoji: '❌', active: false, sender: 'human', actionId: 'a3_undo' }),
  ]);

  const summary = map.get('evt_1');
  assert.ok(summary);
  assert.deepEqual(summary.humanActive, ['👍']);
  assert.deepEqual(summary.agentActive, ['👀']);
});

test('ContextUsage generation sync resets only on fold or done :renew, honors snapshotSeq watermarks, and suppresses stale pre-cutoff usage', () => {
  const baseTl: TaskTimelineResponse = {
    task: {
      taskId: 'tsk_1',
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
    attempts: [],
    deliveries: [],
    annotations: [],
    approvals: [],
    pendingInputs: [],
    events: [],
    boardMembers: [],
    sources: [],
    contextUsage: { used: 120_000, size: 200_000, updatedAt: 5000 },
    rollover: { generation: 1, pendingSwitch: false },
  };

  for (const status of ['sealing', 'sealed', 'switching', 'failed', 'interrupted'] as const) {
    const ev = makeRawEvent(
      20,
      `ev_${status}`,
      'session.rollover',
      {
        runId: 'rov_1',
        trigger: 'manual',
        status,
        generation: 2,
      },
      6000,
    );
    ev.visibility = 'timeline';
    const res = applyRolloverEventToTimelineCache(baseTl, ev);
    assert.equal(res.switchedGeneration, false);
    assert.deepEqual(res.next?.contextUsage, baseTl.contextUsage);
    assert.equal(res.next?.rollover?.generation, 1);
  }

  const doneEv = makeRawEvent(
    25,
    'ev_done',
    'session.rollover',
    {
      runId: 'rov_1',
      trigger: 'manual',
      status: 'done',
      generation: 2,
    },
    7000,
  );
  doneEv.visibility = 'timeline';
  const afterRenew = applyRolloverEventToTimelineCache({ ...baseTl, snapshotSeq: 20 }, doneEv);
  assert.equal(afterRenew.switchedGeneration, true);
  assert.equal(afterRenew.next?.contextUsage, null);
  assert.equal(afterRenew.next?.rollover?.generation, 2);

  const fresherSnapshot: TaskTimelineResponse = {
    ...baseTl,
    snapshotSeq: 40,
    contextUsage: { used: 22_000, size: 200_000, updatedAt: 9000 },
    rollover: { generation: 2, pendingSwitch: false, status: 'done' },
  };
  const replayRollover = applyRolloverEventToTimelineCache(fresherSnapshot, doneEv);
  assert.equal(replayRollover.switchedGeneration, false);
  assert.deepEqual(replayRollover.next?.contextUsage, fresherSnapshot.contextUsage);

  const foldEv = makeRawEvent(30, 'ev_fold_30', 'hebi8.folded', { segmentId: 'seg_1', endAttemptNo: 2 }, 7500);
  foldEv.visibility = 'timeline';
  const replayFold = applyHebi8FoldToTimelineCache(fresherSnapshot, foldEv);
  assert.deepEqual(replayFold?.contextUsage, fresherSnapshot.contextUsage);

  const withStaleUsage: TaskTimelineResponse = {
    ...baseTl,
    events: [doneEv],
    contextUsage: { used: 120_000, size: 200_000, updatedAt: 5000 },
  };
  assert.equal(resolveActiveGenerationContextUsage(withStaleUsage), null);

  const freshSample = { used: 14_000, size: 200_000, updatedAt: 8000 };
  assert.deepEqual(
    resolveActiveGenerationContextUsage({ ...withStaleUsage, contextUsage: freshSample }),
    freshSample,
  );

  const afterFold = applyHebi8FoldToTimelineCache(baseTl);
  assert.equal(afterFold?.contextUsage, null);
});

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
    clampNodeTags(['#Orbit', 'orbit', 'ADE', 'Wave3B', 'bus', 'goals', 'ring', 'overflow']),
    ['Orbit', 'ADE', 'Wave3B', 'bus', 'goals', 'ring'],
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
