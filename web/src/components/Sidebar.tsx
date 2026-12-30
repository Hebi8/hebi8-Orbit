import { useContext, useEffect, useMemo, useState, useSyncExternalStore } from 'react';
import { useQueryClient, type QueryClient } from '@tanstack/react-query';
import { ChevronRight, GitBranch, Layers, LayoutGrid, PanelLeftClose, Pin, Plus, Search, Settings, X } from 'lucide-react';
import { WorkbenchIcon } from './WorkbenchIcon';
import type {
  ApprovalView,
  BootstrapResponse,
  ChildTaskView,
  Hebi8MainResponse,
  InboxItemView,
  MachineView,
  ProjectView,
  TaskSummary,
  TaskTimelineResponse,
} from '../generated/protocol';
import { approvalStateRank, mergeApprovalMonotonic } from '../lib/approvalCache';
import { WorkspaceReady, prefetchHebi8, prefetchTimeline, useBusBackplane, useManyProjectTasks, useTaskChildren, useTimeline } from '../hooks/queries';
import { api, errMsg, isDesktopShell } from '../lib/api';
import { formatTaskArmedHint, indexTaskWakeBindings, pipelineMark, type TaskWakeBindings } from '../lib/bus';
import {
  SCRATCH_PROJECT_ID,
  childSessionMark,
  cleanMachineName,
  indexInboxByTask,
  isAttemptLive,
  isChildStateLive,
  isPlainFolderProject,
  isTaskBusy,
  isVirtualProject,
  mergeSessionMarks,
  rootSessionMark,
  sessionMark,
  sessionMarkHint,
  taskTitle,
  type SeenTaskMap,
  type SessionMark,
} from '../lib/format';
import { resolveEffectiveLocalMachineId, resolveStoredOrServerLocalMachineId } from '../lib/ide';
import { navigate, paths, type Route } from '../lib/router';
import { saveProjectTasks } from '../lib/viewCache';
import { resolveHebi8NavMark } from '../lib/v41';
import { useResting, selectOrbitPhase, toast, useWorkbenchStore } from '../store/useWorkbenchStore';
import { BrandMark, BrandWordmark, CaretIcon, DirectLocalIcon } from './Icons';
import { CompanionAvatar, useCompanionIdentity } from './CompanionIdentity';
import { StatusMark } from './StatusMark';

const MAX_THREADS = 8;
const mobileWidth = '(max-width: 767px)';

function watchMobileWidth(notify: () => void) {
  const media = window.matchMedia(mobileWidth);
  media.addEventListener('change', notify);
  return () => media.removeEventListener('change', notify);
}

function mainThreads(tasks: TaskSummary[], projectId?: string): TaskSummary[] {
  return tasks
    .filter((t) => !t.parentTaskId && (!projectId || t.projectId === projectId))
    .sort((a, b) => b.updatedAt - a.updatedAt);
}

function removeArchivedTask(qc: QueryClient, task: TaskSummary) {
  const projectKey = ['project-tasks', task.projectId];
  for (const queryKey of [projectKey, ['all-tasks'], ['bootstrap']]) {
    void qc.cancelQueries({ queryKey, predicate: (q) => q.state.data !== undefined });
  }
  const lists = [projectKey, ['all-tasks']].flatMap((queryKey) => qc.getQueriesData<TaskSummary[]>({ queryKey }));
  const boot = qc.getQueryData<BootstrapResponse>(['bootstrap']);
  const keep = (row: { taskId?: string }) => row.taskId !== task.taskId;
  for (const [key, list] of lists) {
    if (list?.some((t) => !keep(t))) qc.setQueryData(key, list.filter(keep));
  }
  if (boot) qc.setQueryData(['bootstrap'], {
    ...boot, activeTasks: boot.activeTasks.filter(keep), openInboxItems: boot.openInboxItems.filter(keep),
  });
  return () => {
    // Restore only the removed rows, preserving other in-flight archives.
    function restore<T extends { taskId?: string }>(current: T[], before: T[]) {
      if (current.some((row) => !keep(row))) return current;
      const restored = current.slice();
      before.forEach((row, i) => { if (!keep(row)) restored.splice(i, 0, row); });
      return restored;
    }
    for (const [key, list] of lists) {
      if (list?.some((t) => !keep(t))) qc.setQueryData<TaskSummary[]>(key, (current) => current && restore(current, list));
    }
    if (boot) qc.setQueryData<BootstrapResponse>(['bootstrap'], (current) => current && ({
      ...current,
      activeTasks: restore(current.activeTasks, boot.activeTasks),
      openInboxItems: restore(current.openInboxItems, boot.openInboxItems),
    }));
  };
}

function shouldSuppressWaitingApproval(
  qc: QueryClient,
  task: {
    taskId: string;
    state: TaskSummary['state'];
    activeAttemptId?: string;
    activeAttemptState?: TaskSummary['activeAttemptState'];
  },
  inboxItems?: readonly InboxItemView[],
): boolean {
  const byId = new Map<string, ApprovalView>();
  const add = (a: ApprovalView) => {
    const prev = byId.get(a.approvalId);
    byId.set(a.approvalId, prev ? mergeApprovalMonotonic(prev, a) : a);
  };
  const tl = qc.getQueryData<TaskTimelineResponse>(['task-timeline', task.taskId]);
  for (const a of tl?.approvals ?? []) add(a);
  for (const [, list] of qc.getQueriesData<ApprovalView[]>({ queryKey: ['approvals'] })) {
    if (!Array.isArray(list)) continue;
    for (const a of list) {
      if (a.taskId === task.taskId) add(a);
    }
  }
  const approvalInbox = (inboxItems ?? []).filter((it) => it.category === 'approval_pending');
  if (approvalInbox.length > 0) {
    return approvalInbox.every((it) => {
      if (!it.refId) return false;
      const matched = byId.get(it.refId);
      return matched !== undefined && approvalStateRank(matched.state) >= 1;
    });
  }
  if (task.state !== 'waiting_approval' && task.activeAttemptState !== 'waiting_approval') {
    return false;
  }
  if (!task.activeAttemptId) return false;
  const forCurrentAttempt = [...byId.values()].filter((a) => a.attemptId === task.activeAttemptId);
  if (forCurrentAttempt.length === 0) return false;
  return forCurrentAttempt.every((a) => approvalStateRank(a.state) >= 1);
}

function hasDisplayableHumanUnread(
  t: Pick<TaskSummary, 'state' | 'humanSubscribed' | 'humanUnread' | 'humanNotifyKind'> & {
    activeAttemptState?: TaskSummary['activeAttemptState'];
  },
): boolean {
  if (!t.humanSubscribed || !t.humanUnread) return false;
  if (t.humanNotifyKind === 'action_required') {
    return isChildStateLive(t.state) || isAttemptLive(t.activeAttemptState);
  }
  return true;
}

function SidebarChildTree({
  parentTaskId,
  localChildren,
  machines,
  inboxByTask,
  seenTasks,
  armedByTask,
  activeTaskId,
  activeChildDrawerId,
}: {
  parentTaskId: string;
  localChildren: TaskSummary[];
  machines: MachineView[];
  inboxByTask: ReadonlyMap<string, InboxItemView[]>;
  seenTasks: SeenTaskMap;
  armedByTask: ReadonlyMap<string, TaskWakeBindings>;
  activeTaskId: string;
  activeChildDrawerId: string;
}) {
  const q = useTaskChildren(parentTaskId, true);
  const qc = useQueryClient();
  const items = useMemo(() => {
    const fetched = q.data?.children ?? [];
    if (fetched.length > 0) return fetched;
    return localChildren.map(
      (t): ChildTaskView => ({
        taskId: t.taskId,
        projectId: t.projectId,
        parentTaskId,
        delegatedByAttemptId: t.delegatedByAttemptId,
        delegatedRole: t.delegatedRole,
        title: t.title,
        goal: t.goal,
        state: t.state,
        preferredAdapter: t.preferredAdapter,
        activeAttemptId: t.activeAttemptId,
        latestDeliveryId: t.latestDeliveryId,
        deliveryCount: t.deliveryCount,
        attemptCount: 0,
        openApprovalCount: t.state === 'waiting_approval' ? 1 : 0,
        version: t.version,
        readyVersion: t.readyVersion,
        createdAt: t.createdAt,
        updatedAt: t.updatedAt,
      }),
    );
  }, [q.data?.children, localChildren, parentTaskId]);

  if (q.isLoading && items.length === 0) {
    return <div className="th-child-empty">载入子会话…</div>;
  }
  if (items.length === 0) return null;

  return (
    <div className="th-children" role="group" aria-label="子会话列表">
      {items.map((child) => {
        const childInbox = inboxByTask.get(child.taskId);
        const suppress = shouldSuppressWaitingApproval(qc, child, childInbox);
        const childBindings = armedByTask.get(child.taskId);
        const mark = mergeSessionMarks(
          childSessionMark(
            suppress ? { ...child, suppressWaitingApproval: true } : child,
            inboxByTask.get(child.taskId),
            seenTasks,
          ),
          childBindings ? 'armed' : null,
        );
        const armedHint = formatTaskArmedHint(childBindings);
        const hint = mark === 'armed' ? armedHint || sessionMarkHint(mark) : sessionMarkHint(mark);
        const isCurrent = activeTaskId === child.taskId || activeChildDrawerId === child.taskId;
        const showHumanUnread = Boolean(hasDisplayableHumanUnread(child) && !isCurrent);
        const humanUnreadKind = child.humanNotifyKind || 'reply';
        const isActionUnread = humanUnreadKind === 'action_required';
        const unreadHint = isActionUnread ? '需要操作' : child.humanNotifySummary || '有未读进展';
        const mach = machines.find((m) => m.machineId === child.machineId);
        const machName = mach ? mach.displayAlias?.trim() || cleanMachineName(mach) : child.machineId || '';
        const tooltip = [
          taskTitle(child),
          showHumanUnread ? unreadHint : hint,
          mark !== 'armed' && armedHint ? armedHint : '',
          machName,
          child.projectName,
        ].filter(Boolean).join(' · ');

        return (
          <button
            type="button"
            key={child.taskId}
            onPointerEnter={() => prefetchTimeline(qc, child.taskId)}
            onFocus={() => prefetchTimeline(qc, child.taskId)}
            className={`th-child ${isCurrent ? 'on' : ''} ${!mark && !showHumanUnread ? 'resting' : ''}`}
            onClick={() => navigate(paths.session(child.taskId))}
            title={tooltip}
          >
            <span className="tt">{taskTitle(child)}</span>
            {showHumanUnread && (!mark || mark === 'ready' || mark === 'armed') ? (
              <span
                className={`smark smark-human-unread ${isActionUnread ? 'is-action' : ''}`}
                data-human-unread={humanUnreadKind}
                title={unreadHint}
                aria-label={unreadHint}
                role="img"
              >
                <span className="smark-dot" />
              </span>
            ) : (
              <>
                {showHumanUnread && (
                  <span
                    className={`th-unread-dot ${isActionUnread ? 'is-action' : ''}`}
                    data-human-unread={humanUnreadKind}
                    title={unreadHint}
                    aria-label={unreadHint}
                    role="img"
                  />
                )}
                <StatusMark mark={mark} />
              </>
            )}
          </button>
        );
      })}
    </div>
  );
}

function SidebarThreadItem({
  task,
  ownMark,
  aggregatedMark,
  armedByTask,
  active,
  childCount,
  childrenExpanded,
  hasActiveChild,
  onToggleChildren,
  localChildren,
  machines,
  inboxByTask,
  seenTasks,
  activeTaskId,
  activeChildDrawerId,
  archiveArmed,
  onArmArchive,
  onConfirmArchive,
  rootChat,
  pinned,
  onTogglePin,
}: {
  task: TaskSummary;
  ownMark: SessionMark;
  aggregatedMark: SessionMark;
  armedByTask: ReadonlyMap<string, TaskWakeBindings>;
  active: boolean;
  childCount: number;
  childrenExpanded: boolean;
  hasActiveChild: boolean;
  onToggleChildren: () => void;
  localChildren: TaskSummary[];
  machines: MachineView[];
  inboxByTask: ReadonlyMap<string, InboxItemView[]>;
  seenTasks: SeenTaskMap;
  activeTaskId: string;
  activeChildDrawerId: string;
  archiveArmed: boolean;
  onArmArchive: () => void;
  onConfirmArchive: () => void;
  rootChat?: boolean;
  pinned?: boolean;
  onTogglePin?: () => void;
}) {
  const resting = useResting();
  const ready = useContext(WorkspaceReady);
  const qc = useQueryClient();
  const canArchive = ready && !resting && qc.getQueryState(['project-tasks', task.projectId])?.status === 'success';
  const hasChildren = childCount > 0;
  // Conditional status bleed-through (v4 invariant):
  // Collapsed -> rollup children onto parent row; Expanded -> parent shows its own status only.
  const displayedMark: SessionMark = hasChildren && childrenExpanded ? ownMark : aggregatedMark;
  const ownArmedHint = formatTaskArmedHint(armedByTask.get(task.taskId));
  const collapsedChildArmedHint =
    hasChildren && !childrenExpanded
      ? localChildren.map((c) => formatTaskArmedHint(armedByTask.get(c.taskId))).find(Boolean) ?? ''
      : '';
  const effectiveArmedHint = ownArmedHint || collapsedChildArmedHint;
  const hint = displayedMark === 'armed' ? effectiveArmedHint || sessionMarkHint(displayedMark) : sessionMarkHint(displayedMark);
  const collapsedUnreadChild =
    hasChildren && !childrenExpanded
      ? localChildren.find(
          (c) =>
            hasDisplayableHumanUnread(c) &&
            c.taskId !== activeTaskId &&
            c.taskId !== activeChildDrawerId &&
            c.humanNotifyKind === 'action_required',
        ) ??
        localChildren.find(
          (c) =>
            hasDisplayableHumanUnread(c) &&
            c.taskId !== activeTaskId &&
            c.taskId !== activeChildDrawerId,
        )
      : undefined;
  const ownHumanUnread = Boolean(hasDisplayableHumanUnread(task) && !active);
  const showHumanUnread = ownHumanUnread || Boolean(collapsedUnreadChild);
  const humanUnreadKind = ownHumanUnread
    ? task.humanNotifyKind || 'reply'
    : collapsedUnreadChild?.humanNotifyKind || 'reply';
  const isActionUnread = humanUnreadKind === 'action_required';
  const unreadHint = isActionUnread
    ? '需要操作'
    : (ownHumanUnread ? task.humanNotifySummary : collapsedUnreadChild?.humanNotifySummary) || '有未读进展';

  return (
    <div
      className={`th-node ${rootChat ? 'is-root-chat' : ''} ${hasChildren && childrenExpanded ? 'is-open' : ''} ${hasActiveChild ? 'has-active-child' : ''}`}
    >
      <div className={`th-wrap ${archiveArmed ? 'is-arm-archive' : ''}`}>
        {hasChildren && (
          <button
            type="button"
            className="th-caret-btn"
            title={childrenExpanded ? '收起子会话' : '展开子会话'}
            aria-label={childrenExpanded ? '收起子会话' : '展开子会话'}
            aria-expanded={childrenExpanded}
            onClick={(e) => {
              e.stopPropagation();
              onToggleChildren();
            }}
          >
            <ChevronRight size={11} strokeWidth={1.8} />
          </button>
        )}
        {rootChat && onTogglePin && (
          <button
            type="button"
            className={`th-pin-btn ${pinned ? 'is-pinned' : ''}`}
            title={pinned ? `取消置顶「${taskTitle(task)}」` : `置顶「${taskTitle(task)}」`}
            aria-label={pinned ? `取消置顶 ${taskTitle(task)}` : `置顶 ${taskTitle(task)}`}
            aria-pressed={Boolean(pinned)}
            onClick={(e) => {
              e.stopPropagation();
              onTogglePin();
            }}
          >
            <Pin size={11.5} strokeWidth={1.65} fill={pinned ? 'currentColor' : 'none'} />
          </button>
        )}
        <button
          type="button"
          className={`th ${active ? 'on' : ''} ${!displayedMark && !showHumanUnread ? 'resting' : ''}`}
          onPointerEnter={() => prefetchTimeline(qc, task.taskId)}
          onFocus={() => prefetchTimeline(qc, task.taskId)}
          onClick={() => navigate(paths.session(task.taskId))}
          title={[
            taskTitle(task),
            showHumanUnread ? unreadHint : hint,
            !showHumanUnread && displayedMark !== 'armed' && effectiveArmedHint ? effectiveArmedHint : '',
          ].filter(Boolean).join(' · ')}
        >
          <span className="tt">{taskTitle(task)}</span>
          {showHumanUnread && (!displayedMark || displayedMark === 'ready' || displayedMark === 'armed') ? (
            <span
              className={`smark smark-human-unread ${isActionUnread ? 'is-action' : ''}`}
              data-human-unread={humanUnreadKind}
              title={unreadHint}
              aria-label={unreadHint}
              role="img"
            >
              <span className="smark-dot" />
            </span>
          ) : (
            <>
              {showHumanUnread && (
                <span
                  className={`th-unread-dot ${isActionUnread ? 'is-action' : ''}`}
                  data-human-unread={humanUnreadKind}
                  title={unreadHint}
                  aria-label={unreadHint}
                  role="img"
                />
              )}
              <StatusMark mark={displayedMark} />
            </>
          )}
        </button>
        {!canArchive ? null : archiveArmed ? (
          <button
            type="button"
            className="th-arch-btn is-armed"
            data-arm-archive-root="1"
            title="再次点击确认归档"
            aria-label="确认归档会话"
            onClick={(e) => {
              e.stopPropagation();
              onConfirmArchive();
            }}
          >
            <WorkbenchIcon name="Archive" size={11} />
            <span>确认</span>
          </button>
        ) : (
          <button
            type="button"
            className="th-arch-btn"
            data-arm-archive-root="1"
            title="归档会话"
            aria-label="归档会话"
            onClick={(e) => {
              e.stopPropagation();
              onArmArchive();
            }}
          >
            <WorkbenchIcon name="Archive" size={11.5} />
          </button>
        )}
      </div>
      {hasChildren && childrenExpanded && (
        <SidebarChildTree
          parentTaskId={task.taskId}
          localChildren={localChildren}
          machines={machines}
          inboxByTask={inboxByTask}
          seenTasks={seenTasks}
          armedByTask={armedByTask}
          activeTaskId={activeTaskId}
          activeChildDrawerId={activeChildDrawerId}
        />
      )}
    </div>
  );
}

function WorkspaceFooterButton({
  workspaceName,
  boot,
  open,
  onClick,
}: {
  workspaceName: string;
  boot: BootstrapResponse;
  open: boolean;
  onClick: () => void;
}) {
  const phase = useWorkbenchStore(selectOrbitPhase);
  const storedLocalId = useWorkbenchStore((s) => s.localMachineId);
  const latency = useWorkbenchStore((s) => s.hubLatency);

  const machines = boot.machines;
  const pureHub = boot.setup?.hubHost?.mode === 'pure_hub';
  const anyOnline = pureHub || machines.length === 0 || machines.some((m) => m.status === 'online');
  const unreachable = latency === null || !anyOnline;

  const primaryDutyId = boot.setup?.dutyPriority?.[0] ?? '';
  const activeDutyId = boot.setup?.activeDutyMachineId ?? '';
  const primaryMachine = primaryDutyId ? machines.find((m) => m.machineId === primaryDutyId) : undefined;
  const isFailover =
    !pureHub &&
    !!primaryDutyId &&
    !!activeDutyId &&
    primaryDutyId !== activeDutyId &&
    (!primaryMachine || primaryMachine.status !== 'online');

  const storedLocalSource = useWorkbenchStore((s) => s.localMachineIdSource);
  const effectiveLocalId = resolveEffectiveLocalMachineId(
    machines,
    resolveStoredOrServerLocalMachineId({
      storedLocalId,
      storedLocalSource,
      serverCurrentMachineId: boot.setup?.currentMachineId,
    }),
    boot.setup?.currentMachineId,
  );
  const hubMachine = machines.find((m) => m.transportMode === 'local_ws');
  const isLoopbackHost =
    typeof window !== 'undefined' &&
    !isDesktopShell() &&
    (window.location.hostname === '127.0.0.1' ||
      window.location.hostname === 'localhost' ||
      window.location.hostname === '::1');
  const isDirectLocal =
    !unreachable &&
    phase === 'in-orbit' &&
    (isLoopbackHost || (!!effectiveLocalId && !!hubMachine && effectiveLocalId === hubMachine.machineId));

  const statusText = phase === 'umbra' ? 'umbra'
    : phase === 'coasting' || unreachable ? 'coasting'
    : isDirectLocal ? '直连本机'
    : typeof latency === 'number' ? `${latency}ms` : '';

  return (
    <button
      type="button"
      className={`host-row ${open ? 'on' : ''}`}
      title={statusText ? `${workspaceName} · ${statusText}` : workspaceName}
      aria-label={statusText ? `${workspaceName} · ${statusText}` : workspaceName}
      onClick={onClick}
    >
      <svg className="orbit-indicator" width="14" height="14" viewBox="0 0 14 14" fill="none" aria-hidden="true">
        <circle cx="7" cy="7" r="5.2" stroke="currentColor" strokeDasharray={phase === 'coasting' ? '2 2' : undefined} />
        <circle cx="7" cy="1.8" r="1.25" fill="currentColor" />
        <circle cx="11.4" cy="9.6" r="1.1" fill="currentColor" />
      </svg>
      <span className="hn ell">{workspaceName}</span>
      {isDirectLocal ? (
        <span
          className={`ws-direct-ico ${isFailover ? 'is-warn' : 'is-local'}`}
          title="直连本机"
          aria-label="直连本机"
        >
          <DirectLocalIcon size={13} />
        </span>
      ) : (
        statusText && <span className="hl mono">{statusText}</span>
      )}
    </button>
  );
}

export function Sidebar({
  boot,
  route,
  onAddProject,
}: {
  boot: BootstrapResponse;
  route: Route;
  onAddProject?: () => void;
}) {
  const qc = useQueryClient();
  const [armArchiveTaskId, setArmArchiveTaskId] = useState<string | null>(null);
  const [archiving, setArchiving] = useState<string[]>([]);
  const expanded = useWorkbenchStore((s) => s.expandedProjects);
  const setExpanded = useWorkbenchStore((s) => s.setProjectExpanded);
  const pinnedProjects = useWorkbenchStore((s) => s.pinnedProjects);
  const toggleProjectPinned = useWorkbenchStore((s) => s.toggleProjectPinned);
  const pinnedTasks = useWorkbenchStore((s) => s.pinnedTasks);
  const toggleTaskPinned = useWorkbenchStore((s) => s.toggleTaskPinned);
  const expandedParents = useWorkbenchStore((s) => s.expandedParents);
  const toggleParentExpanded = useWorkbenchStore((s) => s.toggleParentExpanded);
  const ensureParentExpanded = useWorkbenchStore((s) => s.ensureParentExpanded);
  const toggleSidebar = useWorkbenchStore((s) => s.toggleSidebar);
  const mobileNavOpen = useWorkbenchStore((s) => s.mobileNavOpen);
  const setMobileNavOpen = useWorkbenchStore((s) => s.setMobileNavOpen);
  const machinesOpen = useWorkbenchStore((s) => s.machinesOpen);
  const setMachinesOpen = useWorkbenchStore((s) => s.setMachinesOpen);
  const settingsOpen = useWorkbenchStore((s) => s.settingsModal.open);
  const openSettings = useWorkbenchStore((s) => s.openSettings);
  const setCmdkOpen = useWorkbenchStore((s) => s.setCmdkOpen);
  const companion = useCompanionIdentity(boot);
  const workspaceNameOverride = useWorkbenchStore((s) => s.workspaceNameOverride);
  const collapsed = useWorkbenchStore((s) => s.sidebarCollapsed);
  const mobile = useSyncExternalStore(watchMobileWidth, () => window.matchMedia(mobileWidth).matches, () => false);
  const busBackplane = useBusBackplane(boot, route.name !== 'pipelines' && (mobile ? route.name === 'home' || mobileNavOpen : !collapsed), false);
  const busMark = pipelineMark(busBackplane.data?.counts);
  const armedByTask = useMemo(() => indexTaskWakeBindings(busBackplane.data), [busBackplane.data]);
  const seenTasks = useWorkbenchStore((s) => s.seenTasks);

  // Reset in-place 2-step archive confirmation when clicking outside or pressing Escape.
  useEffect(() => {
    if (!armArchiveTaskId) return;
    const onDown = (e: MouseEvent) => {
      const el = e.target as HTMLElement | null;
      if (el?.closest('[data-arm-archive-root="1"]')) return;
      setArmArchiveTaskId(null);
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setArmArchiveTaskId(null);
    };
    document.addEventListener('mousedown', onDown);
    window.addEventListener('keydown', onKey);
    return () => {
      document.removeEventListener('mousedown', onDown);
      window.removeEventListener('keydown', onKey);
    };
  }, [armArchiveTaskId]);

  const workspaceName = workspaceNameOverride || boot.workspaceName || 'Home LAN';
  const cachedHebi8Task = qc.getQueryData<Hebi8MainResponse>(['hebi8-main'])?.task;
  const hebi8Mark = useMemo(
    () =>
      resolveHebi8NavMark(boot, seenTasks, {
        hebi8MainTask: cachedHebi8Task,
        isViewingHebi8: route.name === 'pa',
      }),
    [boot, seenTasks, cachedHebi8Task, route.name],
  );

  const projects = boot.projects.filter((p) => !isVirtualProject(p.projectId) && !p.archived);
  const scratch = boot.projects.find((p) => p.projectId === SCRATCH_PROJECT_ID);

  const fetchList = [...projects, ...(scratch ? [scratch] : [])];
  const tasksByProject = useManyProjectTasks(fetchList);
  // Placeholders have no QueryClient entry to patch while the first list is in flight.
  if (archiving.length) {
    for (const id of Object.keys(tasksByProject)) {
      tasksByProject[id] = tasksByProject[id].filter((t) => !archiving.includes(t.taskId));
    }
  }
  const scratchThreads = scratch ? mainThreads(tasksByProject[scratch.projectId] ?? [], scratch.projectId) : [];
  const inboxByTask = useMemo(() => indexInboxByTask(boot.openInboxItems), [boot.openInboxItems]);
  const activeTaskId = route.name === 'session' ? route.taskId : '';
  const activeChildDrawerId = route.name === 'session' || route.name === 'pa' ? route.childId ?? '' : '';

  // Deduplicated merged task index + local children map across boot.activeTasks + loaded project lists.
  const { allKnownTasks, localChildrenByParent } = useMemo(() => {
    const byId = new Map<string, TaskSummary>();
    for (const t of boot.activeTasks) byId.set(t.taskId, t);
    for (const list of Object.values(tasksByProject)) {
      for (const t of list) {
        if (!byId.has(t.taskId)) byId.set(t.taskId, t);
      }
    }
    const known = [...byId.values()];
    const map = new Map<string, TaskSummary[]>();
    for (const t of known) {
      if (!t.parentTaskId) continue;
      const list = map.get(t.parentTaskId) ?? [];
      list.push(t);
      map.set(t.parentTaskId, list);
    }
    for (const list of map.values()) {
      list.sort((a, b) => b.updatedAt - a.updatedAt);
    }
    return { allKnownTasks: known, localChildrenByParent: map };
  }, [boot.activeTasks, tasksByProject]);

  // Expand stability invariant (v4):
  // Opening a full child-session page auto-expands its parent branch (persisted in store);
  // switching to any other session NEVER auto-collapses an expanded branch.
  const activeSessionTl = useTimeline(route.name === 'session' ? route.taskId : undefined, false);
  const localViewingParentId = activeTaskId
    ? allKnownTasks.find((t) => t.taskId === activeTaskId)?.parentTaskId ?? ''
    : '';
  const viewingParentId =
    localViewingParentId ||
    activeSessionTl.data?.task?.parentTaskId ||
    activeSessionTl.data?.parentSummary?.taskId ||
    '';

  useEffect(() => {
    if (!viewingParentId) return;
    ensureParentExpanded(viewingParentId);
  }, [viewingParentId, ensureParentExpanded]);

  const childStatsFor = (t: TaskSummary) => {
    const localKids = localChildrenByParent.get(t.taskId) ?? [];
    const childCount = Math.max(t.childCount ?? 0, localKids.length);
    return { localKids, childCount };
  };

  const activeSessionProjectId = activeTaskId
    ? allKnownTasks.find((t) => t.taskId === activeTaskId)?.projectId ??
      activeSessionTl.data?.task?.projectId ??
      ''
    : '';

  const { pinnedVisibleProjects, unpinnedActiveProjects } = useMemo(() => {
    const pinnedList: ProjectView[] = [];
    const activeList: ProjectView[] = [];
    for (const p of projects) {
      const projThreads = mainThreads(tasksByProject[p.projectId] ?? [], p.projectId);
      const hasActiveInBoot = boot.activeTasks.some(
        (t) => !t.parentTaskId && t.projectId === p.projectId && !archiving.includes(t.taskId),
      );
      const hasSessions = projThreads.length > 0 || hasActiveInBoot || p.activeTaskCount + p.blockedTaskCount > 0;
      const isPinned = Boolean(pinnedProjects[p.projectId]);
      const isCurrentContext =
        (route.name === 'project' && route.projectId === p.projectId) ||
        activeSessionProjectId === p.projectId;
      if (isPinned) {
        pinnedList.push(p);
      } else if (hasSessions || isCurrentContext) {
        activeList.push(p);
      }
    }
    return { pinnedVisibleProjects: pinnedList, unpinnedActiveProjects: activeList };
  }, [projects, tasksByProject, boot.activeTasks, archiving, pinnedProjects, route, activeSessionProjectId]);

  const pinnedScratchThreads = useMemo(
    () => scratchThreads.filter((t) => Boolean(pinnedTasks[t.taskId])),
    [scratchThreads, pinnedTasks],
  );
  const unpinnedScratchThreads = useMemo(
    () => scratchThreads.filter((t) => !pinnedTasks[t.taskId]),
    [scratchThreads, pinnedTasks],
  );

  const isOpen = (p: ProjectView, hasThreads: boolean) =>
    expanded[p.projectId] ??
    (hasThreads || p.activeTaskCount + p.blockedTaskCount > 0 || (route.name === 'project' && route.projectId === p.projectId));

  const invalidateTasks = (projectId: string) => {
    void qc.invalidateQueries({ queryKey: ['project-tasks', projectId] });
    void qc.invalidateQueries({ queryKey: ['all-tasks'] });
    void qc.invalidateQueries({ queryKey: ['archived-tasks'] });
    void qc.invalidateQueries({ queryKey: ['global-artifacts'] });
    void qc.invalidateQueries({ queryKey: ['bootstrap'] });
  };

  const handleArchiveTask = async (t: TaskSummary) => {
    setArmArchiveTaskId(null);
    const previous = window.location.hash;
    const target = isVirtualProject(t.projectId) ? paths.home() : paths.project(t.projectId);
    const rollback = isTaskBusy(t) ? undefined : removeArchivedTask(qc, t);
    if (rollback) {
      setArchiving((ids) => [...ids, t.taskId]);
      if (activeTaskId === t.taskId) navigate(target);
    }
    try {
      await api.archiveTask(t.taskId);
      if (!rollback && activeTaskId === t.taskId && window.location.hash === previous) navigate(target);
      const remaining = qc.getQueryData<TaskSummary[]>(['project-tasks', t.projectId]);
      if (remaining) saveProjectTasks(t.projectId, remaining);
      invalidateTasks(t.projectId);
      void qc.invalidateQueries({ queryKey: ['task-timeline', t.taskId] });
      toast(`已归档「${taskTitle(t)}」`, 'info', {
        label: '撤销',
        onClick: () => {
          void api
            .unarchiveTask(t.taskId)
            .then(() => {
              invalidateTasks(t.projectId);
              void qc.invalidateQueries({ queryKey: ['task-timeline', t.taskId] });
              toast(`已恢复「${taskTitle(t)}」`);
            })
            .catch((e) => toast(errMsg(e), 'err'));
        },
      });
    } catch (e) {
      rollback?.();
      if (rollback && activeTaskId === t.taskId && window.location.hash === target) navigate(previous);
      toast(errMsg(e), 'err');
    } finally {
      if (rollback) setArchiving((ids) => ids.filter((id) => id !== t.taskId));
    }
  };

  return (
    <aside className={`side ${mobileNavOpen ? 'mobile-open' : ''}`}>
      <div className="side-in">
        <div className="side-top brand window-drag">
          <div className="traffic-space" aria-hidden="true" />
          <div className="brand-id">
            <BrandMark />
            <BrandWordmark />
          </div>
          <div className="brand-acts">
            <button type="button" className="ib" title="快速跳转 (⌘K)" aria-label="搜索" onClick={() => setCmdkOpen(true)}>
              <Search size={13.5} strokeWidth={1.6} />
            </button>
            <button
              type="button"
              className="ib"
              title={mobileNavOpen ? '关闭导航' : '收起侧栏 (⌘\\)'}
              aria-label={mobileNavOpen ? '关闭导航' : '收起侧栏'}
              onClick={() => {
                if (mobile || mobileNavOpen) setMobileNavOpen(false);
                else toggleSidebar();
              }}
            >
              <X size={15} strokeWidth={1.7} className="only-mobile" />
              <PanelLeftClose size={14} strokeWidth={1.6} className="no-mobile" />
            </button>
          </div>
        </div>
        <div className="quick" role="navigation" aria-label="主导航">
          <button type="button" className={`qi ${route.name === 'new' ? 'on' : ''}`} onClick={() => navigate(paths.newThread())}>
            <Plus size={14} strokeWidth={1.6} />
            新建线程
            <span className="kbd">⌘N</span>
          </button>
          <button type="button" className={`qi ${route.name === 'pa' ? 'on' : ''}`} onClick={() => navigate(paths.hebi8())}
            onPointerEnter={() => prefetchHebi8(qc)} onFocus={() => prefetchHebi8(qc)}>
            <CompanionAvatar sha256={companion.avatarSha256} name={companion.displayName} size={16} />
            <span className="ell">{companion.displayName}</span>
            <StatusMark mark={hebi8Mark} reserveSlot />
          </button>
          <button type="button" className={`qi ${route.name === 'pipelines' ? 'on' : ''}`}
            aria-current={route.name === 'pipelines' ? 'page' : undefined} onClick={() => navigate(paths.pipelines())}>
            <WorkbenchIcon name="Pipelines" size={15} />
            <span>管道</span>
            <StatusMark mark={busMark} reserveSlot />
          </button>
        </div>
        <nav className="projects" aria-label="项目">
          <div className="side-scroll-nav" role="navigation" aria-label="辅助视图">
            <button type="button" className={`qi ${route.name === 'home' ? 'on' : ''}`} onClick={() => navigate(paths.home())}>
              <LayoutGrid size={14} strokeWidth={1.6} />
              <span>总览</span>
            </button>
            <button type="button" className={`qi ${route.name === 'artifacts' ? 'on' : ''}`} onClick={() => navigate(paths.artifacts())}>
              <Layers size={14} strokeWidth={1.6} />
              <span>产物</span>
            </button>
          </div>
          <div className="slabel slabel-row">
            <button
              type="button"
              className="slabel-link"
              title="查看全部项目与会话"
              onClick={() => navigate(paths.projects())}
            >
              项目与会话
            </button>
            {onAddProject && (
              <button
                type="button"
                className="slabel-act"
                title="添加项目"
                aria-label="添加项目"
                onClick={() => {
                  setMobileNavOpen(false);
                  onAddProject();
                }}
              >
                <Plus size={12} strokeWidth={1.65} />
              </button>
            )}
          </div>
          {projects.length === 0 && scratchThreads.length === 0 && (
            <div className="quiet" style={{ padding: '4px 8px' }}>还没有项目或会话</div>
          )}
          {(() => {
            const renderProjectGroup = (p: ProjectView) => {
              const allProjThreads = mainThreads(tasksByProject[p.projectId] ?? [], p.projectId);
              const hasThreads = allProjThreads.length > 0;
              const open = isOpen(p, hasThreads);
              const threads = open ? allProjThreads : [];
              const onProject = route.name === 'project' && route.projectId === p.projectId;
              const isPinned = Boolean(pinnedProjects[p.projectId]);
              const isFolder = isPlainFolderProject(p);
              return (
                <div className="pgroup" key={p.projectId}>
                  <div className={`ph ${onProject ? 'on' : ''}`}>
                    {hasThreads ? (
                      <button
                        type="button"
                        className={`caretb ${open ? 'open' : ''}`}
                        title={open ? '收起' : '展开主线程'}
                        aria-label={open ? '收起项目' : '展开项目'}
                        onClick={() => setExpanded(p.projectId, !open)}
                      >
                        <CaretIcon />
                      </button>
                    ) : (
                      <span className="caretb-slot" aria-hidden="true" />
                    )}
                    <button
                      type="button"
                      className={`ph-lead-btn ${isPinned ? 'is-pinned' : ''}`}
                      data-proj-kind={isFolder ? 'folder' : 'git'}
                      title={isPinned ? `取消置顶 ${p.displayName}` : `置顶 ${p.displayName}（无会话时也常驻）`}
                      aria-label={isPinned ? `取消置顶 ${p.displayName}` : `置顶 ${p.displayName}`}
                      aria-pressed={isPinned}
                      onClick={() => toggleProjectPinned(p.projectId)}
                    >
                      <span className="ph-kind-ico" aria-hidden="true">
                        {isFolder ? (
                          <WorkbenchIcon name="Folder" size={12.5} className="ph-folder-ico" />
                        ) : (
                          <GitBranch size={12.5} strokeWidth={1.6} className="ph-folder-ico" />
                        )}
                      </span>
                      <span className="ph-pin-ico" aria-hidden="true">
                        <Pin size={11.5} strokeWidth={1.65} fill={isPinned ? 'currentColor' : 'none'} />
                      </span>
                    </button>
                    <button type="button" className="pname" onClick={() => navigate(paths.project(p.projectId))}>
                      <span className="pn ell">{p.displayName}</span>
                    </button>
                    <button
                      type="button"
                      className="padd"
                      title={`${p.displayName} 设置`}
                      aria-label={`${p.displayName} 设置`}
                      onClick={() => navigate(paths.project(p.projectId, 'settings'))}
                    >
                      <Settings size={12} strokeWidth={1.6} />
                    </button>
                    <button
                      type="button"
                      className="padd"
                      title={`在 ${p.displayName} 新建线程`}
                      aria-label={`在 ${p.displayName} 新建线程`}
                      onClick={() => navigate(paths.newThread('project', p.projectId))}
                    >
                      <Plus size={13} strokeWidth={1.6} />
                    </button>
                  </div>
                  {open && threads.length > 0 && (
                    <div className="proj-threads">
                      {threads.slice(0, MAX_THREADS).map((t) => {
                        const taskInbox = inboxByTask.get(t.taskId);
                        const suppress = shouldSuppressWaitingApproval(qc, t, taskInbox);
                        const taskForMark = suppress ? { ...t, suppressWaitingApproval: true } : t;
                        const cs = childStatsFor(t);
                        const ownArmed: SessionMark = armedByTask.has(t.taskId) ? 'armed' : null;
                        const anyChildArmed: SessionMark = cs.localKids.some((c) => armedByTask.has(c.taskId)) ? 'armed' : null;
                        const ownMark = mergeSessionMarks(sessionMark(taskForMark, taskInbox, seenTasks), ownArmed);
                        const aggregatedMark = mergeSessionMarks(
                          rootSessionMark(taskForMark, allKnownTasks, inboxByTask, seenTasks),
                          ownArmed,
                          anyChildArmed,
                        );
                        const isParentOfViewingChild =
                          viewingParentId === t.taskId || (activeTaskId === t.taskId && !!activeChildDrawerId);
                        return (
                          <SidebarThreadItem
                            key={t.taskId}
                            task={t}
                            ownMark={ownMark}
                            aggregatedMark={aggregatedMark}
                            armedByTask={armedByTask}
                            active={activeTaskId === t.taskId}
                            childCount={cs.childCount}
                            childrenExpanded={!!expandedParents[t.taskId]}
                            hasActiveChild={isParentOfViewingChild}
                            onToggleChildren={() => toggleParentExpanded(t.taskId)}
                            localChildren={cs.localKids}
                            machines={boot.machines}
                            inboxByTask={inboxByTask}
                            seenTasks={seenTasks}
                            activeTaskId={activeTaskId}
                            activeChildDrawerId={activeChildDrawerId}
                            archiveArmed={armArchiveTaskId === t.taskId}
                            onArmArchive={() => setArmArchiveTaskId(t.taskId)}
                            onConfirmArchive={() => void handleArchiveTask(t)}
                          />
                        );
                      })}
                      {threads.length > MAX_THREADS && (
                        <button type="button" className="th-more" onClick={() => navigate(paths.project(p.projectId))}>
                          全部线程 →
                        </button>
                      )}
                    </div>
                  )}
                </div>
              );
            };

            const renderRootChatList = (items: TaskSummary[], isPinnedZone: boolean) => {
              if (items.length === 0) return null;
              return (
                <div className={`root-chats-list ${isPinnedZone ? 'is-pinned-chats' : ''}`}>
                  {items.slice(0, MAX_THREADS).map((t) => {
                    const cs = childStatsFor(t);
                    const ownArmed: SessionMark = armedByTask.has(t.taskId) ? 'armed' : null;
                    const anyChildArmed: SessionMark = cs.localKids.some((c) => armedByTask.has(c.taskId)) ? 'armed' : null;
                    const ownMark = mergeSessionMarks(sessionMark(t, inboxByTask.get(t.taskId), seenTasks), ownArmed);
                    const aggregatedMark = mergeSessionMarks(
                      rootSessionMark(t, allKnownTasks, inboxByTask, seenTasks),
                      ownArmed,
                      anyChildArmed,
                    );
                    const isParentOfViewingChild =
                      viewingParentId === t.taskId || (activeTaskId === t.taskId && !!activeChildDrawerId);
                    const isTaskPinned = Boolean(pinnedTasks[t.taskId]);
                    return (
                      <SidebarThreadItem
                        key={t.taskId}
                        task={t}
                        ownMark={ownMark}
                        aggregatedMark={aggregatedMark}
                        armedByTask={armedByTask}
                        active={activeTaskId === t.taskId}
                        childCount={cs.childCount}
                        childrenExpanded={!!expandedParents[t.taskId]}
                        hasActiveChild={isParentOfViewingChild}
                        onToggleChildren={() => toggleParentExpanded(t.taskId)}
                        localChildren={cs.localKids}
                        machines={boot.machines}
                        inboxByTask={inboxByTask}
                        seenTasks={seenTasks}
                        activeTaskId={activeTaskId}
                        activeChildDrawerId={activeChildDrawerId}
                        archiveArmed={armArchiveTaskId === t.taskId}
                        onArmArchive={() => setArmArchiveTaskId(t.taskId)}
                        onConfirmArchive={() => void handleArchiveTask(t)}
                        rootChat
                        pinned={isTaskPinned}
                        onTogglePin={() => toggleTaskPinned(t.taskId)}
                      />
                    );
                  })}
                </div>
              );
            };

            return (
              <>
                {pinnedVisibleProjects.map(renderProjectGroup)}
                {renderRootChatList(pinnedScratchThreads, true)}
                {unpinnedActiveProjects.map(renderProjectGroup)}
                {renderRootChatList(unpinnedScratchThreads, false)}
              </>
            );
          })()}
        </nav>
        <div className="sfoot">
          <WorkspaceFooterButton
            workspaceName={workspaceName}
            boot={boot}
            open={machinesOpen}
            onClick={() => setMachinesOpen(!machinesOpen)}
          />
          <button
            type="button"
            className={`ib ${settingsOpen || route.name === 'settings' ? 'on' : ''}`}
            title="设置 (⌘,)"
            aria-label="设置"
            onClick={() => openSettings()}
          >
            <Settings size={14} strokeWidth={1.6} />
          </button>
          <button
            type="button"
            className={`ib ${route.name === 'archived' ? 'on' : ''}`}
            title="已归档会话"
            aria-label="已归档会话"
            onClick={() => navigate(paths.archived())}
          >
            <WorkbenchIcon name="Archive" size={14} />
          </button>
        </div>
      </div>
    </aside>
  );
}
