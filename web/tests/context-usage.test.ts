import assert from 'node:assert/strict';
import test from 'node:test';
import type { TaskTimelineResponse } from '../src/generated/protocol.ts';
import {
  applyHebi8FoldToTimelineCache,
  applyRolloverEventToTimelineCache,
  resolveActiveGenerationContextUsage,
} from '../src/lib/contextUsage.ts';
import { makeRawEvent } from './support/rawEvent.ts';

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
