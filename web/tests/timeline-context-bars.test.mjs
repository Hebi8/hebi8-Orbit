// @vitest-environment happy-dom
globalThis.IS_REACT_ACT_ENVIRONMENT = true;
import { StrictMode, act, createElement } from 'react';
import { QueryClient } from '@tanstack/react-query';
import { expect, it, vi } from 'vitest';
import indexCss from '../src/index.css?raw';
import { PageHeader } from '../src/components/PageHeader';
import { api } from '../src/lib/api';
import { hhmm } from '../src/lib/format';
import {
  formatDateDividerLabel,
  parseStructuredHumanPrompt,
  reviewPointsStore,
} from '../src/lib/humanPromptBlocks';
import { voiceCallController } from '../src/lib/voiceCall';
import { LIVE_SAY_PACE_MS } from '../src/session/liveSayPacer';
import { SessionConversation } from '../src/session/SessionConversation';
import { SessionPage } from '../src/session/SessionPage';
import { findHighestVisibleReadAnchor, findLatestReadAnchorInStage } from '../src/session/useSessionScrollMemory';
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

it('unifies .qb .bub solid styling with .ub (zero dashed border, zero .qb-foot height, floating micro-capsule) and transitions ✓ -> ✓✓ cleanly', async () => {
  const seenSpy = vi.spyOn(api, 'markTasksSeen').mockResolvedValue({ updated: [] });
  const styleEl = document.createElement('style');
  styleEl.textContent = indexCss.replace(/^@import[^\n]*\n/gm, '');
  document.head.appendChild(styleEl);

  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const att1 = {
    attemptId: 'att_solid_1',
    taskId: 'tsk_solid',
    projectId: 'orbit',
    attemptNo: 1,
    machineId: 'mac-node',
    adapter: 'agy',
    triggerKind: 'initial',
    initiatorActorKind: 'human',
    state: 'running',
    promptText: '已上屏消费的首条消息',
    startedAt: 1_700_000_001_000,
  };
  const pendingQueued = {
    inputId: 'inp_solid_q1',
    taskId: 'tsk_solid',
    projectId: 'orbit',
    kind: 'followup',
    source: 'human',
    body: '待注入的排队消息',
    payload: { mode: 'inject' },
    position: 1,
    state: 'queued',
    createdAt: 1_700_000_005_000,
    updatedAt: 1_700_000_005_000,
  };

  const tlPending = makeBaseTl({
    task: { taskId: 'tsk_solid', projectId: 'orbit', state: 'running', activeAttemptId: 'att_solid_1' },
    attempts: [att1],
    pendingInputs: [pendingQueued],
    recentAttemptRaw: { att_solid_1: [] },
  });
  qc.setQueryData(['attempt-raw', 'att_solid_1'], []);

  const view = mountWithQuery(
    createElement(SessionConversation, { taskId: 'tsk_solid', tl: tlPending, displayOnly: false }),
    qc,
  );
  document.body.appendChild(view.container);
  try {
    const ub = view.container.querySelector('.it.u .ub');
    const qb = view.container.querySelector('.qb[data-pending-input-id="inp_solid_q1"]');
    const qbBub = qb?.querySelector('.bub');
    expect(ub).not.toBeNull();
    expect(qbBub).not.toBeNull();

    const ubCs = window.getComputedStyle(ub);
    const qbCs = window.getComputedStyle(qbBub);
    const rootStyle = window.getComputedStyle(document.documentElement);
    expect(qbCs.borderTopStyle).toBe('none');
    expect(qbCs.borderTopStyle).toBe(ubCs.borderTopStyle);
    const qbBg = qbCs.backgroundColor || qbCs.getPropertyValue('background').trim();
    const ubBg = ubCs.backgroundColor || ubCs.getPropertyValue('background').trim();
    expect(qbBg).toBe(rootStyle.getPropertyValue('--user-bubble').trim());
    expect(qbBg).toBe(ubBg);
    expect(qbCs.color).toBe(rootStyle.getPropertyValue('--fg').trim());
    expect(qbCs.color).toBe(ubCs.color);
    expect(qbCs.borderRadius).toBe(ubCs.borderRadius);
    expect(qbCs.padding).toBe(ubCs.padding);

    // Zero .qb-foot / .qb-note flow row below the bubble; hover actions float with position: absolute.
    expect(qb.querySelector('.qb-foot')).toBeNull();
    expect(qb.querySelector('.qb-note')).toBeNull();
    const floatActs = qb.querySelector('.qb-float-acts');
    expect(floatActs).not.toBeNull();
    expect(window.getComputedStyle(floatActs).position).toBe('absolute');
    expect(floatActs.querySelector('.qa.interrupt-now')?.textContent).toContain('立即打断');
    expect(floatActs.querySelector('button[title="编辑"]')).not.toBeNull();
    expect(floatActs.querySelector('button[title="撤回"]')).not.toBeNull();

    // Pending bubble displays single tick (`sent`) with soft `--faint` color; consumed `.ub` displays double tick (`read`).
    const sentTick = qbBub.querySelector('[data-read-receipt="sent"]');
    const readTick = ub.querySelector('[data-read-receipt="read"]');
    expect(sentTick).not.toBeNull();
    expect(readTick).not.toBeNull();
    expect(sentTick.querySelectorAll('path')).toHaveLength(1);
    expect(readTick.querySelectorAll('path')).toHaveLength(2);
    const rootFaint = window.getComputedStyle(document.documentElement).getPropertyValue('--faint').trim();
    const rootAccent = window.getComputedStyle(document.documentElement).getPropertyValue('--accent').trim();
    expect(window.getComputedStyle(sentTick).color).toBe(rootFaint);
    expect(window.getComputedStyle(readTick).color).toBe(rootAccent);
    expect(rootFaint).not.toBe(rootAccent);

    // Consume pending input in-turn -> `.qb` disappears and `.it.u` renders with double tick `✓✓` (`read`).
    const tlConsumed = makeBaseTl({
      task: { taskId: 'tsk_solid', projectId: 'orbit', state: 'running', activeAttemptId: 'att_solid_1' },
      attempts: [att1],
      pendingInputs: [],
      inTurnInputs: [
        {
          inputId: 'inp_solid_q1',
          attemptId: 'att_solid_1',
          seq: 5,
          body: '待注入的排队消息',
          createdAt: 1_700_000_005_000,
          mechanism: 'bus_read',
        },
      ],
      recentAttemptRaw: { att_solid_1: [] },
    });
    view.rerender(createElement(SessionConversation, { taskId: 'tsk_solid', tl: tlConsumed, displayOnly: false }));

    expect(view.container.querySelector('.qb')).toBeNull();
    const injectedBubble = view.container.querySelector('[data-input-id="inp_solid_q1"] .ub');
    expect(injectedBubble).not.toBeNull();
    expect(injectedBubble.querySelector('[data-read-receipt="read"]')?.querySelectorAll('path')).toHaveLength(2);
  } finally {
    seenSpy.mockRestore();
    view.unmount();
    view.container.remove();
    qc.clear();
    styleEl.remove();
  }
});

it('renders Telegram-style zero-layout-shift typing micro-slot and PageHeader subtitle status with 0px bubble jump across live & tool transitions', async () => {
  const styleEl = document.createElement('style');
  styleEl.textContent = indexCss.replace(/^@import[^\n]*\n/gm, '');
  document.head.appendChild(styleEl);

  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const inspectSpy = vi.fn();
  const typingChanges = [];
  const baseAttempt = {
    attemptId: 'att_zls_1',
    taskId: 'tsk_zls',
    projectId: '_pa',
    attemptNo: 1,
    machineId: 'mac-node',
    adapter: 'agy',
    triggerKind: 'followup',
    initiatorActorKind: 'human',
    state: 'succeeded',
    promptText: '帮我查一下网关状态',
    startedAt: 1_700_000_010_000,
    finishedAt: 1_700_000_015_000,
  };
  const initialSay = {
    seq: 1,
    eventId: 'ev_zls_say1',
    streamId: 'att_zls_1',
    taskId: 'tsk_zls',
    projectId: '_pa',
    attemptId: 'att_zls_1',
    actorKind: 'agent',
    actorId: 'agy',
    kind: 'acp.message_batch',
    visibility: 'raw_acp',
    createdAt: 1_700_000_011_000,
    payload: { source: 'bus_say', text: '收到，马上核对网关日志。' },
  };
  qc.setQueryData(['attempt-raw', 'att_zls_1'], [initialSay]);

  const makeZlsTl = (liveState, extraAttempts = []) =>
    makeBaseTl({
      task: {
        taskId: 'tsk_zls',
        projectId: '_pa',
        title: 'Hebi8',
        state: liveState ? 'running' : 'done',
        activeAttemptId: liveState ? (extraAttempts[0]?.attemptId ?? 'att_zls_1') : undefined,
      },
      attempts: [
        {
          ...baseAttempt,
          state: liveState && extraAttempts.length === 0 ? 'running' : 'succeeded',
          finishedAt: liveState && extraAttempts.length === 0 ? undefined : 1_700_000_015_000,
        },
        ...extraAttempts,
      ],
      recentAttemptRaw: { att_zls_1: [initialSay] },
    });

  const renderPage = (tl, headerTyping) =>
    createElement(
      'div',
      null,
      createElement(PageHeader, {
        breadcrumb: [{ label: 'Hebi8' }],
        subtitle: createElement('span', null, 'Worktree'),
        typingStatus: headerTyping,
      }),
      createElement(SessionConversation, {
        taskId: 'tsk_zls',
        tl,
        displayOnly: true,
        onInspectRun: inspectSpy,
        onTypingStatusChange: (s) => typingChanges.push(s),
      }),
    );

  const view = mountWithQuery(renderPage(makeZlsTl(false), null), qc);
  document.body.appendChild(view.container);
  try {
    const slot = view.container.querySelector('.say-typing-slot');
    expect(slot).not.toBeNull();
    expect(window.getComputedStyle(slot).position).toBe('absolute');
    expect(window.getComputedStyle(slot).height).toBe('0px');
    expect(slot.getAttribute('data-typing-active')).toBe('false');

    const turnEl = view.container.querySelector('#turn-att_zls_1');
    const sayEl = view.container.querySelector('[data-event-id="ev_zls_say1"]');
    const baselineChildCount = turnEl.children.length;
    const baselineOffsetTop = sayEl.offsetTop;

    // Switch attempt to live + active tool step -> zero `.say-msg.is-typing` or `.it.running` added to `.turn` flow!
    const toolEv = {
      seq: 2,
      eventId: 'ev_zls_tc1',
      streamId: 'att_zls_1',
      taskId: 'tsk_zls',
      projectId: '_pa',
      attemptId: 'att_zls_1',
      actorKind: 'agent',
      actorId: 'agy',
      kind: 'acp.tool_call',
      visibility: 'raw_acp',
      createdAt: 1_700_000_012_000,
      payload: { toolCallId: 'tc_1', name: 'read_file', title: 'internal/hub/server.go', status: 'in_progress' },
    };
    await act(async () => {
      qc.setQueryData(['attempt-raw', 'att_zls_1'], [initialSay, toolEv]);
    });
    view.rerender(renderPage(makeZlsTl(true), typingChanges.at(-1) ?? '正在输入…'));

    expect(view.container.querySelector('.say-msg.is-typing')).toBeNull();
    expect(view.container.querySelector('.it.running')).toBeNull();
    expect(turnEl.children.length).toBe(baselineChildCount);
    expect(sayEl.offsetTop).toBe(baselineOffsetTop);
    expect(slot.getAttribute('data-typing-active')).toBe('true');
    expect(slot.querySelector('[data-typing-indicator="true"]')?.textContent).toContain('正在输入…');
    expect(view.container.querySelector('[data-topbar-typing="true"]')?.textContent).toContain('正在输入…');

    // Bubble-less live PA turn exposes `查看运行` directly inside the zero-layout-shift typing pill.
    const att2 = {
      attemptId: 'att_zls_2',
      taskId: 'tsk_zls',
      projectId: '_pa',
      attemptNo: 2,
      machineId: 'mac-node',
      adapter: 'agy',
      triggerKind: 'followup',
      initiatorActorKind: 'human',
      state: 'running',
      promptText: '再看一下 runner',
      startedAt: 1_700_000_020_000,
    };
    await act(async () => {
      qc.setQueryData(['attempt-raw', 'att_zls_2'], [{ ...toolEv, attemptId: 'att_zls_2', seq: 10, eventId: 'ev_zls_tc2' }]);
    });
    view.rerender(renderPage(makeZlsTl(true, [att2]), '正在输入…'));

    const slotInspectBtn = view.container.querySelector('.say-typing-pill button.pa-run-btn');
    expect(slotInspectBtn?.textContent).toBe('查看运行');
    await act(async () => {
      slotInspectBtn.click();
    });
    expect(inspectSpy).toHaveBeenCalledWith('att_zls_2');

    // Entering `waiting_approval` on a bubble-less PA turn stops the typing animation while preserving `.pa-run-btn` in `.pa-run-meta`!
    inspectSpy.mockClear();
    view.rerender(renderPage(makeZlsTl(true, [{ ...att2, state: 'waiting_approval' }]), null));
    expect(slot.getAttribute('data-typing-active')).toBe('false');
    const pausedInspectBtn = view.container.querySelector('#turn-att_zls_2 .pa-run-meta button.pa-run-btn');
    expect(pausedInspectBtn?.textContent).toBe('查看运行');
    await act(async () => {
      pausedInspectBtn.click();
    });
    expect(inspectSpy).toHaveBeenCalledWith('att_zls_2');

    // Mounting full `SessionPage` directly onto a pre-cached running timeline preserves topbar `[data-topbar-typing="true"]` on mount!
    const cachedTl = makeBaseTl({
      task: {
        taskId: 'tsk_cached_live',
        projectId: 'orbit',
        title: 'Cached Running Session',
        state: 'running',
        activeAttemptId: 'att_cached_1',
      },
      attempts: [
        {
          attemptId: 'att_cached_1',
          taskId: 'tsk_cached_live',
          projectId: 'orbit',
          attemptNo: 1,
          machineId: 'mac-node',
          adapter: 'agy',
          triggerKind: 'initial',
          initiatorActorKind: 'human',
          state: 'running',
          promptText: '检查运行态顶栏',
          startedAt: 1_700_000_030_000,
        },
      ],
      recentAttemptRaw: { att_cached_1: [] },
    });
    const seenSpy = vi.spyOn(api, 'markTasksSeen').mockResolvedValue({ updated: [] });
    const childrenSpy = vi.spyOn(api, 'listChildren').mockResolvedValue({ children: [] });
    const tlSpy = vi.spyOn(api, 'getTaskTimeline').mockResolvedValue(cachedTl);
    const sugSpy = vi.spyOn(api, 'getProjectSuggestions').mockResolvedValue({ files: [], skills: [], commands: [] });
    qc.setQueryData(['task-timeline', 'tsk_cached_live'], cachedTl);
    qc.setQueryData(['attempt-raw', 'att_cached_1'], []);
    const boot = {
      workspaceName: 'Orbit',
      snapshotSeq: 10,
      projects: [{ projectId: 'orbit', displayName: 'Orbit', defaultAdapter: 'agy', defaultCapability: 'code', anchors: {}, parts: [] }],
      machines: [{ machineId: 'mac-node', hostname: 'mac-node', status: 'online', capabilities: ['code'], agents: [], resources: {}, updatedAt: 1000 }],
      activeTasks: [cachedTl.task],
      openInboxItems: [],
      paThreads: [],
      paState: {},
      setup: { needsOnboarding: false, currentMachineId: 'mac-node' },
    };
    const pageView = mountWithQuery(createElement(SessionPage, { boot, taskId: 'tsk_cached_live' }), qc);
    try {
      expect(pageView.container.querySelector('.say-typing-slot')?.getAttribute('data-typing-active')).toBe('true');
      expect(pageView.container.querySelector('[data-topbar-typing="true"]')?.textContent).toContain('正在输入…');
    } finally {
      pageView.unmount();
      sugSpy.mockRestore();
      tlSpy.mockRestore();
      childrenSpy.mockRestore();
      seenSpy.mockRestore();
    }

    // Transition back to idle -> typing slot clears cleanly with 0px shift on rendered bubbles.
    view.rerender(renderPage(makeZlsTl(false), null));
    expect(slot.getAttribute('data-typing-active')).toBe('false');
    expect(sayEl.offsetTop).toBe(baselineOffsetTop);
  } finally {
    view.unmount();
    view.container.remove();
    qc.clear();
    styleEl.remove();
  }
});

it('paces live bus_say(items=[...]) and rapid consecutive bus_say bubbles at 1300ms while rendering historical snapshots in 0ms and flushing immediately on new input or Detail', async () => {
  const seenSpy = vi.spyOn(api, 'markTasksSeen').mockResolvedValue({ updated: [] });
  vi.useFakeTimers();
  vi.setSystemTime(new Date(1_700_000_100_000));

  const mkSay = (attemptId, seq, eventId, text, extraPayload = {}) => ({
    seq,
    eventId,
    streamId: attemptId,
    taskId: 'tsk_pace',
    projectId: 'orbit',
    attemptId,
    actorKind: 'agent',
    actorId: 'agy',
    kind: 'acp.message_batch',
    visibility: 'raw_acp',
    createdAt: 1_700_000_100_000 + seq * 100,
    payload: { source: 'bus_say', text, ...extraPayload },
  });

  // 1. Historical / initial snapshot bubbles present at mount render 100% immediately at 0ms.
  const qcHist = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const histRaw = [
    mkSay('att_hist', 1, 'ev_h1', '历史短句一'),
    mkSay('att_hist', 2, 'ev_h2', '历史短句二'),
    mkSay('att_hist', 3, 'ev_h3', '历史短句三', { phase: 'final_answer' }),
  ];
  qcHist.setQueryData(['attempt-raw', 'att_hist'], histRaw);
  const histTl = makeBaseTl({
    task: { taskId: 'tsk_pace', projectId: 'orbit', state: 'done' },
    attempts: [
      {
        attemptId: 'att_hist',
        taskId: 'tsk_pace',
        projectId: 'orbit',
        attemptNo: 1,
        machineId: 'mac-node',
        adapter: 'agy',
        triggerKind: 'initial',
        initiatorActorKind: 'human',
        state: 'succeeded',
        promptText: '汇报进度',
        startedAt: 1_700_000_090_000,
        finishedAt: 1_700_000_095_000,
      },
    ],
    recentAttemptRaw: { att_hist: histRaw },
  });
  const histView = mountWithQuery(
    createElement(SessionConversation, { taskId: 'tsk_pace', tl: histTl, displayOnly: true }),
    qcHist,
  );
  expect([...histView.container.querySelectorAll('.bus-reply-seg')].map((n) => n.textContent)).toEqual([
    expect.stringContaining('历史短句一'),
    expect.stringContaining('历史短句二'),
    expect.stringContaining('历史短句三'),
  ]);
  expect(histView.container.querySelector('.say-typing-slot')?.getAttribute('data-typing-active')).toBe('false');
  histView.unmount();
  qcHist.clear();

  // 2. Live 3-item burst paces #1 at 0ms, #2 at +1300ms, #3 at +2600ms (even if turn closes at +100ms),
  //    keeping TG typing indicator lit in gaps and aligning DOM `[data-read-seq]` & Voice TTS queue.
  const qcLive = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const observeSpy = vi.spyOn(voiceCallController, 'observeBusReplies');
  voiceCallController.setTestHooks({
    previewMode: true,
    hasMicSupport: () => true,
    playEarcon: () => {},
  });
  const unregVoice = voiceCallController.registerTarget({
    scopeKey: 'call:tsk_pace',
    taskId: 'tsk_pace',
    isBusy: () => true,
    onSubmitUtterance: () => {},
  });

  const liveAtt = {
    attemptId: 'att_live',
    taskId: 'tsk_pace',
    projectId: 'orbit',
    attemptNo: 1,
    machineId: 'mac-node',
    adapter: 'agy',
    triggerKind: 'initial',
    initiatorActorKind: 'human',
    state: 'running',
    promptText: '开始检查',
    startedAt: 1_700_000_100_000,
  };
  qcLive.setQueryData(['attempt-raw', 'att_live'], []);
  const makeLiveTl = (attOverrides = {}, tlOverrides = {}) =>
    makeBaseTl({
      task: {
        taskId: 'tsk_pace',
        projectId: 'orbit',
        state: attOverrides.state === 'succeeded' ? 'done' : 'running',
        activeAttemptId: attOverrides.state === 'succeeded' ? undefined : 'att_live',
      },
      attempts: [{ ...liveAtt, ...attOverrides }],
      recentAttemptRaw: { att_live: qcLive.getQueryData(['attempt-raw', 'att_live']) ?? [] },
      ...tlOverrides,
    });

  const liveView = mountWithQuery(
    createElement(SessionConversation, { taskId: 'tsk_pace', tl: makeLiveTl(), displayOnly: false }),
    qcLive,
  );
  try {
    await act(async () => {
      await voiceCallController.start('call:tsk_pace', [], 0);
    });
    observeSpy.mockClear();

    const burst = [
      mkSay('att_live', 11, 'ev_p1', '第一条立即上屏'),
      mkSay('att_live', 12, 'ev_p2', '第二条间隔一秒三'),
      mkSay('att_live', 13, 'ev_p3', '第三条收尾完成', { phase: 'final_answer' }),
    ];
    await act(async () => {
      qcLive.setQueryData(['attempt-raw', 'att_live'], burst);
    });
    // Attempt transitions to succeeded 100ms later while #2 and #3 are still playing out!
    await act(async () => {
      await vi.advanceTimersByTimeAsync(100);
    });
    liveView.rerender(
      createElement(SessionConversation, {
        taskId: 'tsk_pace',
        tl: makeLiveTl({ state: 'succeeded', finishedAt: 1_700_000_100_100 }),
        displayOnly: false,
      }),
    );

    const stage = liveView.container.querySelector('.stage');
    expect([...liveView.container.querySelectorAll('.bus-reply-seg')]).toHaveLength(1);
    expect(liveView.container.textContent).toContain('第一条立即上屏');
    expect(liveView.container.textContent).not.toContain('第二条间隔一秒三');
    expect(liveView.container.querySelector('.say-typing-slot')?.getAttribute('data-typing-active')).toBe('true');
    expect(findLatestReadAnchorInStage(stage)?.seq).toBe(11);
    expect(observeSpy.mock.calls.length).toBeGreaterThan(0);
    for (const [, candidates] of observeSpy.mock.calls) {
      expect(candidates.map((c) => c.eventId)).toEqual(['ev_p1']);
    }

    // At +1250ms total (< 1300ms): still only #1 visible.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1150);
    });
    expect([...liveView.container.querySelectorAll('.bus-reply-seg')]).toHaveLength(1);

    // At +1300ms total: #2 reveals; typing indicator stays lit for #3; read-seq & Voice TTS advance to 12.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(60);
    });
    expect([...liveView.container.querySelectorAll('.bus-reply-seg')]).toHaveLength(2);
    expect(liveView.container.textContent).toContain('第二条间隔一秒三');
    expect(liveView.container.textContent).not.toContain('第三条收尾完成');
    expect(liveView.container.querySelector('.say-typing-slot')?.getAttribute('data-typing-active')).toBe('true');
    expect(findLatestReadAnchorInStage(stage)?.seq).toBe(12);
    expect(observeSpy.mock.calls.at(-1)?.[1].map((c) => c.eventId)).toEqual(['ev_p1', 'ev_p2']);

    // At +2600ms total: #3 reveals; typing indicator turns off; single avatar sits on final bubble #3.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(LIVE_SAY_PACE_MS);
    });
    const revealed3 = [...liveView.container.querySelectorAll('.bus-reply-seg')];
    expect(revealed3).toHaveLength(3);
    expect(liveView.container.textContent).toContain('第三条收尾完成');
    expect(liveView.container.querySelector('.say-typing-slot')?.getAttribute('data-typing-active')).toBe('false');
    expect(findLatestReadAnchorInStage(stage)?.seq).toBe(13);
    expect(findHighestVisibleReadAnchor(stage)).toBeNull(); // happy-dom zero rect unless mocked; DOM seq is 13
    expect(observeSpy.mock.calls.at(-1)?.[1].map((c) => c.eventId)).toEqual(['ev_p1', 'ev_p2', 'ev_p3']);
    expect(liveView.container.querySelectorAll('.bus-reply-seg .say-gutter-avatar')).toHaveLength(1);

    // 3. Immediate flush on new human input mid-pacing (zero out-of-order / zero swallowed bubbles).
    await act(async () => {
      await vi.advanceTimersByTimeAsync(2000);
    });
    liveView.rerender(
      createElement(SessionConversation, { taskId: 'tsk_pace', tl: makeLiveTl({ state: 'running' }), displayOnly: false }),
    );
    const burst2 = [
      ...burst,
      mkSay('att_live', 21, 'ev_f1', '追加第一句'),
      mkSay('att_live', 22, 'ev_f2', '追加第二句待冲刷'),
      mkSay('att_live', 23, 'ev_f3', '追加第三句待冲刷'),
    ];
    await act(async () => {
      qcLive.setQueryData(['attempt-raw', 'att_live'], burst2);
    });
    expect(liveView.container.textContent).toContain('追加第一句');
    expect(liveView.container.textContent).not.toContain('追加第二句待冲刷');

    // User injects a new message 200ms later -> #2 and #3 flush IMMEDIATELY above the user's injected input!
    await act(async () => {
      await vi.advanceTimersByTimeAsync(200);
    });
    liveView.rerender(
      createElement(SessionConversation, {
        taskId: 'tsk_pace',
        tl: makeLiveTl(
          { state: 'running' },
          {
            inTurnInputs: [
              { inputId: 'inp_flush_now', attemptId: 'att_live', seq: 24, body: '用户中途插话', createdAt: 1_700_000_110_000 },
            ],
          },
        ),
        displayOnly: false,
      }),
    );
    expect(liveView.container.textContent).toContain('追加第二句待冲刷');
    expect(liveView.container.textContent).toContain('追加第三句待冲刷');
    const orderedItems = [...liveView.container.querySelectorAll('#turn-att_live .bus-reply-seg, #turn-att_live [data-input-id="inp_flush_now"]')];
    expect(orderedItems.at(-1)?.getAttribute('data-input-id')).toBe('inp_flush_now');

    // 4. Immediate flush when concluding streaming Detail (`msg`) begins mid-pacing.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(2000);
    });
    const burst3 = [
      ...burst2,
      mkSay('att_live', 31, 'ev_d1', '流式前短句一'),
      mkSay('att_live', 32, 'ev_d2', '流式前短句二待冲刷'),
    ];
    await act(async () => {
      qcLive.setQueryData(['attempt-raw', 'att_live'], burst3);
    });
    expect(liveView.container.textContent).toContain('流式前短句一');
    expect(liveView.container.textContent).not.toContain('流式前短句二待冲刷');

    const detailChunk = {
      seq: 33,
      eventId: 'ev_detail_stream',
      streamId: 'att_live',
      taskId: 'tsk_pace',
      projectId: 'orbit',
      attemptId: 'att_live',
      actorKind: 'agent',
      actorId: 'agy',
      kind: 'acp.message_batch',
      visibility: 'raw_acp',
      createdAt: 1_700_000_115_000,
      payload: { text: '### 终局流式详情报告\n\n完整统计表格已就绪。', phase: 'final_answer' },
    };
    await act(async () => {
      qcLive.setQueryData(['attempt-raw', 'att_live'], [...burst3, detailChunk]);
    });
    expect(liveView.container.textContent).toContain('流式前短句二待冲刷');
    expect(liveView.container.textContent).toContain('终局流式详情报告');
    const detailAndSays = [...liveView.container.querySelectorAll('#turn-att_live .bus-reply-seg, #turn-att_live [data-detail-surface="true"]')];
    expect(detailAndSays.at(-1)?.getAttribute('data-detail-surface')).toBe('true');

    // 5. Same-snapshot `new Say #3 + new pendingInput` flushes BOTH previously queued #2 AND newly arrived #3 immediately,
    //    and a subsequent new attempt resets `lastRevealAt` so its 1st Say reveals at 0ms even <1.3s later.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(2000);
    });
    const prePending = [
      ...burst3,
      detailChunk,
      mkSay('att_live', 41, 'ev_sp1', '同批冲刷一'),
      mkSay('att_live', 42, 'ev_sp2', '同批冲刷二排队中'),
    ];
    await act(async () => {
      qcLive.setQueryData(['attempt-raw', 'att_live'], prePending);
    });
    expect(liveView.container.textContent).toContain('同批冲刷一');
    expect(liveView.container.textContent).not.toContain('同批冲刷二排队中');

    // 200ms later: `ev_sp3` AND a new pendingInput arrive in the exact same batched React render!
    await act(async () => {
      await vi.advanceTimersByTimeAsync(200);
    });
    act(() => {
      qcLive.setQueryData(['attempt-raw', 'att_live'], [
        ...prePending,
        mkSay('att_live', 43, 'ev_sp3', '同批冲刷三与待发送同帧抵达'),
      ]);
      liveView.rerender(
        createElement(SessionConversation, {
          taskId: 'tsk_pace',
          tl: makeLiveTl(
            { state: 'succeeded', finishedAt: 1_700_000_120_100 },
            {
              pendingInputs: [
                {
                  inputId: 'inp_same_frame',
                  taskId: 'tsk_pace',
                  projectId: 'orbit',
                  kind: 'followup',
                  source: 'human',
                  body: '同帧排队消息',
                  payload: { mode: 'queue' },
                  position: 1,
                  state: 'queued',
                  createdAt: 1_700_000_120_000,
                  updatedAt: 1_700_000_120_000,
                },
              ],
            },
          ),
          displayOnly: false,
        }),
      );
    });
    expect(liveView.container.textContent).toContain('同批冲刷二排队中');
    expect(liveView.container.textContent).toContain('同批冲刷三与待发送同帧抵达');
    expect(liveView.container.querySelector('.say-typing-slot')?.getAttribute('data-typing-active')).toBe('false');

    // 400ms later (< 1300ms!): Attempt 2 starts and emits its 1st Say -> must reveal immediately at 0ms!
    await act(async () => {
      await vi.advanceTimersByTimeAsync(400);
      qcLive.setQueryData(['attempt-raw', 'att_live_2'], [mkSay('att_live_2', 51, 'ev_a2_first', '新一轮首句零延迟')]);
    });
    const att2New = {
      ...liveAtt,
      attemptId: 'att_live_2',
      attemptNo: 2,
      promptText: '开启第二轮',
      startedAt: 1_700_000_121_000,
    };
    liveView.rerender(
      createElement(SessionConversation, {
        taskId: 'tsk_pace',
        tl: makeBaseTl({
          task: { taskId: 'tsk_pace', projectId: 'orbit', state: 'running', activeAttemptId: 'att_live_2' },
          attempts: [{ ...liveAtt, state: 'succeeded', finishedAt: 1_700_000_120_500 }, att2New],
          recentAttemptRaw: {
            att_live: qcLive.getQueryData(['attempt-raw', 'att_live']) ?? [],
            att_live_2: qcLive.getQueryData(['attempt-raw', 'att_live_2']) ?? [],
          },
        }),
        displayOnly: false,
      }),
    );
    expect(liveView.container.textContent).toContain('新一轮首句零延迟');
  } finally {
    voiceCallController.stop();
    unregVoice();
    observeSpy.mockRestore();
    seenSpy.mockRestore();
    liveView.unmount();
    qcLive.clear();
    vi.useRealTimers();
  }
});

it('reveals hydrated/reloaded/terminal bus_say at 0ms, hides editOf of paced Say from Voice TTS, survives StrictMode, and falls back to task.goal for initial quote excerpts', async () => {
  const seenSpy = vi.spyOn(api, 'markTasksSeen').mockResolvedValue({ updated: [] });
  vi.useFakeTimers();
  vi.setSystemTime(new Date(1_700_000_200_000));

  const mkSay = (attemptId, seq, eventId, text, extraPayload = {}) => ({
    seq,
    eventId,
    streamId: attemptId,
    taskId: 'tsk_hyd',
    projectId: 'orbit',
    attemptId,
    actorKind: 'agent',
    actorId: 'agy',
    kind: 'acp.message_batch',
    visibility: 'raw_acp',
    createdAt: 1_700_000_200_000 + seq * 100,
    payload: { source: 'bus_say', text, ...extraPayload },
  });

  // 1. displayOnly=true placeholder (stale running, empty raw) -> real terminal succeeded timeline reveals all 3 at 0ms.
  const qcPh = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const phAtt = {
    attemptId: 'att_ph', taskId: 'tsk_hyd', projectId: 'orbit', attemptNo: 1, machineId: 'mac-node', adapter: 'agy',
    triggerKind: 'initial', initiatorActorKind: 'human', state: 'running', promptText: '', startedAt: 1_700_000_190_000,
  };
  const hist3 = [
    mkSay('att_ph', 1, 'ev_r1', '重连前第一句'),
    mkSay('att_ph', 2, 'ev_r2', '重连前第二句'),
    mkSay('att_ph', 3, 'ev_r3', '重连前第三句', { replyTo: 'att_ph', phase: 'final_answer' }),
  ];
  const phView = mountWithQuery(
    createElement(SessionConversation, {
      taskId: 'tsk_hyd',
      tl: makeBaseTl({
        task: { taskId: 'tsk_hyd', goal: '初始目标文本回退验证', state: 'running', activeAttemptId: 'att_ph' },
        attempts: [phAtt],
      }),
      displayOnly: true,
    }),
    qcPh,
  );
  qcPh.setQueryData(['attempt-raw', 'att_ph'], hist3);
  phView.rerender(
    createElement(SessionConversation, {
      taskId: 'tsk_hyd',
      tl: makeBaseTl({
        task: { taskId: 'tsk_hyd', goal: '初始目标文本回退验证', state: 'done' },
        attempts: [{ ...phAtt, state: 'succeeded', finishedAt: 1_700_000_195_000 }],
        recentAttemptRaw: { att_ph: hist3 },
        attemptRawComplete: { att_ph: true },
      }),
      displayOnly: false,
    }),
  );
  expect([...phView.container.querySelectorAll('.bus-reply-seg')]).toHaveLength(3);
  // Also verifies initial attempt empty promptText falls back to tl.task.goal in TimelineQuoteIndex!
  expect(
    phView.container.querySelector('[data-event-id="ev_r3"] .bubble-quote-excerpt')?.textContent,
  ).toContain('初始目标文本回退验证');
  phView.unmount();
  qcPh.clear();

  // 2. Cold reload of a LIVE attempt while attempt-raw is still unloaded (fetching) -> once initial raw resolves,
  //    existing 3 bubbles reveal at 0ms; only a subsequent live burst paces, and editOf targeting a hidden Say
  //    is filtered out of VoiceCallControls TTS until reveal. Also runs inside React <StrictMode> to verify
  //    double-renders never swallow pendingInput flushes!
  const qcStrict = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const rawResolvers = [];
  const rawReloadSpy = vi.spyOn(api, 'getAttemptRaw').mockImplementation(
    () =>
      new Promise((resolve) => {
        rawResolvers.push(resolve);
      }),
  );
  const observeSpy = vi.spyOn(voiceCallController, 'observeBusReplies');
  voiceCallController.setTestHooks({ previewMode: true, hasMicSupport: () => true, playEarcon: () => {} });
  const unreg = voiceCallController.registerTarget({
    scopeKey: 'call:tsk_hyd', taskId: 'tsk_hyd', isBusy: () => true, onSubmitUtterance: () => {},
  });
  const liveAtt = {
    attemptId: 'att_reload_live', taskId: 'tsk_hyd', projectId: 'orbit', attemptNo: 1, machineId: 'mac-node', adapter: 'agy',
    triggerKind: 'initial', initiatorActorKind: 'human', state: 'running', promptText: '继续巡检', startedAt: 1_700_000_200_000,
  };
  const makeReloadTl = (overrides = {}) =>
    makeBaseTl({
      task: { taskId: 'tsk_hyd', projectId: 'orbit', state: 'running', activeAttemptId: 'att_reload_live' },
      attempts: [liveAtt],
      ...overrides,
    });
  const strictView = mountWithQuery(
    createElement(StrictMode, null, createElement(SessionConversation, { taskId: 'tsk_hyd', tl: makeReloadTl(), displayOnly: false })),
    qcStrict,
  );
  try {
    await act(async () => {
      await voiceCallController.start('call:tsk_hyd', [], 0);
    });
    const initial3 = [
      mkSay('att_reload_live', 1, 'ev_i1', '刷新前第一条'),
      mkSay('att_reload_live', 2, 'ev_i2', '刷新前第二条'),
      mkSay('att_reload_live', 3, 'ev_i3', '刷新前第三条'),
    ];
    await act(async () => {
      while (rawResolvers.length > 0) {
        rawResolvers.shift()({ attemptId: 'att_reload_live', events: initial3, hasMore: false });
      }
      await vi.advanceTimersByTimeAsync(10);
    });
    // All 3 historical bubbles from the initial raw hydration MUST appear immediately at 0ms!
    expect([...strictView.container.querySelectorAll('.bus-reply-seg')]).toHaveLength(3);

    // Now a genuinely new 2-item burst + editOf on the hidden 2nd item arrives live -> #2 & its editOf stay hidden from Voice TTS.
    observeSpy.mockClear();
    const withBurst = [
      ...initial3,
      mkSay('att_reload_live', 4, 'ev_n1', '新增第一条立即出'),
      mkSay('att_reload_live', 5, 'ev_n2', '新增第二条待节拍'),
      mkSay('att_reload_live', 6, 'ev_n2_rev', '新增第二条修订版', { editOf: 'ev_n2' }),
    ];
    await act(async () => {
      qcStrict.setQueryData(['attempt-raw', 'att_reload_live'], withBurst);
    });
    expect([...strictView.container.querySelectorAll('.bus-reply-seg')]).toHaveLength(4);
    expect(strictView.container.textContent).not.toContain('新增第二条修订版');
    for (const [, candidates] of observeSpy.mock.calls) {
      expect(candidates.some((c) => c.eventId === 'ev_n2' || c.eventId === 'ev_n2_rev')).toBe(false);
    }

    // New pendingInput under StrictMode flushes ev_n2 immediately with revised text (never swallowed by double-render!).
    strictView.rerender(
      createElement(
        StrictMode,
        null,
        createElement(SessionConversation, {
          taskId: 'tsk_hyd',
          tl: makeReloadTl({
            pendingInputs: [
              {
                inputId: 'inp_strict_flush', taskId: 'tsk_hyd', projectId: 'orbit', kind: 'followup', source: 'human',
                body: '严格模式冲刷', payload: { mode: 'inject' }, position: 1, state: 'queued',
                createdAt: 1_700_000_201_000, updatedAt: 1_700_000_201_000,
              },
            ],
          }),
          displayOnly: false,
        }),
      ),
    );
    expect([...strictView.container.querySelectorAll('.bus-reply-seg')]).toHaveLength(5);
    expect(strictView.container.textContent).toContain('新增第二条修订版');
    expect(observeSpy.mock.calls.at(-1)?.[1].some((c) => c.eventId === 'ev_n2' && c.text.includes('新增第二条修订版'))).toBe(true);
  } finally {
    voiceCallController.stop();
    unreg();
    rawReloadSpy.mockRestore();
    observeSpy.mockRestore();
    seenSpy.mockRestore();
    strictView.unmount();
    qcStrict.clear();
    vi.useRealTimers();
  }
});
