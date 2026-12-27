import assert from 'node:assert/strict';
import { test } from 'vitest';
import type { InboxItemView, TaskSummary } from '../src/generated/protocol.ts';
import { PA_PROJECT_ID, hasUrgentSession } from '../src/lib/format.ts';
import {
  filterNonHebi8Inbox,
  filterNonHebi8Tasks,
  isHebi8Project,
  pickNewerTaskSnapshot,
  resolveHebi8NavMark,
} from '../src/lib/v41.ts';

function makeTask(overrides: Partial<TaskSummary> & { taskId: string }): TaskSummary {
  return {
    projectId: 'proj-1',
    title: overrides.taskId,
    goal: 'goal',
    requiredCapability: 'primary-dev',
    preferredAdapter: 'agy',
    state: 'done',
    openAnnotationCount: 0,
    deliveryCount: 0,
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

function makeInbox(overrides: Partial<InboxItemView> & { inboxId: string; taskId?: string }): InboxItemView {
  return {
    projectId: 'proj-1',
    readyVersion: 1,
    category: 'delivery_review',
    refId: 'dlv_1',
    title: 'Review ready',
    summary: '',
    priority: 1,
    state: 'open',
    createdAt: 1500,
    updatedAt: 1500,
    ...overrides,
  };
}

test('Home filtering excludes Hebi8 (_pa) tasks/inbox, Hebi8 nav mark merges snapshots by version, and tracks unread blue dot cleanly', () => {
  const paTask = makeTask({
    taskId: 'tsk_pa_main',
    projectId: PA_PROJECT_ID,
    state: 'in_review',
    version: 5,
    readyVersion: 5,
    updatedAt: 5000,
  });
  const projTask = makeTask({
    taskId: 'tsk_proj_1',
    projectId: 'proj-1',
    state: 'in_review',
    readyVersion: 2,
  });
  const paInbox = makeInbox({
    inboxId: 'inb_pa',
    projectId: PA_PROJECT_ID,
    taskId: 'tsk_pa_main',
    category: 'approval_pending',
    readyVersion: 5,
  });
  const projInbox = makeInbox({
    inboxId: 'inb_proj',
    projectId: 'proj-1',
    taskId: 'tsk_proj_1',
    category: 'delivery_review',
    readyVersion: 2,
  });

  assert.equal(isHebi8Project(PA_PROJECT_ID), true);
  assert.equal(isHebi8Project('proj-1'), false);

  assert.deepEqual(
    filterNonHebi8Tasks([paTask, projTask]).map((t) => t.taskId),
    ['tsk_proj_1'],
  );
  assert.deepEqual(
    filterNonHebi8Inbox([paInbox, projInbox]).map((i) => i.inboxId),
    ['inb_proj'],
  );

  // Mobile Home tab urgent indicator ignores _pa approval_pending items
  assert.equal(hasUrgentSession([paInbox], [paTask]), false);
  assert.equal(
    hasUrgentSession([paInbox], [paTask, makeTask({ taskId: 'tsk_fail', projectId: 'proj-1', state: 'failed' })]),
    true,
  );

  // Version-aware merge: stale hebi8-main cache (running, v3) MUST NOT overwrite newer bootstrap (in_review, v5)
  const staleRunningPA = makeTask({
    taskId: 'tsk_pa_main',
    projectId: PA_PROJECT_ID,
    state: 'running',
    version: 3,
    readyVersion: 4,
    updatedAt: 3000,
  });
  assert.equal(pickNewerTaskSnapshot(paTask, staleRunningPA), paTask);
  assert.equal(pickNewerTaskSnapshot(staleRunningPA, paTask), paTask);

  const boot = { activeTasks: [paTask, projTask], openInboxItems: [projInbox] };
  assert.equal(
    resolveHebi8NavMark(boot, { tsk_pa_main: 4 }, { hebi8MainTask: staleRunningPA, isViewingHebi8: false }),
    'ready',
  );

  // Newer hebi8MainTask (v6, in_review) wins over stale bootstrap (v4, running)
  const newerPA = { ...paTask, version: 6, readyVersion: 6, updatedAt: 6000 };
  assert.equal(
    resolveHebi8NavMark(
      { activeTasks: [staleRunningPA, projTask], openInboxItems: [projInbox] },
      { tsk_pa_main: 5 },
      { hebi8MainTask: newerPA, isViewingHebi8: false },
    ),
    'ready',
  );

  // Viewing Hebi8 immediately suppresses unread ready blue dot
  assert.equal(resolveHebi8NavMark(boot, {}, { isViewingHebi8: true }), null);

  // Persisted seenTasks at readyVersion 5 clears ready dot even when away from Hebi8
  assert.equal(resolveHebi8NavMark(boot, { tsk_pa_main: 5 }, { isViewingHebi8: false }), null);

  // New readyVersion 6 re-lights unread blue dot
  const bootUpdated = {
    activeTasks: [{ ...paTask, version: 6, readyVersion: 6 }, projTask],
    openInboxItems: [projInbox],
  };
  assert.equal(resolveHebi8NavMark(bootUpdated, { tsk_pa_main: 5 }, { isViewingHebi8: false }), 'ready');

  // Priority: failed > needs-you > running > ready
  assert.equal(
    resolveHebi8NavMark(
      { activeTasks: [{ ...paTask, state: 'running' }], openInboxItems: [] },
      { tsk_pa_main: 99 },
      { isViewingHebi8: false },
    ),
    'running',
  );
  assert.equal(
    resolveHebi8NavMark(
      { activeTasks: [{ ...paTask, state: 'waiting_approval' }], openInboxItems: [paInbox] },
      { tsk_pa_main: 99 },
      { isViewingHebi8: true },
    ),
    'needs-you',
  );
  assert.equal(
    resolveHebi8NavMark(
      { activeTasks: [{ ...paTask, state: 'failed' }], openInboxItems: [paInbox] },
      { tsk_pa_main: 99 },
      { isViewingHebi8: false },
    ),
    'failed',
  );

  // Subscribed humanUnread on Hebi8 lights ready dot away from Hebi8 (even when readyVersion was already seen),
  // clears while viewing Hebi8, and surfaces needs-you on live action_required.
  const unreadReplyPA = {
    ...paTask,
    humanSubscribed: true,
    humanUnread: true,
    humanNotifySeq: 120,
    humanNotifyKind: 'reply',
  };
  assert.equal(
    resolveHebi8NavMark({ activeTasks: [], openInboxItems: [] }, { tsk_pa_main: 99 }, { hebi8MainTask: unreadReplyPA, isViewingHebi8: false }),
    'ready',
  );
  assert.equal(
    resolveHebi8NavMark({ activeTasks: [], openInboxItems: [] }, { tsk_pa_main: 99 }, { hebi8MainTask: unreadReplyPA, isViewingHebi8: true }),
    null,
  );
  assert.equal(
    resolveHebi8NavMark(
      { activeTasks: [], openInboxItems: [] },
      { tsk_pa_main: 99 },
      {
        hebi8MainTask: {
          ...unreadReplyPA,
          state: 'running',
          humanNotifyKind: 'action_required',
        },
        isViewingHebi8: true,
      },
    ),
    'needs-you',
  );
});
