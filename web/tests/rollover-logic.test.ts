import test from 'node:test';
import assert from 'node:assert/strict';
import type { EventRecord, SessionRolloverRunView } from '../src/generated/protocol.ts';
import {
  dedupeSessionRolloverEvents,
  formatRolloverLabel,
  formatRolloverTokens,
  isSilentSessionRollover,
  resolveSessionRolloverDividers,
  shouldHideRolloverCommand,
} from '../src/session/rolloverHelpers.ts';

function makeEvent(seq: number, createdAt: number, payload: Record<string, unknown>): EventRecord {
  return {
    seq,
    eventId: `ev_${seq}`,
    streamId: 'task:tsk_1',
    projectId: '_scratch',
    taskId: 'tsk_1',
    actorKind: 'system',
    actorId: 'rollover',
    kind: 'session.rollover',
    visibility: 'timeline',
    payload,
    createdAt,
  };
}

test('dedupeSessionRolloverEvents merges lifecycle updates by runId and hides silent auto/recovery interrupts', () => {
  const events: EventRecord[] = [
    makeEvent(1, 1000, { runId: 'rov_1', trigger: 'manual', status: 'sealing', generation: 2, usedBefore: 320000 }),
    makeEvent(2, 1100, { runId: 'rov_1', trigger: 'manual', status: 'sealed', generation: 2, usedBefore: 320000 }),
    makeEvent(3, 1500, { runId: 'rov_1', trigger: 'manual', status: 'switching', generation: 2 }),
    makeEvent(4, 1600, { runId: 'rov_1', trigger: 'manual', status: 'done', generation: 2, usedAfter: 18000 }),
    makeEvent(5, 2000, { runId: 'rov_auto_int', trigger: 'auto', status: 'sealing', generation: 3 }),
    makeEvent(6, 2050, { runId: 'rov_auto_int', trigger: 'auto', status: 'interrupted', generation: 3 }),
    makeEvent(7, 2100, { runId: 'rov_rec_int', trigger: 'recovery', status: 'interrupted', generation: 3 }),
    makeEvent(8, 2200, { runId: 'rov_man_int', trigger: 'manual', status: 'interrupted', generation: 3 }),
  ];

  const deduped = dedupeSessionRolloverEvents(events);
  assert.equal(deduped.length, 2);
  assert.equal(deduped[0].runId, 'rov_1');
  assert.equal(deduped[0].status, 'done');
  assert.equal(deduped[0].generation, 2);
  assert.equal(deduped[0].usedBefore, 320000);
  assert.equal(deduped[0].usedAfter, 18000);
  assert.equal(deduped[0].anchorCreatedAt, 1000);

  assert.equal(deduped[1].runId, 'rov_man_int');
  assert.equal(deduped[1].status, 'interrupted');

  assert.equal(isSilentSessionRollover('auto', 'interrupted'), true);
  assert.equal(isSilentSessionRollover('recovery', 'interrupted'), true);
  assert.equal(isSilentSessionRollover('manual', 'interrupted'), false);
});

test('formatRolloverLabel and formatRolloverTokens produce exact Orbit v4 divider copy', () => {
  assert.equal(formatRolloverTokens(320000), '320K');
  assert.equal(formatRolloverTokens(18000), '18K');
  assert.equal(formatRolloverTokens(1200000), '1.2M');

  assert.deepEqual(formatRolloverLabel({ status: 'sealing', generation: 2 }), {
    text: '正在整理会话交接上下文…',
    meta: '',
  });
  assert.deepEqual(formatRolloverLabel({ status: 'sealed', generation: 2, usedBefore: 320000 }), {
    text: '已准备好新会话节点（下条消息自动切换）',
    meta: '320K',
  });
  assert.deepEqual(formatRolloverLabel({ status: 'switching', generation: 2 }), {
    text: '正在切换至第 2 代会话节点…',
    meta: '',
  });
  assert.deepEqual(formatRolloverLabel({ status: 'done', generation: 2, usedBefore: 320000, usedAfter: 18000 }), {
    text: '已切换新会话节点 · 第 2 代',
    meta: '320K → 18K',
  });
  assert.deepEqual(formatRolloverLabel({ status: 'failed', generation: 2 }), {
    text: '会话节点切换失败（已回退）',
    meta: '',
  });
});

test('P1 #10: resolveSessionRolloverDividers preserves historical rolloverRuns past 500-event cap and merges live events', () => {
  const historicalRuns: SessionRolloverRunView[] = [
    {
      runId: 'rov_old_1',
      trigger: 'manual',
      status: 'done',
      generation: 2,
      nodeId: 'n_0002',
      usedBefore: 310000,
      usedAfter: 14000,
      anchorCreatedAt: 1000,
      updatedAt: 1500,
      firstSeq: 12,
      lastSeq: 18,
    },
    {
      runId: 'rov_live_2',
      trigger: 'auto',
      status: 'sealing',
      generation: 3,
      nodeId: 'n_0003',
      usedBefore: 360000,
      anchorCreatedAt: 9000,
      updatedAt: 9000,
      firstSeq: 610,
      lastSeq: 610,
    },
  ];
  // Simulate a 500-event page that no longer contains rov_old_1, plus a newer WS event updating rov_live_2 -> sealed.
  const recentEvents: EventRecord[] = [
    makeEvent(612, 9100, { runId: 'rov_live_2', trigger: 'auto', status: 'sealed', generation: 3, usedBefore: 360000 }),
  ];

  const items = resolveSessionRolloverDividers(historicalRuns, recentEvents);
  assert.equal(items.length, 2);
  assert.equal(items[0].runId, 'rov_old_1');
  assert.equal(items[0].status, 'done');
  assert.equal(items[0].anchorCreatedAt, 1000);
  assert.equal(items[0].usedBefore, 310000);
  assert.equal(items[0].usedAfter, 14000);

  assert.equal(items[1].runId, 'rov_live_2');
  assert.equal(items[1].status, 'sealed');
  assert.equal(items[1].anchorCreatedAt, 9000);
  assert.equal(items[1].lastSeq, 612);
});

test('P1 #11: shouldHideRolloverCommand hides /rollover on standalone, _pa, ssh_deploy, manual, and archived sessions', () => {
  assert.equal(shouldHideRolloverCommand({ standalone: true }), true);
  assert.equal(shouldHideRolloverCommand({ isPA: true, projectId: '_pa', preferredAdapter: 'agy' }), true);
  assert.equal(shouldHideRolloverCommand({ projectId: 'demo', preferredAdapter: 'ssh_deploy' }), true);
  assert.equal(shouldHideRolloverCommand({ projectId: 'demo', preferredAdapter: 'manual' }), true);
  assert.equal(shouldHideRolloverCommand({ projectId: 'demo', preferredAdapter: 'agy', effectiveAdapter: 'ssh_deploy' }), true);
  assert.equal(shouldHideRolloverCommand({ projectId: 'demo', preferredAdapter: 'agy', archivedAt: 1700000000000 }), true);
  assert.equal(shouldHideRolloverCommand({ projectId: '_scratch', preferredAdapter: 'agy', effectiveAdapter: 'agy' }), false);
  assert.equal(shouldHideRolloverCommand({ projectId: 'demo', preferredAdapter: 'codex', effectiveAdapter: 'codex' }), false);
});
