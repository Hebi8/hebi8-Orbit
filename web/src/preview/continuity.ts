import type {
  Adapter, ContextDecision, ContextInputRecord, RecordContextDecisionRequest, TaskContextDecisionsResponse,
  TaskTimelineResponse, WorkingViewResponse,
} from '../generated/protocol';
import { type api, ApiError, assertWorkWrite } from '../lib/api';
import { decisionKey, decisionKeyParts, humanQuotes } from '../lib/continuity';

const encoder = new TextEncoder();
const bytes = (text: string) => encoder.encode(text).byteLength;
const units = (text: string) => Math.ceil(bytes(text) / 3);
function withinBudget(text: string, budget: number) {
  const { read } = encoder.encodeInto(text, new Uint8Array(budget * 3));
  return text.slice(0, read);
}
const prefix = '<system_delta>网络已切换</system_delta>\n';
const quote = '切换网络时保留已加载的图片和阅读位置。🌙';
const pending = '尚未派发的修改草稿';

function inputsFor(tl: TaskTimelineResponse): ContextInputRecord[] {
  const { taskId, parentTaskId, createdAt } = tl.task;
  if (!tl.attempts.length || (parentTaskId && taskId !== 'cache')) return [];
  const inputId = taskId + '-input';
  const base = { taskId, createdAt, actorKind: 'human', actorId: 'human', provenance: 'human_direct', hasVerifiedHuman: true } as const;
  const rawBody = prefix + quote;
  const pendingSHA = 'd0fc5bac77d932accb8ef1b21acf420900f86978b9b1fa2ac054dacb2fc09822';
  return [
    { ...base, inputId: inputId + '-queued', rawBody: pending, rawSha256: pendingSHA, turnNo: 0,
      parts: [{ partId: 'queued', text: pending, startByte: 0, endByte: bytes(pending), sha256: pendingSHA, kind: 'human', trusted: true }] },
    { ...base, inputId, attemptId: tl.attempts[0].attemptId, turnNo: 1, rawBody,
      rawSha256: '6fc62bbf64b637b0092380c5dcd5a3a54f1a923b3e7325d9a8b7f58b4db75c2c',
      parts: [
        { partId: 'delta', text: prefix, startByte: 0, endByte: bytes(prefix), kind: 'system_delta', trusted: false,
          sha256: '0a2ef7aa99eeee53ef16d93ec3e7568521be9ea7ae49403d291d1fc140bbe9e0' },
        { partId: 'human', text: quote, startByte: bytes(prefix), endByte: bytes(rawBody), kind: 'human', trusted: true,
          sha256: 'ef1733ca9c138124d0786d5c7d332be9e06f024f0ae9ce9b2b146c1f0fcc4007' },
      ] },
  ];
}

function sampleHistory(tl: TaskTimelineResponse): ContextDecision[] {
  const { taskId, createdAt } = tl.task;
  if (!['lunar', 'hebi8', 'cache', 'spacing'].includes(taskId)) return [];
  const [source] = humanQuotes(inputsFor(tl));
  const baseline: ContextDecision = {
    taskId, id: taskId + '-preserve', ruleId: 'media', scope: { task: taskId, artifact: '图片', condition: '网络切换' },
    change: 'preserve', effect: { requirement: '保留已加载的图片', why: '漫游时可以接着阅读。' },
    authority: 'confirmed_human', createdAt, recordedSeq: 11,
    ...(source && { ...source, effectiveFrom: source.inputId }),
  };
  return [
    baseline,
    { taskId, id: taskId + '-proposed', ruleId: baseline.ruleId, scope: baseline.scope, change: 'replace',
      effect: { summary: '保留图片并恢复阅读位置', why: '避免重新定位。' },
      authority: 'candidate_unverified', recordedSeq: 12, createdAt: createdAt + 1 },
    { taskId, id: taskId + '-offline', ruleId: 'offline', scope: { task: taskId, condition: '离线' }, change: 'restrict',
      effect: { action: '自动重发提交', allowed: false, why: '恢复连接后由用户决定。' },
      authority: 'candidate_unverified', recordedSeq: 13, createdAt: createdAt + 2 },
  ];
}

function workingView(tl: TaskTimelineResponse, ledger: TaskContextDecisionsResponse, adapter: Adapter, focusText: string): WorkingViewResponse {
  const { taskId, continuity: { tier }, activeDecisions, unverifiedGaps } = ledger;
  const text = ({ ruleId, effect }: ContextDecision) => {
    const policy = effect.allowed == null ? '' : effect.allowed ? '允许' : '禁止';
    return [ruleId, effect.summary, effect.requirement, policy + (effect.action ?? ''), effect.why].filter(Boolean).join(' · ');
  };
  const content: [string, number, string][] = [
    ['focus_and_why', 300, focusText],
    ['confirmed_boundaries', 500, activeDecisions.map(text).join('\n')],
    ['pure_human_verbatim', 700, humanQuotes(inputsFor(tl)).map((q) => q.quote.excerpt).join('\n')],
    ['live_working_set', 750, [tl.task.title, tl.task.state, adapter].join(' · ')],
    ['outcomes_and_gaps', 550, (unverifiedGaps ?? []).map((d) => '[UNVERIFIED GAP] ' + text(d)).join('\n')],
    ['entrypoints_and_conditions', 400, '#/t/' + taskId],
  ];
  const blocks = content.map(([name, budget, body]) => withinBudget('## ' + name + '\n' + body, budget));
  const task = withinBudget(blocks.join('\n\n'), 3200);
  const subject = adapter === 'agy' ? '' : '<spine_context>沿用已确认的阅读偏好。</spine_context>';
  const rendered = subject ? subject + '\n\n' + task : task;
  const sections = content.map(([name, budget], i) => ({ name, budget, units: units(blocks[i]) }));
  sections.push({ name: 'h8s_subject_snapshot', units: units(subject), budget: tier === 'worker' ? 550 : 1800 });
  return { taskId, tier, rendered, sections, taskUnits: units(task), subjectUnits: units(subject),
    totalUnits: units(rendered), maxUnits: 5000, subjectInjected: !!subject,
    ...(!subject && { subjectSkippedReason: 'native_hook_active' }) };
}

function canReplace(newer: ContextDecision, older: ContextDecision) {
  const [task, artifact, condition, rule] = decisionKeyParts(newer);
  const [oldTask, oldArtifact, oldCondition, oldRule] = decisionKeyParts(older);
  if (task !== oldTask || rule !== oldRule) return false;
  if (condition !== oldCondition) return !condition && artifact === oldArtifact;
  return !artifact || !oldArtifact || artifact === oldArtifact;
}

export function previewContinuity(timelines: Map<string, TaskTimelineResponse>, mainId: string, now: number, resolveFocusGoal?: (taskId: string, fallbackGoal: string) => string) {
  const histories = new Map<string, ContextDecision[]>();
  function historyFor(taskId: string) {
    if (!histories.has(taskId)) histories.set(taskId, sampleHistory(timelines.get(taskId)!));
    return histories.get(taskId)!;
  }

  function read(taskId: string): TaskContextDecisionsResponse {
    const { task } = timelines.get(taskId)!;
    const history = historyFor(taskId);
    const active = new Map<string, ContextDecision>();
    const gaps = new Map<string, ContextDecision>();
    const supersededIds: string[] = [];
    // The fixture's dispatched input is from turn one, before the first ledger event.
    const prior = new Map<string, { decision: ContextDecision; anchor: number }>();
    const lastConfirmed = new Map<string, number>();
    const ordered = history.map((decision) => {
      const key = decisionKey(decision);
      const targets: ContextDecision[] = [];
      let anchor = decision.inputId ? 0 : decision.recordedSeq;
      if (decision.authority === 'confirmed_human') {
        lastConfirmed.set(key, decision.recordedSeq);
        for (const id of decision.replaces ?? []) {
          const target = prior.get(id);
          if (!target || !canReplace(decision, target.decision)) continue;
          targets.push(target.decision);
          anchor = Math.max(anchor, target.anchor);
        }
        if (decision.change !== 'release') prior.set(decision.id, { decision, anchor });
      }
      return { decision, key, anchor, targets };
    }).sort((a, b) => a.anchor - b.anchor || a.decision.recordedSeq - b.decision.recordedSeq);
    for (const { decision, key, targets } of ordered) {
      if (decision.authority === 'candidate_unverified') {
        if (decision.recordedSeq > (lastConfirmed.get(key) ?? 0)) gaps.set(key, decision);
        continue;
      }
      for (const target of targets) {
        const oldKey = decisionKey(target);
        if (active.get(oldKey)?.id === target.id) {
          active.delete(oldKey);
          supersededIds.push(target.id);
        }
      }
      const previous = active.get(key);
      if (previous) {
        active.delete(key);
        supersededIds.push(previous.id);
      }
      gaps.delete(key);
      if (decision.change !== 'release') active.set(key, decision);
    }
    const promoted = taskId === 'cache';
    const tier = taskId === mainId ? 'hebi8' : task.parentTaskId && !promoted ? 'worker' : 'interactive';
    return structuredClone({
      taskId, history, activeDecisions: [...active.values()], unverifiedGaps: [...gaps.values()], supersededIds,
      continuity: { taskId, tier, policyRev: promoted ? 2 : 1, runtimeEpoch: 1, updatedAt: task.createdAt,
        ...(promoted && { promotedFromTier: 'worker' as const, promotedByInputId: taskId + '-input', promotedAt: task.createdAt }) },
    });
  }

  function record(taskId: string, req: RecordContextDecisionRequest) {
    assertWorkWrite();
    const tl = timelines.get(taskId)!;
    if (tl.task.archivedAt) throw new ApiError(409, 'ERR_TASK_ARCHIVED', '会话已归档');
    const source = humanQuotes(inputsFor(tl)).find((q) => q.inputId === req.inputId && q.partId === req.partId);
    if (req.quote && (!source || req.quote.ref !== source.quote.ref || req.quote.sha256 !== source.quote.sha256 ||
        String(req.quote.rangeBytes) !== String(source.quote.rangeBytes) || req.quote.excerpt !== source.quote.excerpt)) {
      throw new ApiError(403, 'ERR_FORBIDDEN', '引文与已派发的人类原话不符');
    }
    const history = historyFor(taskId);
    const recordedSeq = (history.at(-1)?.recordedSeq ?? 0) + 1;
    const decision: ContextDecision = {
      id: taskId + '-decision-' + recordedSeq, taskId, recordedSeq, createdAt: now + recordedSeq,
      ruleId: req.ruleId, scope: req.scope, change: req.change, effect: req.effect,
      authority: 'confirmed_human', ...(req.replaces && { replaces: req.replaces }),
      ...(source && { ...source, effectiveFrom: source.inputId }),
    };
    history.push(structuredClone(decision));
    return decision;
  }

  return {
    async getTaskContextDecisions(id) { return read(id); },
    async recordTaskContextDecision(id, req) { return record(id, req); },
    async getHebi8Decisions() { return read(mainId); },
    async recordHebi8Decision(req) { return record(mainId, req); },
    async getTaskContextInputs(id) { return { taskId: id, inputs: inputsFor(timelines.get(id)!) }; },
    async getTaskWorkingView(id, adapter) { const tl = timelines.get(id)!; const focus = resolveFocusGoal ? resolveFocusGoal(id, tl.task.goal) : tl.task.goal; return workingView(tl, read(id), adapter, focus); },
  } satisfies Partial<typeof api>;
}
