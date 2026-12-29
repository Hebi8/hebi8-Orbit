// @vitest-environment happy-dom
import { createElement as h, act } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, expect, test, vi } from 'vitest';
import { api } from '../src/lib/api';
import { htmlSurfaceStore } from '../src/lib/htmlSurface';
import { voiceCallController } from '../src/lib/voiceCall';
import { QueueBubbles } from '../src/session/QueueBubbles';
import { SessionConversation } from '../src/session/SessionConversation';
import { SessionPage } from '../src/session/SessionPage';
import { buildVoiceTimelinePlan, isVoiceC2CTurn } from '../src/session/voiceChatGrouping';
import { useWorkbenchStore } from '../src/store/useWorkbenchStore';
import { makeChild, makeTask } from './support/sessionFixtures.ts';
import { streamAttempt, streamMessage, streamTimeline } from './support/attemptStream.mjs';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

function makeBoot(overrides = {}) {
  return {
    projects: [
      {
        projectId: 'orbit',
        displayName: 'hebi8-orbit',
        repoIdentity: 'github.com/example/orbit',
        defaultBranch: 'master',
        mirrorBarePath: '',
        defaultCapability: 'primary-dev',
        defaultAdapter: 'agy',
        ideScheme: 'cursor',
        anchors: { 'primary-dev': { machine: 'hub-node', path: '/home/orbit/repo' } },
        activeTaskCount: 1,
        blockedTaskCount: 0,
        archived: false,
        updatedAt: 1000,
      },
    ],
    machines: [
      {
        machineId: 'hub-node',
        displayName: 'hub-node',
        transportMode: 'local_ws',
        status: 'online',
        capabilities: ['primary-dev'],
        adapters: ['agy'],
        agents: [{ adapter: 'agy', state: 'ready', enabled: true, defaultModel: 'gemini-test' }],
        resources: {},
        updatedAt: 1000,
      },
    ],
    openInboxItems: [],
    activeTasks: [],
    paThreads: [],
    paState: { paId: 'default', lastReadEventSeq: 0, focusPointers: [], updatedAt: 1000 },
    setup: { currentMachineId: 'hub-node', activeDutyMachineId: 'hub-node' },
    snapshotSeq: 100,
    ...overrides,
  };
}

function makeVoicePending(inputId, body, extra = {}) {
  return {
    inputId,
    taskId: extra.taskId ?? 'tsk_voice',
    projectId: extra.projectId ?? 'orbit',
    kind: 'followup',
    source: 'human',
    body,
    payload: { mode: 'inject', voiceMode: true, ...(extra.payload ?? {}) },
    position: extra.position ?? 1,
    state: 'queued',
    createdAt: extra.createdAt ?? 1700000010000,
    updatedAt: extra.updatedAt ?? 1700000010000,
  };
}

function dispatchPointer(el, type, init = {}) {
  const Ctor = typeof PointerEvent === 'function' ? PointerEvent : MouseEvent;
  const ev = new Ctor(type, {
    bubbles: true,
    cancelable: true,
    button: 0,
    clientX: 100,
    clientY: 100,
    ...init,
  });
  if ('pointerId' in init && ev.pointerId !== init.pointerId) {
    Object.defineProperty(ev, 'pointerId', { value: init.pointerId });
  }
  el.dispatchEvent(ev);
}

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
  voiceCallController.resetForTests();
  htmlSurfaceStore.resetForTests?.();
  useWorkbenchStore.setState({ toast: null, previewPhase: null, rightCardOpen: false, mobileDockOpen: false });
});

test('coalesces multi-clause in-turn and trailing pending voice inputs with \\n into one solid bubble and upgrades ✓ to ✓✓ when consumed', async () => {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const host = document.createElement('div');
  document.body.appendChild(host);
  const root = createRoot(host);
  const boot = makeBoot();
  const task = makeTask({
    taskId: 'tsk_voice',
    projectId: 'orbit',
    title: 'Voice C2C Session',
    state: 'running',
    activeAttemptId: 'att_v1',
  });

  const liveAttempt = streamAttempt({
    attemptId: 'att_v1',
    taskId: 'tsk_voice',
    projectId: 'orbit',
    attemptNo: 1,
    triggerKind: 'followup',
    voiceMode: true,
    promptText: '帮我查一下今天的日志',
    state: 'running',
    dispatchedAt: 1700000000500,
    startedAt: 1700000000000,
  });

  const rawEvents = [
    {
      seq: 2, eventId: 'ev_th_1', streamId: 'att_v1', taskId: 'tsk_voice', attemptId: 'att_v1', projectId: 'orbit',
      actorKind: 'agent', actorId: 'agy', kind: 'acp.thought_batch', visibility: 'raw_acp',
      payload: { text: '正在检查系统日志' }, createdAt: 1700000001000,
    },
    {
      seq: 5, eventId: 'ev_tc_1', streamId: 'att_v1', taskId: 'tsk_voice', attemptId: 'att_v1', projectId: 'orbit',
      actorKind: 'agent', actorId: 'agy', kind: 'acp.tool_call', visibility: 'raw_acp',
      payload: { toolCallId: 'tc_1', name: 'shell', title: 'tail -n 50 server.log', status: 'in_progress' },
      createdAt: 1700000004000,
    },
  ];

  const pendingTl = streamTimeline({
    snapshotSeq: 20,
    task,
    attempts: [liveAttempt],
    inTurnInputs: [
      { inputId: 'inp_v2', attemptId: 'att_v1', seq: 3, createdAt: 1700000002000, body: '特别是部署报错那一段', voiceMode: true },
    ],
    pendingInputs: [
      makeVoicePending('inp_v3', '顺便看一下内存曲线', { position: 1, createdAt: 1700000006000 }),
      makeVoicePending('inp_v4', '还有磁盘空间', { position: 2, createdAt: 1700000007000 }),
    ],
    recentAttemptRaw: { att_v1: rawEvents },
    attemptRawComplete: { att_v1: false },
  });
  qc.setQueryData(['attempt-raw', 'att_v1'], rawEvents);
  vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (aid) => ({
    events: aid === 'att_v1' ? rawEvents : [],
    nextCursor: 10,
    hasMore: false,
  }));

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client: qc }, h(SessionConversation, { taskId: 'tsk_voice', tl: pendingTl, boot, displayOnly: true })));
    });

    // All 4 consecutive human voice clauses coalesce into ONE solid .ub bubble with \n.
    const userBubbles = host.querySelectorAll('.it.u');
    expect(userBubbles).toHaveLength(1);
    expect(userBubbles[0].classList.contains('u-injected')).toBe(false);
    expect(userBubbles[0].querySelector('.ub')?.textContent).toBe(
      '帮我查一下今天的日志\n特别是部署报错那一段\n顺便看一下内存曲线\n还有磁盘空间',
    );
    // Zero duplicate QueueBubbles and zero "待并入…" / "已并入" labels.
    expect(host.querySelectorAll('.qb')).toHaveLength(0);
    expect(host.textContent).not.toContain('待并入');
    expect(host.textContent).not.toContain('已并入');

    // Trailing unconsumed pending inputs keep single check ✓ (data-read-receipt="sent").
    const sentTick = userBubbles[0].querySelector('.voice-read-tick');
    expect(sentTick?.classList.contains('is-sent')).toBe(true);
    expect(sentTick?.getAttribute('data-read-receipt')).toBe('sent');
    expect(sentTick?.getAttribute('aria-label')).toBe('已发送，等待模型读取');
    expect(userBubbles[0].querySelector('.umeta.is-voice-meta')).not.toBeNull();
    expect(userBubbles[0].querySelector('.umeta.hover-meta')).toBeNull();

    // Once all clauses are consumed into inTurnInputs, the same single bubble upgrades to ✓✓ (read).
    const consumedTl = streamTimeline({
      snapshotSeq: 30,
      task,
      attempts: [liveAttempt],
      inTurnInputs: [
        { inputId: 'inp_v2', attemptId: 'att_v1', seq: 3, createdAt: 1700000002000, body: '特别是部署报错那一段', voiceMode: true },
        { inputId: 'inp_v3', attemptId: 'att_v1', seq: 6, createdAt: 1700000006000, body: '顺便看一下内存曲线', voiceMode: true },
        { inputId: 'inp_v4', attemptId: 'att_v1', seq: 7, createdAt: 1700000007000, body: '还有磁盘空间', voiceMode: true },
      ],
      pendingInputs: [],
      recentAttemptRaw: { att_v1: rawEvents },
      attemptRawComplete: { att_v1: false },
    });

    await act(async () => {
      root.render(h(QueryClientProvider, { client: qc }, h(SessionConversation, { taskId: 'tsk_voice', tl: consumedTl, boot, displayOnly: true })));
    });

    const upgradedBubbles = host.querySelectorAll('.it.u');
    expect(upgradedBubbles).toHaveLength(1);
    expect(upgradedBubbles[0].querySelector('.ub')?.textContent).toBe(
      '帮我查一下今天的日志\n特别是部署报错那一段\n顺便看一下内存曲线\n还有磁盘空间',
    );
    const readTick = upgradedBubbles[0].querySelector('.voice-read-tick');
    expect(readTick?.classList.contains('is-read')).toBe(true);
    expect(readTick?.getAttribute('data-read-receipt')).toBe('read');
    expect(readTick?.getAttribute('aria-label')).toBe('模型已读');
    expect(host.querySelector('[data-read-receipt="sent"]')).toBeNull();

    // Undispatched queued voice attempt renders single check ✓ until Runner starts it.
    const queuedTl = streamTimeline({
      snapshotSeq: 35,
      task: { ...task, activeAttemptId: 'att_q1' },
      attempts: [
        streamAttempt({
          attemptId: 'att_q1', taskId: 'tsk_voice', projectId: 'orbit', attemptNo: 1,
          triggerKind: 'followup', voiceMode: true, promptText: '先排个队', state: 'queued', startedAt: 1700000020000,
        }),
      ],
      recentAttemptRaw: { att_q1: [] },
      attemptRawComplete: { att_q1: false },
    });
    qc.setQueryData(['attempt-raw', 'att_q1'], []);
    await act(async () => {
      root.render(h(QueryClientProvider, { client: qc }, h(SessionConversation, { taskId: 'tsk_voice', tl: queuedTl, boot, displayOnly: true })));
    });
    expect(host.querySelector('.it.u [data-read-receipt="sent"]')).not.toBeNull();
  } finally {
    await act(async () => root.unmount());
    qc.clear();
    host.remove();
  }
});

test('post-reply voice clauses start a second solid bubble below assistant Say and QueueBubbles coalesces post-reply pending voice items cleanly', async () => {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const host = document.createElement('div');
  document.body.appendChild(host);
  const root = createRoot(host);
  const boot = makeBoot();
  const task = makeTask({
    taskId: 'tsk_voice_2',
    projectId: 'orbit',
    title: 'Post-reply Voice',
    state: 'running',
    activeAttemptId: 'att_v2',
  });
  const liveAttempt = streamAttempt({
    attemptId: 'att_v2',
    taskId: 'tsk_voice_2',
    projectId: 'orbit',
    attemptNo: 1,
    triggerKind: 'followup',
    voiceMode: true,
    promptText: '第一轮问题',
    state: 'running',
    dispatchedAt: 1700000000500,
    startedAt: 1700000000000,
  });

  // Case A: assistant replied, then user spoke 2 in-turn clauses + 1 pending voice clause.
  const rawWithReply = [
    streamMessage({
      seq: 10, eventId: 'ev_say_1', taskId: 'tsk_voice_2', attemptId: 'att_v2', projectId: 'orbit',
      payload: { source: 'bus_say', text: '已经查完第一部分，一切正常。' }, createdAt: 1700000003000,
    }),
    {
      seq: 14, eventId: 'ev_th_2', streamId: 'att_v2', taskId: 'tsk_voice_2', attemptId: 'att_v2', projectId: 'orbit',
      actorKind: 'agent', actorId: 'agy', kind: 'acp.thought_batch', visibility: 'raw_acp',
      payload: { text: '准备重启并清理缓存' }, createdAt: 1700000005000,
    },
  ];
  const tlPostReplyInTurn = streamTimeline({
    snapshotSeq: 40,
    task,
    attempts: [liveAttempt],
    inTurnInputs: [
      { inputId: 'inp_p1', attemptId: 'att_v2', seq: 12, createdAt: 1700000004000, body: '那帮我重启一下', voiceMode: true },
      { inputId: 'inp_p2', attemptId: 'att_v2', seq: 16, createdAt: 1700000006000, body: '重启完告诉我', voiceMode: true },
    ],
    pendingInputs: [
      makeVoicePending('inp_p3', '顺便清一下缓存', { taskId: 'tsk_voice_2', position: 1, createdAt: 1700000007000 }),
    ],
    recentAttemptRaw: { att_v2: rawWithReply },
    attemptRawComplete: { att_v2: false },
  });
  qc.setQueryData(['attempt-raw', 'att_v2'], rawWithReply);
  vi.spyOn(api, 'getAttemptRaw').mockResolvedValue({ events: rawWithReply, nextCursor: 20, hasMore: false });

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client: qc }, h(SessionConversation, { taskId: 'tsk_voice_2', tl: tlPostReplyInTurn, boot, displayOnly: true })));
    });

    const bubbles = [...host.querySelectorAll('.it.u')];
    expect(bubbles).toHaveLength(2);
    expect(bubbles[0].querySelector('.ub')?.textContent).toBe('第一轮问题');
    expect(bubbles[0].querySelector('[data-read-receipt="read"]')).not.toBeNull();
    // Never merged across assistant Say bubble.
    const sayEl = host.querySelector('.bus-reply-seg');
    expect(sayEl?.textContent).toContain('已经查完第一部分，一切正常。');
    expect(bubbles[0].compareDocumentPosition(sayEl) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(sayEl.compareDocumentPosition(bubbles[1]) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();

    expect(bubbles[1].classList.contains('u-injected')).toBe(false);
    expect(bubbles[1].querySelector('.ub')?.textContent).toBe('那帮我重启一下\n重启完告诉我\n顺便清一下缓存');
    expect(bubbles[1].querySelector('[data-read-receipt="sent"]')).not.toBeNull();
    expect(host.querySelectorAll('.qb')).toHaveLength(0);

    // Case B: assistant replied, and user's next two voice clauses are STILL pending (no post-reply inTurnInput yet).
    const tlPostReplyQueued = streamTimeline({
      snapshotSeq: 45,
      task,
      attempts: [liveAttempt],
      inTurnInputs: [],
      pendingInputs: [
        makeVoicePending('inp_q1', '接下来看一下测试', { taskId: 'tsk_voice_2', position: 1, createdAt: 1700000008000 }),
        makeVoicePending('inp_q2', '重点看集成测试', { taskId: 'tsk_voice_2', position: 2, createdAt: 1700000009000 }),
      ],
      recentAttemptRaw: { att_v2: rawWithReply },
      attemptRawComplete: { att_v2: false },
    });

    await act(async () => {
      root.render(h(QueryClientProvider, { client: qc }, h(SessionConversation, { taskId: 'tsk_voice_2', tl: tlPostReplyQueued, boot, displayOnly: true })));
    });

    // Bubble 1 keeps only pre-reply text; post-reply pending voice items render in QueueBubbles as ONE solid bubble with ✓.
    expect(host.querySelectorAll('.it.u')).toHaveLength(1);
    expect(host.querySelector('.it.u .ub')?.textContent).toBe('第一轮问题');
    const qbs = host.querySelectorAll('.qb');
    expect(qbs).toHaveLength(1);
    expect(qbs[0].classList.contains('is-voice-qb')).toBe(true);
    const solidBub = qbs[0].querySelector('.bub.is-voice-solid');
    expect(solidBub?.textContent).toBe('接下来看一下测试\n重点看集成测试');
    expect(qbs[0].querySelector('[data-read-receipt="sent"]')).not.toBeNull();
    expect(qbs[0].textContent).not.toContain('待并入');
    expect(qbs[0].textContent).not.toContain('下一轮发出');

    // Interactive QueueBubbles hover actions (edit & group delete) stay accessible on coalesced voice items,
    // while non-voice pending inputs preserve standard dashed queue wording.
    const deleteSpy = vi.spyOn(api, 'deleteQueueInput').mockResolvedValue({});
    const onEdit = vi.fn();
    await act(async () => {
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(QueueBubbles, {
            taskId: 'tsk_voice_2',
            items: [
              makeVoicePending('inp_q1', '语音一', { taskId: 'tsk_voice_2', position: 1 }),
              makeVoicePending('inp_q2', '语音二', { taskId: 'tsk_voice_2', position: 2 }),
              {
                inputId: 'inp_txt', taskId: 'tsk_voice_2', projectId: 'orbit', kind: 'followup', source: 'human',
                body: '普通打字排队', payload: { mode: 'queue' }, position: 3, state: 'queued', createdAt: 1700000011000, updatedAt: 1700000011000,
              },
            ],
            busy: true,
            editingId: null,
            onEdit,
          }),
        ),
      );
    });

    const mixedQbs = host.querySelectorAll('.qb');
    expect(mixedQbs).toHaveLength(2);
    expect(mixedQbs[0].querySelector('.bub.is-voice-solid')?.textContent).toBe('语音一\n语音二');
    expect(mixedQbs[0].querySelector('.qa.interrupt-now')).not.toBeNull();
    expect(mixedQbs[1].querySelector('.bub.is-voice-solid')).toBeNull();
    expect(mixedQbs[1].textContent).toContain('下一轮发出');

    await act(async () => mixedQbs[0].querySelector('button[title="编辑"]').click());
    expect(onEdit).toHaveBeenCalledWith(expect.objectContaining({ inputId: 'inp_q2' }));

    await act(async () => mixedQbs[0].querySelector('button[title="撤回"]').click());
    expect(deleteSpy).toHaveBeenCalledWith('tsk_voice_2', 'inp_q1');
    expect(deleteSpy).toHaveBeenCalledWith('tsk_voice_2', 'inp_q2');
  } finally {
    await act(async () => root.unmount());
    qc.clear();
    host.remove();
  }
});

test('hides inline ProcessGroup on voice turns and active voice calls while preserving it on typed engineering turns after hangup', async () => {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const host = document.createElement('div');
  document.body.appendChild(host);
  const root = createRoot(host);
  const boot = makeBoot();
  const task = makeTask({
    taskId: 'tsk_mix',
    projectId: 'orbit',
    title: 'Mixed Voice & Typed Session',
    state: 'running',
    activeAttemptId: 'att_typed_2',
  });

  const voiceTurn = streamAttempt({
    attemptId: 'att_voice_1', taskId: 'tsk_mix', projectId: 'orbit', attemptNo: 1,
    triggerKind: 'followup', voiceMode: true, promptText: '语音问一下进展',
    state: 'succeeded', startedAt: 1000, finishedAt: 2000,
  });
  const typedTurn = streamAttempt({
    attemptId: 'att_typed_2', taskId: 'tsk_mix', projectId: 'orbit', attemptNo: 2,
    triggerKind: 'followup', voiceMode: false, promptText: '帮我修改配置并跑测试',
    state: 'running', dispatchedAt: 2600, startedAt: 2500,
  });

  const voiceRaw = [
    { seq: 1, eventId: 'ev_v_th', streamId: 'att_voice_1', taskId: 'tsk_mix', attemptId: 'att_voice_1', projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.thought_batch', visibility: 'raw_acp', payload: { text: '先检查分支状态' }, createdAt: 1100 },
    { seq: 2, eventId: 'ev_v_tc', streamId: 'att_voice_1', taskId: 'tsk_mix', attemptId: 'att_voice_1', projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.tool_call', visibility: 'raw_acp', payload: { toolCallId: 'tc_v1', name: 'shell', title: 'git status', status: 'completed' }, createdAt: 1200 },
    streamMessage({ seq: 3, eventId: 'ev_v_say', taskId: 'tsk_mix', attemptId: 'att_voice_1', projectId: 'orbit', payload: { source: 'bus_say', phase: 'final_answer', text: '一切正常。', detail: '详细检查表：全部通过。' }, createdAt: 1500 }),
  ];
  const typedRaw = [
    { seq: 11, eventId: 'ev_t_tc', streamId: 'att_typed_2', taskId: 'tsk_mix', attemptId: 'att_typed_2', projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.tool_call', visibility: 'raw_acp', payload: { toolCallId: 'tc_t1', name: 'read', title: 'config.yaml', status: 'completed' }, createdAt: 2700 },
  ];

  const child = makeChild({
    taskId: 'tsk_child_1', parentTaskId: 'tsk_mix', delegatedByAttemptId: 'att_voice_1',
    projectId: 'orbit', projectName: 'hebi8-orbit', title: '子会话核查', state: 'running', createdAt: 1300,
  });

  const tl = streamTimeline({
    snapshotSeq: 50,
    task,
    children: [child],
    attempts: [voiceTurn, typedTurn],
    recentAttemptRaw: { att_voice_1: voiceRaw, att_typed_2: typedRaw },
    attemptRawComplete: { att_voice_1: true, att_typed_2: false },
  });
  qc.setQueryData(['attempt-raw', 'att_voice_1'], voiceRaw);
  qc.setQueryData(['attempt-raw', 'att_typed_2'], typedRaw);
  vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (aid) => ({
    events: aid === 'att_voice_1' ? voiceRaw : aid === 'att_typed_2' ? typedRaw : [],
    nextCursor: 20,
    hasMore: false,
  }));

  // Pure unit sanity check for isVoiceC2CTurn scope.
  expect(isVoiceC2CTurn(voiceTurn, [], { isPA: false, voiceCallActiveForTask: false })).toBe(true);
  expect(isVoiceC2CTurn(typedTurn, [], { isPA: false, voiceCallActiveForTask: false })).toBe(false);
  expect(isVoiceC2CTurn(typedTurn, [], { isPA: false, voiceCallActiveForTask: true })).toBe(true);
  expect(isVoiceC2CTurn(voiceTurn, [], { isPA: true, voiceCallActiveForTask: true })).toBe(false);

  voiceCallController.setTestHooks({
    previewMode: true,
    hasMicSupport: () => true,
    playEarcon: () => {},
  });
  const unreg = voiceCallController.registerTarget({
    scopeKey: 'call:tsk_mix',
    taskId: 'tsk_mix',
    isBusy: () => true,
    onSubmitUtterance: () => {},
  });

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client: qc }, h(SessionConversation, { taskId: 'tsk_mix', tl, boot, displayOnly: true, onInspectRun: vi.fn() })));
    });

    // Call inactive: Turn 1 (historical voice) hides ProcessGroup while keeping TurnDetailBlock & OutboundCommTrack;
    // Turn 2 (typed engineering) keeps standard ProcessGroup!
    const t1 = host.querySelector('#turn-att_voice_1');
    const t2 = host.querySelector('#turn-att_typed_2');
    expect(t1?.querySelector('.proc-summary')).toBeNull();
    expect(t1?.querySelector('[data-detail-surface="true"]')?.textContent).toContain('详细检查表：全部通过。');
    expect(t1?.querySelector('.comm-track.is-out')).not.toBeNull();
    expect(t1?.querySelector('button.pa-run-btn')?.textContent).toBe('查看推理');
    expect(t2?.querySelector('.proc-summary')).not.toBeNull();
    expect(t2?.querySelector('.say-msg.is-typing')).toBeNull();

    // Start active voice call on this task -> Turn 2 enters concise Voice C2C mode (no ProcessGroup, typing dots bubble shown).
    await act(async () => {
      await voiceCallController.start('call:tsk_mix', [], 50);
    });
    expect(host.querySelector('#turn-att_typed_2 .proc-summary')).toBeNull();
    expect(host.querySelector('#turn-att_typed_2 .it.running')).toBeNull();
    expect(host.querySelector('#turn-att_typed_2 .say-msg.is-typing .say-typing-dots')).not.toBeNull();

    // Hang up voice call -> Turn 1 stays clean, Turn 2 restores standard ProcessGroup.
    await act(async () => {
      voiceCallController.stop();
    });
    expect(host.querySelector('#turn-att_voice_1 .proc-summary')).toBeNull();
    expect(host.querySelector('#turn-att_typed_2 .proc-summary')).not.toBeNull();
  } finally {
    unreg();
    await act(async () => root.unmount());
    qc.clear();
    host.remove();
  }
});

test('SessionPage opens Hebi8RunInspector in right split pane via clicking 查看推理 and 420ms long-press on .say-msg-body with gesture guards', async () => {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const host = document.createElement('div');
  document.body.appendChild(host);
  const root = createRoot(host);

  const task = makeTask({
    taskId: 'tsk_insp',
    projectId: 'orbit',
    title: 'Voice Inspector Session',
    state: 'in_review',
  });
  const boot = makeBoot({ activeTasks: [task] });

  const att1 = streamAttempt({
    attemptId: 'att_insp_1', taskId: 'tsk_insp', projectId: 'orbit', attemptNo: 1,
    triggerKind: 'followup', voiceMode: true, promptText: '帮我看下这次改动',
    state: 'succeeded', startedAt: 1000, finishedAt: 3000,
  });
  const att2 = streamAttempt({
    attemptId: 'att_insp_2', taskId: 'tsk_insp', projectId: 'orbit', attemptNo: 2,
    triggerKind: 'followup', voiceMode: true, promptText: '再确认下普通文本回复',
    state: 'succeeded', startedAt: 4000, finishedAt: 5500,
  });

  const raw1 = [
    { seq: 1, eventId: 'ev_th_insp', streamId: 'att_insp_1', taskId: 'tsk_insp', attemptId: 'att_insp_1', projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.thought_batch', visibility: 'raw_acp', payload: { text: '分析改动范围并核对测试健康门禁' }, createdAt: 1200 },
    { seq: 2, eventId: 'ev_tc_insp', streamId: 'att_insp_1', taskId: 'tsk_insp', attemptId: 'att_insp_1', projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.tool_call', visibility: 'raw_acp', payload: { toolCallId: 'tc_i1', name: 'shell', title: 'git diff --stat', status: 'completed' }, createdAt: 1400 },
    streamMessage({ seq: 3, eventId: 'ev_say_insp', taskId: 'tsk_insp', attemptId: 'att_insp_1', projectId: 'orbit', payload: { source: 'bus_say', phase: 'final_answer', text: '改动很小，我已经核对完了。', spoken: '改动很小，核对完了。' }, createdAt: 2200 }),
  ];
  const raw2 = [
    { seq: 11, eventId: 'ev_th_insp_2', streamId: 'att_insp_2', taskId: 'tsk_insp', attemptId: 'att_insp_2', projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.thought_batch', visibility: 'raw_acp', payload: { text: '验证普通消息回复也可长按查推理' }, createdAt: 4200 },
    streamMessage({ seq: 12, eventId: 'ev_msg_insp_2', taskId: 'tsk_insp', attemptId: 'att_insp_2', projectId: 'orbit', payload: { phase: 'final_answer', text: '这是无 bus_say 回退的语音回复。' }, createdAt: 5000 }),
  ];

  const tl = streamTimeline({
    snapshotSeq: 60,
    task,
    attempts: [att1, att2],
    recentAttemptRaw: { att_insp_1: raw1, att_insp_2: raw2 },
    attemptRawComplete: { att_insp_1: true, att_insp_2: true },
  });

  vi.spyOn(api, 'getTaskTimeline').mockResolvedValue(tl);
  vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (aid) => ({ events: tl.recentAttemptRaw[aid] ?? [], nextCursor: 20, hasMore: false }));
  vi.spyOn(api, 'listChildren').mockResolvedValue({ children: [] });
  vi.spyOn(api, 'listAllTasks').mockResolvedValue([task]);
  vi.spyOn(api, 'getTaskGoals').mockResolvedValue({ goalTrail: [] });
  qc.setQueryData(['task-timeline', 'tsk_insp'], tl);
  qc.setQueryData(['attempt-raw', 'att_insp_1'], raw1);
  qc.setQueryData(['attempt-raw', 'att_insp_2'], raw2);

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client: qc }, h(SessionPage, { boot, taskId: 'tsk_insp' })));
    });

    const t1 = host.querySelector('#turn-att_insp_1');
    const t2 = host.querySelector('#turn-att_insp_2');
    expect(t1?.querySelector('.proc-summary')).toBeNull();
    expect(t2?.querySelector('.proc-summary')).toBeNull();

    // 1. Clicking 查看推理 opens Hebi8RunInspector in right split pane with reasoning & tool steps.
    const inspectBtn = t1.querySelector('button.pa-run-btn');
    expect(inspectBtn?.textContent).toBe('查看推理');
    await act(async () => inspectBtn.click());

    const inspector = host.querySelector('.voice-inspector-split .h8-run-inspector');
    expect(inspector).not.toBeNull();
    expect(inspector?.textContent).toContain('分析改动范围并核对测试健康门禁');
    expect(inspector?.textContent).toContain('git diff --stat');

    // Clicking 查看推理 again toggles it closed.
    await act(async () => inspectBtn.click());
    expect(host.querySelector('.h8-run-inspector')).toBeNull();

    // 2. Long-press gesture tests (420ms hold, early release, >8px drag, right-click, button target, text selection).
    vi.useFakeTimers();
    const sayBody1 = t1.querySelector('.say-msg-body');
    const playBtn1 = t1.querySelector('button.say-voice-play');
    expect(sayBody1?.getAttribute('data-long-press-inspect')).toBe('true');

    // Early release (300ms < 420ms) must NOT open inspector.
    await act(async () => {
      dispatchPointer(sayBody1, 'pointerdown', { button: 0, clientX: 100, clientY: 100, pointerId: 1 });
      vi.advanceTimersByTime(300);
      dispatchPointer(sayBody1, 'pointerup', { button: 0, clientX: 100, clientY: 100, pointerId: 1 });
      vi.advanceTimersByTime(300);
    });
    expect(host.querySelector('.h8-run-inspector')).toBeNull();

    // Drag > 8px (12px move) must cancel long-press.
    await act(async () => {
      dispatchPointer(sayBody1, 'pointerdown', { button: 0, clientX: 100, clientY: 100, pointerId: 2 });
      vi.advanceTimersByTime(100);
      dispatchPointer(sayBody1, 'pointermove', { clientX: 112, clientY: 100, pointerId: 2 });
      vi.advanceTimersByTime(500);
    });
    expect(host.querySelector('.h8-run-inspector')).toBeNull();

    // Right-click (button !== 0) must NOT trigger.
    await act(async () => {
      dispatchPointer(sayBody1, 'pointerdown', { button: 2, clientX: 100, clientY: 100, pointerId: 3 });
      vi.advanceTimersByTime(500);
    });
    expect(host.querySelector('.h8-run-inspector')).toBeNull();

    // Interactive child button click/hold inside .say-msg-body must NOT trigger.
    await act(async () => {
      dispatchPointer(playBtn1, 'pointerdown', { button: 0, clientX: 100, clientY: 100, pointerId: 4 });
      vi.advanceTimersByTime(500);
    });
    expect(host.querySelector('.h8-run-inspector')).toBeNull();

    // Non-empty text selection must NOT trigger.
    const origGetSel = window.getSelection;
    window.getSelection = () => ({ toString: () => '已选文字' });
    await act(async () => {
      dispatchPointer(sayBody1, 'pointerdown', { button: 0, clientX: 100, clientY: 100, pointerId: 5 });
      vi.advanceTimersByTime(500);
    });
    expect(host.querySelector('.h8-run-inspector')).toBeNull();
    window.getSelection = origGetSel;

    // Steady 420ms long-press (with minor 5px <= 8px finger wobble) opens Hebi8RunInspector!
    await act(async () => {
      dispatchPointer(sayBody1, 'pointerdown', { button: 0, clientX: 100, clientY: 100, pointerId: 6 });
      vi.advanceTimersByTime(200);
      dispatchPointer(sayBody1, 'pointermove', { clientX: 104, clientY: 103, pointerId: 6 });
      vi.advanceTimersByTime(220);
    });
    expect(host.querySelector('.voice-inspector-split .h8-run-inspector')?.textContent).toContain('git diff --stat');

    // Escape closes the right split Run Inspector.
    await act(async () => {
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }));
    });
    expect(host.querySelector('.h8-run-inspector')).toBeNull();

    // Long-press also works on fallback MsgSegmentRow .say-msg-body (Turn 2)!
    const sayBody2 = t2.querySelector('.say-msg-body');
    await act(async () => {
      dispatchPointer(sayBody2, 'pointerdown', { button: 0, clientX: 50, clientY: 50, pointerId: 7 });
      vi.advanceTimersByTime(420);
    });
    expect(host.querySelector('.voice-inspector-split .h8-run-inspector')?.textContent).toContain('验证普通消息回复也可长按查推理');

    // Close button inside Hebi8RunInspector closes the panel cleanly.
    await act(async () => {
      host.querySelector('button[aria-label="关闭运行详情"]').click();
    });
    expect(host.querySelector('.h8-run-inspector')).toBeNull();

    // Mutual exclusion: opening Run Inspector closes active right surface stage, and vice versa.
    vi.useRealTimers();
    let surfaceRec;
    await act(async () => {
      surfaceRec = htmlSurfaceStore.registerSurface({
        taskId: 'tsk_insp',
        rootMessageId: 'ev_say_insp',
        blockId: 'surf-1',
        title: 'Test Surface',
        preferredSlot: 'right',
        code: '<p>hi</p>',
      });
      htmlSurfaceStore.openInRightStage('tsk_insp', surfaceRec.surfaceKey, { manual: true });
    });
    expect(host.querySelector('.html-surface-stage')).not.toBeNull();
    await act(async () => inspectBtn.click());
    expect(host.querySelector('.h8-run-inspector')).not.toBeNull();
    expect(host.querySelector('.html-surface-stage')).toBeNull();

    // Explicitly opening right surface stage closes Run Inspector cleanly.
    await act(async () => {
      htmlSurfaceStore.openInRightStage('tsk_insp', surfaceRec.surfaceKey, { manual: true });
    });
    expect(host.querySelector('.h8-run-inspector')).toBeNull();
    expect(host.querySelector('.html-surface-stage')).not.toBeNull();
  } finally {
    vi.useRealTimers();
    await act(async () => root.unmount());
    qc.clear();
    host.remove();
  }
});

test('buildVoiceTimelinePlan pure grouping handles pre-reply work interleaving and never drops absorbed inputIds', () => {
  const plan = buildVoiceTimelinePlan({
    projectedSegs: [
      { kind: 'work', key: 'w1', startedAt: 100, endedAt: 150, items: [{ kind: 'thought', key: 'th1', text: 'thinking' }] },
      { kind: 'input', key: 'i1', input: { inputId: 'inp_a', attemptId: 'a1', seq: 2, createdAt: 200, body: '第二句', voiceMode: true } },
      { kind: 'work', key: 'w2', startedAt: 210, endedAt: 250, items: [] },
      { kind: 'input', key: 'i2', input: { inputId: 'inp_b', attemptId: 'a1', seq: 3, createdAt: 300, body: '第三句', voiceMode: true } },
      { kind: 'busReply', key: 'br1', eventId: 'ev1', seq: 4, createdAt: 400, text: '收到' },
    ],
    isVoiceChat: true,
    hasInitialHumanBubble: true,
    initialPromptText: '第一句',
    initialStartedAt: 50,
    initialVoiceMode: true,
    fusedPendingInputs: [],
  });
  expect(plan.initialBubbleText).toBe('第一句\n第二句\n第三句');
  expect(plan.initialAbsorbedInputIds).toEqual(['inp_a', 'inp_b']);
  expect(plan.initialBubbleTime).toBe(300);
  expect(plan.renderSegs.filter((s) => s.kind === 'voiceInputGroup')).toHaveLength(0);
  expect(plan.renderSegs.some((s) => s.kind === 'busReply')).toBe(true);
});

test('voice_prewarm coalesces pre-reply clauses into one solid bubble and resolves replyTo anchor against coalesced data-input-ids', async () => {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const host = document.createElement('div');
  document.body.appendChild(host);
  const root = createRoot(host);
  const boot = makeBoot();
  const task = makeTask({ taskId: 'tsk_pw', projectId: 'orbit', title: 'Voice Prewarm', state: 'in_review' });
  const prewarmAtt = streamAttempt({
    attemptId: 'att_pw_1', taskId: 'tsk_pw', projectId: 'orbit', attemptNo: 1,
    triggerKind: 'voice_prewarm', voiceMode: true, promptText: '',
    state: 'succeeded', startedAt: 1000, finishedAt: 5000,
  });
  const raw = [
    { seq: 2, eventId: 'ev_pw_th', streamId: 'att_pw_1', taskId: 'tsk_pw', attemptId: 'att_pw_1', projectId: 'orbit', actorKind: 'agent', actorId: 'agy', kind: 'acp.thought_batch', visibility: 'raw_acp', payload: { text: '预热处理语音输入' }, createdAt: 1500 },
    streamMessage({ seq: 5, eventId: 'ev_pw_say', taskId: 'tsk_pw', attemptId: 'att_pw_1', projectId: 'orbit', payload: { source: 'bus_say', phase: 'final_answer', replyTo: 'inp_pw2', text: '收到两句，已处理完成。' }, createdAt: 3000 }),
  ];
  const tl = streamTimeline({
    snapshotSeq: 10,
    task,
    attempts: [prewarmAtt],
    inTurnInputs: [
      { inputId: 'inp_pw1', attemptId: 'att_pw_1', seq: 1, createdAt: 1200, body: '第一句前缀', voiceMode: true },
      { inputId: 'inp_pw2', attemptId: 'att_pw_1', seq: 3, createdAt: 1800, body: '第二句尾句', voiceMode: true },
    ],
    recentAttemptRaw: { att_pw_1: raw },
    attemptRawComplete: { att_pw_1: true },
  });
  qc.setQueryData(['attempt-raw', 'att_pw_1'], raw);

  const scrolled = [];
  const origScroll = Element.prototype.scrollIntoView;
  Element.prototype.scrollIntoView = function () { scrolled.push(this); };

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client: qc }, h(SessionConversation, { taskId: 'tsk_pw', tl, boot, displayOnly: true })));
    });
    const bubbles = host.querySelectorAll('.it.u');
    expect(bubbles).toHaveLength(1);
    expect(bubbles[0].querySelector('.ub')?.textContent).toBe('第一句前缀\n第二句尾句');
    expect(bubbles[0].getAttribute('data-input-id')).toBe('inp_pw1');
    expect(bubbles[0].getAttribute('data-input-ids')).toBe('inp_pw1 inp_pw2');
    expect(bubbles[0].querySelector('[data-read-receipt="read"]')).not.toBeNull();

    // Clicking 查看引用 targeting the second coalesced clause jumps straight to that bubble.
    await act(async () => host.querySelector('.bus-reply-anchor').click());
    expect(scrolled).toHaveLength(1);
    expect(scrolled[0]).toBe(bubbles[0]);
  } finally {
    Element.prototype.scrollIntoView = origScroll;
    await act(async () => root.unmount());
    qc.clear();
    host.remove();
  }
});

test('preserves steer/edit/withdraw actions on fused voice pending inputs and per-item eligibility inside partial steering-in-flight groups', async () => {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const host = document.createElement('div');
  document.body.appendChild(host);
  const root = createRoot(host);
  const boot = makeBoot();
  const task = makeTask({
    taskId: 'tsk_fused_acts',
    projectId: 'orbit',
    title: 'Fused Voice Actions',
    state: 'running',
    activeAttemptId: 'att_fa_1',
  });
  const liveAttempt = streamAttempt({
    attemptId: 'att_fa_1',
    taskId: 'tsk_fused_acts',
    projectId: 'orbit',
    attemptNo: 1,
    triggerKind: 'followup',
    voiceMode: true,
    promptText: '第一句原始语音',
    state: 'running',
    dispatchedAt: 1700000000500,
    startedAt: 1700000000000,
  });

  const tlInitialFused = streamTimeline({
    snapshotSeq: 15,
    task,
    attempts: [liveAttempt],
    pendingInputs: [
      makeVoicePending('inp_fa_in_flight', '正在注入的一句', {
        taskId: 'tsk_fused_acts',
        position: 1,
        createdAt: 1700000002000,
        payload: { mode: 'inject', voiceMode: true, steeringInFlightAttemptId: 'att_fa_1' },
      }),
      makeVoicePending('inp_fa_waiting', '还在排队的一句', {
        taskId: 'tsk_fused_acts',
        position: 2,
        createdAt: 1700000003000,
        payload: { mode: 'inject', voiceMode: true },
      }),
    ],
    recentAttemptRaw: { att_fa_1: [] },
    attemptRawComplete: { att_fa_1: false },
  });

  qc.setQueryData(['attempt-raw', 'att_fa_1'], []);
  vi.spyOn(api, 'getAttemptRaw').mockResolvedValue({ events: [], nextCursor: 15, hasMore: false });
  vi.spyOn(api, 'listAllTasks').mockResolvedValue([task]);
  const steerSpy = vi.spyOn(api, 'steerQueueInput').mockResolvedValue({});
  const deleteSpy = vi.spyOn(api, 'deleteQueueInput').mockResolvedValue({});

  try {
    await act(async () => {
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(SessionConversation, { taskId: 'tsk_fused_acts', tl: tlInitialFused, boot, displayOnly: false }),
        ),
      );
    });

    // Fused into ONE solid .it.u bubble (zero .qb duplicates), yet pending actions remain accessible for actionable item `inp_fa_waiting`!
    const bubbles = host.querySelectorAll('.it.u');
    expect(bubbles).toHaveLength(1);
    expect(host.querySelectorAll('.qb')).toHaveLength(0);
    expect(bubbles[0].classList.contains('has-voice-pending-acts')).toBe(true);
    expect(bubbles[0].querySelector('.ub')?.textContent).toBe('第一句原始语音\n正在注入的一句\n还在排队的一句');

    const interruptBtn = bubbles[0].querySelector('button.qa.interrupt-now');
    const editBtn = bubbles[0].querySelector('button[title="编辑"]');
    const withdrawBtn = bubbles[0].querySelector('button[title="撤回"]');
    expect(interruptBtn).not.toBeNull();
    expect(editBtn).not.toBeNull();
    expect(withdrawBtn).not.toBeNull();

    // Steer and withdraw target ONLY the actionable item (`inp_fa_waiting`), never the in-flight item!
    await act(async () => interruptBtn.click());
    expect(steerSpy).toHaveBeenCalledWith('tsk_fused_acts', 'inp_fa_waiting');

    await act(async () => withdrawBtn.click());
    expect(deleteSpy).toHaveBeenCalledTimes(1);
    expect(deleteSpy).toHaveBeenCalledWith('tsk_fused_acts', 'inp_fa_waiting');

    // Clicking 编辑 splits `inp_fa_waiting` out into Composer editing mode without losing `inp_fa_in_flight` in the bubble.
    await act(async () => editBtn.click());
    expect(host.querySelector('.it.u .ub')?.textContent).toBe('第一句原始语音\n正在注入的一句');
    expect(host.querySelector('.qb.editing')).not.toBeNull();
    expect(host.querySelector('.qb.editing')?.getAttribute('data-pending-input-id')).toBe('inp_fa_waiting');

    // Post-reply fused bubble in Segments also retains its hover actions.
    const postReplyRaw = [
      streamMessage({
        seq: 5, eventId: 'ev_fa_say', taskId: 'tsk_fused_acts', attemptId: 'att_fa_1', projectId: 'orbit',
        payload: { source: 'bus_say', text: '好的，请继续说。' }, createdAt: 1700000001000,
      }),
    ];
    const tlPostFused = streamTimeline({
      snapshotSeq: 25,
      task,
      attempts: [liveAttempt],
      inTurnInputs: [
        { inputId: 'inp_fa_post1', attemptId: 'att_fa_1', seq: 6, createdAt: 1700000004000, body: '回复后第一句', voiceMode: true },
      ],
      pendingInputs: [
        makeVoicePending('inp_fa_post2', '回复后待发句', { taskId: 'tsk_fused_acts', position: 1, createdAt: 1700000005000 }),
      ],
      recentAttemptRaw: { att_fa_1: postReplyRaw },
      attemptRawComplete: { att_fa_1: false },
    });
    qc.setQueryData(['attempt-raw', 'att_fa_1'], postReplyRaw);
    await act(async () => {
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(SessionConversation, { taskId: 'tsk_fused_acts', tl: tlPostFused, boot, displayOnly: false }),
        ),
      );
    });
    const postBubbles = host.querySelectorAll('.it.u');
    expect(postBubbles).toHaveLength(2);
    expect(postBubbles[1].classList.contains('has-voice-pending-acts')).toBe(true);
    expect(postBubbles[1].querySelector('button.qa.interrupt-now')).not.toBeNull();
    expect(postBubbles[1].querySelector('button[title="编辑"]')).not.toBeNull();
    expect(postBubbles[1].querySelector('button[title="撤回"]')).not.toBeNull();

    // Unfused QueueBubbles voice group with one steeringInFlight item keeps actions alive for sibling waiting item!
    steerSpy.mockClear();
    deleteSpy.mockClear();
    const onEdit = vi.fn();
    await act(async () => {
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(QueueBubbles, {
            taskId: 'tsk_fused_acts',
            items: [
              makeVoicePending('inp_u_inflight', '注入中', {
                taskId: 'tsk_fused_acts',
                position: 1,
                payload: { mode: 'inject', voiceMode: true, steeringInFlightAttemptId: 'att_fa_1' },
              }),
              makeVoicePending('inp_u_ready', '待撤回', {
                taskId: 'tsk_fused_acts',
                position: 2,
                payload: { mode: 'inject', voiceMode: true },
              }),
            ],
            busy: true,
            editingId: null,
            onEdit,
          }),
        ),
      );
    });
    const unfusedGroup = host.querySelector('.qb.is-voice-qb');
    expect(unfusedGroup?.querySelector('button.qa.interrupt-now')).not.toBeNull();
    await act(async () => unfusedGroup.querySelector('button[title="编辑"]').click());
    expect(onEdit).toHaveBeenCalledWith(expect.objectContaining({ inputId: 'inp_u_ready' }));
    await act(async () => unfusedGroup.querySelector('button[title="撤回"]').click());
    expect(deleteSpy).toHaveBeenCalledTimes(1);
    expect(deleteSpy).toHaveBeenCalledWith('tsk_fused_acts', 'inp_u_ready');
  } finally {
    await act(async () => root.unmount());
    qc.clear();
    host.remove();
  }
});

test('reordering mixed pending queue preserves fused leading voice items at their original indices', async () => {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const host = document.createElement('div');
  document.body.appendChild(host);
  const root = createRoot(host);
  const boot = makeBoot();
  const task = makeTask({
    taskId: 'tsk_reorder',
    projectId: 'orbit',
    title: 'Mixed Queue Reorder',
    state: 'running',
    activeAttemptId: 'att_ro_1',
  });
  const liveAttempt = streamAttempt({
    attemptId: 'att_ro_1',
    taskId: 'tsk_reorder',
    projectId: 'orbit',
    attemptNo: 1,
    triggerKind: 'followup',
    voiceMode: true,
    promptText: '初始语音',
    state: 'running',
    dispatchedAt: 1700000000500,
    startedAt: 1700000000000,
  });

  const tl = streamTimeline({
    snapshotSeq: 30,
    task,
    attempts: [liveAttempt],
    pendingInputs: [
      makeVoicePending('inp_voice_1', '语音1', { taskId: 'tsk_reorder', position: 1, createdAt: 1700000001000 }),
      {
        inputId: 'inp_text_1', taskId: 'tsk_reorder', projectId: 'orbit', kind: 'followup', source: 'human',
        body: '文本1', payload: { mode: 'queue' }, position: 2, state: 'queued', createdAt: 1700000002000, updatedAt: 1700000002000,
      },
      {
        inputId: 'inp_text_2', taskId: 'tsk_reorder', projectId: 'orbit', kind: 'followup', source: 'human',
        body: '文本2', payload: { mode: 'queue' }, position: 3, state: 'queued', createdAt: 1700000003000, updatedAt: 1700000003000,
      },
    ],
    recentAttemptRaw: { att_ro_1: [] },
    attemptRawComplete: { att_ro_1: false },
  });

  qc.setQueryData(['attempt-raw', 'att_ro_1'], []);
  vi.spyOn(api, 'getAttemptRaw').mockResolvedValue({ events: [], nextCursor: 30, hasMore: false });
  vi.spyOn(api, 'listAllTasks').mockResolvedValue([task]);
  const reorderSpy = vi.spyOn(api, 'reorderQueue').mockResolvedValue({});

  try {
    await act(async () => {
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(SessionConversation, { taskId: 'tsk_reorder', tl, boot, displayOnly: false }),
        ),
      );
    });

    // `inp_voice_1` fused into `.it.u`; `QueueBubbles` shows `[文本1, 文本2]`.
    expect(host.querySelector('.it.u .ub')?.textContent).toBe('初始语音\n语音1');
    const qbs = host.querySelectorAll('.qb');
    expect(qbs).toHaveLength(2);
    expect(qbs[0].querySelector('button[title="上移"]')?.disabled).toBe(true);

    // Moving `文本1` down must submit the FULL order `['inp_voice_1', 'inp_text_2', 'inp_text_1']` so `inp_voice_1` is not pushed to the tail!
    await act(async () => qbs[0].querySelector('button[title="下移"]').click());
    expect(reorderSpy).toHaveBeenCalledExactlyOnceWith('tsk_reorder', ['inp_voice_1', 'inp_text_2', 'inp_text_1']);
  } finally {
    await act(async () => root.unmount());
    qc.clear();
    host.remove();
  }
});

test('keeps historical non-PA unattended engineering TurnDetailBlock intact (1 -> 1 -> 1) before, during, and after an active voice call', async () => {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const host = document.createElement('div');
  document.body.appendChild(host);
  const root = createRoot(host);
  const boot = makeBoot();
  const task = makeTask({
    taskId: 'tsk_hist_detail',
    projectId: 'orbit',
    title: 'Historical Detail Stability',
    state: 'in_review',
  });

  const histUnattended = streamAttempt({
    attemptId: 'att_hd_1',
    taskId: 'tsk_hist_detail',
    projectId: 'orbit',
    attemptNo: 1,
    triggerKind: 'timer',
    initiatorActorKind: 'system',
    turnPresenceMode: 'unattended',
    voiceMode: false,
    promptText: '[Bus Wakeup · timer]\n巡检构建结果',
    state: 'succeeded',
    startedAt: 1000,
    finishedAt: 2500,
  });
  const histRaw = [
    {
      seq: 1, eventId: 'ev_hd_tc', streamId: 'att_hd_1', taskId: 'tsk_hist_detail', attemptId: 'att_hd_1', projectId: 'orbit',
      actorKind: 'agent', actorId: 'agy', kind: 'acp.tool_call', visibility: 'raw_acp',
      payload: { toolCallId: 'tc_hd1', name: 'shell', title: 'go test ./...', status: 'completed' }, createdAt: 1200,
    },
    streamMessage({
      seq: 2, eventId: 'ev_hd_msg', taskId: 'tsk_hist_detail', attemptId: 'att_hd_1', projectId: 'orbit',
      payload: { phase: 'final_answer', text: '## 构建巡检报告\n\n全部测试通过。' }, createdAt: 2200,
    }),
    streamMessage({
      seq: 3, eventId: 'ev_hd_late', taskId: 'tsk_hist_detail', attemptId: 'att_hd_1', projectId: 'orbit',
      payload: { late_arrival: true, text: '后台清理已完成。' }, createdAt: 2400,
    }),
  ];

  const tl = streamTimeline({
    snapshotSeq: 40,
    task,
    attempts: [histUnattended],
    recentAttemptRaw: { att_hd_1: histRaw },
    attemptRawComplete: { att_hd_1: true },
  });
  qc.setQueryData(['attempt-raw', 'att_hd_1'], histRaw);
  vi.spyOn(api, 'getAttemptRaw').mockResolvedValue({ events: histRaw, nextCursor: 40, hasMore: false });

  voiceCallController.setTestHooks({ previewMode: true, hasMicSupport: () => true, playEarcon: () => {} });
  const unreg = voiceCallController.registerTarget({
    scopeKey: 'call:tsk_hist_detail',
    taskId: 'tsk_hist_detail',
    isBusy: () => false,
    onSubmitUtterance: () => {},
  });

  try {
    await act(async () => {
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(SessionConversation, { taskId: 'tsk_hist_detail', tl, boot, displayOnly: true, onInspectRun: vi.fn() }),
        ),
      );
    });

    // Before voice call: full-width TurnDetailBlock + ProcessGroup.
    expect(host.querySelectorAll('[data-detail-surface="true"]')).toHaveLength(1);
    expect(host.querySelectorAll('.proc-summary')).toHaveLength(1);

    // During active voice call: ProcessGroup hidden, full-width TurnDetailBlock PRESERVED (NOT morphed into .say-msg), 查看推理 exposed!
    await act(async () => {
      await voiceCallController.start('call:tsk_hist_detail', [], 40);
    });
    expect(host.querySelectorAll('[data-detail-surface="true"]')).toHaveLength(1);
    expect(host.querySelectorAll('.say-msg')).toHaveLength(0);
    expect(host.querySelectorAll('.proc-summary')).toHaveLength(0);
    expect(host.querySelector('button.pa-run-btn')?.textContent).toBe('查看推理');

    // After hangup: TurnDetailBlock still 1, ProcessGroup restored.
    await act(async () => {
      voiceCallController.stop();
    });
    expect(host.querySelectorAll('[data-detail-surface="true"]')).toHaveLength(1);
    expect(host.querySelectorAll('.proc-summary')).toHaveLength(1);
  } finally {
    unreg();
    await act(async () => root.unmount());
    qc.clear();
    host.remove();
  }
});
