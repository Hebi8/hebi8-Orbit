import { memo, useContext, useMemo, useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { isApprovalTerminal } from '../lib/approvalCache';
import { isAttemptQueuedUndispatched, STAGE2_LABELS } from '../lib/commandReceipts';
import {
  ArrowUpRight,
  AudioLines,
  Bell,
  ChevronRight,
  Clock,
  CornerDownLeft,
  FileSpreadsheet,
  FileText,
  Layers,
  Link2,
  Mail,
  Presentation,
  Rss,
  ShieldCheck,
  Table,
} from 'lucide-react';
import type {
  AttemptView,
  BoardMemberCursor,
  ChildResultMeta,
  ChildTaskView,
  DeliveryView,
  InboxItemView,
  MachineView,
  ProjectView,
  TaskSummary,
  TaskTimelineResponse,
} from '../generated/protocol';
import { AuthedInlineImage } from '../components/AuthedInlineImage';
import { PromptAttachmentList } from '../components/MediaAttachments';
import { ApprovalNotice } from '../components/ApprovalNotice';
import { ElicitationCard } from '../components/ElicitationCard';
import { FolderChangesCard } from '../components/FolderChangesCard';
import { Md, MdLinkContext, MdLinkProvider } from '../components/Md';
import { CrossDirSessionCards, type CrossDirSessionItem } from '../components/PAViews';
import { StatusMark } from '../components/StatusMark';
import { scheduleAttemptRawCatchup, useAttemptRaw, useMdLinkRecommendedSshHost } from '../hooks/queries';
import { ADAPTER_LABELS } from '../lib/agentCaps';
import { api, errMsg } from '../lib/api';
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
  type SeenTaskMap,
  type SessionMark,
} from '../lib/format';
import { collectProjectMachineRoots } from '../lib/fileLinks';
import { resolveSessionFileContext } from '../lib/ide';
import { navigate, paths } from '../lib/router';
import { buildSegments, lastLiveStep, mergeTurnSegmentEvents, projectTurnMessages, selectTurnReply, type TargetReactionSummary } from '../lib/segments';
import {
  cleanWakeupPrompt,
  indexChildReceiptBodies,
  isBusOrSystemWakeup,
  isDelegatedInitialAttempt,
  isNonHumanWakeupAttempt,
  parseBusWakePrompt,
  resolveChildReceiptBody,
  wakeupReasonLabel,
} from '../lib/wakeup';
import { useResting, toast, useWorkbenchStore } from '../store/useWorkbenchStore';
import { Segments } from './Segments';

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

function nativeMemberMark(m: BoardMemberCursor): SessionMark {
  switch (m.state) {
    case 'working':
      return 'running';
    case 'waiting':
      return 'needs-you';
    case 'killed':
      return 'failed';
    default:
      return null;
  }
}

function extractOneLineGist(md: string): string {
  const line = md
    .split('\n')
    .map((l) => l.replace(/^[#>*\-\d.\s]+/, '').replace(/[`*_~]/g, '').trim())
    .find((l) => l.length > 0);
  return line ?? '';
}

function stripChildReceiptLinesFromMixedWakeup(raw: string): string {
  if (!raw) return '';
  const lines = raw.split('\n');
  const kept: string[] = [];
  let inBarrierBlock = false;
  for (const line of lines) {
    if (/^- \[(子会话回执|并行子会话批次回执)/.test(line)) {
      inBarrierBlock = line.startsWith('- [并行子会话批次回执');
      continue;
    }
    if (inBarrierBlock && /^  · /.test(line)) {
      continue;
    }
    inBarrierBlock = false;
    kept.push(line);
  }
  const joined = kept.join('\n').replace(/\n{3,}/g, '\n\n').trim();
  return joined || raw;
}

function stripSystemWakeupBoilerplate(raw?: string): string {
  const trimmed = (raw ?? '').trim();
  if (!trimmed) return '';
  // Remove leading system wakeup metadata headers (e.g. "[Orbit 子会话回传] ...") if present.
  const lines = trimmed.split('\n');
  let start = 0;
  while (start < lines.length) {
    const l = lines[start].trim();
    if (!l || /^\[Orbit[^\]]*\]/i.test(l) || /^(子会话|任务|状态|Delivery|TaskID|ChildTaskID)[:：]/i.test(l)) {
      start++;
      continue;
    }
    break;
  }
  const body = lines.slice(start).join('\n').trim();
  return body || trimmed;
}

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
      default:
        return { text: triggerLabel(attempt.triggerKind), placeholder: true, detail: [] };
    }
  }, [attempt, tl, cache]);
}

function RetryNotice({ attempt, taskId, needsVerify }: { attempt: AttemptView; taskId: string; needsVerify: boolean }) {
  const qc = useQueryClient();
  const resting = useResting();
  const retry = useMutation({
    mutationFn: () =>
      api.retryTask(taskId, {
        verifiedSite: needsVerify ? true : undefined,
        verifiedAttemptId: needsVerify ? attempt.attemptId : undefined,
      }),
    onSuccess: (res) => {
      toast(res.dispatched === false ? 'Hub 已入账 · 等待送达 Runner…' : '已发起重试');
      void qc.invalidateQueries({ queryKey: ['task-timeline', taskId] });
      void qc.invalidateQueries({ queryKey: ['bootstrap'] });
    },
    onError: (e) => toast(errMsg(e), 'err'),
  });
  return (
    <div className={`it nt ${needsVerify ? '' : 'bad'}`}>
      <div className="nt-h">
        <span className="lbl" title={attempt.errorCode || undefined}>
          {needsVerify ? '上一轮中途断了' : attemptStateLabel(attempt.state)}
        </span>
      </div>
      <div className="nt-b">
        {needsVerify
          ? '工作区可能有没提交的改动，看一眼再继续。'
          : attempt.errorDetail || '这一轮没能完成。'}
      </div>
      <div className="nt-a">
        <button type="button" className="btn pri" disabled={resting || retry.isPending} onClick={() => retry.mutate()}>
          重试
        </button>
      </div>
    </div>
  );
}

function WakeupReasonIcon({ reason }: { reason?: string }) {
  const r = (reason ?? '').trim().toLowerCase();
  if (r.includes('timer') || r.includes('schedule') || r.includes('cron')) {
    return <Clock size={12.5} strokeWidth={1.7} />;
  }
  if (r.includes('wake_gate') || r.includes('gate') || r.includes('barrier')) {
    return <ShieldCheck size={12.5} strokeWidth={1.7} />;
  }
  if (r.includes('feed') || r.includes('rss') || r.includes('sub') || r.includes('topic')) {
    return <Rss size={12.5} strokeWidth={1.7} />;
  }
  if (r.includes('direct_message') || r.includes('message') || r.includes('mail') || r.includes('reply') || r.includes('mention')) {
    return <Mail size={12.5} strokeWidth={1.7} />;
  }
  return <Bell size={12.5} strokeWidth={1.7} />;
}

/**
 * Low-stimulus collapsible single-line wakeup rail (1.5px left rail `<details>`) for all
 * bus/system wakeups across both Hebi8 and regular sessions, keeping `.u` strictly human-only.
 */
export function WakeupRail({
  reason,
  rawText,
  time,
}: {
  reason?: string;
  rawText: string;
  time?: string;
}) {
  const parsed = parseBusWakePrompt(rawText);
  const effectiveReason = reason?.trim() || parsed.reason;
  const label = wakeupReasonLabel(effectiveReason);
  const cleaned = cleanWakeupPrompt(rawText);
  return (
    <details className="it wakeup-rail" data-wakeup-reason={effectiveReason || 'event'}>
      <summary className="comm-row is-in is-resting wakeup-row">
        <span className="comm-dir-ico wakeup-ico" aria-hidden="true">
          <WakeupReasonIcon reason={effectiveReason} />
        </span>
        <span className="comm-ttl wakeup-lbl">{label}</span>
        {cleaned.summary && <span className="comm-meta">{cleaned.summary}</span>}
        <span className="comm-trail">
          {time && <span className="wakeup-time mono">{time}</span>}
          <span className="comm-chev" aria-hidden="true">
            <ChevronRight size={12} strokeWidth={1.7} />
          </span>
        </span>
      </summary>
      <div className="comm-in-body">
        <Md text={cleaned.bodyMd || rawText || label} />
      </div>
    </details>
  );
}

/**
 * Unified minimal inbound communication rail (`↵`, 1.5px muted accent left rail):
 * Default collapsed with 1-line summary; expands clean formatted Markdown via `<Md />` (never raw `<pre>`).
 * Drops verbose boilerplate labels ("来自子会话" / "同级会话通信" / "已回传摘要").
 */
export function InboundCommRail({
  title,
  bodyMd,
  previewText,
  time,
  isFailed = false,
  insertions = 0,
  deletions = 0,
  targetTaskId,
  openLinkLabel,
  onOpenTarget,
}: {
  title: string;
  bodyMd: string;
  previewText?: string;
  time?: string;
  isFailed?: boolean;
  insertions?: number;
  deletions?: number;
  targetTaskId?: string;
  openLinkLabel?: string;
  onOpenTarget?: (taskId: string) => void;
}) {
  const gist = extractOneLineGist(previewText?.trim() || bodyMd);
  const hasDiff = insertions > 0 || deletions > 0;

  return (
    <details className={`it comm-in ${isFailed ? 'is-failed' : ''}`}>
      <summary className="comm-row is-in">
        <span className="comm-dir-ico is-in" aria-hidden="true">
          <CornerDownLeft size={13} strokeWidth={1.75} />
        </span>
        <span className="comm-ttl" title={title}>
          {title}
        </span>
        <span className="comm-meta">{gist}</span>
        <span className="comm-trail">
          {hasDiff && (
            <span className="sub-ret-diff mono">
              {insertions > 0 && <span className="add">+{insertions}</span>}
              {deletions > 0 && <span className="del">−{deletions}</span>}
            </span>
          )}
          {isFailed && <StatusMark mark="failed" />}
          {time && <span className="wakeup-time mono">{time}</span>}
          <span className="comm-chev" aria-hidden="true">
            <ChevronRight size={12} strokeWidth={1.7} />
          </span>
        </span>
      </summary>
      <div className="comm-in-body">
        <Md text={bodyMd || '已完成'} />
        <div className="comm-in-foot">
          <span>{time || ''}</span>
          {targetTaskId && (
            <button
              type="button"
              className="sub-ret-link"
              onClick={() => {
                if (onOpenTarget) onOpenTarget(targetTaskId);
                else navigate(paths.session(targetTaskId));
              }}
            >
              <span>{openLinkLabel || '分屏查看'}</span>
              <ChevronRight size={11.5} strokeWidth={1.8} />
            </button>
          )}
        </div>
      </div>
    </details>
  );
}

/**
 * Unified minimal outbound communication rail (`↗`, 1.5px neutral gray left rail):
 * - Orbit child sessions & native subagent/swarm members (native members carry faint plain text "内置" at end of meta).
 * - Trailing single-slot StatusMark only.
 * - Naturally folds into a single quiet disclosure when every item in the batch is resting.
 */
function OutboundCommTrack({
  parentTaskId,
  parentProjectId,
  children,
  nativeMembers = [],
  machines,
  inboxByTask,
  seenTasks,
  activeChildId,
  activeNativeMember,
  onOpenChild,
  onOpenNativeMember,
}: {
  parentTaskId: string;
  parentProjectId: string;
  children: ChildTaskView[];
  nativeMembers?: BoardMemberCursor[];
  machines?: MachineView[];
  inboxByTask?: ReadonlyMap<string, InboxItemView[]>;
  seenTasks?: SeenTaskMap;
  activeChildId?: string;
  activeNativeMember?: string;
  onOpenChild?: (childTaskId: string) => void;
  onOpenNativeMember?: (member: BoardMemberCursor) => void;
}) {
  const totalCount = children.length + nativeMembers.length;
  if (totalCount === 0) return null;

  const allResting =
    children.every((c) => !childSessionMark(c, inboxByTask?.get(c.taskId), seenTasks)) &&
    nativeMembers.every((m) => !nativeMemberMark(m));

  const rows = (
    <div className="comm-track is-out">
      {children.map((c) => {
        const mark = childSessionMark(c, inboxByTask?.get(c.taskId), seenTasks);
        const mach = machines?.find((m) => m.machineId === c.machineId);
        const machName = mach ? mach.displayAlias?.trim() || cleanMachineName(mach) : c.machineId || '';
        const adpLabel = c.preferredAdapter ? ADAPTER_LABELS[c.preferredAdapter] ?? c.preferredAdapter : '';
        const isCrossProject = !!c.projectId && c.projectId !== parentProjectId && !!c.projectName;
        const metaParts = [
          isCrossProject ? c.projectName : '',
          machName,
          adpLabel,
          mark && c.currentStep?.trim() ? c.currentStep.trim() : '',
        ].filter(Boolean);
        const title = taskTitle(c);
        const isOpen = !!activeChildId && activeChildId === c.taskId;

        return (
          <button
            type="button"
            key={c.taskId}
            className={`comm-row is-out ${isOpen ? 'is-open' : ''} ${!mark ? 'is-resting' : ''}`}
            title={c.goal || title}
            onClick={() => {
              if (onOpenChild) onOpenChild(c.taskId);
              else navigate(paths.session(parentTaskId, undefined, c.taskId));
            }}
          >
            <span className="comm-dir-ico is-out" aria-hidden="true">
              <ArrowUpRight size={13} strokeWidth={1.75} />
            </span>
            <span className="comm-ttl">{title}</span>
            <span className="comm-meta">{metaParts.join(' · ')}</span>
            <span className="comm-trail">
              <StatusMark mark={mark} />
              <span className="comm-chev" aria-hidden="true">
                <ChevronRight size={12} strokeWidth={1.7} />
              </span>
            </span>
          </button>
        );
      })}

      {nativeMembers.map((m) => {
        const mark = nativeMemberMark(m);
        const mach = machines?.find((x) => x.machineId === m.machineId);
        const machName = mach ? mach.displayAlias?.trim() || cleanMachineName(mach) : m.machineId || '';
        const adpLabel = m.adapter ? ADAPTER_LABELS[m.adapter] ?? m.adapter : '';
        const metaParts = [machName, adpLabel, '内置'].filter(Boolean);
        const isOpen = !activeChildId && activeNativeMember === m.memberName;

        return (
          <button
            type="button"
            key={`native:${m.memberName}`}
            className={`comm-row is-out ${isOpen ? 'is-open' : ''} ${!mark ? 'is-resting' : ''}`}
            title={`@${m.memberName} · ${metaParts.join(' · ')}`}
            onClick={() => {
              if (onOpenNativeMember) onOpenNativeMember(m);
              else navigate(paths.session(parentTaskId, m.memberName));
            }}
          >
            <span className="comm-dir-ico is-out" aria-hidden="true">
              <ArrowUpRight size={13} strokeWidth={1.75} />
            </span>
            <span className="comm-ttl">@{m.memberName}</span>
            <span className="comm-meta">{metaParts.join(' · ')}</span>
            <span className="comm-trail">
              <StatusMark mark={mark} />
              <span className="comm-chev" aria-hidden="true">
                <ChevronRight size={12} strokeWidth={1.7} />
              </span>
            </span>
          </button>
        );
      })}
    </div>
  );

  if (allResting) {
    const previewTitles = [
      ...children.map((c) => taskTitle(c).slice(0, 14)),
      ...nativeMembers.map((m) => `@${m.memberName}`),
    ]
      .slice(0, 3)
      .join('、');

    return (
      <details className="it sub-quiet-details">
        <summary className="proc-summary">
          <ChevronRight size={12} strokeWidth={1.8} className="proc-chev" aria-hidden="true" />
          <span>
            {totalCount} 个子会话{previewTitles ? ` · ${previewTitles}` : ''}
          </span>
        </summary>
        {rows}
      </details>
    );
  }

  return <div className="it">{rows}</div>;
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
  reactions,
  onJumpToAnchor,
  jumpFallbackByEventId,
  inspectedAttemptId,
  onInspectRun,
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
  reactions?: ReadonlyMap<string, TargetReactionSummary>;
  onJumpToAnchor?: (targetRef: string, fromEventId: string) => void;
  jumpFallbackByEventId?: Readonly<Record<string, string>>;
  inspectedAttemptId?: string | null;
  onInspectRun?: (attemptId: string) => void;
}) {
  const qc = useQueryClient();
  const live = isAttemptLive(attempt.state);
  // Keep each historical answer visible while hydrating its raw ACP events; terminal turns stay cached across navigation.
  const raw = useAttemptRaw(attempt.attemptId, { enabled: rawEnabled, live, immutable: !live });
  const [savedProse] = useState(() => tl.events.filter((e) => e.attemptId === attempt.attemptId && e.kind === 'acp.message_batch'));
  const segs = useMemo(
    () => buildSegments(
      mergeTurnSegmentEvents(raw.data ?? savedProse, tl.events, attempt.attemptId, tl.attempts),
      tl.inTurnInputs?.filter((input) => input.attemptId === attempt.attemptId),
    ),
    [raw.data, savedProse, tl.events, tl.inTurnInputs, tl.attempts, attempt.attemptId],
  );
  const prompt = usePromptFor(attempt, tl);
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
  const step = live ? lastLiveStep(segs) : null;
  const hasActiveToolStep = !!step && (step.status === 'in_progress' || step.status === 'pending');

  const inlineImages = delivery ? deliveryInlineImages(delivery) : [];
  const artifacts = delivery ? deliveryReusableArtifacts(delivery, tl.annotations) : [];
  const hasCodeDiff = !!delivery && CODE_KINDS.has(delivery.kind) && delivery.manifest.filesChanged > 0;
  const isPureChildResultTurn = attempt.triggerKind === 'child_result';
  const isChildResult =
    isPureChildResultTurn ||
    !!attempt.childResult ||
    Boolean(attempt.childResults && attempt.childResults.length > 0);

  // Detect inbound delegated sibling/parent followup directly from AttemptView projection (with event fallback).
  const delegatedInbound = useMemo(() => {
    if (isPureChildResultTurn) return null;
    let fromId = attempt.delegatedFromTaskId ?? '';
    let relation = attempt.delegatedRelation ?? '';
    if (!fromId) {
      const matchEv = tl.events.find((e) => {
        if (e.kind === 'attempt.started' && e.attemptId === attempt.attemptId) {
          return typeof e.payload?.delegatedFromTaskId === 'string' && e.payload.delegatedFromTaskId.length > 0;
        }
        if (e.kind === 'queue.updated' && e.payload?.dispatchedAttemptId === attempt.attemptId) {
          return typeof e.payload?.delegatedFromTaskId === 'string' && e.payload.delegatedFromTaskId.length > 0;
        }
        return false;
      });
      fromId = typeof matchEv?.payload?.delegatedFromTaskId === 'string' ? matchEv.payload.delegatedFromTaskId : '';
      relation = typeof matchEv?.payload?.delegatedRelation === 'string' ? matchEv.payload.delegatedRelation : '';
    }
    if (!fromId) return null;
    const sibMatch = (siblingChildren ?? tl.siblingChildren ?? []).find((s) => s.taskId === fromId);
    const parentMatch = tl.parentSummary?.taskId === fromId ? tl.parentSummary : undefined;
    const taskMatch = allTasks?.find((t) => t.taskId === fromId);
    const senderTitle =
      (sibMatch && taskTitle(sibMatch)) ||
      parentMatch?.title ||
      (taskMatch && taskTitle(taskMatch)) ||
      fromId;
    return { fromId, relation, senderTitle };
  }, [
    isPureChildResultTurn,
    attempt.delegatedFromTaskId,
    attempt.delegatedRelation,
    tl.events,
    tl.siblingChildren,
    tl.parentSummary,
    attempt.attemptId,
    siblingChildren,
    allTasks,
  ]);

  const isPA = tl.task.projectId === PA_PROJECT_ID;
  const replyEventId = tl.replyEventIds?.[attempt.attemptId];
  const isTopLevel = !tl.task.parentTaskId;
  const attemptChildResults = useMemo(() => {
    if (attempt.childResults && attempt.childResults.length > 0) return attempt.childResults;
    if (attempt.childResult) return [attempt.childResult];
    return [];
  }, [attempt.childResults, attempt.childResult]);
  const turnChildResults = isPA ? [] : attemptChildResults;
  const hasChildResults = turnChildResults.length > 0;
  const showNonReceiptPrompt = isPA || !isPureChildResultTurn;
  const effectivePromptText =
    !isPA && hasChildResults && !isPureChildResultTurn
      ? stripChildReceiptLinesFromMixedWakeup(prompt.text)
      : prompt.text;
  const isBusWakeup = isBusOrSystemWakeup(attempt, effectivePromptText);
  const isNonHumanWakeup = isNonHumanWakeupAttempt(attempt, effectivePromptText);
  const isDelegatedInitial = isDelegatedInitialAttempt(attempt, effectivePromptText);
  const turnReply = useMemo(() => selectTurnReply(segs, live, replyEventId), [segs, live, replyEventId]);
  const projectedSegs = useMemo(
    () =>
      projectTurnMessages(segs, turnReply, live, {
        isPA,
        isNonHumanWakeup,
        isSubscribedWakeup: attempt.turnPresenceMode === 'subscribed_wakeup',
      }),
    [segs, turnReply, live, isPA, isNonHumanWakeup, attempt.turnPresenceMode],
  );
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

    // Extract cross-directory top-level sessions explicitly linked (`#/t/<taskId>`) in visible bus_say replies (body or detail).
    const proseLines = projectedSegs
      .filter((s): s is Extract<typeof s, { kind: 'busReply' }> => s.kind === 'busReply' && !s.late)
      .flatMap((s) => [s.text, s.detail ?? ''].filter(Boolean).flatMap((part) => part.split('\n')));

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
  const isPAChildResult = isPA && isChildResult;
  const hasHiddenChildResultInfo =
    isPAChildResult && (attemptChildResults.length > 0 || Boolean((attempt.promptText ?? '').trim()));
  const canInspectRun =
    isPA && !compact && Boolean(onInspectRun) && (hasProcessWork || dispatchedChildren.length > 0 || hasHiddenChildResultInfo);
  const isInspecting = canInspectRun && inspectedAttemptId === attempt.attemptId;
  const runInspectorTrigger = canInspectRun ? (
    <button
      type="button"
      className={`pa-run-btn${isInspecting ? ' is-active' : ''}`}
      aria-label="查看运行"
      aria-pressed={isInspecting}
      onClick={() => onInspectRun?.(attempt.attemptId)}
    >
      查看运行
    </button>
  ) : null;
  const showPATypingBubble =
    isPA && live && attempt.state !== 'waiting_approval' && attempt.state !== 'waiting_resource';
  const showSegmentsContent = !((!rawEnabled || raw.isLoading) && !raw.data && !savedProse.length && !raw.isError);
  const attachRunTriggerToSegments = Boolean(runInspectorTrigger && showSegmentsContent && hasVisibleBubble);

  const turnContent = (
    <div
      className="turn"
      id={`turn-${attempt.attemptId}`}
      data-turn={index}
      data-attempt-id={attempt.attemptId}
      data-turn-anchor={attempt.attemptId}
    >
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
        hasVisibleBusSay || live ? null : (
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
      ) : (
        <div className="it u" data-voice-origin={attempt.voiceMode ? 'true' : undefined}>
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
          {(effectivePromptText || !(attempt.attachments && attempt.attachments.length > 0)) && (
            <div className={`ub ${prompt.placeholder ? 'phd' : ''}`}>
              {attempt.voiceMode && (
                <span className="voice-origin-ico" title="语音输入" aria-label="语音输入">
                  <AudioLines size={12.5} strokeWidth={1.85} aria-hidden="true" />
                </span>
              )}
              {effectivePromptText}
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
          <div className="umeta hover-meta">{hhmm(attempt.startedAt)}</div>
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

      {!showSegmentsContent ? (
        isPA ? null : (
          <div className="it running">
            <span className="spin" /> 载入过程…
          </div>
        )
      ) : (
        <>
          <Segments
            segs={segs}
            live={live}
            isPA={isPA}
            voiceMode={attempt.voiceMode}
            isNonHumanWakeup={isNonHumanWakeup}
            isSubscribedWakeup={attempt.turnPresenceMode === 'subscribed_wakeup'}
            attemptFinishedAt={attempt.finishedAt}
            replyEventId={replyEventId}
            compact={compact}
            taskId={tl.task.taskId}
            reactions={reactions}
            displayOnly={displayOnly || !!tl.task.archivedAt}
            onJumpToAnchor={onJumpToAnchor}
            jumpFallbackByEventId={jumpFallbackByEventId}
            turnTokenMeta={live || attempt.state === 'succeeded' ? turnTokenMeta : null}
            runInspectorTrigger={attachRunTriggerToSegments ? runInspectorTrigger : undefined}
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

      {showPATypingBubble ? (
        <div className="it say-msg is-typing" role="status" aria-label="正在输入">
          <div className="say-msg-body say-typing-body">
            <span className="say-typing-dots" aria-hidden="true">
              <span />
              <span />
              <span />
            </span>
          </div>
          {runInspectorTrigger && !attachRunTriggerToSegments && (
            <div className="say-msg-foot">{runInspectorTrigger}</div>
          )}
        </div>
      ) : (
        runInspectorTrigger && !attachRunTriggerToSegments && (
          <div className="it pa-run-meta">{runInspectorTrigger}</div>
        )
      )}

      {!isPA && live && attempt.state !== 'waiting_approval' && attempt.state !== 'waiting_resource' && !hasActiveToolStep && segs.at(-1)?.kind !== 'work' && (
        <div className="it running">
          <span className="spin" />
          <span className="shim ell">
            {isAttemptQueuedUndispatched(attempt) ? STAGE2_LABELS.queuedUndispatched : attemptStateLabel(attempt.state)}
          </span>
        </div>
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

      {!displayOnly && isLast && taskIdle && (attempt.state === 'needs_verification' || attempt.state === 'failed' || attempt.state === 'expired') && (
        <RetryNotice attempt={attempt} taskId={tl.task.taskId} needsVerify={attempt.state === 'needs_verification'} />
      )}

      {!live && attempt.state !== 'succeeded' && (() => {
        const doneTokenText = turnTokenMeta
          ? turnTokenMeta.isAnomaly
            ? turnTokenMeta.text
            : turnTokenMeta.usageText
          : null;
        return (
          <div
            className="it done-line"
            style={doneTokenText ? { flexWrap: 'wrap', whiteSpace: 'normal' } : undefined}
          >
            {attemptStateLabel(attempt.state)}
            {attempt.finishedAt ? ` · ${hhmm(attempt.finishedAt)}` : ''}
            {turnTokenMeta && doneTokenText && (
              <span
                className={`mono${turnTokenMeta.isAnomaly ? ' done-token-anomaly' : ''}`}
                data-token-usage=""
                title={turnTokenMeta.title}
              >
                {' · '}
                {doneTokenText}
              </span>
            )}
          </div>
        );
      })()}
    </div>
  );

  const turnProjectRoots = useMemo(
    () => collectProjectMachineRoots(turnProject, turnMachineId),
    [turnProject, turnMachineId],
  );
  const turnWorkspaceRoot = turnWorktreePath || turnProjectRoots[0] || (turnMachineDiffers ? undefined : parentLinkCtx.workspaceRoot);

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

export function ChildReceiptCommRail({
  cr,
  bodyMd,
  previewText,
  time,
  deliveries,
  childrenPool,
  fallbackMachineId,
  fallbackWorktreePath,
  fallbackSshHost,
  machines,
  onOpenChild,
}: {
  cr?: ChildResultMeta | null;
  bodyMd: string;
  previewText?: string;
  time?: string;
  deliveries?: ReadonlyArray<DeliveryView>;
  childrenPool?: ReadonlyArray<Pick<ChildTaskView, 'taskId' | 'machineId'>>;
  fallbackMachineId?: string | null;
  fallbackWorktreePath?: string | null;
  fallbackSshHost?: string | null;
  machines?: MachineView[];
  onOpenChild?: (taskId: string) => void;
}) {
  const normFallbackMachine = fallbackMachineId || undefined;
  const normFallbackWorktree = fallbackWorktreePath || undefined;
  const normFallbackSsh = fallbackSshHost || undefined;
  const resolvedCtx = useMemo(() => {
    const childTaskId = cr?.childTaskId;
    const childDeliveryId = cr?.deliveryId;
    const childDelivery =
      childDeliveryId && childTaskId && deliveries
        ? deliveries.find((d) => d.deliveryId === childDeliveryId && d.taskId === childTaskId)
        : undefined;
    const matchedChild = childTaskId && childrenPool ? childrenPool.find((c) => c.taskId === childTaskId) : undefined;
    const metaMachineId = cr?.childMachineId?.trim() || undefined;
    const machineId = metaMachineId || childDelivery?.sourceMachineId || matchedChild?.machineId || normFallbackMachine;
    const rawMetaWorktree = cr?.childWorktreePath?.trim() ?? '';
    const rawDeliveryWorktree = childDelivery?.manifest?.worktreePath?.trim() ?? '';
    const rawChildWorktree = rawMetaWorktree || rawDeliveryWorktree;
    const explicitWorktree =
      rawChildWorktree.startsWith('/') || rawChildWorktree.startsWith('~/') ? rawChildWorktree : undefined;
    const worktreePath =
      explicitWorktree ?? (machineId === normFallbackMachine && !childTaskId ? normFallbackWorktree : undefined);
    return { machineId, worktreePath };
  }, [
    cr?.childTaskId,
    cr?.deliveryId,
    cr?.childMachineId,
    cr?.childWorktreePath,
    deliveries,
    childrenPool,
    normFallbackMachine,
    normFallbackWorktree,
  ]);

  const parentLinkCtx = useContext(MdLinkContext);
  const machineDiffers = !!resolvedCtx.machineId && resolvedCtx.machineId !== normFallbackMachine;
  const recommendedSsh = useMdLinkRecommendedSshHost(
    resolvedCtx.machineId,
    machines,
    machineDiffers,
    parentLinkCtx.hubCurrentMachineId,
  );

  return (
    <MdLinkProvider
      taskId={cr?.childTaskId || undefined}
      attemptId={cr?.childAttemptId || undefined}
      machineId={resolvedCtx.machineId}
      worktreePath={resolvedCtx.worktreePath}
      workspaceRoot={resolvedCtx.worktreePath}
      recommendedSshHost={machineDiffers ? recommendedSsh : normFallbackSsh}
    >
      <InboundCommRail
        title={cr?.childTitle || cr?.childTaskId || '子会话'}
        bodyMd={bodyMd}
        previewText={previewText}
        time={time}
        isFailed={
          cr?.childState === 'failed' ||
          cr?.childState === 'expired' ||
          cr?.childState === 'cancelled'
        }
        insertions={cr?.insertions ?? 0}
        deletions={cr?.deletions ?? 0}
        targetTaskId={cr?.childTaskId}
        openLinkLabel={onOpenChild ? '分屏查看' : '打开会话'}
        onOpenTarget={onOpenChild}
      />
    </MdLinkProvider>
  );
}
