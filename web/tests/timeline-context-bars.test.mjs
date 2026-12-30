// @vitest-environment happy-dom
globalThis.IS_REACT_ACT_ENVIRONMENT = true;
import { act, createElement } from 'react';
import { QueryClient } from '@tanstack/react-query';
import { expect, it, vi } from 'vitest';
import { api } from '../src/lib/api';
import { hhmm } from '../src/lib/format';
import {
  formatDateDividerLabel,
  parseStructuredHumanPrompt,
  reviewPointsStore,
} from '../src/lib/humanPromptBlocks';
import { SessionConversation } from '../src/session/SessionConversation';
import { mountWithQuery } from './support/queryView.mjs';

function makeBaseTl(overrides = {}) {
  return {
    task: {
      taskId: 'tsk_demo',
      projectId: 'orbit',
      title: 'Demo Session',
      goal: 'Ship dual mode',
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
      createdAt: 1_700_000_000_000,
      updatedAt: 1_700_000_100_000,
      ...(overrides.task ?? {}),
    },
    attempts: overrides.attempts ?? [],
    deliveries: overrides.deliveries ?? [],
    annotations: overrides.annotations ?? [],
    pendingInputs: overrides.pendingInputs ?? [],
    approvals: overrides.approvals ?? [],
    sources: overrides.sources ?? [],
    boardMembers: overrides.boardMembers ?? [],
    events: overrides.events ?? [],
    inTurnInputs: overrides.inTurnInputs ?? [],
    replyEventIds: overrides.replyEventIds ?? {},
    recentAttemptRaw: overrides.recentAttemptRaw,
    attemptRawComplete: overrides.attemptRawComplete,
    parentSummary: overrides.parentSummary,
  };
}

it('parses structured [界面交互操作]/[界面交互调整]/[引用要点] blocks deterministically without mangling prose or fenced code', () => {
  const cases = [
    {
      name: 'pure UI click action',
      input: '[界面交互操作] 按此参数直接验证\n- 淘汰策略: 均衡（推荐）\n- 本地 Blob 缓存上限: 256 MB',
      wantProse: '',
      wantUiKind: 'action',
      wantAction: '按此参数直接验证',
      wantItemCount: 2,
      wantRpCount: 0,
    },
    {
      name: 'pure UI adjustment sync',
      input: '[界面交互调整]\n- 缓存上限: 384 MB',
      wantProse: '',
      wantUiKind: 'adjustments',
      wantAction: undefined,
      wantItemCount: 1,
      wantRpCount: 0,
    },
    {
      name: 'mixed prose + UI adjustments + review points',
      input:
        '头像是每个段内都显示\n\n[引用要点]\n> 左侧星环拨轮首尾阻尼停靠 (ref: ev_ring_1)\n> 省略紧邻引用条\n\n[界面交互调整]\n- 1. 左侧头像展示范围: 全部会话\n- 2. 模型回复的引用条显示规则: 智能省略紧邻回复（推荐）',
      wantProse: '头像是每个段内都显示',
      wantUiKind: 'adjustments',
      wantAction: undefined,
      wantItemCount: 2,
      wantRpCount: 2,
    },
    {
      name: 'code fence containing bracket headers stays untouched prose',
      input: '示例格式：\n```md\n[界面交互调整]\n- foo: bar\n```',
      wantProse: '示例格式：\n```md\n[界面交互调整]\n- foo: bar\n```',
      wantUiKind: null,
      wantAction: undefined,
      wantItemCount: 0,
      wantRpCount: 0,
    },
  ];

  for (const tc of cases) {
    const parsed = parseStructuredHumanPrompt(tc.input);
    expect(parsed.prose, tc.name).toBe(tc.wantProse);
    expect(parsed.uiSubmission?.kind ?? null, tc.name).toBe(tc.wantUiKind);
    expect(parsed.uiSubmission?.actionLabel, tc.name).toBe(tc.wantAction);
    expect(parsed.uiSubmission?.items.length ?? 0, tc.name).toBe(tc.wantItemCount);
    expect(parsed.reviewPoints.length, tc.name).toBe(tc.wantRpCount);
  }
  const mixed = parseStructuredHumanPrompt(cases[2].input);
  expect(mixed.reviewPoints[0]).toEqual({ excerpt: '左侧星环拨轮首尾阻尼停靠', refId: 'ev_ring_1' });
  expect(mixed.reviewPoints[1]).toEqual({ excerpt: '省略紧邻引用条' });
});

it('renders collapsible ｜ UI rails, in-bubble UI/review bars, attached Detail timestamps, cross-day date pills, smart_non_adjacent inp_* quotes, and all-session Say cluster avatars', async () => {
  const now = new Date(2026, 11, 30, 10, 0, 0).getTime();
  const prevYear = new Date(2025, 10, 5, 9, 30, 0).getTime();
  const twoDaysAgo = new Date(2026, 11, 28, 14, 20, 0).getTime();
  const yesterday = new Date(2026, 11, 29, 18, 15, 0).getTime();
  expect(formatDateDividerLabel(now, now)).toBe('今天');
  expect(formatDateDividerLabel(yesterday, now)).toBe('昨天');
  expect(formatDateDividerLabel(twoDaysAgo, now)).toBe('12月28日');
  expect(formatDateDividerLabel(prevYear, now)).toBe('2025年11月5日');

  const day1 = new Date(2026, 11, 28, 15, 10, 0).getTime();
  const day2 = new Date(2026, 11, 29, 9, 20, 0).getTime();
  const day2SayEdited = day2 + 120_000;

  for (const projectId of ['orbit', '_pa']) {
    const taskId = `tsk_s3_${projectId}`;
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
    const att1 = {
      attemptId: `att1_${projectId}`, taskId, projectId, attemptNo: 1, machineId: 'mac-node', adapter: 'agy',
      triggerKind: 'initial', initiatorActorKind: 'human', state: 'succeeded',
      promptText: '[界面交互操作] 应用紧凑布局\n- 头像范围: 全部会话\n- 缓存上限: 10 个',
      startedAt: day1, finishedAt: day1 + 15_000,
    };
    const att2 = {
      attemptId: `att2_${projectId}`, taskId, projectId, attemptNo: 2, machineId: 'mac-node', adapter: 'agy',
      triggerKind: 'followup', initiatorActorKind: 'human', state: 'succeeded',
      promptText: `请顺手调整两处细节\n\n[引用要点]\n> 附着 Detail 底部缺少时间戳 (ref: ev_s1_${projectId})\n\n[界面交互调整]\n- 引用策略: 智能省略紧邻回复`,
      startedAt: day2, finishedAt: day2 + 25_000,
    };
    const raw1 = [
      {
        seq: 1, eventId: `ev_s1_${projectId}`, streamId: att1.attemptId, taskId, projectId, attemptId: att1.attemptId,
        actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: day1 + 3_000,
        payload: { source: 'bus_say', text: '第一条同段 Say 气泡' },
      },
      {
        seq: 2, eventId: `ev_s2_${projectId}`, streamId: att1.attemptId, taskId, projectId, attemptId: att1.attemptId,
        actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: day1 + 9_000,
        payload: { source: 'bus_say', text: '第二条同段 Say 带附着 Detail', detail: '### 附着明细\n\n检查已通过。', phase: 'final_answer' },
      },
      {
        seq: 3, eventId: `ev_s2_edit_${projectId}`, streamId: att1.attemptId, taskId, projectId, attemptId: att1.attemptId,
        actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: day1 + 12_000,
        payload: { source: 'bus_say', editOf: `ev_s2_${projectId}`, text: '第二条同段 Say 带附着 Detail（修订）', detail: '### 附着明细\n\n检查已通过。', phase: 'final_answer' },
      },
    ];
    const raw2 = [
      {
        seq: 11, eventId: `ev_a2_s1_${projectId}`, streamId: att2.attemptId, taskId, projectId, attemptId: att2.attemptId,
        actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: day2 + 4_000,
        payload: { source: 'bus_say', replyTo: `inp_followup_${projectId}`, text: '紧邻回复，应省略引用条。' },
      },
      {
        seq: 12, eventId: `ev_a2_s2_${projectId}`, streamId: att2.attemptId, taskId, projectId, attemptId: att2.attemptId,
        actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: day2SayEdited,
        payload: { source: 'bus_say', replyTo: `inp_followup_${projectId}`, text: '跨条回复，应显示内嵌引用条。', phase: 'final_answer' },
      },
    ];
    const tl = makeBaseTl({
      task: { taskId, projectId, title: 'Stage 3 Showcase' },
      attempts: [att1, att2],
      events: [
        {
          seq: 10, eventId: `ev_q_disp_${projectId}`, streamId: `task:${taskId}`, taskId, projectId, attemptId: att2.attemptId,
          actorKind: 'system', actorId: 'hub', kind: 'queue.updated', visibility: 'timeline', createdAt: day2,
          payload: { action: 'dispatched', inputId: `inp_followup_${projectId}`, dispatchedAttemptId: att2.attemptId },
        },
      ],
      recentAttemptRaw: { [att1.attemptId]: raw1, [att2.attemptId]: raw2 },
      attemptRawComplete: { [att1.attemptId]: true, [att2.attemptId]: true },
    });
    qc.setQueryData(['attempt-raw', att1.attemptId], raw1);
    qc.setQueryData(['attempt-raw', att2.attemptId], raw2);

    const scrolled = [];
    const origScroll = Element.prototype.scrollIntoView;
    Element.prototype.scrollIntoView = function () { scrolled.push(this); };

    const view = mountWithQuery(
      createElement(SessionConversation, { taskId, tl, displayOnly: true }),
      qc,
    );
    try {
      const datePills = [...view.container.querySelectorAll('.tl-date-divider[role="separator"]')];
      expect(datePills.length).toBeGreaterThanOrEqual(2);
      expect(datePills[0].textContent).toBe(formatDateDividerLabel(day1));
      expect(datePills[1].textContent).toBe(formatDateDividerLabel(day2));

      const t1 = view.container.querySelector(`#turn-${att1.attemptId}`);
      expect(t1?.querySelector('.it.u')).toBeNull();
      const uiRail = t1?.querySelector('.it.ui-submit-rail[data-ui-submission-rail="true"]');
      expect(uiRail).toBeTruthy();
      expect(uiRail?.textContent).toContain('界面选择 · 应用紧凑布局 · 2 项');
      expect(uiRail?.querySelector('[data-read-receipt="read"]')).not.toBeNull();
      expect(uiRail?.querySelector('.ui-rail-body')).toBeNull();
      await act(async () => uiRail.querySelector('.ui-rail-head').click());
      expect(uiRail?.querySelector('.ui-rail-body')?.textContent).toContain('头像范围');

      const t1Says = [...(t1?.querySelectorAll('.say-msg') ?? [])];
      expect(t1Says).toHaveLength(2);
      expect(t1Says[0].getAttribute('data-cluster-pos')).toBe('first');
      expect(t1Says[0].querySelector('.companion-avatar')).toBeNull();
      expect(t1Says[1].getAttribute('data-cluster-pos')).toBe('last');
      expect(t1Says[1].querySelector('.companion-avatar')).not.toBeNull();

      const attachedDetail = t1?.querySelector('.turn-detail-card.is-attached');
      expect(attachedDetail?.getAttribute('data-read-anchor')).toBe(`ev_s2_${projectId}~detail`);
      expect(attachedDetail?.getAttribute('data-read-seq')).toBe('2');
      expect(attachedDetail?.querySelector('.turn-response-time')?.textContent).toBe(`${hhmm(day1 + 9_000)} · 已编辑`);

      const t2 = view.container.querySelector(`#turn-${att2.attemptId}`);
      const u2 = t2?.querySelector(`.it.u[data-input-id="inp_followup_${projectId}"]`);
      expect(u2).toBeTruthy();
      expect(u2?.querySelector('.ub .bub-prose')?.textContent).toBe('请顺手调整两处细节');
      expect(u2?.querySelector('.ub .bub-prose')?.textContent).not.toContain('[界面交互调整]');
      expect(u2?.querySelector('.ub .bub-prose')?.textContent).not.toContain('[引用要点]');
      await act(async () => u2.querySelector('[data-review-points-bar="true"] .bub-ctx-bar-head').click());
      expect(u2?.querySelector('.bub-rp-excerpt')?.textContent).toBe('附着 Detail 底部缺少时间戳');
      await act(async () => u2.querySelector('.bub-rp-jump').click());
      expect(scrolled.at(-1)?.getAttribute('data-event-id')).toBe(`ev_s1_${projectId}`);

      expect(t2?.querySelector(`[data-event-id="ev_a2_s1_${projectId}"] .bubble-quote-bar`)).toBeNull();
      const qBar = t2?.querySelector(`[data-event-id="ev_a2_s2_${projectId}"] .bubble-quote-bar`);
      expect(qBar).toBeTruthy();
      expect(qBar?.querySelector('.bubble-quote-author')?.textContent).toBe('你');
      expect(qBar?.querySelector('.bubble-quote-excerpt')?.textContent).toContain('请顺手调整两处细节');
      await act(async () => qBar.click());
      expect(scrolled.at(-1)).toBe(u2);
    } finally {
      Element.prototype.scrollIntoView = origScroll;
      view.unmount();
    }
  }
});

it('stages text-selection + 引用要点 from assistant Say/Detail into Composer and formats [引用要点] into outgoing prompt', async () => {
  reviewPointsStore.resetForTests();
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const att = {
    attemptId: 'att_sel_1', taskId: 'tsk_sel', projectId: 'orbit', attemptNo: 1, machineId: 'mac-node', adapter: 'agy',
    triggerKind: 'initial', initiatorActorKind: 'human', state: 'succeeded',
    promptText: '检查一下配置项', startedAt: 1_700_000_000_000, finishedAt: 1_700_000_005_000,
  };
  const raw = [
    {
      seq: 1, eventId: 'ev_sel_say', streamId: 'att_sel_1', taskId: 'tsk_sel', projectId: 'orbit', attemptId: 'att_sel_1',
      actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: 1_700_000_002_000,
      payload: { source: 'bus_say', text: '建议将超时阈值调整为 30 秒以避免误报。', phase: 'final_answer' },
    },
  ];
  const tl = makeBaseTl({
    task: { taskId: 'tsk_sel', projectId: 'orbit', title: 'Selection Review Point' },
    attempts: [att],
    recentAttemptRaw: { att_sel_1: raw },
    attemptRawComplete: { att_sel_1: true },
  });
  qc.setQueryData(['attempt-raw', 'att_sel_1'], raw);
  const followupSpy = vi.spyOn(api, 'followup').mockResolvedValue({ task: tl.task, dispatched: true });

  const view = mountWithQuery(
    createElement(SessionConversation, { taskId: 'tsk_sel', tl, displayOnly: false }),
    qc,
  );
  const origGetSelection = window.getSelection;
  try {
    const sayP = view.container.querySelector('[data-event-id="ev_sel_say"] .say-msg-body p');
    const textNode = sayP?.firstChild;
    expect(textNode).toBeTruthy();

    const userTextNode = view.container.querySelector('.it.u .ub .bub-prose')?.firstChild;
    window.getSelection = () => ({
      isCollapsed: false,
      rangeCount: 1,
      toString: () => '检查一下',
      getRangeAt: () => ({
        startContainer: userTextNode,
        endContainer: userTextNode,
        getBoundingClientRect: () => ({ left: 100, top: 100, width: 60, height: 18, bottom: 118, right: 160 }),
      }),
      removeAllRanges: () => {},
    });
    await act(async () => document.dispatchEvent(new Event('selectionchange')));
    expect(document.body.querySelector('.selection-quote-popover')).toBeNull();

    window.getSelection = () => ({
      isCollapsed: false,
      rangeCount: 1,
      toString: () => '超时阈值调整为 30 秒',
      getRangeAt: () => ({
        startContainer: textNode,
        endContainer: textNode,
        getBoundingClientRect: () => ({ left: 160, top: 180, width: 120, height: 18, bottom: 198, right: 280 }),
      }),
      removeAllRanges: () => {},
    });
    await act(async () => document.dispatchEvent(new Event('selectionchange')));
    const quoteBtn = document.body.querySelector('.selection-quote-btn');
    expect(quoteBtn?.textContent).toContain('+ 引用要点');

    await act(async () => quoteBtn.click());
    expect(document.body.querySelector('.selection-quote-popover')).toBeNull();
    const stageChip = view.container.querySelector('.review-point-stage-chip');
    expect(stageChip?.textContent).toContain('已划选 1 处引用要点');

    await act(async () => stageChip.querySelector('.review-point-stage-toggle').click());
    expect(view.container.querySelector('.composer-rp-list')?.textContent).toContain('超时阈值调整为 30 秒');
    const sendBtn = view.container.querySelector('.send-icon-btn');
    expect(sendBtn?.disabled).toBe(false);
    await act(async () => sendBtn.click());

    expect(followupSpy).toHaveBeenCalledTimes(1);
    expect(followupSpy.mock.calls[0][1].message).toBe('[引用要点]\n> 超时阈值调整为 30 秒 (ref: ev_sel_say)');
    expect(reviewPointsStore.getStaged('tsk_sel')).toHaveLength(0);
  } finally {
    window.getSelection = origGetSelection;
    reviewPointsStore.resetForTests();
    followupSpy.mockRestore();
    view.unmount();
  }
});

it('separates bus_read mid-turn inp_*, resolves direct followups via context inputs, jumps msg_* wakeups and attached ~detail anchors', async () => {
  reviewPointsStore.resetForTests();
  const taskId = 'tsk_anchor_fix';
  const baseTs = new Date(2026, 11, 28, 14, 0, 0).getTime();
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const att1 = {
    attemptId: 'att_a1', taskId, projectId: 'orbit', attemptNo: 1, machineId: 'mac-node', adapter: 'agy',
    triggerKind: 'initial', initiatorActorKind: 'human', state: 'succeeded',
    promptText: '初始主线提问', startedAt: baseTs, finishedAt: baseTs + 30_000,
  };
  const att2 = {
    attemptId: 'att_a2', taskId, projectId: 'orbit', attemptNo: 2, machineId: 'mac-node', adapter: 'agy',
    triggerKind: 'followup', initiatorActorKind: 'human', state: 'succeeded',
    promptText: '闲时直接追问详情\n\n[引用要点]\n> 附着明细正文片段 (ref: ev_a1_s2~detail)',
    startedAt: baseTs + 60_000, finishedAt: baseTs + 90_000,
  };
  const att3 = {
    attemptId: 'att_a3', taskId, projectId: 'orbit', attemptNo: 3, machineId: 'mac-node', adapter: 'agy',
    triggerKind: 'bus_wakeup', initiatorActorKind: 'system', busWakeReason: 'direct_message', state: 'succeeded',
    promptText: '[Bus Wakeup · direct_message]\nfrom=child msg_id=msg_wake_77\n请复核子会话结果',
    startedAt: baseTs + 120_000, finishedAt: baseTs + 140_000,
  };
  const raw1 = [
    {
      seq: 2, eventId: 'ev_a1_s1', streamId: 'att_a1', taskId, projectId: 'orbit', attemptId: 'att_a1',
      actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: baseTs + 10_000,
      payload: { source: 'bus_say', text: '收到轮中补充前先回一句' },
    },
    {
      seq: 4, eventId: 'ev_a1_s2', streamId: 'att_a1', taskId, projectId: 'orbit', attemptId: 'att_a1',
      actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: baseTs + 20_000,
      payload: {
        source: 'bus_say', replyTo: 'inp_mid',
        text: '这是跨条回引轮中补充的 Say', detail: '附着明细正文片段用于划词定位验证。', phase: 'final_answer',
      },
    },
  ];
  const raw2 = [
    {
      seq: 11, eventId: 'ev_a2_s1', streamId: 'att_a2', taskId, projectId: 'orbit', attemptId: 'att_a2',
      actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: baseTs + 65_000,
      payload: { source: 'bus_say', replyTo: 'inp_direct_2', text: '紧邻直接追问，应省略引用条。' },
    },
    {
      seq: 12, eventId: 'ev_a2_s2', streamId: 'att_a2', taskId, projectId: 'orbit', attemptId: 'att_a2',
      actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: baseTs + 75_000,
      payload: { source: 'bus_say', replyTo: 'inp_direct_2', text: '跨条回引直接追问。', phase: 'final_answer' },
    },
  ];
  const raw3 = [
    {
      seq: 21, eventId: 'ev_a3_s1', streamId: 'att_a3', taskId, projectId: 'orbit', attemptId: 'att_a3',
      actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: baseTs + 125_000,
      payload: { source: 'bus_say', replyTo: 'msg_wake_77', text: '已复核唤醒消息。', phase: 'final_answer' },
    },
  ];
  const tl = makeBaseTl({
    task: { taskId, projectId: 'orbit', title: 'Anchor Fixes' },
    attempts: [att1, att2, att3],
    inTurnInputs: [
      { inputId: 'inp_mid', attemptId: 'att_a1', body: '轮中补充约束', createdAt: baseTs + 5_000, mechanism: 'bus_read' },
    ],
    events: [
      {
        seq: 3, eventId: 'ev_bus_read_q', streamId: `task:${taskId}`, taskId, projectId: 'orbit', attemptId: 'att_a1',
        actorKind: 'agent', actorId: 'bus_read', kind: 'queue.updated', visibility: 'timeline', createdAt: baseTs + 5_000,
        payload: { action: 'dispatched', inputId: 'inp_mid', dispatchedAttemptId: 'att_a1', consumedInTurn: true },
      },
    ],
    recentAttemptRaw: { att_a1: raw1, att_a2: raw2, att_a3: raw3 },
    attemptRawComplete: { att_a1: true, att_a2: true, att_a3: true },
  });
  qc.setQueryData(['attempt-raw', 'att_a1'], raw1);
  qc.setQueryData(['attempt-raw', 'att_a2'], raw2);
  qc.setQueryData(['attempt-raw', 'att_a3'], raw3);

  const ctxSpy = vi.spyOn(api, 'getTaskContextInputs').mockResolvedValue({
    taskId,
    inputs: [
      {
        inputId: 'inp_direct_2', taskId, attemptId: 'att_a2', turnNo: 2, actorKind: 'human', actorId: 'user',
        provenance: 'human_direct', rawBody: '闲时直接追问详情', rawSha256: 'a'.repeat(64),
        parts: [], hasVerifiedHuman: true, createdAt: baseTs + 60_000,
      },
    ],
  });
  const peekSpy = vi.spyOn(api, 'peekBusMessages').mockResolvedValue({ messages: [] });
  const scrolled = [];
  const origScroll = Element.prototype.scrollIntoView;
  const origGetSelection = window.getSelection;
  Element.prototype.scrollIntoView = function () { scrolled.push(this); };

  const view = mountWithQuery(
    createElement(SessionConversation, { taskId, tl, displayOnly: false }),
    qc,
  );
  try {
    await vi.waitFor(() => {
      expect(ctxSpy).toHaveBeenCalledWith(taskId, 200);
      expect(view.container.querySelector('#turn-att_a2 .it.u[data-input-id="inp_direct_2"]')).not.toBeNull();
    });

    const midNodes = [...view.container.querySelectorAll('[data-input-id="inp_mid"]')];
    expect(midNodes).toHaveLength(1);
    expect(midNodes[0].classList.contains('u-injected')).toBe(true);
    const midQuote = view.container.querySelector('[data-event-id="ev_a1_s2"] .bubble-quote-bar');
    expect(midQuote?.querySelector('.bubble-quote-excerpt')?.textContent).toBe('轮中补充约束');
    await act(async () => midQuote.click());
    expect(scrolled.at(-1)).toBe(midNodes[0]);

    expect(view.container.querySelector('[data-event-id="ev_a2_s1"] .bubble-quote-bar')).toBeNull();
    const directQuote = view.container.querySelector('[data-event-id="ev_a2_s2"] .bubble-quote-bar');
    expect(directQuote?.querySelector('.bubble-quote-excerpt')?.textContent).toContain('闲时直接追问详情');
    await act(async () => directQuote.click());
    expect(scrolled.at(-1)).toBe(view.container.querySelector('#turn-att_a2 .it.u[data-input-id="inp_direct_2"]'));

    const msgQuote = view.container.querySelector('[data-event-id="ev_a3_s1"] .bubble-quote-bar[data-quote-ref="msg_wake_77"]');
    expect(msgQuote).not.toBeNull();
    await act(async () => msgQuote.click());
    expect(scrolled.at(-1)).toBe(view.container.querySelector('#turn-att_a3 details.wakeup-rail'));
    expect(peekSpy).not.toHaveBeenCalled();
    expect(view.container.querySelector('#turn-att_a3 .bus-reply-ref-fallback')).toBeNull();

    const attachedDetail = view.container.querySelector('#turn-att_a1 .turn-detail-card.is-attached');
    const detailTextNode = attachedDetail?.querySelector('p')?.firstChild;
    expect(detailTextNode).toBeTruthy();
    window.getSelection = () => ({
      isCollapsed: false, rangeCount: 1, toString: () => '附着明细正文片段',
      getRangeAt: () => ({
        startContainer: detailTextNode, endContainer: detailTextNode,
        getBoundingClientRect: () => ({ left: 100, top: 140, width: 80, height: 16, bottom: 156, right: 180 }),
      }),
      removeAllRanges: () => {},
    });
    await act(async () => document.dispatchEvent(new Event('selectionchange')));
    await act(async () => document.body.querySelector('.selection-quote-btn').click());
    expect(reviewPointsStore.getStaged(taskId)[0]?.sourceEventId).toBe('ev_a1_s2~detail');

    const att2RpBtn = view.container.querySelector('#turn-att_a2 [data-review-points-bar="true"] .bub-ctx-bar-head');
    await act(async () => att2RpBtn.click());
    await act(async () => view.container.querySelector('#turn-att_a2 .bub-rp-jump').click());
    expect(scrolled.at(-1)).toBe(attachedDetail);
  } finally {
    window.getSelection = origGetSelection;
    Element.prototype.scrollIntoView = origScroll;
    reviewPointsStore.resetForTests();
    ctxSpy.mockRestore();
    peekSpy.mockRestore();
    view.unmount();
  }
});

it('shows cross-midnight date divider before next-day turn when previous turn only had hidden post-midnight finish, without duplicating visible midnight crossings', () => {
  const day1Start = new Date(2026, 11, 28, 23, 58, 0).getTime();
  const day1Say = new Date(2026, 11, 28, 23, 59, 0).getTime();
  const day2HiddenDone = new Date(2026, 11, 29, 0, 1, 0).getTime();
  const day2VisibleSay = new Date(2026, 11, 29, 0, 2, 0).getTime();
  const day2NextTurn = new Date(2026, 11, 29, 6, 6, 0).getTime();

  const cases = [
    {
      name: 'hidden post-midnight Done. and finishedAt do not swallow Day 2 divider before Turn 2',
      sayTs: day1Say,
      extraRaw: [
        {
          seq: 2, eventId: 'ev_hidden_done', streamId: 'att_m1', taskId: 'tsk_mid', projectId: 'orbit', attemptId: 'att_m1',
          actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: day2HiddenDone,
          payload: { text: 'Done.', phase: 'final_answer' },
        },
      ],
      wantDay2BeforeTurn2: true,
    },
    {
      name: 'visible post-midnight bus_say emits Day 2 divider inside Turn 1 without duplicating before Turn 2',
      sayTs: day2VisibleSay,
      extraRaw: [],
      wantDay2BeforeTurn2: false,
    },
  ];

  for (const tc of cases) {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
    const att1 = {
      attemptId: 'att_m1', taskId: 'tsk_mid', projectId: 'orbit', attemptNo: 1, machineId: 'mac-node', adapter: 'agy',
      triggerKind: 'initial', initiatorActorKind: 'human', state: 'succeeded',
      promptText: '跨午夜前最后一条', startedAt: day1Start, finishedAt: day2HiddenDone,
    };
    const att2 = {
      attemptId: 'att_m2', taskId: 'tsk_mid', projectId: 'orbit', attemptNo: 2, machineId: 'mac-node', adapter: 'agy',
      triggerKind: 'followup', initiatorActorKind: 'human', state: 'succeeded',
      promptText: '次日早安继续', startedAt: day2NextTurn, finishedAt: day2NextTurn + 5_000,
    };
    const raw1 = [
      {
        seq: 1, eventId: 'ev_m1_say', streamId: 'att_m1', taskId: 'tsk_mid', projectId: 'orbit', attemptId: 'att_m1',
        actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: tc.sayTs,
        payload: { source: 'bus_say', text: '深夜回复内容', phase: 'final_answer' },
      },
      ...tc.extraRaw,
    ];
    const raw2 = [
      {
        seq: 10, eventId: 'ev_m2_say', streamId: 'att_m2', taskId: 'tsk_mid', projectId: 'orbit', attemptId: 'att_m2',
        actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: day2NextTurn + 2_000,
        payload: { source: 'bus_say', text: '早上好', phase: 'final_answer' },
      },
    ];
    const tl = makeBaseTl({
      task: { taskId: 'tsk_mid', projectId: 'orbit', title: 'Midnight Divider' },
      attempts: [att1, att2],
      recentAttemptRaw: { att_m1: raw1, att_m2: raw2 },
      attemptRawComplete: { att_m1: true, att_m2: true },
    });
    qc.setQueryData(['attempt-raw', 'att_m1'], raw1);
    qc.setQueryData(['attempt-raw', 'att_m2'], raw2);

    const view = mountWithQuery(createElement(SessionConversation, { taskId: 'tsk_mid', tl, displayOnly: true }), qc);
    try {
      const dividers = [...view.container.querySelectorAll('.tl-date-divider[role="separator"]')];
      expect(dividers.map((el) => el.textContent), tc.name).toEqual([
        formatDateDividerLabel(day1Start),
        formatDateDividerLabel(day2NextTurn),
      ]);
      const turn2El = view.container.querySelector('#turn-att_m2');
      const prevEl = turn2El?.previousElementSibling;
      if (tc.wantDay2BeforeTurn2) {
        expect(prevEl?.classList.contains('tl-date-divider'), tc.name).toBe(true);
        expect(prevEl?.textContent, tc.name).toBe(formatDateDividerLabel(day2NextTurn));
      } else {
        expect(prevEl?.classList.contains('tl-date-divider'), tc.name).toBe(false);
        expect(view.container.querySelector('#turn-att_m1 .tl-date-divider')?.textContent, tc.name).toBe(
          formatDateDividerLabel(day2VisibleSay),
        );
      }
    } finally {
      view.unmount();
    }
  }
});
