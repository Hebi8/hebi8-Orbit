// @vitest-environment happy-dom
import { createElement as h, act } from 'react';
import { QueryClientProvider } from '@tanstack/react-query';
import { api } from '../src/lib/api';
import { Sidebar } from '../src/components/Sidebar';
import { SessionConversation } from '../src/session/SessionConversation';
import { TaskSubscriptionBell } from '../src/session/TaskSubscriptionBell';
import {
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
