import { useContext, useMemo } from 'react';
import {
  ArrowUpRight,
  Bell,
  ChevronRight,
  Clock,
  CornerDownLeft,
  Mail,
  Rss,
  ShieldCheck,
} from 'lucide-react';
import type {
  BoardMemberCursor,
  ChildResultMeta,
  ChildTaskView,
  DeliveryView,
  InboxItemView,
  MachineView,
} from '../generated/protocol';
import { Md, MdLinkContext, MdLinkProvider } from '../components/Md';
import { StatusMark } from '../components/StatusMark';
import { useMdLinkRecommendedSshHost } from '../hooks/queries';
import { ADAPTER_LABELS } from '../lib/agentCaps';
import {
  childSessionMark,
  cleanMachineName,
  taskTitle,
  type SeenTaskMap,
  type SessionMark,
} from '../lib/format';
import { navigate, paths } from '../lib/router';
import { cleanWakeupPrompt, parseBusWakePrompt, wakeupReasonLabel } from '../lib/wakeup';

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

export function extractOneLineGist(md: string): string {
  const line = md
    .split('\n')
    .map((l) => l.replace(/^[#>*\-\d.\s]+/, '').replace(/[`*_~]/g, '').trim())
    .find((l) => l.length > 0);
  return line ?? '';
}

export function stripChildReceiptLinesFromMixedWakeup(raw: string): string {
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

export function stripSystemWakeupBoilerplate(raw?: string): string {
  const trimmed = (raw ?? '').trim();
  if (!trimmed) return '';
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
 * Default collapsed with 1-line summary; expands clean formatted Markdown via `<Md />`.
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
  msgId,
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
  msgId?: string;
  openLinkLabel?: string;
  onOpenTarget?: (taskId: string) => void;
}) {
  const gist = extractOneLineGist(previewText?.trim() || bodyMd);
  const hasDiff = insertions > 0 || deletions > 0;

  return (
    <details className={`it comm-in ${isFailed ? 'is-failed' : ''}`} data-msg-id={msgId || undefined}>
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
 * Unified minimal outbound communication rail (`↗`, 1.5px neutral gray left rail).
 */
export function OutboundCommTrack({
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
        msgId={cr?.msgId?.trim() || undefined}
        openLinkLabel={onOpenChild ? '分屏查看' : '打开会话'}
        onOpenTarget={onOpenChild}
      />
    </MdLinkProvider>
  );
}
