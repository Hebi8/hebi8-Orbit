import assert from 'node:assert/strict';
import test from 'node:test';
import {
  childSessionMark,
  collectParentSeenEntries,
  effectiveReadyWatermark,
  inboxItemsMark,
  indexInboxByTask,
  isChildFinishedForParentRead,
  rootSessionMark,
  sessionMark,
  type SeenTaskMap,
} from '../src/lib/format.ts';
import {
  SEEN_TASK_KEY_PREFIX,
  mergeSeenTaskWatermark,
  parseSeenTaskKey,
  parseSeenTaskRecord,
  persistMergedSeenTasks,
  readSeenTasksFromStorage,
  seenTaskStorageKey,
  type StorageLike,
} from '../src/lib/seenStorage.ts';

import { makeTask, makeChild, makeInbox } from './support/sessionFixtures.ts';

function createMemoryStorage(): StorageLike & { store: Map<string, string>; writeCount: number; removeCount: number } {
  const store = new Map<string, string>();
  const obj = {
    store,
    writeCount: 0,
    removeCount: 0,
    get length() {
      return store.size;
    },
    key(index: number) {
      if (index < 0 || index >= store.size) return null;
      return Array.from(store.keys())[index] ?? null;
    },
    getItem(key: string) {
      return store.get(key) ?? null;
    },
    setItem(key: string, value: string) {
      obj.writeCount += 1;
      store.set(key, value);
    },
    removeItem(key: string) {
      if (store.delete(key)) {
        obj.removeCount += 1;
      }
    },
  };
  return obj;
}

test('Hub monotonic readyVersion clears blue dot across clock skew, ignores archive/unarchive, re-lights on promote, and stays strictly idempotent', () => {
  // Even if browser clock is 5 minutes ahead of Hub and updatedAt is skewed backwards, readyVersion watermark is exact.
  const readyTask = makeTask({ taskId: 'tsk_ready', state: 'in_review', version: 4, readyVersion: 4, updatedAt: 1_700_000_000_000 });
  const deliveryInbox = [makeInbox({ inboxId: 'inb_1', taskId: 'tsk_ready', readyVersion: 5, createdAt: 1_699_999_000_000 })];

  // 1. Unseen task shows ready; watermark takes max(task.readyVersion, inbox.readyVersion)
  assert.equal(effectiveReadyWatermark(readyTask, deliveryInbox), 5);
  assert.equal(sessionMark(readyTask, deliveryInbox, {}), 'ready');

  // 2. Seen at lower readyVersion (4 < 5) still shows ready
  assert.equal(sessionMark(readyTask, deliveryInbox, { tsk_ready: 4 }), 'ready');

  // 3. Seen at exact Hub watermark (5) clears blue dot immediately
  assert.equal(sessionMark(readyTask, deliveryInbox, { tsk_ready: 5 }), null);
  assert.equal(inboxItemsMark(deliveryInbox, { tsk_ready: 5 }), null);

  // 4. Re-marking at the exact same Hub watermark is strictly idempotent (zero state mutation, zero storage write -> prevents #185 loop!)
  const storage = createMemoryStorage();
  const r1 = persistMergedSeenTasks(storage, {}, [{ taskId: 'tsk_ready', watermark: 5 }], { nowMs: 1000 });
  assert.deepEqual(r1.nextMem, { tsk_ready: 5 });
  assert.equal(r1.wroteStorage, true);
  assert.equal(storage.writeCount, 1);

  const r2 = persistMergedSeenTasks(storage, r1.nextMem!, [{ taskId: 'tsk_ready', watermark: 5 }], { nowMs: 2000 });
  assert.equal(r2.nextMem, null);
  assert.equal(r2.wroteStorage, false);
  assert.equal(storage.writeCount, 1);

  // 5. Archive -> Unarchive bumps row `version` (4 -> 6) WITHOUT changing `readyVersion` (5) -> MUST NOT re-light blue dot!
  const unarchivedTask = { ...readyTask, version: 6, readyVersion: 5 };
  assert.equal(sessionMark(unarchivedTask, [], r1.nextMem!), null);

  // 6. Plain-folder promote or new delivery bumps `readyVersion` (5 -> 6) -> blue dot re-lights immediately!
  const promotedTask = { ...unarchivedTask, version: 7, readyVersion: 6, updatedAt: 1_699_000_000_000 };
  assert.equal(sessionMark(promotedTask, [], r1.nextMem!), 'ready');

  // 7. failed / needs-you / running are NEVER cleared by seenTasks
  const hugeSeen: SeenTaskMap = {
    tsk_fail: 999_999,
    tsk_wait: 999_999,
    tsk_run: 999_999,
  };
  assert.equal(sessionMark(makeTask({ taskId: 'tsk_fail', state: 'failed', readyVersion: 2 }), [], hugeSeen), 'failed');
  assert.equal(
    sessionMark(makeTask({ taskId: 'tsk_wait', state: 'waiting_approval', readyVersion: 2 }), [], hugeSeen),
    'needs-you',
  );
  assert.equal(sessionMark(makeTask({ taskId: 'tsk_run', state: 'running', readyVersion: 2 }), [], hugeSeen), 'running');
});

test('parent read clears finished children blue dots, preserves active/approval bleed-through, and re-lights on new child readyVersion', () => {
  const parent = makeTask({ taskId: 'tsk_parent', state: 'in_review', readyVersion: 10 });
  const childDoneReview = makeTask({
    taskId: 'tsk_child_done',
    parentTaskId: 'tsk_parent',
    state: 'in_review',
    readyVersion: 7,
  });
  const childRunning = makeTask({
    taskId: 'tsk_child_run',
    parentTaskId: 'tsk_parent',
    state: 'running',
    readyVersion: 3,
  });
  const childApproval = makeTask({
    taskId: 'tsk_child_wait',
    parentTaskId: 'tsk_parent',
    state: 'waiting_approval',
    readyVersion: 4,
  });
  const childFailed = makeTask({
    taskId: 'tsk_child_fail',
    parentTaskId: 'tsk_parent',
    state: 'failed',
    readyVersion: 5,
  });

  const inboxByTask = indexInboxByTask([
    makeInbox({ inboxId: 'inb_p', taskId: 'tsk_parent', readyVersion: 10 }),
    makeInbox({ inboxId: 'inb_c1', taskId: 'tsk_child_done', readyVersion: 8 }),
    makeInbox({ inboxId: 'inb_c3', taskId: 'tsk_child_wait', category: 'approval_pending', readyVersion: 4 }),
  ]);

  assert.equal(isChildFinishedForParentRead(childDoneReview, inboxByTask.get(childDoneReview.taskId)), true);
  assert.equal(isChildFinishedForParentRead(childRunning, inboxByTask.get(childRunning.taskId)), false);
  assert.equal(isChildFinishedForParentRead(childApproval, inboxByTask.get(childApproval.taskId)), false);
  assert.equal(isChildFinishedForParentRead(childFailed, inboxByTask.get(childFailed.taskId)), false);

  const entries = collectParentSeenEntries(
    parent,
    [childDoneReview, childRunning, childApproval, childFailed],
    inboxByTask,
  );
  const seenTasks: Record<string, number> = {};
  for (const e of entries) seenTasks[e.taskId] = e.watermark;

  assert.deepEqual(seenTasks, { tsk_parent: 10, tsk_child_done: 8 });

  // Collapsed parent with ONLY finished children: completely quiet (null) — no lingering blue dot!
  assert.equal(rootSessionMark(parent, [parent, childDoneReview], inboxByTask, seenTasks), null);
  assert.equal(
    childSessionMark(
      makeChild({ taskId: 'tsk_child_done', parentTaskId: 'tsk_parent', state: 'in_review', readyVersion: 7 }),
      inboxByTask.get('tsk_child_done'),
      seenTasks,
    ),
    null,
  );

  // Collapsed parent STILL bleeds through running / needs-you / failed from active or failed children
  assert.equal(rootSessionMark(parent, [parent, childDoneReview, childRunning], inboxByTask, seenTasks), 'running');
  assert.equal(
    rootSessionMark(parent, [parent, childDoneReview, childRunning, childApproval], inboxByTask, seenTasks),
    'needs-you',
  );
  assert.equal(
    rootSessionMark(parent, [parent, childDoneReview, childRunning, childApproval, childFailed], inboxByTask, seenTasks),
    'failed',
  );

  // Viewing the failed child itself keeps the red `!` on the child row (`childSessionMark` / RightCard),
  // while stopping `failed` (and its `task_blocked` failure inbox item) from bleeding up onto the parent session.
  const failedInboxByTask = indexInboxByTask([
    ...inboxByTask.values().flatMap((v) => v),
    makeInbox({ inboxId: 'inb_cfail', taskId: 'tsk_child_fail', category: 'task_blocked', readyVersion: 5 }),
  ]);
  const seenAfterChildInspect = { ...seenTasks, tsk_child_fail: 5 };
  assert.equal(
    childSessionMark(
      makeChild({ taskId: 'tsk_child_fail', parentTaskId: 'tsk_parent', state: 'failed', readyVersion: 5 }),
      failedInboxByTask.get('tsk_child_fail'),
      seenAfterChildInspect,
    ),
    'failed',
  );
  assert.equal(
    rootSessionMark(parent, [parent, childDoneReview, childFailed], failedInboxByTask, seenAfterChildInspect),
    null,
  );
  // If a subsequent rerun on the failed child fails again and bumps readyVersion 5 -> 6, parent bleed-through re-arms.
  const childRefailed = { ...childFailed, readyVersion: 6 };
  assert.equal(
    rootSessionMark(parent, [parent, childDoneReview, childRefailed], failedInboxByTask, seenAfterChildInspect),
    'failed',
  );

  // New child turn advances child.readyVersion from 8 -> 9 -> blue dot re-lights on BOTH child and collapsed parent!
  const childNewOutput = { ...childDoneReview, readyVersion: 9 };
  assert.equal(
    childSessionMark(
      makeChild({ taskId: 'tsk_child_done', parentTaskId: 'tsk_parent', state: 'in_review', readyVersion: 9 }),
      inboxByTask.get('tsk_child_done'),
      seenTasks,
    ),
    'ready',
  );
  assert.equal(rootSessionMark(parent, [parent, childNewOutput], inboxByTask, seenTasks), 'ready');
});

test('per-task seenTasks storage isolates concurrent multi-tab writes and evicts strictly by LRU touchedAt (not watermark)', () => {
  const sharedStorage = createMemoryStorage();
  let tabAMem: Record<string, number> = {};
  let tabBMem: Record<string, number> = {};

  // Tab A writes ONLY orbit.seen.v2.tsk_a
  const resA1 = persistMergedSeenTasks(sharedStorage, tabAMem, [{ taskId: 'tsk_a', watermark: 4 }], { nowMs: 100 });
  assert.ok(resA1.nextMem);
  tabAMem = resA1.nextMem;
  assert.ok(sharedStorage.getItem(seenTaskStorageKey('tsk_a')));

  // Concurrently, Tab B (holding stale empty memory!) writes ONLY orbit.seen.v2.tsk_b -> zero whole-table clobber!
  const resB1 = persistMergedSeenTasks(sharedStorage, tabBMem, [{ taskId: 'tsk_b', watermark: 7 }], { nowMs: 200 });
  assert.ok(resB1.nextMem);
  tabBMem = resB1.nextMem;
  assert.deepEqual(readSeenTasksFromStorage(sharedStorage), { tsk_a: 4, tsk_b: 7 });

  // Tab A advances tsk_a -> 6 while still unaware of tsk_b -> tsk_b remains untouched!
  const resA2 = persistMergedSeenTasks(sharedStorage, tabAMem, [{ taskId: 'tsk_a', watermark: 6 }], { nowMs: 300 });
  assert.ok(resA2.nextMem);
  tabAMem = resA2.nextMem;
  assert.deepEqual(readSeenTasksFromStorage(sharedStorage), { tsk_a: 6, tsk_b: 7 });

  // Tab B handles single-key 'storage' event for orbit.seen.v2.tsk_a
  const storageKeyA = `${SEEN_TASK_KEY_PREFIX}tsk_a`;
  const parsedTaskId = parseSeenTaskKey(storageKeyA);
  assert.equal(parsedTaskId, 'tsk_a');
  const recA = parseSeenTaskRecord(sharedStorage.getItem(storageKeyA));
  assert.equal(recA?.w, 6);
  const syncedB = mergeSeenTaskWatermark(tabBMem, parsedTaskId!, recA!.w);
  assert.deepEqual(syncedB, { tsk_b: 7, tsk_a: 6 });
  assert.equal(mergeSeenTaskWatermark(syncedB!, 'tsk_a', 5), null);
  assert.equal(mergeSeenTaskWatermark(syncedB!, 'tsk_a', 6), null);

  // LRU eviction test at 2,000-entry cap: fill 2,000 old HIGH-version tasks (w=500, r=1000..2999),
  // then persist a brand-new LOW-version task (w=1, r=9000). The new task MUST survive and the oldest-read task MUST be evicted!
  const capStorage = createMemoryStorage();
  for (let i = 0; i < 2000; i++) {
    capStorage.setItem(seenTaskStorageKey(`tsk_old_${i}`), JSON.stringify({ w: 500, r: 1000 + i }));
  }
  assert.equal(capStorage.length, 2000);

  const lruRes = persistMergedSeenTasks(
    capStorage,
    {},
    [{ taskId: 'tsk_fresh_low_version', watermark: 1 }],
    { max: 2000, nowMs: 9000 },
  );
  assert.equal(lruRes.wroteStorage, true);
  assert.equal(capStorage.length, 2000);
  assert.deepEqual(lruRes.evictedTaskIds, ['tsk_old_0']);
  assert.equal(capStorage.getItem(seenTaskStorageKey('tsk_old_0')), null, 'oldest-read task must be evicted');
  assert.ok(capStorage.getItem(seenTaskStorageKey('tsk_old_1')), 'newer old task must remain');
  const freshRec = parseSeenTaskRecord(capStorage.getItem(seenTaskStorageKey('tsk_fresh_low_version')));
  assert.equal(freshRec?.w, 1, 'newly-read low-version task MUST NOT be evicted behind high-version older tasks');
});
