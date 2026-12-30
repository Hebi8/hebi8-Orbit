import type { CreateAnnotationRequest, CreateTaskSourceInput, EventRecord, GoalEntry, GoalProposal, GoalTrailView, InboxItemView, MachineMCPCatalogResponse, MachineMCPServerView, MachineMCPTransport, MarkTasksSeenRequest, PromptAttachment, SeenTaskSyncEntry, TaskCodeReviewSummary, TaskSummary, TaskTimelineResponse, UpdateTaskGoalRequest, UpsertMachineMCPRequest, VoiceInterruptNote, VoiceInterruptRequest, VoiceInterruptResponse } from '../generated/protocol';
import { api, ApiError, assertWorkWrite } from '../lib/api';
import { ATTEMPT_RAW_PAGE_SIZE, TIMELINE_INLINE_RECENT_TURNS } from '../lib/attemptStream';
import { validTaskSource } from '../lib/taskSources';
import { MAX_IMPORT_MCP_JSON_BYTES, formatMCPNamesCSV, isValidMCPHttpUrl, isValidMCPName, parseMCPNamesCSV } from '../lib/mcp';
import { collectSessionArtifacts } from '../lib/artifacts';
import { saveBlob } from '../lib/blobCache';
import { diffFile, diffText } from './diff';
import { media } from './media';
import { isPreviewPAChild, mainId, previewTimelines } from './timelines';
import { applyPreviewAgentInstall, createPreviewAgentState, listDirs, previewWorkspace } from './workspace';
import { previewParticipation } from './participation';

type Hub = typeof api;
type TaskFilters = Parameters<Hub['listTasksWithMeta']>[0];

/** One workspace per page load. Return snapshots so React Query never observes mutations in place. */
export function createPreviewApi(now = Date.now(), pureHub = false) {
  const { boot, network, fleet, part, location, project, bus } = previewWorkspace(now, pureHub);
  const previewAgents = createPreviewAgentState(boot, now);
  const { timelines, raw, children, tokenUsage, delivery, pa, line, segment, addTask, turn } = previewTimelines(boot, now);
  const deliveries = new Map(Array.from(timelines.values()).flatMap((tl) => tl.deliveries.map((d) => [d.deliveryId, d] as const)));
  const getProject = (id: string) => boot.projects.find((p) => p.projectId === id)!;
  const getPart = (id: string, pid: string) => getProject(id).parts!.find((p) => p.partId === pid)!;
  const getMachine = (id: string) => boot.machines.find((m) => m.machineId === id)!;
  const allTasks = () => Array.from(timelines.values(), (tl) => tl.task);
  const inbox = previewParticipation(timelines);
  const { methods, reviewGates, wakeupEdges, openAlerts, openAlertInboxItems } = bus(pa.task.taskId, allTasks, inbox.mirror);
  inbox.setAlertsSource(openAlerts);
  const renameHub = (alias: string) => {
    const host = network.hubHost!;
    host.displayAlias = alias.trim();
    fleet.nodes.find((node) => node.isPrimaryHub)!.displayName = host.displayAlias || host.displayName;
  };
  const allApprovals = () => Array.from(timelines.values()).filter((t) => !isPreviewPAChild(t.task, pa.task.taskId)).flatMap((t) => t.approvals);
  const mediaByHash = new Map(media.map((item) => [item.sha256, item.content]));
  let nextId = 0;
  let checkpoint = false;
  let locked = false;
  let pendingTurns = 2;
  const pins = new Set<string>();
  const goalsByTask = new Map<string, GoalEntry[]>();
  const proposalsByTask = new Map<string, GoalProposal>();
  const seenByTask: Record<string, number> = {};
  let previewPasskeyEnrolled = false;
  const previewPendingArm: { requestId: string; machineId: string; machineName: string; state: string; expiresAt: number; passkeyEnrolled: boolean; rpId?: string }[] = [];

  interface PreviewMCPRecord {
    name: string;
    type: MachineMCPTransport;
    enabled: boolean;
    command?: string;
    args?: string[];
    url?: string;
    envKeys?: string[];
    headerKeys?: string[];
  }
  const previewMcpsByMachine = new Map<string, Map<string, PreviewMCPRecord>>([
    [
      'hub-node',
      new Map<string, PreviewMCPRecord>([
        [
          'chrome-devtools',
          {
            name: 'chrome-devtools',
            type: 'stdio',
            enabled: true,
            command: 'npx',
            args: ['-y', 'chrome-devtools-mcp@latest'],
          },
        ],
        [
          'postgres-ro',
          {
            name: 'postgres-ro',
            type: 'stdio',
            enabled: true,
            command: 'uvx',
            args: ['postgres-mcp', '--read-only'],
            envKeys: ['DATABASE_URL'],
          },
        ],
        [
          'docs-http',
          {
            name: 'docs-http',
            type: 'http',
            enabled: false,
            url: 'https://mcp.example.com/docs',
            headerKeys: ['Authorization'],
          },
        ],
      ]),
    ],
    ['mac-node', new Map<string, PreviewMCPRecord>()],
  ]);

  function requirePreviewMCPMachine(machineId: string) {
    const m = boot.machines.find((item) => item.machineId === machineId);
    if (!m) throw new ApiError(404, 'ERR_MACHINE_NOT_FOUND', 'machine not found');
    if (m.role === 'worker' || m.transportMode === 'ssh_outbound') {
      throw new ApiError(403, 'ERR_WORKER_MCP_FORBIDDEN', 'restricted worker nodes do not allow remote MCP catalog management');
    }
    if (m.status !== 'online') {
      throw new ApiError(503, 'ERR_MACHINE_OFFLINE', 'machine runner is not connected');
    }
    return m;
  }

  function previewMCPCatalog(machineId: string): MachineMCPCatalogResponse {
    const m = requirePreviewMCPMachine(machineId);
    let table = previewMcpsByMachine.get(machineId);
    if (!table) {
      table = new Map<string, PreviewMCPRecord>();
      previewMcpsByMachine.set(machineId, table);
    }
    const servers: MachineMCPServerView[] = Array.from(table.values())
      .sort((a, b) => a.name.localeCompare(b.name))
      .map((entry): MachineMCPServerView => ({
        name: entry.name,
        type: entry.type,
        enabled: entry.enabled,
        ...(entry.type === 'stdio'
          ? {
              command: entry.command,
              ...(entry.args && entry.args.length > 0 ? { args: [...entry.args] } : {}),
              ...(entry.envKeys && entry.envKeys.length > 0 ? { envKeys: [...entry.envKeys] } : {}),
            }
          : {
              url: entry.url,
              ...(entry.headerKeys && entry.headerKeys.length > 0 ? { headerKeys: [...entry.headerKeys] } : {}),
            }),
      }));
    const availableMcps = servers.filter((s) => s.enabled).map((s) => s.name);
    m.availableMcps = availableMcps;
    return structuredClone({
      machineId,
      configPath: '~/.config/hebi8-orbit/mcp.json',
      servers,
      availableMcps,
    });
  }

  function validatePreviewHttpUrl(raw?: string): string {
    const u = (raw ?? '').trim();
    if (!u) throw new ApiError(400, 'ERR_INVALID_MCP_CONFIG', 'url is required for http/sse MCP server');
    if (!isValidMCPHttpUrl(u)) {
      throw new ApiError(400, 'ERR_INVALID_MCP_CONFIG', 'MCP server URL must use http:// or https:// with a non-empty hostname');
    }
    return u;
  }

  function validatePreviewSecretKeys(raw: unknown, label: string): string[] | undefined {
    if (raw === undefined || raw === null) return undefined;
    if (typeof raw !== 'object' || Array.isArray(raw)) {
      throw new ApiError(400, 'ERR_INVALID_MCP_CONFIG', `${label} must be a JSON object of string values`);
    }
    const keys = new Set<string>();
    for (const [rawKey, val] of Object.entries(raw as Record<string, unknown>)) {
      const key = rawKey.trim();
      if (!key) throw new ApiError(400, 'ERR_INVALID_MCP_CONFIG', `${label} key must not be empty`);
      if (typeof val !== 'string') {
        throw new ApiError(400, 'ERR_INVALID_MCP_CONFIG', `${label} values must be strings`);
      }
      keys.add(key);
    }
    return keys.size > 0 ? Array.from(keys).sort() : undefined;
  }

  function mergePreviewSecretKeys(
    existing: string[] | undefined,
    deleteKeys: string[] | undefined,
    setMap: unknown,
    label: string,
  ): string[] | undefined {
    const keys = new Set<string>(existing ?? []);
    for (const k of deleteKeys ?? []) {
      keys.delete(k);
      if (k.trim()) keys.delete(k.trim());
    }
    for (const k of validatePreviewSecretKeys(setMap, label) ?? []) {
      keys.add(k);
    }
    return keys.size > 0 ? Array.from(keys).sort() : undefined;
  }

  function filterTasks(opts: TaskFilters = {}) {
    const projectCounts: Record<string, number> = {};
    const machineCounts: Record<string, number> = {};
    const latestMachine = (t: TaskSummary) => timelines.get(t.taskId)!.attempts.at(-1)?.machineId;
    const all = allTasks().filter((t) => !isPreviewPAChild(t, pa.task.taskId) && t.projectId !== opts.excludeProject &&
      (opts.archived === 'all' || !!t.archivedAt === (opts.archived === 'only')));
    const archived = all.filter((t) => t.archivedAt && !t.parentTaskId);
    for (const t of archived) {
      projectCounts[t.projectId] = (projectCounts[t.projectId] ?? 0) + 1;
      const mid = latestMachine(t);
      if (mid) machineCounts[mid] = (machineCounts[mid] ?? 0) + 1;
    }
    const query = opts.q?.trim().toLowerCase();
    const tasks = all.filter((t) => {
      if (opts.topLevelOnly && t.parentTaskId) return false;
      if (opts.projectId && opts.projectId !== t.projectId) return false;
      if (opts.machineId && latestMachine(t) !== opts.machineId) return false;
      return !query || [t.taskId, t.title, t.goal, t.projectId, getProject(t.projectId).displayName]
        .some((value) => value.toLowerCase().includes(query));
    });
    const sort = opts.sort ?? (opts.archived === 'only' ? 'archived_at' : 'updated_at');
    tasks.sort((a, b) => sort === 'title' ? a.title.localeCompare(b.title)
      : sort === 'archived_at' ? (b.archivedAt ?? b.updatedAt) - (a.archivedAt ?? a.updatedAt) : b.updatedAt - a.updatedAt);
    const meta = opts.archived === 'only' ? { projectCounts, machineCounts, totalCount: archived.length } : {};
    return structuredClone({ tasks: tasks.slice(0, Math.min(200, opts.limit ?? 80)), ...meta });
  }

  function taskSource(taskId: string, projectId: string, input: CreateTaskSourceInput) {
    const uriOrRef = input.uriOrRef.trim();
    if (!validTaskSource(input.kind, uriOrRef)) throw new ApiError(400, 'ERR_INVALID_INPUT', '来源引用无效');
    return { taskId, projectId, sourceId: `source-${++nextId}`, createdAt: now,
      kind: input.kind, label: input.label.trim() || uriOrRef, uriOrRef };
  }

  function archive(id: string, value: boolean) {
    const task = timelines.get(id)!.task;
    task.archivedAt = value ? now : null;
    return structuredClone({ task });
  }

  function finish(tl: TaskTimelineResponse, state: TaskSummary['state'] = 'done') {
    tl.task.state = state;
    tl.task.activeAttemptId = undefined;
    tl.task.activeAttemptState = null;
    tl.task.updatedAt = now;
  }

  function applyPreviewVoiceInterrupt(
    taskId: string,
    req: VoiceInterruptRequest | VoiceInterruptNote,
  ): VoiceInterruptResponse {
    const tl = timelines.get(taskId);
    if (!tl) throw new ApiError(404, 'ERR_NOT_FOUND', `task ${taskId} not found`);
    if (tl.task.archivedAt) throw new ApiError(409, 'ERR_TASK_ARCHIVED', `task ${taskId} archived`);
    const targetId = req.eventId?.trim() ?? '';
    const heardBody = req.heardBody?.trim() ?? '';
    const heardSpoken = req.heardSpoken?.trim() ?? '';
    if (!targetId || !heardBody) {
      throw new ApiError(400, 'ERR_INVALID_INPUT', 'eventId and heardBody are required');
    }
    const allEvs: EventRecord[] = [...tl.events];
    for (const att of tl.attempts) {
      const list = raw.get(att.attemptId);
      if (list && list.length > 0) allEvs.push(...list);
    }
    const findSay = (id: string) =>
      allEvs.find(
        (ev) =>
          ev.kind === 'acp.message_batch' &&
          ev.payload?.source === 'bus_say' &&
          ev.eventId === id,
      );
    const targetEv = findSay(targetId);
    if (!targetEv) throw new ApiError(404, 'ERR_NOT_FOUND', `target event ${targetId} not found`);
    const nestedEditOf = typeof targetEv.payload?.editOf === 'string' ? targetEv.payload.editOf.trim() : '';
    const rootEv = nestedEditOf ? findSay(nestedEditOf) ?? targetEv : targetEv;
    const origEventId = rootEv.eventId;
    const targetAttemptId = rootEv.attemptId || targetEv.attemptId || '';
    const revisions = allEvs
      .filter(
        (ev) =>
          ev.kind === 'acp.message_batch' &&
          ev.payload?.source === 'bus_say' &&
          (ev.eventId === origEventId || ev.payload?.editOf === origEventId),
      )
      .sort((a, b) => a.seq - b.seq);
    const latest = revisions.at(-1) ?? rootEv;
    const preserveEnd = latest.payload?.phase === 'final_answer';
    const preservedReplyTo = typeof latest.payload?.replyTo === 'string' ? latest.payload.replyTo.trim() : '';

    const seq = now + (++nextId);
    const revEv: EventRecord = {
      seq,
      eventId: `evt_bussay_int_${nextId}`,
      streamId: `task:${taskId}`,
      projectId: tl.task.projectId,
      taskId,
      attemptId: targetAttemptId || undefined,
      actorKind: 'human',
      actorId: 'voice_interrupt',
      kind: 'acp.message_batch',
      visibility: 'raw_acp',
      payload: {
        source: 'bus_say',
        text: `${heardBody}\n\n`,
        ...(heardSpoken ? { spoken: heardSpoken } : {}),
        ...(preservedReplyTo ? { replyTo: preservedReplyTo } : {}),
        ...(preserveEnd ? { phase: 'final_answer' } : {}),
        editOf: origEventId,
        interrupted: true,
      },
      createdAt: Date.now(),
    };
    if (targetAttemptId) {
      const list = raw.get(targetAttemptId) ?? [];
      list.push(revEv);
      raw.set(targetAttemptId, list);
    } else {
      tl.events.push(revEv);
    }
    tl.task.updatedAt = now;
    return {
      ok: true,
      eventId: origEventId,
      revisionEventId: revEv.eventId,
      seq: revEv.seq,
    };
  }

  function send(id: string, body: string, machineId?: string, attachments?: PromptAttachment[], voiceMode?: boolean) {
    const tl = timelines.get(id)!;
    if (id === mainId && checkpoint) locked = true;
    if (id === pa.task.taskId) {
      pendingTurns++;
      if (!body.startsWith('/')) inbox.ack({ all: true });
    } else {
      inbox.observe(id, '已记录在当前预览会话中。');
    }
    const mcps = parseMCPNamesCSV(tl.runtimeConfig?.mcps);
    const attempt = turn(
      tl,
      body,
      voiceMode ? '' : '已记录在当前预览会话中。可以继续查看上面的交付和批注。',
      {
        ...(machineId ? { machineId } : {}),
        ...(attachments && attachments.length > 0 ? { attachments } : {}),
        ...(mcps.length > 0 ? { mcps } : {}),
        ...(voiceMode ? { voiceMode: true } : {}),
      },
    );
    if (voiceMode) {
      const spokenLang = boot.voiceSettings?.ttsSpokenLang ?? '';
      const spoken = spokenLang === 'ja-JP'
        ? '了解しました。今の内容を受け取りました。このまま続けて確認しますね。'
        : spokenLang === 'en-US'
          ? 'Got it. I received your message and will continue right away.'
          : undefined;
      const ev: EventRecord = {
        seq: now + (++nextId),
        eventId: `event-voice-${nextId}`,
        streamId: attempt.attemptId,
        taskId: id,
        attemptId: attempt.attemptId,
        projectId: tl.task.projectId,
        kind: 'acp.message_batch',
        actorId: 'mac-node',
        actorKind: 'runner',
        visibility: 'raw_acp',
        payload: {
          text: '收到，已经记下刚才的语音内容，这边继续帮你推进。\n\n',
          source: 'bus_say',
          phase: 'final_answer',
          ...(spoken ? { spoken } : {}),
        },
        createdAt: attempt.startedAt + 1200,
      };
      const existing = raw.get(attempt.attemptId) ?? [];
      existing.push(ev);
      raw.set(attempt.attemptId, existing);
      (tl.replyEventIds ??= {})[attempt.attemptId] = ev.eventId;
    }
    finish(tl);
    return structuredClone({ task: tl.task, attempt, dispatched: true });
  }

  function lineState() {
    return structuredClone({
      taskId: pa.task.taskId, nodes: line, pins: [...pins], pendingTurnsSinceLastFold: pendingTurns,
      pendingCharsSinceLastFold: pendingTurns * 1800,
      lineSummary: { totalNodes: line.length, segmentCount: line.length - 1, foldCount: 1, pinnedCount: pins.size, maxLevel: 1 },
    });
  }

  const reviewRange = (id: string, scope: 'step' | 'total' = 'step') => {
    const summary: TaskCodeReviewSummary = id === mainId ? {
      available: true, source: 'worktree', totalBaseSha: delivery.baseSha, stepBaseSha: delivery.baseSha,
      headSha: delivery.headSha, isCheckpointed: checkpoint, canUndoCheckpoint: checkpoint && !locked,
      stepFilesChanged: 1, stepInsertions: diffFile.insertions, stepDeletions: diffFile.deletions,
      totalFilesChanged: 1, totalInsertions: diffFile.insertions, totalDeletions: diffFile.deletions,
    } : { available: false, stepFilesChanged: 0, stepInsertions: 0, stepDeletions: 0, totalFilesChanged: 0, totalInsertions: 0, totalDeletions: 0 };
    return { summary, baseSha: scope === 'total' ? (summary.totalBaseSha ?? '') : (summary.stepBaseSha ?? ''), headSha: summary.headSha ?? '', files: summary.available ? [diffFile] : [] };
  };
  function setCheckpoint(taskId: string, on: boolean) {
    assertWorkWrite(false);
    if (taskId !== mainId) throw new ApiError(404, 'ERR_REVIEW_UNAVAILABLE', '没有可用的代码改动');
    if (!on && locked) throw new ApiError(409, 'ERR_CHECKPOINT_LOCKED', '已发送新消息，该 Checkpoint 已锁定不可撤销');
    checkpoint = on;
    if (on) locked = false;
    const { summary } = reviewRange(taskId);
    return structuredClone({ taskId, checkpointSha: on ? summary.headSha : undefined, isCheckpointed: on, canUndoCheckpoint: on, summary });
  }
  function addAnnotation(tl: TaskTimelineResponse, deliveryId: string, req: CreateAnnotationRequest) {
    const annotation = { ...req, source: req.source ?? 'diff_drawer', annotationId: `note-${++nextId}`, deliveryId,
      projectId: tl.task.projectId, taskId: tl.task.taskId, status: 'open' as const, createdAt: now };
    tl.annotations.push(annotation);
    return structuredClone({ annotation, created: true });
  }

  return {
    ...methods,
    async bootstrap() {
      boot.activeTasks = allTasks().filter((t) => !isPreviewPAChild(t, pa.task.taskId) && !t.archivedAt && t.state !== 'done');
      for (const project of boot.projects) {
        const tasks = boot.activeTasks.filter((t) => t.projectId === project.projectId);
        project.activeTaskCount = tasks.length;
        project.blockedTaskCount = tasks.filter((t) => t.state === 'failed' || t.state === 'waiting_approval').length;
      }
      boot.openInboxItems = [...allApprovals().filter((a) => a.state === 'pending').map((a): InboxItemView => ({
        inboxId: a.approvalId, projectId: a.projectId, taskId: a.taskId, category: 'approval_pending',
        refId: a.approvalId, title: a.actionName, summary: '', priority: 1, state: 'open', createdAt: a.createdAt, updatedAt: a.createdAt,
      })), ...openAlertInboxItems().filter((i) => !isPreviewPAChild(timelines.get(i.taskId ?? '')?.task ?? {}, pa.task.taskId))];
      boot.hebi8MainTaskId = pa.task.archivedAt ? undefined : pa.task.taskId;
      boot.seenTasks = { ...seenByTask };
      const snapshot = structuredClone(boot);
      for (const machine of snapshot.machines) {
        for (const agent of machine.agents ?? []) delete agent.commands;
      }
      return snapshot;
    },
    async listTasksWithMeta(opts) { return filterTasks(opts); },
    async listAllTasks(opts) { return filterTasks(opts).tasks; },
    async listProjectTasks(projectId, archived) { return filterTasks({ projectId, archived }).tasks; },
    async getTaskTimeline(id, opts) {
      const tl = timelines.get(id);
      if (!tl) throw new Error('此会话不在预览工作区中');
      const parentId = tl.task.parentTaskId;
      const inline = Boolean(opts?.inlineRecentRaw);
      const recentAttemptRaw: Record<string, EventRecord[]> = {};
      const attemptRawComplete: Record<string, boolean> = {};
      if (inline) {
        for (const att of tl.attempts.slice(-TIMELINE_INLINE_RECENT_TURNS)) {
          const evs = raw.get(att.attemptId) ?? [];
          recentAttemptRaw[att.attemptId] = evs.slice(0, ATTEMPT_RAW_PAGE_SIZE);
          attemptRawComplete[att.attemptId] = evs.length <= ATTEMPT_RAW_PAGE_SIZE;
        }
      }
      const liveTokenUsage = tokenUsage(id);
      const codeReview = id === mainId ? reviewRange(id).summary : undefined;
      return structuredClone({
        ...tl,
        ...(codeReview ? { codeReview } : {}),
        ...(liveTokenUsage ? { tokenUsage: liveTokenUsage } : { tokenUsage: undefined }),
        snapshotSeq: boot.snapshotSeq,
        ...(inline ? { recentAttemptRaw, attemptRawComplete } : {}),
        children: children(id),
        siblingChildren: parentId ? children(parentId).filter((c) => c.taskId !== id) : [],
      });
    },
    async listChildren(id, all) { return { parentTaskId: id, children: children(id, all) }; },
    async getLatestAttemptState(id) { return timelines.get(id)!.attempts.at(-1)?.state ?? null; },
    async spawnChild(parentTaskId, req) {
      assertWorkWrite();
      const owner = timelines.get(parentTaskId)!.task;
      const goal = req.goal.trim();
      if (!goal || owner.parentTaskId || owner.archivedAt || owner.projectId === '_pa') {
        throw new ApiError(400, 'ERR_INVALID_INPUT', '请检查目标和父会话');
      }
      const projectId = req.projectId || owner.projectId;
      const target = getProject(projectId);
      const adapter = req.adapter || target.defaultAdapter;
      const gate = req.reviewGate;
      const reviewer = gate?.adapter || adapter;
      if ([adapter, reviewer].some((id) => id === 'manual' || id === 'ssh_deploy')) {
        throw new ApiError(400, 'ERR_INVALID_INPUT', '不支持此 Agent');
      }
      const after = req.afterTaskId && timelines.get(req.afterTaskId);
      const priorGate = reviewGates.find((g) => g.workerTaskId === req.afterTaskId);
      if (req.afterTaskId && (!after || after.task.parentTaskId !== parentTaskId || !!after.task.archivedAt ||
          ['failed', 'cancelled'].includes(after.task.state) || priorGate?.state === 'escalated' ||
          ['failed', 'expired', 'cancelled', 'needs_verification'].includes(after.attempts.at(-1)?.state ?? ''))) {
        throw new ApiError(400, 'ERR_INVALID_INPUT', '前置会话不可用');
      }
      const wait = !!after && (!!after.task.activeAttemptId || after.attempts.at(-1)?.state !== 'succeeded' || !!priorGate);
      const taskId = 'child-' + ++nextId;
      const tl = addTask(taskId, projectId, req.title || Array.from(goal).slice(0, 80).join(''), goal, wait ? 'queued' : 'running');
      Object.assign(tl.task, {
        parentTaskId, rootTaskId: owner.rootTaskId || parentTaskId, preferredAdapter: adapter,
        afterTaskId: req.afterTaskId, settlePolicy: req.settlePolicy || 'immediate', barrierGroup: req.barrierGroup,
      });
      tl.parentSummary = owner;
      tl.runtimeConfig = req.config;
      owner.childCount = children(parentTaskId).length;
      owner.activeChildCount = (owner.activeChildCount ?? 0) + 1;
      if (gate) reviewGates.unshift({
        parentTaskId, workerTaskId: taskId, adapter: reviewer, currentRound: 0,
        maxRounds: gate.maxRounds || 2, state: 'active', updatedAt: now,
      });
      if (wait && after) {
        wakeupEdges.push({ edgeId: 'edge-' + taskId, fromTaskId: after.task.taskId, toTaskId: taskId,
          kind: 'pipeline', policy: 'on_succeeded_once', forwardDelivery: true });
      } else {
        const loc = target.parts?.flatMap((p) => p.locations).find((l) => l.machineId === req.machineId);
        const attempt = turn(tl, goal, '', { state: 'running', finishedAt: null,
          ...(req.machineId && { machineId: req.machineId }),
          ...(loc && { partId: loc.partId, locationId: loc.locationId, worktreePath: loc.absPath }) });
        tl.task.activeAttemptId = attempt.attemptId;
        tl.task.activeAttemptState = 'running';
      }
      return structuredClone({ task: tl.task, attempt: tl.attempts[0], created: true, dispatched: !wait });
    },
    async getAttemptRaw(attemptId, afterSeq, limit = 500) {
      return { attemptId, events: raw.get(attemptId)!.filter((e) => e.seq > afterSeq).slice(0, limit) };
    },
    async archiveTask(id) { return archive(id, true); },
    async unarchiveTask(id) { return archive(id, false); },
    async updateTaskSubscription(taskId, subscribed) {
      const tl = timelines.get(taskId);
      if (!tl) throw new ApiError(404, 'ERR_TASK_NOT_FOUND', '会话不存在');
      tl.task.humanSubscribed = subscribed;
      if (!subscribed) tl.task.humanUnread = false;
      const notifySeq = tl.task.humanNotifySeq ?? 0;
      return {
        taskId,
        humanSubscribed: subscribed,
        humanUnread: false,
        humanAckSeq: notifySeq,
        humanNotifySeq: notifySeq,
        humanNotifyKind: tl.task.humanNotifyKind,
        humanNotifySummary: tl.task.humanNotifySummary,
      };
    },
    async ackTaskHumanNotify(taskId, upToSeq) {
      const tl = timelines.get(taskId);
      if (!tl) throw new ApiError(404, 'ERR_TASK_NOT_FOUND', '会话不存在');
      const notifySeq = tl.task.humanNotifySeq ?? 0;
      const ackSeq = upToSeq && upToSeq > 0 ? Math.min(upToSeq, notifySeq) : notifySeq;
      tl.task.humanUnread = Boolean(tl.task.humanSubscribed && notifySeq > ackSeq);
      return {
        taskId,
        humanSubscribed: Boolean(tl.task.humanSubscribed),
        humanUnread: Boolean(tl.task.humanUnread),
        humanAckSeq: ackSeq,
        humanNotifySeq: notifySeq,
        humanNotifyKind: tl.task.humanNotifyKind,
        humanNotifySummary: tl.task.humanNotifySummary,
      };
    },
    async deleteTask(taskId) {
      const { projectId } = timelines.get(taskId)!.task;
      timelines.delete(taskId);
      return { deleted: true, taskId, projectId };
    },
    async createTask(projectId, req) {
      const taskId = `draft-${++nextId}`;
      const sources = (req.sources ?? []).map((s) => taskSource(taskId, projectId, s));
      const fallbackTitle = req.goal.trim().slice(0, 32) || req.attachments?.[0]?.name || 'Untitled Task';
      const tl = addTask(taskId, projectId, req.title || fallbackTitle, req.goal, 'done');
      tl.task.preferredAdapter = req.adapter ?? 'agy';
      if (req.config) {
        const nextCfg = { ...req.config };
        if ('mcps' in nextCfg) {
          const norm = formatMCPNamesCSV(parseMCPNamesCSV(nextCfg.mcps));
          if (norm) nextCfg.mcps = norm;
          else delete nextCfg.mcps;
        }
        tl.runtimeConfig = Object.keys(nextCfg).length > 0 ? nextCfg : undefined;
      } else {
        tl.runtimeConfig = undefined;
      }
      tl.sources = sources;
      return { ...send(taskId, req.goal, req.machineId, req.attachments, req.voiceMode), sources: structuredClone(sources), created: true };
    },
    async followup(id, req) {
      if (req.voiceInterrupt?.eventId && req.voiceInterrupt?.heardBody) {
        try {
          applyPreviewVoiceInterrupt(id, req.voiceInterrupt);
        } catch {
          // Best-effort truncation in preview, mirroring Hub followup behavior.
        }
      }
      const tl = timelines.get(id);
      if (tl && req.config) {
        const nextCfg = { ...(tl.runtimeConfig ?? {}) };
        for (const [k, v] of Object.entries(req.config)) {
          if (k === 'mcps') {
            const norm = formatMCPNamesCSV(parseMCPNamesCSV(v));
            if (norm) nextCfg.mcps = norm;
            else delete nextCfg.mcps;
          } else if (v.trim()) {
            nextCfg[k] = v;
          }
        }
        tl.runtimeConfig = Object.keys(nextCfg).length > 0 ? nextCfg : undefined;
      }
      if (req.voiceStream?.stage === 'commit' && !req.message.trim()) {
        if (!tl) throw new ApiError(404, 'ERR_TASK_NOT_FOUND', '会话不存在');
        return structuredClone({ mode: req.mode ?? 'inject', task: tl.task, dispatched: false });
      }
      return { ...send(id, req.message, req.machineId, req.attachments, req.voiceMode), mode: req.mode ?? 'queue' };
    },
    async interruptVoiceSay(taskId, req) {
      return structuredClone(applyPreviewVoiceInterrupt(taskId, req));
    },
    async prewarmVoiceTask(taskId) {
      const tl = timelines.get(taskId);
      if (!tl) throw new ApiError(404, 'ERR_TASK_NOT_FOUND', '会话不存在');
      if (tl.task.archivedAt) throw new ApiError(409, 'ERR_TASK_ARCHIVED', '该会话已归档，请先恢复后再继续执行');
      return {
        ok: true,
        prewarmed: false,
        ...(tl.task.activeAttemptId ? { attemptId: tl.task.activeAttemptId } : {}),
      };
    },
    async updateTaskMCPs(taskId, req) {
      assertWorkWrite(false);
      const tl = timelines.get(taskId);
      if (!tl) throw new ApiError(404, 'ERR_TASK_NOT_FOUND', '会话不存在');
      if (tl.task.archivedAt) throw new ApiError(409, 'ERR_TASK_ARCHIVED', '该会话已归档，请先恢复后再调整 MCP');
      for (const raw of req.mcps ?? []) {
        const name = raw.trim();
        if (name && !isValidMCPName(name)) {
          throw new ApiError(400, 'ERR_INVALID_INPUT', `invalid or reserved MCP server name "${name}"`);
        }
      }
      const nextCfg = { ...(tl.runtimeConfig ?? {}) };
      const norm = formatMCPNamesCSV(req.mcps ?? []);
      if (norm) nextCfg.mcps = norm;
      else delete nextCfg.mcps;
      tl.runtimeConfig = Object.keys(nextCfg).length > 0 ? nextCfg : undefined;
      tl.task.version += 1;
      tl.task.updatedAt = now;
      return structuredClone({ task: tl.task, runtimeConfig: tl.runtimeConfig });
    },
    async retryTask(id) { return send(id, timelines.get(id)!.task.goal); },
    async cancelTask(taskId) {
      const tl = timelines.get(taskId)!;
      finish(tl, 'cancelled');
      const attempt = tl.attempts.at(-1);
      if (attempt) attempt.state = 'cancelled';
      return { taskId, cancelSent: true };
    },
    async listApprovals(state) { return structuredClone(allApprovals().filter((a) => !state || state === a.state)); },
    async decideApproval(id, req) {
      const approval = allApprovals().find((a) => a.approvalId === id)!;
      approval.state = req.optionId === 'allow' ? 'consumed_allowed' : 'consumed_rejected';
      const tl = timelines.get(approval.taskId)!;
      tl.attempts.at(-1)!.state = 'succeeded';
      finish(tl);
      return structuredClone({ approval, sentToRunner: false });
    },
    async addSource(taskId, source) {
      const tl = timelines.get(taskId)!;
      const item = taskSource(taskId, tl.task.projectId, source);
      tl.sources.push(item);
      return structuredClone(item);
    },
    async deleteSource(id, sourceId) {
      const tl = timelines.get(id)!;
      if (tl.sources.some((s) => s.sourceId === sourceId && s.kind === 'nmem')) {
        throw new ApiError(409, 'ERR_SOURCE_READ_ONLY', '历史引用只读');
      }
      tl.sources = tl.sources.filter((s) => s.sourceId !== sourceId);
      return { deleted: true };
    },

    async listGlobalArtifacts() {
      return Array.from(timelines.values()).flatMap((tl) => collectSessionArtifacts(tl).map((a) => ({
        ...a, projectId: tl.task.projectId, projectName: getProject(tl.task.projectId).displayName,
        taskId: tl.task.taskId, taskTitle: tl.task.title, updatedAt: a.createdAt,
      }))).sort((a, b) => b.updatedAt - a.updatedAt);
    },
    async uploadBlob(sha, blob) {
      const digest = sha.toLowerCase();
      mediaByHash.set(digest, blob);
      return { sha256: digest, size: blob.size };
    },
    async fetchBlob(sha) {
      const blob = mediaByHash.get(sha.toLowerCase()) ?? mediaByHash.get(sha);
      if (!blob) throw new Error('预览文件不存在');
      return blob;
    },
    async downloadTaskFolderFile(_id, path) {
      const text = path.endsWith('.csv') ? 'day,level\n1,0.87\n2,1.08\n3,0.92\n' : '# 潮水退去以后\n\n三次观测，潮位先升后降。';
      saveBlob(new Blob([text], { type: 'text/plain' }), path);
    },
    async getDelivery(id) {
      const current = deliveries.get(id)!;
      const tl = timelines.get(current.taskId)!;
      return structuredClone({
        delivery: current, ryugiBindings: [], annotations: tl.annotations.filter((a) => a.deliveryId === id),
        diffFiles: current.manifest.filesChanged ? [diffFile] : [], project: getProject(current.projectId),
      });
    },
    async getTaskReview(taskId, scope = 'step') {
      const tl = timelines.get(taskId);
      if (!tl) throw new ApiError(404, 'ERR_TASK_NOT_FOUND', '会话不存在');
      const { summary, baseSha, headSha, files } = reviewRange(taskId, scope);
      return structuredClone({ taskId, scope, baseSha, headSha, summary, diffFiles: files, annotations: tl.annotations.filter((a) => a.source !== 'ryugi') });
    },
    async getTaskReviewDiff(taskId, file, scope = 'step') {
      const { baseSha, headSha, files } = reviewRange(taskId, scope);
      return structuredClone({ taskId, scope, baseSha, headSha, file, files, diffText: files.length ? diffText : '' });
    },
    async checkpointTaskReview(taskId) { return setCheckpoint(taskId, true); },
    async uncheckpointTaskReview(taskId) { return setCheckpoint(taskId, false); },
    async createTaskReviewAnnotation(taskId, req) {
      assertWorkWrite(false);
      const tl = timelines.get(taskId);
      if (!tl) throw new ApiError(404, 'ERR_TASK_NOT_FOUND', '会话不存在');
      return addAnnotation(tl, tl.task.latestDeliveryId ?? '', req);
    },
    async createAnnotation(deliveryId, req) {
      return addAnnotation(timelines.get(deliveries.get(deliveryId)!.taskId)!, deliveryId, req);
    },
    async deleteAnnotation(annotationId) {
      const tl = Array.from(timelines.values()).find((t) => t.annotations.some((a) => a.annotationId === annotationId))!;
      const [removed] = tl.annotations.splice(tl.annotations.findIndex((a) => a.annotationId === annotationId), 1);
      return { annotationId, taskId: tl.task.taskId, deliveryId: removed.deliveryId, deleted: true };
    },
    async dispatchAnnotations(taskId, req) {
      const { attempt } = send(taskId, req.message || '请按批注修改');
      attempt.triggerKind = 'annotation_batch';
      for (const a of timelines.get(taskId)!.annotations.filter((a) => req.annotationIds.includes(a.annotationId))) {
        a.status = 'queued';
        a.triggeredAttemptId = attempt.attemptId;
      }
      return { taskId, queuedCount: req.annotationIds.length, attempt, dispatched: true };
    },

    async getHebi8Main() {
      return { ...lineState(), task: structuredClone(pa.task), updatedTopLevelTaskCount: inbox.snapshot().unreadCount };
    },
    async getHebi8Inbox(opts) { return structuredClone(inbox.snapshot(Boolean(opts?.all))); },
    async ackHebi8Inbox(req) { assertWorkWrite(); return inbox.ack(req); },
    async getHebi8Line() { return lineState(); },
    async expandHebi8Node(id) {
      const node = line.find((n) => n.id === id)!;
      const turns = Array.from({ length: node.attemptRange?.turnCount ?? 0 }, (_, i) => {
        const attemptNo = node.attemptRange!.startAttemptNo + i;
        return { attemptId: `hebi8-a${attemptNo}`, attemptNo, state: 'succeeded' as const,
          userPrompt: node.title, assistantReply: node.summary!, startedAt: node.coversFromMs!, finishedAt: node.coversToMs };
      });
      return { node, summary: node.summary!, children: line.filter((n) => n.foldedInto === id), turns, totalTurns: turns.length };
    },
    async foldHebi8() {
      assertWorkWrite(false);
      const folded = segment('阅读与漫游', '保留当前跨目录工作进度。', 0, undefined, pendingTurns);
      pendingTurns = 0;
      pa.contextUsage = null;
      return { ...lineState(), segment: folded };
    },
    async pinHebi8Node(nodeId, pinned) {
      if (pinned) pins.add(nodeId); else pins.delete(nodeId);
      line.find((node) => node.id === nodeId)!.pinned = pinned;
      return { nodeId, pinned, pins: [...pins] };
    },
    async paBrief() {
      return { generatedAt: now, snapshotSeq: boot.snapshotSeq, sinceHours: 24, summary: '设计稿与手记都可继续审阅。',
        openInboxCount: boot.openInboxItems.length, openInboxItems: boot.openInboxItems, machines: boot.machines,
        activeTasks: boot.activeTasks, blockedTasks: [], recentDeliveries: [delivery], recentEvents: [] };
    },

    async listMachineDirs(id, path) { return listDirs(getMachine(id), path); },
    async getMachineMCPCatalog(machineId) {
      return previewMCPCatalog(machineId);
    },
    async upsertMachineMCP(machineId, mcpName, req: UpsertMachineMCPRequest) {
      requirePreviewMCPMachine(machineId);
      if (!isValidMCPName(mcpName)) {
        throw new ApiError(400, 'ERR_INVALID_MCP_NAME', 'invalid or reserved MCP server name');
      }
      let table = previewMcpsByMachine.get(machineId);
      if (!table) {
        table = new Map<string, PreviewMCPRecord>();
        previewMcpsByMachine.set(machineId, table);
      }
      const existing = table.get(mcpName);
      if (req.type === 'stdio') {
        const cmd = (req.command ?? '').trim();
        if (!cmd) throw new ApiError(400, 'ERR_INVALID_MCP_CONFIG', 'command is required for stdio MCP server');
        if (req.args !== undefined && (!Array.isArray(req.args) || req.args.some((a) => typeof a !== 'string'))) {
          throw new ApiError(400, 'ERR_INVALID_MCP_CONFIG', 'args must be an array of strings');
        }
        const envKeys = mergePreviewSecretKeys(
          existing?.type === 'stdio' ? existing.envKeys : undefined,
          req.deleteEnvKeys,
          req.setEnv,
          'env',
        );
        table.set(mcpName, {
          name: mcpName,
          type: 'stdio',
          enabled: Boolean(req.enabled),
          command: cmd,
          args: req.args ? [...req.args] : undefined,
          envKeys,
        });
      } else if (req.type === 'http' || req.type === 'sse') {
        const url = validatePreviewHttpUrl(req.url);
        const headerKeys = mergePreviewSecretKeys(
          existing && (existing.type === 'http' || existing.type === 'sse') ? existing.headerKeys : undefined,
          req.deleteHeaderKeys,
          req.setHeaders,
          'header',
        );
        table.set(mcpName, {
          name: mcpName,
          type: req.type,
          enabled: Boolean(req.enabled),
          url,
          headerKeys,
        });
      } else {
        throw new ApiError(400, 'ERR_INVALID_MCP_CONFIG', 'unsupported MCP transport type');
      }
      return previewMCPCatalog(machineId);
    },
    async importMachineMCPs(machineId, req) {
      requirePreviewMCPMachine(machineId);
      const raw = req.rawJson ?? '';
      if (new TextEncoder().encode(raw).length > MAX_IMPORT_MCP_JSON_BYTES) {
        throw new ApiError(400, 'ERR_INVALID_MCP_CONFIG', 'JSON payload exceeds 64 KiB');
      }
      const trimmed = raw.trim();
      if (!trimmed) throw new ApiError(400, 'ERR_INVALID_MCP_CONFIG', 'JSON payload is empty');
      const candidate = trimmed.startsWith('{') ? trimmed : `{${trimmed.replace(/[,\s]+$/, '')}}`;
      let parsed: Record<string, unknown>;
      try {
        const obj = JSON.parse(candidate);
        if (!obj || typeof obj !== 'object' || Array.isArray(obj)) throw new Error('not object');
        parsed = obj as Record<string, unknown>;
      } catch {
        throw new ApiError(400, 'ERR_INVALID_MCP_CONFIG', 'invalid JSON format');
      }
      let rawServers = parsed;
      if (Object.hasOwn(parsed, 'mcpServers')) {
        if (!parsed.mcpServers || typeof parsed.mcpServers !== 'object' || Array.isArray(parsed.mcpServers)) {
          throw new ApiError(400, 'ERR_INVALID_MCP_CONFIG', 'mcpServers must be a JSON object');
        }
        rawServers = parsed.mcpServers as Record<string, unknown>;
      }
      const entries = Object.entries(rawServers);
      if (entries.length === 0) throw new ApiError(400, 'ERR_INVALID_MCP_CONFIG', 'no MCP servers found in JSON');

      const validated: PreviewMCPRecord[] = [];
      for (const [name, val] of entries) {
        if (!isValidMCPName(name)) {
          throw new ApiError(400, 'ERR_INVALID_MCP_NAME', `invalid or reserved MCP server name "${name}"`);
        }
        if (!val || typeof val !== 'object' || Array.isArray(val)) {
          throw new ApiError(400, 'ERR_INVALID_MCP_CONFIG', `MCP server "${name}" must be an object`);
        }
        const entry = val as Record<string, unknown>;
        if (entry.type !== undefined && typeof entry.type !== 'string') {
          throw new ApiError(400, 'ERR_INVALID_MCP_CONFIG', `MCP server "${name}" type must be a string`);
        }
        if (entry.command !== undefined && typeof entry.command !== 'string') {
          throw new ApiError(400, 'ERR_INVALID_MCP_CONFIG', `MCP server "${name}" command must be a string`);
        }
        if (entry.url !== undefined && typeof entry.url !== 'string') {
          throw new ApiError(400, 'ERR_INVALID_MCP_CONFIG', `MCP server "${name}" url must be a string`);
        }
        if (entry.disabled !== undefined && typeof entry.disabled !== 'boolean') {
          throw new ApiError(400, 'ERR_INVALID_MCP_CONFIG', `MCP server "${name}" disabled must be a boolean`);
        }
        if (entry.enabled !== undefined && typeof entry.enabled !== 'boolean') {
          throw new ApiError(400, 'ERR_INVALID_MCP_CONFIG', `MCP server "${name}" enabled must be a boolean`);
        }
        const typRaw = typeof entry.type === 'string' ? entry.type.trim().toLowerCase() : '';
        const cmd = typeof entry.command === 'string' ? entry.command.trim() : '';
        const urlRaw = typeof entry.url === 'string' ? entry.url.trim() : '';
        const enabled = entry.disabled !== true && entry.enabled !== false;
        const transport: MachineMCPTransport =
          typRaw === 'sse'
            ? 'sse'
            : typRaw === 'http' || typRaw === 'streamable-http' || typRaw === 'streamable_http' || (!typRaw && !cmd && !!urlRaw)
              ? 'http'
              : !typRaw || typRaw === 'stdio'
                ? 'stdio'
                : (() => {
                    throw new ApiError(400, 'ERR_INVALID_MCP_CONFIG', `unsupported transport type for "${name}"`);
                  })();
        if (transport === 'stdio') {
          if (!cmd) throw new ApiError(400, 'ERR_INVALID_MCP_CONFIG', `MCP server "${name}" requires command`);
          if (entry.args !== undefined && (!Array.isArray(entry.args) || entry.args.some((a) => typeof a !== 'string'))) {
            throw new ApiError(400, 'ERR_INVALID_MCP_CONFIG', `MCP server "${name}" args must be an array of strings`);
          }
          const args = Array.isArray(entry.args) ? [...(entry.args as string[])] : undefined;
          const envKeys = validatePreviewSecretKeys(entry.env, 'env');
          validated.push({ name, type: 'stdio', enabled, command: cmd, args, envKeys });
        } else {
          const url = validatePreviewHttpUrl(urlRaw);
          const headerKeys = validatePreviewSecretKeys(entry.headers, 'header');
          validated.push({ name, type: transport, enabled, url, headerKeys });
        }
      }

      let table = previewMcpsByMachine.get(machineId);
      if (!table) {
        table = new Map<string, PreviewMCPRecord>();
        previewMcpsByMachine.set(machineId, table);
      }
      for (const rec of validated) table.set(rec.name, rec);
      return previewMCPCatalog(machineId);
    },
    async deleteMachineMCP(machineId, mcpName) {
      requirePreviewMCPMachine(machineId);
      if (!isValidMCPName(mcpName)) {
        throw new ApiError(400, 'ERR_INVALID_MCP_NAME', 'invalid or reserved MCP server name');
      }
      previewMcpsByMachine.get(machineId)?.delete(mcpName);
      return previewMCPCatalog(machineId);
    },
    async getMachineSSHCandidates(m) {
      return { localConfigAvailable: true, recommended: m.machineId, allHosts: ['mac-node', 'aux-node'],
        candidates: [{ alias: m.machineId, hostName: '192.0.2.18', score: 100, reachable: true, latencyMs: 24 }] };
    },
    async getProjectSuggestions(projectId) { return { projectId, suggestions: [] }; },
    async createProject(input) {
      const id = input.projectId || `project-${++nextId}`;
      const name = input.displayName || input.repoPath.split('/').pop()!;
      const p = project(id, name, [part(id, name, input.allowFolder ? 'folder' : 'git', input.repoPath, input.machineId)]);
      boot.projects.push(p);
      return structuredClone({ project: p });
    },
    async updateProjectSettings(id, input) {
      const p = getProject(id);
      p.displayName = input.displayName ?? p.displayName;
      p.sharedEnv = input.sharedEnv ?? p.sharedEnv;
      p.systemPrompt = input.systemPrompt ?? p.systemPrompt;
      p.defaultAdapter = input.defaultAdapter ?? p.defaultAdapter;
      return structuredClone({ project: p });
    },
    async deleteProject(projectId) {
      boot.projects = boot.projects.filter((p) => p.projectId !== projectId);
      for (const t of allTasks()) if (t.projectId === projectId) timelines.delete(t.taskId);
      return { projectId, removed: true };
    },
    async createProjectPart(id, input) {
      const p = getProject(id);
      const item = part(id, input.name, input.kind ?? 'git', input.absPath, input.machineId);
      p.parts!.push(item);
      return structuredClone({ project: p, part: item });
    },
    async updateProjectPart(id, partId, input) {
      const item = getPart(id, partId);
      item.name = input.name ?? item.name;
      item.kind = input.kind ?? item.kind;
      return structuredClone({ project: getProject(id), part: item });
    },
    async deleteProjectPart(id, partId) {
      const p = getProject(id);
      p.parts = p.parts!.filter((item) => item.partId !== partId);
      return structuredClone({ project: p });
    },
    async createProjectLocation(id, partId, input) {
      const item = getPart(id, partId);
      const loc = location(item, input);
      if (loc.isDefault) item.locations.forEach((l) => { l.isDefault = false; });
      item.locations.push(loc);
      return structuredClone({ project: getProject(id), location: loc });
    },
    async updateProjectLocation(id, partId, locId, input) {
      const item = getPart(id, partId);
      const loc = item.locations.find((l) => l.locationId === locId)!;
      if (input.isDefault) item.locations.forEach((l) => { l.isDefault = l === loc; });
      loc.machineId = input.machineId ?? loc.machineId;
      loc.absPath = input.absPath ?? loc.absPath;
      loc.isolation = input.isolation ?? loc.isolation;
      return structuredClone({ project: getProject(id) });
    },
    async deleteProjectLocation(id, partId, locId) {
      const item = getPart(id, partId);
      item.locations = item.locations.filter((l) => l.locationId !== locId);
      if (item.locations.length && !item.locations.some((l) => l.isDefault)) item.locations[0].isDefault = true;
      return structuredClone({ project: getProject(id) });
    },
    async refreshProjectLocations(id) { return structuredClone({ project: getProject(id) }); },
    async getNetworkSettings() { return structuredClone(network); },
    async updateNetworkSettings(input) {
      if (input.hubDisplayAlias != null) renameHub(input.hubDisplayAlias);
      network.dutyPriority = input.dutyPriority ?? network.dutyPriority;
      network.workspaceName = input.workspaceName ?? network.workspaceName;
      if (input.preferredIde !== undefined) {
        network.preferredIde = input.preferredIde || undefined;
        if (boot.setup) boot.setup.preferredIde = input.preferredIde || undefined;
      }
      boot.workspaceName = network.workspaceName;
      boot.setup!.dutyPriority = network.dutyPriority;
      return structuredClone(network);
    },
    async getVoiceSettings() {
      return structuredClone(
        boot.voiceSettings ?? {
          provider: 'native',
          hubNativeAvailable: true,
          hasApiKey: false,
          polishEnabled: false,
          ttsEnabled: false,
        },
      );
    },
    async updateVoiceSettings(input) {
      const cur = boot.voiceSettings ?? {
        provider: 'native' as const,
        hubNativeAvailable: true,
        hasApiKey: false,
        polishEnabled: false,
        ttsEnabled: false,
      };
      const next = {
        ...cur,
        provider: input.provider ?? cur.provider,
        endpointUrl: input.endpointUrl != null ? input.endpointUrl.trim() || undefined : cur.endpointUrl,
        model: input.model != null ? input.model.trim() || undefined : cur.model,
        hasApiKey: input.apiKey != null ? Boolean(input.apiKey.trim()) : cur.hasApiKey,
        customVocabulary:
          input.customVocabulary != null ? input.customVocabulary.trim() || undefined : cur.customVocabulary,
        polishEnabled: input.polishEnabled != null ? input.polishEnabled : cur.polishEnabled,
        polishEndpointUrl:
          input.polishEndpointUrl != null ? input.polishEndpointUrl.trim() || undefined : cur.polishEndpointUrl,
        polishModel: input.polishModel != null ? input.polishModel.trim() || undefined : cur.polishModel,
        ttsEnabled: input.ttsEnabled != null ? input.ttsEnabled : cur.ttsEnabled,
        ttsEndpointUrl:
          input.ttsEndpointUrl != null ? input.ttsEndpointUrl.trim() || undefined : cur.ttsEndpointUrl,
        ttsModel: input.ttsModel != null ? input.ttsModel.trim() || undefined : cur.ttsModel,
        ttsVoice: input.ttsVoice != null ? input.ttsVoice.trim() || undefined : cur.ttsVoice,
        ttsSpokenLang:
          input.ttsSpokenLang != null ? input.ttsSpokenLang.trim() || undefined : cur.ttsSpokenLang,
      };
      boot.voiceSettings = next;
      return structuredClone(next);
    },
    async getCompanionSettings() { return structuredClone({ wakeBatchThreshold: 3, ...(boot.companionSettings ?? { displayName: 'Hebi8' }) }); },
    async updateCompanionSettings(input) {
      const cur = { wakeBatchThreshold: 3, ...(boot.companionSettings ?? { displayName: 'Hebi8' }) };
      const displayName = input.displayName != null ? (input.displayName.trim().slice(0, 32) || 'Hebi8') : cur.displayName;
      const avatarSha256 = input.avatarSha256 !== undefined ? (input.avatarSha256?.trim().toLowerCase() || undefined) : cur.avatarSha256;
      const wakeBatchThreshold = input.wakeBatchThreshold != null ? Math.min(20, Math.max(1, Math.trunc(input.wakeBatchThreshold))) : cur.wakeBatchThreshold;
      boot.companionSettings = { displayName, ...(avatarSha256 ? { avatarSha256 } : {}), wakeBatchThreshold };
      return structuredClone(boot.companionSettings);
    },
    async transcribeAudio(_blob, opts) {
      const lang = opts?.language ?? 'zh';
      if (lang === 'en') return { text: 'Check hebi8-Orbit worktree voice transcription' };
      if (lang === 'ja') return { text: 'hebi8-Orbit の音声文字起こしを確認する' };
      return { text: '检查 hebi8-Orbit 语音转写预览结果' };
    },
    async polishAudioText(req) {
      return { text: req.text.trim() };
    },
    async synthesizeSpeech() {
      return new Blob([new Uint8Array(44)], { type: 'audio/wav' });
    },
    async discoverNetworks() {
      return { tailscaleAvailable: false, tailscaleOnline: false, durationMs: 20, scannedPeers: 0, hubs: [] };
    },
    async listClients() { return []; },
    async listMachines() { return structuredClone(boot.machines); },
    async updateMachine(id, input) {
      if (input.allowedRoots !== undefined) assertWorkWrite();
      const m = getMachine(id);
      m.displayAlias = input.displayAlias ?? m.displayAlias;
      if (m.transportMode === 'local_ws' && input.displayAlias != null) renameHub(input.displayAlias);
      m.sshAlias = input.sshAlias ?? m.sshAlias;
      m.allowedRoots = input.allowedRoots ?? m.allowedRoots;
      m.role = input.role ?? m.role;
      return structuredClone({ machines: boot.machines });
    },
    async deleteMachine(machineId) {
      boot.machines = boot.machines.filter((m) => m.machineId !== machineId);
      network.dutyPriority = network.dutyPriority!.filter((id) => id !== machineId);
      boot.setup!.dutyPriority = network.dutyPriority;
      return { removed: true, machineId };
    },
    async refreshMachineQuotas(machineId) {
      return { machineId, agentQuotas: getMachine(machineId).agentQuotas! };
    },
    async probeMachineAgents(machineId) { return { machineId, agents: getMachine(machineId).agents! }; },
    testMachineAgent: previewAgents.testMachineAgent,
    logoutMachineAgent: previewAgents.logoutMachineAgent,
    async installMachineAgent(machineId, adapter, req = {}) {
      assertWorkWrite();
      return applyPreviewAgentInstall(getMachine(machineId), adapter, req);
    },
    getGlobalAgentDefaults: previewAgents.getGlobalAgentDefaults,
    updateGlobalAgentDefault: previewAgents.updateGlobalAgentDefault,
    updateMachineAgent: previewAgents.updateMachineAgent,
    startAgentAuth: previewAgents.startAgentAuth,
    getAgentAuthStatus: previewAgents.getAgentAuthStatus,
    submitAgentAuthInput: previewAgents.submitAgentAuthInput,
    cancelAgentAuth: previewAgents.cancelAgentAuth,
    async handoverHub({ targetMachineId }) {
      const blockers = allTasks().filter((t) => t.activeAttemptId).map(({ taskId, title, state }) => ({ taskId, title, state }));
      return { ok: false, status: 409, blocked: true, response: { ready: false, targetMachineId, blockers } };
    },
    async getTaskGoals(taskId): Promise<GoalTrailView> {
      const tl = timelines.get(taskId);
      if (!tl) throw new ApiError(404, 'ERR_TASK_NOT_FOUND', '会话不存在');
      if (tl.task.parentTaskId) throw new ApiError(400, 'ERR_INVALID_INPUT', '子会话不支持独立目标链');
      const entries = goalsByTask.get(taskId) ?? [{
        id: 'goal_initial',
        title: tl.task.goal.split('\n')[0] || tl.task.title,
        state: 'active' as const,
        updatedAt: tl.task.createdAt,
        startSeq: 1,
        activeIntervals: [{ fromSeq: 1, fromMs: tl.task.createdAt }],
      }];
      const active = entries.find((g) => g.state === 'active');
      const pendingProposal = proposalsByTask.get(taskId);
      return structuredClone({
        goalTrail: entries,
        ...(active && { activeGoalId: active.id }),
        ...(pendingProposal && { pendingProposal }),
      });
    },
    async updateTaskGoals(taskId, req: UpdateTaskGoalRequest): Promise<GoalTrailView> {
      assertWorkWrite();
      const current = await this.getTaskGoals!(taskId);
      const entries = current.goalTrail;
      const active = entries.find((g) => g.state === 'active');
      const stamp = Date.now();
      const seq = ++boot.snapshotSeq;
      if (req.action === 'dismiss_proposal') {
        proposalsByTask.delete(taskId);
        return structuredClone({ goalTrail: entries, ...(active && { activeGoalId: active.id }) });
      }
      if (req.propose) {
        if (req.action !== 'start' && req.action !== 'pivot') {
          throw new ApiError(400, 'ERR_INVALID_INPUT', '仅支持对 start 或 pivot 提交建议');
        }
        const t = (req.title ?? '').trim();
        if (!t) throw new ApiError(400, 'ERR_INVALID_INPUT', '请填写目标标题');
        if (req.action === 'pivot' && !active) {
          throw new ApiError(400, 'ERR_INVALID_INPUT', '转向建议需要当前活跃目标');
        }
        const proposal: GoalProposal = {
          id: `prop-${++nextId}`,
          action: req.action,
          title: t,
          ...(req.action === 'pivot' && active ? { targetGoalId: active.id } : {}),
          proposedBy: 'human',
          updatedAt: stamp,
        };
        proposalsByTask.set(taskId, proposal);
        return structuredClone({
          goalTrail: entries,
          ...(active && { activeGoalId: active.id }),
          pendingProposal: proposal,
        });
      }
      const closeIv = (g: typeof entries[number]) => {
        const ivs = g.activeIntervals ?? [];
        const last = ivs[ivs.length - 1];
        if (last && !last.toMs) {
          last.toMs = stamp;
          last.toSeq = seq;
        }
        g.endSeq = seq;
      };
      if (req.action === 'start') {
        const t = (req.title ?? '').trim();
        if (!t) throw new ApiError(400, 'ERR_INVALID_INPUT', '请填写目标标题');
        if (active) { active.state = 'parked'; active.updatedAt = stamp; closeIv(active); }
        entries.push({
          id: `goal-${++nextId}`,
          title: t,
          state: 'active',
          updatedAt: stamp,
          inputId: req.inputId,
          startSeq: seq,
          activeIntervals: [{ fromSeq: seq, fromMs: stamp }],
        });
      } else if (req.action === 'park') {
        if (!active) throw new ApiError(400, 'ERR_INVALID_INPUT', '当前无活跃目标');
        active.state = 'parked';
        active.updatedAt = stamp;
        closeIv(active);
      } else if (req.action === 'finish') {
        if (!active) throw new ApiError(400, 'ERR_INVALID_INPUT', '当前无活跃目标');
        active.state = 'done';
        active.updatedAt = stamp;
        closeIv(active);
      } else if (req.action === 'pivot') {
        const t = (req.title ?? '').trim();
        if (!active || !t) throw new ApiError(400, 'ERR_INVALID_INPUT', '转向需要当前活跃目标与新标题');
        if (req.goalId && req.goalId !== active.id) {
          throw new ApiError(400, 'ERR_INVALID_INPUT', '转向目标与当前活跃目标不匹配');
        }
        active.state = 'pivoted';
        active.updatedAt = stamp;
        closeIv(active);
        entries.push({
          id: `goal-${++nextId}`,
          title: t,
          state: 'active',
          updatedAt: stamp,
          previousGoalId: active.id,
          inputId: req.inputId,
          startSeq: seq,
          activeIntervals: [{ fromSeq: seq, fromMs: stamp }],
        });
      } else if (req.action === 'resume') {
        const target = entries.find((g) => g.id === req.goalId && g.state === 'parked');
        if (!target) throw new ApiError(400, 'ERR_INVALID_INPUT', '只能恢复已暂存的目标');
        if (active) { active.state = 'parked'; active.updatedAt = stamp; closeIv(active); }
        target.state = 'active';
        target.updatedAt = stamp;
        target.endSeq = 0;
        target.activeIntervals = [...(target.activeIntervals ?? []), { fromSeq: seq, fromMs: stamp }];
      }
      proposalsByTask.delete(taskId);
      goalsByTask.set(taskId, entries);
      const nextActive = entries.find((g) => g.state === 'active');
      return structuredClone({ goalTrail: entries, ...(nextActive && { activeGoalId: nextActive.id }) });
    },
    async markTasksSeen(req: MarkTasksSeenRequest) {
      const out: Record<string, number> = {};
      const outEvents: Record<string, { seq: number; eventId?: string }> = {};
      const updated: SeenTaskSyncEntry[] = [];
      const seenEvByTask = boot.seenEvents ?? (boot.seenEvents = {});
      for (const entry of req.entries ?? []) {
        const id = entry.taskId?.trim();
        const tl = id ? timelines.get(id) : undefined;
        if (!id || !tl) continue;
        const curReady = tl.task.readyVersion ?? 0;
        const prevSeen = Math.max(seenByTask[id] ?? 0, tl.task.seenReadyVersion ?? 0);
        const clamped = Math.max(0, Math.min(entry.readyVersion ?? 0, curReady));
        const nextSeen = Math.max(prevSeen, clamped);
        if (nextSeen > 0) seenByTask[id] = nextSeen;
        tl.task.seenReadyVersion = nextSeen;
        out[id] = nextSeen;
        const prevEvSeq = Math.max(seenEvByTask[id]?.seq ?? 0, tl.task.seenEventSeq ?? 0);
        const candSeq = Math.max(0, Math.trunc(entry.seenEventSeq ?? 0));
        const nextEvSeq = Math.max(prevEvSeq, candSeq);
        const nextEvId = candSeq > prevEvSeq ? (entry.seenEventId?.trim() || undefined) : (seenEvByTask[id]?.eventId ?? tl.task.seenEventId);
        if (nextEvSeq > 0) {
          seenEvByTask[id] = { seq: nextEvSeq, ...(nextEvId ? { eventId: nextEvId } : {}) };
          tl.task.seenEventSeq = nextEvSeq;
          tl.task.seenEventId = nextEvId;
          outEvents[id] = seenEvByTask[id];
        }
        if (nextSeen > prevSeen || nextEvSeq > prevEvSeq) {
          updated.push({ taskId: id, ...(nextSeen > 0 ? { readyVersion: nextSeen } : {}), ...(nextEvSeq > 0 ? { seenEventSeq: nextEvSeq, ...(nextEvId ? { seenEventId: nextEvId } : {}) } : {}) });
        }
      }
      return structuredClone({ seenTasks: out, ...(Object.keys(outEvents).length > 0 && { seenEvents: outEvents }), ...(updated.length > 0 && { updated }) });
    },
    async getFleetUpdateStatus() { return structuredClone(fleet); },
    async checkFleetUpdate() {
      fleet.latest = {
        tag: 'v0.3.7', version: '0.3.7', publishedAt: new Date(now).toISOString(),
        checkedAt: now, assets: [{
          name: 'h8o-client-v0.3.7-darwin-arm64.zip', size: 1024, sha256: 'a'.repeat(64),
          url: 'https://example.com/h8o-client-v0.3.7-darwin-arm64.zip',
        }], htmlUrl: '', checksumsUrl: '', notes: '改进主控交接与桌面端更新体验。',
      };
      for (const node of fleet.nodes) node.updateAvailable = node.currentVersion !== fleet.latest.tag;
      return structuredClone(fleet);
    },
    async applyFleetUpdate({ target, machineId, retryJobId }) {
      const version = fleet.latest!.tag;
      const previous = fleet.fleetJob;
      if (target === 'failed' && (!previous || previous.id !== retryJobId || previous.version !== version)) {
        throw new ApiError(409, 'ERR_UPDATE_RETRY', '更新批次已变化');
      }
      const machineIds: string[] = [];
      let hubMachineId: string | undefined;
      const failures: Record<string, string> = {};
      for (const node of fleet.nodes) {
        const selected = target === 'failed' ? Object.hasOwn(previous?.failures ?? {}, node.machineId)
          : target === 'all' || (target === 'hub' ? node.isPrimaryHub : node.machineId === machineId);
        if (!selected || !node.online || !node.canSelfUpdate || !node.updateAvailable) continue;
        machineIds.push(node.machineId);
        if (target === 'all' && node.machineId === 'worker-node' &&
            typeof window !== 'undefined' && new URLSearchParams(window.location.search).get('fleet') === 'partial') {
          node.state = 'failed';
          node.detail = '等待节点重连超时';
          failures[node.machineId] = node.detail;
          continue;
        }
        node.detail = '';
        node.currentVersion = version;
        node.updateAvailable = false;
        node.state = 'succeeded';
        if (node.isPrimaryHub) {
          hubMachineId = node.machineId;
          fleet.hubVersion = version;
          network.hubHost!.hubVersion = version;
        }
        const machine = boot.machines.find((m) => m.machineId === node.machineId);
        if (machine) machine.runnerVersion = version;
      }
      if (previous) fleet.history = [previous, ...(fleet.history ?? [])].slice(0, 10);
      fleet.fleetJob = { id: 'preview-update-' + (++nextId), target, machineId, machineIds, hubMachineId, failures, version,
        state: Object.keys(failures).length ? 'partial' : 'succeeded', startedAt: now, updatedAt: now };
      return structuredClone({ job: fleet.fleetJob });
    },
    async configureFleetUpdate(input) { Object.assign(fleet.config, input); return { ...fleet.config }; },
    async getArmStatus() {
      const armedMachines = boot.machines
        .filter((m) => m.armed && m.armExpiresAt && m.armExpiresAt > Date.now())
        .map((m) => ({ machineId: m.machineId, expiresAt: m.armExpiresAt! }));
      return structuredClone({
        passkeyEnrolled: previewPasskeyEnrolled,
        rpId: 'localhost',
        armedMachines,
        pendingRequests: previewPendingArm.filter((r) => r.state === 'pending'),
      });
    },
    async createArmSetupLink() {
      return {
        setupUrl: `http://localhost/arm?setup=preview-${++nextId}`,
        expiresAt: Date.now() + 10 * 60_000,
      };
    },
    async createArmRequest(req) {
      const m = req.machineId ? boot.machines.find((item) => item.machineId === req.machineId) : undefined;
      const requestId = `arm_preview_${++nextId}`;
      const expiresAt = Date.now() + 90_000;
      previewPendingArm.push({
        requestId,
        machineId: req.machineId || '',
        machineName: m?.displayAlias || m?.displayName || req.machineId || '',
        state: 'pending',
        expiresAt,
        passkeyEnrolled: previewPasskeyEnrolled,
        rpId: 'localhost',
      });
      return {
        requestId,
        pollToken: `poll_preview_${nextId}`,
        machineId: req.machineId || '',
        machineName: m?.displayAlias || m?.displayName || req.machineId || '',
        approveUrl: `http://localhost/arm/${requestId}`,
        expiresAt,
      };
    },
    async requestArmChallenge(req) {
      return {
        challenge: 'preview-challenge',
        rpId: 'localhost',
        origin: 'http://localhost',
        purpose: req.purpose,
        machineId: req.machineId,
        requestId: req.requestId,
        expiresAt: Date.now() + 120_000,
      };
    },
    async verifyArmPasskey(req) {
      if (req.purpose === 'register') {
        previewPasskeyEnrolled = true;
        return { ok: true, purpose: 'register', rpId: 'localhost', passkeyEnrolled: true };
      }
      const m = req.machineId ? boot.machines.find((item) => item.machineId === req.machineId) : undefined;
      const exp = Date.now() + 30 * 60_000;
      if (m) {
        m.armed = true;
        m.armExpiresAt = exp;
      }
      return {
        ok: true,
        purpose: 'arm',
        rpId: 'localhost',
        machineId: req.machineId,
        requestId: req.requestId,
        armed: true,
        expiresAt: exp,
        passkeyEnrolled: previewPasskeyEnrolled,
      };
    },
    async beginPasskeyCeremony(req) {
      if (req.purpose === 'register') {
        previewPasskeyEnrolled = true;
        return { ok: true, purpose: 'register', rpId: 'localhost', passkeyEnrolled: true };
      }
      const reqEntry = req.requestId ? previewPendingArm.find((r) => r.requestId === req.requestId) : undefined;
      const targetId = reqEntry?.machineId || req.machineId || '';
      const m = targetId ? boot.machines.find((item) => item.machineId === targetId) : undefined;
      const exp = Date.now() + 30 * 60_000;
      if (m) {
        m.armed = true;
        m.armExpiresAt = exp;
      }
      if (reqEntry) reqEntry.state = 'approved';
      return {
        ok: true,
        purpose: 'arm',
        rpId: 'localhost',
        machineId: targetId,
        requestId: req.requestId,
        armed: true,
        expiresAt: exp,
        passkeyEnrolled: previewPasskeyEnrolled,
      };
    },
    async rejectArmRequest(requestId) {
      const reqEntry = previewPendingArm.find((r) => r.requestId === requestId);
      if (reqEntry) reqEntry.state = 'rejected';
      return structuredClone(
        reqEntry ?? {
          requestId,
          machineId: '',
          machineName: '',
          state: 'rejected',
          expiresAt: Date.now(),
          passkeyEnrolled: previewPasskeyEnrolled,
        },
      );
    },
    async disarmMachine(machineId) {
      const m = boot.machines.find((item) => item.machineId === machineId);
      const disarmed = Boolean(m?.armed);
      if (m) {
        m.armed = false;
        m.armExpiresAt = undefined;
      }
      return { ok: true, machineId, disarmed };
    },
    async fetchFileForPreview(params) {
      const filename = params.path.split('/').filter(Boolean).pop() || 'file';
      const md = `# ${filename}\n\nPreview fixture for \`${params.path}\`.`;
      return {
        blob: new Blob([md], { type: 'text/markdown; charset=utf-8' }),
        contentType: 'text/markdown; charset=utf-8',
        filename,
      };
    },
    async getDesktopNotificationSupport() {
      return { supported: false };
    },
    async showDesktopNotification() {
      return false;
    },
  } satisfies Partial<Hub>;
}

/** Replace the whole transport before React mounts. Unmodelled actions cannot reach a Hub or local helper. */
export function installPreviewApi() {
  const mock = createPreviewApi(Date.now(), typeof window !== 'undefined' && new URLSearchParams(window.location.search).get('hub') === 'pure');
  const fixtures: Partial<Hub> = {
    ...mock,
    fetchBlobText: api.fetchBlobText,
    downloadBlob: api.downloadBlob,
  };
  const unavailable = async () => { throw new Error('此操作需要连接真实工作区'); };
  for (const key of Object.keys(api) as (keyof Hub)[]) {
    Object.assign(api, { [key]: fixtures[key] ?? unavailable });
  }
  return mock.setBusPreset;
}
