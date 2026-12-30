// @vitest-environment happy-dom
globalThis.IS_REACT_ACT_ENVIRONMENT = true;
import { Window as HappyWindow } from 'happy-dom';
import indexCss from '../src/index.css?raw';
import { act, createElement as h } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { Sidebar } from '../src/components/Sidebar';
import { api } from '../src/lib/api';
import { childSessionMark, hhmm, mergeSessionMarks, sessionMark } from '../src/lib/format';
import { buildSegments, mergeTurnSegmentEvents, projectTurnMessages, selectTurnReply } from '../src/lib/segments';
import { isSilentBackgroundWakeupTurn } from '../src/lib/wakeup';
import { PipelinesPage } from '../src/pages/PipelinesPage';
import { githubPollMessage } from '../src/pages/pipelines/Sources';
import { SettingsGeneralSection } from '../src/pages/settings/SettingsGeneralSection';
import { createPreviewApi } from '../src/preview/api';
import { RightCard } from '../src/session/RightCard';
import { SessionConversation } from '../src/session/SessionConversation';
import { resolveChildAnchorAttemptId } from '../src/session/Turn';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';

const liveApi = { ...api };
let host, root, qc, mock, boot;

const get = (sel, el = host) => el.querySelector(sel);
const all = (sel, el = host) => [...el.querySelectorAll(sel)];
const tick = (ms = 10) => act(async () => vi.advanceTimersByTimeAsync(ms));
const click = async (el) => {
  expect(el).toBeTruthy();
  await act(async () => el.click());
  await tick();
};
const type = (el, text) => act(async () => {
  Object.getOwnPropertyDescriptor(Object.getPrototypeOf(el), 'value').set.call(el, text);
  el.dispatchEvent(new Event('input', { bubbles: true }));
});
const render = async (node) => {
  await act(async () => root.render(h(QueryClientProvider, { client: qc }, node)));
  await tick();
};

beforeEach(async () => {
  vi.useFakeTimers();
  vi.spyOn(document, 'hidden', 'get').mockReturnValue(false);
  vi.spyOn(navigator, 'onLine', 'get').mockReturnValue(true);
  host = document.createElement('div');
  document.body.appendChild(host);
  root = createRoot(host);
  qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  store.setState({
    sidebarCollapsed: false,
    expandedProjects: { orbit: true, notes: true, atlas: true },
    expandedParents: {},
    seenTasks: {},
    previewPhase: null,
    curfewActive: false,
    wsStatus: 'live',
    hubLatency: 8,
    toast: null,
  });
  mock = createPreviewApi(Date.UTC(2026, 11, 25, 10, 0));
  Object.assign(api, mock);
  boot = await mock.bootstrap();
  qc.setQueryData(['bootstrap'], boot);
});

afterEach(async () => {
  await act(async () => root.unmount());
  qc.clear();
  host.remove();
  vi.restoreAllMocks();
  Object.assign(api, liveApi);
  delete api.setBusPreset;
  vi.useRealTimers();
});

test('resolveChildAnchorAttemptId anchors orphan children chronologically and never drifts onto isLast', () => {
  const attempts = [
    { attemptId: 'att-1', startedAt: 1000 },
    { attemptId: 'att-2', startedAt: 2000 },
    { attemptId: 'att-3', startedAt: 3000 },
  ];
  expect(resolveChildAnchorAttemptId({ delegatedByAttemptId: 'att-2', createdAt: 9999 }, attempts)).toBe('att-2');
  expect(resolveChildAnchorAttemptId({ delegatedByAttemptId: '', createdAt: 1500 }, attempts)).toBe('att-1');
  expect(resolveChildAnchorAttemptId({ delegatedByAttemptId: 'att-missing', createdAt: 2500 }, attempts)).toBe('att-2');
  expect(resolveChildAnchorAttemptId({ delegatedByAttemptId: '', createdAt: 500 }, attempts)).toBe('att-1');
  expect(resolveChildAnchorAttemptId({ delegatedByAttemptId: '', createdAt: 0 }, attempts)).toBe('att-1');
  expect(resolveChildAnchorAttemptId({ delegatedByAttemptId: '', createdAt: 1500 }, [])).toBeUndefined();
});

test('timeline keeps child without delegatedByAttemptId pinned on historical turn and renders unified right-side timestamps', async () => {
  const t1Start = Date.UTC(2026, 11, 25, 9, 10);
  const t1Finish = Date.UTC(2026, 11, 25, 9, 12);
  const t2Start = Date.UTC(2026, 11, 25, 9, 20);
  const t2Finish = Date.UTC(2026, 11, 25, 9, 21);
  const t3Start = Date.UTC(2026, 11, 25, 9, 30);
  const t3Finish = Date.UTC(2026, 11, 25, 9, 32);

  const tl = {
    task: {
      taskId: 'tsk_anchor',
      projectId: 'orbit',
      title: 'Anchor Test',
      goal: 'Initial prompt',
      requiredCapability: 'code',
      preferredAdapter: 'agy',
      state: 'done',
      openAnnotationCount: 0,
      deliveryCount: 0,
      queuedInputCount: 0,
      workerCount: 0,
      version: 1,
      readyVersion: 1,
      createdBy: 'human',
      createdAt: t1Start,
      updatedAt: t3Finish,
    },
    children: [
      {
        taskId: 'tsk_orphan_child',
        projectId: 'orbit',
        parentTaskId: 'tsk_anchor',
        delegatedByAttemptId: '',
        title: 'Early Worker',
        goal: 'Work from turn 1',
        state: 'done',
        deliveryCount: 0,
        attemptCount: 1,
        openApprovalCount: 0,
        version: 1,
        readyVersion: 1,
        createdAt: t1Start + 30_000,
        updatedAt: t1Finish,
      },
    ],
    attempts: [
      {
        attemptId: 'att-1',
        taskId: 'tsk_anchor',
        projectId: 'orbit',
        attemptNo: 1,
        machineId: 'mac-node',
        adapter: 'agy',
        triggerKind: 'initial',
        initiatorActorKind: 'human',
        promptText: 'Initial prompt',
        state: 'succeeded',
        startedAt: t1Start,
        finishedAt: t1Finish,
      },
      {
        attemptId: 'att-2',
        taskId: 'tsk_anchor',
        projectId: 'orbit',
        attemptNo: 2,
        machineId: 'mac-node',
        adapter: 'agy',
        triggerKind: 'child_result',
        initiatorActorKind: 'system',
        state: 'succeeded',
        startedAt: t2Start,
        finishedAt: t2Finish,
        childResult: {
          childTaskId: 'tsk_orphan_child',
          childTitle: 'Early Worker',
          childState: 'succeeded',
          summary: 'Worker finished cleanly.',
        },
      },
      {
        attemptId: 'att-3',
        taskId: 'tsk_anchor',
        projectId: 'orbit',
        attemptNo: 3,
        machineId: 'mac-node',
        adapter: 'agy',
        triggerKind: 'followup',
        initiatorActorKind: 'system',
        busWakeReason: 'timer',
        promptText: '[Bus Wakeup · timer]\nLater timer check',
        state: 'succeeded',
        startedAt: t3Start,
        finishedAt: t3Finish,
      },
    ],
    deliveries: [],
    annotations: [],
    pendingInputs: [],
    approvals: [],
    sources: [],
    boardMembers: [],
    events: [],
    replyEventIds: { 'att-1': 'ev-1', 'att-3': 'ev-3' },
  };
  qc.setQueryData(['task-goals', 'tsk_anchor'], { goalTrail: [] });
  qc.setQueryData(['attempt-raw', 'att-1'], [
    {
      seq: 1, eventId: 'ev-1-th', streamId: 'att-1', taskId: 'tsk_anchor', attemptId: 'att-1',
      projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.thought_batch',
      visibility: 'raw_acp', payload: { text: 'Planning delegation' }, createdAt: t1Start + 1000,
    },
    {
      seq: 2, eventId: 'ev-1-tc', streamId: 'att-1', taskId: 'tsk_anchor', attemptId: 'att-1',
      projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.tool_call',
      visibility: 'raw_acp', payload: { toolCallId: 'tc1', name: 'read', title: 'README.md', status: 'completed' }, createdAt: t1Start + 5000,
    },
    {
      seq: 3, eventId: 'ev-1', streamId: 'att-1', taskId: 'tsk_anchor', attemptId: 'att-1',
      projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch',
      visibility: 'raw_acp', payload: { text: 'Dispatched worker.', phase: 'final_answer' }, createdAt: t1Start + 9000,
    },
  ]);
  qc.setQueryData(['attempt-raw', 'att-2'], []);
  qc.setQueryData(['attempt-raw', 'att-3'], [
    {
      seq: 4, eventId: 'ev-3', streamId: 'att-3', taskId: 'tsk_anchor', attemptId: 'att-3',
      projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch',
      visibility: 'raw_acp', payload: { text: 'Timer check summary.', phase: 'final_answer' }, createdAt: t3Start + 4000,
    },
  ]);

  await render(h(SessionConversation, { taskId: 'tsk_anchor', tl, boot, displayOnly: true }));

  // Child without delegatedByAttemptId stays anchored to Turn 1 (never drifts to Turn 3 / isLast).
  const turn1 = get('#turn-att-1');
  const turn2 = get('#turn-att-2');
  const turn3 = get('#turn-att-3');
  expect(turn1.textContent).toContain('Early Worker');
  expect(turn3.textContent).not.toContain('Early Worker');

  // ProcessGroup puts timer.mono and chevron together inside trailing .proc-trail on right.
  const procTrail = get('.proc-heading .proc-trail', turn1);
  expect(procTrail).toBeTruthy();
  expect(get('.proc-timer.mono', procTrail)?.textContent).toBe('4s');
  expect(procTrail.lastElementChild?.classList.contains('proc-chev')).toBe(true);

  // Response card renders low-contrast right-aligned mono timestamp using attempt.finishedAt.
  expect(get('.turn-response-card .turn-response-time.mono', turn1)?.textContent).toBe(hhmm(t1Finish));
  expect(get('.turn-response-card .turn-response-time.mono', turn3)?.textContent).toBe(hhmm(t3Finish));

  // InboundCommRail collapsed summary shows .wakeup-time.mono left of .comm-chev, matching WakeupRail.
  const inTrail = get('details.comm-in > summary .comm-trail', turn2);
  expect(get('.wakeup-time.mono', inTrail)?.textContent).toBe(hhmm(t2Start));
  expect(inTrail.lastElementChild?.classList.contains('comm-chev')).toBe(true);
  const wakeTrail = get('details.wakeup-rail > summary .comm-trail', turn3);
  expect(get('.wakeup-time.mono', wakeTrail)?.textContent).toBe(hhmm(t3Start));
  expect(wakeTrail.lastElementChild?.classList.contains('comm-chev')).toBe(true);
});

test('subscribed_wakeup folds Done./empty silent checks as 后台检查, preserves substantive prose reports, and keeps Say updates', async () => {
  // Unit check for projectTurnMessages with isSubscribedWakeup:
  // Done. folds into work while substantive Markdown prose remains visible as msg.
  const doneSegs = [
    { kind: 'msg', key: 'm1', text: 'Done.', phase: 'final_answer', createdAt: 1000 },
  ];
  const foldedDone = projectTurnMessages(doneSegs, undefined, false, {
    isPA: false,
    isNonHumanWakeup: true,
    isSubscribedWakeup: true,
  });
  expect(foldedDone[0].kind).toBe('work');

  const reportSegs = [
    { kind: 'msg', key: 'm2', text: '## Investigation Report\nRoot cause confirmed.', phase: 'final_answer', createdAt: 1000 },
  ];
  const keptReport = projectTurnMessages(reportSegs, reportSegs[0], false, {
    isPA: false,
    isNonHumanWakeup: true,
    isSubscribedWakeup: true,
  });
  expect(keptReport[0].kind).toBe('msg');

  // Component check on cloned preview `context` timeline:
  // adjust cloned context-a2 to silent Done. (leaving preview fixture untouched) and add:
  // - context-a5: substantive prose WITHOUT replyKind, preceded by commentary messageId="a" (must NOT fold!)
  // - context-a6: chunked "Done" + "." WITHOUT replyKind (must fold as silent!)
  const tl = structuredClone(await mock.getTaskTimeline('context', { inlineRecentRaw: true }));
  for (const ev of tl.recentAttemptRaw?.['context-a2'] ?? []) {
    if (ev.kind === 'acp.message_batch') {
      ev.payload = { ...ev.payload, text: 'Done.' };
    }
  }
  const proseWakeAttempt = {
    attemptId: 'context-a5',
    taskId: 'context',
    projectId: 'orbit',
    attemptNo: 5,
    machineId: 'hub-node',
    adapter: 'agy',
    triggerKind: 'followup',
    initiatorActorKind: 'system',
    turnPresenceMode: 'subscribed_wakeup',
    busWakeReason: 'child_result',
    state: 'succeeded',
    promptText: '[Bus Wakeup · child_result]\nChild finished analysis',
    startedAt: Date.now() - 30_000,
    finishedAt: Date.now() - 20_000,
  };
  const proseWakeRaw = [
    {
      seq: 998,
      eventId: 'ev-context-a5-commentary',
      streamId: 'context-a5',
      projectId: 'orbit',
      taskId: 'context',
      attemptId: 'context-a5',
      actorKind: 'agent',
      actorId: 'agy',
      kind: 'acp.message_batch',
      visibility: 'raw_acp',
      payload: { messageId: 'a', phase: 'commentary', text: '正在整理最终报告…' },
      createdAt: Date.now() - 26_000,
    },
    {
      seq: 999,
      eventId: 'ev-context-a5-report',
      streamId: 'context-a5',
      projectId: 'orbit',
      taskId: 'context',
      attemptId: 'context-a5',
      actorKind: 'agent',
      actorId: 'agy',
      kind: 'acp.message_batch',
      visibility: 'raw_acp',
      payload: { messageId: 'b', text: '## 根因调查报告\n已完成排查，详见正文。' },
      createdAt: Date.now() - 25_000,
    },
  ];
  const chunkedDoneAttempt = {
    ...proseWakeAttempt,
    attemptId: 'context-a6',
    attemptNo: 6,
    busWakeReason: 'timer',
    promptText: '[Bus Wakeup · timer]\nChunked silent check',
    startedAt: Date.now() - 15_000,
    finishedAt: Date.now() - 10_000,
  };
  const chunkedDoneRaw = [
    {
      seq: 1001,
      eventId: 'ev-context-a6-c1',
      streamId: 'context-a6',
      projectId: 'orbit',
      taskId: 'context',
      attemptId: 'context-a6',
      actorKind: 'agent',
      actorId: 'agy',
      kind: 'acp.message_batch',
      visibility: 'raw_acp',
      payload: { messageId: 'm_done', text: 'Done' },
      createdAt: Date.now() - 12_000,
    },
    {
      seq: 1002,
      eventId: 'ev-context-a6-c2',
      streamId: 'context-a6',
      projectId: 'orbit',
      taskId: 'context',
      attemptId: 'context-a6',
      actorKind: 'agent',
      actorId: 'agy',
      kind: 'acp.message_batch',
      visibility: 'raw_acp',
      payload: { messageId: 'm_done', text: '.' },
      createdAt: Date.now() - 11_000,
    },
  ];
  tl.attempts.push(proseWakeAttempt, chunkedDoneAttempt);
  tl.recentAttemptRaw['context-a5'] = proseWakeRaw;
  tl.recentAttemptRaw['context-a6'] = chunkedDoneRaw;
  tl.attemptRawComplete['context-a5'] = true;
  tl.attemptRawComplete['context-a6'] = true;

  // Direct wakeup helper regression checks without replyKind:
  // commentary(messageId="a") -> unphased prose(messageId="b") stays visible; chunked "Done"+"." folds as silent.
  expect(isSilentBackgroundWakeupTurn(proseWakeAttempt, tl, proseWakeRaw, true)).toBe(false);
  expect(isSilentBackgroundWakeupTurn(chunkedDoneAttempt, tl, chunkedDoneRaw, true)).toBe(true);

  qc.setQueryData(['task-goals', 'context'], { goalTrail: [] });
  for (const [aid, evs] of Object.entries(tl.recentAttemptRaw ?? {})) {
    qc.setQueryData(['attempt-raw', aid], evs);
  }
  await render(h(SessionConversation, { taskId: 'context', tl, boot, displayOnly: true }));

  const silentGroups = all('.silent-patrol-group');
  expect(silentGroups).toHaveLength(2);
  const silentGroup = silentGroups[0];
  expect(silentGroup.getAttribute('data-silent-patrol-count')).toBe('2');
  expect(silentGroup.textContent).toContain('后台检查 · 2 次无新动态');
  expect(get('#turn-context-a2')).toBeNull();
  expect(get('#turn-context-a3')).toBeNull();
  expect(silentGroups[1].getAttribute('data-silent-patrol-count')).toBe('1');
  expect(get('#turn-context-a6')).toBeNull();

  // Turn 4 (subscribed_wakeup with bus_say end=true) stays visible with Say and zero Response card.
  const sayTurn = get('#turn-context-a4');
  expect(sayTurn).toBeTruthy();
  expect(all('.say-msg.bus-reply-seg', sayTurn)).toHaveLength(1);
  expect(all('.turn-response-card', sayTurn)).toHaveLength(0);

  // Turn 5 (subscribed_wakeup with commentary -> unphased prose, zero bus_say, no replyKind) stays unfolded and renders full Detail.
  const proseTurn = get('#turn-context-a5');
  expect(proseTurn).toBeTruthy();
  expect(get('.turn-detail-card[data-detail-surface="true"]', proseTurn)?.textContent).toContain('根因调查报告');

  // Expanding the silent group reveals internal WakeupRail & ProcessGroup with Done. folded.
  await click(get('.silent-patrol-row', silentGroup));
  expect(get('#turn-context-a2')).toBeTruthy();
  expect(get('#turn-context-a2').textContent).not.toContain('Done.');
});

test('Sidebar shows single-slot armed mark with strict priority, unread exclusion, and Plan A conditional bleed-through', async () => {
  expect(mergeSessionMarks('armed', 'ready')).toBe('ready');
  expect(mergeSessionMarks('armed', 'running')).toBe('running');
  expect(mergeSessionMarks('armed', 'needs-you')).toBe('needs-you');
  expect(mergeSessionMarks('armed', 'failed')).toBe('failed');
  expect(mergeSessionMarks(null, 'armed')).toBe('armed');

  // Preview `context` is resting (`done`) and bound to active schedule `sc-context-watch`.
  await render(h(Sidebar, { boot, route: { name: 'home' } }));
  const ctxRow = all('.th').find((b) => b.textContent.includes('上下文连续性收敛'));
  expect(ctxRow).toBeTruthy();
  expect(all('.smark', ctxRow)).toHaveLength(1);
  expect(get('.smark', ctxRow)?.dataset.statusMark).toBe('armed');
  expect(ctxRow.title).toContain('挂有 1 项定时 · 下次');

  // If the same task has humanUnread, ONLY the single unread dot renders (never 2 marks!).
  const unreadBoot = structuredClone(boot);
  const unreadCtx = unreadBoot.activeTasks.find((t) => t.taskId === 'context');
  if (unreadCtx) {
    unreadCtx.humanSubscribed = true;
    unreadCtx.humanUnread = true;
    unreadCtx.humanNotifyKind = 'reply';
    unreadCtx.humanNotifySummary = 'CI passed';
  }
  const origListProj = api.listProjectTasks;
  vi.spyOn(api, 'listProjectTasks').mockImplementation(async (pid, archived) => {
    const list = await origListProj(pid, archived);
    return list.map((t) => (t.taskId === 'context'
      ? { ...t, humanSubscribed: true, humanUnread: true, humanNotifyKind: 'reply', humanNotifySummary: 'CI passed' }
      : t));
  });
  qc.invalidateQueries({ queryKey: ['project-tasks', 'orbit'] });
  await render(h(Sidebar, { boot: unreadBoot, route: { name: 'home' } }));
  await tick(20);
  const unreadRow = all('.th').find((b) => b.textContent.includes('上下文连续性收敛'));
  expect(all('.smark', unreadRow)).toHaveLength(1);
  expect(get('[data-human-unread="reply"]', unreadRow)).toBeTruthy();
  expect(get('[data-status-mark="armed"]', unreadRow)).toBeNull();

  // Plan A conditional bleed-through: collapsed parent with an armed child shows armed; expanding clears parent and shows child armed.
  const parentTask = {
    taskId: 'p-clean', projectId: 'orbit', title: 'Clean Parent', goal: 'Parent', requiredCapability: 'code',
    preferredAdapter: 'agy', state: 'done', openAnnotationCount: 0, deliveryCount: 0, queuedInputCount: 0,
    workerCount: 0, childCount: 1, version: 1, readyVersion: 0, createdBy: 'human', createdAt: 1000, updatedAt: 2000,
  };
  const childTask = {
    taskId: 'c-armed', projectId: 'orbit', parentTaskId: 'p-clean', title: 'Armed Child', goal: 'Child',
    requiredCapability: 'code', preferredAdapter: 'agy', state: 'done', openAnnotationCount: 0, deliveryCount: 0,
    queuedInputCount: 0, workerCount: 0, version: 1, readyVersion: 0, createdBy: 'human', createdAt: 1100, updatedAt: 2100,
  };
  const planABoot = { ...boot, activeTasks: [parentTask, childTask], openInboxItems: [] };
  vi.spyOn(api, 'listProjectTasks').mockResolvedValue([parentTask, childTask]);
  vi.spyOn(api, 'listChildren').mockResolvedValue({ children: [{ ...childTask, openApprovalCount: 0, attemptCount: 1 }] });
  const origBp = await mock.getBusBackplane();
  vi.spyOn(api, 'getBusBackplane').mockResolvedValue({
    ...origBp,
    schedules: [{
      scheduleId: 'sc-child', targetKind: 'direct', targetId: 'task:c-armed', ruleKind: 'once',
      title: 'Child Wake', state: 'active', nextRunAt: Date.UTC(2026, 11, 25, 11, 30), runCount: 0, maxRuns: 1,
    }],
    subscriptions: [],
    wakeGates: [],
  });
  qc.clear();
  qc.setQueryData(['bootstrap'], planABoot);
  await render(h(Sidebar, { boot: planABoot, route: { name: 'home' } }));
  await tick(20);
  const parentCollapsed = all('.th').find((b) => b.textContent.includes('Clean Parent'));
  expect(get('[data-status-mark="armed"]', parentCollapsed)).toBeTruthy();
  await click(get('.th-caret-btn', parentCollapsed.closest('.th-wrap')));
  const parentExpanded = all('.th').find((b) => b.textContent.includes('Clean Parent'));
  const childRow = all('.th-child').find((b) => b.textContent.includes('Armed Child'));
  expect(get('[data-status-mark]', parentExpanded)).toBeNull();
  expect(get('[data-status-mark="armed"]', childRow)).toBeTruthy();
});

test('RightCard displays compact 定时与唤醒 section and supports in-place 2-step schedule cancellation', async () => {
  const cancelSpy = vi.spyOn(api, 'cancelBusSchedule');
  const tl = await mock.getTaskTimeline('context');
  await render(h(RightCard, { tl, boot }));
  await tick(20);
  expect(host.textContent).toContain('定时与唤醒');
  expect(host.textContent).toContain('晚间构建与依赖检查');
  expect(host.textContent).toContain('在管道中管理 →');

  // Step 1 arms cancel, Step 2 confirms and cancels.
  await click(get('[aria-label="取消定时 晚间构建与依赖检查"]'));
  expect(cancelSpy).not.toHaveBeenCalled();
  await click(get('[aria-label="确认取消定时 晚间构建与依赖检查"]'));
  expect(cancelSpy).toHaveBeenCalledWith('sc-context-watch', 'task:context');
});

test('Pipelines Attention shows active standby wakeups even with 0 issues, and Sources supports GitHub ETag CRUD + poll', async () => {
  mock.setBusPreset('normal');
  await render(h(PipelinesPage, { boot, view: 'attention' }));
  await tick(20);
  const att = get('#panel-attention');
  expect(att.textContent).toContain('暂无需要处理的事项');
  expect(att.textContent).toContain('待命中的定时与唤醒');
  expect(att.textContent).toContain('晚间构建与依赖检查');
  expect(att.textContent).toContain('门 A · 缓存验收');
  expect(att.textContent).toContain('最近唤醒与动态');

  // Switch to Listeners and verify GitHub ETag source creation, poll_now, and deletion.
  const upsertGH = vi.spyOn(api, 'upsertBusGitHub');
  const pollGH = vi.spyOn(api, 'pollBusGitHubNow');
  const delGH = vi.spyOn(api, 'deleteBusGitHub');
  await render(h(PipelinesPage, { boot, view: 'listeners' }));
  await tick(20);

  // Existing preview GitHub source is visible and supports 立即检查 (304 then new event).
  const existingBtn = get('[aria-label="GitHub example-org/orbit-app"]');
  expect(existingBtn).toBeTruthy();
  await click(existingBtn);
  const existingRow = existingBtn.closest('.pipe-item');
  const checkBtn = all('button', existingRow).find((b) => b.textContent.trim() === '立即检查');
  await click(checkBtn);
  expect(pollGH).toHaveBeenCalledWith('example-org-orbit-app');
  expect(existingRow.textContent).toContain('304 · 内容未变化');
  await click(checkBtn);
  expect(existingRow.textContent).toContain('新增 1 条事件');

  // Create a new GitHub ETag source via chooser.
  await click(get('[aria-label="新建外部管道源"]'));
  const ghChoose = all('button').find((b) => b.textContent.trim() === 'GitHub 仓库 (ETag)');
  expect(ghChoose).toBeTruthy();
  await click(ghChoose);
  await type(get('[aria-label="GitHub 仓库"]'), 'example-org/web-client');
  await type(get('[aria-label="GitHub 轮询间隔"]'), '10');
  await click(get('form [type="submit"]'));
  expect(upsertGH).not.toHaveBeenCalled();
  expect(get('form').textContent).toContain('至少 15 秒');
  await type(get('[aria-label="GitHub 轮询间隔"]'), '30');
  await click(get('form [type="submit"]'));
  expect(upsertGH).toHaveBeenCalledWith(expect.objectContaining({
    repo: 'example-org/web-client',
    events: ['workflow_runs', 'releases'],
    poll_interval_sec: 30,
    mode: 'inbox',
  }));
  const createdRow = get('[aria-label="GitHub example-org/web-client"]').closest('.pipe-item');
  await click(all('button', createdRow).find((b) => b.textContent.trim() === '删除'));
  await click(all('button', createdRow).find((b) => b.textContent.trim() === '确认删除'));
  expect(delGH).toHaveBeenCalledWith('example-org-web-client');

  // Mixed 200 (new event) + 304 (last endpoint) MUST report new events via aggregate not_modified, never "内容未变化".
  expect(githubPollMessage({
    source_id: 's1', repo: 'example-org/orbit-app', emitted_events: 1, not_modified: false, status_code: 304,
  })).toBe('检查完成 · 新增 1 条事件');
  expect(githubPollMessage({
    source_id: 's1', repo: 'example-org/orbit-app', emitted_events: 0, not_modified: true, status_code: 304,
  })).toBe('304 · 内容未变化（0 配额）');
});

test('Say+Detail unbundles end=true epilogue folding from native streaming Detail, and CSS tokens match Lunar Umbra', async () => {
  const t1Start = Date.UTC(2026, 11, 25, 11, 0);
  const t1Finish = Date.UTC(2026, 11, 25, 11, 2);
  const t2Start = Date.UTC(2026, 11, 25, 11, 5);
  const t2Finish = Date.UTC(2026, 11, 25, 11, 6);
  const t3Start = Date.UTC(2026, 11, 25, 11, 10);
  const t3Finish = Date.UTC(2026, 11, 25, 11, 12);
  const t4Start = Date.UTC(2026, 11, 25, 11, 15);

  const tl = {
    task: {
      taskId: 'tsk_coexist',
      projectId: 'orbit',
      title: 'Say + Detail Unification',
      goal: 'Investigate latency',
      requiredCapability: 'code',
      preferredAdapter: 'agy',
      state: 'running',
      activeAttemptId: 'att-coexist-4',
      openAnnotationCount: 0,
      deliveryCount: 0,
      queuedInputCount: 0,
      workerCount: 0,
      version: 4,
      readyVersion: 3,
      createdBy: 'human',
      createdAt: t1Start,
      updatedAt: t4Start,
    },
    children: [],
    attempts: [
      {
        attemptId: 'att-coexist-1',
        taskId: 'tsk_coexist',
        projectId: 'orbit',
        attemptNo: 1,
        machineId: 'mac-node',
        adapter: 'agy',
        triggerKind: 'initial',
        initiatorActorKind: 'human',
        promptText: 'Investigate latency and write a summary report',
        state: 'succeeded',
        startedAt: t1Start,
        finishedAt: t1Finish,
      },
      {
        attemptId: 'att-coexist-2',
        taskId: 'tsk_coexist',
        projectId: 'orbit',
        attemptNo: 2,
        machineId: 'mac-node',
        adapter: 'agy',
        triggerKind: 'followup',
        initiatorActorKind: 'human',
        promptText: 'Confirm fix deployed',
        state: 'succeeded',
        startedAt: t2Start,
        finishedAt: t2Finish,
      },
      {
        attemptId: 'att-coexist-3',
        taskId: 'tsk_coexist',
        projectId: 'orbit',
        attemptNo: 3,
        machineId: 'mac-node',
        adapter: 'agy',
        triggerKind: 'followup',
        initiatorActorKind: 'human',
        promptText: 'Stream full latency table after upfront Say',
        state: 'succeeded',
        startedAt: t3Start,
        finishedAt: t3Finish,
      },
      {
        attemptId: 'att-coexist-4',
        taskId: 'tsk_coexist',
        projectId: 'orbit',
        attemptNo: 4,
        machineId: 'mac-node',
        adapter: 'agy',
        triggerKind: 'followup',
        initiatorActorKind: 'human',
        promptText: 'Live stream second breakdown',
        state: 'running',
        startedAt: t4Start,
        finishedAt: null,
      },
    ],
    deliveries: [],
    annotations: [],
    pendingInputs: [],
    approvals: [],
    sources: [],
    boardMembers: [],
    events: [],
    replyEventIds: {
      'att-coexist-1': 'ev-say-detail',
      'att-coexist-2': 'ev-say-final-edit',
      'att-coexist-3': 'ev-native-detail-3',
    },
  };
  qc.setQueryData(['task-goals', 'tsk_coexist'], { goalTrail: [] });
  qc.setQueryData(['attempt-raw', 'att-coexist-1'], [
    {
      seq: 1, eventId: 'ev-say-detail', streamId: 'att-coexist-1', taskId: 'tsk_coexist', attemptId: 'att-coexist-1',
      projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch',
      visibility: 'raw_acp', payload: {
        source: 'bus_say',
        text: 'Found the slow query, full breakdown attached below.',
        detail: '## Latency Report\n\nP99 dropped from 420ms to 18ms.',
      }, createdAt: t1Start + 1000,
    },
    {
      seq: 2, eventId: 'ev-done-1', streamId: 'att-coexist-1', taskId: 'tsk_coexist', attemptId: 'att-coexist-1',
      projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch',
      visibility: 'raw_acp', payload: { text: 'Done.', phase: 'final_answer' }, createdAt: t1Start + 5000,
    },
  ]);
  qc.setQueryData(['attempt-raw', 'att-coexist-2'], [
    {
      seq: 3, eventId: 'ev-say-final-edit', streamId: 'att-coexist-2', taskId: 'tsk_coexist', attemptId: 'att-coexist-2',
      projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch',
      visibility: 'raw_acp', payload: { source: 'bus_say', text: 'Checking deployment...' }, createdAt: t2Start + 1000,
    },
    {
      seq: 4, eventId: 'ev-say-edit', streamId: 'att-coexist-2', taskId: 'tsk_coexist', attemptId: 'att-coexist-2',
      projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch',
      visibility: 'raw_acp', payload: { source: 'bus_say', editOf: 'ev-say-final-edit', phase: 'final_answer', text: 'Fix verified and live.' }, createdAt: t2Start + 1500,
    },
    {
      seq: 5, eventId: 'ev-filler', streamId: 'att-coexist-2', taskId: 'tsk_coexist', attemptId: 'att-coexist-2',
      projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch',
      visibility: 'raw_acp', payload: { text: 'Done closing turn.' }, createdAt: t2Start + 2000,
    },
  ]);
  qc.setQueryData(['attempt-raw', 'att-coexist-3'], [
    {
      seq: 6, eventId: 'ev-upfront-3', streamId: 'att-coexist-3', taskId: 'tsk_coexist', attemptId: 'att-coexist-3',
      projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch',
      visibility: 'raw_acp', payload: { source: 'bus_say', text: 'Benchmarking both paths now.' }, createdAt: t3Start + 1000,
    },
    {
      seq: 7, eventId: 'ev-tc-3', streamId: 'att-coexist-3', taskId: 'tsk_coexist', attemptId: 'att-coexist-3',
      projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.tool_call',
      visibility: 'raw_acp', payload: { toolCallId: 'tc_3', name: 'shell', title: 'go test -bench .', status: 'completed' }, createdAt: t3Start + 2000,
    },
    {
      seq: 8, eventId: 'ev-native-detail-3', streamId: 'att-coexist-3', taskId: 'tsk_coexist', attemptId: 'att-coexist-3',
      projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch',
      visibility: 'raw_acp', payload: { text: '## Benchmark Table\n\nStreamed native Detail result.' }, createdAt: t3Start + 3000,
    },
  ]);
  qc.setQueryData(['attempt-raw', 'att-coexist-4'], [
    {
      seq: 9, eventId: 'ev-upfront-4', streamId: 'att-coexist-4', taskId: 'tsk_coexist', attemptId: 'att-coexist-4',
      projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch',
      visibility: 'raw_acp', payload: { source: 'bus_say', text: 'Collecting live trace...' }, createdAt: t4Start + 1000,
    },
    {
      seq: 10, eventId: 'ev-tc-4', streamId: 'att-coexist-4', taskId: 'tsk_coexist', attemptId: 'att-coexist-4',
      projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.tool_call',
      visibility: 'raw_acp', payload: { toolCallId: 'tc_4', name: 'read', title: 'trace.log', status: 'completed' }, createdAt: t4Start + 2000,
    },
    {
      seq: 11, eventId: 'ev-live-detail-4', streamId: 'att-coexist-4', taskId: 'tsk_coexist', attemptId: 'att-coexist-4',
      projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch',
      visibility: 'raw_acp', payload: { text: '## Live Streaming Detail\n\nChunk 1 visible immediately.' }, createdAt: t4Start + 3000,
    },
  ]);

  await render(h(SessionConversation, { taskId: 'tsk_coexist', tl, boot, displayOnly: true }));

  // Turn 1: bus_say with body + detail + trailing Done. renders Say bubble + attached TurnDetailBlock and folds Done.
  const turn1 = get('#turn-att-coexist-1');
  expect(all('.say-msg.bus-reply-seg .say-msg-body', turn1)).toHaveLength(1);
  expect(get('.say-msg.bus-reply-seg .say-msg-body', turn1)?.textContent).toContain('Found the slow query');
  expect(all('.turn-detail-card.is-attached[data-detail-surface="true"]', turn1)).toHaveLength(1);
  expect(get('.turn-detail-card.is-attached[data-detail-surface="true"]', turn1)?.textContent).toContain('Latency Report');
  expect(get('.proc-details', turn1)).toBeTruthy();
  expect(turn1.textContent).not.toContain('Done.');

  // Turn 2: bus_say + editOf WITH end=true (phase='final_answer') renders ONLY revised Say bubble and folds trailing epilogue.
  const turn2 = get('#turn-att-coexist-2');
  expect(all('.say-msg.bus-reply-seg .say-msg-body', turn2)).toHaveLength(1);
  expect(get('.say-msg.bus-reply-seg .say-msg-body', turn2)?.textContent).toContain('Fix verified and live.');
  expect(all('.turn-response-card', turn2)).toHaveLength(0);
  expect(get('.proc-details', turn2)).toBeTruthy();
  expect(turn2.textContent).not.toContain('Done closing turn.');

  // Turn 3: upfront non-final bus_say + work + concluding native Detail renders BOTH .say-msg and final .turn-detail-card.
  const turn3 = get('#turn-att-coexist-3');
  expect(all('.say-msg.bus-reply-seg .say-msg-body', turn3)).toHaveLength(1);
  expect(get('.say-msg.bus-reply-seg .say-msg-body', turn3)?.textContent).toContain('Benchmarking both paths now.');
  expect(all('.turn-detail-card.turn-answer[data-detail-surface="true"]', turn3)).toHaveLength(1);
  expect(get('.turn-detail-card.turn-answer[data-detail-surface="true"]', turn3)?.textContent).toContain('Streamed native Detail result.');

  // Turn 4 (live): upfront non-final bus_say + work + streaming native Detail renders BOTH .say-msg and live .turn-detail-card.turn-draft.
  const turn4 = get('#turn-att-coexist-4');
  expect(all('.say-msg.bus-reply-seg .say-msg-body', turn4)).toHaveLength(1);
  expect(get('.say-msg.bus-reply-seg .say-msg-body', turn4)?.textContent).toContain('Collecting live trace...');
  expect(all('.turn-detail-card.turn-draft[data-detail-surface="true"]', turn4)).toHaveLength(1);
  expect(get('.turn-detail-card.turn-draft[data-detail-surface="true"]', turn4)?.textContent).toContain('Chunk 1 visible immediately.');

  // Edge case A: Non-human timeline boundary events (queue.updated consumedInTurn / bus attempt.input_injected /
  // empty acp.thought_batch) must split prose (never concatenating `draft## Result`) and clear pre-boundary draft when Say exists.
  const mkRaw = (seq, kind, payload, attemptId = 'att-b') => ({
    seq, eventId: `e${seq}`, streamId: attemptId, taskId: 'tsk_b', attemptId, projectId: 'orbit',
    actorKind: 'agent', actorId: 'agy', kind, visibility: 'raw_acp', payload, createdAt: seq * 1000,
  });
  for (const boundaryEv of [
    { ...mkRaw(3, 'queue.updated', { consumedInTurn: true, inputId: 'sys-q1' }), visibility: 'timeline' },
    { ...mkRaw(3, 'attempt.input_injected', { source: 'bus', busMsgId: 'msg-1' }), visibility: 'audit' },
    mkRaw(3, 'acp.thought_batch', { text: '' }),
  ]) {
    const rawPre = [
      mkRaw(1, 'acp.message_batch', { source: 'bus_say', text: 'Checking...' }),
      mkRaw(2, 'acp.message_batch', { text: 'draft' }),
    ];
    const tlBoundary = boundaryEv.visibility === 'raw_acp' ? [] : [boundaryEv];
    const rawWithBoundary = boundaryEv.visibility === 'raw_acp' ? [...rawPre, boundaryEv] : rawPre;

    // Before post-boundary prose arrives: cleared draft is folded in BOTH live=true and live=false; Say wins on completion.
    const segsBefore = buildSegments(mergeTurnSegmentEvents(rawWithBoundary, tlBoundary, 'att-b'));
    expect(selectTurnReply(segsBefore, false)).toBe(segsBefore[0]);
    for (const live of [true, false]) {
      const vis = projectTurnMessages(segsBefore, selectTurnReply(segsBefore, live), live, { isPA: false });
      expect(vis.map((s) => s.kind)).toEqual(['busReply', 'work']);
    }

    // After post-boundary prose arrives: never concatenated with `draft`, streams live from chunk 1, and matches e4 anchor cleanly.
    const segsAfter = buildSegments(
      mergeTurnSegmentEvents([...rawWithBoundary, mkRaw(4, 'acp.message_batch', { text: '## Result' })], tlBoundary, 'att-b'),
    );
    expect(segsAfter.map((s) => s.kind)).toEqual(['busReply', 'msg', 'msg']);
    expect(segsAfter[2].kind === 'msg' && segsAfter[2].text).toBe('## Result');
    expect(selectTurnReply(segsAfter, false, 'e4')).toBe(segsAfter[2]);
    for (const live of [true, false]) {
      const vis = projectTurnMessages(segsAfter, selectTurnReply(segsAfter, live), live, { isPA: false });
      expect(vis.map((s) => s.kind)).toEqual(['busReply', 'work', 'msg']);
    }
  }

  // Edge case B: In-epoch non-final edit_of hides cleared pre-edit draft immediately while live=true
  // (matching live=false), while a subsequent post-edit msg streams live from chunk 1.
  const editClearedLive = buildSegments([
    mkRaw(1, 'acp.message_batch', { source: 'bus_say', text: 'Checking...' }),
    mkRaw(2, 'acp.message_batch', { text: 'stale draft' }),
    mkRaw(3, 'acp.message_batch', { source: 'bus_say', editOf: 'e1', text: 'Updated check' }),
  ]);
  for (const live of [true, false]) {
    const vis = projectTurnMessages(editClearedLive, selectTurnReply(editClearedLive, live), live, { isPA: false });
    expect(vis.map((s) => s.kind)).toEqual(['busReply', 'work']);
  }
  const editThenPostDetail = buildSegments([
    mkRaw(1, 'acp.message_batch', { source: 'bus_say', text: 'Checking...' }),
    mkRaw(2, 'acp.message_batch', { text: 'stale draft' }),
    mkRaw(3, 'acp.message_batch', { source: 'bus_say', editOf: 'e1', text: 'Updated check' }),
    mkRaw(4, 'acp.message_batch', { text: '## Fresh Detail' }),
  ]);
  for (const live of [true, false]) {
    const vis = projectTurnMessages(editThenPostDetail, selectTurnReply(editThenPostDetail, live), live, { isPA: false });
    expect(vis.map((s) => s.kind)).toEqual(['busReply', 'work', 'msg']);
    expect(vis[2].kind === 'msg' && vis[2].text).toBe('## Fresh Detail');
  }

  // Verify real computed Say bubble max-widths across mobile and desktop viewports.
  const measureWidthsAt = (width) => {
    const win = new HappyWindow({ width, height: 800 });
    try {
      const styleEl = win.document.createElement('style');
      styleEl.textContent = indexCss;
      win.document.head.appendChild(styleEl);
      win.document.body.innerHTML = `
        <div class="sess-body"><div class="say-msg"><div class="say-msg-body" id="b-main">Hi</div></div></div>
        <div class="sess-body in-drawer"><div class="say-msg"><div class="say-msg-body" id="b-drawer">Hi</div></div></div>
        <div class="arch-drop-menu" id="drop-default"></div>
        <div class="arch-drop-menu align-left" id="drop-left"></div>
      `;
      return {
        main: win.getComputedStyle(win.document.getElementById('b-main')).maxWidth,
        drawer: win.getComputedStyle(win.document.getElementById('b-drawer')).maxWidth,
        dropDefaultRight: win.getComputedStyle(win.document.getElementById('drop-default')).right,
        dropLeftLeft: win.getComputedStyle(win.document.getElementById('drop-left')).left,
        dropLeftRight: win.getComputedStyle(win.document.getElementById('drop-left')).right,
      };
    } finally {
      win.happyDOM.close();
    }
  };

  expect(measureWidthsAt(390)).toEqual({
    main: '92%', drawer: '92%', dropDefaultRight: '0px', dropLeftLeft: '0px', dropLeftRight: 'auto',
  });
  expect(measureWidthsAt(767)).toEqual({
    main: '92%', drawer: '92%', dropDefaultRight: '0px', dropLeftLeft: '0px', dropLeftRight: 'auto',
  });
  expect(measureWidthsAt(1024)).toEqual({
    main: '68%', drawer: '82%', dropDefaultRight: '0px', dropLeftLeft: '0px', dropLeftRight: 'auto',
  });
});

test('SettingsGeneralSection recognizes native desktop notification support even when window.Notification is unavailable', async () => {
  const prevNotif = globalThis.Notification;
  Object.defineProperty(globalThis, 'Notification', { value: undefined, configurable: true, writable: true });
  vi.spyOn(api, 'getDesktopNotificationSupport').mockResolvedValue({ supported: true });
  try {
    await render(h(SettingsGeneralSection, {
      workspaceName: 'Orbit Lab',
      discoveryId: 'disc-123',
      inDesktop: true,
      hasCurrentClient: false,
      onRefreshAll: vi.fn(),
      onCopyValue: vi.fn(),
    }));
    await tick(20);
    expect(host.textContent).toContain('启用系统通知');
    expect(host.textContent).toContain('已开启');
    expect(host.textContent).not.toContain('当前环境不支持系统通知');
  } finally {
    Object.defineProperty(globalThis, 'Notification', { value: prevNotif, configurable: true, writable: true });
  }
});

test('sessionMark and childSessionMark suppress zombie approval icons on terminated tasks while preserving task_blocked and active approvals', () => {
  const staleApprovalInbox = [{
    inboxId: 'inb:apr:zombie',
    projectId: 'orbit',
    taskId: 'tsk_done',
    category: 'approval_pending',
    refId: 'zombie',
    title: 'Stale approval',
    summary: 'Stale',
    priority: 1,
    state: 'open',
    createdAt: 1000,
    updatedAt: 1000,
  }];
  const blockedInbox = [{
    inboxId: 'inb:blk:att_1',
    projectId: 'orbit',
    taskId: 'tsk_done',
    category: 'task_blocked',
    refId: 'att_1',
    title: 'Needs verification',
    summary: 'Check site',
    priority: 1,
    state: 'open',
    createdAt: 1000,
    updatedAt: 1000,
  }];

  // Finished child/session with stale openApprovalCount or approval_pending NEVER renders 'needs-you'.
  expect(childSessionMark({ taskId: 'c1', state: 'done', openApprovalCount: 1 }, staleApprovalInbox)).toBeNull();
  expect(childSessionMark({ taskId: 'c2', state: 'in_review', openApprovalCount: 2, readyVersion: 1, seenReadyVersion: 1 }, staleApprovalInbox)).toBeNull();
  expect(sessionMark({ taskId: 't1', state: 'done', activeAttemptState: null }, staleApprovalInbox)).toBeNull();
  expect(sessionMark({ taskId: 't2', state: 'in_review', activeAttemptState: 'succeeded', readyVersion: 1, seenReadyVersion: 1 }, staleApprovalInbox)).toBeNull();

  // Active waiting/running tasks and task_blocked / needs_verification continue rendering 'needs-you'.
  expect(childSessionMark({ taskId: 'c3', state: 'waiting_approval', openApprovalCount: 1 }, staleApprovalInbox)).toBe('needs-you');
  expect(childSessionMark({ taskId: 'c4', state: 'running', openApprovalCount: 1 })).toBe('needs-you');
  expect(childSessionMark({ taskId: 'c5', state: 'in_review', openApprovalCount: 0 }, blockedInbox)).toBe('needs-you');
  expect(sessionMark({ taskId: 't3', state: 'in_review', activeAttemptState: 'needs_verification' })).toBe('needs-you');
  expect(sessionMark({ taskId: 't4', state: 'in_review', activeAttemptState: null }, blockedInbox)).toBe('needs-you');
});

test('Sidebar hides stale action_required unread dots on finished tasks and collapsed parents while preserving real unread replies', async () => {
  const parentTask = {
    taskId: 'p-stale-act', projectId: 'orbit', title: 'Stale Action Parent', goal: 'Parent',
    requiredCapability: 'code', preferredAdapter: 'agy', state: 'done', openAnnotationCount: 0,
    deliveryCount: 0, queuedInputCount: 0, workerCount: 0, childCount: 2, version: 1, readyVersion: 0,
    createdBy: 'human', createdAt: 1000, updatedAt: 2000,
  };
  const finishedStaleChild = {
    taskId: 'c-stale-act', projectId: 'orbit', parentTaskId: 'p-stale-act', title: 'Finished Stale Action Child',
    goal: 'Child', requiredCapability: 'code', preferredAdapter: 'agy', state: 'in_review',
    openAnnotationCount: 0, deliveryCount: 0, queuedInputCount: 0, workerCount: 0, version: 2,
    readyVersion: 1, seenReadyVersion: 1, humanSubscribed: true, humanUnread: true,
    humanNotifySeq: 20, humanNotifyKind: 'action_required', humanNotifySummary: '等待审批: run_command',
    createdBy: 'human', createdAt: 1100, updatedAt: 2100,
  };
  const finishedReplyChild = {
    taskId: 'c-real-reply', projectId: 'orbit', parentTaskId: 'p-stale-act', title: 'Finished Reply Child',
    goal: 'Child 2', requiredCapability: 'code', preferredAdapter: 'agy', state: 'done',
    openAnnotationCount: 0, deliveryCount: 0, queuedInputCount: 0, workerCount: 0, version: 2,
    readyVersion: 1, seenReadyVersion: 1, humanSubscribed: true, humanUnread: true,
    humanNotifySeq: 25, humanNotifyKind: 'reply', humanNotifySummary: 'Build summary ready',
    createdBy: 'human', createdAt: 1200, updatedAt: 2200,
  };

  const staleBoot = { ...boot, activeTasks: [parentTask, finishedStaleChild], openInboxItems: [] };
  vi.spyOn(api, 'listProjectTasks').mockResolvedValue([parentTask, finishedStaleChild]);
  vi.spyOn(api, 'listChildren').mockResolvedValue({
    children: [{ ...finishedStaleChild, openApprovalCount: 0, attemptCount: 1 }],
  });
  qc.clear();
  qc.setQueryData(['bootstrap'], staleBoot);

  await render(h(Sidebar, { boot: staleBoot, route: { name: 'home' } }));
  await tick(20);

  // Collapsed parent MUST NOT bleed through stale action_required from finished child.
  const collapsedParent = all('.th').find((b) => b.textContent.includes('Stale Action Parent'));
  expect(collapsedParent).toBeTruthy();
  expect(get('[data-human-unread="action_required"]', collapsedParent)).toBeNull();
  expect(collapsedParent.title).not.toContain('需要操作');

  // Expanding parent also shows zero action_required unread dot on the finished child.
  await click(get('.th-caret-btn', collapsedParent.closest('.th-wrap')));
  const expandedChild = all('.th-child').find((b) => b.textContent.includes('Finished Stale Action Child'));
  expect(expandedChild).toBeTruthy();
  expect(get('[data-human-unread="action_required"]', expandedChild)).toBeNull();
  expect(expandedChild.title).not.toContain('需要操作');

  // Genuine unread reply on a finished child still displays normally.
  const replyBoot = { ...boot, activeTasks: [parentTask, finishedStaleChild, finishedReplyChild], openInboxItems: [] };
  vi.spyOn(api, 'listProjectTasks').mockResolvedValue([parentTask, finishedStaleChild, finishedReplyChild]);
  vi.spyOn(api, 'listChildren').mockResolvedValue({
    children: [
      { ...finishedStaleChild, openApprovalCount: 0, attemptCount: 1 },
      { ...finishedReplyChild, openApprovalCount: 0, attemptCount: 1 },
    ],
  });
  qc.clear();
  qc.setQueryData(['bootstrap'], replyBoot);
  await render(h(Sidebar, { boot: replyBoot, route: { name: 'home' } }));
  await tick(20);
  const replyChildRow = all('.th-child').find((b) => b.textContent.includes('Finished Reply Child'));
  expect(replyChildRow).toBeTruthy();
  expect(get('[data-human-unread="reply"]', replyChildRow)).toBeTruthy();
});
