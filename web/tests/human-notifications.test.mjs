import { QueryClient } from '@tanstack/react-query';
import {
  collectEffectiveHumanNotifySnapshots,
  createHumanNotificationDispatcher,
  parseHumanNotifyEvent,
} from '../src/lib/humanNotifications';
import { patchHumanNotifyAcrossCaches } from '../src/lib/realtimeInvalidations';
import {
  createSessionScrollStore,
  MAX_SCROLL_MEMORY_ENTRIES,
} from '../src/session/useSessionScrollMemory';

function createMemoryStorage() {
  const map = new Map();
  return {
    map,
    getItem(key) {
      return map.get(key) ?? null;
    },
    setItem(key, value) {
      map.set(key, value);
    },
    removeItem(key) {
      map.delete(key);
    },
  };
}

test('human notification dispatcher suppresses bootstrap history, never pops in-page toast, and routes browser/desktop OS notifications', async () => {
  const storage = createMemoryStorage();
  const desktopCalls = [];
  const nativeCalls = [];
  const navigated = [];
  let focused = 0;

  let activeTaskIds = ['tsk_other'];
  let hidden = false;
  let hasFocus = true;
  let desktopEnabled = true;
  let desktopBridge = false;
  let desktopResult = true;

  const makeDispatcher = () =>
    createHumanNotificationDispatcher({
      storage,
      storageKey: 'test.humanNotify',
      isDesktopEnabled: () => desktopEnabled,
      hasDesktopBridge: () => desktopBridge,
      showDesktopNotification: async (req) => {
        desktopCalls.push(req);
        return desktopResult;
      },
      getActiveTaskIds: () => activeTaskIds,
      isDocumentHidden: () => hidden,
      hasDocumentFocus: () => hasFocus,
      navigateToTask: (id, projectId) => navigated.push({ id, projectId }),
      focusWindow: () => {
        focused += 1;
      },
      createNativeNotification: (title, options) => {
        const handle = { onclick: null, close: () => {} };
        nativeCalls.push({ title, options, handle });
        return handle;
      },
    });

  const dispatcher = makeDispatcher();

  // 1. Pre-bootstrap observations and initial bootstrap baseline NEVER blast historical notifications.
  dispatcher.observe({
    taskId: 'tsk_hist',
    title: 'Old Session',
    humanSubscribed: true,
    humanUnread: true,
    humanNotifySeq: 50,
    humanNotifyKind: 'completed',
    humanNotifySummary: 'Finished yesterday',
  });
  dispatcher.seedBaseline(100, [
    { taskId: 'tsk_hist', humanNotifySeq: 50 },
    { taskId: 'tsk_hist_2', humanNotifySeq: 95 },
  ]);
  dispatcher.observe({
    taskId: 'tsk_hist_late_load',
    title: 'Collapsed Project Done Task',
    humanSubscribed: true,
    humanUnread: true,
    humanNotifySeq: 88,
    humanNotifyKind: 'completed',
    humanNotifySummary: 'Loaded lazily after boot',
  });
  expect(desktopCalls).toHaveLength(0);
  expect(nativeCalls).toHaveLength(0);

  // 2. Browser channel: live advancement above baseline while viewing another session triggers OS Notification only (no in-page toast).
  const r1 = dispatcher.observe({
    taskId: 'tsk_live',
    projectId: 'demo-app',
    title: 'API Migration',
    humanSubscribed: true,
    humanUnread: true,
    humanNotifySeq: 105,
    humanNotifyKind: 'reply',
    humanNotifySummary: 'Schema patch applied',
  });
  expect(r1).toEqual({ notified: true });
  expect(nativeCalls).toHaveLength(1);
  expect(nativeCalls[0].options.tag).toBe('orbit-task-tsk_live');
  expect(nativeCalls[0].options.body).toBe('Schema patch applied');

  // Clicking browser notification focuses window and navigates with projectId.
  nativeCalls[0].handle.onclick?.({});
  expect(navigated).toEqual([{ id: 'tsk_live', projectId: 'demo-app' }]);
  expect(focused).toBe(1);

  // 3. Duplicate observation for same seq is suppressed (in-memory AND after reload reading sessionStorage).
  const rDup = dispatcher.observe({
    taskId: 'tsk_live',
    title: 'API Migration',
    humanSubscribed: true,
    humanUnread: true,
    humanNotifySeq: 105,
    humanNotifyKind: 'reply',
    humanNotifySummary: 'Schema patch applied',
  });
  expect(rDup).toEqual({ notified: false });

  const reloaded = makeDispatcher();
  reloaded.seedBaseline(100);
  const rReloadDup = reloaded.observe({
    taskId: 'tsk_live',
    title: 'API Migration',
    humanSubscribed: true,
    humanUnread: true,
    humanNotifySeq: 105,
    humanNotifyKind: 'reply',
    humanNotifySummary: 'Schema patch applied',
  });
  expect(rReloadDup).toEqual({ notified: false });

  // 4. Viewing the exact same task in a focused foreground window suppresses OS notification.
  activeTaskIds = ['tsk_live'];
  hidden = false;
  hasFocus = true;
  const rSameFocus = reloaded.observe({
    taskId: 'tsk_live',
    title: 'API Migration',
    humanSubscribed: true,
    humanUnread: true,
    humanNotifySeq: 110,
    humanNotifyKind: 'completed',
    humanNotifySummary: 'Done',
  });
  expect(rSameFocus).toEqual({ notified: false });

  // 5. Same task while window is hidden/blurred triggers OS notification.
  hasFocus = false;
  hidden = true;
  const rBg = reloaded.observe({
    taskId: 'tsk_live',
    projectId: '_pa',
    title: 'Hebi8',
    humanSubscribed: true,
    humanUnread: true,
    humanNotifySeq: 112,
    humanNotifyKind: 'action_required',
    humanNotifySummary: 'Need approval',
  });
  expect(rBg).toEqual({ notified: true });
  nativeCalls[nativeCalls.length - 1].handle.onclick?.({});
  expect(navigated[navigated.length - 1]).toEqual({ id: 'tsk_live', projectId: '_pa' });

  // 6. Desktop native bridge takes precedence over Web Notification when available.
  desktopBridge = true;
  desktopResult = true;
  activeTaskIds = ['tsk_other'];
  hidden = false;
  hasFocus = true;
  const prevNativeLen = nativeCalls.length;
  const rDesktop = reloaded.observe({
    taskId: 'tsk_desktop',
    projectId: 'demo-app',
    title: 'Desktop Task',
    humanSubscribed: true,
    humanUnread: true,
    humanNotifySeq: 114,
    humanNotifyKind: 'reply',
    humanNotifySummary: 'Native OS alert',
  });
  expect(rDesktop).toEqual({ notified: true });
  await Promise.resolve();
  expect(desktopCalls).toEqual([
    {
      id: 'orbit-task-tsk_desktop',
      taskId: 'tsk_desktop',
      projectId: 'demo-app',
      title: 'Desktop Task',
      body: 'Native OS alert',
    },
  ]);
  expect(nativeCalls).toHaveLength(prevNativeLen);

  // When desktop bridge returns false (e.g. unsigned dev binary), falls back to Web Notification cleanly.
  desktopResult = false;
  reloaded.observe({
    taskId: 'tsk_desktop_fb',
    projectId: 'demo-app',
    title: 'Fallback Task',
    humanSubscribed: true,
    humanUnread: true,
    humanNotifySeq: 115,
    humanNotifyKind: 'completed',
    humanNotifySummary: 'Fallback body',
  });
  await Promise.resolve();
  expect(nativeCalls).toHaveLength(prevNativeLen + 1);
  expect(nativeCalls[nativeCalls.length - 1].options.tag).toBe('orbit-task-tsk_desktop_fb');

  // 7. Disabled desktop toggle or muted task suppresses all notifications.
  desktopEnabled = false;
  const rNoDesktop = reloaded.observe({
    taskId: 'tsk_live',
    title: 'API Migration',
    humanSubscribed: true,
    humanUnread: true,
    humanNotifySeq: 116,
    humanNotifyKind: 'completed',
    humanNotifySummary: 'Silent when disabled',
  });
  expect(rNoDesktop).toEqual({ notified: false });

  desktopEnabled = true;
  const rMuted = reloaded.observe({
    taskId: 'tsk_muted',
    title: 'Muted Task',
    humanSubscribed: false,
    humanUnread: true,
    humanNotifySeq: 120,
    humanNotifyKind: 'completed',
    humanNotifySummary: 'Should not fire',
  });
  expect(rMuted).toEqual({ notified: false });
});

test('session scroll memory store enforces Top-10 LRU eviction and round-trips through localStorage', () => {
  const storage = createMemoryStorage();
  expect(MAX_SCROLL_MEMORY_ENTRIES).toBe(10);
  const store1 = createSessionScrollStore(() => storage, 'test.scrollLRU', MAX_SCROLL_MEMORY_ENTRIES);

  for (let i = 1; i <= 15; i++) {
    store1.set(`tsk_${i}:`, {
      atBottom: false,
      anchorId: `att_${i}`,
      anchorOffset: -i,
      scrollTop: i * 10,
      lastSeenSeq: i,
    });
  }

  expect(store1.size()).toBe(10);
  expect(store1.get('tsk_1:')).toBeUndefined();
  expect(store1.get('tsk_5:')).toBeUndefined();
  expect(store1.get('tsk_6:')?.anchorId).toBe('att_6');
  expect(store1.get('tsk_15:')?.scrollTop).toBe(150);

  const store2 = createSessionScrollStore(() => storage, 'test.scrollLRU', MAX_SCROLL_MEMORY_ENTRIES);
  expect(store2.size()).toBe(10);
  expect(store2.get('tsk_6:')).toEqual({
    atBottom: false,
    anchorId: 'att_6',
    anchorOffset: -6,
    scrollTop: 60,
    lastSeenSeq: 6,
  });
});

test('patchHumanNotifyAcrossCaches ignores stale delayed ACK responses after newer WS unread state arrives', () => {
  const qc = new QueryClient();
  const baseTask = {
    taskId: 'tsk_race',
    projectId: 'proj_1',
    title: 'Race Task',
    humanSubscribed: true,
    humanUnread: true,
    humanNotifySeq: 60,
    humanNotifyKind: 'reply',
    humanNotifySummary: 'Newer reply N+1',
  };
  qc.setQueryData(['bootstrap'], { activeTasks: [baseTask] });
  qc.setQueryData(['project-tasks', 'proj_1'], [baseTask]);
  qc.setQueryData(['task-timeline', 'tsk_race'], { task: baseTask });

  // Delayed HTTP response for older ACK N=50 arrives after WS already applied N+1=60.
  patchHumanNotifyAcrossCaches(qc, {
    taskId: 'tsk_race',
    humanSubscribed: true,
    humanUnread: false,
    humanAckSeq: 50,
    humanNotifySeq: 50,
    humanNotifyKind: 'reply',
    humanNotifySummary: 'Older reply N',
  });

  const bootTask = qc.getQueryData(['bootstrap']).activeTasks[0];
  expect(bootTask.humanUnread).toBe(true);
  expect(bootTask.humanNotifySeq).toBe(60);
  expect(bootTask.humanNotifySummary).toBe('Newer reply N+1');
  expect(qc.getQueryData(['task-timeline', 'tsk_race']).task.humanUnread).toBe(true);

  // Explicit mute still clears unread without regressing humanNotifySeq.
  patchHumanNotifyAcrossCaches(qc, {
    taskId: 'tsk_race',
    humanSubscribed: false,
    humanUnread: false,
    humanAckSeq: 50,
    humanNotifySeq: 50,
  });
  const mutedTask = qc.getQueryData(['bootstrap']).activeTasks[0];
  expect(mutedTask.humanSubscribed).toBe(false);
  expect(mutedTask.humanUnread).toBe(false);
  expect(mutedTask.humanNotifySeq).toBe(60);
  qc.clear();
});

test('coalescing replay events by taskId suppresses alerts for replies already ACKed on another device', () => {
  const storage = createMemoryStorage();
  const alerts = [];
  const dispatcher = createHumanNotificationDispatcher({
    storage,
    storageKey: 'test.replayCoalesce',
    isDesktopEnabled: () => true,
    getActiveTaskIds: () => ['tsk_other'],
    isDocumentHidden: () => false,
    hasDocumentFocus: () => true,
    navigateToTask: () => {},
    focusWindow: () => {},
    createNativeNotification: (title) => {
      alerts.push({ type: 'native', title });
      return { onclick: null };
    },
  });
  dispatcher.seedBaseline(100);

  // Replay stream contains unread reply @105 followed by Device B's ack @108.
  const replayEvents = [
    {
      seq: 105,
      kind: 'task.human_notify_updated',
      payload: {
        taskId: 'tsk_replay',
        title: 'Synced Task',
        humanSubscribed: true,
        humanUnread: true,
        humanAckSeq: 0,
        humanNotifySeq: 105,
        humanNotifyKind: 'reply',
        humanNotifySummary: 'Already read elsewhere',
      },
    },
    {
      seq: 108,
      kind: 'task.human_notify_updated',
      payload: {
        taskId: 'tsk_replay',
        title: 'Synced Task',
        humanSubscribed: true,
        humanUnread: false,
        humanAckSeq: 105,
        humanNotifySeq: 105,
        humanNotifyKind: 'reply',
        humanNotifySummary: 'Already read elsewhere',
      },
    },
  ];

  const finalByTask = new Map();
  for (const ev of replayEvents) {
    const snap = parseHumanNotifyEvent(ev);
    if (snap) finalByTask.set(snap.taskId, snap);
  }
  for (const snap of finalByTask.values()) {
    dispatcher.observe(snap);
  }
  expect(alerts).toHaveLength(0);
  expect(dispatcher.getNotifiedSeq('tsk_replay')).toBe(105);
});

test('replay filtering suppresses expired action_required alerts, restores prior unread reply via clearedActionSeq, and keeps second live approval', () => {
  const storage = createMemoryStorage();
  const alerts = [];
  const dispatcher = createHumanNotificationDispatcher({
    storage,
    storageKey: 'test.expiredActionReplay',
    isDesktopEnabled: () => true,
    getActiveTaskIds: () => ['tsk_other'],
    isDocumentHidden: () => false,
    hasDocumentFocus: () => true,
    navigateToTask: () => {},
    focusWindow: () => {},
    createNativeNotification: (title, options) => {
      alerts.push({ title, body: options.body, tag: options.tag });
      return { onclick: null };
    },
  });
  dispatcher.seedBaseline(100);

  // 1. Replaying full sequence where approval expires without a trailing notify update still suppresses phantom alert.
  const expiredBatch = [
    { seq: 105, kind: 'approval.requested', taskId: 'tsk_exp', payload: { approvalId: 'apr_1' } },
    {
      seq: 106,
      kind: 'task.human_notify_updated',
      taskId: 'tsk_exp',
      payload: {
        taskId: 'tsk_exp',
        title: 'Expired Approval Task',
        humanSubscribed: true,
        humanUnread: true,
        humanAckSeq: 0,
        humanNotifySeq: 105,
        humanNotifyKind: 'action_required',
        humanNotifySummary: '等待审批: run_command',
      },
    },
    { seq: 107, kind: 'approval.expired', taskId: 'tsk_exp', payload: { approvalId: 'apr_1', newState: 'expired' } },
  ];
  const res1 = collectEffectiveHumanNotifySnapshots(expiredBatch);
  expect(res1.active).toHaveLength(0);
  expect(res1.suppressed).toEqual([{ taskId: 'tsk_exp', seq: 105 }]);
  for (const s of res1.suppressed) dispatcher.markNotified(s.taskId, s.seq);
  for (const snap of res1.active) dispatcher.observe(snap);
  expect(alerts).toHaveLength(0);
  expect(dispatcher.getNotifiedSeq('tsk_exp')).toBe(105);

  // 2. Replaying sequence where prior unread reply is restored after approval expires notifies ONLY the reply (not action_required).
  const restoredBatch = [
    {
      seq: 110,
      kind: 'task.human_notify_updated',
      taskId: 'tsk_restore',
      payload: {
        taskId: 'tsk_restore',
        title: 'Restore Reply Task',
        humanSubscribed: true,
        humanUnread: true,
        humanAckSeq: 0,
        humanNotifySeq: 109,
        humanNotifyKind: 'reply',
        humanNotifySummary: 'Root cause identified',
      },
    },
    { seq: 111, kind: 'approval.requested', taskId: 'tsk_restore', payload: { approvalId: 'apr_2' } },
    {
      seq: 112,
      kind: 'task.human_notify_updated',
      taskId: 'tsk_restore',
      payload: {
        taskId: 'tsk_restore',
        title: 'Restore Reply Task',
        humanSubscribed: true,
        humanUnread: true,
        humanAckSeq: 0,
        humanNotifySeq: 111,
        humanNotifyKind: 'action_required',
        humanNotifySummary: '等待审批: run_command',
      },
    },
    { seq: 113, kind: 'approval.expired', taskId: 'tsk_restore', payload: { approvalId: 'apr_2', newState: 'expired' } },
    {
      seq: 114,
      kind: 'task.human_notify_updated',
      taskId: 'tsk_restore',
      payload: {
        taskId: 'tsk_restore',
        title: 'Restore Reply Task',
        humanSubscribed: true,
        humanUnread: true,
        humanAckSeq: 0,
        humanNotifySeq: 109,
        humanNotifyKind: 'reply',
        humanNotifySummary: 'Root cause identified',
        clearedActionSeq: 111,
      },
    },
  ];
  const qc = new QueryClient();
  const baseRow = {
    taskId: 'tsk_restore',
    projectId: 'proj_1',
    title: 'Restore Reply Task',
    humanSubscribed: true,
    humanUnread: true,
    humanNotifySeq: 111,
    humanNotifyKind: 'action_required',
    humanNotifySummary: '等待审批: run_command',
  };
  qc.setQueryData(['bootstrap'], { activeTasks: [baseRow] });
  for (const ev of restoredBatch) {
    const snap = parseHumanNotifyEvent(ev);
    if (snap) patchHumanNotifyAcrossCaches(qc, snap);
  }
  const cachedRestored = qc.getQueryData(['bootstrap']).activeTasks[0];
  expect(cachedRestored.humanUnread).toBe(true);
  expect(cachedRestored.humanNotifyKind).toBe('reply');
  expect(cachedRestored.humanNotifySeq).toBe(109);
  expect(cachedRestored.humanNotifySummary).toBe('Root cause identified');
  qc.clear();

  const res2 = collectEffectiveHumanNotifySnapshots(restoredBatch);
  expect(res2.suppressed).toHaveLength(0);
  expect(res2.active).toHaveLength(1);
  for (const snap of res2.active) dispatcher.observe(snap);
  expect(alerts).toEqual([
    { title: 'Restore Reply Task', body: 'Root cause identified', tag: 'orbit-task-tsk_restore' },
  ]);

  // 3. Multi-approval batch where only the first approval expired while the second stays open MUST keep action_required.
  const multiBatch = [
    { seq: 120, kind: 'approval.requested', taskId: 'tsk_multi', payload: { approvalId: 'apr_m1' } },
    { seq: 121, kind: 'approval.requested', taskId: 'tsk_multi', payload: { approvalId: 'apr_m2' } },
    {
      seq: 122,
      kind: 'task.human_notify_updated',
      taskId: 'tsk_multi',
      payload: {
        taskId: 'tsk_multi',
        title: 'Multi Approval Task',
        humanSubscribed: true,
        humanUnread: true,
        humanAckSeq: 0,
        humanNotifySeq: 121,
        humanNotifyKind: 'action_required',
        humanNotifySummary: '等待审批: second_cmd',
      },
    },
    { seq: 123, kind: 'approval.expired', taskId: 'tsk_multi', payload: { approvalId: 'apr_m1', newState: 'expired' } },
  ];
  const res3 = collectEffectiveHumanNotifySnapshots(multiBatch);
  expect(res3.suppressed).toHaveLength(0);
  expect(res3.active).toHaveLength(1);
  expect(res3.active[0].humanNotifyKind).toBe('action_required');

  // 4. Multi-approval batch where the LATEST approval (B) expires while the earlier approval (A) remains open
  // MUST fall back to A and notify A (never notifying the already-cancelled B).
  const cancelLatestBatch = [
    { seq: 130, kind: 'approval.requested', taskId: 'tsk_multi_latest', payload: { approvalId: 'apr_la' } },
    {
      seq: 131,
      kind: 'task.human_notify_updated',
      taskId: 'tsk_multi_latest',
      payload: {
        taskId: 'tsk_multi_latest',
        title: 'Concurrent Latest Cancel',
        humanSubscribed: true,
        humanUnread: true,
        humanAckSeq: 0,
        humanNotifySeq: 130,
        humanNotifyKind: 'action_required',
        humanNotifySummary: '等待审批: cmd_alpha（local）',
      },
    },
    { seq: 132, kind: 'approval.requested', taskId: 'tsk_multi_latest', payload: { approvalId: 'apr_lb' } },
    {
      seq: 133,
      kind: 'task.human_notify_updated',
      taskId: 'tsk_multi_latest',
      payload: {
        taskId: 'tsk_multi_latest',
        title: 'Concurrent Latest Cancel',
        humanSubscribed: true,
        humanUnread: true,
        humanAckSeq: 0,
        humanNotifySeq: 132,
        humanNotifyKind: 'action_required',
        humanNotifySummary: '等待审批: cmd_beta（local）',
      },
    },
    { seq: 134, kind: 'approval.expired', taskId: 'tsk_multi_latest', payload: { approvalId: 'apr_lb', newState: 'expired' } },
  ];
  const res4 = collectEffectiveHumanNotifySnapshots(cancelLatestBatch);
  expect(res4.suppressed).toHaveLength(0);
  expect(res4.active).toHaveLength(1);
  expect(res4.active[0].humanNotifySeq).toBe(130);
  expect(res4.active[0].humanNotifySummary).toBe('等待审批: cmd_alpha（local）');
  alerts.length = 0;
  for (const snap of res4.active) dispatcher.observe(snap);
  expect(alerts).toEqual([
    { title: 'Concurrent Latest Cancel', body: '等待审批: cmd_alpha（local）', tag: 'orbit-task-tsk_multi_latest' },
  ]);

  // 5. Hebi8 (_pa) notifications: suppressed when actively viewing _pa in focused window,
  //    delivered when away from _pa, and patched into ['hebi8-main'] query cache.
  let viewingPA = true;
  const paAlerts = [];
  const paDispatcher = createHumanNotificationDispatcher({
    storage: createMemoryStorage(),
    storageKey: 'test.paNotify',
    isDesktopEnabled: () => true,
    getActiveTaskIds: () => [],
    isViewingProject: (pid) => viewingPA && pid === '_pa',
    isDocumentHidden: () => false,
    hasDocumentFocus: () => true,
    navigateToTask: () => {},
    focusWindow: () => {},
    createNativeNotification: (title, options) => {
      paAlerts.push({ title, body: options.body, tag: options.tag });
      return { onclick: null };
    },
  });
  paDispatcher.seedBaseline(200);
  expect(
    paDispatcher.observe({
      taskId: 'tsk_pa_main',
      projectId: '_pa',
      title: 'Hebi8',
      humanSubscribed: true,
      humanUnread: true,
      humanNotifySeq: 205,
      humanNotifyKind: 'reply',
      humanNotifySummary: '前台可见时不重复弹窗',
    }),
  ).toEqual({ notified: false });
  expect(paAlerts).toHaveLength(0);

  viewingPA = false;
  expect(
    paDispatcher.observe({
      taskId: 'tsk_pa_main',
      projectId: '_pa',
      title: 'Hebi8',
      humanSubscribed: true,
      humanUnread: true,
      humanNotifySeq: 210,
      humanNotifyKind: 'reply',
      humanNotifySummary: '切到其他页面后收到回复提醒',
    }),
  ).toEqual({ notified: true });
  expect(paAlerts).toEqual([
    { title: 'Hebi8', body: '切到其他页面后收到回复提醒', tag: 'orbit-task-tsk_pa_main' },
  ]);

  const paQc = new QueryClient();
  paQc.setQueryData(['hebi8-main'], {
    task: {
      taskId: 'tsk_pa_main',
      projectId: '_pa',
      title: 'Hebi8',
      humanSubscribed: true,
      humanUnread: false,
      humanNotifySeq: 200,
    },
    nodes: [],
    pins: [],
  });
  patchHumanNotifyAcrossCaches(paQc, {
    taskId: 'tsk_pa_main',
    humanSubscribed: true,
    humanUnread: true,
    humanNotifySeq: 210,
    humanNotifyKind: 'reply',
    humanNotifySummary: '切到其他页面后收到回复提醒',
  });
  expect(paQc.getQueryData(['hebi8-main']).task).toMatchObject({
    humanSubscribed: true,
    humanUnread: true,
    humanNotifySeq: 210,
    humanNotifyKind: 'reply',
  });
});
