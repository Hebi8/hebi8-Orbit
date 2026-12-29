// @vitest-environment happy-dom
globalThis.IS_REACT_ACT_ENVIRONMENT = true;
import { act, createElement } from 'react';
import { QueryClient } from '@tanstack/react-query';
import { expect, it, vi } from 'vitest';
import { seedTimelineAttemptRaw } from '../src/hooks/queries';
import { api } from '../src/lib/api';
import { buildSegments } from '../src/lib/segments';
import { Segments } from '../src/session/Segments';
import { SessionConversation } from '../src/session/SessionConversation';
import { Turn } from '../src/session/Turn';
import { extractBusReplyCandidates } from '../src/session/VoiceCallControls';
import { createPreviewApi } from '../src/preview/api';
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

it('renders unified Say+Detail, WakeupRail without .u, and folded trailing epilogue/Done.', async () => {
  const now = Date.UTC(2026, 11, 15, 2, 48);
  const mock = createPreviewApi(now);
  const boot = await mock.bootstrap();
  const tl = await mock.getTaskTimeline('lunar', { inlineRecentRaw: true });

  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  qc.setQueryData(['task-goals', 'lunar'], { goalTrail: [] });
  for (const [aid, evs] of Object.entries(tl.recentAttemptRaw ?? {})) {
    qc.setQueryData(['attempt-raw', aid], evs);
  }

  const view = mountWithQuery(
    createElement(SessionConversation, { taskId: 'lunar', tl, boot, displayOnly: true }),
    qc,
  );
  try {
    // Turn 1 (human initial): human .u + Say + .u-injected + Say carrying attached full-width Detail + folded Done.
    const t1 = view.container.querySelector('#turn-lunar-a1');
    expect(t1?.querySelectorAll('.it.u:not(.u-injected)')).toHaveLength(1);
    expect(t1?.querySelectorAll('.it.u.u-injected')).toHaveLength(1);
    expect(t1?.querySelectorAll('.say-msg.bus-reply-seg')).toHaveLength(2);
    const attachedDetail = t1?.querySelectorAll('.turn-detail-card.is-attached[data-detail-surface="true"]');
    expect(attachedDetail).toHaveLength(1);
    expect(attachedDetail?.[0]?.textContent).toContain('网络切换与已读媒体对照');
    expect(t1?.querySelector('.proc-details')).toBeTruthy();
    expect(t1?.textContent).not.toContain('Done.');
    expect(t1?.textContent).not.toContain('实时');

    // Turn 3 (unattended timer wakeup): WakeupRail + formal Response card, ZERO human .u bubble
    const t3 = view.container.querySelector('#turn-lunar-a3');
    expect(t3?.querySelectorAll('.it.u')).toHaveLength(0);
    const wake = t3?.querySelector('details.wakeup-rail');
    expect(wake).toBeTruthy();
    expect(wake?.querySelector('.wakeup-lbl')?.textContent).toBe('定时唤醒');
    expect(wake?.querySelector('.comm-meta')?.textContent).toContain('核对漫游切换后的媒体缓存回归测试结果');
    expect(wake?.textContent).not.toContain('[Bus Wakeup');
    expect(wake?.textContent).not.toContain('Direct messages:');
    expect(wake?.textContent).not.toContain('msg_id=');
    expect(t3?.querySelectorAll('.turn-response-card.turn-answer')).toHaveLength(1);

    // Turn 4 (human followup closed with Say end=true): Say only, trailing epilogue folded, ZERO Response card
    const t4 = view.container.querySelector('#turn-lunar-a4');
    expect(t4?.querySelectorAll('.it.u')).toHaveLength(1);
    expect(t4?.querySelectorAll('.say-msg.bus-reply-seg.turn-answer')).toHaveLength(1);
    expect(t4?.querySelectorAll('.turn-response-card')).toHaveLength(0);
    expect(t4?.textContent).not.toContain('已通过 bus_say 向用户确认完毕');
  } finally {
    view.unmount();
  }
});

it('renders WakeupRail labels for message, feed, and wake_gate and keeps child initial turn out of .u', () => {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const tl = makeBaseTl({
    task: { taskId: 'tsk_child', parentTaskId: 'tsk_parent', title: 'Child Worker' },
    parentSummary: { taskId: 'tsk_parent', projectId: 'orbit', title: 'Parent Coordinator', state: 'running' },
    attempts: [
      {
        attemptId: 'att_init',
        taskId: 'tsk_child',
        projectId: 'orbit',
        attemptNo: 1,
        machineId: 'mac-node',
        adapter: 'agy',
        triggerKind: 'initial',
        initiatorActorKind: 'agent',
        promptText: 'Audit wakeup rails and verify dark/light tokens.',
        state: 'succeeded',
        startedAt: 1_700_000_000_000,
        finishedAt: 1_700_000_010_000,
      },
      {
        attemptId: 'att_gate',
        taskId: 'tsk_child',
        projectId: 'orbit',
        attemptNo: 2,
        machineId: 'mac-node',
        adapter: 'agy',
        triggerKind: 'followup',
        initiatorActorKind: 'system',
        busWakeReason: 'wake_gate',
        busWakeTicketId: 'wt_gate_1',
        promptText: '[Bus Wakeup · wake_gate]\n\nAll barrier workers settled.',
        state: 'succeeded',
        startedAt: 1_700_000_020_000,
        finishedAt: 1_700_000_030_000,
      },
      {
        attemptId: 'att_dm',
        taskId: 'tsk_child',
        projectId: 'orbit',
        attemptNo: 3,
        machineId: 'mac-node',
        adapter: 'agy',
        triggerKind: 'followup',
        initiatorActorKind: 'system',
        busWakeReason: 'direct_message',
        promptText: '[Bus Wakeup · direct_message]\n\nDirect messages:\n- from task:tsk_peer (msg_id=m9): Check schema',
        state: 'succeeded',
        startedAt: 1_700_000_040_000,
        finishedAt: 1_700_000_050_000,
      },
      {
        attemptId: 'att_human',
        taskId: 'tsk_child',
        projectId: 'orbit',
        attemptNo: 4,
        machineId: 'mac-node',
        adapter: 'agy',
        triggerKind: 'followup',
        initiatorActorKind: 'human',
        promptText: 'Now run the final test pass.',
        state: 'succeeded',
        startedAt: 1_700_000_060_000,
        finishedAt: 1_700_000_070_000,
      },
    ],
  });
  for (const att of tl.attempts) {
    qc.setQueryData(['attempt-raw', att.attemptId], [
      {
        seq: att.attemptNo * 10,
        eventId: `ev_${att.attemptId}`,
        streamId: att.attemptId,
        taskId: tl.task.taskId,
        attemptId: att.attemptId,
        projectId: 'orbit',
        actorKind: 'agent',
        actorId: 'agy',
        kind: 'acp.message_batch',
        visibility: 'raw_acp',
        payload: { text: `Reply for ${att.attemptId}`, phase: 'final_answer' },
        createdAt: att.startedAt + 5000,
      },
    ]);
  }

  const view = mountWithQuery(
    createElement(SessionConversation, { taskId: 'tsk_child', tl, displayOnly: true }),
    qc,
  );
  try {
    // Only the human followup (attempt 4) renders as a human `.it.u` bubble.
    const humanBubbles = view.container.querySelectorAll('.it.u');
    expect(humanBubbles).toHaveLength(1);
    expect(humanBubbles[0].textContent).toContain('Now run the final test pass.');

    // Child initial turn renders as delegated inbound rail (not `.it.u`).
    const initTurn = view.container.querySelector('#turn-att_init');
    expect(initTurn?.querySelector('.it.u')).toBeNull();
    expect(initTurn?.querySelector('details.comm-in .comm-ttl')?.textContent).toBe('Parent Coordinator');

    // Wakeup rails carry their exact Chinese labels and cleaned summaries.
    const wakeRails = [...view.container.querySelectorAll('details.wakeup-rail')];
    expect(wakeRails).toHaveLength(2);
    expect(wakeRails[0].querySelector('.wakeup-lbl')?.textContent).toBe('门闩唤醒');
    expect(wakeRails[1].querySelector('.wakeup-lbl')?.textContent).toBe('消息唤醒');
    expect(wakeRails[1].querySelector('.comm-meta')?.textContent).toContain('Check schema');
    expect(wakeRails[1].textContent).not.toContain('msg_id=');
  } finally {
    view.unmount();
  }
});

it('renders Hebi8 as pure Say flow, folds consecutive silent background patrols, and keeps fold dividers splitting runs', async () => {
  const now = Date.UTC(2026, 11, 15, 2, 48);
  const mock = createPreviewApi(now);
  const boot = await mock.bootstrap();
  const paTl = await mock.getTaskTimeline('hebi8', { inlineRecentRaw: true });

  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  for (const [aid, evs] of Object.entries(paTl.recentAttemptRaw ?? {})) {
    qc.setQueryData(['attempt-raw', aid], evs);
  }

  const view = mountWithQuery(
    createElement(SessionConversation, { taskId: 'hebi8', tl: paTl, boot, displayOnly: true }),
    qc,
  );
  try {
    // Zero document Response cards anywhere in Hebi8.
    expect(view.container.querySelectorAll('.turn-response-card')).toHaveLength(0);

    // Consecutive 2 silent patrols (hebi8-a2 & hebi8-a3) collapse into one single quiet line by default.
    const patrolGroup = view.container.querySelector('.silent-patrol-group');
    expect(patrolGroup).toBeTruthy();
    expect(patrolGroup?.getAttribute('data-silent-patrol-count')).toBe('2');
    expect(patrolGroup?.textContent).toContain('后台巡检 · 2 次无新动态');
    expect(view.container.querySelector('#turn-hebi8-a2')).toBeNull();
    expect(view.container.querySelector('#turn-hebi8-a3')).toBeNull();

    // Non-silent feed_alert wakeup (hebi8-a4) strips real "Subscribed feed alerts:" boilerplate and stays visible.
    const alertTurn = view.container.querySelector('#turn-hebi8-a4');
    expect(alertTurn).toBeTruthy();
    expect(alertTurn?.querySelector('.it.u')).toBeNull();
    expect(alertTurn?.querySelector('details.wakeup-rail .wakeup-lbl')?.textContent).toBe('订阅唤醒');
    expect(alertTurn?.querySelector('details.wakeup-rail .comm-meta')?.textContent).toContain('[orbit-ci][info] 漫游与分屏回归测试已通过');
    expect(alertTurn?.querySelector('details.wakeup-rail')?.textContent).not.toContain('Subscribed feed alerts:');
    expect(alertTurn?.querySelectorAll('.say-msg.bus-reply-seg')).toHaveLength(1);
    expect(alertTurn?.querySelectorAll('.h8-cross-card')).toHaveLength(1);

    // Minimap tick for a folded patrol turn expands the patrol group and scrolls directly to the target turn.
    const scrolledTargets = [];
    const origScrollIntoView = Element.prototype.scrollIntoView;
    Element.prototype.scrollIntoView = function () {
      scrolledTargets.push(this.id);
    };
    try {
      const ticks = [...view.container.querySelectorAll('.minimap .tick')];
      expect(ticks).toHaveLength(4);
      await act(async () => {
        ticks[1].click();
      });
      expect(view.container.querySelector('#turn-hebi8-a2')).toBeTruthy();
      expect(view.container.querySelector('#turn-hebi8-a3')).toBeTruthy();
      expect(scrolledTargets).toContain('turn-hebi8-a2');
    } finally {
      Element.prototype.scrollIntoView = origScrollIntoView;
    }

    const p1 = view.container.querySelector('#turn-hebi8-a2');
    expect(p1?.querySelector('details.wakeup-rail .wakeup-lbl')?.textContent).toBe('定时唤醒');
    expect(p1?.querySelectorAll('.it.u')).toHaveLength(0);
    // Internal epilogue prose is folded inside collapsed process disclosure, NOT exposed as user-facing speech.
    expect(p1?.querySelectorAll('.say-msg')).toHaveLength(0);
    expect(p1?.textContent).not.toContain('CI 仍在运行，无新动态');
  } finally {
    view.unmount();
  }
});

it('does not fold Hebi8 wakeup turns while raw pagination is incomplete and preserves Say arriving on page 2', async () => {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const page1 = Array.from({ length: 500 }, (_, i) => ({
    seq: i + 1,
    eventId: `ev_p1_${i + 1}`,
    streamId: 'att_long_say',
    projectId: '_pa',
    taskId: 'pa_long',
    attemptId: 'att_long_say',
    actorKind: 'agent',
    actorId: 'agy',
    kind: 'acp.thought_batch',
    visibility: 'raw_acp',
    payload: { text: `step ${i + 1}` },
    createdAt: 1_700_000_000_000 + i,
  }));
  const tl = makeBaseTl({
    task: { taskId: 'pa_long', projectId: '_pa', title: 'Hebi8' },
    attempts: [
      {
        attemptId: 'att_long_say',
        taskId: 'pa_long',
        projectId: '_pa',
        attemptNo: 1,
        machineId: 'mac-node',
        adapter: 'agy',
        triggerKind: 'followup',
        initiatorActorKind: 'system',
        busWakeReason: 'timer',
        promptText: '[Bus Wakeup · timer]\nLong check',
        state: 'succeeded',
        startedAt: 1_700_000_000_000,
        finishedAt: 1_700_000_050_000,
      },
      {
        attemptId: 'att_long_silent',
        taskId: 'pa_long',
        projectId: '_pa',
        attemptNo: 2,
        machineId: 'mac-node',
        adapter: 'agy',
        triggerKind: 'followup',
        initiatorActorKind: 'system',
        busWakeReason: 'timer',
        promptText: '[Bus Wakeup · timer]\nSecond long silent check',
        state: 'succeeded',
        startedAt: 1_700_000_100_000,
        finishedAt: 1_700_000_150_000,
      },
    ],
    recentAttemptRaw: {
      att_long_say: page1,
      att_long_silent: page1.map((e, i) => ({ ...e, eventId: `ev_s1_${i + 1}`, streamId: 'att_long_silent', attemptId: 'att_long_silent' })),
    },
    attemptRawComplete: {
      att_long_say: false,
      att_long_silent: false,
    },
  });
  seedTimelineAttemptRaw(qc, tl);

  let resolvePage2Say;
  let resolvePage2Silent;
  const rawSpy = vi.spyOn(api, 'getAttemptRaw').mockImplementation((aid, afterSeq) => {
    if (aid === 'att_long_say' && afterSeq === 500) {
      return new Promise((resolve) => {
        resolvePage2Say = resolve;
      });
    }
    if (aid === 'att_long_silent' && afterSeq === 500) {
      return new Promise((resolve) => {
        resolvePage2Silent = resolve;
      });
    }
    return Promise.resolve({ events: [] });
  });

  const view = mountWithQuery(
    createElement(SessionConversation, { taskId: 'pa_long', tl, displayOnly: false }),
    qc,
  );
  try {
    await act(async () => {
      await Promise.resolve();
      await Promise.resolve();
    });
    // While page 2 is still pending (attemptRawComplete=false), NEITHER turn may collapse, and both keep active raw observers.
    expect(view.container.querySelector('.silent-patrol-group')).toBeNull();
    expect(view.container.querySelector('#turn-att_long_say')).toBeTruthy();
    expect(view.container.querySelector('#turn-att_long_silent')).toBeTruthy();
    expect(qc.getQueryCache().find({ queryKey: ['attempt-raw', 'att_long_say'] })?.getObserversCount()).toBeGreaterThan(0);
    expect(rawSpy).toHaveBeenCalledWith('att_long_say', 500, 500);
    expect(rawSpy).toHaveBeenCalledWith('att_long_silent', 500, 500);

    // Page 2 delivers a bus_say on att_long_say, and EOF with zero bus_say on att_long_silent.
    await act(async () => {
      resolvePage2Say({
        events: [
          {
            seq: 501,
            eventId: 'ev_late_say_501',
            streamId: 'att_long_say',
            projectId: '_pa',
            taskId: 'pa_long',
            attemptId: 'att_long_say',
            actorKind: 'agent',
            actorId: 'agy',
            kind: 'acp.message_batch',
            visibility: 'raw_acp',
            payload: { source: 'bus_say', phase: 'final_answer', text: 'Page-2 Say alert delivered.' },
            createdAt: 1_700_000_049_000,
          },
        ],
      });
      resolvePage2Silent({ events: [] });
      await Promise.resolve();
      await Promise.resolve();
    });

    // att_long_say stays visible with its page-2 Say; att_long_silent now safely collapses into a 1-turn patrol group!
    expect(view.container.querySelector('#turn-att_long_say')?.textContent).toContain('Page-2 Say alert delivered.');
    const patrol = view.container.querySelector('.silent-patrol-group');
    expect(patrol).toBeTruthy();
    expect(patrol?.getAttribute('data-silent-patrol-count')).toBe('1');
    expect(view.container.querySelector('#turn-att_long_silent')).toBeNull();
  } finally {
    rawSpy.mockRestore();
    view.unmount();
  }
});

it('renders non-voice Hebi8 native Detail as full-width TurnDetailBlock with cross-dir cards, keeps Voice Mode .say-msg, and splits silent patrols across FoldDivider', () => {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  const tl = makeBaseTl({
    task: { taskId: 'pa_1', projectId: '_pa', title: 'Hebi8' },
    attempts: [
      {
        attemptId: 'pa_a1',
        taskId: 'pa_1',
        projectId: '_pa',
        attemptNo: 1,
        machineId: 'mac-node',
        adapter: 'agy',
        triggerKind: 'followup',
        initiatorActorKind: 'system',
        busWakeReason: 'timer',
        promptText: '[Bus Wakeup · timer]\nCheck 1',
        state: 'succeeded',
        startedAt: 1_700_000_000_000,
        finishedAt: 1_700_000_005_000,
      },
      {
        attemptId: 'pa_a2',
        taskId: 'pa_1',
        projectId: '_pa',
        attemptNo: 2,
        machineId: 'mac-node',
        adapter: 'agy',
        triggerKind: 'followup',
        initiatorActorKind: 'system',
        busWakeReason: 'timer',
        promptText: '[Bus Wakeup · timer]\nCheck 2',
        state: 'succeeded',
        startedAt: 1_700_000_060_000,
        finishedAt: 1_700_000_065_000,
      },
      {
        attemptId: 'pa_a3',
        taskId: 'pa_1',
        projectId: '_pa',
        attemptNo: 3,
        machineId: 'mac-node',
        adapter: 'agy',
        triggerKind: 'followup',
        initiatorActorKind: 'human',
        promptText: 'Summarize status',
        state: 'succeeded',
        startedAt: 1_700_000_120_000,
        finishedAt: 1_700_000_130_000,
      },
      {
        attemptId: 'pa_a4',
        taskId: 'pa_1',
        projectId: '_pa',
        attemptNo: 4,
        machineId: 'mac-node',
        adapter: 'agy',
        triggerKind: 'followup',
        initiatorActorKind: 'human',
        voiceMode: true,
        promptText: 'Quick voice question',
        state: 'succeeded',
        startedAt: 1_700_000_180_000,
        finishedAt: 1_700_000_190_000,
      },
    ],
    events: [
      {
        seq: 50,
        eventId: 'ev_fold_1',
        streamId: 'task:pa_1',
        projectId: '_pa',
        taskId: 'pa_1',
        attemptId: 'pa_a1',
        actorKind: 'system',
        actorId: 'hebi8',
        kind: 'hebi8.folded',
        visibility: 'timeline',
        payload: { segmentId: 'seg_1', endAttemptId: 'pa_a1', endAttemptNo: 1, turnCount: 1 },
        createdAt: 1_700_000_010_000,
      },
    ],
    recentAttemptRaw: {
      pa_a1: [],
      pa_a2: [],
      pa_a3: [
        {
          seq: 60,
          eventId: 'ev_native_detail_pa',
          streamId: 'pa_a3',
          projectId: '_pa',
          taskId: 'pa_1',
          attemptId: 'pa_a3',
          actorKind: 'agent',
          actorId: 'agy',
          kind: 'acp.message_batch',
          visibility: 'raw_acp',
          payload: { text: '## Status Breakdown\n\nSee [Build Session](#/t/tsk_pa_link) for diffs.' },
          createdAt: 1_700_000_125_000,
        },
      ],
      pa_a4: [
        {
          seq: 70,
          eventId: 'ev_voice_fallback_pa',
          streamId: 'pa_a4',
          projectId: '_pa',
          taskId: 'pa_1',
          attemptId: 'pa_a4',
          actorKind: 'agent',
          actorId: 'agy',
          kind: 'acp.message_batch',
          visibility: 'raw_acp',
          payload: { text: 'Voice fallback spoken line' },
          createdAt: 1_700_000_185_000,
        },
      ],
    },
    attemptRawComplete: { pa_a1: true, pa_a2: true, pa_a3: true, pa_a4: true },
  });
  for (const [aid, evs] of Object.entries(tl.recentAttemptRaw)) {
    qc.setQueryData(['attempt-raw', aid], evs);
  }
  const extraTasks = [
    {
      taskId: 'tsk_pa_link',
      projectId: 'orbit',
      title: 'Build Session',
      goal: 'Inspect diffs',
      requiredCapability: 'code',
      preferredAdapter: 'agy',
      state: 'in_review',
      openAnnotationCount: 0,
      deliveryCount: 0,
      queuedInputCount: 0,
      workerCount: 0,
      version: 1,
      readyVersion: 1,
      createdBy: 'human',
      createdAt: 1_700_000_000_000,
      updatedAt: 1_700_000_100_000,
    },
  ];

  const view = mountWithQuery(
    createElement(SessionConversation, { taskId: 'pa_1', tl, extraTasks, displayOnly: true }),
    qc,
  );
  try {
    // FoldDivider after pa_a1 splits pa_a1 and pa_a2 into two separate 1-turn patrol disclosures.
    const groups = [...view.container.querySelectorAll('.silent-patrol-group')];
    expect(groups).toHaveLength(2);
    expect(groups[0].textContent).toContain('后台巡检 · 1 次无新动态');
    expect(groups[1].textContent).toContain('后台巡检 · 1 次无新动态');
    expect(view.container.querySelector('.h8-fold-divider')).toBeTruthy();

    // Non-voice PA turn native msg renders as full-width `.turn-detail-card` (NOT `.say-msg`) with `#/t/<taskId>` cross-dir card support.
    const t3 = view.container.querySelector('#turn-pa_a3');
    expect(t3?.querySelector('.turn-detail-card.turn-answer')?.textContent).toContain('Status Breakdown');
    expect(t3?.querySelector('.say-msg')).toBeNull();
    expect(t3?.querySelectorAll('.h8-cross-card')).toHaveLength(1);
    expect(t3?.querySelector('.h8-cross-card')?.textContent).toContain('Build Session');

    // Voice Mode PA turn keeps fallback native msg in `.say-msg`.
    const t4 = view.container.querySelector('#turn-pa_a4');
    expect(t4?.querySelector('.say-msg.turn-answer')?.textContent).toContain('Voice fallback spoken line');
    expect(t4?.querySelector('.turn-detail-card')).toBeNull();
  } finally {
    view.unmount();
  }
});

it('renders unified Say + Detail full-width open in both normal sessions and Hebi8, skips empty bubble & TTS on detail-only', () => {
  const mkEv = (taskId, projectId, attemptId, seq, suffix, payload) => ({
    seq, eventId: `${attemptId}_${suffix}`, streamId: attemptId, projectId, taskId, attemptId,
    actorKind: 'agent', actorId: 'agy', kind: 'acp.message_batch', visibility: 'raw_acp',
    payload, createdAt: 1_700_000_000_000 + seq * 1000,
  });
  const mkDetailEvents = (taskId, projectId, attemptId) => [
    mkEv(taskId, projectId, attemptId, 1, 'say_both', { source: 'bus_say', text: 'Quick verdict in bubble.\n\n', detail: '| Col | Val |\n| --- | --- |\n| p95 | 14ms |\n\n' }),
    mkEv(taskId, projectId, attemptId, 2, 'detail_only', { source: 'bus_say', text: '', detail: '### Deep Breakdown\n\nLinked session [Audit](#/t/tsk_linked_top)\n\n', phase: 'final_answer' }),
    mkEv(taskId, projectId, attemptId, 3, 'done', { text: 'Done.' }),
  ];

  // TTS candidate extraction: emits ONLY the bubble with non-empty text (never speaks detail; zero candidate for detail-only).
  const ttsCandidates = extractBusReplyCandidates(mkDetailEvents('tsk_norm', 'orbit', 'att_norm'));
  expect(ttsCandidates).toHaveLength(1);
  expect(ttsCandidates[0].eventId).toBe('att_norm_say_both');
  expect(ttsCandidates[0].text).toBe('Quick verdict in bubble.');

  // Editing an earlier spoken bubble into a detail-only revision MUST clear the stale TTS candidate.
  const editedToDetailOnly = [
    ...mkDetailEvents('tsk_norm', 'orbit', 'att_norm'),
    mkEv('tsk_norm', 'orbit', 'att_norm', 4, 'say_both_edit_det_only', { source: 'bus_say', editOf: 'att_norm_say_both', text: '', detail: '| Col | Val |\n| --- | --- |\n| p95 | 9ms |\n\n' }),
  ];
  expect(extractBusReplyCandidates(editedToDetailOnly)).toHaveLength(0);

  for (const cfg of [
    { taskId: 'tsk_norm', projectId: 'orbit', attemptId: 'att_norm' },
    { taskId: 'tsk_pa_det', projectId: '_pa', attemptId: 'att_pa_det' },
  ]) {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
    const rawEvs = mkDetailEvents(cfg.taskId, cfg.projectId, cfg.attemptId);
    const tl = makeBaseTl({
      task: { taskId: cfg.taskId, projectId: cfg.projectId, title: cfg.projectId === '_pa' ? 'Hebi8' : 'Normal' },
      attempts: [{
        attemptId: cfg.attemptId, taskId: cfg.taskId, projectId: cfg.projectId, attemptNo: 1,
        machineId: 'mac-node', adapter: 'agy', triggerKind: 'initial', initiatorActorKind: 'human',
        promptText: 'Compare metrics and summarize', state: 'succeeded',
        startedAt: 1_700_000_000_000, finishedAt: 1_700_000_005_000,
      }],
      replyEventIds: { [cfg.attemptId]: `${cfg.attemptId}_detail_only` },
      recentAttemptRaw: { [cfg.attemptId]: rawEvs },
      attemptRawComplete: { [cfg.attemptId]: true },
    });
    qc.setQueryData(['attempt-raw', cfg.attemptId], rawEvs);
    const extraTasks = [{
      taskId: 'tsk_linked_top', projectId: 'orbit', title: 'Audit Session', goal: 'Audit',
      requiredCapability: 'code', preferredAdapter: 'agy', state: 'done',
      openAnnotationCount: 0, deliveryCount: 0, queuedInputCount: 0, workerCount: 0,
      version: 1, readyVersion: 1, createdBy: 'human', createdAt: 1_700_000_000_000, updatedAt: 1_700_000_000_000,
    }];

    const view = mountWithQuery(createElement(SessionConversation, { taskId: cfg.taskId, tl, extraTasks, displayOnly: true }), qc);
    try {
      const turn = view.container.querySelector(`#turn-${cfg.attemptId}`);
      const sayBubbles = [...(turn?.querySelectorAll('.say-msg') ?? [])];
      expect(sayBubbles).toHaveLength(1);
      expect(sayBubbles[0].querySelector('.say-msg-body')?.textContent).toContain('Quick verdict in bubble.');

      const details = [...(turn?.querySelectorAll('.turn-detail-card[data-detail-surface="true"]') ?? [])];
      expect(details).toHaveLength(2);
      expect(details[0].getAttribute('data-detail-of')).toBe(`${cfg.attemptId}_say_both`);
      expect(details[0].textContent).toContain('14ms');
      expect(details[1].getAttribute('data-event-id')).toBe(`${cfg.attemptId}_detail_only`);
      expect(details[1].textContent).toContain('Deep Breakdown');
      expect(turn?.textContent).not.toContain('Done.');
      if (cfg.projectId === '_pa') {
        expect(turn?.querySelectorAll('.h8-cross-card')).toHaveLength(1);
      }
    } finally {
      view.unmount();
    }
  }
});

it('renders de-labeled Say flow, merged chunk data-event-ids, and reply anchor in Segments', () => {
  const segs = buildSegments([
    {
      seq: 1,
      eventId: 'evt_th_1',
      streamId: 'task:tsk_1',
      projectId: 'orbit',
      taskId: 'tsk_1',
      attemptId: 'att_1',
      actorKind: 'agent',
      actorId: 'agy',
      kind: 'acp.thought_batch',
      visibility: 'raw_acp',
      payload: { text: '核对进度' },
      createdAt: 1_700_000_000_000,
    },
    {
      seq: 2,
      eventId: 'evt_bus_mid',
      streamId: 'task:tsk_1',
      projectId: 'orbit',
      taskId: 'tsk_1',
      attemptId: 'att_1',
      actorKind: 'agent',
      actorId: 'agy',
      kind: 'acp.message_batch',
      visibility: 'raw_acp',
      payload: { text: '中途阶段播报\n\n', source: 'bus_say', replyTo: 'msg_orig_9' },
      createdAt: 1_700_000_003_000,
    },
    {
      seq: 3,
      eventId: 'evt_final_prose',
      streamId: 'task:tsk_1',
      projectId: 'orbit',
      taskId: 'tsk_1',
      attemptId: 'att_1',
      actorKind: 'agent',
      actorId: 'agy',
      kind: 'acp.message_batch',
      visibility: 'raw_acp',
      payload: { text: '最终完整回复' },
      createdAt: 1_700_000_006_000,
    },
    {
      seq: 4,
      eventId: 'evt_final_prose_chunk2',
      streamId: 'task:tsk_1',
      projectId: 'orbit',
      taskId: 'tsk_1',
      attemptId: 'att_1',
      actorKind: 'agent',
      actorId: 'agy',
      kind: 'acp.message_batch',
      visibility: 'raw_acp',
      payload: { text: '（续篇）' },
      createdAt: 1_700_000_007_000,
    },
  ]);

  const onJump = vi.fn();
  const view = mountWithQuery(
    createElement(Segments, {
      segs,
      live: false,
      taskId: 'tsk_1',
      replyEventId: 'evt_final_prose',
      onJumpToAnchor: onJump,
      jumpFallbackByEventId: { evt_bus_mid: 'human:owner: 原始跨目录提问摘要' },
    }),
  );

  try {
    const sayRows = view.container.querySelectorAll('.bus-reply-seg');
    expect(sayRows).toHaveLength(1);
    expect(sayRows[0].textContent).toContain('中途阶段播报');
    expect(sayRows[0].textContent).not.toContain('实时');
    expect(sayRows[0].textContent).not.toContain('答复');
    expect(view.container.textContent).toContain('原始跨目录提问摘要');

    const mergedProseNode = view.container.querySelector('[data-event-id="evt_final_prose"]');
    expect(mergedProseNode?.classList.contains('turn-response-card')).toBe(true);
    expect(mergedProseNode?.getAttribute('data-event-ids')).toBe('evt_final_prose evt_final_prose_chunk2');

    const anchorBtn = view.container.querySelector('.bus-reply-anchor');
    expect(anchorBtn).toBeTruthy();
    act(() => anchorBtn.click());
    expect(onJump).toHaveBeenCalledWith('msg_orig_9', 'evt_bus_mid');
  } finally {
    view.unmount();
  }
});

it('renders archived session answer in Turn and closes live disclosure on completion', async () => {
  const boot = await createPreviewApi().bootstrap();
  const archivedQc = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  archivedQc.setQueryData(['bootstrap'], { ...boot, busEnabled: true });
  archivedQc.setQueryData(['attempt-raw', 'att_arch_1'], [
    {
      seq: 1,
      eventId: 'evt_arch_prose',
      streamId: 'task:tsk_arch',
      projectId: 'orbit',
      taskId: 'tsk_arch',
      attemptId: 'att_arch_1',
      actorKind: 'agent',
      actorId: 'agy',
      kind: 'acp.message_batch',
      visibility: 'raw_acp',
      payload: { text: '已归档会话的历史回复' },
      createdAt: 2000,
    },
  ]);
  const archivedTl = makeBaseTl({
    task: { ...boot.activeTasks[0], taskId: 'tsk_arch', state: 'done', archivedAt: 3000 },
    attempts: [
      {
        attemptId: 'att_arch_1',
        taskId: 'tsk_arch',
        attemptNo: 1,
        adapter: 'agy',
        state: 'succeeded',
        promptText: '测试归档历史回复',
        startedAt: 1500,
        finishedAt: 2500,
      },
    ],
  });
  const turnView = mountWithQuery(
    createElement(Turn, {
      tl: archivedTl,
      attempt: archivedTl.attempts[0],
      index: 0,
      total: 1,
      boot: { ...boot, busEnabled: true },
      displayOnly: false,
    }),
    archivedQc,
  );
  try {
    expect(turnView.container.querySelector('.turn-response-card.turn-answer')?.textContent).toContain('已归档会话的历史回复');
  } finally {
    turnView.unmount();
  }

  const events = [
    { seq: 1, eventId: 'th', kind: 'acp.thought_batch', payload: { text: 'Check the file' } },
    { seq: 2, eventId: 'note', kind: 'acp.message_batch', payload: { text: 'Checking progress', phase: 'commentary' } },
    { seq: 3, eventId: 'call', kind: 'acp.tool_call', payload: { toolCallId: 'tc', title: 'read', status: 'completed' } },
  ];
  const render = (live) => createElement(Segments, { taskId: 't', live, segs: buildSegments(events) });
  const view = mountWithQuery(render(true));
  try {
    const { container } = view;
    act(() => container.querySelector('.proc-summary').click());
    expect(container.querySelector('.proc-progress').textContent).toContain('Checking progress');
    events.push({ seq: 4, eventId: 'reply', kind: 'acp.message_batch', payload: { text: 'Checks passed' } });
    view.rerender(render(false));
    expect(container.querySelectorAll('.proc-summary')).toHaveLength(1);
    expect(container.querySelector('.proc-summary').getAttribute('aria-expanded')).toBe('false');
    expect(container.textContent).not.toContain('Checking progress');
    expect(container.querySelector('.turn-response-card.turn-answer').textContent).toContain('Checks passed');
  } finally {
    view.unmount();
  }
});

it('keeps Say flow in Hebi8 without tag labels and renders late Say/prose without promoting them', () => {
  const paSegs = buildSegments([
    { seq: 1, eventId: 'start', kind: 'acp.message_batch', payload: { text: 'Initial notes' } },
    { seq: 2, eventId: 'say', kind: 'acp.message_batch', payload: { source: 'bus_say', text: 'First update' } },
    { seq: 3, eventId: 'answer', kind: 'acp.message_batch', payload: { source: 'bus_say', phase: 'final_answer', text: 'All done' } },
    { seq: 4, eventId: 'echo', kind: 'acp.message_batch', payload: { text: 'Provider echo' } },
  ]);
  const paView = mountWithQuery(createElement(Segments, { taskId: 'pa', segs: paSegs, isPA: true }));
  try {
    const { container } = paView;
    expect(container.querySelectorAll('.say-msg.bus-reply-seg')).toHaveLength(2);
    expect(container.querySelectorAll('.turn-response-card')).toHaveLength(0);
    expect(container.querySelectorAll('.turn-answer')).toHaveLength(1);
    expect(container.querySelector('.turn-answer').dataset.eventId).toBe('answer');
    expect(container.textContent).not.toMatch(/Initial notes|Provider echo|实时|答复/);
  } finally {
    paView.unmount();
  }

  const lateSegs = buildSegments([
    { seq: 1, eventId: 'original', kind: 'acp.message_batch', payload: { text: 'Original result' } },
    { seq: 2, eventId: 'replay', kind: 'acp.message_batch', payload: {
      source: 'bus_say', phase: 'final_answer', late_arrival: true, text: 'Replayed Say',
    } },
    { seq: 3, eventId: 'late', kind: 'acp.message_batch', payload: { text: 'Late prose', late_arrival: true } },
  ]);
  const lateView = mountWithQuery(createElement(Segments, { taskId: 't', segs: lateSegs }));
  try {
    const { container } = lateView;
    expect(container.querySelector('.turn-answer').dataset.eventId).toBe('original');
    const lateRows = [...container.querySelectorAll('[aria-label="迟到记录"]')];
    expect(lateRows).toHaveLength(2);
    expect(lateRows[0].textContent).toContain('Replayed Say');
    expect(lateRows[1].textContent).toContain('Late prose');
  } finally {
    lateView.unmount();
  }
});

it('renders ground-truth ContextInjectionRail only when attempt.state_changed carries contextInjection across normal and Hebi8 turns', () => {
  const mkTurnAttempt = (attemptId, projectId, taskId, attemptNo) => ({
    attemptId,
    taskId,
    projectId,
    attemptNo,
    machineId: 'mac-node',
    adapter: 'codex',
    triggerKind: attemptNo === 1 ? 'initial' : 'followup',
    initiatorActorKind: 'human',
    promptText: `Turn ${attemptNo}`,
    state: 'succeeded',
    startedAt: 1_700_000_000_000 + attemptNo * 10_000,
    finishedAt: 1_700_000_005_000 + attemptNo * 10_000,
  });

  const cases = [
    {
      taskId: 'tsk_inj_norm',
      projectId: 'orbit',
      kind: 'cross_adapter',
      label: '已注入跨模型交接上下文',
      payloadMeta: { kind: 'cross_adapter', targetAdapter: 'codex', units: 210, content: '### Handover\n\nPreserve API contract.' },
      wantMeta: 'Codex',
      wantBody: 'Preserve API contract.',
    },
    {
      taskId: 'tsk_inj_rec',
      projectId: 'orbit',
      kind: 'session_recovery',
      label: '已注入会话冷恢复上下文',
      payloadMeta: { kind: 'session_recovery', reason: 'resume_fallback', targetAdapter: 'agy', units: 145, content: 'Cold recovery summary line.' },
      wantMeta: '续接回退',
      wantBody: 'Cold recovery summary line.',
    },
    {
      taskId: 'tsk_inj_pa',
      projectId: '_pa',
      kind: 'hebi8_fold',
      label: '已注入主线折叠开场上下文',
      payloadMeta: { kind: 'hebi8_fold', units: 320, content: 'Folded segment opening notes.' },
      wantMeta: '',
      wantBody: 'Folded segment opening notes.',
    },
  ];

  for (const tc of cases) {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
    const attInjected = mkTurnAttempt(`att_${tc.kind}_1`, tc.projectId, tc.taskId, 1);
    const attWarm = mkTurnAttempt(`att_${tc.kind}_2`, tc.projectId, tc.taskId, 2);
    const tl = makeBaseTl({
      task: { taskId: tc.taskId, projectId: tc.projectId, title: tc.taskId },
      attempts: [attInjected, attWarm],
      events: [
        {
          seq: 10,
          eventId: `ev_inj_${tc.kind}`,
          streamId: `task:${tc.taskId}`,
          projectId: tc.projectId,
          taskId: tc.taskId,
          attemptId: attInjected.attemptId,
          actorKind: 'runner',
          actorId: 'mac-node',
          kind: 'attempt.state_changed',
          visibility: 'timeline',
          payload: { state: 'running', contextInjection: tc.payloadMeta },
          createdAt: attInjected.startedAt,
        },
        {
          seq: 20,
          eventId: `ev_warm_${tc.kind}`,
          streamId: `task:${tc.taskId}`,
          projectId: tc.projectId,
          taskId: tc.taskId,
          attemptId: attWarm.attemptId,
          actorKind: 'runner',
          actorId: 'mac-node',
          kind: 'attempt.state_changed',
          visibility: 'timeline',
          payload: { state: 'running' },
          createdAt: attWarm.startedAt,
        },
      ],
    });
    for (const att of [attInjected, attWarm]) {
      qc.setQueryData(['attempt-raw', att.attemptId], [
        {
          seq: att.attemptNo * 100,
          eventId: `ev_msg_${att.attemptId}`,
          streamId: att.attemptId,
          projectId: tc.projectId,
          taskId: tc.taskId,
          attemptId: att.attemptId,
          actorKind: 'agent',
          actorId: 'codex',
          kind: 'acp.message_batch',
          visibility: 'raw_acp',
          payload: { text: `Answer ${att.attemptNo}`, ...(tc.projectId === '_pa' ? { source: 'bus_say' } : {}), phase: 'final_answer' },
          createdAt: att.startedAt + 2000,
        },
      ]);
    }

    const view = mountWithQuery(
      createElement(SessionConversation, { taskId: tc.taskId, tl, displayOnly: true }),
      qc,
    );
    try {
      const injectedTurn = view.container.querySelector(`#turn-${attInjected.attemptId}`);
      const rail = injectedTurn?.querySelector('details.ctx-inj-rail');
      expect(rail).toBeTruthy();
      expect(rail?.getAttribute('data-context-injection')).toBe(tc.kind);
      expect(rail?.hasAttribute('open')).toBe(false);
      expect(rail?.querySelector('.ctx-inj-lbl')?.textContent).toBe(tc.label);
      expect(rail?.querySelector('.ctx-inj-units')?.textContent).toBe(`${tc.payloadMeta.units} units`);
      if (tc.wantMeta) {
        expect(rail?.querySelector('.comm-meta')?.textContent).toContain(tc.wantMeta);
      }
      expect(rail?.querySelector('.ctx-inj-body')?.textContent).toContain(tc.wantBody);

      // Warm turn with no contextInjection payload renders zero rail DOM nodes.
      const warmTurn = view.container.querySelector(`#turn-${attWarm.attemptId}`);
      expect(warmTurn?.querySelector('details.ctx-inj-rail')).toBeNull();
    } finally {
      view.unmount();
    }
  }
});
