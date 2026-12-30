import { Fragment, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, useSyncExternalStore, type ReactNode, type RefObject } from 'react';
import { useMutation, useQuery, useQueryClient, type QueryClient } from '@tanstack/react-query';
import { useCompanionIdentity } from '../components/CompanionIdentity';
import { WorkbenchIcon } from '../components/WorkbenchIcon';
import type {
  AttemptView,
  BoardMemberCursor,
  BootstrapResponse,
  ChildResultMeta,
  ChildTaskView,
  EventRecord,
  PendingInput,
  TaskSummary,
  TaskTimelineResponse,
} from '../generated/protocol';
import { ElicitationCard } from '../components/ElicitationCard';
import { HtmlSurfaceSelectionBar } from '../components/HtmlSurface';
import { MdLinkProvider } from '../components/Md';
import { isApprovalTerminal } from '../lib/approvalCache';
import { resolveActiveGenerationContextUsage } from '../lib/contextUsage';
import { htmlSurfaceStore } from '../lib/htmlSurface';
import { orbitUiStore } from '../lib/orbitUi';
import { getAttemptRawSyncController, hydrateAttemptRawUntilEvent, useMdLinkRecommendedSshHost } from '../hooks/queries';
import { api, errMsg } from '../lib/api';
import { HISTORICAL_RAW_CONCURRENCY, TIMELINE_INLINE_RECENT_TURNS } from '../lib/attemptStream';
import { PA_PROJECT_ID, hhmm, indexInboxByTask, isAttemptLive, isTaskBusy, taskTitle } from '../lib/format';
import { collectProjectMachineRoots } from '../lib/fileLinks';
import { localCalendarDayKey, unresolvedInputRefsKey, type TimelineQuoteIndex } from '../lib/humanPromptBlocks';
import { isPreview } from '../preview/mode';
import { resolveSessionFileContext } from '../lib/ide';
import { formatMCPNamesCSV, parseMCPNamesCSV, resolveMachineAvailableMCPs } from '../lib/mcp';
import { navigate, paths } from '../lib/router';
import {
  isSilentBackgroundWakeupTurn,
  parseBusWakePrompt,
  partitionStandaloneChildReceipts,
} from '../lib/wakeup';
import { useResting, toast, useWorkbenchStore } from '../store/useWorkbenchStore';
import { Composer, type SessionComposerProps } from './Composer';
import { Minimap } from './Minimap';
import { QueueBubbles } from './QueueBubbles';
import {
  DateDividerBar,
  FoldDividerBar,
  HumanBubbleInner,
  PureUiSubmissionRail,
  SelectionQuotePopover,
  SilentPatrolGroup,
  buildTimelineQuoteIndex,
  collectAttemptReplyMeta,
  computeTimelineDateDividers,
  isPureUiSubmissionMessage,
  parseFoldDivider,
  resolveVisibleAttemptEndTs,
  type FoldDividerInfo,
} from './TimelineContextBars';
import { ChildReceiptCommRail, HiddenVoicePrewarmRawLoader, InboundCommRail, Turn, WakeupRail, hasVoicePrewarmVisibleEvidence, isEmptyVoicePrewarmAttempt } from './Turn';
import { WorkerStream } from './WorkerStream';
import { ScrollToBottomPill } from './ScrollToBottomPill';
import { useLiveSayPacer } from './liveSayPacer';
import { SessionTypingSlot } from './SessionTypingSlot';
import { useSessionScrollMemory } from './useSessionScrollMemory';
import { extractBusReplyCandidates } from './VoiceCallControls';
import { voiceCallController, type VoiceReplyCandidate } from '../lib/voiceCall';

export function LoadingConversation({ task, boot, worker, inDrawer = false }: {
  task: TaskSummary | ChildTaskView;
  boot: BootstrapResponse;
  worker?: string;
  inDrawer?: boolean;
}) {
  return (
    <div className={`sess-body ${inDrawer ? 'in-drawer' : ''}`} aria-busy="true">
      <div className="stage"><div className="empty">载入对话…</div></div>
      {worker ? (
        <div className="arch-readonly-bar" role="status" aria-label="原生子代理只读提示">
          <span className="arch-readonly-msg">
            正在只读查看底层内置成员 @{worker}，如需继续交互请返回主会话或打开 Orbit 子会话
          </span>
        </div>
      ) : !task.archivedAt ? (
        <Composer task={task} editing={null} onEditDone={() => {}}
          machines={boot.machines} projects={boot.projects} inDrawer={inDrawer} waitingForTimeline />
      ) : null}
    </div>
  );
}

/**
 * Schedules historical `/api/attempts/:id/raw` hydration in bounded reverse-chronological order
 * (newest -> oldest, max 2 concurrent requests, viewport-proximate turns prioritized) so opening a
 * 30+ turn session never saturates the browser connection pool ahead of the active bottom viewport,
 * while still hydrating 100% of historical prose without folding.
 */
function useEnabledAttemptRawSet(
  qc: QueryClient,
  taskId: string,
  attempts: readonly AttemptView[],
  stageRef: RefObject<HTMLDivElement | null>,
  tlRef: RefObject<HTMLDivElement | null>,
): ReadonlySet<string> {
  const hasAttempts = attempts.length > 0;
  const hasOffscreenHistory = attempts.length > TIMELINE_INLINE_RECENT_TURNS;
  const [nearIds, setNearIds] = useState<ReadonlySet<string>>(() => new Set());
  const [, setCacheRev] = useState(0);
  const allHistoricalSettledRef = useRef(false);

  const attemptIdSet = useMemo(() => new Set(attempts.map((a) => a.attemptId)), [attempts]);
  const attemptIdsRef = useRef(attemptIdSet);
  attemptIdsRef.current = attemptIdSet;

  useEffect(() => {
    setNearIds((prev) => (prev.size === 0 ? prev : new Set()));
  }, [taskId]);

  useEffect(() => {
    if (!hasOffscreenHistory || typeof IntersectionObserver !== 'function') return;
    const container = tlRef.current;
    if (!container) return;
    const visible = new Set<string>();
    const io = new IntersectionObserver(
      (entries) => {
        let changed = false;
        for (const entry of entries) {
          const id = (entry.target as HTMLElement).dataset?.attemptId;
          if (!id) continue;
          if (entry.isIntersecting) {
            if (!visible.has(id)) {
              visible.add(id);
              changed = true;
            }
          } else if (visible.delete(id)) {
            changed = true;
          }
        }
        if (changed) {
          setNearIds(new Set(visible));
        }
      },
      { root: stageRef.current, rootMargin: '1200px 0px' },
    );
    const nodes = container.querySelectorAll<HTMLElement>('[data-attempt-id]');
    nodes.forEach((node) => io.observe(node));
    return () => io.disconnect();
  }, [hasOffscreenHistory, taskId, attempts.length, stageRef, tlRef]);

  useEffect(() => {
    if (!hasAttempts) return;
    const sync = getAttemptRawSyncController(qc);
    const bump = () => setCacheRev((n) => n + 1);
    const unsubSync = sync.subscribe((aid) => {
      if (!aid || attemptIdsRef.current.has(aid)) {
        bump();
      }
    });
    const unsubCache = qc.getQueryCache().subscribe((ev) => {
      const key = ev.query?.queryKey;
      if (!Array.isArray(key) || key[0] !== 'attempt-raw') return;
      const aid = typeof key[1] === 'string' ? key[1] : '';
      if (!aid || !attemptIdsRef.current.has(aid)) return;
      if (ev.type === 'removed') {
        bump();
        return;
      }
      if (ev.type !== 'updated') return;
      if (ev.query?.state?.data === undefined) {
        bump();
        return;
      }
      const isManualSetData = Boolean((ev as { action?: { manual?: boolean } }).action?.manual);
      if (isManualSetData && sync.hasState(aid)) {
        return;
      }
      if (ev.query?.state?.fetchStatus === 'idle' && !allHistoricalSettledRef.current) {
        bump();
      }
    });
    return () => {
      unsubSync();
      unsubCache();
    };
  }, [hasAttempts, qc]);

  const sync = getAttemptRawSyncController(qc);
  const enabled = new Set<string>();
  if (!hasAttempts) {
    allHistoricalSettledRef.current = true;
    return enabled;
  }

  const tailStart = Math.max(0, attempts.length - TIMELINE_INLINE_RECENT_TURNS);
  let activeFetches = 0;
  let historicalUnsettledCount = 0;

  const isTerminalSettled = (aid: string, st: ReturnType<QueryClient['getQueryState']>): boolean => {
    if (st?.fetchStatus === 'idle' && (sync.isFailedCurrentGen(aid) || (st?.status === 'error' && !sync.hasState(aid)))) {
      return true;
    }
    if (st?.data === undefined) return false;
    return sync.isCaughtUp(aid) || !sync.hasState(aid);
  };

  for (let i = 0; i < attempts.length; i++) {
    const a = attempts[i];
    const aid = a.attemptId;
    const st = qc.getQueryState(['attempt-raw', aid]);
    if (isAttemptLive(a.state)) {
      enabled.add(aid);
      if (st?.fetchStatus === 'fetching') {
        activeFetches++;
      }
      continue;
    }
    if (isTerminalSettled(aid, st)) {
      continue;
    }
    historicalUnsettledCount++;
    if (st?.fetchStatus === 'fetching') {
      enabled.add(aid);
      activeFetches++;
    }
  }

  if (activeFetches < HISTORICAL_RAW_CONCURRENCY) {
    for (let i = attempts.length - 1; i >= tailStart && activeFetches < HISTORICAL_RAW_CONCURRENCY; i--) {
      const a = attempts[i];
      const aid = a.attemptId;
      if (isAttemptLive(a.state) || enabled.has(aid)) continue;
      const st = qc.getQueryState(['attempt-raw', aid]);
      if (isTerminalSettled(aid, st)) continue;
      enabled.add(aid);
      activeFetches++;
    }
    for (const wantNear of [true, false]) {
      for (let i = tailStart - 1; i >= 0 && activeFetches < HISTORICAL_RAW_CONCURRENCY; i--) {
        const a = attempts[i];
        const aid = a.attemptId;
        if (isAttemptLive(a.state) || enabled.has(aid)) continue;
        if (nearIds.has(aid) !== wantNear) continue;
        const st = qc.getQueryState(['attempt-raw', aid]);
        if (isTerminalSettled(aid, st)) continue;
        enabled.add(aid);
        activeFetches++;
      }
    }
  }

  allHistoricalSettledRef.current = historicalUnsettledCount === 0;
  return enabled;
}

/**
 * Reusable live conversation stream + composer shared between the full SessionPage,
 * the split ChildSessionDrawer, the infinite Hebi8 conversation, and the split ReviewOverlay.
 */
export function SessionConversation({
  taskId,
  tl,
  displayOnly = false,
  boot,
  worker,
  drilledMember,
  compact = false,
  inDrawer = false,
  childrenList,
  nativeMembers,
  siblingChildren,
  extraTasks,
  activeChildId,
  activeNativeMember,
  emptySlot,
  onOpenReview,
  onOpenFoldNode,
  onOpenChild,
  onOpenNativeMember,
  inspectedAttemptId,
  onInspectRun,
  onTypingStatusChange,
}: {
  taskId: string;
  tl: TaskTimelineResponse;
  displayOnly?: boolean;
  boot?: BootstrapResponse;
  worker?: string;
  drilledMember?: BoardMemberCursor;
  compact?: boolean;
  inDrawer?: boolean;
  childrenList?: ChildTaskView[];
  nativeMembers?: BoardMemberCursor[];
  siblingChildren?: ChildTaskView[];
  extraTasks?: TaskSummary[];
  activeChildId?: string;
  activeNativeMember?: string;
  emptySlot?: ReactNode;
  onOpenReview?: () => void;
  onOpenFoldNode?: (nodeId: string) => void;
  onOpenChild?: (childTaskId: string) => void;
  onOpenNativeMember?: (member: BoardMemberCursor) => void;
  inspectedAttemptId?: string | null;
  onInspectRun?: (attemptId: string) => void;
  onTypingStatusChange?: (status: string | null) => void;
}) {
  const qc = useQueryClient();
  const companion = useCompanionIdentity(boot);
  const resting = useResting();
  const remember = useWorkbenchStore((s) => s.rememberPrompt);
  const [editing, setEditing] = useState<PendingInput | null>(null);
  const sessBodyRef = useRef<HTMLDivElement | null>(null);
  const stageRef = useRef<HTMLDivElement | null>(null);
  const tlRef = useRef<HTMLDivElement | null>(null);
  const composingRef = useRef(false);
  const lastTypedAtRef = useRef(0);
  const enabledRawIds = useEnabledAttemptRawSet(qc, taskId, tl.attempts, stageRef, tlRef);
  const { onScroll, showScrollToBottom, hasNewReplies, scrollToBottom } = useSessionScrollMemory({
    taskId,
    worker,
    stageRef,
    tlRef,
    attemptCount: tl.attempts.length,
    humanSubscribed: tl.task.humanSubscribed,
    humanUnread: tl.task.humanUnread,
    humanNotifySeq: tl.task.humanNotifySeq,
    remoteSeenEventSeq: tl.task.seenEventSeq,
    remoteSeenEventId: tl.task.seenEventId,
    displayOnly,
    compact,
  });

  const showScrollToBottomRef = useRef(showScrollToBottom);
  showScrollToBottomRef.current = showScrollToBottom;
  const editingRef = useRef(editing);
  editingRef.current = editing;
  const displayOnlyRef = useRef(displayOnly);
  displayOnlyRef.current = displayOnly;

  const latestAttemptId = tl.attempts[tl.attempts.length - 1]?.attemptId;
  useLayoutEffect(() => {
    htmlSurfaceStore.setTaskLatestAttempt(taskId, latestAttemptId);
  }, [taskId, latestAttemptId]);

  useLayoutEffect(() => {
    if (inDrawer || compact || worker) return;
    const unregister = htmlSurfaceStore.registerForegroundGate(taskId, () => {
      const isForeground =
        !displayOnlyRef.current &&
        (typeof document === 'undefined' || document.visibilityState === 'visible');
      const atBottom = !showScrollToBottomRef.current;
      let composerBusy = editingRef.current !== null || composingRef.current;
      if (!composerBusy && typeof document !== 'undefined') {
        const active = document.activeElement;
        const cwrap = sessBodyRef.current?.querySelector('.cwrap');
        if (active && cwrap?.contains(active) && active.tagName === 'TEXTAREA') {
          const ta = active as HTMLTextAreaElement;
          if (ta.value.trim().length > 0 || Date.now() - lastTypedAtRef.current < 2000) {
            composerBusy = true;
          }
        }
      }
      return { isForeground, atBottom, composerBusy };
    });
    const onVisChange = () => {
      if (typeof document !== 'undefined' && document.visibilityState !== 'visible') {
        htmlSurfaceStore.clearLiveEventIdsForTask(taskId);
      }
    };
    if (typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', onVisChange);
    }
    return () => {
      if (typeof document !== 'undefined') {
        document.removeEventListener('visibilitychange', onVisChange);
      }
      unregister();
    };
  }, [taskId, inDrawer, compact, worker]);

  const effectiveComposerTopSlot = useCallback<NonNullable<SessionComposerProps['topSlot']>>(
    (appendDraft) =>
      !inDrawer && !compact && !worker ? (
        <HtmlSurfaceSelectionBar taskId={taskId} appendDraft={appendDraft} />
      ) : null,
    [inDrawer, compact, worker, taskId],
  );

  const restoreMut = useMutation({
    mutationFn: () => api.unarchiveTask(taskId),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ['task-timeline', taskId] });
      void qc.invalidateQueries({ queryKey: ['archived-tasks'] });
      void qc.invalidateQueries({ queryKey: ['all-tasks'] });
      void qc.invalidateQueries({ queryKey: ['bootstrap'] });
      void qc.invalidateQueries({ queryKey: ['global-artifacts'] });
      if (tl.task.projectId) {
        void qc.invalidateQueries({ queryKey: ['project-tasks', tl.task.projectId] });
      }
      toast('会话已恢复，现在可以继续对话');
    },
    onError: (e) => toast(errMsg(e), 'err'),
  });

  useEffect(() => {
    setEditing(null);
  }, [taskId]);

  useEffect(() => {
    if (displayOnly) return;
    for (const pi of tl.pendingInputs) {
      if (!pi.inputId.startsWith('optimistic-')) remember(`inp:${pi.inputId}`, pi.body);
    }
  }, [tl.pendingInputs, remember, displayOnly]);

  const task = tl.task;
  const lastAttempt = tl.attempts[tl.attempts.length - 1];
  const project = boot?.projects.find((p) => p.projectId === task.projectId);
  const anchorMachineId = project
    ? project.anchors[task.requiredCapability || project.defaultCapability]?.machine
    : undefined;
  const composerMachineId =
    lastAttempt?.machineId ||
    (anchorMachineId && boot?.machines?.some((m) => m.machineId === anchorMachineId) ? anchorMachineId : undefined) ||
    (boot?.setup?.activeDutyMachineId && boot?.machines?.some((m) => m.machineId === boot.setup?.activeDutyMachineId)
      ? boot.setup.activeDutyMachineId
      : undefined);
  const composerAvailableMcps = useMemo(
    () => resolveMachineAvailableMCPs(boot?.machines, composerMachineId),
    [boot?.machines, composerMachineId],
  );
  const activeAttempt = task.activeAttemptId
    ? tl.attempts.find((a) => a.attemptId === task.activeAttemptId)
    : undefined;

  const orbitUiChannelStateRef = useRef({
    busy: false,
    canInjectInTurn: true,
    readOnly: false,
    projectId: '',
    parentTaskId: undefined as string | undefined,
  });
  const persistedMcpsCsv = formatMCPNamesCSV(parseMCPNamesCSV(tl.runtimeConfig?.mcps));
  const runningMcpsCsv = activeAttempt ? formatMCPNamesCSV(activeAttempt.mcps ?? []) : persistedMcpsCsv;
  const taskBusyNow = isTaskBusy(task);
  orbitUiChannelStateRef.current = {
    busy: taskBusyNow,
    canInjectInTurn: !(taskBusyNow && persistedMcpsCsv !== runningMcpsCsv),
    readOnly: Boolean(displayOnly || worker || task.archivedAt),
    projectId: task.projectId,
    parentTaskId: task.parentTaskId,
  };

  useLayoutEffect(() => {
    return orbitUiStore.bindTaskChannel(taskId, {
      isBusy: () => orbitUiChannelStateRef.current.busy,
      canInjectInTurn: () => orbitUiChannelStateRef.current.canInjectInTurn,
      isReadOnly: () => orbitUiChannelStateRef.current.readOnly,
      onDelivered: () => {
        void qc.invalidateQueries({ queryKey: ['task-timeline', taskId] });
        void qc.invalidateQueries({ queryKey: ['all-tasks'] });
        void qc.invalidateQueries({ queryKey: ['bootstrap'] });
        const { projectId, parentTaskId } = orbitUiChannelStateRef.current;
        if (projectId === PA_PROJECT_ID) {
          void qc.invalidateQueries({ queryKey: ['hebi8-main'] });
          void qc.invalidateQueries({ queryKey: ['hebi8-inbox'] });
        }
        if (parentTaskId) {
          void qc.invalidateQueries({ queryKey: ['task-children', parentTaskId] });
        }
      },
    });
  }, [taskId, qc]);

  const sessionFileCtx = useMemo(() => {
    const resolved = resolveSessionFileContext({
      task,
      attempt: lastAttempt,
      deliveries: tl.deliveries,
      project,
      machines: boot?.machines,
      runtimeConfig: tl.runtimeConfig,
      activeDutyMachineId: boot?.setup?.activeDutyMachineId,
    });
    const effectiveMachineId = (worker && drilledMember?.machineId) || resolved.machineId;
    const workerMachineDiffers = Boolean(worker && drilledMember?.machineId && drilledMember.machineId !== resolved.machineId);
    const projectRoots = workerMachineDiffers ? [] : collectProjectMachineRoots(project, effectiveMachineId);
    const worktreePath = workerMachineDiffers ? undefined : resolved.worktreePath;
    return {
      machineId: effectiveMachineId,
      worktreePath,
      workspaceRoot: worktreePath || projectRoots[0] || undefined,
      projectRoots,
      ideScheme: resolved.ideScheme,
    };
  }, [
    task,
    lastAttempt,
    tl.deliveries,
    tl.runtimeConfig,
    project,
    boot?.machines,
    boot?.setup?.activeDutyMachineId,
    worker,
    drilledMember?.machineId,
  ]);
  const recommendedSshHost = useMdLinkRecommendedSshHost(
    sessionFileCtx.machineId,
    boot?.machines,
    true,
    boot?.setup?.currentMachineId,
  );
  const needsVerifyAttemptId = !task.activeAttemptId && lastAttempt?.state === 'needs_verification' ? lastAttempt.attemptId : undefined;
  const pendingInputs = [...tl.pendingInputs].sort((a, b) => a.position - b.position || a.createdAt - b.createdAt);
  const activeElicitations = useMemo(
    () =>
      tl.approvals
        .filter((a) => a.kind === 'acp_elicitation' && !isApprovalTerminal(a.state))
        .sort((a, b) => a.createdAt - b.createdAt),
    [tl.approvals],
  );
  const openAnnotations = useMemo(() => tl.annotations.filter((a) => a.status === 'open'), [tl.annotations]);
  const inboxByTask = useMemo(() => indexInboxByTask(boot?.openInboxItems ?? []), [boot?.openInboxItems]);

  const mergedAllTasks = useMemo(() => {
    const map = new Map<string, TaskSummary>();
    for (const t of extraTasks ?? []) map.set(t.taskId, t);
    for (const t of boot?.activeTasks ?? []) map.set(t.taskId, t);
    return [...map.values()];
  }, [extraTasks, boot?.activeTasks]);

  const effectiveSiblings = useMemo(() => siblingChildren ?? tl.siblingChildren ?? [], [siblingChildren, tl.siblingChildren]);
  const resolveTaskTitle = useCallback(
    (id: string) => {
      const sib = effectiveSiblings.find((c) => c.taskId === id);
      if (sib) return taskTitle(sib);
      if (tl.parentSummary?.taskId === id) return tl.parentSummary.title;
      const ch = (childrenList ?? tl.children ?? []).find((c) => c.taskId === id);
      if (ch) return taskTitle(ch);
      const act = boot?.activeTasks?.find((t) => t.taskId === id);
      if (act) return taskTitle(act);
      return id;
    },
    [effectiveSiblings, tl.parentSummary, tl.children, childrenList, boot?.activeTasks],
  );

  const handleOpenDelegatedTask = useCallback(
    (targetId: string) => {
      if (inDrawer && onOpenChild && effectiveSiblings.some((c) => c.taskId === targetId)) {
        onOpenChild(targetId);
        return;
      }
      navigate(paths.session(targetId));
    },
    [inDrawer, onOpenChild, effectiveSiblings],
  );

  const { foldDividersByAttemptId, orphanFoldDividers } = useMemo(() => {
    const byId = new Map<string, FoldDividerInfo[]>();
    const attemptNoToId = new Map<number, string>();
    for (const a of tl.attempts) {
      attemptNoToId.set(a.attemptNo, a.attemptId);
    }
    const orphans: FoldDividerInfo[] = [];
    for (const ev of tl.events) {
      const info = parseFoldDivider(ev);
      if (!info) continue;
      let targetId = info.endAttemptId;
      if ((!targetId || !tl.attempts.some((a) => a.attemptId === targetId)) && info.endAttemptNo > 0) {
        targetId = attemptNoToId.get(info.endAttemptNo) ?? '';
      }
      if (targetId) {
        const list = byId.get(targetId) ?? [];
        list.push(info);
        byId.set(targetId, list);
      } else {
        orphans.push(info);
      }
    }
    return { foldDividersByAttemptId: byId, orphanFoldDividers: orphans };
  }, [tl.events, tl.attempts]);

  const effectiveContextUsage = useMemo(() => resolveActiveGenerationContextUsage(tl), [tl]);
  const [jumpFallbacks, setJumpFallbacks] = useState<Record<string, string>>({});

  const voiceCallSnap = useSyncExternalStore(
    voiceCallController.subscribe,
    voiceCallController.getSnapshot,
  );
  const voiceCallActiveHere = voiceCallSnap.active && voiceCallSnap.taskId === taskId;
  const tlRefLatest = useRef(tl);
  tlRefLatest.current = tl;

  const { hiddenSayEventIds, isPacingSay, tailRawRev, paceRev } = useLiveSayPacer({
    taskId,
    tl,
    qc,
  });
  const [voiceRawRev, setVoiceRawRev] = useState(0);

  const collectBusReplies = useCallback(
    (includePacedHidden: boolean): VoiceReplyCandidate[] => {
      const cur = tlRefLatest.current;
      const hidden = includePacedHidden ? undefined : hiddenSayEventIds;
      const allEvents: EventRecord[] = [...cur.events];
      for (const att of cur.attempts) {
        const cached =
          qc.getQueryData<EventRecord[]>(['attempt-raw', att.attemptId]) ??
          cur.recentAttemptRaw?.[att.attemptId];
        if (cached && cached.length > 0) {
          allEvents.push(...cached);
        }
      }
      const filtered =
        hidden && hidden.size > 0
          ? allEvents.filter(
              (ev) =>
                !(
                  ev.kind === 'acp.message_batch' &&
                  ev.payload?.source === 'bus_say' &&
                  ev.eventId &&
                  hidden.has(ev.eventId)
                ),
            )
          : allEvents;
      return extractBusReplyCandidates(filtered);
    },
    [qc, hiddenSayEventIds],
  );

  const collectCurrentBusReplies = useCallback(() => collectBusReplies(false), [collectBusReplies]);

  const getCurrentVoiceBaselineSeq = useCallback((): number => {
    const cur = tlRefLatest.current;
    let maxSeq = cur.snapshotSeq ?? 0;
    for (const ev of cur.events) {
      if (ev.seq > maxSeq) maxSeq = ev.seq;
    }
    for (const r of collectBusReplies(true)) {
      if (r.seq > maxSeq) maxSeq = r.seq;
    }
    return maxSeq;
  }, [collectBusReplies]);

  useEffect(() => {
    if (!voiceCallActiveHere || displayOnly) return;
    return qc.getQueryCache().subscribe((ev) => {
      if (ev.type !== 'updated' && ev.type !== 'removed') return;
      const key = ev.query?.queryKey;
      if (!Array.isArray(key) || key[0] !== 'attempt-raw') return;
      const aid = typeof key[1] === 'string' ? key[1] : '';
      if (!aid) return;
      const attempts = tlRefLatest.current.attempts;
      const tailId = attempts[attempts.length - 1]?.attemptId;
      // Tail attempt raw updates already bump `tailRawRev` inside `useLiveSayPacer`;
      // bump `voiceRawRev` for non-tail attempt updates so `observeBusReplies` always runs post-render.
      if (aid !== tailId && attempts.some((a) => a.attemptId === aid)) {
        setVoiceRawRev((n) => n + 1);
      }
    });
  }, [voiceCallActiveHere, displayOnly, qc]);

  useEffect(() => {
    if (!voiceCallActiveHere || displayOnly) return;
    voiceCallController.observeBusReplies(taskId, collectCurrentBusReplies());
  }, [voiceCallActiveHere, displayOnly, taskId, tl.events, tl.attempts, tl.recentAttemptRaw, collectCurrentBusReplies, tailRawRev, paceRev, voiceRawRev]);

  useEffect(() => {
    setJumpFallbacks({});
  }, [taskId]);

  const flashAndScrollElement = useCallback((el: HTMLElement) => {
    el.scrollIntoView({ behavior: 'smooth', block: 'center' });
    el.classList.add('is-anchor-flash');
    window.setTimeout(() => el.classList.remove('is-anchor-flash'), 1800);
  }, []);

  const findAnchorNode = useCallback((targetRef: string): HTMLElement | null => {
    const root = tlRef.current;
    if (!root || !targetRef) return null;
    for (const node of root.querySelectorAll<HTMLElement>('[data-event-id]')) {
      if (node.dataset.eventId === targetRef) return node;
      const allIds = node.dataset.eventIds;
      if (allIds && allIds.split(' ').includes(targetRef)) return node;
    }
    for (const node of root.querySelectorAll<HTMLElement>('[data-read-anchor]')) {
      if (node.dataset.readAnchor === targetRef) return node;
    }
    for (const node of root.querySelectorAll<HTMLElement>('[data-input-id]')) {
      if (node.dataset.inputId === targetRef || node.dataset.inputIds?.split(' ').includes(targetRef)) return node;
    }
    for (const node of root.querySelectorAll<HTMLElement>('[data-pending-input-id]')) {
      if (node.dataset.pendingInputId === targetRef) return node;
    }
    for (const node of root.querySelectorAll<HTMLElement>('[data-msg-id]')) {
      if (node.dataset.msgId === targetRef) return node;
    }
    for (const node of root.querySelectorAll<HTMLElement>('[data-attempt-id]')) {
      if (node.dataset.attemptId === targetRef) {
        return node.querySelector<HTMLElement>('.it.u, .it.ui-submit-rail, details.wakeup-rail, details.comm-in') ?? node;
      }
    }
    return null;
  }, []);

  const quoteIndexRef = useRef<TimelineQuoteIndex | undefined>(undefined);

  const handleJumpToAnchor = useCallback(
    async (targetRef: string, fromEventId: string) => {
      const ref = targetRef.trim();
      if (!ref) return;
      const clearFallback = () =>
        setJumpFallbacks((prev) => {
          if (!prev[fromEventId]) return prev;
          const next = { ...prev };
          delete next[fromEventId];
          return next;
        });

      const resolveDomTarget = (candidate: string): HTMLElement | null => {
        const direct = findAnchorNode(candidate);
        if (direct) return direct;
        const mapped = quoteIndexRef.current?.byRef.get(candidate)?.anchorId;
        return mapped && mapped !== candidate ? findAnchorNode(mapped) : null;
      };

      const existing = resolveDomTarget(ref);
      if (existing) {
        clearFallback();
        flashAndScrollElement(existing);
        return;
      }

      const rawEventRef = ref.endsWith('~detail') ? ref.slice(0, -'~detail'.length) : ref;
      // On-demand paginated history hydration via shared AttemptRawSyncController (read-only, merges with WS frames).
      for (const att of [...tl.attempts].reverse()) {
        try {
          const matchedEv = await hydrateAttemptRawUntilEvent(qc, att.attemptId, rawEventRef, {
            live: isAttemptLive(att.state),
          });
          if (matchedEv) {
            for (let frame = 0; frame < 4; frame++) {
              await new Promise<void>((resolve) => {
                if (typeof window !== 'undefined' && typeof window.requestAnimationFrame === 'function') {
                  window.requestAnimationFrame(() => resolve());
                } else {
                  window.setTimeout(resolve, 0);
                }
              });
              const hydrated = resolveDomTarget(ref) ?? (rawEventRef !== ref ? findAnchorNode(rawEventRef) : null);
              if (hydrated) {
                clearFallback();
                flashAndScrollElement(hydrated);
                return;
              }
            }
            const rawText = typeof matchedEv.payload?.text === 'string' ? matchedEv.payload.text : '';
            const excerpt = rawText.replace(/\s+/g, ' ').trim().slice(0, 140);
            setJumpFallbacks((prev) => ({
              ...prev,
              [fromEventId]: excerpt || `已定位历史事件 (${ref})`,
            }));
            return;
          }
        } catch {
          // continue probing older attempts or bus peek fallback
        }
      }

      // Read-only Bus direct message peek (peek=true, zero mark-read, zero send).
      try {
        const peek = await api.peekBusMessages({ mailboxId: `task:${taskId}`, msgId: ref });
        const msg = peek.messages.find((m) => m.msgId === ref) ?? peek.messages[0];
        if (msg) {
          const excerpt = msg.body.replace(/\s+/g, ' ').trim().slice(0, 140);
          setJumpFallbacks((prev) => ({
            ...prev,
            [fromEventId]: `${msg.fromMailboxId}: ${excerpt || '（空消息）'}`,
          }));
          return;
        }
      } catch {
        // fall through to generic summary
      }

      setJumpFallbacks((prev) => ({
        ...prev,
        [fromEventId]: `原消息 (${ref}) 当前不在可见页面内`,
      }));
    },
    [findAnchorNode, flashAndScrollElement, qc, taskId, tl.attempts],
  );

  const { standaloneReceiptsBeforeAttemptId, tailStandaloneReceipts } = useMemo(
    () => partitionStandaloneChildReceipts(task.projectId, tl.attempts, tl.events),
    [task.projectId, tl.attempts, tl.events],
  );

  const isPA = task.projectId === PA_PROJECT_ID;
  const hasFoldableWakeups = useMemo(
    () =>
      isPA ||
      tl.pendingInputs.some((p) => p.payload?.voiceMode === true) ||
      tl.attempts.some(
        (a) => a.turnPresenceMode === 'subscribed_wakeup' || a.triggerKind === 'voice_prewarm',
      ),
    [isPA, tl.pendingInputs, tl.attempts],
  );
  const [paRawCacheRev, setPaRawCacheRev] = useState(0);
  const [expandedPatrolKeys, setExpandedPatrolKeys] = useState<ReadonlySet<string>>(() => new Set());
  const [pendingJumpAttemptId, setPendingJumpAttemptId] = useState<string | null>(null);
  const attemptIdsForPA = useMemo(() => new Set(tl.attempts.map((a) => a.attemptId)), [tl.attempts]);

  useEffect(() => {
    setExpandedPatrolKeys((prev) => (prev.size === 0 ? prev : new Set()));
    setPendingJumpAttemptId(null);
  }, [taskId]);

  useEffect(() => {
    if (!hasFoldableWakeups || tl.attempts.length === 0) return;
    const sync = getAttemptRawSyncController(qc);
    const bump = () => setPaRawCacheRev((n) => n + 1);
    const unsubSync = sync.subscribe((aid) => {
      if (!aid || attemptIdsForPA.has(aid)) {
        bump();
      }
    });
    const unsubCache = qc.getQueryCache().subscribe((ev) => {
      const key = ev.query?.queryKey;
      if (!Array.isArray(key) || key[0] !== 'attempt-raw') return;
      const aid = typeof key[1] === 'string' ? key[1] : '';
      if (!aid || !attemptIdsForPA.has(aid)) return;
      if (ev.type === 'updated' || ev.type === 'removed') {
        bump();
      }
    });
    return () => {
      unsubSync();
      unsubCache();
    };
  }, [hasFoldableWakeups, qc, attemptIdsForPA, tl.attempts.length]);

  const { timelineEntries, patrolGroupByAttemptId, hiddenAttemptIds, hiddenVoicePrewarmProbes, extraTailReceipts } = useMemo(() => {
    type ReceiptItem = {
      key: string;
      createdAt: number;
      meta: ChildResultMeta;
      fullBody: string;
    };
    type Entry =
      | {
          kind: 'turn';
          key: string;
          attempt: AttemptView;
          index: number;
          beforeReceipts: ReceiptItem[];
          afterDividers: FoldDividerInfo[];
        }
      | {
          kind: 'silentPatrol';
          key: string;
          items: { attempt: AttemptView; index: number }[];
          beforeReceipts: ReceiptItem[];
          afterDividers: FoldDividerInfo[];
        };

    const sync = getAttemptRawSyncController(qc);
    const isAttemptRawComplete = (aid: string): boolean => {
      // Never allow collapsing while a fetch is still committing its merged result or failed,
      // nor before terminal raw pagination is provably settled.
      const qState = qc.getQueryState(['attempt-raw', aid]);
      if (qState?.fetchStatus === 'fetching' || qState?.status === 'error') {
        return false;
      }
      if (sync.hasState(aid)) {
        return sync.isSettled(aid);
      }
      if (tl.attemptRawComplete && aid in tl.attemptRawComplete) {
        return tl.attemptRawComplete[aid] === true;
      }
      return false;
    };

    const entries: Entry[] = [];
    const groupByAttempt = new Map<string, string>();
    const hiddenIds = new Set<string>();
    const rawProbes: AttemptView[] = [];
    let carriedBeforeReceipts: ReceiptItem[] = [];
    let currentPatrol: Extract<Entry, { kind: 'silentPatrol' }> | null = null;
    const flushPatrol = () => {
      if (currentPatrol) {
        for (const item of currentPatrol.items) {
          groupByAttempt.set(item.attempt.attemptId, currentPatrol.key);
        }
        entries.push(currentPatrol);
        currentPatrol = null;
      }
    };

    for (let i = 0; i < tl.attempts.length; i++) {
      const a = tl.attempts[i];
      const ownBeforeReceipts = standaloneReceiptsBeforeAttemptId.get(a.attemptId) ?? [];
      const beforeReceipts = carriedBeforeReceipts.length > 0
        ? [...carriedBeforeReceipts, ...ownBeforeReceipts]
        : ownBeforeReceipts;
      const afterDividers = foldDividersByAttemptId.get(a.attemptId) ?? [];

      const cachedRawForAttempt =
        a.triggerKind === 'voice_prewarm' || isPA || a.turnPresenceMode === 'subscribed_wakeup'
          ? qc.getQueryData<EventRecord[]>(['attempt-raw', a.attemptId]) ?? tl.recentAttemptRaw?.[a.attemptId]
          : undefined;
      if (a.triggerKind === 'voice_prewarm') {
        const prewarmLive = isAttemptLive(a.state);
        const prewarmRawComplete = !prewarmLive && isAttemptRawComplete(a.attemptId);
        const confirmedEmpty = isEmptyVoicePrewarmAttempt(a, tl, cachedRawForAttempt, prewarmRawComplete);
        const pendingRawHydration =
          !prewarmLive && !prewarmRawComplete && !hasVoicePrewarmVisibleEvidence(a, tl, cachedRawForAttempt);
        if (confirmedEmpty || pendingRawHydration) {
          hiddenIds.add(a.attemptId);
          if (prewarmLive || pendingRawHydration) {
            rawProbes.push(a);
          }
          carriedBeforeReceipts = beforeReceipts;
          if (afterDividers.length > 0 && entries.length > 0) {
            entries[entries.length - 1].afterDividers = [
              ...entries[entries.length - 1].afterDividers,
              ...afterDividers,
            ];
          }
          continue;
        }
      }
      carriedBeforeReceipts = [];

      const hasBeforeBarrier = beforeReceipts.length > 0;
      const canFoldSilent = isPA || a.turnPresenceMode === 'subscribed_wakeup';
      const cachedRaw = canFoldSilent ? cachedRawForAttempt : undefined;
      const rawComplete = canFoldSilent ? isAttemptRawComplete(a.attemptId) : false;
      const isSilent = canFoldSilent && isSilentBackgroundWakeupTurn(a, tl, cachedRaw, rawComplete);

      if (isSilent) {
        if (hasBeforeBarrier) {
          flushPatrol();
        }
        if (!currentPatrol) {
          currentPatrol = {
            kind: 'silentPatrol',
            key: `patrol-${a.attemptId}`,
            items: [{ attempt: a, index: i }],
            beforeReceipts,
            afterDividers: [],
          };
        } else {
          currentPatrol.items.push({ attempt: a, index: i });
        }
        if (afterDividers.length > 0) {
          currentPatrol.afterDividers = afterDividers;
          flushPatrol();
        }
        continue;
      }

      flushPatrol();
      entries.push({
        kind: 'turn',
        key: a.attemptId,
        attempt: a,
        index: i,
        beforeReceipts,
        afterDividers,
      });
    }
    flushPatrol();
    return {
      timelineEntries: entries,
      patrolGroupByAttemptId: groupByAttempt,
      hiddenAttemptIds: hiddenIds,
      hiddenVoicePrewarmProbes: rawProbes,
      extraTailReceipts: carriedBeforeReceipts,
    };
  }, [
    isPA,
    paRawCacheRev,
    qc,
    tl,
    standaloneReceiptsBeforeAttemptId,
    foldDividersByAttemptId,
  ]);

  const collapsedPatrolGroupByAttemptId = useMemo(() => {
    if (patrolGroupByAttemptId.size === 0 || expandedPatrolKeys.size === 0) {
      return patrolGroupByAttemptId;
    }
    const next = new Map<string, string>();
    for (const [aid, groupKey] of patrolGroupByAttemptId) {
      if (!expandedPatrolKeys.has(groupKey)) {
        next.set(aid, groupKey);
      }
    }
    return next;
  }, [patrolGroupByAttemptId, expandedPatrolKeys]);

  const togglePatrolGroup = useCallback((groupKey: string) => {
    setExpandedPatrolKeys((prev) => {
      const next = new Set(prev);
      if (next.has(groupKey)) next.delete(groupKey);
      else next.add(groupKey);
      return next;
    });
  }, []);

  const handleMinimapJump = useCallback(
    (attemptId: string) => {
      const turnEl = document.getElementById(`turn-${attemptId}`);
      if (turnEl) {
        turnEl.scrollIntoView({ behavior: 'smooth', block: 'start' });
        return;
      }
      const groupKey = patrolGroupByAttemptId.get(attemptId);
      if (groupKey) {
        setExpandedPatrolKeys((prev) => {
          if (prev.has(groupKey)) return prev;
          const next = new Set(prev);
          next.add(groupKey);
          return next;
        });
        setPendingJumpAttemptId(attemptId);
      }
    },
    [patrolGroupByAttemptId],
  );

  useEffect(() => {
    if (!pendingJumpAttemptId) return;
    const target =
      document.getElementById(`turn-${pendingJumpAttemptId}`) ??
      (() => {
        const groupKey = patrolGroupByAttemptId.get(pendingJumpAttemptId);
        return groupKey ? document.getElementById(groupKey) : null;
      })();
    if (target) {
      target.scrollIntoView({ behavior: 'smooth', block: 'start' });
      setPendingJumpAttemptId(null);
    }
  }, [pendingJumpAttemptId, expandedPatrolKeys, patrolGroupByAttemptId]);

  const [quoteRawRev, setQuoteRawRev] = useState(0);
  const [dateRawRev, setDateRawRev] = useState(0);
  const { attemptIds: attemptIdsWithReplyTo, replyRefs } = useMemo(
    () => collectAttemptReplyMeta(tl, (aid) => qc.getQueryData<EventRecord[]>(['attempt-raw', aid]) ?? tl.recentAttemptRaw?.[aid]),
    [tl, qc, paRawCacheRev, quoteRawRev],
  );
  const hasAnyReplyToRef = useRef(false);
  hasAnyReplyToRef.current = attemptIdsWithReplyTo.size > 0;
  const attemptStartDayMap = useMemo(() => {
    const map = new Map<string, { startDay: string; spansMidnight: boolean }>();
    for (const a of tl.attempts) {
      const startDay = localCalendarDayKey(a.startedAt);
      const endDay = localCalendarDayKey(a.finishedAt);
      map.set(a.attemptId, { startDay, spansMidnight: Boolean(startDay && endDay && startDay !== endDay) });
    }
    return map;
  }, [tl.attempts]);
  const attemptStartDayRef = useRef(attemptStartDayMap);
  attemptStartDayRef.current = attemptStartDayMap;

  useEffect(() => {
    if (tl.attempts.length === 0) return;
    return qc.getQueryCache().subscribe((ev) => {
      if (ev.type !== 'updated' || ev.query?.state?.fetchStatus !== 'idle') return;
      const key = ev.query?.queryKey;
      if (!Array.isArray(key) || key[0] !== 'attempt-raw') return;
      const aid = typeof key[1] === 'string' ? key[1] : '';
      const meta = aid ? attemptStartDayRef.current.get(aid) : undefined;
      if (!meta) return;
      const data = ev.query?.state?.data as EventRecord[] | undefined;
      const evHasReply = Boolean(
        data?.some((item) => item.kind === 'acp.message_batch' && typeof item.payload?.replyTo === 'string' && item.payload.replyTo.trim()),
      );
      if (evHasReply || hasAnyReplyToRef.current) setQuoteRawRev((n) => n + 1);
      if (
        meta.spansMidnight ||
        (meta.startDay && data?.some((item) => { const d = localCalendarDayKey(item.createdAt); return Boolean(d && d !== meta.startDay); }))
      ) {
        setDateRawRev((n) => n + 1);
      }
    });
  }, [qc, tl.attempts.length]);

  const baseQuoteIndex = useMemo(() => {
    if (attemptIdsWithReplyTo.size === 0) return undefined;
    return buildTimelineQuoteIndex({
      tl,
      getRawEvents: (aid) => qc.getQueryData<EventRecord[]>(['attempt-raw', aid]) ?? tl.recentAttemptRaw?.[aid],
      hiddenAttemptIds,
      assistantName: companion.displayName,
    });
  }, [attemptIdsWithReplyTo, tl, qc, hiddenAttemptIds, companion.displayName, paRawCacheRev, quoteRawRev]);

  const unresolvedInpKey = useMemo(
    () => unresolvedInputRefsKey(replyRefs, baseQuoteIndex?.byRef),
    [replyRefs, baseQuoteIndex],
  );
  const contextInputsQ = useQuery({
    queryKey: ['task-context-inputs', taskId, unresolvedInpKey],
    queryFn: () => api.getTaskContextInputs(taskId, 200),
    enabled: Boolean(unresolvedInpKey) && !isPreview,
    staleTime: 60_000,
    retry: false,
  });
  const resolvedContextInputs = contextInputsQ.data?.inputs;

  const quoteIndex = useMemo(() => {
    if (!baseQuoteIndex || !resolvedContextInputs?.length) return baseQuoteIndex;
    return buildTimelineQuoteIndex({
      tl,
      getRawEvents: (aid) => qc.getQueryData<EventRecord[]>(['attempt-raw', aid]) ?? tl.recentAttemptRaw?.[aid],
      hiddenAttemptIds,
      assistantName: companion.displayName,
      contextInputs: resolvedContextInputs,
    });
  }, [baseQuoteIndex, resolvedContextInputs, tl, qc, hiddenAttemptIds, companion.displayName, paRawCacheRev, quoteRawRev]);
  quoteIndexRef.current = quoteIndex;

  const { entryDateDividers, tailPrevDayKey } = useMemo(() => {
    const ranges = timelineEntries.map((entry) =>
      entry.kind === 'silentPatrol'
        ? { key: entry.key, startTs: entry.items[0].attempt.startedAt, endTs: entry.items[0].attempt.startedAt }
        : {
            key: entry.key,
            startTs: entry.attempt.startedAt,
            endTs: resolveVisibleAttemptEndTs(
              entry.attempt,
              tl,
              qc.getQueryData<EventRecord[]>(['attempt-raw', entry.attempt.attemptId]) ?? tl.recentAttemptRaw?.[entry.attempt.attemptId],
            ),
          },
    );
    return computeTimelineDateDividers(ranges, pendingInputs.map((p) => p.createdAt));
  }, [timelineEntries, tl, qc, pendingInputs, dateRawRev]);

  const renderTurn = (a: AttemptView, i: number) => (
    <Turn
      key={a.attemptId}
      attempt={a}
      index={i}
      isLast={i === tl.attempts.length - 1}
      tl={tl}
      displayOnly={displayOnly}
      rawEnabled={!enabledRawIds || enabledRawIds.has(a.attemptId)}
      compact={compact}
      childrenList={childrenList}
      nativeMembers={nativeMembers}
      siblingChildren={effectiveSiblings}
      allTasks={mergedAllTasks}
      projects={boot?.projects}
      machines={boot?.machines}
      inboxByTask={inboxByTask}
      activeChildId={activeChildId}
      activeNativeMember={activeNativeMember}
      onOpenChild={onOpenChild}
      onOpenNativeMember={onOpenNativeMember}
      onJumpToAnchor={handleJumpToAnchor}
      jumpFallbackByEventId={jumpFallbacks}
      quoteIndex={attemptIdsWithReplyTo.has(a.attemptId) ? quoteIndex : undefined}
      contextInputs={resolvedContextInputs}
      companion={companion}
      inspectedAttemptId={inspectedAttemptId}
      onInspectRun={onInspectRun}
      voiceCallActiveForTask={voiceCallActiveHere}
      hiddenSayEventIds={i === tl.attempts.length - 1 && hiddenSayEventIds.size > 0 ? hiddenSayEventIds : undefined}
    />
  );

  const tlForMinimap = useMemo(
    () =>
      hiddenAttemptIds.size > 0
        ? { ...tl, attempts: tl.attempts.filter((a) => !hiddenAttemptIds.has(a.attemptId)) }
        : tl,
    [tl, hiddenAttemptIds],
  );

  const emptyGoalIsBusWake = Boolean(task.goal && parseBusWakePrompt(task.goal).matched);
  const emptyGoalIsDelegated = Boolean(
    task.goal &&
      !emptyGoalIsBusWake &&
      (task.parentTaskId || task.createdBy === 'pa'),
  );

  return (
    <MdLinkProvider
      taskId={taskId}
      attemptId={lastAttempt?.attemptId}
      machineId={sessionFileCtx.machineId}
      worktreePath={sessionFileCtx.worktreePath}
      workspaceRoot={sessionFileCtx.workspaceRoot}
      projectRoots={sessionFileCtx.projectRoots}
      machines={boot?.machines}
      hubCurrentMachineId={boot?.setup?.currentMachineId}
      ideScheme={sessionFileCtx.ideScheme}
      recommendedSshHost={recommendedSshHost}
    >
    <div
      ref={sessBodyRef}
      className={`sess-body ${compact ? 'compact' : ''} ${inDrawer ? 'in-drawer' : ''}`}
      onInputCapture={(e) => {
        if ((e.target as HTMLElement | null)?.closest?.('.cwrap')) {
          lastTypedAtRef.current = Date.now();
        }
      }}
      onCompositionStartCapture={(e) => {
        if ((e.target as HTMLElement | null)?.closest?.('.cwrap')) {
          composingRef.current = true;
        }
      }}
      onCompositionEndCapture={(e) => {
        if ((e.target as HTMLElement | null)?.closest?.('.cwrap')) {
          composingRef.current = false;
          lastTypedAtRef.current = Date.now();
        }
      }}
    >
      <div className="stage-shell">
        {!worker && !compact && !inDrawer && tlForMinimap.attempts.length > 0 && (
          <Minimap
            tl={tlForMinimap}
            stageRef={stageRef}
            patrolGroupByAttemptId={collapsedPatrolGroupByAttemptId}
            onJumpToAttempt={handleMinimapJump}
          />
        )}
      <div className="stage" ref={stageRef} onScroll={onScroll}>
        {worker ? (
          <div ref={tlRef}>
            <WorkerStream taskId={taskId} worker={worker} member={drilledMember} />
          </div>
        ) : (
          <>
            {hiddenVoicePrewarmProbes.map((a) => (
              <HiddenVoicePrewarmRawLoader key={`vp-raw-${a.attemptId}`} attemptId={a.attemptId} enabled={!enabledRawIds || enabledRawIds.has(a.attemptId)} live={isAttemptLive(a.state)} />
            ))}
            <div className="tl" ref={tlRef}>
              {tl.attempts.length === 0 && (
                emptySlot ? (
                  emptySlot
                ) : task.goal ? (
                  <>
                    {emptyGoalIsBusWake ? (
                      <WakeupRail rawText={task.goal} time={hhmm(task.createdAt)} />
                    ) : emptyGoalIsDelegated ? (
                      <InboundCommRail
                        title={tl.parentSummary?.title || (task.createdBy === 'pa' ? 'Hebi8 派发' : '任务委派')}
                        bodyMd={task.goal}
                        time={hhmm(task.createdAt)}
                        targetTaskId={tl.parentSummary?.taskId}
                        openLinkLabel={tl.parentSummary ? '打开父会话' : undefined}
                      />
                    ) : (() => {
                      const pureUiGoal = isPureUiSubmissionMessage(task.goal);
                      return pureUiGoal ? (
                        <PureUiSubmissionRail ui={pureUiGoal} timestamp={task.createdAt} receiptState="sent" />
                      ) : (
                        <div className="it u is-cluster-single">
                          <div className="ub">
                            <HumanBubbleInner
                              rawText={task.goal}
                              timestamp={task.createdAt}
                              receiptState="sent"
                              onJumpToAnchor={handleJumpToAnchor}
                            />
                          </div>
                        </div>
                      );
                    })()}
                  </>
                ) : null
              )}
              {timelineEntries.map((entry) => {
                const dateDividerTs = entryDateDividers.get(entry.key);
                return (
                <Fragment key={entry.key}>
                  {dateDividerTs !== undefined && <DateDividerBar timestamp={dateDividerTs} />}
                  {entry.beforeReceipts.map((rc) => (
                    <ChildReceiptCommRail
                      key={rc.key}
                      cr={rc.meta}
                      bodyMd={rc.fullBody}
                      previewText={rc.meta.summary?.trim() || rc.meta.errorDetail?.trim() || undefined}
                      time={hhmm(rc.createdAt)}
                      deliveries={tl.deliveries}
                      childrenPool={childrenList ?? tl.children}
                      fallbackMachineId={sessionFileCtx.machineId}
                      fallbackWorktreePath={sessionFileCtx.worktreePath}
                      fallbackSshHost={recommendedSshHost}
                      machines={boot?.machines}
                      onOpenChild={onOpenChild}
                    />
                  ))}
                  {entry.kind === 'silentPatrol' ? (
                    <SilentPatrolGroup
                      groupId={entry.key}
                      items={entry.items}
                      isPA={isPA}
                      open={expandedPatrolKeys.has(entry.key)}
                      onToggle={() => togglePatrolGroup(entry.key)}
                      renderTurn={renderTurn}
                    />
                  ) : (
                    renderTurn(entry.attempt, entry.index)
                  )}
                  {entry.afterDividers.map((div) => (
                    <FoldDividerBar key={div.eventId} info={div} onOpenFoldNode={onOpenFoldNode} />
                  ))}
                </Fragment>
                );
              })}
              {orphanFoldDividers.map((div) => (
                <FoldDividerBar key={div.eventId} info={div} onOpenFoldNode={onOpenFoldNode} />
              ))}
              {[...extraTailReceipts, ...tailStandaloneReceipts].map((rc) => (
                <ChildReceiptCommRail
                  key={rc.key}
                  cr={rc.meta}
                  bodyMd={rc.fullBody}
                  previewText={rc.meta.summary?.trim() || rc.meta.errorDetail?.trim() || undefined}
                  time={hhmm(rc.createdAt)}
                  deliveries={tl.deliveries}
                  childrenPool={childrenList ?? tl.children}
                  fallbackMachineId={sessionFileCtx.machineId}
                  fallbackWorktreePath={sessionFileCtx.worktreePath}
                  fallbackSshHost={recommendedSshHost}
                  machines={boot?.machines}
                  onOpenChild={onOpenChild}
                />
              ))}
              <QueueBubbles
                taskId={taskId}
                items={pendingInputs}
                displayOnly={displayOnly}
                busy={!!task.activeAttemptId}
                editingId={editing?.inputId ?? null}
                onEdit={setEditing}
                resolveTaskTitle={resolveTaskTitle}
                onOpenTask={handleOpenDelegatedTask}
                onJumpToAnchor={handleJumpToAnchor}
                prevDayKey={tailPrevDayKey}
              />
            </div>
            <SelectionQuotePopover
              taskId={taskId}
              tlRef={tlRef}
              stageRef={stageRef}
              enabled={!displayOnly && !task.archivedAt && !worker}
            />
          </>
        )}
        <ScrollToBottomPill visible={showScrollToBottom} hasNewReplies={hasNewReplies} onClick={scrollToBottom} />
      </div>
      <SessionTypingSlot
        tl={tl}
        qc={qc}
        isPacingSay={isPacingSay}
        hiddenSayEventIds={hiddenSayEventIds}
        voiceCallActiveHere={voiceCallActiveHere}
        compact={compact}
        worker={worker}
        hasEmptySlot={Boolean(emptySlot)}
        childrenList={childrenList}
        inspectedAttemptId={inspectedAttemptId}
        onInspectRun={onInspectRun}
        onTypingStatusChange={onTypingStatusChange}
        rawRev={tailRawRev + paceRev}
      />
      </div>
      {!displayOnly && !task.archivedAt && !worker && activeElicitations.length > 0 && (
        <div className="elicit-dock">
          {activeElicitations.map((ap) => (
            <ElicitationCard key={ap.approvalId} approval={ap} />
          ))}
        </div>
      )}
      {worker ? (
        <div className="arch-readonly-bar" role="status" aria-label="原生子代理只读提示">
          <span className="arch-readonly-msg">
            正在只读查看底层内置成员 @{worker}，如需继续交互请返回主会话或打开 Orbit 子会话
          </span>
        </div>
      ) : task.archivedAt ? (
        <div className="arch-readonly-bar" role="status" aria-label="已归档会话只读提示">
          <span className="arch-readonly-msg">该会话已归档，恢复后可继续对话</span>
          <button
            type="button"
            className="btn pri sm"
            disabled={resting || displayOnly || restoreMut.isPending}
            onClick={() => restoreMut.mutate()}
          >
            <WorkbenchIcon name="ArchiveRestore" size={13} />
            <span>{restoreMut.isPending ? '恢复中…' : '恢复会话'}</span>
          </button>
        </div>
      ) : (
        <Composer
          task={task}
          busEnabled={!!boot?.busEnabled}
          waitingForTimeline={displayOnly}
          editing={editing}
          needsVerifyAttemptId={needsVerifyAttemptId}
          onEditDone={() => setEditing(null)}
          openAnnotations={openAnnotations}
          runtimeConfig={tl.runtimeConfig}
          contextUsage={effectiveContextUsage}
          tokenUsage={tl.tokenUsage}
          commands={tl.commands ?? undefined}
          commandsAdapter={lastAttempt?.adapter || task.preferredAdapter}
          indicatorMode="context"
          machines={boot?.machines}
          projects={boot?.projects}
          machineId={composerMachineId}
          availableMcps={composerAvailableMcps}
          runningAttemptMcps={activeAttempt ? (activeAttempt.mcps ?? []) : undefined}
          compact={compact}
          inDrawer={inDrawer}
          topSlot={effectiveComposerTopSlot}
          onOpenReview={onOpenReview}
          getInitialVoiceReplies={collectCurrentBusReplies}
          getVoiceBaselineSeq={getCurrentVoiceBaselineSeq}
          changedPaths={tl.attempts
            .slice(-3)
            .flatMap((a) => (a.folderChanges?.files ?? []).map((f) => f.path))
            .concat(
              tl.deliveries
                .slice(-2)
                .flatMap((d) => [
                  ...(d.manifest?.blobs ?? []).map((b) => b.path),
                  ...(d.manifest?.ryugiArtifacts ?? []),
                ]),
            )}
        />
      )}
    </div>
    </MdLinkProvider>
  );
}
