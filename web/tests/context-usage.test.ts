import assert from 'node:assert/strict';
import test from 'node:test';
import type { TaskTimelineResponse } from '../src/generated/protocol.ts';
import {
  applyHebi8FoldToTimelineCache,
  resolveActiveGenerationContextUsage,
} from '../src/lib/contextUsage.ts';
import { makeRawEvent } from './support/rawEvent.ts';

test('ContextUsage resets on Hebi8 fold, honors snapshotSeq watermarks, and suppresses stale pre-fold and historical pre-rollover usage', () => {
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
  };

  // Intermediate historical rollover statuses do NOT suppress usage.
  for (const status of ['sealing', 'sealed', 'switching', 'failed', 'interrupted'] as const) {
    const ev = makeRawEvent(
      20,
      `ev_${status}`,
      'session.rollover',
      { runId: 'rov_1', status, generation: 2 },
      6000,
    );
    ev.visibility = 'timeline';
    assert.deepEqual(
      resolveActiveGenerationContextUsage({ ...baseTl, events: [ev] }),
      baseTl.contextUsage,
    );
  }

  const doneEv = makeRawEvent(
    25,
    'ev_done',
    'session.rollover',
    { runId: 'rov_1', status: 'done', generation: 2 },
    7000,
  );
  doneEv.visibility = 'timeline';

  const fresherSnapshot: TaskTimelineResponse = {
    ...baseTl,
    snapshotSeq: 40,
    contextUsage: { used: 22_000, size: 200_000, updatedAt: 9000 },
  };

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
