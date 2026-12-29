import { useEffect, useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Brain, Check, Clock, FileText, Link2, MessageSquare, Plug, Plus, Rss, ShieldCheck, X } from 'lucide-react';
import type {
  BoardMemberCursor,
  BootstrapResponse,
  ChildTaskView,
  InboxItemView,
  ProjectView,
  TaskSourceKind,
  TaskTimelineResponse,
} from '../generated/protocol';
import { ContextSection } from '../components/ContextSection';
import { GoalTrailPanel } from '../components/GoalTrailPanel';
import { ArtIcon, DiffIcon } from '../components/Icons';
import { StatusMark } from '../components/StatusMark';
import { SourceCopy, TaskSourceForm } from '../components/TaskSources';
import { type WritableSourceKind } from '../lib/taskSources';
import {
  refreshBus,
  updateTaskMCPsSerialized,
  useBusBackplane,
  useTaskMCPsPending,
  useWorkReadOnly,
} from '../hooks/queries';
import { ChildSessionRow } from './ChildSessionRow';
import { ChildTaskForm } from './ChildTaskForm';
import { api, errMsg } from '../lib/api';
import { collectSessionArtifacts } from '../lib/artifacts';
import { formatScheduleRuleSummary, getTaskWakeBindings } from '../lib/bus';
import { parseMCPNamesCSV } from '../lib/mcp';
import {
  PA_PROJECT_ID,
  SCRATCH_PROJECT_ID,
  artifactShortLabel,
  childSessionMark,
  cleanMachineName,
  hhmm,
  isChildStateLive,
  memberStateLabel,
  type SessionMark,
} from '../lib/format';
import { navigate, paths } from '../lib/router';
import { workspaceKey } from '../preview/mode';
import { useResting, toast, useWorkbenchStore } from '../store/useWorkbenchStore';

const CODE_KINDS = new Set(['code_diff', 'mixed', 'workspace_snapshot']);
const COLLAPSED_STORAGE_KEY = workspaceKey('orbit.rightCardCollapsed');
const MAX_DEFAULT_SETTLED_SUBS = 3;

function readCollapsedMap(): Record<string, boolean> {
  try {
    const raw = localStorage.getItem(COLLAPSED_STORAGE_KEY);
    return raw ? (JSON.parse(raw) as Record<string, boolean>) : {};
  } catch {
    return {};
  }
}

function writeCollapsedMap(next: Record<string, boolean>) {
  try {
    localStorage.setItem(COLLAPSED_STORAGE_KEY, JSON.stringify(next));
  } catch {
    // ignore storage errors
  }
}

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

function SourceIcon({ kind }: { kind: TaskSourceKind }) {
  if (kind === 'link' || kind === 'h8c') return <Link2 size={12.5} strokeWidth={1.6} className="faint" />;
  if (kind === 'nmem' || kind === 'h8s') return <Brain size={12.5} strokeWidth={1.6} className="faint" />;
  return <FileText size={12.5} strokeWidth={1.6} className="faint" />;
}

/**
 * Compact, collapsible right context panel (Orbit v4):
 * - Top section: Code Changes (`+N −M` / `Checkpoint` opening Source Review)
 * - Artifacts, Child Sessions (top-level only, max depth = 1), Workspace & Sources
 * - Every section header clicks cleanly to collapse/expand with `⌄ / ›`.
 */
export function RightCard({
  tl,
  displayOnly = false,
  project,
  boot,
  childrenList,
  inboxByTask,
  onOpenChild,
  onSelectMember,
}: {
  tl: TaskTimelineResponse;
  displayOnly?: boolean;
  project?: ProjectView;
  boot: BootstrapResponse;
  childrenList?: ChildTaskView[];
  inboxByTask?: ReadonlyMap<string, InboxItemView[]>;
  onOpenChild?: (childTaskId: string) => void;
  onSelectMember?: (member: BoardMemberCursor) => void;
}) {
  const qc = useQueryClient();
  const openReview = useWorkbenchStore((s) => s.openReview);
  const seenTasks = useWorkbenchStore((s) => s.seenTasks);
  const [collapsedMap, setCollapsedMap] = useState<Record<string, boolean>>(readCollapsedMap);
  const { machines } = boot;
  const readOnly = useResting() || displayOnly;
  const childLocked = useWorkReadOnly(displayOnly);
  const [creating, setCreating] = useState(false);
  const [showAllSubs, setShowAllSubs] = useState(false);
  const [adding, setAdding] = useState(false);
  const [armCancelSchedId, setArmCancelSchedId] = useState<string | null>(null);
  const [armUnsubTopicId, setArmUnsubTopicId] = useState<string | null>(null);
  const [armCancelGateId, setArmCancelGateId] = useState<string | null>(null);
  const [kind, setKind] = useState<WritableSourceKind>('link');
  const [label, setLabel] = useState('');
  const [uri, setUri] = useState('');
  const taskId = tl.task.taskId;
  const isChildSession = !!tl.task.parentTaskId;
  const isScratch = tl.task.projectId === SCRATCH_PROJECT_ID;
  const isPA = tl.task.projectId === PA_PROJECT_ID;

  useEffect(() => {
    setShowAllSubs(false);
    setArmCancelSchedId(null);
    setArmUnsubTopicId(null);
    setArmCancelGateId(null);
  }, [taskId]);

  const toggleSec = (key: string) => {
    setCollapsedMap((prev) => {
      const next = { ...prev, [key]: !prev[key] };
      writeCollapsedMap(next);
      return next;
    });
  };

  const formalDeliveries = tl.deliveries.filter((d) => !d.lateArrival);
  const formalCodeAll = formalDeliveries.filter((d) => CODE_KINDS.has(d.kind));
  const latestCode =
    formalCodeAll.find((d) => d.deliveryId === tl.task.latestDeliveryId) ??
    formalCodeAll[formalCodeAll.length - 1];

  const cr = tl.codeReview ?? undefined;
  const codeSummary =
    cr ??
    (latestCode
      ? {
          available: true,
          hasPriorCheckpoint: false,
          isCheckpointed: false,
          canUndoCheckpoint: false,
          stepFilesChanged: latestCode.manifest.filesChanged,
          stepInsertions: latestCode.manifest.insertions,
          stepDeletions: latestCode.manifest.deletions,
          totalFilesChanged: latestCode.manifest.filesChanged,
          totalInsertions: latestCode.manifest.insertions,
          totalDeletions: latestCode.manifest.deletions,
        }
      : undefined);
  const openDiffComments = tl.annotations.filter((a) => a.status === 'open' && a.source !== 'ryugi').length;

  const sessionArtifacts = collectSessionArtifacts(tl);
  const allMembers = tl.boardMembers ?? [];
  const nativeMembers = allMembers.filter((m) => !m.workerTaskId);
  const effectiveChildren = isChildSession || isPA ? [] : (childrenList ?? tl.children ?? []);
  const totalSubs = effectiveChildren.length + nativeMembers.length;
  const canCreate = !isChildSession && !isPA && !tl.task.archivedAt;
  const showSubsSection = canCreate || (!isChildSession && !isPA && (totalSubs > 0 || tl.task.workerCount > 0));
  const projection = useBusBackplane(boot, true, creating);
  const openHopAlertTaskIds = new Set(
    (projection.data?.recentAlerts ?? [])
      .filter((a) => a.open && a.reason === 'hop_ttl_circuit_breaker')
      .map((a) => a.taskId),
  );
  const childEntries = effectiveChildren.map((child) => {
    const mark = childSessionMark(child, inboxByTask?.get(child.taskId), seenTasks);
    const pinnedVisible =
      isChildStateLive(child.state) ||
      Boolean(child.activeAttemptId) ||
      mark !== null ||
      openHopAlertTaskIds.has(child.taskId);
    return { child, mark, pinnedVisible };
  });
  const byRecencyDesc = (
    a: { child: ChildTaskView },
    b: { child: ChildTaskView },
  ) => (b.child.updatedAt - a.child.updatedAt) || (b.child.createdAt - a.child.createdAt);
  const pinnedChildren = childEntries.filter((e) => e.pinnedVisible).sort(byRecencyDesc);
  const settledChildren = childEntries.filter((e) => !e.pinnedVisible).sort(byRecencyDesc);
  const visibleChildren = [
    ...pinnedChildren,
    ...(showAllSubs ? settledChildren : settledChildren.slice(0, MAX_DEFAULT_SETTLED_SUBS)),
  ];
  const hiddenSettledCount = Math.max(0, settledChildren.length - MAX_DEFAULT_SETTLED_SUBS);
  const wakeBindings = getTaskWakeBindings(projection.data, taskId);
  const totalWakeups =
    wakeBindings.schedules.length + wakeBindings.subscriptions.length + wakeBindings.wakeGates.length;
  const cancelScheduleMut = useMutation({
    mutationFn: ({ scheduleId, ownerMailboxId }: { scheduleId: string; ownerMailboxId?: string }) =>
      api.cancelBusSchedule(scheduleId, ownerMailboxId),
    onSuccess: ({ schedule }) => {
      setArmCancelSchedId(null);
      toast(schedule.state === 'cancelled' ? '定时已取消' : '定时已完成');
      void refreshBus(qc, boot, { force: true });
    },
    onError: (e) => toast(errMsg(e), 'err'),
  });
  const unsubTopicMut = useMutation({
    mutationFn: ({ mailboxId, topicId }: { mailboxId: string; topicId: string }) =>
      api.unsubscribeBusTopic({ mailbox_id: mailboxId, topic_id: topicId }),
    onSuccess: () => {
      setArmUnsubTopicId(null);
      toast('已取消订阅');
      void refreshBus(qc, boot, { force: true });
    },
    onError: (e) => toast(errMsg(e), 'err'),
  });
  const cancelGateMut = useMutation({
    mutationFn: (gateId: string) => api.deleteBusGate(gateId),
    onSuccess: (gate) => {
      setArmCancelGateId(null);
      toast(gate.state === 'triggered' ? '门闩已触发，无法取消' : '门闩已取消');
      void refreshBus(qc, boot, { force: true });
    },
    onError: (e) => toast(errMsg(e), 'err'),
  });

  const lastAttempt = tl.attempts[tl.attempts.length - 1];
  const matchedPart = lastAttempt?.partId ? project?.parts?.find((p) => p.partId === lastAttempt.partId) : project?.parts?.[0];
  const matchedLoc = lastAttempt?.locationId
    ? matchedPart?.locations?.find((l) => l.locationId === lastAttempt.locationId)
    : matchedPart?.locations?.find((l) => l.isDefault) ?? matchedPart?.locations?.[0];
  const anchorRepo = project
    ? project.anchors[tl.task.requiredCapability || project.defaultCapability]?.repoPath
    : '';
  const workspacePath =
    lastAttempt?.worktreePath ||
    latestCode?.manifest?.worktreePath ||
    matchedLoc?.absPath ||
    anchorRepo ||
    (isScratch ? '自由对话' : isPA ? 'Hebi8' : '');

  const hostMachineId = latestCode?.sourceMachineId || lastAttempt?.machineId || matchedLoc?.machineId || '';
  const hostMachine = hostMachineId ? machines.find((m) => m.machineId === hostMachineId) : undefined;
  const hostLabel = hostMachine ? hostMachine.displayAlias?.trim() || cleanMachineName(hostMachine) : hostMachineId;

  const addSrc = useMutation({
    mutationFn: () => api.addSource(taskId, { kind, label: label.trim() || uri.trim(), uriOrRef: uri.trim() }),
    onSuccess: () => {
      setAdding(false);
      setLabel('');
      setUri('');
      void qc.invalidateQueries({ queryKey: ['task-timeline', taskId] });
    },
    onError: (e) => toast(errMsg(e), 'err'),
  });
  const delSrc = useMutation({
    mutationFn: (sourceId: string) => api.deleteSource(taskId, sourceId),
    onSuccess: () => void qc.invalidateQueries({ queryKey: ['task-timeline', taskId] }),
    onError: (e) => toast(errMsg(e), 'err'),
  });
  const activeMcps = parseMCPNamesCSV(tl.runtimeConfig?.mcps);
  const mcpUpdating = useTaskMCPsPending(taskId);

  return (
    <aside className="fcard" aria-label={isChildSession ? '子会话上下文浮卡' : '会话上下文'}>
      {!isChildSession && !isPA && (
        <GoalTrailPanel
          key={`goals:${taskId}`}
          taskId={taskId}
          displayOnly={displayOnly || !!tl.task.archivedAt}
        />
      )}

      {codeSummary?.available && (
        <ContextSection
          secKey="diff"
          title="代码变动"
          collapsed={!!collapsedMap.diff}
          onToggle={toggleSec}
        >
          {isChildSession ? (
            <button
              type="button"
              className={`frow ${codeSummary.isCheckpointed ? 'is-clean' : ''}`}
              data-diff-scope="total"
              onClick={() => openReview('code', taskId, undefined, undefined, 'total')}
              title={codeSummary.isCheckpointed ? '已标记 Checkpoint · 点击打开 Source Review' : '打开子会话代码变动 Source Review'}
            >
              {codeSummary.isCheckpointed ? (
                <Check size={12.5} strokeWidth={2} className="ok-t" />
              ) : (
                <DiffIcon size={12.5} />
              )}
              <span className="ell grow">
                {codeSummary.isCheckpointed
                  ? '已标记 Checkpoint'
                  : codeSummary.totalFilesChanged > 0
                    ? `${codeSummary.totalFilesChanged} 个文件`
                    : 'Source Review'}
              </span>
              {openDiffComments > 0 && (
                <span className="comment-count-badge" title={`${openDiffComments} 条待发批注`}>
                  <MessageSquare size={10} strokeWidth={1.8} />
                  {openDiffComments}
                </span>
              )}
              <span className="fx mono">
                <span className="add">+{codeSummary.totalInsertions}</span>{' '}
                <span className="del">−{codeSummary.totalDeletions}</span>
              </span>
            </button>
          ) : (
            <>
              <button
                type="button"
                className={`frow ${codeSummary.isCheckpointed ? 'is-clean' : ''}`}
                data-diff-scope="step"
                onClick={() => openReview('code', taskId, undefined, undefined, 'step')}
                title={codeSummary.isCheckpointed ? '已标记 Checkpoint · 点击打开 Source Review' : '打开本步代码变动 Source Review'}
              >
                {codeSummary.isCheckpointed ? (
                  <Check size={12.5} strokeWidth={2} className="ok-t" />
                ) : (
                  <DiffIcon size={12.5} />
                )}
                <span className="ell grow">
                  {codeSummary.isCheckpointed
                    ? '已标记 Checkpoint'
                    : `${codeSummary.hasPriorCheckpoint ? '本步 · ' : ''}${codeSummary.stepFilesChanged} 个文件`}
                </span>
                {openDiffComments > 0 && (
                  <span className="comment-count-badge" title={`${openDiffComments} 条待发批注`}>
                    <MessageSquare size={10} strokeWidth={1.8} />
                    {openDiffComments}
                  </span>
                )}
                <span className="fx mono">
                  <span className="add">+{codeSummary.stepInsertions}</span>{' '}
                  <span className="del">−{codeSummary.stepDeletions}</span>
                </span>
              </button>
              {codeSummary.hasPriorCheckpoint && (
                <button
                  type="button"
                  className="frow"
                  data-diff-scope="total"
                  onClick={() => openReview('code', taskId, undefined, undefined, 'total')}
                  title="打开全部累计改动 Source Review"
                >
                  <DiffIcon size={12.5} />
                  <span className="ell grow">累计 · {codeSummary.totalFilesChanged} 个文件</span>
                  <span className="fx mono">
                    <span className="add">+{codeSummary.totalInsertions}</span>{' '}
                    <span className="del">−{codeSummary.totalDeletions}</span>
                  </span>
                </button>
              )}
            </>
          )}
        </ContextSection>
      )}

      {sessionArtifacts.length > 0 && (
        <ContextSection
          secKey="artifacts"
          title="Artifacts"
          count={sessionArtifacts.length}
          collapsed={!!collapsedMap.artifacts}
          onToggle={toggleSec}
        >
          {sessionArtifacts.map((art) => (
            <button
              type="button"
              key={art.artifactId}
              className="frow"
              onClick={() => openReview('art', taskId, art.deliveryId, art.artifactId)}
              title={art.locator}
            >
              <ArtIcon size={12.5} />
              <span className="ell grow">{art.title}</span>
              <span className="dlv-kind-tag">{artifactShortLabel(art.kind)}</span>
            </button>
          ))}
        </ContextSection>
      )}

      {showSubsSection && (
        <ContextSection
          secKey="subs"
          title="协作子会话"
          count={totalSubs || undefined}
          collapsed={!!collapsedMap.subs}
          onToggle={toggleSec}
          action={canCreate && <button type="button" className="child-create" aria-label="新建协作子会话"
            aria-expanded={creating && !collapsedMap.subs} disabled={childLocked}
            onClick={() => {
              if (collapsedMap.subs) toggleSec('subs');
              setCreating(!creating || !!collapsedMap.subs);
            }}>
            <Plus size={12} /> 新建
          </button>}
        >
          {canCreate && creating && <ChildTaskForm key={taskId} boot={boot} parent={tl.task} siblings={effectiveChildren}
            gates={projection.isError ? undefined : projection.data?.reviewGates} readOnly={childLocked} onClose={() => setCreating(false)} />}
          {visibleChildren.map(({ child, mark }) => (
            <ChildSessionRow key={child.taskId} child={child} siblings={effectiveChildren} sample={projection.data}
              mark={mark}
              onOpen={() => {
                if (onOpenChild) onOpenChild(child.taskId);
                else navigate(paths.session(taskId, undefined, child.taskId));
              }} />
          ))}
          {nativeMembers.map((m) => (
            <button
              type="button"
              key={`native:${m.memberName}`}
              className="frow"
              onClick={() => {
                if (onSelectMember) onSelectMember(m);
                else navigate(paths.session(taskId, m.memberName));
              }}
              title={`${memberStateLabel(m.state)}${m.currentStep ? ` · ${m.currentStep}` : ''}`}
            >
              <span className="ell grow">@{m.memberName}</span>
              <span className="faint" style={{ fontSize: 10.5, flex: 'none' }}>
                内置
              </span>
              <StatusMark mark={nativeMemberMark(m)} />
            </button>
          ))}
          {hiddenSettledCount > 0 && (
            <button
              type="button"
              className="flink faint"
              aria-expanded={showAllSubs}
              onClick={() => setShowAllSubs((v) => !v)}
            >
              {showAllSubs ? '收起更早已完成' : `展开更早 ${hiddenSettledCount} 个已完成`}
            </button>
          )}
        </ContextSection>
      )}

      {totalWakeups > 0 && (
        <ContextSection
          secKey="wakeups"
          title="定时与唤醒"
          count={totalWakeups}
          collapsed={!!collapsedMap.wakeups}
          onToggle={toggleSec}
        >
          {wakeBindings.schedules.map((sc) => {
            const name = sc.title || sc.body?.split('\n')[0] || sc.scheduleId;
            const ruleText = formatScheduleRuleSummary(sc);
            const nextText = sc.nextRunAt ? `下次 ${hhmm(sc.nextRunAt)}` : '';
            const armed = armCancelSchedId === sc.scheduleId;
            return (
              <div className="frow is-static frow-wake" key={`sc:${sc.scheduleId}`} title={[name, ruleText, nextText].filter(Boolean).join(' · ')}>
                <Clock size={12} strokeWidth={1.7} className="faint" />
                <div className="fdir-meta grow">
                  <span className="ell">{name}</span>
                  <span className="fdir-lbl mono">
                    {[ruleText, nextText].filter(Boolean).join(' · ')}
                  </span>
                </div>
                {!readOnly && !tl.task.archivedAt && (
                  armed ? (
                    <button
                      type="button"
                      className="btn ghost sm bad-t"
                      aria-label={`确认取消定时 ${name}`}
                      disabled={cancelScheduleMut.isPending}
                      onClick={() =>
                        cancelScheduleMut.mutate({
                          scheduleId: sc.scheduleId,
                          ownerMailboxId: sc.ownerMailboxId,
                        })
                      }
                    >
                      确认取消
                    </button>
                  ) : (
                    <button
                      type="button"
                      className="ib hov"
                      title="取消定时"
                      aria-label={`取消定时 ${name}`}
                      disabled={cancelScheduleMut.isPending}
                      onClick={() => {
                        setArmUnsubTopicId(null);
                        setArmCancelGateId(null);
                        setArmCancelSchedId(sc.scheduleId);
                      }}
                    >
                      <X size={12} strokeWidth={1.6} />
                    </button>
                  )
                )}
              </div>
            );
          })}
          {wakeBindings.subscriptions.map((sub) => {
            const isSystemTopic = sub.topicId === 'hebi8:inbox' || sub.topicId === 'workspace:presence';
            const armed = armUnsubTopicId === sub.topicId;
            return (
              <div className="frow is-static frow-wake" key={`sub:${sub.topicId}`} title={`${sub.topicId}${sub.wakeFilter ? ` · ${sub.wakeFilter}` : ''}`}>
                <Rss size={12} strokeWidth={1.7} className="faint" />
                <div className="fdir-meta grow">
                  <span className="ell mono">{sub.topicId}</span>
                  <span className="fdir-lbl">
                    {sub.wakeMode === 'always' ? '每条唤醒' : `匹配唤醒${sub.wakeFilter ? ` · ${sub.wakeFilter}` : ''}`}
                  </span>
                </div>
                {!readOnly && !tl.task.archivedAt && !isSystemTopic && (
                  armed ? (
                    <button
                      type="button"
                      className="btn ghost sm bad-t"
                      aria-label={`确认退订 ${sub.topicId}`}
                      disabled={unsubTopicMut.isPending}
                      onClick={() =>
                        unsubTopicMut.mutate({
                          mailboxId: sub.mailboxId || `task:${taskId}`,
                          topicId: sub.topicId,
                        })
                      }
                    >
                      确认退订
                    </button>
                  ) : (
                    <button
                      type="button"
                      className="ib hov"
                      title="取消订阅"
                      aria-label={`取消订阅 ${sub.topicId}`}
                      disabled={unsubTopicMut.isPending}
                      onClick={() => {
                        setArmCancelSchedId(null);
                        setArmCancelGateId(null);
                        setArmUnsubTopicId(sub.topicId);
                      }}
                    >
                      <X size={12} strokeWidth={1.6} />
                    </button>
                  )
                )}
              </div>
            );
          })}
          {wakeBindings.wakeGates.map((g) => {
            const done = Object.keys(g.satisfiedFacts ?? {}).length;
            const total = g.requiredFacts?.length ?? 0;
            const gateName = g.title || g.gateId;
            const armed = armCancelGateId === g.gateId;
            return (
              <div className="frow is-static frow-wake" key={`gate:${g.gateId}`} title={gateName}>
                <ShieldCheck size={12} strokeWidth={1.7} className="faint" />
                <div className="fdir-meta grow">
                  <span className="ell">{gateName}</span>
                  <span className="fdir-lbl mono">
                    门闩 · {done}/{total}
                  </span>
                </div>
                {!readOnly && !tl.task.archivedAt && g.state === 'armed' && (
                  armed ? (
                    <button
                      type="button"
                      className="btn ghost sm bad-t"
                      aria-label={`确认取消门闩 ${gateName}`}
                      disabled={cancelGateMut.isPending}
                      onClick={() => cancelGateMut.mutate(g.gateId)}
                    >
                      确认取消
                    </button>
                  ) : (
                    <button
                      type="button"
                      className="ib hov"
                      title="取消门闩"
                      aria-label={`取消门闩 ${gateName}`}
                      disabled={cancelGateMut.isPending}
                      onClick={() => {
                        setArmCancelSchedId(null);
                        setArmUnsubTopicId(null);
                        setArmCancelGateId(g.gateId);
                      }}
                    >
                      <X size={12} strokeWidth={1.6} />
                    </button>
                  )
                )}
              </div>
            );
          })}
          <button type="button" className="flink" onClick={() => navigate(paths.pipelines('listeners'))}>
            在管道中管理 →
          </button>
        </ContextSection>
      )}

      {activeMcps.length > 0 && (
        <ContextSection
          secKey="mcps"
          title="已挂载 MCP"
          count={activeMcps.length}
          collapsed={!!collapsedMap.mcps}
          onToggle={toggleSec}
        >
          {activeMcps.map((name) => (
            <div className="frow is-static" key={`mcp:${name}`} title={`已挂载 MCP: ${name}`}>
              <Plug size={12} strokeWidth={1.7} className="faint" />
              <span className="ell grow mono">{name}</span>
              {!readOnly && !tl.task.archivedAt && (
                <button
                  type="button"
                  className="ib hov"
                  title={`卸载 ${name}`}
                  aria-label={`卸载 MCP ${name}`}
                  disabled={mcpUpdating}
                  onClick={() =>
                    void updateTaskMCPsSerialized(
                      qc,
                      taskId,
                      (cur) => cur.filter((item) => item !== name),
                      activeMcps,
                    )
                  }
                >
                  <X size={12} strokeWidth={1.6} />
                </button>
              )}
            </div>
          ))}
        </ContextSection>
      )}

      <ContextSection
        secKey="workspace"
        title="工作区与来源"
        count={tl.sources.length > 0 ? tl.sources.length : undefined}
        collapsed={!!collapsedMap.workspace}
        onToggle={toggleSec}
        action={!readOnly && (
          <button
            type="button"
            className="ib fsec-add-btn"
            title="添加参考来源"
            aria-label="添加参考来源"
            onClick={() => {
              if (collapsedMap.workspace) toggleSec('workspace');
              setAdding((v) => !v);
            }}
          >
            <Plus size={12} strokeWidth={1.7} />
          </button>
        )}
      >
        {workspacePath && (
          <div className="frow is-static" title={workspacePath}>
            <div className="fdir-meta">
              <span className="fdir-lbl">
                执行目录{hostLabel ? ` · ${hostLabel}` : ''}
              </span>
              <span className="fdir-val mono">{workspacePath}</span>
            </div>
          </div>
        )}

        {tl.sources.map((s) => (
          <div className="frow" key={s.sourceId} title={s.uriOrRef}>
            <SourceIcon kind={s.kind} />
            {s.kind === 'link' && /^https?:\/\//.test(s.uriOrRef) ? (
              <a className="ell grow" href={s.uriOrRef} target="_blank" rel="noopener noreferrer">
                {s.label}
              </a>
            ) : (
              <span className="ell grow">{s.label}</span>
            )}
            <SourceCopy source={s} />
            {s.kind !== 'nmem' && !readOnly && (
              <button
                type="button"
                className="ib hov"
                title="移除"
                aria-label={'移除 ' + s.label}
                disabled={delSrc.isPending}
                onClick={() => delSrc.mutate(s.sourceId)}
              >
                <X size={12} strokeWidth={1.6} />
              </button>
            )}
          </div>
        ))}

        {!readOnly && adding ? (
          <TaskSourceForm
            className="srcform"
            actionsClassName="row"
            labelFirst
            kind={kind}
            onKindChange={setKind}
            uri={uri}
            onUriChange={setUri}
            label={label}
            onLabelChange={setLabel}
            disabled={addSrc.isPending}
            onSubmit={() => addSrc.mutate()}
            onCancel={() => setAdding(false)}
          />
        ) : (
          !readOnly && tl.sources.length === 0 && (
            <button type="button" className="flink faint" onClick={() => setAdding(true)}>
              <Plus size={11.5} strokeWidth={1.6} /> 添加参考来源
            </button>
          )
        )}
      </ContextSection>
    </aside>
  );
}
