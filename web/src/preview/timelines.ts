import type {
  AttemptView, BootstrapResponse, ChildTaskView, DeliveryView, EventRecord, Hebi8LineNode,
  TaskState, TaskSummary, TaskTimelineResponse, TaskTokenUsageSummary, TokenUsage,
} from '../generated/protocol';
import { diffFile } from './diff';
import { blobs, media } from './media';

export const deliveryId = 'lunar-pass';
export const lateDeliveryId = 'lunar-late';
export const mainId = 'lunar';

export function isPreviewPAChild(task: Pick<TaskSummary, 'parentTaskId'>, paTaskId = 'hebi8'): boolean {
  return task.parentTaskId === paTaskId;
}

function addUsage(acc: TokenUsage | null, next?: TokenUsage | null): TokenUsage | null {
  if (!next) return acc;
  return {
    input: (acc?.input ?? 0) + Math.max(0, next.input ?? 0),
    output: (acc?.output ?? 0) + Math.max(0, next.output ?? 0),
    cachedRead: (acc?.cachedRead ?? 0) + Math.max(0, next.cachedRead ?? 0),
    cachedWrite: (acc?.cachedWrite ?? 0) + Math.max(0, next.cachedWrite ?? 0),
    thought: (acc?.thought ?? 0) + Math.max(0, next.thought ?? 0),
  };
}

function isColdReset(reason?: AttemptView['sessionResetReason']): boolean {
  return reason === 'resume_fallback' || reason === 'worktree_switched';
}

function attemptExecuted(a: AttemptView, rawByAttempt: ReadonlyMap<string, EventRecord[]>): boolean {
  if (a.executionDisposition === 'confirmed_unstarted') return false;
  return Boolean(
    a.tokenUsage ||
      a.runnerReceivedAt ||
      a.lastRenewedAt ||
      a.executionDisposition ||
      a.state === 'succeeded' ||
      a.state === 'needs_verification' ||
      (rawByAttempt.get(a.attemptId)?.length ?? 0) > 0,
  );
}

function summarizeAttemptsUsage(
  attempts: readonly AttemptView[],
  rawByAttempt: ReadonlyMap<string, EventRecord[]>,
): { usage: TokenUsage | null; coldResets: number } {
  let usage: TokenUsage | null = null;
  let coldResets = 0;
  for (const a of attempts) {
    usage = addUsage(usage, a.tokenUsage);
    if (isColdReset(a.sessionResetReason) && attemptExecuted(a, rawByAttempt)) {
      coldResets += 1;
    }
  }
  return { usage, coldResets };
}

export function previewTimelines(boot: BootstrapResponse, now: number) {
  const timelines = new Map<string, TaskTimelineResponse>();
  const raw = new Map<string, EventRecord[]>();
  let seq = 0;

  function addTask(taskId: string, projectId: string, title: string, goal: string, state: TaskState, minutesAgo = 0) {
    const updatedAt = now - minutesAgo * 60_000;
    const task: TaskSummary = {
      taskId, projectId, title, goal, state, requiredCapability: 'code', preferredAdapter: 'agy',
      openAnnotationCount: 0, queuedInputCount: 0, deliveryCount: 0, workerCount: 0, version: 3,
      readyVersion: state === 'in_review' ? 3 : 0, createdBy: 'human', createdAt: updatedAt - 150_000, updatedAt,
    };
    const tl: TaskTimelineResponse = {
      task, attempts: [], deliveries: [], annotations: [], approvals: [], pendingInputs: [], events: [],
      boardMembers: [], sources: [], runtimeConfig: { model: 'gemini-4-carbon', thought_level: 'high', mode: 'auto' },
      contextUsage: { used: 68_000, size: 200_000, updatedAt },
    };
    timelines.set(taskId, tl);
    return tl;
  }

  function turn(tl: TaskTimelineResponse, promptText: string, reply: string, options: Partial<AttemptView> = {}, process = false) {
    const task = tl.task;
    const project = boot.projects.find((p) => p.projectId === task.projectId);
    const part = project?.parts?.[0];
    const location = part?.locations[0];
    const attemptNo = tl.attempts.length + 1;
    const startedAt = options.startedAt ?? task.createdAt + attemptNo * 45_000;
    const defaultInitiator: AttemptView['initiatorActorKind'] =
      options.triggerKind === 'child_result' || options.busWakeReason || options.busWakeTicketId
        ? 'system'
        : task.parentTaskId && attemptNo === 1
          ? 'agent'
          : 'human';
    const attempt: AttemptView = {
      attemptId: `${task.taskId}-a${attemptNo}`, attemptNo, taskId: task.taskId, projectId: task.projectId,
      adapter: task.preferredAdapter, machineId: location?.machineId ?? 'hub-node', partId: part?.partId,
      locationId: location?.locationId, isolation: location?.isolation, worktreePath: location?.absPath,
      triggerKind: attemptNo === 1 ? 'initial' : 'followup', initiatorActorKind: defaultInitiator,
      state: 'succeeded', promptText, startedAt,
      finishedAt: startedAt + 17_000, ...options,
    };
    tl.attempts.push(attempt);
    const events: EventRecord[] = [];
    function event(kind: EventRecord['kind'], payload: EventRecord['payload']) {
      events.push({
        seq: ++seq, eventId: `event-${seq}`, streamId: attempt.attemptId, taskId: task.taskId,
        attemptId: attempt.attemptId, projectId: task.projectId, kind, actorId: 'mac-node', actorKind: 'runner',
        visibility: 'raw_acp', payload, createdAt: startedAt + events.length * 3_000,
      });
    }
    if (process) {
      const root = attempt.worktreePath || '/home/orbit/Projects/Orbit';
      event('acp.thought_batch', {
        text:
          '先复现网络切换，确认 `src/connection.ts` 与 `src/media.ts` 在重连前后不会重建对象地址。\n\n' +
          '需要重点核对两处边界：\n' +
          '- 重连退避定时器在离线期间不重复触发\n' +
          '- Blob 缓存按内容摘要命中，保持当前滚动与预览位置',
      });
      event('acp.tool_call', {
        toolCallId: `step-${attempt.attemptId}-r1`,
        name: 'read_file',
        title: 'src/connection.ts',
        kind: 'read',
        status: 'completed',
        locations: [{ path: `${root}/src/connection.ts`, line: 1, endLine: 42 }],
      });
      event('acp.tool_call', {
        toolCallId: `step-${attempt.attemptId}-r2`,
        name: 'read_file',
        title: 'src/media.ts',
        kind: 'read',
        status: 'completed',
        locations: [{ path: `${root}/src/media.ts`, line: 18, endLine: 64 }],
      });
      event('acp.tool_call', {
        toolCallId: `step-${attempt.attemptId}-e1`,
        name: 'edit_file',
        title: 'src/connection.ts',
        kind: 'edit',
        status: 'completed',
        locations: [{ path: `${root}/src/connection.ts`, line: 14, endLine: 36 }],
        diffStats: { added: 6, removed: 2 },
        diff: [
          '@@ -14,8 +14,12 @@',
          '   socket.onopen = () => {',
          '-    setStatus(\'online\');',
          '+    delay = initialDelay;',
          '+    setStatus(\'in-orbit\');',
          '+    resumeFromLastEvent(socket);',
          '   };',
          '   socket.onclose = () => {',
          '-    setTimeout(() => connect(url), retryMs);',
          '+    if (stopped) return;',
          '+    setStatus(\'coasting\');',
          '+    timer = window.setTimeout(open, delay);',
          '   };',
        ].join('\n'),
      });
      event('acp.tool_call', {
        toolCallId: `step-${attempt.attemptId}-c1`,
        name: 'run_command',
        title: 'pnpm --dir web test',
        kind: 'execute',
        status: 'completed',
        command: 'pnpm --dir web test -- tests/blobCache.test.mjs tests/connection.test.mjs',
        exitCode: 0,
        output: [
          ' ✓ tests/blobCache.test.mjs (6 tests) 18ms',
          ' ✓ tests/connection.test.mjs (9 tests) 31ms',
          '',
          ' Test Files  2 passed (2)',
          '      Tests  15 passed (15)',
        ].join('\n'),
      });
    }
    if (task.taskId === 'hebi8' && attemptNo === 1) {
      event('acp.message_batch', { text: '核对会话和交付记录。', phase: 'commentary' });
      event('acp.message_batch', {
        text: '漫游前后的图片摘要已对齐，先给你报个平安。\n\n',
        source: 'bus_say',
      });
    }
    if (reply) {
      const completed = attempt.state === 'succeeded';
      const primary = task.taskId === 'hebi8';
      event('acp.message_batch', { text: reply, ...(primary && { source: 'bus_say' }),
        ...(completed && { phase: 'final_answer' }) });
      if (completed) {
        (tl.replyEventIds ??= {})[attempt.attemptId] = events.at(-1)!.eventId;
        if (primary) event('acp.message_batch', { text: '已汇总两处工作区的进度。' });
      }
    }
    raw.set(attempt.attemptId, events);
    return attempt;
  }

  function customTurn(
    tl: TaskTimelineResponse,
    promptText: string,
    options: Partial<AttemptView>,
    populate: (
      attempt: AttemptView,
      event: (kind: EventRecord['kind'], payload: EventRecord['payload']) => EventRecord,
      nextSeq: () => number,
    ) => string | undefined,
  ) {
    const task = tl.task;
    const project = boot.projects.find((p) => p.projectId === task.projectId);
    const part = project?.parts?.[0];
    const location = part?.locations[0];
    const attemptNo = tl.attempts.length + 1;
    const startedAt = options.startedAt ?? task.createdAt + attemptNo * 45_000;
    const attempt: AttemptView = {
      attemptId: `${task.taskId}-a${attemptNo}`, attemptNo, taskId: task.taskId, projectId: task.projectId,
      adapter: task.preferredAdapter, machineId: location?.machineId ?? 'hub-node', partId: part?.partId,
      locationId: location?.locationId, isolation: location?.isolation, worktreePath: location?.absPath,
      triggerKind: attemptNo === 1 ? 'initial' : 'followup',
      initiatorActorKind: options.busWakeReason || options.busWakeTicketId ? 'system' : 'human',
      state: 'succeeded', promptText, startedAt,
      finishedAt: startedAt + 17_000, ...options,
    };
    tl.attempts.push(attempt);
    const events: EventRecord[] = [];
    const event = (kind: EventRecord['kind'], payload: EventRecord['payload']): EventRecord => {
      const ev: EventRecord = {
        seq: ++seq, eventId: `event-${seq}`, streamId: attempt.attemptId, taskId: task.taskId,
        attemptId: attempt.attemptId, projectId: task.projectId, kind, actorId: 'mac-node', actorKind: 'runner',
        visibility: 'raw_acp', payload, createdAt: startedAt + events.length * 3_000,
      };
      events.push(ev);
      return ev;
    };
    const replyId = populate(attempt, event, () => ++seq);
    if (replyId && attempt.state === 'succeeded') {
      (tl.replyEventIds ??= {})[attempt.attemptId] = replyId;
    }
    raw.set(attempt.attemptId, events);
    return attempt;
  }

  const parent = addTask(mainId, 'orbit', '个人 ADE 视觉与无感漫游', '切换网络时，让我能接着读刚才的内容。', 'in_review', 3);
  parent.task.humanSubscribed = true;
  parent.sources = [
    { sourceId: 'decision', projectId: 'orbit', taskId: mainId, kind: 'h8s', label: '漫游时保留已读内容', uriOrRef: 'note://roaming', createdAt: now - 420_000 },
    { sourceId: 'transcript', projectId: 'orbit', taskId: mainId, kind: 'h8c', label: '双栏对齐讨论', uriOrRef: 'h8c://mac-node/agent:orbit:layout#id42', createdAt: now - 390_000 },
    { sourceId: 'legacy', projectId: 'orbit', taskId: mainId, kind: 'nmem', label: '早期设计笔记', uriOrRef: 'nmem://mem/design', createdAt: now - 360_000 },
  ];
  // 1. Yesterday human-present turn: expanded 2-up image attachments + mid-turn Say + collapsed process + unmerged injected human input (✓✓) + unified Say carrying body + attached full-width Detail (with timestamp) + folded Done.
  const yesterdayStart = now - 26 * 3_600_000;
  const first = customTurn(
    parent,
    parent.task.goal,
    {
      triggerKind: 'initial',
      initiatorActorKind: 'human',
      startedAt: yesterdayStart,
      finishedAt: yesterdayStart + 28_000,
      attachments: [
        { sha256: media[0].sha256, name: media[0].path, mimeType: 'image/svg+xml', sizeBytes: media[0].content.size },
        { sha256: media[3].sha256, name: media[3].path, mimeType: 'image/png', sizeBytes: media[3].content.size },
      ],
      tokenUsage: { input: 12_800, cachedWrite: 14_200, output: 640, thought: 180 },
    },
    (attempt, event, nextSeq) => {
      event('acp.message_batch', {
        text: '先复现弱网切换并核对连接环与本地媒体缓存，马上给你整理对比表。',
        source: 'bus_say',
      });
      const root = attempt.worktreePath || '/home/orbit/Projects/Orbit';
      event('acp.thought_batch', {
        text:
          '检查连接状态与已读图片对象地址在重连前后的稳定性。\n\n' +
          '先读取 `src/connection.ts` 与 `src/media.ts`，确认重连时不会清空已缓存的 `blob:` URL。',
      });
      event('acp.tool_call', {
        toolCallId: `step-${attempt.attemptId}-1`,
        name: 'read_file',
        title: 'src/connection.ts',
        kind: 'read',
        status: 'completed',
        locations: [{ path: `${root}/src/connection.ts`, line: 1, endLine: 48 }],
      });
      event('acp.tool_call', {
        toolCallId: `step-${attempt.attemptId}-2`,
        name: 'read_file',
        title: 'src/media.ts',
        kind: 'read',
        status: 'completed',
        locations: [{ path: `${root}/src/media.ts`, line: 12, endLine: 52 }],
      });
      parent.inTurnInputs = [
        {
          inputId: 'input-illustration',
          attemptId: attempt.attemptId,
          seq: nextSeq(),
          createdAt: attempt.startedAt + 11_000,
          body: '请把插图也留在正文里。',
        },
      ];
      const sayWithDetailEv = event('acp.message_batch', {
        text: '收到，插图和阅读笔记都会留在正文流里；切换前后的表现整理在下方的对照卡片中。',
        detail:
          '### 网络切换与已读媒体对照\n\n' +
          '| 场景 | 连接轨道 | 正文与插图 | 草稿与批注 |\n' +
          '| --- | --- | --- | --- |\n' +
          '| 正常在轨 | 实线轨道环 | 即时渲染并按摘要缓存 | 正常提交 |\n' +
          '| 弱网漫游 | 虚线过渡态 | 保留已读正文与原图地址 | 暂存待恢复 |\n' +
          '| 夜间休眠 | 静止表盘 | 保持完整阅读与跳转 | 锁定写入 |\n\n' +
          '连接状态移到了右侧轨道环，切网时不会重置阅读位置。' +
          '如果想顺手微调弱网参数，可以直接在句中切换 {{ui:seg id="conc" options="2|4*|6" label="并发" info="~~旧上限 2 路~~ → **默认 4 路并发**\\n弱网时会自动降级至 `2`"}} 并开启或关闭 {{ui:toggle id="prefetch" label="漫游预取" value=true info="~~仅切换时拉取~~ → **提前预热近 3 轮** `blob` 缓存"}}：\n\n' +
          '```orbit-ui id="roaming-tune" mode="async"\n' +
          '{"type":"seg","id":"evict","label":"淘汰策略","value":"balanced","info":"选择弱网缓存替换规则，支持悬停查看旧方案对照","options":[{"value":"strict","label":"保守省流","info":"~~全量预取~~ → **仅缓存当前可见消息**\\n适合按流量计费网络"},{"value":"balanced","label":"均衡（推荐）","info":"~~固定 128 MB~~ → **按 LRU 自动淘汰** `> 7d` 旧缓存"}]}\n' +
          '{"type":"slider","id":"mem","label":"本地 Blob 缓存上限","min":64,"max":512,"step":32,"value":256,"unit":"MB","info":"~~旧默认 128 MB~~ → **推荐 256 MB**\\n超限时按 `LRU` 顺序淘汰"}\n' +
          '{"type":"metric","id":"est","items":[{"label":"预计冷启","expr":"round(320 / $conc + ($mem > 256 ? 15 : 0))","unit":"ms"},{"label":"预估命中率","expr":"min(99, round(86 + $mem / 32 + ($prefetch ? 2 : 0)))","unit":"%"}]}\n' +
          '{"type":"action","id":"apply_tune","label":"按此参数直接验证","mode":"sync"}\n' +
          '```',
        source: 'bus_say',
      });
      event('acp.message_batch', { text: 'Done.' });
      return sayWithDetailEv.eventId;
    },
  );
  const cache = addTask('cache', 'orbit', 'Blob 不可变本地缓存', '验证媒体在弱网下的表现。', 'done', 5);
  turn(cache, cache.task.goal, '## 两次读取，只有一次网络请求\n\n按内容摘要找到同一份图片。重连前后，页面使用的对象地址保持不变。\n\n- 首次读取失败可手动重试\n- 已有的图和文档可以离线查看',
    { tokenUsage: { input: 11_400, cachedRead: 8_600, output: 780 } });
  const layout = addTask('spacing', 'orbit', '分屏输入基线', '缩窄右栏并检查输入区是否齐平。', 'running', 1);
  const layoutAttempt = turn(layout, layout.task.goal, '正在比对窄窗、多行输入和附带批注时的两侧高度。', { state: 'running', finishedAt: null });
  layout.task.activeAttemptId = layoutAttempt.attemptId;
  layout.task.activeAttemptState = 'running';
  layout.pendingInputs.push({
    inputId: 'inp-spacing-pending-1',
    taskId: layout.task.taskId,
    projectId: layout.task.projectId,
    kind: 'followup',
    source: 'human',
    body: '顺便确认一下移动端宽屏抽屉收起后的底栏高度。',
    payload: { mode: 'inject' },
    position: 1,
    state: 'queued',
    createdAt: now - 15_000,
    updatedAt: now - 15_000,
  });
  layout.task.queuedInputCount = 1;
  const reviewer = addTask('reviewer', 'orbit', '缓存交叉审查', '复核离线读取结果。', 'in_review', 4);
  const reviewerAttempt = turn(reviewer, reviewer.task.goal, '已核对图片缓存，等待最后一轮审查。',
    { sessionResetReason: 'resume_fallback', tokenUsage: { input: 24_600, cachedWrite: 19_000, output: 540 } });
  const recoveryContent = [
    '## Current Focus & Why',
    '复核离线读取结果。',
    '',
    '## Pure Human Verbatim',
    '- [inp_preview_1] 切换网络时，让我能接着读刚才的内容，确保弱网前后图片对象地址不变。',
    '',
    '## Live Working Set',
    '- Worktree: /home/orbit/Projects/hebi8-orbit (branch design/lunar)',
    '- Changed files: src/connection.ts, src/media.ts',
  ].join('\n');
  reviewer.events.push({
    seq: ++seq,
    eventId: `event-${seq}`,
    streamId: `task:${reviewer.task.taskId}`,
    projectId: reviewer.task.projectId,
    taskId: reviewer.task.taskId,
    attemptId: reviewerAttempt.attemptId,
    actorKind: 'runner',
    actorId: 'mac-node',
    kind: 'attempt.state_changed',
    visibility: 'timeline',
    payload: {
      state: 'running',
      contextInjection: {
        kind: 'session_recovery',
        reason: 'resume_fallback',
        targetAdapter: 'agy',
        units: Math.ceil(new TextEncoder().encode(recoveryContent).length / 3),
        content: recoveryContent,
      },
    },
    createdAt: reviewerAttempt.startedAt,
  });
  const serial = addTask('serial', 'orbit', '串行发布检查', '等待前序审查通过后执行。', 'waiting_resource', 6);
  turn(serial, serial.task.goal, '已整理发布检查清单。',
    { tokenUsage: { input: 6_200, cachedRead: 4_800, output: 310 } });
  const verify = addTask('verify', 'orbit', '核对回读现场', '核对中断时的现场。', 'in_review', 7);
  turn(verify, verify.task.goal, '', {
    state: 'needs_verification', errorDetail: '执行中断，等待人工核对。',
    tokenUsage: { input: 9_500, cachedRead: 7_200, output: 190 },
  });
  layout.task.afterTaskId = reviewer.task.taskId;
  serial.task.afterTaskId = cache.task.taskId;
  for (const child of [cache, layout, reviewer, serial, verify]) {
    child.task.settlePolicy = 'barrier';
    child.task.barrierGroup = child === serial || child === verify ? 'publish' : 'layout';
    child.task.parentTaskId = mainId;
    child.task.rootTaskId = mainId;
    child.task.delegatedByAttemptId = first.attemptId;
    child.task.delegatedRole = child.task.taskId;
    child.parentSummary = parent.task;
    child.contextUsage!.used = child === cache ? 38_000 : 25_000;
  }
  parent.task.childCount = 5;
  parent.task.activeChildCount = 3;

  function children(parentTaskId: string, includeArchived = false): ChildTaskView[] {
    return [...timelines.values()]
      .filter(({ task }) => task.parentTaskId === parentTaskId && (includeArchived || !task.archivedAt))
      .map(({ task, attempts, runtimeConfig }) => {
        const { usage, coldResets } = summarizeAttemptsUsage(attempts, raw);
        return {
          ...task, parentTaskId, machineId: attempts.at(-1)?.machineId, model: runtimeConfig?.model,
          openApprovalCount: 0, attemptCount: attempts.length,
          ...(usage ? { tokenUsage: usage } : {}),
          ...(coldResets > 0 ? { coldResetCount: coldResets } : {}),
        };
      });
  }

  function tokenUsage(taskId: string): TaskTokenUsageSummary | undefined {
    const tl = timelines.get(taskId);
    if (!tl) return undefined;
    const selfStats = summarizeAttemptsUsage(tl.attempts, raw);
    const directChildren = [...timelines.values()].filter(
      (cand) => cand.task.taskId !== taskId && cand.task.parentTaskId === taskId,
    );
    let childrenUsage: TokenUsage | null = null;
    let coldResets = selfStats.coldResets;
    for (const ch of directChildren) {
      const chStats = summarizeAttemptsUsage(ch.attempts, raw);
      childrenUsage = addUsage(childrenUsage, chStats.usage);
      coldResets += chStats.coldResets;
    }
    if (!selfStats.usage && !childrenUsage && coldResets === 0) return undefined;
    const total = addUsage(addUsage(null, selfStats.usage), childrenUsage);
    const rollup: TaskTokenUsageSummary = {
      ...(selfStats.usage ? { self: selfStats.usage } : {}),
      ...(childrenUsage ? { children: childrenUsage } : {}),
      ...(total ? { total } : {}),
      ...(directChildren.length > 0 ? { childCount: directChildren.length } : {}),
      ...(coldResets > 0 ? { coldResetCount: coldResets } : {}),
    };
    tl.tokenUsage = rollup;
    return rollup;
  }

  const second = turn(parent, '', '## 月影下的连续画布\n\n插图和阅读笔记已放在下方。展开原图可以查看细节，设计稿和笔记可以并排审阅。', {
    triggerKind: 'child_result', outputDeliveryId: deliveryId,
    startedAt: now - 160_000,
    finishedAt: now - 140_000,
    tokenUsage: { input: 4_200, cachedRead: 14_200, output: 920, thought: 260 },
    childResult: {
      childTaskId: 'cache', childTitle: cache.task.title, childState: 'succeeded', childRole: 'cache',
      summary: '**离线回读通过**\n\n同一份图片在两次切换网络后仍可查看。\n\n- 哈希命中\n- 未重复请求',
    },
  }, true);
  const delivery: DeliveryView = {
    deliveryId, projectId: 'orbit', taskId: mainId, attemptId: second.attemptId, sourceMachineId: 'mac-node',
    repoIdentity: 'orbit', baseSha: 'b17d034'.padEnd(40, '1'), headSha: 'ea804ac'.padEnd(40, '2'),
    gitRef: 'refs/heads/design/lunar', kind: 'mixed', summary: '切换网络后继续阅读', ryugiSyncState: 'none',
    manifest: { filesChanged: 1, insertions: diffFile.insertions, deletions: diffFile.deletions, blobs: blobs.slice(0, 3), worktreePath: second.worktreePath },
    lateArrival: false, pinned: false, openAnnotations: 0, createdAt: parent.task.updatedAt,
  };
  parent.task.latestDeliveryId = deliveryId;
  parent.task.latestDeliveryHead = delivery.headSha;
  parent.deliveries.push(delivery, {
    ...delivery, deliveryId: lateDeliveryId, attemptId: first.attemptId, kind: 'code_diff',
    headSha: 'da74f05'.padEnd(40, '3'), gitRef: 'refs/orbit/deliveries/' + lateDeliveryId,
    summary: '断线期间保存的变更', lateArrival: true, pinned: true,
    manifest: { ...delivery.manifest, blobs: [], worktreePath: first.worktreePath },
  });
  parent.task.deliveryCount = parent.deliveries.length;

  // 3. Unattended bus wakeup turn: WakeupRail + collapsed process + standard Response card (zero `.u` bubble, zero chatty Say)
  let thirdResponseEventId = '';
  customTurn(
    parent,
    '[Bus Wakeup · timer]\n\nDirect messages:\n- from timer:ci-watch (msg_id=msg-lunar-ci): 核对漫游切换后的媒体缓存回归测试结果',
    {
      triggerKind: 'followup',
      initiatorActorKind: 'system',
      busWakeReason: 'timer',
      busWakeTicketId: 'wt-lunar-ci',
      startedAt: now - 110_000,
      finishedAt: now - 92_000,
      tokenUsage: { input: 2_200, cachedRead: 11_400, output: 420 },
    },
    (attempt, event) => {
      event('acp.thought_batch', { text: '定时唤醒触发，运行媒体缓存与分屏对齐回归套件并汇总结果。' });
      event('acp.tool_call', {
        toolCallId: `step-${attempt.attemptId}-1`,
        name: 'run_command',
        title: 'pnpm --dir web test',
        kind: 'execute',
        status: 'completed',
        command: 'pnpm --dir web test',
        exitCode: 0,
        output: ' Test Files  42 passed (42)\n      Tests  318 passed (318)\n   Duration  3.84s',
      });
      const responseEv = event('acp.message_batch', {
        text:
          '### 媒体缓存与分屏回归结果\n\n' +
          '- 弱网重连前后 Blob 对象地址保持不变，无重复网络请求\n' +
          '- 主会话与分屏抽屉 Composer 维持 `Δtop = 0px / Δheight = 0px`\n' +
          '- 全量前端测试通过\n\n' +
          '可以在下方交互画布中直接试算缓存上限与并发参数，选中方案后带入对话：\n\n' +
          '```orbit-html id="cache-budget-sim" title="缓存与并发参数试算" height=268\n' +
          '<style>\n' +
          '  .wrap{padding:14px 16px;display:grid;gap:12px;background:var(--bg);color:var(--fg)}\n' +
          '  .grid{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:10px}\n' +
          '  .card{padding:10px 12px;border:1px solid var(--line);border-radius:9px;background:var(--bg-elev);display:grid;gap:6px}\n' +
          '  .lbl{font-size:11px;color:var(--muted);display:flex;justify-content:space-between}\n' +
          '  .val{font-family:var(--mono);color:var(--fg)}\n' +
          '  input[type=range]{width:100%;accent-color:var(--acc)}\n' +
          '  .sum{display:flex;align-items:center;justify-content:space-between;gap:10px;padding:10px 12px;border:1px solid var(--line);border-radius:9px;background:var(--paper)}\n' +
          '  .meta{font-size:12px;color:var(--muted)}\n' +
          '  .meta b{color:var(--fg);font-family:var(--mono)}\n' +
          '  .btn{height:28px;padding:0 12px;border-radius:99px;border:1px solid var(--acc);background:transparent;color:var(--fg);cursor:pointer;font-size:12px}\n' +
          '  .btn:hover{background:color-mix(in srgb,var(--acc) 16%,transparent)}\n' +
          '</style>\n' +
          '<div class="wrap">\n' +
          '  <div class="grid">\n' +
          '    <label class="card"><span class="lbl">历史回放并发 <span class="val" id="cVal">2</span></span><input id="conc" type="range" min="1" max="6" value="2"></label>\n' +
          '    <label class="card"><span class="lbl">本地 Blob 预算 (MB) <span class="val" id="mVal">128</span></span><input id="mem" type="range" min="64" max="512" step="32" value="128"></label>\n' +
          '  </div>\n' +
          '  <div class="sum">\n' +
          '    <div class="meta">预计冷启耗时 <b id="lat">180ms</b> · 命中率 <b id="hit">94%</b></div>\n' +
          '    <button type="button" class="btn" id="pick">应用该参数组合</button>\n' +
          '  </div>\n' +
          '</div>\n' +
          '<script>\n' +
          '  const concEl = document.getElementById("conc");\n' +
          '  const memEl = document.getElementById("mem");\n' +
          '  const cVal = document.getElementById("cVal");\n' +
          '  const mVal = document.getElementById("mVal");\n' +
          '  const latEl = document.getElementById("lat");\n' +
          '  const hitEl = document.getElementById("hit");\n' +
          '  function apply(st) {\n' +
          '    if (!st) return;\n' +
          '    if (typeof st.conc === "number") concEl.value = String(st.conc);\n' +
          '    if (typeof st.mem === "number") memEl.value = String(st.mem);\n' +
          '    render(false);\n' +
          '  }\n' +
          '  function render(persist) {\n' +
          '    const conc = Number(concEl.value);\n' +
          '    const mem = Number(memEl.value);\n' +
          '    cVal.textContent = String(conc);\n' +
          '    mVal.textContent = String(mem);\n' +
          '    const lat = Math.max(70, Math.round(320 / conc + (mem > 256 ? 15 : 0)));\n' +
          '    const hit = Math.min(99, Math.round(86 + mem / 32));\n' +
          '    latEl.textContent = lat + "ms";\n' +
          '    hitEl.textContent = hit + "%";\n' +
          '    if (persist) window.orbit.setState({ conc, mem });\n' +
          '  }\n' +
          '  apply(window.orbit.getState());\n' +
          '  render(false);\n' +
          '  window.orbit.onState(apply);\n' +
          '  concEl.addEventListener("input", () => render(true));\n' +
          '  memEl.addEventListener("input", () => render(true));\n' +
          '  document.getElementById("pick").addEventListener("click", () => {\n' +
          '    const conc = Number(concEl.value);\n' +
          '    const mem = Number(memEl.value);\n' +
          '    window.orbit.select({\n' +
          '      label: "并发 " + conc + " / 缓存 " + mem + "MB",\n' +
          '      text: "按试算结果采用历史回放并发=" + conc + "、本地 Blob 缓存上限=" + mem + "MB。",\n' +
          '      state: { conc, mem }\n' +
          '    });\n' +
          '  });\n' +
          '</script>\n' +
          '```',
        phase: 'final_answer',
      });
      thirdResponseEventId = responseEv.eventId;
      return responseEv.eventId;
    },
  );

  // 4. Human follow-up carrying `[引用要点]` + `[界面交互调整]` collapsible `｜` bars, pure UI click rail, and a 2-Say left-avatar cluster with non-adjacent TG inline quote bar.
  customTurn(
    parent,
    `深浅两套色板下，细边和对话节奏都确认过了吗？\n\n[引用要点]\n> 弱网重连前后 Blob 对象地址保持不变，无重复网络请求 (ref: ${thirdResponseEventId})\n\n[界面交互调整]\n- 并发: 4\n- 本地 Blob 缓存上限: 256 MB`,
    {
      triggerKind: 'followup',
      initiatorActorKind: 'human',
      voiceMode: true,
      startedAt: now - 65_000,
      finishedAt: now - 48_000,
      tokenUsage: { input: 1_800, cachedRead: 12_800, output: 190 },
    },
    (attempt, event, nextSeq) => {
      event('acp.thought_batch', { text: '核对暗色与浅色语义 token 下的卡片边界与 Say 间距。' });
      event('acp.tool_call', { toolCallId: `step-${attempt.attemptId}-1`, name: 'read', title: 'web/src/index.css', status: 'completed' });
      parent.inTurnInputs = [
        ...(parent.inTurnInputs ?? []),
        {
          inputId: 'input-ui-action-preview',
          attemptId: attempt.attemptId,
          seq: nextSeq(),
          createdAt: attempt.startedAt + 4_000,
          body: '[界面交互操作] 按此参数直接验证\n- 淘汰策略: 均衡（推荐）\n- 本地 Blob 缓存上限: 256 MB',
        },
      ];
      event('acp.message_batch', {
        text: '先同步一下：暗色与浅色下的 `1px` 细边和紧凑气泡间距已经全部核对完成。',
        source: 'bus_say',
      });
      const sayEv = event('acp.message_batch', {
        text: '都核对过了：暗色与浅色下的 `1px` 细边已经对齐，Say 对话流不再套多余卡片框。',
        spoken: 'はい、両方とも確認済みです。ダークもライトも細い枠線とカードのトーンがきれいに揃っているので、そのままレビューできますよ。',
        source: 'bus_say',
        replyTo: thirdResponseEventId,
        phase: 'final_answer',
      });
      event('acp.message_batch', { text: '已通过 bus_say 向用户确认完毕。' });
      return sayEv.eventId;
    },
  );

  const folder = addTask('field', 'notes', '整理沿岸观测手记', '把沿岸观测整理成一篇手记，并把潮位数据单独保留。', 'in_review', 18);
  folder.task.humanSubscribed = true;
  turn(folder, folder.task.goal, '## 潮水退去以后\n\n将三次观测按潮位排序，合并了重复的地点描述。手记和原始数据分别保存在当前目录中。', {
    tokenUsage: { input: 8_400, cachedRead: 5_600, output: 620 },
    folderChanges: { totalAdds: 23, totalDels: 6, files: [
      { path: 'shoreline.md', kind: 'mod', insertions: 15, deletions: 6 },
      { path: 'tides.csv', kind: 'add', insertions: 8, deletions: 0 },
    ] },
  });
  const approval = addTask('tides', 'atlas', '更新潮汐采样表', '检查并合入本周新增的采样点。', 'waiting_approval', 8);
  approval.task.humanSubscribed = true;
  const pending = turn(approval, approval.task.goal, '采样点已核对，等待确认写入汇总表。', { state: 'waiting_approval', finishedAt: null });
  approval.task.activeAttemptId = pending.attemptId;
  approval.task.activeAttemptState = 'waiting_approval';
  approval.approvals.push({
    approvalId: 'update-atlas', taskId: 'tides', projectId: 'atlas', attemptId: pending.attemptId,
    kind: 'acp_tool_permission', actionName: '更新汇总表', targetEnv: 'atlas', inputSha: '', payloadSha256: '',
    payload: { path: 'samples.csv' }, requestedBy: 'agent', state: 'pending', createdAt: now - 480_000,
    expiresAt: now + 3_600_000, options: [{ id: 'allow', label: '允许一次', kind: 'allow_once' }, { id: 'reject', label: '拒绝', kind: 'reject_once' }],
  });

  for (const [id, project, title, goal, reply, status, age] of [
    ['export', 'atlas', '修复海图导出边界', '核对矢量导出后被裁掉的坐标轴。', '已定位到左侧留白不足。', 'failed', 23],
    ['mapping', 'atlas', '校准海岸线等高线', '比对低潮线与岸线。', '正在核对三个样本区间。', 'running', 12],
    ['context', 'orbit', '上下文连续性收敛', '整理接续时需要的上下文。', '保留了最近的决策和未完成的验证。', 'done', 95],
    ['palette', 'notes', '晨昏色板采集', '整理几组蓝灰色的参考。', '浅色纸面和夜间底色已经分开标注。', 'done', 120],
    ['typography', '_scratch', '衬线数字的选择', '找一组适合表盘的罗马数字。', '衬线体的横竖对比更适合细刻度。', 'done', 184],
    ['archive', 'orbit', '归档旧版导航草图', '整理上个版本的导航草图。', '已记录四个入口的顺序。', 'done', 1500],
  ] as const) {
    const tl = addTask(id, project, title, goal, status, age);
    const attempt = turn(tl, goal, reply, {
      state: status === 'done' ? 'succeeded' : status,
      ...(id === 'export'
        ? { sessionResetReason: 'resume_fallback', tokenUsage: { input: 31_200, output: 410 } }
        : {}),
    });
    if (status === 'running') {
      tl.task.activeAttemptId = attempt.attemptId;
      tl.task.activeAttemptState = 'running';
      attempt.finishedAt = null;
    }
    if (id === 'palette') {
      attempt.outputDeliveryId = 'swatches';
      tl.task.latestDeliveryId = attempt.outputDeliveryId;
      tl.task.deliveryCount = 1;
      tl.deliveries.push({
        ...delivery, deliveryId: attempt.outputDeliveryId, projectId: project, taskId: id, attemptId: attempt.attemptId,
        kind: 'ryugi_artifact', summary: title, sourceMachineId: attempt.machineId, createdAt: tl.task.updatedAt,
        repoIdentity: project, headSha: '', baseSha: '', gitRef: '',
        manifest: { filesChanged: 0, insertions: 0, deletions: 0, blobs: [blobs[3], blobs[4]] },
      });
    }
    if (id === 'context') {
      tl.task.humanSubscribed = true;
      customTurn(
        tl,
        '[Bus Wakeup · timer]\n\nDirect messages:\n- from schedule:sc-context-watch (msg_id=msg-ctx-1): 检查主干依赖与 CI 状态，无变化保持静默',
        {
          triggerKind: 'followup',
          initiatorActorKind: 'system',
          turnPresenceMode: 'subscribed_wakeup',
          busWakeReason: 'timer',
          busWakeTicketId: 'wt-ctx-silent-1',
          startedAt: now - 480_000,
          finishedAt: now - 472_000,
          tokenUsage: { input: 1_600, cachedRead: 7_200, output: 50 },
        },
        (att, event) => {
          event('acp.thought_batch', { text: '核对工作流运行队列，尚在执行中，保持静默不打扰用户。' });
          event('acp.tool_call', { toolCallId: `step-${att.attemptId}-1`, name: 'shell', title: 'check-ci-queue', status: 'completed' });
          event('acp.message_batch', { text: '队列仍在运行，无新动态，保持静默。' });
          return undefined;
        },
      );
      customTurn(
        tl,
        '[Bus Wakeup · timer]\n\nDirect messages:\n- from schedule:sc-context-watch (msg_id=msg-ctx-2): 检查主干依赖与 CI 状态，无变化保持静默',
        {
          triggerKind: 'followup',
          initiatorActorKind: 'system',
          turnPresenceMode: 'subscribed_wakeup',
          busWakeReason: 'timer',
          busWakeTicketId: 'wt-ctx-silent-2',
          startedAt: now - 240_000,
          finishedAt: now - 234_000,
          tokenUsage: { input: 1_550, cachedRead: 7_400, output: 40 },
        },
        (att, event) => {
          event('acp.thought_batch', { text: '二次检查依赖更新与测试状态，暂无新动态，继续静默等待。' });
          event('acp.tool_call', { toolCallId: `step-${att.attemptId}-1`, name: 'shell', title: 'check-ci-queue', status: 'completed' });
          return undefined;
        },
      );
      customTurn(
        tl,
        '[Bus Wakeup · feed_alert]\n\nSubscribed feed alerts:\n- [example-org/orbit-app] CI · success',
        {
          triggerKind: 'followup',
          initiatorActorKind: 'system',
          turnPresenceMode: 'subscribed_wakeup',
          busWakeReason: 'feed_alert',
          busWakeTicketId: 'wt-ctx-say-1',
          startedAt: now - 60_000,
          finishedAt: now - 52_000,
          tokenUsage: { input: 2_100, cachedRead: 8_100, output: 110 },
        },
        (_att, event) => {
          event('acp.thought_batch', { text: '收到主干 CI 通过事件，按需用 bus_say 通知用户。' });
          const sayEv = event('acp.message_batch', {
            text: '刚刚监控到 `example-org/orbit-app` 主干 CI 已全部通过，可以继续下一步验证。',
            source: 'bus_say',
            phase: 'final_answer',
          });
          event('acp.message_batch', { text: '已通过 bus_say 通知用户。' });
          return sayEv.eventId;
        },
      );
    }
    if (id === 'archive') tl.task.archivedAt = now - 1_800_000;
  }

  const survey = addTask('survey', 'atlas', '潮位采样复核', '比对海图与采样结果。', 'done', 2600);
  turn(survey, survey.task.goal, '采样结果已整理。', { machineId: 'mac-node' });
  turn(survey, '再核对一次。', '复核完成。', { machineId: 'hub-node' });
  survey.task.archivedAt = now - 7_200_000;
  const log = addTask('daybook', 'notes', '海岸日记', '整理日记。', 'done', 3100);
  turn(log, log.task.goal, '日记已整理。', { machineId: 'retired-node' });
  log.task.archivedAt = now - 86_400_000;
  const draft = addTask('outline', 'notes', '观测提纲', '整理观测提纲。', 'done', 4600);
  draft.task.archivedAt = now - 172_800_000;

  const pa = addTask('hebi8', '_pa', 'Hebi8 主对话', '今天可以从哪里接着做？', 'in_review', 2);
  const paFirstAttempt = turn(pa, pa.task.goal, '两处工作可以接着看。\n\n[漫游设计稿](#/t/lunar) 里有最新的交互和代码差异。\n\n[沿岸手记](#/t/field) 已经整理好，原始潮位数据保留在目录中。',
    { startedAt: now - 25 * 3_600_000, finishedAt: now - 25 * 3_600_000 + 20_000, tokenUsage: { input: 12_400, cachedRead: 9_800, output: 340 } });
  const paProbe = addTask(
    'hebi8-probe',
    'orbit',
    '核对弱网缓存与分屏测试',
    '只读核查弱网媒体缓存与分屏基线测试状态，汇总给 Hebi8。',
    'done',
    4,
  );
  paProbe.task.parentTaskId = pa.task.taskId;
  paProbe.task.rootTaskId = pa.task.taskId;
  paProbe.task.delegatedByAttemptId = paFirstAttempt.attemptId;
  paProbe.task.delegatedRole = 'researcher';
  paProbe.parentSummary = { ...pa.task, isHebi8Main: true };
  paProbe.contextUsage!.used = 22_000;
  turn(
    paProbe,
    paProbe.task.goal,
    '## 只读核查结论\n\n- 弱网重连前后 `blob:` 对象地址保持不变\n- 主会话与分屏抽屉 Composer 维持等高基线\n- 15 项核心单测全部通过，无回归',
    {
      startedAt: paFirstAttempt.startedAt + 5_000,
      finishedAt: paFirstAttempt.startedAt + 24_000,
      tokenUsage: { input: 6_400, cachedRead: 4_100, output: 360, thought: 140 },
    },
    true,
  );
  pa.task.childCount = 1;
  pa.task.activeChildCount = 0;
  const paFirstSayId = raw.get(paFirstAttempt.attemptId)?.find((ev) => ev.payload?.source === 'bus_say')?.eventId;
  // Consecutive silent background timer patrols (auto-folded into a single quiet disclosure)
  customTurn(
    pa,
    '[Bus Wakeup · timer]\n\nDirect messages:\n- from timer:ci-watch (msg_id=msg-pa-p1): 巡检主仓 CI 与待办信箱，无新动态保持静默',
    {
      triggerKind: 'followup',
      initiatorActorKind: 'system',
      busWakeReason: 'timer',
      busWakeTicketId: 'wt-pa-patrol-1',
      startedAt: now - 600_000,
      finishedAt: now - 590_000,
      tokenUsage: { input: 1_800, cachedRead: 9_200, output: 60 },
    },
    (attempt, event) => {
      event('acp.thought_batch', { text: '检查 CI 状态与未读信箱，当前仍在排队，无需打扰用户。' });
      event('acp.tool_call', { toolCallId: `step-${attempt.attemptId}-1`, name: 'shell', title: 'check-ci-status', status: 'completed' });
      event('acp.message_batch', { text: 'CI 仍在运行，无新动态，保持静默。' });
      return undefined;
    },
  );
  customTurn(
    pa,
    '[Bus Wakeup · timer]\n\nDirect messages:\n- from timer:ci-watch (msg_id=msg-pa-p2): 巡检主仓 CI 与待办信箱，无新动态保持静默',
    {
      triggerKind: 'followup',
      initiatorActorKind: 'system',
      busWakeReason: 'timer',
      busWakeTicketId: 'wt-pa-patrol-2',
      startedAt: now - 300_000,
      finishedAt: now - 291_000,
      tokenUsage: { input: 1_700, cachedRead: 9_400, output: 45 },
    },
    (attempt, event) => {
      event('acp.thought_batch', { text: '再次检查构建队列，暂无新变化，继续静默等待。' });
      event('acp.tool_call', { toolCallId: `step-${attempt.attemptId}-1`, name: 'shell', title: 'check-ci-status', status: 'completed' });
      return undefined;
    },
  );
  // Wakeup with Say report and cross-directory jump card
  customTurn(
    pa,
    '[Bus Wakeup · feed_alert]\n\nSubscribed feed alerts:\n- [orbit-ci][info] 漫游与分屏回归测试已通过',
    {
      triggerKind: 'followup',
      initiatorActorKind: 'system',
      busWakeReason: 'feed_alert',
      busWakeTicketId: 'wt-pa-alert-1',
      startedAt: now - 90_000,
      finishedAt: now - 78_000,
      tokenUsage: { input: 2_600, cachedRead: 10_100, output: 140 },
    },
    (_attempt, event) => {
      event('acp.thought_batch', { text: '收到回归通过通知，简短同步给用户并附上项目会话入口。' });
      const sayEv = event('acp.message_batch', {
        text: '刚收到订阅通知，[漫游设计稿](#/t/lunar) 的全套测试和构建已经通过，可以直接过去看代码差异。',
        source: 'bus_say',
        ...(paFirstSayId ? { replyTo: paFirstSayId } : {}),
        phase: 'final_answer',
      });
      event('acp.message_batch', { text: '已通过 bus_say 通知用户。' });
      return sayEv.eventId;
    },
  );

  for (const id of timelines.keys()) {
    tokenUsage(id);
  }

  const line: Hebi8LineNode[] = [];
  function segment(title: string, summary: string, hours: number, covers?: string[], turns = 1): Hebi8LineNode {
    const from = now - (hours + 1) * 3_600_000;
    const to = from + 3_600_000;
    const start = 1 + line.reduce((n, item) => n + (item.attemptRange?.turnCount ?? 0), 0);
    const end = start + turns - 1;
    const node: Hebi8LineNode = {
      v: 1, id: `node-${line.length + 1}`, kind: covers ? 'fold' : 'segment', level: covers ? 1 : 0, seq: line.length + 1,
      title, tags: covers ? ['orbit', 'ade', 'fold'] : ['orbit', 'preview'], summary, summaryQuality: 'written', covers, coversFromMs: from, coversToMs: to, createdAtMs: to,
      attemptRange: covers ? undefined : {
        startAttemptId: `hebi8-a${start}`, endAttemptId: `hebi8-a${end}`,
        startAttemptNo: start, endAttemptNo: end, turnCount: turns,
      },
      coversFrom: new Date(from).toISOString(), coversTo: new Date(to).toISOString(), createdAt: new Date(to).toISOString(),
    };
    line.push(node);
    return node;
  }
  const a = segment('目录与设备', '将手记和项目放在不同的工作区。', 30);
  const b = segment('设计稿审阅', '用全宽模式检查横向设计图。', 26);
  const merged = segment('跨目录工作流', '用跳转卡片在手记、图稿和代码之间切换。', 24, [a.id, b.id]);
  a.foldedInto = b.foldedInto = merged.id;
  segment('输入与审阅', '主会话和分屏共用同一个输入区。', 4);
  return { timelines, raw, children, tokenUsage, delivery, pa, line, segment, addTask, turn };
}
