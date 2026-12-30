import { memo, useContext, useMemo, useRef } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { isApprovalTerminal } from '../lib/approvalCache';
import { isAttemptQueuedUndispatched } from '../lib/commandReceipts';
import {
  ArrowUpRight,
  ChevronRight,
  FileSpreadsheet,
  FileText,
  Layers,
  Link2,
  Presentation,
  Table,
} from 'lucide-react';
import type {
  AttemptView,
  BoardMemberCursor,
  ChildTaskView,
  ContextInputRecord,
  EventRecord,
  InboxItemView,
  MachineView,
  ProjectView,
  TaskSummary,
  TaskTimelineResponse,
} from '../generated/protocol';
import { AuthedInlineImage } from '../components/AuthedInlineImage';
import { useCompanionIdentity, type CompanionIdentity } from '../components/CompanionIdentity';
import { PromptAttachmentList } from '../components/MediaAttachments';
import { ApprovalNotice } from '../components/ApprovalNotice';
import { ElicitationCard } from '../components/ElicitationCard';
import { FolderChangesCard } from '../components/FolderChangesCard';
import { Md, MdLinkContext, MdLinkProvider } from '../components/Md';
import { CrossDirSessionCards, type CrossDirSessionItem } from '../components/PAViews';
import { StatusMark } from '../components/StatusMark';
import { scheduleAttemptRawCatchup, useAttemptRaw, useMdLinkRecommendedSshHost } from '../hooks/queries';
import { api, errMsg } from '../lib/api';
import { findAgentProbe } from '../lib/agentCaps';
import { deliveryInlineImages, deliveryReusableArtifacts } from '../lib/artifacts';
import {
  PA_PROJECT_ID,
  SCRATCH_PROJECT_ID,
  artifactShortLabel,
  attemptStateLabel,
  basename,
  childSessionMark,
  cleanMachineName,
  formatTurnTokenMeta,
  hhmm,
  isAttemptLive,
  sessionMark,
  shortSha,
  taskTitle,
  triggerLabel,
} from '../lib/format';
import { collectProjectMachineRoots } from '../lib/fileLinks';
import { resolveSessionFileContext } from '../lib/ide';
import {
  buildTurnWorkMap,
  computeTurnSegmentLayout,
  localCalendarDayKey,
  resolveAttemptInputIds,
  type TimelineQuoteIndex,
} from '../lib/humanPromptBlocks';
import { navigate, paths } from '../lib/router';
import { indexChildReceiptBodies, resolveChildReceiptBody } from '../lib/wakeup';
import { useResting, toast, useWorkbenchStore } from '../store/useWorkbenchStore';
import {
  ChildReceiptCommRail,
  InboundCommRail,
  OutboundCommTrack,
  WakeupRail,
  extractOneLineGist,
  stripChildReceiptLinesFromMixedWakeup,
  stripSystemWakeupBoilerplate,
} from './CommRails';
import { Segments } from './Segments';
import {
  focusComposerModelSelector,
  isModelUnavailableError,
  pickSafeFallbackModel,
} from './composerMachineScope';
import {
  ContextInjectionRail,
  HumanBubbleInner,
  MessageReadTick,
  PureUiSubmissionRail,
  clusterPosClass,
  extractAttemptContextInjection,
  isPureUiSubmissionMessage,
} from './TimelineContextBars';
import {
  classifyTurnPrompt,
  hasVoicePrewarmVisibleEvidence,
  isEmptyVoicePrewarmAttempt,
  isNativeVoiceTurn,
  isVoiceC2CTurn,
  projectAttemptSegments,
} from './voiceChatGrouping';

export {
  ChildReceiptCommRail,
  ContextInjectionRail,
  InboundCommRail,
  WakeupRail,
  extractAttemptContextInjection,
  hasVoicePrewarmVisibleEvidence,
  isEmptyVoicePrewarmAttempt,
};

/** Invisible raw loader for hidden `voice_prewarm` shells so cold historical raw still hydrates without rendering a card. */
export function HiddenVoicePrewarmRawLoader({ attemptId, enabled, live }: { attemptId: string; enabled: boolean; live: boolean }) {
  useAttemptRaw(attemptId, { enabled, live, immutable: !live });
  return null;
}

/**
 * Resolves the stable historical parent attempt anchor for a child session:
 * 1. Exact `delegatedByAttemptId` match in `attempts`.
 * 2. Otherwise the last attempt whose `startedAt <= child.createdAt`.
 * 3. Fallback to `attempts[0]?.attemptId` (never `isLast`), preventing historical children from drifting down.
 */
export function resolveChildAnchorAttemptId(
  child: Pick<ChildTaskView, 'delegatedByAttemptId' | 'createdAt'>,
  attempts: readonly Pick<AttemptView, 'attemptId' | 'startedAt'>[],
): string | undefined {
  if (attempts.length === 0) return undefined;
  const explicit = child.delegatedByAttemptId?.trim();
  if (explicit && attempts.some((a) => a.attemptId === explicit)) {
    return explicit;
  }
  if (child.createdAt > 0) {
    let matched: string | undefined;
    for (const a of attempts) {
      if (a.startedAt > 0 && a.startedAt <= child.createdAt) {
        matched = a.attemptId;
      }
    }
    if (matched) return matched;
  }
  return attempts[0]?.attemptId;
}

const CODE_KINDS = new Set(['code_diff', 'mixed', 'workspace_snapshot']);

function ArtifactGlyph({ kind }: { kind: string }) {
  switch (kind) {
    case 'slides':
      return <Presentation size={14} strokeWidth={1.6} />;
    case 'sheet':
      return <FileSpreadsheet size={14} strokeWidth={1.6} />;
    case 'design':
      return <Layers size={14} strokeWidth={1.6} />;
    case 'word':
    case 'pdf':
      return <Table size={14} strokeWidth={1.6} />;
    default:
      return <FileText size={14} strokeWidth={1.6} />;
  }
}

function usePromptFor(attempt: AttemptView, tl: TaskTimelineResponse): { text: string; placeholder: boolean; detail: string[] } {
  const cache = useWorkbenchStore((s) => s.promptCache);
  return useMemo(() => {
    const task = tl.task;
    const serverPrompt = attempt.promptText?.trim() ?? '';
    switch (attempt.triggerKind) {
      case 'initial':
      case 'workspace_import':
        return { text: serverPrompt || task.goal, placeholder: false, detail: [] };
      case 'annotation_batch': {
        const anns = tl.annotations.filter((a) => a.triggeredAttemptId === attempt.attemptId);
        return {
          text: serverPrompt || `Review 批注 · ${anns.length || '若干'} 条`,
          placeholder: false,
          detail: anns.map((a) => {
            const lineRange = a.anchor.startLine
              ? a.anchor.endLine && a.anchor.endLine !== a.anchor.startLine
                ? `:${a.anchor.startLine}-${a.anchor.endLine}`
                : `:${a.anchor.startLine}`
              : '';
            const loc = a.anchor.path ? `${a.anchor.path}${lineRange}` : a.anchor.artifact || a.source;
            return `${loc} — ${a.body}`;
          }),
        };
      }
      case 'followup': {
        if (serverPrompt) return { text: serverPrompt, placeholder: false, detail: [] };
        const direct = cache[`att:${attempt.attemptId}`];
        if (direct) return { text: direct, placeholder: false, detail: [] };
        const ev = tl.events.find(
          (e) => e.kind === 'queue.updated' && e.payload?.action === 'dispatched' && e.payload?.dispatchedAttemptId === attempt.attemptId,
        );
        const inputId = typeof ev?.payload?.inputId === 'string' ? ev.payload.inputId : '';
        const viaQueue = inputId ? cache[`inp:${inputId}`] : '';
        if (viaQueue) return { text: viaQueue, placeholder: false, detail: [] };
        if (attempt.attachments && attempt.attachments.length > 0) {
          return { text: '', placeholder: false, detail: [] };
        }
        return { text: '追问', placeholder: true, detail: [] };
      }
      case 'retry':
        return { text: serverPrompt || `重试 · ${task.goal.split('\n')[0]}`, placeholder: !serverPrompt, detail: [] };
      case 'manual_import': {
        const d = tl.deliveries.find((x) => x.deliveryId === attempt.outputDeliveryId);
        return { text: `导入交付${d?.summary ? ` · ${d.summary}` : ''}`, placeholder: true, detail: [] };
      }
      case 'voice_prewarm':
        return { text: serverPrompt, placeholder: false, detail: [] };
      default:
        return { text: triggerLabel(attempt.triggerKind), placeholder: true, detail: [] };
    }
  }, [attempt, tl, cache]);
}

function RetryNotice({
  attempt,
  tl,
  machines,
  needsVerify,
}: {
  attempt: AttemptView;
  tl: TaskTimelineResponse;
  machines?: readonly MachineView[];
  needsVerify: boolean;
}) {
  const qc = useQueryClient();
  const resting = useResting();
  const noticeRef = useRef<HTMLDivElement | null>(null);
  const taskId = tl.task.taskId;
  const modelUnavailable = !needsVerify && isModelUnavailableError(attempt.errorCode, attempt.errorDetail);
  const activeProbe = useMemo(
    () => (modelUnavailable ? findAgentProbe(machines, attempt.machineId, attempt.adapter) : undefined),
    [modelUnavailable, machines, attempt.machineId, attempt.adapter],
  );
  const safeFallbackModel = useMemo(
    () => (modelUnavailable ? pickSafeFallbackModel(activeProbe, tl.runtimeConfig?.model) : undefined),
    [modelUnavailable, activeProbe, tl.runtimeConfig?.model],
  );
  const retryPrompt = attempt.promptText?.trim() || (attempt.triggerKind === 'initial' ? tl.task.goal.trim() : '');
  const hasRetryPayload = Boolean(retryPrompt || attempt.attachments?.length);
  const canSwitchAndRetry = Boolean(
    modelUnavailable && safeFallbackModel && hasRetryPayload && attempt.triggerKind !== 'annotation_batch',
  );
  const invalidateAfterRetry = () => {
    void qc.invalidateQueries({ queryKey: ['task-timeline', taskId] });
    void qc.invalidateQueries({ queryKey: ['bootstrap'] });
  };
  const retry = useMutation({
    mutationFn: () =>
      api.retryTask(taskId, {
        verifiedSite: needsVerify ? true : undefined,
        verifiedAttemptId: needsVerify ? attempt.attemptId : undefined,
      }),
    onSuccess: (res) => {
      toast(res.dispatched === false ? 'Hub 已入账 · 等待送达 Runner…' : '已发起重试');
      invalidateAfterRetry();
    },
    onError: (e) => toast(errMsg(e), 'err'),
  });
  const retryWithFallback = useMutation({
    mutationFn: () =>
      api.followup(taskId, {
        message: retryPrompt,
        mode: 'queue',
        config: { model: safeFallbackModel! },
        attachments: attempt.attachments?.length ? attempt.attachments : undefined,
        referencedTaskIds: attempt.refTasks?.length ? attempt.refTasks.map((r) => r.taskId) : undefined,
      }),
    onSuccess: (res) => {
      toast(res.dispatched === false ? `已切换为 ${safeFallbackModel} · 等待送达 Runner…` : `已切换为 ${safeFallbackModel} 并重试`);
      invalidateAfterRetry();
    },
    onError: (e) => toast(errMsg(e), 'err'),
  });
  const fallbackLabel =
    safeFallbackModel === activeProbe?.defaultModel?.trim() ? '切回默认模型重试' : `改用 ${safeFallbackModel ?? ''} 重试`;
  const busy = retry.isPending || retryWithFallback.isPending;
  return (
    <div ref={noticeRef} className={`it nt ${needsVerify ? '' : 'bad'}`}>
      <div className="nt-h">
        <span className="lbl" title={attempt.errorCode || undefined}>
          {needsVerify ? '上一轮中途断了' : attemptStateLabel(attempt.state)}
        </span>
      </div>
      <div className="nt-b">
        {needsVerify ? (
          '工作区可能有没提交的改动，看一眼再继续。'
        ) : modelUnavailable ? (
          <>
            <div>当前账号或端点不支持该模型，请切换其他模型后重试。</div>
            {attempt.errorDetail && <div className="faint" style={{ fontSize: 11.5, marginTop: 2 }}>{attempt.errorDetail}</div>}
          </>
        ) : (
          attempt.errorDetail || '这一轮没能完成。'
        )}
      </div>
      <div className="nt-a">
        {modelUnavailable ? (
          <>
            {canSwitchAndRetry && safeFallbackModel && (
              <button type="button" className="btn pri" disabled={resting || busy} title={`切换为 ${safeFallbackModel} 并重新发送`} onClick={() => retryWithFallback.mutate()}>
                {fallbackLabel}
              </button>
            )}
            <button type="button" className={canSwitchAndRetry ? 'btn' : 'btn pri'} disabled={resting || busy} onClick={() => focusComposerModelSelector(noticeRef.current, taskId)}>
              换模型
            </button>
            <button type="button" className="btn ghost" disabled={resting || busy} onClick={() => retry.mutate()}>
              重试
            </button>
          </>
        ) : (
          <button type="button" className="btn pri" disabled={resting || retry.isPending} onClick={() => retry.mutate()}>
            重试
          </button>
        )}
      </div>
    </div>
  );
}

export const Turn = memo(function Turn({
  attempt,
  index,
  isLast,
  tl,
  displayOnly = false,
  rawEnabled = true,
  compact = false,
  childrenList,
  nativeMembers,
  siblingChildren,
  allTasks,
  projects,
  machines,
  inboxByTask,
  activeChildId,
  activeNativeMember,
  onOpenChild,
  onOpenNativeMember,
  onJumpToAnchor,
  jumpFallbackByEventId,
  quoteIndex,
  contextInputs,
  companion: companionProp,
  inspectedAttemptId,
  onInspectRun,
  voiceCallActiveForTask = false,
  hiddenSayEventIds,
}: {
  attempt: AttemptView;
  index: number;
  isLast: boolean;
  tl: TaskTimelineResponse;
  displayOnly?: boolean;
  rawEnabled?: boolean;
  compact?: boolean;
  childrenList?: ChildTaskView[];
  nativeMembers?: BoardMemberCursor[];
  siblingChildren?: ChildTaskView[];
  allTasks?: TaskSummary[];
  projects?: ProjectView[];
  machines?: MachineView[];
  inboxByTask?: ReadonlyMap<string, InboxItemView[]>;
  activeChildId?: string;
  activeNativeMember?: string;
  onOpenChild?: (childTaskId: string) => void;
  onOpenNativeMember?: (member: BoardMemberCursor) => void;
  onJumpToAnchor?: (targetRef: string, fromEventId: string) => void;
  jumpFallbackByEventId?: Readonly<Record<string, string>>;
  quoteIndex?: TimelineQuoteIndex;
  contextInputs?: readonly ContextInputRecord[];
  companion?: CompanionIdentity;
  inspectedAttemptId?: string | null;
  onInspectRun?: (attemptId: string) => void;
  voiceCallActiveForTask?: boolean;
  hiddenSayEventIds?: ReadonlySet<string>;
}) {
  const defaultCompanion = useCompanionIdentity();
  const companion = companionProp ?? defaultCompanion;
  const qc = useQueryClient();
  const live = isAttemptLive(attempt.state);
  // Keep each historical answer visible while hydrating its raw ACP events; terminal turns stay cached across navigation.
  const raw = useAttemptRaw(attempt.attemptId, { enabled: rawEnabled, live, immutable: !live });
  // Retain the latest non-empty prose snapshot for this attempt so live getTaskTimeline refreshes
  // (whose events[] omits raw acp.message_batch) never flash blank before getAttemptRaw finishes,
  // while still picking up newly arriving finalized prose or editOf updates after a running mount.
  const savedProseRef = useRef<{ attemptId: string; events: EventRecord[] }>({ attemptId: '', events: [] });
  const savedProse = useMemo(() => {
    const fromTl = tl.events.filter((e) => e.attemptId === attempt.attemptId && e.kind === 'acp.message_batch');
    if (savedProseRef.current.attemptId !== attempt.attemptId) {
      savedProseRef.current = { attemptId: attempt.attemptId, events: fromTl };
    } else if (fromTl.length > 0) {
      savedProseRef.current = { attemptId: attempt.attemptId, events: fromTl };
    }
    return savedProseRef.current.events;
  }, [tl.events, attempt.attemptId]);
  const prompt = usePromptFor(attempt, tl);
  const promptCls = useMemo(() => classifyTurnPrompt(attempt, tl, prompt.text), [attempt, tl, prompt.text]);
  const {
    isPA,
    isPureChildResultTurn,
    isChildResult,
    isPAChildResult,
    attemptChildResults,
    turnChildResults,
    hasChildResults,
    isVoicePrewarm,
    showNonReceiptPrompt,
    effectivePromptText,
    isBusWakeup,
    isNonHumanWakeup,
    isDelegatedInitial,
    hasInitialHumanBubble,
  } = promptCls;
  const { segs, turnReply, projectedSegs: rawProjectedSegs } = useMemo(
    () => projectAttemptSegments(attempt, tl, raw.data ?? savedProse, promptCls),
    [attempt, tl, raw.data, savedProse, promptCls],
  );
  const projectedSegs = useMemo(
    () =>
      hiddenSayEventIds && hiddenSayEventIds.size > 0
        ? rawProjectedSegs.filter((s) => !(s.kind === 'busReply' && hiddenSayEventIds.has(s.eventId)))
        : rawProjectedSegs,
    [rawProjectedSegs, hiddenSayEventIds],
  );
  const openReview = useWorkbenchStore((s) => s.openReview);
  const seenTasks = useWorkbenchStore((s) => s.seenTasks);

  const approvals = tl.approvals
    .filter((a) => a.attemptId === attempt.attemptId && a.kind !== 'acp_elicitation' && !isApprovalTerminal(a.state))
    .sort((a, b) => a.createdAt - b.createdAt);
  const inlineElicitations = tl.approvals
    .filter(
      (a) =>
        a.attemptId === attempt.attemptId &&
        a.kind === 'acp_elicitation' &&
        (isApprovalTerminal(a.state) || displayOnly || !!tl.task.archivedAt),
    )
    .sort((a, b) => a.createdAt - b.createdAt);
  const deliveryIdx = attempt.outputDeliveryId
    ? tl.deliveries.findIndex((d) => d.deliveryId === attempt.outputDeliveryId)
    : -1;
  const delivery = deliveryIdx >= 0 ? tl.deliveries[deliveryIdx] : undefined;
  const taskIdle = !tl.task.activeAttemptId;
  const turnTokenMeta = useMemo(() => formatTurnTokenMeta(attempt.tokenUsage, attempt.sessionResetReason), [attempt.tokenUsage, attempt.sessionResetReason]);

  const inlineImages = delivery ? deliveryInlineImages(delivery) : [];
  const artifacts = delivery ? deliveryReusableArtifacts(delivery, tl.annotations) : [];
  const hasCodeDiff = !!delivery && CODE_KINDS.has(delivery.kind) && delivery.manifest.filesChanged > 0;

  const delegatedInbound = useMemo(() => {
    const fromId = promptCls.delegatedFromId;
    if (!fromId) return null;
    const sibMatch = (siblingChildren ?? tl.siblingChildren ?? []).find((s) => s.taskId === fromId);
    const parentMatch = tl.parentSummary?.taskId === fromId ? tl.parentSummary : undefined;
    const taskMatch = allTasks?.find((t) => t.taskId === fromId);
    const senderTitle =
      (sibMatch && taskTitle(sibMatch)) ||
      parentMatch?.title ||
      (taskMatch && taskTitle(taskMatch)) ||
      fromId;
    return { fromId, relation: promptCls.delegatedRelation, senderTitle };
  }, [promptCls.delegatedFromId, promptCls.delegatedRelation, tl.siblingChildren, tl.parentSummary, siblingChildren, allTasks]);

  const contextInjection = useMemo(
    () => extractAttemptContextInjection(tl.events, attempt.attemptId),
    [tl.events, attempt.attemptId],
  );
  const replyEventId = tl.replyEventIds?.[attempt.attemptId];
  const isTopLevel = !tl.task.parentTaskId;
  const hasVisibleBusSay = useMemo(
    () => projectedSegs.some((s) => s.kind === 'busReply' && !s.late),
    [projectedSegs],
  );
  const hasVisibleBubble = useMemo(
    () => projectedSegs.some((s) => s.kind === 'busReply' || s.kind === 'msg'),
    [projectedSegs],
  );
  const hasProcessWork = useMemo(
    () => projectedSegs.some((s) => s.kind === 'work' && s.items.length > 0),
    [projectedSegs],
  );
  const sentDelegations = useMemo(() => {
    if (isPA) return [];
    const sibPool = siblingChildren ?? tl.siblingChildren ?? [];
    const childPool = childrenList ?? tl.children ?? [];
    return tl.events
      .filter((e) => e.kind === 'delegation.sent' && e.attemptId === attempt.attemptId)
      .map((e) => {
        const p = e.payload ?? {};
        const targetTaskId = typeof p.targetTaskId === 'string' ? p.targetTaskId : '';
        const relation = typeof p.relation === 'string' ? p.relation : '';
        const summary = typeof p.summary === 'string' ? p.summary.trim() : '';
        const sibMatch = sibPool.find((x) => x.taskId === targetTaskId);
        const childMatch = childPool.find((x) => x.taskId === targetTaskId);
        const taskMatch = allTasks?.find((x) => x.taskId === targetTaskId);
        const targetMatch = sibMatch ?? childMatch ?? taskMatch;
        const targetMark = sibMatch
          ? childSessionMark(sibMatch, inboxByTask?.get(targetTaskId), seenTasks)
          : childMatch
            ? childSessionMark(childMatch, inboxByTask?.get(targetTaskId), seenTasks)
            : taskMatch
              ? sessionMark(taskMatch, inboxByTask?.get(targetTaskId), seenTasks)
              : null;
        const rawTitle = typeof p.targetTitle === 'string' ? p.targetTitle.trim() : '';
        const targetTitle = (targetMatch && taskTitle(targetMatch)) || rawTitle || targetTaskId;
        return {
          key: e.eventId || `ds:${e.seq}`,
          targetTaskId,
          targetTitle,
          targetMark,
          relation,
          summary,
          createdAt: e.createdAt,
        };
      })
      .filter((x) => !!x.targetTaskId);
  }, [isPA, tl.events, tl.siblingChildren, tl.children, siblingChildren, childrenList, allTasks, inboxByTask, seenTasks, attempt.attemptId]);
  const dispatchedChildren = useMemo(() => {
    if (!isTopLevel) return [];
    const pool = childrenList ?? tl.children ?? [];
    return pool.filter((c) => resolveChildAnchorAttemptId(c, tl.attempts) === attempt.attemptId);
  }, [isTopLevel, childrenList, tl.children, tl.attempts, attempt.attemptId]);

  const turnNativeMembers = isTopLevel && isLast && !isPA ? (nativeMembers ?? []) : [];

  // Hebi8 / PA dedicated cross-directory session jump cards (strictly top-level sessions referenced in visible prose).
  const paCrossDirCards = useMemo<CrossDirSessionItem[]>(() => {
    if (!isPA) return [];
    const projectMap = new Map((projects ?? []).map((p) => [p.projectId, p]));
    const machineMap = new Map((machines ?? []).map((m) => [m.machineId, m]));
    const taskMap = new Map<string, TaskSummary>();
    for (const t of allTasks ?? []) {
      if (t.projectId !== PA_PROJECT_ID && !t.parentTaskId && t.taskId !== tl.task.taskId) {
        taskMap.set(t.taskId, t);
      }
    }

    const resolveMachineLabel = (mid?: string, proj?: ProjectView): string | undefined => {
      const candidateId =
        mid ||
        proj?.parts?.[0]?.locations?.find((l) => l.isDefault)?.machineId ||
        proj?.parts?.[0]?.locations?.[0]?.machineId ||
        (proj?.defaultCapability ? proj.anchors?.[proj.defaultCapability]?.machine : undefined);
      if (!candidateId) return undefined;
      const m = machineMap.get(candidateId);
      return m ? m.displayAlias?.trim() || cleanMachineName(m) : candidateId;
    };

    const resolveProjectLabel = (pid: string): string => {
      if (pid === SCRATCH_PROJECT_ID) return '自由对话';
      return projectMap.get(pid)?.displayName || pid;
    };

    const cards: CrossDirSessionItem[] = [];
    const seen = new Set<string>();

    // Extract cross-directory top-level sessions explicitly linked (`#/t/<taskId>`) in visible bus_say (body/detail) or native Detail replies.
    const proseLines = projectedSegs
      .filter(
        (s): s is Extract<typeof s, { kind: 'busReply' | 'msg' }> =>
          (s.kind === 'busReply' || s.kind === 'msg') && !s.late,
      )
      .flatMap((s) =>
        (s.kind === 'busReply' ? [s.text, s.detail ?? ''] : [s.text])
          .filter(Boolean)
          .flatMap((part) => part.split('\n')),
      );

    const matchedIds: { taskId: string; line?: string }[] = [];
    const hashLinkRe = /#\/t\/([A-Za-z0-9_-]+)/g;
    for (const rawLine of proseLines) {
      let m: RegExpExecArray | null;
      hashLinkRe.lastIndex = 0;
      while ((m = hashLinkRe.exec(rawLine)) !== null) {
        const tid = m[1];
        if (tid && tid !== tl.task.taskId && !seen.has(tid) && taskMap.has(tid)) {
          seen.add(tid);
          matchedIds.push({ taskId: tid, line: rawLine });
        }
      }
    }

    for (const { taskId: tid, line } of matchedIds) {
      const t = taskMap.get(tid);
      if (!t) continue;
      const proj = projectMap.get(t.projectId);
      const inboxItems = inboxByTask?.get(t.taskId) ?? [];
      const mark = sessionMark(t, inboxItems, seenTasks);
      const cleanedLine = line
        ? line
            .replace(/\[([^\]]+)\]\(#\/t\/[A-Za-z0-9_-]+\)/g, '$1')
            .replace(new RegExp(`\\(?taskId\\s*=\\s*${tid}\\)?`, 'g'), '')
            .replace(tid, '')
            .replace(/^[#>*\-\d.\s]+/, '')
            .replace(/[`*_]/g, '')
            .replace(/\s+/g, ' ')
            .trim()
        : '';
      const hint =
        (inboxItems[0]?.title?.trim()) ||
        t.waitingReason?.trim() ||
        (cleanedLine && cleanedLine !== taskTitle(t) ? cleanedLine : '') ||
        t.goal?.split('\n')[0]?.trim() ||
        undefined;

      cards.push({
        key: `pa-cross:${t.taskId}`,
        taskId: t.taskId,
        projectId: t.projectId,
        title: taskTitle(t),
        projectLabel: resolveProjectLabel(t.projectId),
        machineLabel: resolveMachineLabel(undefined, proj),
        mark,
        hint,
      });
    }

    return cards;
  }, [isPA, projects, machines, allTasks, tl.task.taskId, projectedSegs, inboxByTask, seenTasks]);

  const receiptBodyByKey = useMemo(
    () => (hasChildResults || isChildResult ? indexChildReceiptBodies(tl.events) : new Map<string, string>()),
    [hasChildResults, isChildResult, tl.events],
  );

  const resolveChildResultBody = (cr?: typeof attempt.childResult) =>
    resolveChildReceiptBody(
      cr,
      receiptBodyByKey,
      isPureChildResultTurn ? stripSystemWakeupBoilerplate(attempt.promptText ?? '') : '',
    );

  const parentLinkCtx = useContext(MdLinkContext);
  const turnProject = useMemo(
    () => projects?.find((p) => p.projectId === tl.task.projectId),
    [projects, tl.task.projectId],
  );
  const turnFileCtx = useMemo(
    () =>
      resolveSessionFileContext({
        task: tl.task,
        attempt,
        deliveries: tl.deliveries,
        project: turnProject,
        machines: machines ?? parentLinkCtx.machines,
        runtimeConfig: tl.runtimeConfig,
      }),
    [tl.task, attempt, tl.deliveries, turnProject, machines, parentLinkCtx.machines, tl.runtimeConfig],
  );
  const turnMachineId = turnFileCtx.machineId ?? parentLinkCtx.machineId;
  const turnWorktreePath =
    turnFileCtx.worktreePath ?? (turnMachineId === parentLinkCtx.machineId ? parentLinkCtx.worktreePath : undefined);
  const turnMachineDiffers = !!turnMachineId && turnMachineId !== parentLinkCtx.machineId;
  const turnRecommendedSsh = useMdLinkRecommendedSshHost(
    turnMachineId,
    machines ?? parentLinkCtx.machines,
    turnMachineDiffers,
    parentLinkCtx.hubCurrentMachineId,
  );

  const childPool = childrenList ?? tl.children ?? [];

  const delegatedSenderCtx = useMemo(() => {
    if (!delegatedInbound) return null;
    const sibMatch = (siblingChildren ?? tl.siblingChildren ?? []).find((s) => s.taskId === delegatedInbound.fromId);
    const machineId = sibMatch?.machineId || turnMachineId;
    return { machineId, worktreePath: undefined as string | undefined };
  }, [delegatedInbound, siblingChildren, tl.siblingChildren, turnMachineId]);
  const delegatedMachineDiffers = !!delegatedSenderCtx?.machineId && delegatedSenderCtx.machineId !== turnMachineId;
  const delegatedRecommendedSsh = useMdLinkRecommendedSshHost(
    delegatedSenderCtx?.machineId,
    machines ?? parentLinkCtx.machines,
    delegatedMachineDiffers,
    parentLinkCtx.hubCurrentMachineId,
  );

  const effectiveTurnSsh = turnMachineDiffers ? turnRecommendedSsh : parentLinkCtx.recommendedSshHost;
  const hasHiddenChildResultInfo =
    isPAChildResult && (attemptChildResults.length > 0 || Boolean((attempt.promptText ?? '').trim()));
  const isNativeVoice = useMemo(() => isNativeVoiceTurn(attempt, segs), [attempt, segs]);
  const isVoiceC2C = useMemo(
    () => isVoiceC2CTurn(attempt, segs, { isPA, voiceCallActiveForTask }),
    [attempt, segs, isPA, voiceCallActiveForTask],
  );
  const hideInlineProcess = isPA || isVoiceC2C;
  const renderMsgAsSay = isNativeVoice && !isNonHumanWakeup;
  const attemptInputIds = useMemo(
    () => resolveAttemptInputIds(attempt.attemptId, tl.events, tl.inTurnInputs, contextInputs, attempt.inputIds),
    [attempt.attemptId, attempt.inputIds, tl.events, tl.inTurnInputs, contextInputs],
  );
  const initialReceiptState: 'sent' | 'read' = isAttemptQueuedUndispatched(attempt) ? 'sent' : 'read';
  const pureUiInitial =
    hasInitialHumanBubble &&
    prompt.detail.length === 0 &&
    !(attempt.refTasks && attempt.refTasks.length > 0)
      ? isPureUiSubmissionMessage(effectivePromptText, attempt.attachments)
      : null;
  const initialDayKey = localCalendarDayKey(attempt.startedAt);
  const initialHasBubble = Boolean(
    hasInitialHumanBubble &&
      !pureUiInitial &&
      (effectivePromptText || !(attempt.attachments && attempt.attachments.length > 0)),
  );
  const canInspectRun =
    (isPA || isVoiceC2C) && !compact && Boolean(onInspectRun) && (hasProcessWork || dispatchedChildren.length > 0 || hasHiddenChildResultInfo);
  const isInspecting = canInspectRun && inspectedAttemptId === attempt.attemptId;
  const inspectLabel = isPA ? '查看运行' : '查看推理';
  const runInspectorTrigger = canInspectRun ? (
    <button
      type="button"
      className={`pa-run-btn${isInspecting ? ' is-active' : ''}`}
      aria-label={inspectLabel}
      aria-pressed={isInspecting}
      onClick={() => onInspectRun?.(attempt.attemptId)}
    >
      {inspectLabel}
    </button>
  ) : null;
  const activeTypingLive =
    live && attempt.state !== 'waiting_approval' && attempt.state !== 'waiting_resource';
  const showSegmentsContent = !((!rawEnabled || raw.isLoading) && !raw.data && !savedProse.length && !raw.isError);
  const rawSettledForHeader =
    live || raw.isError || Boolean(raw.data) || savedProse.length > 0 || attempt.replyKind !== undefined;
  const expectBusSayForHeader = hasVisibleBusSay || attempt.replyKind === 'bus_say';
  const attachRunTriggerToSegments = Boolean(runInspectorTrigger && showSegmentsContent && hasVisibleBubble);
  const workMap = useMemo(() => buildTurnWorkMap(projectedSegs), [projectedSegs]);
  const turnLayout = useMemo(
    () =>
      computeTurnSegmentLayout({
        visible: projectedSegs,
        workByKey: workMap.workByKey,
        reply: turnReply,
        live,
        hideInlineProcess,
        renderMsgAsSay,
        attemptFinishedAt: attempt.finishedAt,
        initialDayKey,
        leadingUserTimestamp: initialHasBubble ? attempt.startedAt : undefined,
      }),
    [
      projectedSegs,
      workMap.workByKey,
      turnReply,
      live,
      hideInlineProcess,
      renderMsgAsSay,
      attempt.finishedAt,
      initialDayKey,
      initialHasBubble,
      attempt.startedAt,
    ],
  );
  const initialClusterPos = turnLayout.leadingUserPos;

  const turnContent = (
    <div
      className={`turn${live ? ' is-live' : ''}`}
      id={`turn-${attempt.attemptId}`}
      data-turn={index}
      data-attempt-id={attempt.attemptId}
      data-turn-anchor={attempt.attemptId}
    >
      {contextInjection && <ContextInjectionRail injection={contextInjection} />}
      {!isPA && (hasChildResults || isChildResult) && (
        (turnChildResults.length > 0 ? turnChildResults : [attempt.childResult]).map((cr, rIdx) => (
          <ChildReceiptCommRail
            key={cr?.childAttemptId || `${cr?.msgId || attempt.attemptId}:${rIdx}`}
            cr={cr}
            bodyMd={resolveChildResultBody(cr)}
            previewText={cr?.summary?.trim() || cr?.errorDetail?.trim() || undefined}
            time={hhmm(attempt.startedAt)}
            deliveries={tl.deliveries}
            childrenPool={childPool}
            fallbackMachineId={turnMachineId}
            fallbackWorktreePath={turnWorktreePath}
            fallbackSshHost={effectiveTurnSsh}
            machines={machines ?? parentLinkCtx.machines}
            onOpenChild={onOpenChild}
          />
        ))
      )}
      {isPAChildResult ? (
        expectBusSayForHeader || live || !rawSettledForHeader ? null : (
          <WakeupRail
            reason={attempt.busWakeReason || 'child_result'}
            rawText={effectivePromptText || attempt.promptText || ''}
            time={hhmm(attempt.startedAt)}
          />
        )
      ) : showNonReceiptPrompt && (!isPA && delegatedInbound ? (
        <MdLinkProvider
          machineId={delegatedSenderCtx?.machineId}
          worktreePath={undefined}
          recommendedSshHost={delegatedMachineDiffers ? delegatedRecommendedSsh : effectiveTurnSsh}
        >
          <InboundCommRail
            title={delegatedInbound.senderTitle}
            bodyMd={stripSystemWakeupBoilerplate(
              (!isPA && hasChildResults && !isPureChildResultTurn
                ? stripChildReceiptLinesFromMixedWakeup(prompt.text || attempt.promptText || '')
                : prompt.text || attempt.promptText || ''),
            )}
            time={hhmm(attempt.startedAt)}
            targetTaskId={delegatedInbound.fromId}
            openLinkLabel={delegatedInbound.relation === 'sibling' && onOpenChild ? '切换查看' : '打开会话'}
            onOpenTarget={delegatedInbound.relation === 'sibling' ? onOpenChild : undefined}
          />
        </MdLinkProvider>
      ) : isBusWakeup ? (
        <WakeupRail
          reason={attempt.busWakeReason}
          rawText={effectivePromptText || attempt.promptText || ''}
          time={hhmm(attempt.startedAt)}
        />
      ) : isDelegatedInitial ? (
        <InboundCommRail
          title={
            tl.parentSummary?.title ||
            (attempt.initiatorActorKind === 'pa' ? 'Hebi8 派发' : '任务委派')
          }
          bodyMd={effectivePromptText || attempt.promptText || ''}
          time={hhmm(attempt.startedAt)}
          targetTaskId={tl.parentSummary?.taskId}
          openLinkLabel={tl.parentSummary ? '打开父会话' : undefined}
        />
      ) : pureUiInitial ? (
        <PureUiSubmissionRail
          ui={pureUiInitial}
          timestamp={attempt.startedAt}
          receiptState={initialReceiptState}
          inputId={attemptInputIds[0]}
          inputIds={attemptInputIds.length > 1 ? attemptInputIds.join(' ') : undefined}
        />
      ) : (
        <div
          className={`it u ${clusterPosClass(initialClusterPos)}`}
          data-cluster-pos={initialClusterPos}
          data-voice-origin={attempt.voiceMode || isVoiceC2C ? 'true' : undefined}
          data-input-id={attemptInputIds[0] || undefined}
          data-input-ids={attemptInputIds.length > 1 ? attemptInputIds.join(' ') : undefined}
        >
          {attempt.refTasks && attempt.refTasks.length > 0 && (
            <div className="turn-refs" aria-label="引用的对话">
              {attempt.refTasks.map((ref) => (
                <button
                  key={ref.taskId}
                  type="button"
                  className="turn-ref-pill"
                  title={ref.projectName ? `${ref.projectName} · ${ref.title}` : ref.title}
                  onClick={() => navigate(ref.projectId === PA_PROJECT_ID ? paths.pa(ref.taskId) : paths.session(ref.taskId))}
                >
                  <Link2 size={11} strokeWidth={1.7} />
                  <span className="turn-ref-proj">
                    {ref.projectName || (ref.projectId === SCRATCH_PROJECT_ID ? '对话' : ref.projectId === PA_PROJECT_ID ? 'Hebi8' : ref.projectId)}
                  </span>
                  <span className="ell">{ref.title || ref.taskId}</span>
                </button>
              ))}
            </div>
          )}
          {attempt.attachments && attempt.attachments.length > 0 && (
            <PromptAttachmentList attachments={attempt.attachments} align="end" />
          )}
          {initialHasBubble ? (
            <div className={`ub ${prompt.placeholder ? 'phd' : ''}`}>
              <HumanBubbleInner
                rawText={effectivePromptText}
                attachments={attempt.attachments}
                voiceOrigin={Boolean(attempt.voiceMode)}
                timestamp={attempt.startedAt}
                receiptState={initialReceiptState}
                sourceId={attemptInputIds[0] || attempt.attemptId}
                onJumpToAnchor={onJumpToAnchor}
              />
            </div>
          ) : (
            <div className="umeta is-media-only-meta">
              <span className="umeta-time mono">{hhmm(attempt.startedAt)}</span>
              <MessageReadTick state={initialReceiptState} />
            </div>
          )}
          {prompt.detail.length > 0 && (
            <div className="udetail">
              {prompt.detail.slice(0, 8).map((d, i) => (
                <div key={i} className="ell">
                  {d}
                </div>
              ))}
              {prompt.detail.length > 8 && <div className="faint">… 另 {prompt.detail.length - 8} 条</div>}
            </div>
          )}
        </div>
      ))}

      {attempt.state === 'waiting_resource' && (
        <div className="it nt">
          <div className="nt-h">
            <span className="lbl">等待资源</span>
          </div>
          <div className="nt-b">{tl.task.waitingReason || '目标资源暂不可用，就绪后自动继续。'}</div>
        </div>
      )}

      {showSegmentsContent && (
        <>
          <Segments
            segs={segs}
            projectedSegs={projectedSegs}
            turnReply={turnReply}
            live={live}
            isPA={isPA}
            isVoiceC2C={isVoiceC2C}
            hideInlineProcess={hideInlineProcess}
            renderMsgAsSay={renderMsgAsSay}
            voiceMode={attempt.voiceMode || voiceCallActiveForTask}
            isNonHumanWakeup={isNonHumanWakeup}
            isSubscribedWakeup={attempt.turnPresenceMode === 'subscribed_wakeup'}
            promoteFirstInput={isVoicePrewarm}
            attemptFinishedAt={attempt.finishedAt}
            replyEventId={replyEventId}
            compact={compact}
            taskId={tl.task.taskId}
            displayOnly={displayOnly || !!tl.task.archivedAt}
            onJumpToAnchor={onJumpToAnchor}
            jumpFallbackByEventId={jumpFallbackByEventId}
            quoteIndex={quoteIndex}
            companion={companion}
            initialDayKey={initialDayKey}
            leadingUserTimestamp={initialHasBubble ? attempt.startedAt : undefined}
            workMap={workMap}
            turnLayout={turnLayout}
            turnTokenMeta={live || attempt.state === 'succeeded' ? turnTokenMeta : null}
            runInspectorTrigger={attachRunTriggerToSegments ? runInspectorTrigger : undefined}
            onInspectAttempt={isVoiceC2C && canInspectRun ? () => onInspectRun?.(attempt.attemptId) : undefined}
          />
          {raw.isError && !displayOnly && (
            <div className="it nt">
              <div className="nt-b" style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
                <span>
                  {raw.data?.length || savedProse.length ? '后续内容未完整载入：' : '载入回复失败：'}
                  {errMsg(raw.error)}
                </span>
                <button
                  type="button"
                  className="btn ghost sm"
                  disabled={raw.isFetching}
                  onClick={() => scheduleAttemptRawCatchup(qc, attempt.attemptId)}
                >
                  {raw.isFetching ? '重试中…' : '重试载入'}
                </button>
              </div>
            </div>
          )}
        </>
      )}

      {approvals.map((ap) => (
        <div className="it" key={ap.approvalId} inert={displayOnly}>
          <ApprovalNotice approval={ap} />
        </div>
      ))}

      {inlineElicitations.map((ap) => (
        <div className="it" key={ap.approvalId}>
          <ElicitationCard approval={ap} displayOnly={displayOnly || !!tl.task.archivedAt} />
        </div>
      ))}

      {isPA && !compact && paCrossDirCards.length > 0 && (
        <CrossDirSessionCards items={paCrossDirCards} />
      )}

      {!isPA && (dispatchedChildren.length > 0 || turnNativeMembers.length > 0) && (
        <OutboundCommTrack
          parentTaskId={tl.task.taskId}
          parentProjectId={tl.task.projectId}
          children={dispatchedChildren}
          nativeMembers={turnNativeMembers}
          machines={machines}
          inboxByTask={inboxByTask}
          seenTasks={seenTasks}
          activeChildId={activeChildId}
          activeNativeMember={activeNativeMember}
          onOpenChild={onOpenChild}
          onOpenNativeMember={onOpenNativeMember}
        />
      )}

      {!isPA &&
        sentDelegations.map((msg) => (
          <details className="it comm-out-msg" key={msg.key}>
            <summary className={`comm-row is-out ${!msg.targetMark ? 'is-resting' : ''}`}>
              <span className="comm-dir-ico is-out" aria-hidden="true">
                <ArrowUpRight size={13} strokeWidth={1.75} />
              </span>
              <span className="comm-ttl" title={msg.targetTitle}>
                {msg.targetTitle}
              </span>
              <span className="comm-meta">{extractOneLineGist(msg.summary)}</span>
              <span className="comm-trail">
                <StatusMark mark={msg.targetMark} />
                <span className="comm-chev" aria-hidden="true">
                  <ChevronRight size={12} strokeWidth={1.7} />
                </span>
              </span>
            </summary>
            <div className="comm-in-body">
              <Md text={msg.summary || '已发送消息'} />
              <div className="comm-in-foot">
                <span>{hhmm(msg.createdAt)}</span>
                <button
                  type="button"
                  className="sub-ret-link"
                  onClick={() => {
                    if (onOpenChild) onOpenChild(msg.targetTaskId);
                    else navigate(paths.session(msg.targetTaskId));
                  }}
                >
                  <span>{onOpenChild ? (msg.relation === 'sibling' ? '切换查看' : '分屏查看') : '打开会话'}</span>
                  <ChevronRight size={11.5} strokeWidth={1.8} />
                </button>
              </div>
            </div>
          </details>
        ))}

      {!activeTypingLive && runInspectorTrigger && !attachRunTriggerToSegments && (
        <div className="it pa-run-meta">{runInspectorTrigger}</div>
      )}

      {/* Conversation-inline images/diagrams render directly in flow (NOT forced into Artifacts) */}
      {inlineImages.length > 0 && (
        <div className="it inline-media-stack">
          {inlineImages.map((img) => (
            <AuthedInlineImage key={`${img.sha256}:${img.path}`} sha256={img.sha256} name={basename(img.path)} />
          ))}
        </div>
      )}

      {/* Reusable Artifacts shelf below the reply turn */}
      {!compact && artifacts.length > 0 && (
        <div className="it dlv-section">
          <div className="dlv-section-hd">
            <span className="dlv-section-title">Artifacts</span>
          </div>
          <div className="dlv-grid">
            {artifacts.map((art) => (
              <button
                type="button"
                key={art.artifactId}
                className="dlv-card"
                onClick={() => openReview('art', delivery!.taskId, delivery!.deliveryId, art.artifactId)}
              >
                <span className="dlv-ico">
                  <ArtifactGlyph kind={art.kind} />
                </span>
                <span className="dlv-info">
                  <span className="dlv-title">{art.title}</span>
                  {art.locator !== art.title && <span className="dlv-meta mono">{art.locator}</span>}
                </span>
                <span className="dlv-kind-tag">{artifactShortLabel(art.kind)}</span>
              </button>
            ))}
          </div>
        </div>
      )}

      {/* Plain-folder in-place changes strip (full prose width, airy border + left rail) */}
      {!compact && attempt.folderChanges && attempt.folderChanges.files.length > 0 && (
        <FolderChangesCard
          taskId={tl.task.taskId}
          attemptId={attempt.attemptId}
          changes={attempt.folderChanges}
        />
      )}

      {/* Quiet Source Diff line when code changes were produced */}
      {delivery && hasCodeDiff && (
        <div className="it dline" title={shortSha(delivery.headSha) || undefined}>
          <span>代码改动</span>
          <span className="mono">
            <span className="add">+{delivery.manifest.insertions}</span> <span className="del">−{delivery.manifest.deletions}</span>
          </span>
          <button
            type="button"
            className="lk"
            onClick={() => openReview('code', delivery.taskId, undefined, undefined, tl.task.parentTaskId ? 'total' : 'step')}
          >
            Source Review
          </button>
        </div>
      )}

      {(() => {
        const showRetryNotice =
          !displayOnly &&
          isLast &&
          taskIdle &&
          (attempt.state === 'needs_verification' || attempt.state === 'failed' || attempt.state === 'expired');
        const doneTokenText = turnTokenMeta
          ? turnTokenMeta.isAnomaly
            ? turnTokenMeta.text
            : turnTokenMeta.usageText
          : null;
        const finishedTime = attempt.finishedAt ? hhmm(attempt.finishedAt) : '';
        const prefixParts = [!showRetryNotice ? attemptStateLabel(attempt.state) : '', finishedTime].filter(Boolean);
        const showDoneLine = !live && attempt.state !== 'succeeded' && (prefixParts.length > 0 || Boolean(doneTokenText));
        return (
          <>
            {showRetryNotice && (
              <RetryNotice
                attempt={attempt}
                tl={tl}
                machines={machines ?? parentLinkCtx.machines}
                needsVerify={attempt.state === 'needs_verification'}
              />
            )}
            {showDoneLine && (
              <div
                className="it done-line"
                style={doneTokenText ? { flexWrap: 'wrap', whiteSpace: 'normal' } : undefined}
              >
                {prefixParts.join(' · ')}
                {turnTokenMeta && doneTokenText && (
                  <span
                    className={`mono${turnTokenMeta.isAnomaly ? ' done-token-anomaly' : ''}`}
                    data-token-usage=""
                    title={turnTokenMeta.title}
                  >
                    {prefixParts.length > 0 ? ' · ' : ''}
                    {doneTokenText}
                  </span>
                )}
              </div>
            )}
          </>
        );
      })()}
    </div>
  );

  const turnProjectRoots = useMemo(
    () => collectProjectMachineRoots(turnProject, turnMachineId),
    [turnProject, turnMachineId],
  );
  const turnWorkspaceRoot = turnWorktreePath || turnProjectRoots[0] || (turnMachineDiffers ? undefined : parentLinkCtx.workspaceRoot);

  const rawComplete = !live && !raw.isLoading && raw.data !== undefined;
  if (isEmptyVoicePrewarmAttempt(attempt, tl, raw.data ?? savedProse, rawComplete)) {
    return null;
  }

  if (turnMachineDiffers || turnWorktreePath !== parentLinkCtx.worktreePath || attempt.attemptId !== parentLinkCtx.attemptId) {
    return (
      <MdLinkProvider
        taskId={tl.task.taskId}
        attemptId={attempt.attemptId}
        machineId={turnMachineId}
        worktreePath={turnWorktreePath}
        workspaceRoot={turnWorkspaceRoot}
        projectRoots={turnProjectRoots.length > 0 ? turnProjectRoots : parentLinkCtx.projectRoots}
        machines={machines ?? parentLinkCtx.machines}
        ideScheme={turnFileCtx.ideScheme ?? parentLinkCtx.ideScheme}
        recommendedSshHost={turnMachineDiffers ? turnRecommendedSsh : parentLinkCtx.recommendedSshHost}
      >
        {turnContent}
      </MdLinkProvider>
    );
  }

  return turnContent;
});
