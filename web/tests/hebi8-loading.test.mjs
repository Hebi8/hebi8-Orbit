// @vitest-environment happy-dom
import { createElement as h, act } from 'react';
import { QueryClientProvider } from '@tanstack/react-query';
import { api } from '../src/lib/api';
import { PAPage } from '../src/pages/PAPage';
import { Segments } from '../src/session/Segments';
import { SessionConversation } from '../src/session/SessionConversation';
import { useWorkbenchStore } from '../src/store/useWorkbenchStore';
import { makeChild, makeTask } from './support/sessionFixtures.ts';
import { streamView, streamTimeline, streamAttempt, streamMessage } from './support/attemptStream.mjs';

function hebi8Boot(overrides) {
  return {
    projects: [{
      projectId: '_pa', displayName: 'Hebi8', repoIdentity: '_pa', defaultBranch: 'master',
      mirrorBarePath: '', defaultCapability: 'primary-dev', defaultAdapter: 'agy', ideScheme: 'cursor',
      anchors: {}, activeTaskCount: 0, blockedTaskCount: 0, archived: false, updatedAt: 1000,
    }],
    machines: [], openInboxItems: [], activeTasks: [], paThreads: [],
    paState: { paId: 'default', lastReadEventSeq: 0, focusPointers: [], updatedAt: 1000 },
    ...overrides,
  };
}

test('Hebi8 renders the known main task while main-session discovery is pending', async () => {
  const { client, host, root } = streamView();
  const mainDeferred = Promise.withResolvers();

  const getMain = vi.spyOn(api, 'getHebi8Main').mockReturnValue(mainDeferred.promise);
  const getTimeline = vi.spyOn(api, 'getTaskTimeline').mockResolvedValue(streamTimeline({
    snapshotSeq: 50,
    task: makeTask({ taskId: 'tsk-pa-main', projectId: '_pa', title: 'Hebi8', goal: '', updatedAt: 2000 }),
    attempts: [
      streamAttempt({
        attemptId: 'pa-a1', taskId: 'tsk-pa-main', projectId: '_pa', attemptNo: 1,
        triggerKind: 'followup', promptText: '今日待办', startedAt: 1500, finishedAt: 1800,
      }),
    ],
    recentAttemptRaw: {
      'pa-a1': [
        streamMessage({
          seq: 12, eventId: 'ev-pa-1', taskId: 'tsk-pa-main', attemptId: 'pa-a1', projectId: '_pa',
          payload: { text: '首屏直出主对话正文' }, createdAt: 1600,
        }),
      ],
    },
    attemptRawComplete: { 'pa-a1': true },
  }));
  const getRaw = vi.spyOn(api, 'getAttemptRaw').mockResolvedValue({ events: [] });
  vi.spyOn(api, 'listAllTasks').mockResolvedValue([]);
  vi.spyOn(api, 'listChildren').mockResolvedValue({ parentTaskId: 'tsk-pa-main', children: [] });

  const boot = hebi8Boot({
    hebi8MainTaskId: 'tsk-pa-main',
    machines: [{
      machineId: 'hub-node', displayName: 'hub-node', transportMode: 'local_ws',
      status: 'online', capabilities: ['primary-dev'], resources: {}, updatedAt: 1000,
    }],
    snapshotSeq: 50,
  });

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(PAPage, { boot })));
    });
    // Both requests fire concurrently; timeline renders full prose even BEFORE getHebi8Main resolves!
    expect(getMain).toHaveBeenCalledTimes(1);
    expect(getTimeline).toHaveBeenCalledWith('tsk-pa-main', { inlineRecentRaw: true });
    await vi.waitFor(() => expect(host.textContent).toContain('首屏直出主对话正文'));
    expect(getRaw).not.toHaveBeenCalled();

    mainDeferred.resolve({
      task: { taskId: 'tsk-pa-main', projectId: '_pa' },
      nodes: [],
      pins: [],
      lineSummary: { totalNodes: 0, segmentCount: 0, foldCount: 0, pinnedCount: 0, maxLevel: 0 },
      pendingTurnsSinceLastFold: 1,
      pendingCharsSinceLastFold: 20,
      updatedTopLevelTaskCount: 0,
    });
    await act(async () => { await mainDeferred.promise; });
  } finally {
    await act(async () => root.unmount());
    client.clear();
  }
});

test('Hebi8 shows a startup error if it cannot resolve the main task', async () => {
  const { client, host, root } = streamView();

  vi.spyOn(api, 'getHebi8Main').mockRejectedValue(new Error('SQLITE_BUSY'));
  const getTimeline = vi.spyOn(api, 'getTaskTimeline');
  vi.spyOn(api, 'listAllTasks').mockResolvedValue([]);

  const freshBoot = hebi8Boot({ snapshotSeq: 1 });

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(PAPage, { boot: freshBoot })));
    });
    await vi.waitFor(() => {
      expect(host.textContent).toContain('载入 Hebi8 主对话失败：');
      expect(host.textContent).toContain('SQLITE_BUSY');
    }, { timeout: 2500 });
    expect(getTimeline).not.toHaveBeenCalled();
  } finally {
    await act(async () => root.unmount());
    client.clear();
  }
});

test('Hebi8 header omits the fold-suggestion nag button while manual fold stays available in the tree drawer', async () => {
  const { client, host, root } = streamView();
  const foldDeferred = Promise.withResolvers();
  const mainData = {
    task: makeTask({ taskId: 'tsk-pa-main', projectId: '_pa', title: 'Hebi8', state: 'succeeded', updatedAt: 2000 }),
    nodes: [],
    pins: [],
    lineSummary: {
      totalNodes: 2, segmentCount: 2, foldCount: 0, pinnedCount: 0, maxLevel: 0,
      pendingTurns: 12, shouldSuggestFold: true,
    },
    pendingTurnsSinceLastFold: 12,
    pendingCharsSinceLastFold: 14000,
    updatedTopLevelTaskCount: 0,
  };

  vi.spyOn(api, 'getHebi8Main').mockImplementation(async () => structuredClone(mainData));
  vi.spyOn(api, 'getHebi8Inbox').mockResolvedValue({ unreadCount: 0, maxEventSeq: 0, items: [] });
  vi.spyOn(api, 'getTaskGoals').mockResolvedValue({ goalTrail: [] });
  vi.spyOn(api, 'getTaskTimeline').mockImplementation(async () => streamTimeline({
    snapshotSeq: 50,
    task: makeTask({
      taskId: 'tsk-pa-main', projectId: '_pa', title: 'Hebi8',
      state: 'succeeded', activeAttemptId: '', updatedAt: 2000,
    }),
    attempts: [],
  }));
  vi.spyOn(api, 'listAllTasks').mockResolvedValue([]);
  vi.spyOn(api, 'listChildren').mockResolvedValue({ parentTaskId: 'tsk-pa-main', children: [] });
  const foldSpy = vi.spyOn(api, 'foldHebi8').mockReturnValue(foldDeferred.promise);

  const boot = hebi8Boot({
    hebi8MainTaskId: 'tsk-pa-main',
    machines: [{
      machineId: 'hub-node', displayName: 'hub-node', transportMode: 'local_ws',
      status: 'online', capabilities: ['primary-dev'], resources: {}, updatedAt: 1000,
    }],
    snapshotSeq: 50,
  });

  try {
    await act(async () => root.render(h(QueryClientProvider, { client }, h(PAPage, { boot }))));
    await vi.waitFor(() => expect(host.querySelector('button[aria-label="书桌"]')).not.toBeNull());
    // Header stays clean with single desk toggle and no automatic fold suggestion button even when shouldSuggestFold=true.
    expect(host.querySelector('.h8-suggest-fold-btn')).toBeNull();
    expect(host.querySelector('button[aria-label="上下文节点树"]')).toBeNull();
    expect(host.querySelector('button[aria-label="信箱"]')).toBeNull();

    // Explicit manual fold remains accessible inside the desk drawer's tree tier.
    await act(async () => host.querySelector('button[aria-label="书桌"]').click());
    const findFoldBtn = () =>
      [...host.querySelectorAll('.h8-drawer-fold-btn')].find((b) => b.textContent.includes('折叠当前段'));
    await vi.waitFor(() => expect(findFoldBtn()).toBeDefined());
    await act(async () => findFoldBtn().click());
    expect(foldSpy).toHaveBeenCalledExactlyOnceWith({});

    mainData.lineSummary = { ...mainData.lineSummary, totalNodes: 3, segmentCount: 3, pendingTurns: 0, shouldSuggestFold: false };
    mainData.pendingTurnsSinceLastFold = 0;
    foldDeferred.resolve({
      taskId: 'tsk-pa-main',
      segment: { id: 'seg-3', kind: 'segment', level: 0, seq: 3, title: '当前段', createdAt: 2100 },
      nodes: [], pins: [], lineSummary: mainData.lineSummary,
      pendingTurnsSinceLastFold: 0, pendingCharsSinceLastFold: 0,
    });
    await act(async () => { await foldDeferred.promise; });
    await vi.waitFor(() => expect(findFoldBtn()?.disabled).toBe(true));
  } finally {
    useWorkbenchStore.setState({ previewPhase: null });
    await act(async () => root.unmount());
    client.clear();
  }
});

test('Hebi8 keeps a pure C2C stream with explicit-link jump cards, hidden child_result rails, typing pill, and truthful Run Inspector stop', async () => {
  const { client, host, root } = streamView();
  document.body.appendChild(host);
  const linkedTop = makeTask({ taskId: 'tsk-top-orbit', projectId: 'orbit', title: 'Orbit 主线重构', state: 'in_review', updatedAt: 5000 });
  const bareIdTop = makeTask({ taskId: 'tsk-bare-ref', projectId: 'orbit', title: '仅裸 ID 提及的会话', state: 'in_review', updatedAt: 4900 });
  const msgOnlyTop = makeTask({ taskId: 'tsk-msg-only', projectId: 'orbit', title: '普通正文提及的会话', state: 'in_review', updatedAt: 4800 });
  const hiddenBgChild = makeChild({
    taskId: 'tsk-pa-bg-1', parentTaskId: 'tsk-pa-main', delegatedByAttemptId: 'pa-att-1',
    projectId: 'orbit', projectName: 'hebi8-orbit', title: '后台日志巡检分支',
    state: 'running', preferredAdapter: 'agy', machineId: 'hub-node', currentStep: '读取测试日志', createdAt: 1200, updatedAt: 1500,
  });
  const paTask = makeTask({ taskId: 'tsk-pa-main', projectId: '_pa', title: 'Hebi8', state: 'running', activeAttemptId: 'pa-att-5', updatedAt: 6000 });

  const tl = streamTimeline({
    snapshotSeq: 100,
    task: paTask,
    children: [hiddenBgChild],
    attempts: [
      streamAttempt({ attemptId: 'pa-att-1', taskId: 'tsk-pa-main', projectId: '_pa', attemptNo: 1, triggerKind: 'followup', initiatorActorKind: 'human', promptText: '帮我查一下主线进展', state: 'succeeded', startedAt: 1000, finishedAt: 2000 }),
      streamAttempt({
        attemptId: 'pa-att-2', taskId: 'tsk-pa-main', projectId: '_pa', attemptNo: 2, triggerKind: 'child_result', initiatorActorKind: 'system',
        promptText: '[Bus Wakeup · direct_message]\n- [子会话回执] 后台日志巡检分支 (tsk-pa-bg-1)',
        childResult: { childTaskId: 'tsk-pa-bg-1', childAttemptId: 'att-bg-1', msgId: 'msg_bg1', childTitle: '后台日志巡检分支', childProjectId: 'orbit', childState: 'succeeded', summary: 'CI 通过' },
        state: 'succeeded', startedAt: 2500, finishedAt: 3000,
      }),
      streamAttempt({
        attemptId: 'pa-att-3', taskId: 'tsk-pa-main', projectId: '_pa', attemptNo: 3, triggerKind: 'child_result', initiatorActorKind: 'system',
        promptText: '[Bus Wakeup · direct_message]\n- [子会话回执] 静默巡检 (tsk-pa-bg-2)',
        childResult: { childTaskId: 'tsk-pa-bg-2', childAttemptId: 'att-bg-2', msgId: 'msg_bg2', childTitle: '静默巡检', childProjectId: 'orbit', childState: 'succeeded', summary: '无异常' },
        state: 'succeeded', startedAt: 3500, finishedAt: 3800,
      }),
      streamAttempt({ attemptId: 'pa-att-4', taskId: 'tsk-pa-main', projectId: '_pa', attemptNo: 4, triggerKind: 'followup', initiatorActorKind: 'human', promptText: '顺便看下普通回落', state: 'succeeded', startedAt: 4000, finishedAt: 4200 }),
      streamAttempt({ attemptId: 'pa-att-5', taskId: 'tsk-pa-main', projectId: '_pa', attemptNo: 5, triggerKind: 'followup', initiatorActorKind: 'human', promptText: '再顺便看一下构建状态', state: 'running', startedAt: 4500, finishedAt: undefined }),
    ],
    events: [
      { seq: 40, eventId: 'ev_rc_bg1', streamId: 'task:tsk-pa-main', projectId: '_pa', taskId: 'tsk-pa-main', actorKind: 'system', actorId: 'child:tsk-pa-bg-1', kind: 'task.child_receipt', visibility: 'timeline', createdAt: 2450, payload: { msgId: 'msg_bg1', childAttemptId: 'att-bg-1', body: '详细回传：48 个测试文件全部通过，无回归。' } },
    ],
    recentAttemptRaw: {
      'pa-att-1': [
        { seq: 11, eventId: 'ev-th-1', streamId: 'pa-att-1', taskId: 'tsk-pa-main', attemptId: 'pa-att-1', projectId: '_pa', actorKind: 'agent', actorId: 'agy', kind: 'acp.thought_batch', visibility: 'raw_acp', payload: { text: '先检查后台分支再同步主线会话链接' }, createdAt: 1100 },
        { seq: 12, eventId: 'ev-tc-1', streamId: 'pa-att-1', taskId: 'tsk-pa-main', attemptId: 'pa-att-1', projectId: '_pa', actorKind: 'agent', actorId: 'agy', kind: 'acp.tool_call', visibility: 'raw_acp', payload: { toolCallId: 'tc_pa_1', name: 'shell', title: 'git status -sb', status: 'completed' }, createdAt: 1200 },
        streamMessage({
          seq: 13, eventId: 'ev-say-1', taskId: 'tsk-pa-main', attemptId: 'pa-att-1', projectId: '_pa', createdAt: 1800,
          payload: { source: 'bus_say', phase: 'final_answer', text: '主线请看 [Orbit 主线重构](#/t/tsk-top-orbit)；顺便提一句裸 ID tsk-bare-ref 不应自动变卡片。' },
        }),
      ],
      'pa-att-2': [
        streamMessage({ seq: 21, eventId: 'ev-say-2', taskId: 'tsk-pa-main', attemptId: 'pa-att-2', projectId: '_pa', payload: { source: 'bus_say', phase: 'final_answer', text: '刚收到后台检查结果，48 个单测全绿。' }, createdAt: 2800 }),
      ],
      'pa-att-3': [],
      'pa-att-4': [
        streamMessage({ seq: 31, eventId: 'ev-msg-4', taskId: 'tsk-pa-main', attemptId: 'pa-att-4', projectId: '_pa', payload: { text: '普通回复提到 [普通正文提及的会话](#/t/tsk-msg-only)' }, createdAt: 4100 }),
      ],
      'pa-att-5': [
        { seq: 41, eventId: 'ev-th-5', streamId: 'pa-att-5', taskId: 'tsk-pa-main', attemptId: 'pa-att-5', projectId: '_pa', actorKind: 'agent', actorId: 'agy', kind: 'acp.thought_batch', visibility: 'raw_acp', payload: { text: '正在拉取最新构建日志' }, createdAt: 4600 },
      ],
    },
    attemptRawComplete: { 'pa-att-1': true, 'pa-att-2': true, 'pa-att-3': true, 'pa-att-4': true, 'pa-att-5': false },
  });

  vi.spyOn(api, 'getHebi8Main').mockResolvedValue({
    task: paTask, nodes: [], pins: [],
    lineSummary: { totalNodes: 0, segmentCount: 0, foldCount: 0, pinnedCount: 0, maxLevel: 0 },
    pendingTurnsSinceLastFold: 5, pendingCharsSinceLastFold: 400, updatedTopLevelTaskCount: 0,
  });
  vi.spyOn(api, 'getHebi8Inbox').mockResolvedValue({ unreadCount: 0, maxEventSeq: 0, items: [] });
  vi.spyOn(api, 'getTaskTimeline').mockResolvedValue(tl);
  vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (aid) => ({ events: tl.recentAttemptRaw[aid] ?? [] }));
  vi.spyOn(api, 'listAllTasks').mockResolvedValue([linkedTop, bareIdTop, msgOnlyTop]);
  vi.spyOn(api, 'listChildren').mockResolvedValue({ parentTaskId: 'tsk-pa-main', children: [hiddenBgChild] });
  const cancelSpy = vi.spyOn(api, 'cancelTask')
    .mockResolvedValueOnce({ immediateState: 'running' })
    .mockResolvedValueOnce({ immediateState: 'cancelled' });

  const boot = hebi8Boot({
    hebi8MainTaskId: 'tsk-pa-main',
    projects: [
      { projectId: '_pa', displayName: 'Hebi8', repoIdentity: '_pa', defaultBranch: 'master', mirrorBarePath: '', defaultCapability: 'primary-dev', defaultAdapter: 'agy', ideScheme: 'cursor', anchors: {}, activeTaskCount: 0, blockedTaskCount: 0, archived: false, updatedAt: 1000 },
      { projectId: 'orbit', displayName: 'hebi8-orbit', repoIdentity: 'github.com/example/orbit', defaultBranch: 'master', mirrorBarePath: '', defaultCapability: 'primary-dev', defaultAdapter: 'agy', ideScheme: 'cursor', anchors: {}, activeTaskCount: 1, blockedTaskCount: 0, archived: false, updatedAt: 1000 },
    ],
    machines: [{
      machineId: 'hub-node', displayName: 'hub-node', transportMode: 'local_ws',
      status: 'online', capabilities: ['primary-dev'], adapters: ['agy'],
      agents: [{ adapter: 'agy', state: 'ready', enabled: true, defaultModel: 'gemini-test' }],
      resources: {}, updatedAt: 1000,
    }],
    activeTasks: [paTask, linkedTop, bareIdTop, msgOnlyTop],
    snapshotSeq: 100,
  });

  try {
    await act(async () => root.render(h(QueryClientProvider, { client }, h(PAPage, { boot }))));
    await vi.waitFor(() => expect(host.querySelector('#turn-pa-att-1')).not.toBeNull());

    expect(host.querySelectorAll('.proc-summary')).toHaveLength(0);
    expect(host.querySelectorAll('.it.running')).toHaveLength(0);

    // Turn 1: only explicitly linked #/t/tsk-top-orbit in busReply renders a card; bare ID & hidden child are excluded.
    const t1 = host.querySelector('#turn-pa-att-1');
    const crossCards = [...t1.querySelectorAll('.h8-cross-card')];
    expect(crossCards).toHaveLength(1);
    expect(crossCards[0].textContent).toContain('Orbit 主线重构');
    expect(t1.textContent).not.toContain('仅裸 ID 提及的会话');
    expect(t1.textContent).not.toContain('后台日志巡检分支');

    // Turn 4 (non-voice PA native Detail msg): renders full-width .turn-detail-card and extracts explicit #/t/... cross-dir card.
    const t4 = host.querySelector('#turn-pa-att-4');
    expect(t4?.querySelector('.turn-detail-card.turn-answer')).toBeTruthy();
    expect(t4?.querySelectorAll('.h8-cross-card')).toHaveLength(1);
    expect(t4?.querySelector('.h8-cross-card')?.textContent).toContain('普通正文提及的会话');

    // Turn 2 (child_result with bus_say): zero .it.u, zero WakeupRail.
    const t2 = host.querySelector('#turn-pa-att-2');
    expect(t2.querySelectorAll('.it.u')).toHaveLength(0);
    expect(t2.querySelectorAll('details.wakeup-rail')).toHaveLength(0);

    // Turn 3 (silent child_result): folded into SilentPatrolGroup.
    expect(host.querySelector('#turn-pa-att-3')).toBeNull();
    expect(host.querySelector('.silent-patrol-group')?.getAttribute('data-silent-patrol-count')).toBe('1');

    // Turn 5 (live): zero in-flow typing bubble; compact zero-layout-shift bottom typing slot instead.
    expect(host.querySelector('#turn-pa-att-5 .say-msg.is-typing')).toBeNull();
    const typingIndicator = host.querySelector('.say-typing-slot [data-typing-indicator="true"]');
    expect(typingIndicator?.getAttribute('aria-label')).toBe('正在输入');

    // Run Inspector on Turn 1: shows steps, live bg child, and truthful async vs immediate cancel toast.
    await act(async () => t1.querySelector('button.pa-run-btn').click());
    const inspector = host.querySelector('.h8-dock .h8-run-inspector');
    expect(inspector?.textContent).toContain('git status -sb');
    expect(inspector?.textContent).toContain('先检查后台分支再同步主线会话链接');
    expect(inspector?.textContent).toContain('后台日志巡检分支');

    const stopChildBtn = inspector.querySelector('button[aria-label="停止后台任务 后台日志巡检分支"]');
    await act(async () => stopChildBtn.click());
    expect(cancelSpy).toHaveBeenNthCalledWith(1, 'tsk-pa-bg-1', 'stopped from run inspector');
    expect(useWorkbenchStore.getState().toast?.text).toBe('已请求停止');

    await act(async () => stopChildBtn.click());
    expect(useWorkbenchStore.getState().toast?.text).toBe('已停止后台任务');

    // Run Inspector on Turn 2: exposes hidden child_result receipt body.
    await act(async () => t2.querySelector('button.pa-run-btn').click());
    expect(host.querySelector('.h8-run-inspector')?.textContent).toContain('详细回传：48 个测试文件全部通过，无回归。');
  } finally {
    useWorkbenchStore.setState({ toast: null, previewPhase: null });
    await act(async () => root.unmount());
    client.clear();
    host.remove();
  }
});

test('Hebi8 suppresses adjacent replyTo bars (smart_non_adjacent) and resolves non-adjacent replyTo anchors against data-input-id and data-attempt-id without network pagination', async () => {
  const { client, host, root } = streamView();
  document.body.appendChild(host);
  const tl = streamTimeline({
    task: makeTask({ taskId: 'tsk-anchor', projectId: '_pa', title: 'Hebi8' }),
    attempts: [
      streamAttempt({ attemptId: 'att-anchor-1', taskId: 'tsk-anchor', projectId: '_pa', attemptNo: 1, promptText: '第一条人类消息', state: 'succeeded', startedAt: 1000, finishedAt: 4000 }),
    ],
    inTurnInputs: [
      { inputId: 'inp-mid-1', attemptId: 'att-anchor-1', seq: 2, createdAt: 1500, body: '中途补充一句' },
    ],
    recentAttemptRaw: {
      'att-anchor-1': [
        // Immediately adjacent to att-anchor-1 -> smart_non_adjacent suppresses redundant quote bar.
        streamMessage({ seq: 1, eventId: 'ev-say-adj', taskId: 'tsk-anchor', attemptId: 'att-anchor-1', projectId: '_pa', payload: { source: 'bus_say', replyTo: 'att-anchor-1', text: '紧邻回应首条' }, createdAt: 1200 }),
        // Non-adjacent to att-anchor-1 (ev-say-adj & inp-mid-1 intervened) -> renders TG inline quote bar.
        streamMessage({ seq: 3, eventId: 'ev-say-att', taskId: 'tsk-anchor', attemptId: 'att-anchor-1', projectId: '_pa', payload: { source: 'bus_say', replyTo: 'att-anchor-1', text: '跨条回应首条' }, createdAt: 2000 }),
        // Non-adjacent to inp-mid-1 (ev-say-att intervened) -> renders TG inline quote bar.
        streamMessage({ seq: 4, eventId: 'ev-say-inp', taskId: 'tsk-anchor', attemptId: 'att-anchor-1', projectId: '_pa', payload: { source: 'bus_say', replyTo: 'inp-mid-1', phase: 'final_answer', text: '跨条回应插话' }, createdAt: 2600 }),
      ],
    },
    attemptRawComplete: { 'att-anchor-1': true },
  });
  client.setQueryData(['attempt-raw', 'att-anchor-1'], tl.recentAttemptRaw['att-anchor-1']);

  const rawSpy = vi.spyOn(api, 'getAttemptRaw');
  const peekSpy = vi.spyOn(api, 'peekBusMessages');
  const scrolled = [];
  const origScroll = Element.prototype.scrollIntoView;
  Element.prototype.scrollIntoView = function () { scrolled.push(this); };

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-anchor', tl, boot: hebi8Boot({ snapshotSeq: 100 }), displayOnly: true })));
    });
    expect(host.querySelector('[data-event-id="ev-say-adj"] .bubble-quote-bar')).toBeNull();
    const anchors = [...host.querySelectorAll('.bubble-quote-bar.bus-reply-anchor')];
    expect(anchors).toHaveLength(2);
    expect(anchors[0].textContent).toContain('你');
    expect(anchors[0].textContent).toContain('第一条人类消息');
    expect(anchors[1].textContent).toContain('中途补充一句');
    await act(async () => anchors[0].click());
    await act(async () => anchors[1].click());
    expect(rawSpy).not.toHaveBeenCalled();
    expect(peekSpy).not.toHaveBeenCalled();
    expect(scrolled).toHaveLength(2);
    expect(scrolled[0].classList.contains('u')).toBe(true);
    expect(scrolled[1].getAttribute('data-input-id')).toBe('inp-mid-1');
  } finally {
    Element.prototype.scrollIntoView = origScroll;
    await act(async () => root.unmount());
    client.clear();
    host.remove();
  }
});

test('Hebi8 folds Frame-1 replyKind="none" patrols without /raw deadlocks, keeps patrol DOM stable across reverse hydration, and suppresses pending child_result wakeup rails', async () => {
  const { client, host, root } = streamView();
  document.body.appendChild(host);

  const childSayDeferred = Promise.withResolvers();
  const tl = streamTimeline({
    snapshotSeq: 120,
    task: makeTask({ taskId: 'tsk-pa-hist', projectId: '_pa', title: 'Hebi8', state: 'succeeded', updatedAt: 9000 }),
    attempts: [
      streamAttempt({
        attemptId: 'pa-old-1', taskId: 'tsk-pa-hist', projectId: '_pa', attemptNo: 1,
        triggerKind: 'followup', initiatorActorKind: 'human', promptText: '历史提问 1',
        replyKind: 'bus_say', state: 'succeeded', startedAt: 1000, finishedAt: 1200,
      }),
      streamAttempt({
        attemptId: 'pa-old-2', taskId: 'tsk-pa-hist', projectId: '_pa', attemptNo: 2,
        triggerKind: 'followup', initiatorActorKind: 'human', promptText: '历史提问 2',
        replyKind: 'bus_say', state: 'succeeded', startedAt: 2000, finishedAt: 2200,
      }),
      streamAttempt({
        attemptId: 'pa-old-3', taskId: 'tsk-pa-hist', projectId: '_pa', attemptNo: 3,
        triggerKind: 'followup', initiatorActorKind: 'human', promptText: '历史提问 3',
        replyKind: 'bus_say', state: 'succeeded', startedAt: 3000, finishedAt: 3200,
      }),
      streamAttempt({
        attemptId: 'pa-patrol-1', taskId: 'tsk-pa-hist', projectId: '_pa', attemptNo: 4,
        triggerKind: 'child_result', initiatorActorKind: 'system', promptText: '[Bus Wakeup · direct_message]\n巡检 1',
        replyKind: 'none', state: 'succeeded', startedAt: 4000, finishedAt: 4100,
      }),
      streamAttempt({
        attemptId: 'pa-patrol-2', taskId: 'tsk-pa-hist', projectId: '_pa', attemptNo: 5,
        triggerKind: 'followup', initiatorActorKind: 'system', promptText: '[Bus Wakeup · schedule]\n巡检 2',
        replyKind: 'none', state: 'succeeded', startedAt: 5000, finishedAt: 5100,
      }),
      streamAttempt({
        attemptId: 'pa-patrol-3', taskId: 'tsk-pa-hist', projectId: '_pa', attemptNo: 6,
        triggerKind: 'child_result', initiatorActorKind: 'system', promptText: '[Bus Wakeup · direct_message]\n巡检 3',
        replyKind: 'none', state: 'succeeded', startedAt: 6000, finishedAt: 6100,
      }),
      streamAttempt({
        attemptId: 'pa-empty-prewarm', taskId: 'tsk-pa-hist', projectId: '_pa', attemptNo: 7,
        triggerKind: 'voice_prewarm', initiatorActorKind: 'system', promptText: '',
        replyKind: 'none', state: 'succeeded', startedAt: 7000, finishedAt: 7050,
      }),
      streamAttempt({
        attemptId: 'pa-child-say', taskId: 'tsk-pa-hist', projectId: '_pa', attemptNo: 8,
        triggerKind: 'child_result', initiatorActorKind: 'system',
        promptText: '[Bus Wakeup · direct_message]\n- [子会话回执] 探针完成',
        childResult: { childTaskId: 'tsk-probe', childAttemptId: 'att-probe', msgId: 'msg_p', childTitle: '探针完成', childProjectId: 'orbit', childState: 'succeeded', summary: '正常' },
        replyKind: 'bus_say', state: 'succeeded', startedAt: 8000, finishedAt: 8200,
      }),
    ],
    recentAttemptRaw: {},
    attemptRawComplete: {},
  });

  const rawByAttempt = {
    'pa-old-1': [streamMessage({ seq: 10, eventId: 'ev-o1', taskId: 'tsk-pa-hist', attemptId: 'pa-old-1', projectId: '_pa', payload: { source: 'bus_say', phase: 'final_answer', text: '历史回复 1' }, createdAt: 1100 })],
    'pa-old-2': [streamMessage({ seq: 20, eventId: 'ev-o2', taskId: 'tsk-pa-hist', attemptId: 'pa-old-2', projectId: '_pa', payload: { source: 'bus_say', phase: 'final_answer', text: '历史回复 2' }, createdAt: 2100 })],
    'pa-old-3': [streamMessage({ seq: 30, eventId: 'ev-o3', taskId: 'tsk-pa-hist', attemptId: 'pa-old-3', projectId: '_pa', payload: { source: 'bus_say', phase: 'final_answer', text: '历史回复 3' }, createdAt: 3100 })],
    'pa-child-say': [streamMessage({ seq: 80, eventId: 'ev-cs', taskId: 'tsk-pa-hist', attemptId: 'pa-child-say', projectId: '_pa', payload: { source: 'bus_say', phase: 'final_answer', text: '探针结论已汇总' }, createdAt: 8100 })],
  };

  const requestedRawIds = [];
  vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (aid) => {
    requestedRawIds.push(aid);
    if (aid === 'pa-child-say') {
      return childSayDeferred.promise;
    }
    return { events: rawByAttempt[aid] ?? [] };
  });

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-pa-hist', tl, boot: hebi8Boot({ snapshotSeq: 120 }), displayOnly: true })));
    });

    // Frame 1: silent patrols fold immediately via replyKind="none", empty voice_prewarm is hidden,
    // and pending pa-child-say never flashes a fake WakeupRail while its /raw is still in flight.
    const patrolEl = host.querySelector('.silent-patrol-group');
    expect(patrolEl).not.toBeNull();
    expect(patrolEl.getAttribute('data-silent-patrol-count')).toBe('3');
    expect(host.querySelector('#turn-pa-empty-prewarm')).toBeNull();
    expect(host.querySelector('#turn-pa-child-say details.wakeup-rail')).toBeNull();
    expect(host.querySelector('#turn-pa-old-1')?.classList.contains('is-live')).toBe(false);

    // Resolve pending pa-child-say and confirm all 3 older historical turns above the folded patrol group hydrate cleanly.
    childSayDeferred.resolve({ events: rawByAttempt['pa-child-say'] });
    await vi.waitFor(() => {
      expect(host.textContent).toContain('探针结论已汇总');
      expect(host.textContent).toContain('历史回复 3');
      expect(host.textContent).toContain('历史回复 2');
      expect(host.textContent).toContain('历史回复 1');
    });

    expect(requestedRawIds).not.toContain('pa-patrol-1');
    expect(requestedRawIds).not.toContain('pa-patrol-2');
    expect(requestedRawIds).not.toContain('pa-patrol-3');
    expect(requestedRawIds).not.toContain('pa-empty-prewarm');

    // Simulating reverse raw cache population on earlier patrol attempts must not remount SilentPatrolGroup.
    await act(async () => {
      client.setQueryData(['attempt-raw', 'pa-patrol-2'], []);
      client.setQueryData(['attempt-raw', 'pa-patrol-1'], []);
    });
    expect(host.querySelector('.silent-patrol-group')).toBe(patrolEl);
    expect(host.querySelector('#turn-pa-child-say details.wakeup-rail')).toBeNull();
  } finally {
    await act(async () => root.unmount());
    client.clear();
    host.remove();
  }
});

test('resolves Frame-1 attempt.inputIds without getTaskContextInputs, prevents quote-bar flicker across batch raw hydration, and hides unresolvable bare ULID quote bars while preserving jumpFallback summaries', async () => {
  // (a) Frame-1 attempt.inputIds resolves inp_* synchronously with 0 getTaskContextInputs calls,
  //     suppresses adjacent quote bars, renders non-adjacent quotes & .it.u[data-input-id] immediately,
  //     and keeps unhydrated intermediate turns from collapsing cross-turn smart_non_adjacent quotes.
  {
    const { client, host, root } = streamView();
    document.body.appendChild(host);
    const ctxSpy = vi.spyOn(api, 'getTaskContextInputs').mockResolvedValue({ taskId: 'tsk-frame1-inp', inputs: [] });
    const oldRawDeferred = Promise.withResolvers();
    vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (aid) => {
      if (aid === 'att-f1-1') return oldRawDeferred.promise;
      return { events: [] };
    });

    const tl = streamTimeline({
      snapshotSeq: 80,
      task: makeTask({ taskId: 'tsk-frame1-inp', projectId: '_pa', title: 'Hebi8', state: 'succeeded' }),
      attempts: [
        streamAttempt({
          attemptId: 'att-f1-1', taskId: 'tsk-frame1-inp', projectId: '_pa', attemptNo: 1,
          triggerKind: 'initial', initiatorActorKind: 'human', promptText: '第一轮问题',
          inputIds: ['inp_f1_1'], replyKind: 'bus_say', state: 'succeeded', startedAt: 1000, finishedAt: 1200,
        }),
        streamAttempt({
          attemptId: 'att-f1-2', taskId: 'tsk-frame1-inp', projectId: '_pa', attemptNo: 2,
          triggerKind: 'child_result', initiatorActorKind: 'system', promptText: '[Bus Wakeup · direct_message]\n子任务回传',
          replyKind: 'bus_say', state: 'succeeded', startedAt: 2000, finishedAt: 2200,
        }),
        streamAttempt({
          attemptId: 'att-f1-3', taskId: 'tsk-frame1-inp', projectId: '_pa', attemptNo: 3,
          triggerKind: 'followup', initiatorActorKind: 'human', promptText: '第三轮追问详情',
          inputIds: ['inp_f1_3', 'inp_mid_excl'], replyKind: 'bus_say', state: 'succeeded', startedAt: 3000, finishedAt: 3500,
        }),
      ],
      inTurnInputs: [
        { inputId: 'inp_mid_excl', attemptId: 'att-f1-3', seq: 31, body: '轮中补充不应绑到首气泡', createdAt: 3150, mechanism: 'bus_read' },
      ],
      recentAttemptRaw: {
        'att-f1-2': [
          streamMessage({
            seq: 20, eventId: 'ev-f1-2-say', taskId: 'tsk-frame1-inp', attemptId: 'att-f1-2', projectId: '_pa',
            payload: { source: 'bus_say', replyTo: 'inp_f1_1', text: '跨过未水合第一轮回复的补报', phase: 'final_answer' }, createdAt: 2100,
          }),
        ],
        'att-f1-3': [
          streamMessage({
            seq: 30, eventId: 'ev-f1-3-adj', taskId: 'tsk-frame1-inp', attemptId: 'att-f1-3', projectId: '_pa',
            payload: { source: 'bus_say', replyTo: 'inp_f1_3', text: '紧邻回应第三轮' }, createdAt: 3100,
          }),
          streamMessage({
            seq: 32, eventId: 'ev-f1-3-nonadj', taskId: 'tsk-frame1-inp', attemptId: 'att-f1-3', projectId: '_pa',
            payload: { source: 'bus_say', replyTo: 'inp_f1_3', text: '跨条回引第三轮', phase: 'final_answer' }, createdAt: 3300,
          }),
        ],
      },
      attemptRawComplete: { 'att-f1-2': true, 'att-f1-3': true },
    });
    client.setQueryData(['attempt-raw', 'att-f1-2'], tl.recentAttemptRaw['att-f1-2']);
    client.setQueryData(['attempt-raw', 'att-f1-3'], tl.recentAttemptRaw['att-f1-3']);

    try {
      await act(async () => {
        root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-frame1-inp', tl, boot: hebi8Boot({ snapshotSeq: 80 }), displayOnly: false })));
      });

      // Synchronous Frame-1 checks: zero HTTP fallback, leading data-input-id excludes inTurnInputs,
      // adjacent quote bar suppressed, non-adjacent & cross-unhydrated-turn quote bars rendered immediately.
      expect(ctxSpy).not.toHaveBeenCalled();
      const head3 = host.querySelector('#turn-att-f1-3 .it.u:not(.u-injected)');
      expect(head3?.getAttribute('data-input-id')).toBe('inp_f1_3');
      expect(head3?.getAttribute('data-input-ids')).toBeNull();
      expect(host.querySelector('[data-event-id="ev-f1-3-adj"] .bubble-quote-bar')).toBeNull();
      expect(host.querySelector('[data-event-id="ev-f1-3-nonadj"] .bubble-quote-bar .bubble-quote-excerpt')?.textContent).toContain('第三轮追问详情');
      expect(host.querySelector('[data-event-id="ev-f1-2-say"] .bubble-quote-bar .bubble-quote-excerpt')?.textContent).toContain('第一轮问题');

      // Hydrating att-f1-1 keeps cross-turn quote stable without flashing.
      oldRawDeferred.resolve({
        events: [
          streamMessage({
            seq: 10, eventId: 'ev-f1-1-say', taskId: 'tsk-frame1-inp', attemptId: 'att-f1-1', projectId: '_pa',
            payload: { source: 'bus_say', replyTo: 'inp_f1_1', text: '第一轮紧邻回复', phase: 'final_answer' }, createdAt: 1100,
          }),
        ],
      });
      await vi.waitFor(() => expect(host.textContent).toContain('第一轮紧邻回复'));
      expect(ctxSpy).not.toHaveBeenCalled();
      expect(host.querySelector('[data-event-id="ev-f1-1-say"] .bubble-quote-bar')).toBeNull();
      expect(host.querySelector('[data-event-id="ev-f1-2-say"] .bubble-quote-bar .bubble-quote-excerpt')?.textContent).toContain('第一轮问题');
    } finally {
      ctxSpy.mockRestore();
      await act(async () => root.unmount());
      client.clear();
      host.remove();
    }
  }

  // (b) Legacy/mocked timelines without attempt.inputIds: batch-by-batch historical /raw hydration
  //     discovering new inp_* replyTo refs fetches getTaskContextInputs at most ONCE, never drops
  //     contextInputsQ.data, and never flashes .bubble-quote-bar on mounted adjacent turns.
  {
    const { client, host, root } = streamView();
    document.body.appendChild(host);
    const taskId = 'tsk-legacy-batch';
    const raw1Deferred = Promise.withResolvers();
    const raw2Deferred = Promise.withResolvers();
    const ctxSpy = vi.spyOn(api, 'getTaskContextInputs').mockResolvedValue({
      taskId,
      inputs: [
        { inputId: 'inp_leg_1', taskId, attemptId: 'att-leg-1', turnNo: 1, actorKind: 'human', actorId: 'user', provenance: 'human_direct', rawBody: '旧提问 1', rawSha256: '1'.repeat(64), parts: [], hasVerifiedHuman: true, createdAt: 1000 },
        { inputId: 'inp_leg_2', taskId, attemptId: 'att-leg-2', turnNo: 2, actorKind: 'human', actorId: 'user', provenance: 'human_direct', rawBody: '旧提问 2', rawSha256: '2'.repeat(64), parts: [], hasVerifiedHuman: true, createdAt: 2000 },
        { inputId: 'inp_leg_3', taskId, attemptId: 'att-leg-3', turnNo: 3, actorKind: 'human', actorId: 'user', provenance: 'human_direct', rawBody: '当前提问 3', rawSha256: '3'.repeat(64), parts: [], hasVerifiedHuman: true, createdAt: 3000 },
      ],
    });
    vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (aid) => {
      if (aid === 'att-leg-1') return raw1Deferred.promise;
      if (aid === 'att-leg-2') return raw2Deferred.promise;
      return { events: [] };
    });

    const tl = streamTimeline({
      snapshotSeq: 90,
      task: makeTask({ taskId, projectId: '_pa', title: 'Hebi8', state: 'succeeded' }),
      attempts: [
        streamAttempt({ attemptId: 'att-leg-1', taskId, projectId: '_pa', attemptNo: 1, triggerKind: 'initial', initiatorActorKind: 'human', promptText: '旧提问 1', replyKind: 'bus_say', state: 'succeeded', startedAt: 1000, finishedAt: 1200 }),
        streamAttempt({ attemptId: 'att-leg-2', taskId, projectId: '_pa', attemptNo: 2, triggerKind: 'followup', initiatorActorKind: 'human', promptText: '旧提问 2', replyKind: 'bus_say', state: 'succeeded', startedAt: 2000, finishedAt: 2200 }),
        streamAttempt({ attemptId: 'att-leg-3', taskId, projectId: '_pa', attemptNo: 3, triggerKind: 'followup', initiatorActorKind: 'human', promptText: '当前提问 3', replyKind: 'bus_say', state: 'succeeded', startedAt: 3000, finishedAt: 3500 }),
      ],
      recentAttemptRaw: {
        'att-leg-3': [
          streamMessage({ seq: 31, eventId: 'ev-leg-3-adj', taskId, attemptId: 'att-leg-3', projectId: '_pa', payload: { source: 'bus_say', replyTo: 'inp_leg_3', text: '紧邻回复三' }, createdAt: 3100 }),
          streamMessage({ seq: 32, eventId: 'ev-leg-3-nonadj', taskId, attemptId: 'att-leg-3', projectId: '_pa', payload: { source: 'bus_say', replyTo: 'inp_leg_3', text: '跨条回复三', phase: 'final_answer' }, createdAt: 3200 }),
        ],
      },
      attemptRawComplete: { 'att-leg-3': true },
    });
    client.setQueryData(['attempt-raw', 'att-leg-3'], tl.recentAttemptRaw['att-leg-3']);

    let adjQuoteFlashCount = 0;
    const observer = new MutationObserver(() => {
      if (host.querySelector('[data-event-id="ev-leg-3-adj"] .bubble-quote-bar')) {
        adjQuoteFlashCount++;
      }
    });
    observer.observe(host, { childList: true, subtree: true });

    try {
      await act(async () => {
        root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId, tl, boot: hebi8Boot({ snapshotSeq: 90 }), displayOnly: false })));
      });
      // Even before getTaskContextInputs resolves, adjacent turn never flashes raw-ID quote bar.
      expect(host.querySelector('[data-event-id="ev-leg-3-adj"] .bubble-quote-bar')).toBeNull();
      await vi.waitFor(() => {
        expect(ctxSpy).toHaveBeenCalledTimes(1);
        expect(host.querySelector('[data-event-id="ev-leg-3-nonadj"] .bubble-quote-bar .bubble-quote-excerpt')?.textContent).toContain('当前提问 3');
      });

      // Hydrate att-leg-2 discovering inp_leg_2, then att-leg-1 discovering inp_leg_1:
      // contextInputsQ must NOT refetch or drop data, and att-leg-3 adjacent bubble must never flash.
      raw2Deferred.resolve({
        events: [
          streamMessage({ seq: 21, eventId: 'ev-leg-2-adj', taskId, attemptId: 'att-leg-2', projectId: '_pa', payload: { source: 'bus_say', replyTo: 'inp_leg_2', text: '紧邻回复二', phase: 'final_answer' }, createdAt: 2100 }),
        ],
      });
      await vi.waitFor(() => expect(host.textContent).toContain('紧邻回复二'));
      expect(ctxSpy).toHaveBeenCalledTimes(1);
      expect(client.getQueryData(['task-context-inputs', taskId])?.inputs).toHaveLength(3);
      expect(host.querySelector('[data-event-id="ev-leg-2-adj"] .bubble-quote-bar')).toBeNull();
      expect(host.querySelector('[data-event-id="ev-leg-3-nonadj"] .bubble-quote-bar .bubble-quote-excerpt')?.textContent).toContain('当前提问 3');

      raw1Deferred.resolve({
        events: [
          streamMessage({ seq: 11, eventId: 'ev-leg-1-adj', taskId, attemptId: 'att-leg-1', projectId: '_pa', payload: { source: 'bus_say', replyTo: 'inp_leg_1', text: '紧邻回复一', phase: 'final_answer' }, createdAt: 1100 }),
        ],
      });
      await vi.waitFor(() => expect(host.textContent).toContain('紧邻回复一'));
      expect(ctxSpy).toHaveBeenCalledTimes(1);
      expect(client.getQueryData(['task-context-inputs', taskId])?.inputs).toHaveLength(3);
      expect(host.querySelector('[data-event-id="ev-leg-1-adj"] .bubble-quote-bar')).toBeNull();
      expect(adjQuoteFlashCount).toBe(0);
    } finally {
      observer.disconnect();
      ctxSpy.mockRestore();
      await act(async () => root.unmount());
      client.clear();
      host.remove();
    }
  }

  // (c) Unresolvable bare ULID replyTo without quoteEntry or fallbackSummary renders zero broken
  //     .bubble-quote-bar, while explicit jumpFallbackByEventId still renders .bubble-quote-bar.
  {
    const { client, host, root } = streamView();
    document.body.appendChild(host);
    const bareUlid = '01MB39A1755R53TPVAZ1S8TWN2';
    const tl = streamTimeline({
      snapshotSeq: 40,
      task: makeTask({ taskId: 'tsk-bare-ulid', projectId: '_pa', title: 'Hebi8', state: 'succeeded' }),
      attempts: [
        streamAttempt({
          attemptId: 'att-ulid-1', taskId: 'tsk-bare-ulid', projectId: '_pa', attemptNo: 1,
          triggerKind: 'followup', initiatorActorKind: 'human', promptText: '查看状态',
          inputIds: ['inp_ulid_1'], replyKind: 'bus_say', state: 'succeeded', startedAt: 1000, finishedAt: 1200,
        }),
      ],
      recentAttemptRaw: {
        'att-ulid-1': [
          streamMessage({
            seq: 11, eventId: 'ev-ulid-say', taskId: 'tsk-bare-ulid', attemptId: 'att-ulid-1', projectId: '_pa',
            payload: { source: 'bus_say', replyTo: bareUlid, text: '收到裸 ULID 消息，正常显示正文', phase: 'final_answer' }, createdAt: 1100,
          }),
        ],
      },
      attemptRawComplete: { 'att-ulid-1': true },
    });
    client.setQueryData(['attempt-raw', 'att-ulid-1'], tl.recentAttemptRaw['att-ulid-1']);

    try {
      await act(async () => {
        root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-bare-ulid', tl, boot: hebi8Boot({ snapshotSeq: 40 }), displayOnly: true })));
      });
      expect(host.textContent).toContain('收到裸 ULID 消息，正常显示正文');
      expect(host.querySelector('.bubble-quote-bar')).toBeNull();
      expect(host.textContent).not.toContain(bareUlid);

      // Explicit fallbackSummary via jumpFallbackByEventId still mounts .bubble-quote-bar.
      await act(async () => {
        root.render(
          h(QueryClientProvider, { client }, h(Segments, {
            segs: [{
              kind: 'busReply',
              key: 'br-ulid-fb',
              eventId: 'ev-ulid-fb',
              seq: 12,
              text: '附带回退摘要的回复',
              replyTo: bareUlid,
              createdAt: 1200,
            }],
            taskId: 'tsk-bare-ulid',
            isPA: true,
            jumpFallbackByEventId: { 'ev-ulid-fb': 'worker: 远端回退摘要' },
          })),
        );
      });
      const fbBar = host.querySelector('.bubble-quote-bar');
      expect(fbBar).not.toBeNull();
      expect(fbBar?.querySelector('.bubble-quote-excerpt')?.textContent).toBe('worker: 远端回退摘要');
    } finally {
      await act(async () => root.unmount());
      client.clear();
      host.remove();
    }
  }
});
