import assert from 'node:assert/strict';
import test from 'node:test';
import type { InboxItemView, TaskSummary } from '../src/generated/protocol.ts';
import {
  PA_PROJECT_ID,
  collectParentSeenEntries,
  renderedTimelineWatermark,
  rootSessionMark,
  sessionMark,
} from '../src/lib/format.ts';
import {
  createSeenSyncClient,
  readPendingSeenTasksFromStorage,
  readSeenTasksFromStorage,
  seenTaskStorageKey,
  type SeenSyncWireEntry,
  type StorageLike,
} from '../src/lib/seenStorage.ts';

class MemoryStorage implements StorageLike {
  private map = new Map<string, string>();
  get length(): number {
    return this.map.size;
  }
  key(index: number): string | null {
    return [...this.map.keys()][index] ?? null;
  }
  getItem(key: string): string | null {
    return this.map.get(key) ?? null;
  }
  setItem(key: string, value: string): void {
    this.map.set(key, String(value));
  }
  removeItem(key: string): void {
    this.map.delete(key);
  }
  clear(): void {
    this.map.clear();
  }
}

class FakeHubSeenCoordinator {
  readyByTask: Record<string, number> = {};
  seenByTask: Record<string, number> = {};
  subscribers: Array<(entries: Array<{ taskId: string; watermark: number }>) => void> = [];

  markSeen(entries: SeenSyncWireEntry[]): Record<string, number> {
    const out: Record<string, number> = {};
    const updated: Array<{ taskId: string; watermark: number }> = [];
    for (const e of entries) {
      const ready = this.readyByTask[e.taskId] ?? 0;
      const prev = this.seenByTask[e.taskId] ?? 0;
      const clamped = Math.max(0, Math.min(e.readyVersion, ready));
      const next = Math.max(prev, clamped);
      if (next > 0) this.seenByTask[e.taskId] = next;
      out[e.taskId] = next;
      if (next > prev) {
        updated.push({ taskId: e.taskId, watermark: next });
      }
    }
    if (updated.length > 0) {
      for (const sub of this.subscribers) {
        sub(updated);
      }
    }
    return out;
  }
}

function makeTask(overrides: Partial<TaskSummary> & { taskId: string }): TaskSummary {
  return {
    projectId: 'orbit',
    title: overrides.taskId,
    goal: 'goal',
    requiredCapability: 'primary-dev',
    preferredAdapter: 'agy',
    state: 'in_review',
    openAnnotationCount: 0,
    deliveryCount: 1,
    queuedInputCount: 0,
    workerCount: 0,
    version: 1,
    readyVersion: 1,
    createdBy: 'human',
    createdAt: 1000,
    updatedAt: 1000,
    ...overrides,
  };
}

test('Wave 3C-3: Dual independent storages sync read N across devices, preserve offline N-1 without regression, ignore stale snapshots & cleared cache, and keep N+1 lit against stale N ack', async () => {
  const hub = new FakeHubSeenCoordinator();
  hub.readyByTask = {
    tsk_parent: 4,
    tsk_child_done: 2,
    tsk_child_running: 1,
    tsk_offline_only: 3,
    tsk_hebi8: 5,
  };

  const storageA = new MemoryStorage();
  const storageB = new MemoryStorage();
  let onlineA = true;
  let onlineB = true;

  const clientA = createSeenSyncClient({
    getStorage: () => storageA,
    sendToHub: async (entries) => {
      if (!onlineA) throw new Error('offline A');
      return hub.markSeen(entries);
    },
  });
  const clientB = createSeenSyncClient({
    getStorage: () => storageB,
    sendToHub: async (entries) => {
      if (!onlineB) throw new Error('offline B');
      return hub.markSeen(entries);
    },
  });

  // Wire live WS task.seen_updated broadcast to online clients.
  hub.subscribers.push((updated) => {
    if (onlineA) clientA.ingestRemoteSeen(updated);
    if (onlineB) clientB.ingestRemoteSeen(updated);
  });

  const parentTask = makeTask({ taskId: 'tsk_parent', readyVersion: 4, activeChildCount: 1 });
  const doneChild = makeTask({ taskId: 'tsk_child_done', parentTaskId: 'tsk_parent', readyVersion: 2, state: 'in_review' });
  const runningChild = makeTask({
    taskId: 'tsk_child_running',
    parentTaskId: 'tsk_parent',
    readyVersion: 1,
    state: 'running',
    activeAttemptState: 'running',
  });
  const hebi8Task = makeTask({ taskId: 'tsk_hebi8', projectId: PA_PROJECT_ID, readyVersion: 5 });
  const inboxMap = new Map<string, InboxItemView[]>();

  // Before reading: Device B shows blue dot on doneChild and parentTask, while collapsed rootSessionMark shows 'running' (higher priority than 'ready').
  assert.equal(sessionMark(parentTask, [], clientB.getSeenTasks()), 'ready');
  assert.equal(sessionMark(doneChild, [], clientB.getSeenTasks()), 'ready');
  assert.equal(rootSessionMark(parentTask, [parentTask, doneChild, runningChild], inboxMap, clientB.getSeenTasks()), 'running');

  // 1. Device A views parent session -> marks parent (v4) + finished child (v2), NEVER runningChild or Hebi8!
  const parentEntries = collectParentSeenEntries(parentTask, [doneChild, runningChild], inboxMap);
  assert.deepEqual(parentEntries, [
    { taskId: 'tsk_parent', watermark: 4 },
    { taskId: 'tsk_child_done', watermark: 2 },
  ]);
  clientA.markLocalSeen(parentEntries);
  await clientA.flushPending();

  // Device B immediately clears blue dot on both parent and doneChild via WS broadcast, while Hebi8 stays unread!
  assert.equal(sessionMark(parentTask, [], clientB.getSeenTasks()), null);
  assert.equal(sessionMark(doneChild, [], clientB.getSeenTasks()), null);
  assert.equal(sessionMark(hebi8Task, [], clientB.getSeenTasks()), 'ready');

  // When runningChild finishes with readyVersion=3 while collapsed, parent row rolls up child's unread 'ready' blue dot!
  const finishedChild2 = makeTask({ taskId: 'tsk_child_running', parentTaskId: 'tsk_parent', readyVersion: 3, state: 'in_review' });
  const settledParent = { ...parentTask, activeChildCount: 0 };
  assert.equal(rootSessionMark(settledParent, [settledParent, doneChild, finishedChild2], inboxMap, clientB.getSeenTasks()), 'ready');

  // 2. Offline Device B reads `tsk_parent` at older cached N-1 (v3) AND `tsk_offline_only` at N-1 (v2 while Hub is at v3).
  onlineB = false;
  clientB.markLocalSeen([
    { taskId: 'tsk_parent', watermark: 3 },
    { taskId: 'tsk_offline_only', watermark: 2 },
  ]);
  assert.deepEqual(readPendingSeenTasksFromStorage(storageB), {
    tsk_offline_only: 2, // tsk_parent=3 was already <= confirmedRemote(4), so not even queued!
  });

  // Reconnect Device B -> flushes exact observed N-1 (2) for tsk_offline_only!
  onlineB = true;
  await clientB.flushPending();
  assert.deepEqual(readPendingSeenTasksFromStorage(storageB), {});
  assert.equal(hub.seenByTask.tsk_parent, 4); // No regression on tsk_parent!
  assert.equal(hub.seenByTask.tsk_offline_only, 2); // Exact N-1 preserved; v3 remains genuinely unread!
  const offlineTaskV3 = makeTask({
    taskId: 'tsk_offline_only',
    readyVersion: 3,
    seenReadyVersion: hub.seenByTask.tsk_offline_only,
  });
  assert.equal(sessionMark(offlineTaskV3, [], clientB.getSeenTasks()), 'ready');

  // 3. Stale snapshot arriving late (seenReadyVersion: 2 on tsk_parent) MUST NOT regress Device B's v4!
  const staleParentSnap = makeTask({ taskId: 'tsk_parent', readyVersion: 4, seenReadyVersion: 2 });
  clientB.ingestRemoteSeen({ tsk_parent: 2 });
  assert.equal(clientB.getSeenTasks().tsk_parent, 4);
  assert.equal(sessionMark(staleParentSnap, [], clientB.getSeenTasks()), null);

  // 4. Clear cache on Device B + reload/reconnect -> Bootstrap restores Hub's v4 without regression!
  storageB.clear();
  const reloadedClientB = createSeenSyncClient({
    getStorage: () => storageB,
    sendToHub: async (entries) => hub.markSeen(entries),
  });
  await reloadedClientB.reconcileBootstrap('ws-demo', {
    seenTasks: { ...hub.seenByTask },
    activeTasks: [makeTask({ taskId: 'tsk_parent', readyVersion: 4, seenReadyVersion: 4 })],
  });
  assert.equal(reloadedClientB.getSeenTasks().tsk_parent, 4);
  assert.equal(readSeenTasksFromStorage(storageB).tsk_parent, 4);
  assert.equal(sessionMark(parentTask, [], reloadedClientB.getSeenTasks()), null);

  // 5. N+1 (v5) arrives on tsk_parent -> stale confirmation for v4 CANNOT clear v5 blue dot!
  hub.readyByTask.tsk_parent = 5;
  const parentV5 = makeTask({ taskId: 'tsk_parent', readyVersion: 5, seenReadyVersion: 4 });
  reloadedClientB.ingestRemoteSeen({ tsk_parent: 4 });
  assert.equal(sessionMark(parentV5, [], reloadedClientB.getSeenTasks()), 'ready');
});

test('Wave 3C-3: One-time upgrade migration merges pre-existing local orbit.seen.v2.* records while preserving genuinely newer unread results', async () => {
  const hub = new FakeHubSeenCoordinator();
  hub.readyByTask = {
    tsk_already_read_v3: 3,
    tsk_has_new_v5: 5,
  };
  hub.seenByTask = {}; // Freshly upgraded Hub starts with seen_ready_version = 0

  // Pre-seed legacy pre-3C localStorage (`orbit.seen.v2.<taskId>`) without migration flag.
  const legacyStorage = new MemoryStorage();
  legacyStorage.setItem(seenTaskStorageKey('tsk_already_read_v3'), JSON.stringify({ w: 3, r: 100 }));
  legacyStorage.setItem(seenTaskStorageKey('tsk_has_new_v5'), JSON.stringify({ w: 4, r: 101 }));

  const upgradedClient = createSeenSyncClient({
    getStorage: () => legacyStorage,
    sendToHub: async (entries) => hub.markSeen(entries),
  });

  await upgradedClient.reconcileBootstrap('ws-upgrade', { seenTasks: {} });

  // Hub merged v3 and v4 monotonically:
  assert.equal(hub.seenByTask.tsk_already_read_v3, 3);
  assert.equal(hub.seenByTask.tsk_has_new_v5, 4);

  // tsk_already_read_v3 (seen=3, ready=3) is cleared across all devices, while tsk_has_new_v5 (seen=4 < ready=5) keeps its genuine new blue dot!
  assert.equal(
    sessionMark(makeTask({ taskId: 'tsk_already_read_v3', readyVersion: 3, seenReadyVersion: 3 }), [], upgradedClient.getSeenTasks()),
    null,
  );
  assert.equal(
    sessionMark(makeTask({ taskId: 'tsk_has_new_v5', readyVersion: 5, seenReadyVersion: 4 }), [], upgradedClient.getSeenTasks()),
    'ready',
  );
});

test('Wave 3C-3 Round 1 Regressions: renderedTimelineWatermark isolation, cross-tab storage sync, 2000-cap migration order, and offline >2000 pagination', async () => {
  const entries = collectParentSeenEntries(
    { taskId: 'tsk_open_parent', readyVersion: 7 },
    [
      {
        taskId: 'tsk_done_child',
        state: 'in_review',
        readyVersion: 3,
        openApprovalCount: 0,
        activeAttemptState: 'succeeded',
      },
    ],
    new Map([
      [
        'tsk_open_parent',
        [
          {
            itemId: 'inb_p8',
            category: 'delivery_review',
            projectId: 'orbit',
            taskId: 'tsk_open_parent',
            title: 'Turn 8 ready in inbox before timeline refetch',
            readyVersion: 8,
            createdAt: 1000,
          },
        ],
      ],
    ]),
  );
  assert.equal(renderedTimelineWatermark({ readyVersion: 7 }), 7);
  assert.deepEqual(entries, [
    { taskId: 'tsk_open_parent', watermark: 7 },
    { taskId: 'tsk_done_child', watermark: 3 },
  ]);

  const tabStorage = new MemoryStorage();
  const tabClient = createSeenSyncClient({
    getStorage: () => tabStorage,
    sendToHub: async () => ({}),
  });
  tabClient.ingestStorageObservation('tsk_from_other_tab', 6);
  const afterSecondMark = tabClient.markLocalSeen([{ taskId: 'tsk_this_tab', watermark: 2 }]);
  assert.equal(afterSecondMark.tsk_from_other_tab, 6);
  assert.equal(afterSecondMark.tsk_this_tab, 2);

  const fullStorage = new MemoryStorage();
  for (let i = 0; i < 2000; i++) {
    fullStorage.setItem(seenTaskStorageKey(`tsk_legacy_${i}`), JSON.stringify({ w: 2, r: 1000 + i }));
  }

  const hub = new FakeHubSeenCoordinator();
  for (let i = 0; i < 2000; i++) {
    hub.readyByTask[`tsk_legacy_${i}`] = 2;
  }
  hub.readyByTask.tsk_remote_new = 5;
  hub.seenByTask.tsk_remote_new = 5;

  const fullClient = createSeenSyncClient({
    getStorage: () => fullStorage,
    sendToHub: async (batch) => hub.markSeen(batch),
  });
  await fullClient.reconcileBootstrap('ws-full-2000', {
    seenTasks: { tsk_remote_new: 5 },
  });
  assert.equal(hub.seenByTask.tsk_legacy_0, 2, 'oldest legacy record must be migrated before remote LRU eviction');

  const pagedStorage = new MemoryStorage();
  let sendCalls = 0;
  let online = false;
  const pagedHub = new FakeHubSeenCoordinator();
  for (let i = 0; i < 2005; i++) {
    pagedHub.readyByTask[`tsk_pg_${i}`] = 1;
  }
  const pagedClient = createSeenSyncClient({
    getStorage: () => pagedStorage,
    sendToHub: async (batch) => {
      sendCalls += 1;
      if (!online) throw new Error('offline');
      return pagedHub.markSeen(batch);
    },
  });
  const bigEntries = Array.from({ length: 2005 }, (_, i) => ({ taskId: `tsk_pg_${i}`, watermark: 1 }));
  pagedClient.markLocalSeen(bigEntries);
  const offlineOk = await pagedClient.flushPending();
  assert.equal(offlineOk, false);
  assert.equal(sendCalls, 2, 'offline >2000 pending entries must stop after explicit flushPending without pagination loop');

  online = true;
  const onlineOk = await pagedClient.flushPending();
  assert.equal(onlineOk, true);
  assert.equal(sendCalls, 4, 'online flush drains page 1 (2000) + page 2 (5)');
  assert.equal(pagedHub.seenByTask.tsk_pg_0, 1);
  assert.equal(pagedHub.seenByTask.tsk_pg_2004, 1);
});

test('Wave 3C-3 Round 2 Regressions: offline pending watermark survives 2000-entry remote bootstrap eviction and offline client reload until Hub ack', async () => {
  const storage = new MemoryStorage();
  let online = false;
  const hub = new FakeHubSeenCoordinator();
  hub.readyByTask.tsk_offline_local = 7;
  for (let i = 0; i < 2000; i++) {
    hub.readyByTask[`tsk_remote_bulk_${i}`] = 3;
    hub.seenByTask[`tsk_remote_bulk_${i}`] = 3;
  }

  const client1 = createSeenSyncClient({
    getStorage: () => storage,
    sendToHub: async (batch) => {
      if (!online) throw new Error('offline');
      return hub.markSeen(batch);
    },
  });

  // 1. Mark tsk_offline_local = 7 while offline.
  client1.markLocalSeen([{ taskId: 'tsk_offline_local', watermark: 7 }], 1000);
  assert.equal(client1.getSeenTasks().tsk_offline_local, 7);

  // 2. Replay a bootstrap containing 2,000 newer remote marks while STILL offline (evicts orbit.seen.v2.tsk_offline_local).
  await client1.reconcileBootstrap(
    'ws-r2-evict',
    { seenTasks: { ...hub.seenByTask } },
    5000,
  );
  assert.equal(
    readSeenTasksFromStorage(storage).tsk_offline_local,
    undefined,
    'v2 confirmed cache evicted oldest local key under 2000 remote entries',
  );
  assert.equal(
    readPendingSeenTasksFromStorage(storage).tsk_offline_local,
    7,
    'pending offline queue retains version 7',
  );
  assert.equal(
    client1.getSeenTasks().tsk_offline_local,
    7,
    'visible seenTasks MUST overlay unacknowledged pending version 7 so blue dot stays cleared',
  );

  // 3. Reload client while STILL offline -> pending watermark 7 MUST rehydrate immediately on construction!
  const reloadedOffline = createSeenSyncClient({
    getStorage: () => storage,
    sendToHub: async (batch) => {
      if (!online) throw new Error('offline');
      return hub.markSeen(batch);
    },
  });
  assert.equal(
    reloadedOffline.getSeenTasks().tsk_offline_local,
    7,
    'offline reload MUST rehydrate pending watermark 7 immediately without blue-dot bounce',
  );
  assert.equal(
    sessionMark(makeTask({ taskId: 'tsk_offline_local', readyVersion: 7, seenReadyVersion: 0 }), [], reloadedOffline.getSeenTasks()),
    null,
  );

  // 4. Reconnect online -> flushes version 7 to Hub, clears pending key, and promotes 7 into confirmed MRU cache.
  online = true;
  const flushed = await reloadedOffline.flushPending();
  assert.equal(flushed, true);
  assert.equal(hub.seenByTask.tsk_offline_local, 7);
  assert.deepEqual(readPendingSeenTasksFromStorage(storage), {});
  assert.equal(reloadedOffline.getSeenTasks().tsk_offline_local, 7);
  assert.equal(readSeenTasksFromStorage(storage).tsk_offline_local, 7);
});

test('Wave 3C-3 Round 3 Regressions: WS-confirmed remote watermark survives 2000-entry bootstrap LRU eviction and ignores stale lower updates', async () => {
  const storage = new MemoryStorage();
  const hub = new FakeHubSeenCoordinator();
  hub.readyByTask.tsk_ws_early = 7;
  for (let i = 0; i < 2000; i++) {
    hub.readyByTask[`tsk_boot_bulk_${i}`] = 2;
    hub.seenByTask[`tsk_boot_bulk_${i}`] = 2;
  }

  const client = createSeenSyncClient({
    getStorage: () => storage,
    sendToHub: async (batch) => hub.markSeen(batch),
  });

  // 1. Live WS task.seen_updated confirms tsk_ws_early = 7 before delayed 2,000-entry bootstrap lands.
  client.ingestRemoteSeen([{ taskId: 'tsk_ws_early', watermark: 7 }], 1000);
  assert.equal(client.getSeenTasks().tsk_ws_early, 7);

  // 2. Delayed 2,000-entry bootstrap evicts orbit.seen.v2.tsk_ws_early from bounded localStorage cache,
  //    but confirmedRemote MUST keep version 7 visible in memory without blue-dot regression!
  await client.reconcileBootstrap('ws-r3-confirmed-evict', { seenTasks: { ...hub.seenByTask } }, 5000);
  assert.equal(readSeenTasksFromStorage(storage).tsk_ws_early, undefined);
  assert.equal(client.getSeenTasks().tsk_ws_early, 7);
  assert.equal(
    sessionMark(makeTask({ taskId: 'tsk_ws_early', readyVersion: 7, seenReadyVersion: 0 }), [], client.getSeenTasks()),
    null,
  );

  // 3. Subsequent stale remote version 5 MUST NOT overwrite confirmedRemote version 7!
  client.ingestRemoteSeen([{ taskId: 'tsk_ws_early', watermark: 5 }], 6000);
  assert.equal(client.getSeenTasks().tsk_ws_early, 7);
});
