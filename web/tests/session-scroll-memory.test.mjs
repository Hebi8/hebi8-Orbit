// @vitest-environment happy-dom
import { createElement as h, act } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClientProvider } from '@tanstack/react-query';
import { api } from '../src/lib/api';
import { Sidebar } from '../src/components/Sidebar';
import { Minimap, clampDampedVirtualIndex, projectOrbitalNode } from '../src/session/Minimap';
import { SessionConversation } from '../src/session/SessionConversation';
import { TaskSubscriptionBell } from '../src/session/TaskSubscriptionBell';
import { useWorkbenchStore } from '../src/store/useWorkbenchStore';
import {
  computeSubpixelTopCompensation,
  MAX_SCROLL_MEMORY_ENTRIES,
  resetSessionScrollMemory,
  saveSessionScrollSnapshot,
  loadSessionScrollSnapshot,
} from '../src/session/useSessionScrollMemory';
import { makeTask } from './support/sessionFixtures.ts';
import { streamView, streamTimeline, streamAttempt, streamMessage } from './support/attemptStream.mjs';

function makeLongTimeline(taskId, opts = {}) {
  const turnCount = opts.turnCount ?? 5;
  const attempts = Array.from({ length: turnCount }, (_, idx) => {
    const no = idx + 1;
    return streamAttempt({
      attemptId: `${taskId}-a${no}`,
      taskId,
      attemptNo: no,
      promptText: `prompt-${no}`,
      startedAt: no * 1000,
      finishedAt: no * 1000 + 500,
    });
  });
  const recentAttemptRaw = {};
  const attemptRawComplete = {};
  for (const a of attempts) {
    recentAttemptRaw[a.attemptId] = [
      streamMessage({
        seq: a.attemptNo * 10,
        eventId: `ev-${a.attemptId}`,
        taskId,
        attemptId: a.attemptId,
        projectId: 'orbit',
        payload: { text: `reply-${a.attemptNo}` },
        createdAt: a.startedAt + 100,
      }),
    ];
    attemptRawComplete[a.attemptId] = true;
  }
  return streamTimeline({
    snapshotSeq: opts.snapshotSeq ?? 100,
    task: makeTask({
      taskId,
      projectId: 'orbit',
      title: opts.title ?? `Task ${taskId}`,
      goal: 'prompt-1',
      state: opts.state ?? 'done',
      requiredCapability: 'code',
      version: 2,
      readyVersion: 2,
      humanSubscribed: opts.humanSubscribed ?? true,
      humanUnread: opts.humanUnread ?? false,
      humanNotifySeq: opts.humanNotifySeq ?? 20,
      humanNotifyKind: opts.humanNotifyKind ?? 'completed',
      humanNotifySummary: opts.humanNotifySummary ?? 'done',
      createdAt: 500,
      updatedAt: 9000,
    }),
    attempts,
    recentAttemptRaw,
    attemptRawComplete,
  });
}

function mockStageLayout(stage, { scrollHeight, clientHeight, turnHeights = 300 }) {
  const heights = Array.isArray(turnHeights) ? turnHeights : null;
  let currentScrollHeight = scrollHeight;
  Object.defineProperty(stage, 'scrollHeight', { configurable: true, get: () => currentScrollHeight });
  Object.defineProperty(stage, 'clientHeight', { configurable: true, get: () => clientHeight });
  stage.getBoundingClientRect = () => ({
    top: 50,
    bottom: 50 + clientHeight,
    left: 0,
    right: 800,
    width: 800,
    height: clientHeight,
    x: 0,
    y: 50,
    toJSON() {},
  });
  stage.scrollTo = ({ top }) => {
    stage.scrollTop = top;
  };
  let perTurnHeights = heights;
  const applyTurnRects = () => {
    const turns = stage.querySelectorAll('[data-turn-anchor]');
    let offset = 0;
    turns.forEach((el, idx) => {
      const hVal = perTurnHeights ? (perTurnHeights[idx] ?? 300) : turnHeights;
      const start = offset;
      offset += hVal;
      el.getBoundingClientRect = () => {
        const top = 50 + start - stage.scrollTop;
        return {
          top,
          bottom: top + hVal,
          left: 0,
          right: 760,
          width: 760,
          height: hVal,
          x: 0,
          y: top,
          toJSON() {},
        };
      };
    });
  };
  applyTurnRects();
  return {
    updateHeights(nextHeights, nextScrollHeight) {
      perTurnHeights = nextHeights;
      currentScrollHeight = nextScrollHeight;
      applyTurnRects();
    },
  };
}

test('session scroll memory restores reading anchor without ResizeObserver pulling to bottom, and unread-while-away shows jump pill + acks on click', async () => {
  resetSessionScrollMemory(true);
  const { client, host, root } = streamView();

  const activeRoCallbacks = new Set();
  const origRO = globalThis.ResizeObserver;
  globalThis.ResizeObserver = class {
    constructor(cb) {
      this._cb = cb;
    }
    observe() {
      activeRoCallbacks.add(this._cb);
    }
    disconnect() {
      activeRoCallbacks.delete(this._cb);
    }
  };

  vi.spyOn(api, 'getAttemptRaw').mockResolvedValue({ attemptId: '', events: [] });
  const ackCalls = [];
  vi.spyOn(api, 'ackTaskHumanNotify').mockImplementation(async (taskId, upToSeq) => {
    ackCalls.push({ taskId, upToSeq });
    return {
      taskId,
      humanSubscribed: true,
      humanUnread: false,
      humanAckSeq: upToSeq ?? 50,
      humanNotifySeq: upToSeq ?? 50,
      humanNotifyKind: 'reply',
      humanNotifySummary: 'New answer',
    };
  });

  const tlA = makeLongTimeline('tsk-a', { humanNotifySeq: 20, humanUnread: false });
  const tlB = makeLongTimeline('tsk-b', { humanNotifySeq: 20, humanUnread: false });

  try {
    // 1. Mount Session A -> no prior memory -> sticks to bottom.
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-a', tl: tlA })));
    });
    const stageA = host.querySelector('.stage');
    mockStageLayout(stageA, { scrollHeight: 1500, clientHeight: 400, turnHeights: 300 });

    // User scrolls up to turn 2 (scrollTop = 360 -> a2 starts at top 300, so offset = -60 relative to stageTop).
    await act(async () => {
      stageA.scrollTop = 360;
      stageA.dispatchEvent(new Event('scroll'));
    });

    // Floating pill appears: "回到底部".
    expect(host.querySelector('.stage-jump-pill')?.textContent).toContain('回到底部');

    // ResizeObserver firing while scrolled up MUST NOT yank stage back to bottom!
    await act(async () => {
      for (const cb of activeRoCallbacks) cb();
    });
    expect(stageA.scrollTop).toBe(360);

    // 2. Switch to Session B -> Session A snapshot saved cleanly.
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-b', tl: tlB })));
    });
    const savedA = loadSessionScrollSnapshot('tsk-a:');
    expect(savedA?.atBottom).toBe(false);
    expect(savedA?.anchorId).toBe('tsk-a-a2');
    expect(savedA?.anchorOffset).toBe(-60);
    expect(savedA?.lastSeenSeq).toBe(20);

    // 3. Switch back to Session A: turn 1 grows asynchronously from 300px -> 420px during ResizeObserver hydration!
    //    Anchor restoration MUST re-align a2 back to exact offset -60 (scrollTop = 420 - (-60) = 480px)!
    const tlAUpdated = makeLongTimeline('tsk-a', {
      turnCount: 6,
      humanNotifySeq: 50,
      humanUnread: true,
      humanNotifyKind: 'reply',
      humanNotifySummary: 'New answer',
    });
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-a', tl: tlAUpdated })));
    });
    const stageAReturn = host.querySelector('.stage');
    const layoutCtrl = mockStageLayout(stageAReturn, {
      scrollHeight: 1800,
      clientHeight: 400,
      turnHeights: [300, 300, 300, 300, 300, 300],
    });
    // Async prose hydration grows turn 1 from 300px to 420px -> ResizeObserver recalibrates a2 to exact offset -60 (scrollTop === 480)!
    layoutCtrl.updateHeights([420, 300, 300, 300, 300, 300], 1920);
    await act(async () => {
      for (const cb of activeRoCallbacks) cb();
    });
    expect(stageAReturn.scrollTop).toBe(480);

    // 4. Stale local placeholder timeline (displayOnly=true, seq=20) -> real timeline (displayOnly=false, seq=50):
    //    User left atBottom=true @seq=20; reopening with stale placeholder MUST NOT stick to bottom or auto-ack when real seq=50 arrives!
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-b', tl: tlB })));
    });
    saveSessionScrollSnapshot('tsk-a:', {
      atBottom: true,
      anchorId: 'tsk-a-a5',
      anchorOffset: 0,
      scrollTop: 1100,
      lastSeenSeq: 20,
    });

    const tlAPlaceholder = makeLongTimeline('tsk-a', { turnCount: 5, humanNotifySeq: 20, humanUnread: false });
    await act(async () => {
      root.render(
        h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-a', tl: tlAPlaceholder, displayOnly: true })),
      );
    });
    const stageAUnread = host.querySelector('.stage');
    mockStageLayout(stageAUnread, { scrollHeight: 1800, clientHeight: 400, turnHeights: 300 });

    // Real timeline arrives with newer seq=50 -> re-evaluates restore, restores a5 (scrollTop=1200, NOT 1800), shows jump pill, zero auto-ack!
    await act(async () => {
      root.render(
        h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-a', tl: tlAUpdated, displayOnly: false })),
      );
    });
    mockStageLayout(stageAUnread, { scrollHeight: 1800, clientHeight: 400, turnHeights: 300 });
    await act(async () => {
      for (const cb of activeRoCallbacks) cb();
    });
    expect(stageAUnread.scrollTop).toBe(1200);
    const pill = host.querySelector('.stage-jump-pill');
    expect(pill).not.toBeNull();
    expect(pill.textContent).toContain('有新回复 · 回到最新');
    expect(ackCalls).toHaveLength(0);

    // 5. Clicking the floating pill scrolls to bottom and triggers human-ack immediately!
    await act(async () => {
      pill.click();
    });
    expect(stageAUnread.scrollTop).toBe(1800);
    expect(host.querySelector('.stage-jump-pill')).toBeNull();
    expect(ackCalls).toEqual([{ taskId: 'tsk-a', upToSeq: 50 }]);
  } finally {
    globalThis.ResizeObserver = origRO;
    await act(async () => root.unmount());
    client.clear();
    resetSessionScrollMemory(true);
  }
});

test('Sidebar shows unread dots for subscribed unread tasks (with action_required accent) and TaskSubscriptionBell toggles subscription + requests Notification permission', async () => {
  const { client, host, root } = streamView();

  const taskReply = makeTask({
    taskId: 'tsk-reply',
    projectId: 'proj-1',
    title: 'Reply Unread Task',
    state: 'done',
    humanSubscribed: true,
    humanUnread: true,
    humanNotifySeq: 30,
    humanNotifyKind: 'reply',
    humanNotifySummary: 'New message',
    updatedAt: 2000,
  });
  const taskAction = makeTask({
    taskId: 'tsk-action',
    projectId: 'proj-1',
    title: 'Approval Needed Task',
    state: 'waiting_approval',
    humanSubscribed: true,
    humanUnread: true,
    humanNotifySeq: 35,
    humanNotifyKind: 'action_required',
    humanNotifySummary: 'Approve command',
    updatedAt: 3000,
  });
  const taskMuted = makeTask({
    taskId: 'tsk-muted',
    projectId: 'proj-1',
    title: 'Muted Task',
    state: 'done',
    humanSubscribed: false,
    humanUnread: false,
    humanNotifySeq: 40,
    updatedAt: 1000,
  });

  const boot = {
    workspaceName: 'Test Workspace',
    projects: [
      {
        projectId: 'proj-1',
        displayName: 'Orbit',
        repoIdentity: 'repo:orbit',
        defaultBranch: 'master',
        mirrorBarePath: '',
        defaultCapability: 'primary-dev',
        defaultAdapter: 'agy',
        ideScheme: 'cursor',
        anchors: {},
        activeTaskCount: 2,
        blockedTaskCount: 1,
        archived: false,
        updatedAt: 3000,
      },
    ],
    machines: [],
    openInboxItems: [],
    activeTasks: [taskAction],
    paThreads: [],
    paState: { paId: 'default', lastReadEventSeq: 0, focusPointers: [], updatedAt: 0 },
    snapshotSeq: 40,
  };

  vi.spyOn(api, 'listProjectTasks').mockResolvedValue([taskAction, taskReply, taskMuted]);
  vi.spyOn(api, 'getBusBackplane').mockResolvedValue({
    status: { enabled: true, healthy: true, url: '' },
    counts: { deadLetterCount: 0, failingRssCount: 0, openHopAlertCount: 0, pendingWakeCount: 0, activeScheduleCount: 0, openGateCount: 0 },
    unavailable: [],
    sampledAt: 40,
    wakeRuns: [],
    wakeTickets: [],
    mailboxes: [],
    subscriptions: [],
    recentFeedItems: [],
    gates: [],
    reviewGates: [],
    barriers: [],
    wakeupEdges: [],
    alerts: [],
  });
  vi.spyOn(api, 'getTaskTimeline').mockResolvedValue(makeLongTimeline('tsk-reply'));
  const subCalls = [];
  vi.spyOn(api, 'updateTaskSubscription').mockImplementation(async (taskId, subscribed) => {
    subCalls.push({ taskId, subscribed });
    return {
      taskId,
      humanSubscribed: subscribed,
      humanUnread: false,
      humanAckSeq: 40,
      humanNotifySeq: 40,
    };
  });

  let permRequested = 0;
  const origNotification = globalThis.Notification;
  globalThis.Notification = class {
    static permission = 'default';
    static async requestPermission() {
      permRequested += 1;
      return 'granted';
    }
  };

  try {
    // 1. Viewing home -> both subscribed unread tasks display unread indicators (action_required has .is-action).
    await act(async () => {
      root.render(
        h(
          QueryClientProvider,
          { client },
          h(Sidebar, { boot, route: { name: 'home' } }),
        ),
      );
    });
    await vi.waitFor(() => {
      expect(host.querySelector('[data-human-unread="reply"]')).not.toBeNull();
      expect(host.querySelector('[data-human-unread="action_required"].is-action')).not.toBeNull();
    });

    // 2. When actively viewing tsk-reply, its sidebar unread dot hides.
    await act(async () => {
      root.render(
        h(
          QueryClientProvider,
          { client },
          h(Sidebar, { boot, route: { name: 'session', taskId: 'tsk-reply' } }),
        ),
      );
    });
    expect(host.querySelector('[data-human-unread="reply"]')).toBeNull();
    expect(host.querySelector('[data-human-unread="action_required"]')).not.toBeNull();

    // 3. TaskSubscriptionBell on muted task toggles ON and triggers Notification.requestPermission() once.
    await act(async () => {
      root.render(
        h(
          QueryClientProvider,
          { client },
          h(TaskSubscriptionBell, { task: taskMuted }),
        ),
      );
    });
    const bellBtn = host.querySelector('.sub-bell-btn');
    expect(bellBtn).not.toBeNull();
    await act(async () => {
      bellBtn.click();
    });
    expect(permRequested).toBe(1);
    expect(subCalls).toEqual([{ taskId: 'tsk-muted', subscribed: true }]);
  } finally {
    globalThis.Notification = origNotification;
    await act(async () => root.unmount());
    client.clear();
  }
});

test('read-event anchor sync emits highest visible data-read-seq and cross-device seenEventId restores viewport when evicted or ahead of local Top-10 LRU', async () => {
  vi.useFakeTimers();
  resetSessionScrollMemory(true);
  useWorkbenchStore.setState({ seenEvents: {}, review: null });
  const { client, host, root } = streamView();
  const rawMap = new Map();
  vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (aid) => ({
    attemptId: aid,
    events: rawMap.get(aid) ?? [],
  }));
  const seenCalls = [];
  vi.spyOn(api, 'markTasksSeen').mockImplementation(async (req) => {
    seenCalls.push(req.entries);
    const seenEvents = {};
    for (const e of req.entries ?? []) {
      if (e.seenEventSeq) seenEvents[e.taskId] = { seq: e.seenEventSeq, eventId: e.seenEventId };
    }
    return { seenTasks: {}, seenEvents };
  });

  const hydrateRawFor = (tl) => {
    for (const [aid, evs] of Object.entries(tl.recentAttemptRaw ?? {})) {
      rawMap.set(aid, evs);
      client.setQueryData(['attempt-raw', aid], evs);
    }
  };

  const mockReadAnchorLayout = (stage, rowHeight = 300, clientHeight = 400) => {
    const anchors = [...stage.querySelectorAll('[data-read-anchor]')];
    const totalH = Math.max(anchors.length * rowHeight, clientHeight);
    Object.defineProperty(stage, 'scrollHeight', { configurable: true, get: () => totalH });
    Object.defineProperty(stage, 'clientHeight', { configurable: true, get: () => clientHeight });
    stage.getBoundingClientRect = () => ({
      top: 50, bottom: 50 + clientHeight, left: 0, right: 800, width: 800, height: clientHeight, x: 0, y: 50, toJSON() {},
    });
    anchors.forEach((el, idx) => {
      const start = idx * rowHeight;
      el.getBoundingClientRect = () => {
        const top = 50 + start - stage.scrollTop;
        return { top, bottom: top + rowHeight, left: 0, right: 760, width: 760, height: rowHeight, x: 0, y: top, toJSON() {} };
      };
    });
    return anchors;
  };

  try {
    // 1. Assistant reply elements (both MsgSegmentRow/TurnDetailBlock and BusReplyRow) carry data-read-anchor and data-read-seq,
    //    and scrolling syncs the highest visible seq to POST /api/tasks/seen.
    const tlSync = makeLongTimeline('tsk-sync', { turnCount: 5, humanNotifySeq: 50 });
    // Turn 2 uses bus_say with detail to verify BusReplyRow + attached TurnDetailBlock anchors too.
    tlSync.recentAttemptRaw['tsk-sync-a2'] = [
      streamMessage({
        seq: 20,
        eventId: 'ev-tsk-sync-a2',
        taskId: 'tsk-sync',
        attemptId: 'tsk-sync-a2',
        projectId: 'orbit',
        payload: { source: 'bus_say', phase: 'final_answer', text: 'bus-reply-2', detail: 'detail-2' },
        createdAt: 2100,
      }),
    ];
    hydrateRawFor(tlSync);
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-sync', tl: tlSync })));
    });
    const stage1 = host.querySelector('.stage');
    const anchors1 = mockReadAnchorLayout(stage1, 300, 400);
    // 4 MsgSegmentRow TurnDetailBlocks + 1 BusReplyRow bubble + 1 attached TurnDetailBlock = 6 anchors.
    expect(anchors1).toHaveLength(6);
    expect(stage1.querySelector('.bus-reply-seg[data-read-anchor="ev-tsk-sync-a2"]')?.getAttribute('data-read-seq')).toBe('20');
    expect(stage1.querySelector('.turn-detail-card.is-attached[data-read-anchor="ev-tsk-sync-a2~detail"]')?.getAttribute('data-read-event-id')).toBe('ev-tsk-sync-a2');
    expect(stage1.querySelector('.turn-detail-card.is-attached[data-read-anchor="ev-tsk-sync-a2~detail"]')?.getAttribute('data-read-seq')).toBe('20');
    expect(stage1.querySelector('[data-read-anchor="ev-tsk-sync-a3"]')?.getAttribute('data-read-seq')).toBe('30');

    // Scroll to view top anchors (scrollTop=0 -> anchor 0 [0..300] seq=10 and anchor 1 [300..600] seq=20 overlap viewport [0..400]).
    await act(async () => {
      stage1.scrollTop = 0;
      stage1.dispatchEvent(new Event('scroll'));
      await vi.advanceTimersByTimeAsync(400);
    });
    expect(
      seenCalls.some((batch) =>
        batch.some((e) => e.taskId === 'tsk-sync' && e.seenEventSeq === 20 && e.seenEventId === 'ev-tsk-sync-a2'),
      ),
    ).toBe(true);

    // 2. Evict 'tsk-evicted' from local Top-10 LRU by filling 10 other sessions; reopen with remote seenEventId='ev-tsk-evicted-a3' (seq 30 < latest 50).
    for (let i = 1; i <= MAX_SCROLL_MEMORY_ENTRIES; i++) {
      saveSessionScrollSnapshot(`tsk-fill-${i}:`, {
        atBottom: false, anchorId: `a-${i}`, anchorOffset: -10, scrollTop: 100, lastSeenSeq: 1,
      });
    }
    expect(loadSessionScrollSnapshot('tsk-evicted:')).toBeUndefined();

    const tlEvicted = makeLongTimeline('tsk-evicted', { turnCount: 5, humanNotifySeq: 50 });
    tlEvicted.task.seenEventSeq = 30;
    tlEvicted.task.seenEventId = 'ev-tsk-evicted-a3';
    hydrateRawFor(tlEvicted);
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-evicted', tl: tlEvicted })));
    });
    const stageEv = host.querySelector('.stage');
    mockReadAnchorLayout(stageEv, 300, 400);
    const tlEvicted6 = makeLongTimeline('tsk-evicted', { turnCount: 6, humanNotifySeq: 60 });
    tlEvicted6.task.seenEventSeq = 30;
    tlEvicted6.task.seenEventId = 'ev-tsk-evicted-a3';
    hydrateRawFor(tlEvicted6);
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-evicted', tl: tlEvicted6 })));
    });
    // Anchor #3 starts at 600px; restored with top offset 16px -> scrollTop = 600 - 16 = 584px.
    expect(stageEv.scrollTop).toBe(584);

    // 3. When remote device read ALL the way through the latest assistant reply (seq 50), open sticks to bottom.
    const tlAllRead = makeLongTimeline('tsk-remote-all', { turnCount: 5, humanNotifySeq: 50 });
    tlAllRead.task.seenEventSeq = 50;
    tlAllRead.task.seenEventId = 'ev-tsk-remote-all-a5';
    hydrateRawFor(tlAllRead);
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-remote-all', tl: tlAllRead })));
    });
    const stageAll = host.querySelector('.stage');
    mockReadAnchorLayout(stageAll, 300, 400);
    expect(host.querySelector('.stage-jump-pill')).toBeNull();
  } finally {
    await act(async () => root.unmount());
    client.clear();
    vi.restoreAllMocks();
    vi.useRealTimers();
  }
});

test('Orbital Turn Ring enforces damped_arc non-wrapping stops at turn 1 and turn N, shows #N · HH:mm readout, and jumps on click including last turn n-1', async () => {
  // Pure damped_arc math invariants: strictly non-wrapping with asymptotic rubber-band resistance.
  expect(clampDampedVirtualIndex(0, 120)).toBe(0);
  expect(clampDampedVirtualIndex(119, 120)).toBe(119);
  expect(clampDampedVirtualIndex(-50, 120)).toBeLessThan(0);
  expect(clampDampedVirtualIndex(-50, 120)).toBeGreaterThan(-0.45);
  expect(clampDampedVirtualIndex(200, 120)).toBeGreaterThan(119);
  expect(clampDampedVirtualIndex(200, 120)).toBeLessThan(119.45);

  const focalProj = projectOrbitalNode(50, 50);
  const edgeProj = projectOrbitalNode(54, 50);
  expect(focalProj.x).toBeGreaterThan(edgeProj.x);
  expect(focalProj.scale).toBeGreaterThan(edgeProj.scale);
  expect(focalProj.opacity).toBeGreaterThan(edgeProj.opacity);

  // Rendered 120-turn Orbital Turn Ring: wheel through 120 turns, damped stop at 0 and 119, click last turn.
  const host = document.createElement('div');
  document.body.appendChild(host);
  const root = createRoot(host);
  const stageRef = { current: document.createElement('div') };
  const tl = makeLongTimeline('tsk-ring', { turnCount: 120 });
  tl.approvals = [{
    approvalId: 'ap-119',
    taskId: 'tsk-ring',
    attemptId: 'tsk-ring-a120',
    kind: 'acp_tool_permission',
    state: 'pending',
    requestedBy: 'agent',
    title: 'Approve last turn',
    createdAt: 120_000,
    updatedAt: 120_000,
  }];
  tl.attempts[118].state = 'failed';
  const jumped = [];

  try {
    await act(async () => {
      root.render(h(Minimap, { tl, stageRef, onJumpToAttempt: (aid) => jumped.push(aid) }));
    });
    const minimap = host.querySelector('.minimap.orbital-minimap');
    const ring = host.querySelector('.orbital-ring');
    expect(minimap?.getAttribute('data-boundary')).toBe('damped_arc');
    expect(minimap?.querySelectorAll('.tick').length).toBeLessThanOrEqual(9);
    expect(minimap?.querySelectorAll('.tick').length).toBeGreaterThanOrEqual(5);

    // Wheel downward past end (n - 1 = 119) -> damped stop at Turn 120 (never wraps to Turn 1!).
    await act(async () => {
      for (let i = 0; i < 6; i++) {
        ring.dispatchEvent(new WheelEvent('wheel', { deltaY: 240, bubbles: true, cancelable: true }));
      }
    });
    expect(minimap?.getAttribute('data-focal-index')).toBe('119');
    expect(minimap?.getAttribute('data-edge-bump')).toBe('end');
    expect(minimap?.querySelector('.orbital-readout')?.textContent).toContain('#120');

    // Verify semantic classes on last turn (ap) and previous failed turn (warn) and click last turn (index 119).
    const lastBtn = minimap?.querySelector('button[data-turn-index="119"]');
    const warnBtn = minimap?.querySelector('button[data-turn-index="118"]');
    expect(lastBtn?.getAttribute('title')).toBe('第 120 轮');
    expect(lastBtn?.classList.contains('ap')).toBe(true);
    expect(warnBtn?.classList.contains('warn')).toBe(true);

    await act(async () => {
      lastBtn.click();
    });
    expect(jumped).toEqual(['tsk-ring-a120']);

    // Wheel strongly upward all the way to Turn 1 (index 0) -> damped stop at 0 (never wraps to 119!).
    await act(async () => {
      for (let i = 0; i < 45; i++) {
        ring.dispatchEvent(new WheelEvent('wheel', { deltaY: -240, bubbles: true, cancelable: true }));
      }
    });
    expect(minimap?.getAttribute('data-focal-index')).toBe('0');
    expect(minimap?.getAttribute('data-edge-bump')).toBe('start');
    expect(minimap?.querySelector('.orbital-readout')?.textContent).toContain('#1');

    const firstBtn = minimap?.querySelector('button[data-turn-index="0"]');
    expect(firstBtn?.getAttribute('title')).toBe('第 1 轮');
    await act(async () => {
      firstBtn.click();
    });
    expect(jumped).toEqual(['tsk-ring-a120', 'tsk-ring-a1']);

    // Real pointer sequence on node click: pointerdown must NOT capture on parent ring before drag threshold.
    const captureCalls = [];
    ring.setPointerCapture = (pid) => { captureCalls.push(pid); };
    ring.hasPointerCapture = () => captureCalls.length > 0;
    ring.releasePointerCapture = () => {};
    await act(async () => {
      for (let i = 0; i < 45; i++) {
        ring.dispatchEvent(new WheelEvent('wheel', { deltaY: 240, bubbles: true, cancelable: true }));
      }
    });
    const lastBtn2 = minimap?.querySelector('button[data-turn-index="119"]');
    await act(async () => {
      lastBtn2.dispatchEvent(new PointerEvent('pointerdown', { pointerId: 7, button: 0, clientY: 112, bubbles: true }));
      lastBtn2.dispatchEvent(new PointerEvent('pointerup', { pointerId: 7, button: 0, clientY: 112, bubbles: true }));
      lastBtn2.dispatchEvent(new MouseEvent('click', { bubbles: true }));
    });
    expect(captureCalls).toEqual([]);
    expect(jumped).toEqual(['tsk-ring-a120', 'tsk-ring-a1', 'tsk-ring-a120']);

    // Real vertical drag past 4px threshold captures pointer on parent ring and jumps on pointerup.
    await act(async () => {
      ring.dispatchEvent(new PointerEvent('pointerdown', { pointerId: 9, button: 0, buttons: 1, clientY: 112, bubbles: true }));
      ring.dispatchEvent(new PointerEvent('pointermove', { pointerId: 9, button: 0, buttons: 1, clientY: 64, bubbles: true }));
      ring.dispatchEvent(new PointerEvent('pointerup', { pointerId: 9, button: 0, buttons: 0, clientY: 64, bubbles: true }));
    });
    expect(captureCalls).toEqual([9]);
    expect(jumped).toEqual(['tsk-ring-a120', 'tsk-ring-a1', 'tsk-ring-a120', 'tsk-ring-a118']);

    // Uncaptured pointerdown followed by pointerleave (released outside ring) MUST NOT ghost-drag when mouse re-enters with buttons=0.
    const focalBeforeLeave = minimap?.getAttribute('data-focal-index');
    await act(async () => {
      ring.dispatchEvent(new PointerEvent('pointerdown', { pointerId: 1, pointerType: 'mouse', button: 0, buttons: 1, clientY: 112, bubbles: true }));
      ring.dispatchEvent(new PointerEvent('pointerleave', { pointerId: 1, pointerType: 'mouse', button: 0, buttons: 1, clientY: 113, bubbles: false }));
      ring.dispatchEvent(new PointerEvent('pointermove', { pointerId: 1, pointerType: 'mouse', button: 0, buttons: 0, clientY: 16, bubbles: true }));
    });
    expect(captureCalls).toEqual([9]);
    expect(minimap?.getAttribute('data-focal-index')).toBe(focalBeforeLeave);
  } finally {
    await act(async () => root.unmount());
    host.remove();
  }
});

test('scroll memory avoids downward drift on repeated reopen, syncs same-turn appended replies, and restores exact pixel offset inside attached Detail', async () => {
  vi.useFakeTimers();
  resetSessionScrollMemory(true);
  useWorkbenchStore.setState({ seenEvents: {}, review: null });
  const { client, host, root } = streamView();
  const activeRoCallbacks = new Set();
  const origRO = globalThis.ResizeObserver;
  globalThis.ResizeObserver = class {
    constructor(cb) { this._cb = cb; }
    observe() { activeRoCallbacks.add(this._cb); }
    disconnect() { activeRoCallbacks.delete(this._cb); }
  };

  const rawMap = new Map();
  vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (aid) => ({
    attemptId: aid,
    events: rawMap.get(aid) ?? [],
  }));
  const seenCalls = [];
  vi.spyOn(api, 'markTasksSeen').mockImplementation(async (req) => {
    seenCalls.push(req.entries);
    const seenEvents = {};
    for (const e of req.entries ?? []) {
      if (e.seenEventSeq) seenEvents[e.taskId] = { seq: e.seenEventSeq, eventId: e.seenEventId };
    }
    return { seenTasks: {}, seenEvents };
  });

  const hydrateRawFor = (tl) => {
    for (const [aid, evs] of Object.entries(tl.recentAttemptRaw ?? {})) {
      rawMap.set(aid, evs);
      client.setQueryData(['attempt-raw', aid], evs);
    }
  };

  const mockAnchorRects = (stage, rects, clientHeight = 400) => {
    const anchors = [...stage.querySelectorAll('[data-read-anchor]')];
    const totalH = rects.reduce((acc, r) => Math.max(acc, r.top + r.height), clientHeight);
    const maxScrollTop = Math.max(0, totalH - clientHeight);
    let curScrollTop = Math.max(0, Math.min(stage.scrollTop || 0, maxScrollTop));
    Object.defineProperty(stage, 'scrollHeight', { configurable: true, get: () => totalH });
    Object.defineProperty(stage, 'clientHeight', { configurable: true, get: () => clientHeight });
    Object.defineProperty(stage, 'scrollTop', {
      configurable: true,
      get: () => curScrollTop,
      set: (v) => { curScrollTop = Math.max(0, Math.min(Number(v) || 0, maxScrollTop)); },
    });
    stage.getBoundingClientRect = () => ({
      top: 50, bottom: 50 + clientHeight, left: 0, right: 800, width: 800, height: clientHeight, x: 0, y: 50, toJSON() {},
    });
    anchors.forEach((el, idx) => {
      const box = rects[idx] ?? { top: idx * 200, height: 200 };
      el.getBoundingClientRect = () => {
        const top = 50 + box.top - curScrollTop;
        return { top, bottom: top + box.height, left: 0, right: 760, width: 760, height: box.height, x: 0, y: top, toJSON() {} };
      };
    });
    return anchors;
  };

  try {
    // 1. Repeatedly opening a remote-restored session without scrolling MUST NOT drift downward after visible read-event sync.
    const tlDrift = makeLongTimeline('tsk-drift', { turnCount: 8, humanNotifySeq: 80 });
    tlDrift.task.seenEventSeq = 30;
    tlDrift.task.seenEventId = 'ev-tsk-drift-a3';
    hydrateRawFor(tlDrift);
    const tlOther = makeLongTimeline('tsk-other', { turnCount: 2, humanNotifySeq: 20 });
    hydrateRawFor(tlOther);

    const driftRects = Array.from({ length: 8 }, (_, idx) => ({ top: idx * 200, height: 200 }));
    const openPositions = [];
    for (let round = 0; round < 3; round++) {
      const synced = useWorkbenchStore.getState().seenEvents['tsk-drift'];
      const curTl = {
        ...tlDrift,
        task: {
          ...tlDrift.task,
          seenEventSeq: synced?.seq ?? 30,
          seenEventId: synced?.eventId ?? 'ev-tsk-drift-a3',
        },
      };
      await act(async () => {
        root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-drift', tl: curTl })));
      });
      const stage = host.querySelector('.stage');
      mockAnchorRects(stage, driftRects, 450);
      await act(async () => {
        for (const cb of activeRoCallbacks) cb();
        await vi.advanceTimersByTimeAsync(400);
      });
      openPositions.push(stage.scrollTop);
      // Leave session without scrolling.
      await act(async () => {
        root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-other', tl: tlOther })));
      });
    }
    // ev-tsk-drift-a3 top=400, restored with top offset 16 -> 384 across ALL 3 opens (zero drift even though seq synced to 50!).
    expect(useWorkbenchStore.getState().seenEvents['tsk-drift']?.seq).toBe(50);
    expect(openPositions).toEqual([384, 384, 384]);

    // 2. Appending a new visible reply inside the SAME turn (attemptCount unchanged) triggers read-event sync after auto-stick.
    seenCalls.length = 0;
    const tlSameTurn = makeLongTimeline('tsk-same', { turnCount: 1, humanNotifySeq: 60 });
    tlSameTurn.recentAttemptRaw['tsk-same-a1'] = [
      streamMessage({
        seq: 60,
        eventId: 'ev-60',
        taskId: 'tsk-same',
        attemptId: 'tsk-same-a1',
        projectId: 'orbit',
        payload: { source: 'bus_say', phase: 'commentary', text: 'first-say' },
        createdAt: 1100,
      }),
    ];
    hydrateRawFor(tlSameTurn);
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-same', tl: tlSameTurn })));
    });
    const stageSame = host.querySelector('.stage');
    mockAnchorRects(stageSame, [{ top: 0, height: 120 }], 400);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(400);
    });
    expect(seenCalls.some((b) => b.some((e) => e.taskId === 'tsk-same' && e.seenEventSeq === 60))).toBe(true);

    // Append event 61 to the exact same attempt (attemptCount stays 1).
    const evs61 = [
      ...tlSameTurn.recentAttemptRaw['tsk-same-a1'],
      streamMessage({
        seq: 61,
        eventId: 'ev-61',
        taskId: 'tsk-same',
        attemptId: 'tsk-same-a1',
        projectId: 'orbit',
        payload: { source: 'bus_say', phase: 'final_answer', text: 'second-say-same-turn' },
        createdAt: 1200,
      }),
    ];
    rawMap.set('tsk-same-a1', evs61);
    await act(async () => {
      client.setQueryData(['attempt-raw', 'tsk-same-a1'], evs61);
      await vi.advanceTimersByTimeAsync(1);
    });
    const anchorsAfter = mockAnchorRects(stageSame, [{ top: 0, height: 300 }, { top: 320, height: 280 }], 400);
    expect(anchorsAfter).toHaveLength(2);
    await act(async () => {
      for (const cb of activeRoCallbacks) cb();
      await vi.advanceTimersByTimeAsync(400);
    });
    expect(stageSame.scrollTop).toBe(200);
    expect(
      seenCalls.some((b) => b.some((e) => e.taskId === 'tsk-same' && e.seenEventSeq === 61 && e.seenEventId === 'ev-61')),
    ).toBe(true);

    // 3. Say + attached Detail use unique local anchor (ev-6~detail) for exact pixel restore while syncing canonical eventId (ev-6).
    seenCalls.length = 0;
    const tlDetail = makeLongTimeline('tsk-detail', { turnCount: 2, humanNotifySeq: 70 });
    tlDetail.recentAttemptRaw['tsk-detail-a1'] = [
      streamMessage({
        seq: 60,
        eventId: 'ev-6',
        taskId: 'tsk-detail',
        attemptId: 'tsk-detail-a1',
        projectId: 'orbit',
        payload: { source: 'bus_say', phase: 'final_answer', text: 'say-6', detail: 'long-detail-6' },
        createdAt: 1100,
      }),
    ];
    tlDetail.recentAttemptRaw['tsk-detail-a2'] = [
      streamMessage({
        seq: 70,
        eventId: 'ev-7',
        taskId: 'tsk-detail',
        attemptId: 'tsk-detail-a2',
        projectId: 'orbit',
        payload: { source: 'bus_say', phase: 'final_answer', text: 'say-7' },
        createdAt: 2100,
      }),
    ];
    hydrateRawFor(tlDetail);
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-detail', tl: tlDetail })));
    });
    const stageDet = host.querySelector('.stage');
    // Anchors: [0]=Say ev-6 (0..200), [1]=Detail ev-6~detail (300..900), [2]=Say ev-7 (950..1150)
    const detRects = [
      { top: 0, height: 200 },
      { top: 300, height: 600 },
      { top: 950, height: 200 },
    ];
    mockAnchorRects(stageDet, detRects, 400);

    // Flush initial programmatic-scroll rAF, then scroll into attached Detail block at scrollTop = 387
    // (Say is out of view; Detail straddles top at offset -87).
    await act(async () => {
      await vi.advanceTimersByTimeAsync(20);
      stageDet.scrollTop = 387;
      stageDet.dispatchEvent(new Event('scroll'));
      await vi.advanceTimersByTimeAsync(400);
    });
    // Synced eventId MUST be canonical 'ev-6' (never 'ev-6~detail').
    expect(
      seenCalls.some((b) => b.some((e) => e.taskId === 'tsk-detail' && e.seenEventSeq === 60 && e.seenEventId === 'ev-6')),
    ).toBe(true);

    // Switch away and return -> exact pixel scrollTop MUST restore to 387 (NOT jump back to 300!).
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-other', tl: tlOther })));
    });
    expect(loadSessionScrollSnapshot('tsk-detail:')?.anchorId).toBe('ev-6~detail');
    expect(loadSessionScrollSnapshot('tsk-detail:')?.anchorOffset).toBe(-87);

    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-detail', tl: tlDetail })));
    });
    const stageDetReturn = host.querySelector('.stage');
    mockAnchorRects(stageDetReturn, detRects, 400);
    await act(async () => {
      for (const cb of activeRoCallbacks) cb();
    });
    expect(stageDetReturn.scrollTop).toBe(387);
  } finally {
    globalThis.ResizeObserver = origRO;
    await act(async () => root.unmount());
    client.clear();
    vi.restoreAllMocks();
    vi.useRealTimers();
  }
});

test('scroll memory locks overflow-anchor while managed, ignores post-rAF programmatic scroll events, and restores unhydrated turnAnchorId first', async () => {
  vi.useFakeTimers();
  resetSessionScrollMemory(true);
  const { client, host, root } = streamView();

  const activeRoCallbacks = new Set();
  const origRO = globalThis.ResizeObserver;
  globalThis.ResizeObserver = class {
    constructor(cb) {
      this._cb = cb;
    }
    observe() {
      activeRoCallbacks.add(this._cb);
    }
    disconnect() {
      activeRoCallbacks.delete(this._cb);
    }
  };

  try {
    // 1. Sticking to bottom sets data-scroll-managed="true" and ignores delayed post-rAF non-user scroll events.
    const tlStick = makeLongTimeline('tsk-managed', { turnCount: 5, humanNotifySeq: 50 });
    for (const [aid, evs] of Object.entries(tlStick.recentAttemptRaw)) {
      client.setQueryData(['attempt-raw', aid], evs);
    }
    vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (aid) => ({
      attemptId: aid,
      events: tlStick.recentAttemptRaw[aid] ?? [],
    }));

    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-managed', tl: tlStick })));
    });
    const stageStick = host.querySelector('.stage');
    const layoutStick = mockStageLayout(stageStick, { scrollHeight: 1500, clientHeight: 500, turnHeights: 300 });
    await act(async () => {
      for (const cb of activeRoCallbacks) cb();
      await vi.advanceTimersByTimeAsync(32);
    });
    expect(stageStick.dataset.scrollManaged).toBe('true');
    expect(stageStick.scrollTop).toBe(1500);

    // Simulate streaming height growth (1500 -> 1900) accompanied by a delayed post-rAF scroll event
    // BEFORE ResizeObserver runs (no user wheel/touch/key input): stickRef MUST NOT break!
    layoutStick.updateHeights([300, 300, 300, 300, 700], 1900);
    await act(async () => {
      stageStick.dispatchEvent(new Event('scroll'));
    });
    expect(stageStick.dataset.scrollManaged).toBe('true');
    await act(async () => {
      for (const cb of activeRoCallbacks) cb();
    });
    expect(stageStick.scrollTop).toBe(1900);

    // Real user wheel scroll upward unlocks data-scroll-managed and stops bottom sticking.
    await act(async () => {
      stageStick.dispatchEvent(new Event('wheel', { bubbles: true }));
      stageStick.scrollTop = 300;
      stageStick.dispatchEvent(new Event('scroll'));
    });
    expect(stageStick.dataset.scrollManaged).toBeUndefined();
    layoutStick.updateHeights([300, 300, 300, 300, 900], 2100);
    await act(async () => {
      for (const cb of activeRoCallbacks) cb();
    });
    expect(stageStick.scrollTop).toBe(300);

    // 2. Unhydrated historical read anchor restores to enclosing turnAnchorId on Frame 1 (never jumping to bottom lastSeenEventSeq)
    // and prioritizes hydrating restoreTurnId ahead of newer unhydrated turns.
    const fullHist = makeLongTimeline('tsk-unhyd', { turnCount: 8, humanNotifySeq: 80 });
    const rawPayloads = { ...fullHist.recentAttemptRaw };
    // Only inline tail 2 turns (a7, a8) so a1..a6 start cold/unhydrated.
    const tlColdHist = {
      ...fullHist,
      recentAttemptRaw: {
        'tsk-unhyd-a7': rawPayloads['tsk-unhyd-a7'],
        'tsk-unhyd-a8': rawPayloads['tsk-unhyd-a8'],
      },
      attemptRawComplete: {
        'tsk-unhyd-a7': true,
        'tsk-unhyd-a8': true,
      },
    };
    client.setQueryData(['attempt-raw', 'tsk-unhyd-a7'], rawPayloads['tsk-unhyd-a7']);
    client.setQueryData(['attempt-raw', 'tsk-unhyd-a8'], rawPayloads['tsk-unhyd-a8']);

    saveSessionScrollSnapshot('tsk-unhyd:', {
      atBottom: false,
      anchorId: 'ev-tsk-unhyd-a2',
      anchorKind: 'read',
      anchorOffset: -45,
      turnAnchorId: 'tsk-unhyd-a2',
      turnAnchorOffset: -45,
      scrollTop: 345,
      lastSeenSeq: 80,
      lastSeenEventSeq: 80,
    });

    const requestedCold = [];
    const coldDeferreds = new Map();
    api.getAttemptRaw.mockImplementation((aid) => {
      requestedCold.push(aid);
      const d = Promise.withResolvers();
      coldDeferreds.set(aid, d);
      return d.promise;
    });

    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-unhyd', tl: tlColdHist })));
    });
    const stageHist = host.querySelector('.stage');
    mockStageLayout(stageHist, { scrollHeight: 2400, clientHeight: 500, turnHeights: 300 });
    await act(async () => {
      for (const cb of activeRoCallbacks) cb();
    });

    // Frame 1 before a2's raw events arrive: turn a2 starts at offset 300, turnAnchorOffset=-45 -> scrollTop=345 (NOT jumped to a8 at 2100!).
    expect(stageHist.scrollTop).toBe(345);
    expect(stageHist.dataset.scrollManaged).toBe('true');
    // restoreTurnId ('tsk-unhyd-a2') must be in the very first hydration batch (concurrency=2) ahead of older siblings.
    expect(requestedCold.slice(0, 2)).toContain('tsk-unhyd-a2');
  } finally {
    globalThis.ResizeObserver = origRO;
    await act(async () => root.unmount());
    client.clear();
    vi.restoreAllMocks();
    vi.useRealTimers();
  }
});

test('cross-device read sync sticks to bottom when humanNotifySeq is invisible attempt.finished seq and re-evaluates after delayed attempt-raw hydration', async () => {
  resetSessionScrollMemory(true);
  useWorkbenchStore.setState({ seenEvents: {}, review: null });
  const { client, host, root } = streamView();
  const activeRoCallbacks = new Set();
  const origRO = globalThis.ResizeObserver;
  globalThis.ResizeObserver = class {
    constructor(cb) { this._cb = cb; }
    observe() { activeRoCallbacks.add(this._cb); }
    disconnect() { activeRoCallbacks.delete(this._cb); }
  };

  vi.spyOn(api, 'getAttemptRaw').mockImplementation(() => new Promise(() => {}));
  vi.spyOn(api, 'markTasksSeen').mockResolvedValue({ seenTasks: {}, seenEvents: {} });

  const mockLayout = (stage, totalH = 1200, clientH = 400) => {
    const maxScroll = Math.max(0, totalH - clientH);
    let topVal = Math.max(0, Math.min(stage.scrollTop || 0, maxScroll));
    Object.defineProperty(stage, 'scrollHeight', { configurable: true, get: () => totalH });
    Object.defineProperty(stage, 'clientHeight', { configurable: true, get: () => clientH });
    Object.defineProperty(stage, 'scrollTop', {
      configurable: true,
      get: () => topVal,
      set: (v) => { topVal = Math.max(0, Math.min(Number(v) || 0, maxScroll)); },
    });
    stage.getBoundingClientRect = () => ({
      top: 50, bottom: 50 + clientH, left: 0, right: 800, width: 800, height: clientH, x: 0, y: 50, toJSON() {},
    });
    const anchors = [...stage.querySelectorAll('[data-read-anchor]')];
    anchors.forEach((el, idx) => {
      const start = idx * 240;
      el.getBoundingClientRect = () => {
        const top = 50 + start - topVal;
        return { top, bottom: top + 240, left: 0, right: 760, width: 760, height: 240, x: 0, y: top, toJSON() {} };
      };
    });
  };

  try {
    // 1. Subscribed non-bus_say turn: final visible reply is seq 50, attempt.finished sets humanNotifySeq=51,
    //    Device A read to bottom -> seenEventSeq=50, humanUnread=false. Device B MUST stick to bottom with ZERO pill!
    const tlReady = makeLongTimeline('tsk-fin-seq', { turnCount: 5, humanSubscribed: true, humanUnread: false, humanNotifySeq: 51 });
    tlReady.task.seenEventSeq = 50;
    tlReady.task.seenEventId = 'ev-tsk-fin-seq-a5';
    for (const [aid, evs] of Object.entries(tlReady.recentAttemptRaw)) {
      client.setQueryData(['attempt-raw', aid], evs);
    }
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-fin-seq', tl: tlReady })));
    });
    const stage1 = host.querySelector('.stage');
    mockLayout(stage1, 1200, 400);
    await act(async () => {
      for (const cb of activeRoCallbacks) cb();
    });
    expect(stage1.scrollTop).toBe(800);
    expect(host.querySelector('.stage-jump-pill')).toBeNull();

    // 2. Initial mount BEFORE attempt-raw hydrates (latestInStage === null): MUST NOT strand at scrollTop=0 with
    //    a false "新回复" pill; once raw hydrates, re-evaluates remoteCoversLatest and sticks to bottom!
    const tlDelayed = makeLongTimeline('tsk-delayed-raw', { turnCount: 5, humanSubscribed: true, humanUnread: false, humanNotifySeq: 51 });
    const delayedRaw = tlDelayed.recentAttemptRaw;
    tlDelayed.recentAttemptRaw = {};
    tlDelayed.attemptRawComplete = {};
    tlDelayed.task.seenEventSeq = 50;
    tlDelayed.task.seenEventId = 'ev-tsk-delayed-raw-a5';

    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-delayed-raw', tl: tlDelayed })));
    });
    const stage2 = host.querySelector('.stage');
    mockLayout(stage2, 1200, 400);
    // Before raw hydrates, there must be NO false "有新回复" pill.
    expect(host.querySelector('.stage-jump-pill')?.textContent ?? '').not.toContain('有新回复');

    // Now attempt-raw hydrates -> anchors mount -> MutationObserver / ResizeObserver reconciles bottom stickiness.
    await act(async () => {
      for (const [aid, evs] of Object.entries(delayedRaw)) {
        client.setQueryData(['attempt-raw', aid], evs);
      }
    });
    mockLayout(stage2, 1200, 400);
    await act(async () => {
      for (const cb of activeRoCallbacks) cb();
    });
    expect(stage2.scrollTop).toBe(800);
    expect(host.querySelector('.stage-jump-pill')).toBeNull();

    // 3. Genuine unread notification beyond remoteSeq (humanUnread=true, humanNotifySeq=51 > seenEventSeq=50)
    //    MUST NOT auto-stick to bottom and MUST keep the "有新回复" pill visible.
    const tlGenuineUnread = makeLongTimeline('tsk-true-unread', { turnCount: 5, humanSubscribed: true, humanUnread: true, humanNotifySeq: 51 });
    tlGenuineUnread.task.seenEventSeq = 50;
    tlGenuineUnread.task.seenEventId = 'ev-tsk-true-unread-a5';
    for (const [aid, evs] of Object.entries(tlGenuineUnread.recentAttemptRaw)) {
      client.setQueryData(['attempt-raw', aid], evs);
    }
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-true-unread', tl: tlGenuineUnread })));
    });
    expect(host.querySelector('.stage-jump-pill')?.textContent).toContain('有新回复');
  } finally {
    globalThis.ResizeObserver = origRO;
    await act(async () => root.unmount());
    client.clear();
    vi.restoreAllMocks();
    resetSessionScrollMemory(true);
  }
});

test('subpixel top compensation stabilizes fractional hydration in bottom-stick & anchor-restore, cleans up on exit/unmount, and omits is-live-ready bounce on running turns', async () => {
  // 1. Pure L0 compensation invariants: always in [0, 1), zero for integer/near-integer/non-positive values.
  for (const [val, expected] of [
    [0, 0],
    [-12.4, 0],
    [Number.NaN, 0],
    [5280, 0],
    [5280.002, 0],
    [5280.998, 0],
    [5280.12, 0.88],
    [5280.92, 0.08],
    [5280.5, 0.5],
    [5280 + 1 / 64, 63 / 64],
  ]) {
    expect(computeSubpixelTopCompensation(val)).toBeCloseTo(expected, 6);
  }

  resetSessionScrollMemory(true);
  const { client, host, root } = streamView();
  const activeRoCallbacks = new Set();
  const origRO = globalThis.ResizeObserver;
  globalThis.ResizeObserver = class {
    constructor(cb) { this._cb = cb; }
    observe() { activeRoCallbacks.add(this._cb); }
    disconnect() { activeRoCallbacks.delete(this._cb); }
  };
  vi.spyOn(api, 'getAttemptRaw').mockResolvedValue({ attemptId: '', events: [] });

  const triggerRo = async () => {
    await act(async () => {
      for (const cb of activeRoCallbacks) cb();
    });
  };

  try {
    // 2. Running session mounts .turn.is-live without adding .is-live-ready on .tl after animation frames.
    const tlLive = makeLongTimeline('tsk-subpx', { turnCount: 4, state: 'running', humanNotifySeq: 40 });
    tlLive.task.activeAttemptId = 'tsk-subpx-a4';
    tlLive.attempts[3].state = 'running';
    for (const [aid, evs] of Object.entries(tlLive.recentAttemptRaw)) {
      client.setQueryData(['attempt-raw', aid], evs);
    }
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-subpx', tl: tlLive })));
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 25));
    });
    const stage = host.querySelector('.stage');
    const tlEl = host.querySelector('.tl');
    expect(host.querySelector('#turn-tsk-subpx-a4')?.classList.contains('is-live')).toBe(true);
    expect(tlEl?.classList.contains('is-live-ready')).toBe(false);

    // Model integer-clamped WebKit/Chromium scroll container with fractional .tl border-box height.
    const clientHeight = 500;
    let tlHeight = 1200.12;
    let curTop = 0;
    const marginTopPx = () => Number.parseFloat(tlEl.style.marginTop) || 0;
    const totalContentHeight = () => marginTopPx() + tlHeight;
    Object.defineProperty(stage, 'clientHeight', { configurable: true, get: () => clientHeight });
    Object.defineProperty(stage, 'scrollHeight', { configurable: true, get: () => Math.round(totalContentHeight()) });
    Object.defineProperty(stage, 'scrollTop', {
      configurable: true,
      get: () => curTop,
      set: (v) => {
        const maxScroll = Math.max(0, Math.floor(totalContentHeight() - clientHeight));
        curTop = Math.max(0, Math.min(Math.floor(Number(v) || 0), maxScroll));
      },
    });
    stage.getBoundingClientRect = () => ({
      top: 46, bottom: 46 + clientHeight, left: 0, right: 800, width: 800, height: clientHeight, x: 0, y: 46, toJSON() {},
    });
    tlEl.getBoundingClientRect = () => ({
      top: 46 + marginTopPx() - curTop,
      bottom: 46 + totalContentHeight() - curTop,
      left: 0, right: 760, width: 760, height: tlHeight, x: 0, y: 46 + marginTopPx() - curTop, toJSON() {},
    });

    // Progressive fractional batches: tail bottom relative to stage stays rock-solid at exact 500.00px (0px jitter).
    const tailBottoms = [];
    for (const nextH of [1200.12, 1480.92, 1761.04, 2000]) {
      tlHeight = nextH;
      await triggerRo();
      const expectedComp = computeSubpixelTopCompensation(nextH);
      expect(marginTopPx()).toBeCloseTo(expectedComp, 5);
      if (expectedComp === 0) expect(tlEl.style.marginTop).toBe('');
      tailBottoms.push(Math.round((totalContentHeight() - curTop) * 1000) / 1000);
    }
    expect(tailBottoms).toEqual([500, 500, 500, 500]);

    // Non-overflowing content clears inline marginTop.
    tlHeight = 320.42;
    await triggerRo();
    expect(tlEl.style.marginTop).toBe('');

    // Re-enter overflowing fractional state, then user scrolls up -> leaves managed state and clears inline marginTop.
    tlHeight = 1600.25;
    await triggerRo();
    expect(tlEl.style.marginTop).toBe('0.75px');
    await act(async () => {
      stage.dispatchEvent(new Event('wheel', { bubbles: true }));
      curTop = 200;
      stage.dispatchEvent(new Event('scroll'));
    });
    expect(stage.dataset.scrollManaged).toBeUndefined();
    expect(tlEl.style.marginTop).toBe('');

    // 3. Anchor restore absorbs fractional growth above the anchor so visual offset stays exact across batches,
    //    and unmounting cleans up inline marginTop.
    saveSessionScrollSnapshot('tsk-subpx-anchor:', {
      atBottom: false,
      anchorId: 'tsk-subpx-anchor-a3',
      anchorOffset: -24,
      scrollTop: 500,
      lastSeenSeq: 40,
    });
    const tlAnc = makeLongTimeline('tsk-subpx-anchor', { turnCount: 4, humanNotifySeq: 40 });
    for (const [aid, evs] of Object.entries(tlAnc.recentAttemptRaw)) {
      client.setQueryData(['attempt-raw', aid], evs);
    }
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-subpx-anchor', tl: tlAnc })));
    });
    const stageAnc = host.querySelector('.stage');
    const tlAncEl = host.querySelector('.tl');
    const a3El = host.querySelector('[data-turn-anchor="tsk-subpx-anchor-a3"]');
    let ancHeight = 1600.15;
    let a3RawY = 600.12;
    let ancScrollTop = 0;
    const ancMarginTop = () => Number.parseFloat(tlAncEl.style.marginTop) || 0;
    Object.defineProperty(stageAnc, 'clientHeight', { configurable: true, get: () => 500 });
    Object.defineProperty(stageAnc, 'scrollHeight', { configurable: true, get: () => Math.round(ancMarginTop() + ancHeight) });
    Object.defineProperty(stageAnc, 'scrollTop', {
      configurable: true,
      get: () => ancScrollTop,
      set: (v) => {
        const maxScroll = Math.max(0, Math.floor(ancMarginTop() + ancHeight - 500));
        ancScrollTop = Math.max(0, Math.min(Math.floor(Number(v) || 0), maxScroll));
      },
    });
    stageAnc.getBoundingClientRect = () => ({
      top: 46, bottom: 546, left: 0, right: 800, width: 800, height: 500, x: 0, y: 46, toJSON() {},
    });
    tlAncEl.getBoundingClientRect = () => ({
      top: 46 + ancMarginTop() - ancScrollTop, bottom: 46 + ancMarginTop() + ancHeight - ancScrollTop,
      left: 0, right: 760, width: 760, height: ancHeight, x: 0, y: 46 + ancMarginTop() - ancScrollTop, toJSON() {},
    });
    a3El.getBoundingClientRect = () => ({
      top: 46 + ancMarginTop() + a3RawY - ancScrollTop, bottom: 46 + ancMarginTop() + a3RawY + 300 - ancScrollTop,
      left: 0, right: 760, width: 760, height: 300, x: 0, y: 46 + ancMarginTop() + a3RawY - ancScrollTop, toJSON() {},
    });

    const anchorVisualOffsets = [];
    for (const [nextTotal, nextA3] of [[1600.15, 600.12], [1880.95, 880.92], [2020.45, 1020.42]]) {
      ancHeight = nextTotal;
      a3RawY = nextA3;
      await triggerRo();
      const visOffset = a3El.getBoundingClientRect().top - stageAnc.getBoundingClientRect().top;
      anchorVisualOffsets.push(Math.round(visOffset * 1000) / 1000);
    }
    expect(anchorVisualOffsets).toEqual([-24, -24, -24]);
    expect(tlAncEl.style.marginTop).not.toBe('');

    // Unmount clears inline style without leaving dirty marginTop.
    await act(async () => root.unmount());
    expect(tlAncEl.style.marginTop).toBe('');
  } finally {
    globalThis.ResizeObserver = origRO;
    await act(async () => root.unmount());
    client.clear();
    vi.restoreAllMocks();
    resetSessionScrollMemory(true);
  }
});
