import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { ArrowRight } from 'lucide-react';
import type {
  BootstrapResponse,
  ChildTaskView,
  Hebi8MainResponse,
  TaskTimelineResponse,
} from '../generated/protocol';
import { applyHebi8FoldToTimelineCache } from '../lib/contextUsage';
import { CompanionAvatar, useCompanionIdentity } from '../components/CompanionIdentity';
import { Hebi8Desk } from '../components/Hebi8Desk';
import { Hebi8RunInspector } from '../components/Hebi8RunInspector';
import { HtmlSurfaceStage } from '../components/HtmlSurface';
import { CardIcon } from '../components/Icons';
import { MdLinkProvider } from '../components/Md';
import { PageHeader } from '../components/PageHeader';
import { StatusMark } from '../components/StatusMark';
import {
  useAllTasks,
  useBusBackplane,
  useHebi8Inbox,
  useHebi8Main,
  useMdLinkRecommendedSshHost,
  useTaskChildren,
  useTimeline,
  useWorkReadOnly,
} from '../hooks/queries';
import { api, errMsg } from '../lib/api';
import {
  PA_PROJECT_ID,
  childSessionMark,
  indexInboxByTask,
  isTaskBusy,
  mergeSessionMarks,
  renderedTimelineWatermark,
  sessionMark,
  type SessionMark,
} from '../lib/format';
import {
  htmlSurfaceStore,
  useActiveRightSurface,
  useManualRightOpenSeq,
} from '../lib/htmlSurface';
import { resolveSessionFileContext } from '../lib/ide';
import { navigate, paths } from '../lib/router';
import { ChildSessionDrawer } from '../session/ChildSessionDrawer';
import { LoadingConversation, SessionConversation } from '../session/SessionConversation';
import { SessionPage } from '../session/SessionPage';
import { resolveChildAnchorAttemptId } from '../session/Turn';
import { SplitResizeHandle, useSplitDrawerGeometry } from '../session/useSplitDrawerGeometry';
import { useResting, toast, useWorkbenchStore } from '../store/useWorkbenchStore';

const EMPTY_CHILDREN: ChildTaskView[] = [];

const HEBI8_STARTERS = [
  '帮我汇总当前工作区各项目的最新进展和待处理事项，按优先级排序',
  '结合我引用的历史对话，梳理关键结论、分歧点和下一步行动清单',
  '帮我拆解今天最值得推进的两件事，并给出可执行的检查步骤',
];

export function PAPage({
  boot,
  threadId,
}: {
  boot: BootstrapResponse;
  threadId?: string;
}) {
  const mainQ = useHebi8Main();
  const companion = useCompanionIdentity(boot);
  const mainTaskId = mainQ.data?.task?.taskId || boot.hebi8MainTaskId;

  // Preserve historical _pa / Hebi8 task links (#/pa/<taskId> or #/hebi8/<taskId>):
  // if a specific threadId is given and does not match the current workspace Hebi8 main task,
  // render that exact historical task via SessionPage instead of dropping the ID.
  if (threadId) {
    if (!mainTaskId && mainQ.isLoading) {
      return (
        <main className="main">
          <PageHeader hideCmdK>
            <div className="h8-head-title">
              <CompanionAvatar sha256={companion.avatarSha256} name={companion.displayName} size={18} />
              <span className="ttl">{companion.displayName}</span>
            </div>
          </PageHeader>
          <div className="empty">载入对话…</div>
        </main>
      );
    }
    if (mainQ.isLoadingError || (mainTaskId && threadId !== mainTaskId)) {
      return <SessionPage key={threadId} boot={boot} taskId={threadId} />;
    }
  }

  return <Hebi8MainView boot={boot} mainQ={mainQ} />;
}

function Hebi8MainView({
  boot,
  mainQ,
}: {
  boot: BootstrapResponse;
  mainQ: ReturnType<typeof useHebi8Main>;
}) {
  const qc = useQueryClient();
  const companion = useCompanionIdentity(boot);
  const mainTask = mainQ.data?.task;
  const activeTaskId = mainTask?.taskId || boot.hebi8MainTaskId || undefined;
  const tlq = useTimeline(activeTaskId);
  const displayOnly = mainQ.isPlaceholderData || tlq.isPlaceholderData;
  const readOnly = useWorkReadOnly(displayOnly);
  const inboxQ = useHebi8Inbox();
  const recentNonPATasksQ = useAllTasks({ excludeProject: PA_PROJECT_ID, limit: 80, enabled: !!activeTaskId });
  const childrenQ = useTaskChildren(activeTaskId, !!activeTaskId && !displayOnly);
  const childrenList = childrenQ.data?.children ?? tlq.data?.children ?? EMPTY_CHILDREN;

  type RightDock =
    | null
    | { kind: 'desk'; revealTreeSeq?: number }
    | { kind: 'child'; childTaskId: string; fromDesk?: boolean }
    | { kind: 'inspector'; attemptId: string }
    | { kind: 'surface'; surfaceKey: string };
  const [rightDock, setRightDock] = useState<RightDock>(null);
  const [selectedNodeId, setSelectedNodeId] = useState<string | null>(null);
  const revealTreeSeqRef = useRef(0);
  const activeRightSurfaceKey = useActiveRightSurface(activeTaskId);
  const manualRightOpenSeq = useManualRightOpenSeq(activeTaskId);
  const lastManualRightSeqRef = useRef(manualRightOpenSeq);

  const busProjection = useBusBackplane(
    boot,
    Boolean(boot.busEnabled) && (rightDock?.kind === 'desk' || childrenList.length > 0),
    false,
  );

  const inspectedAttempt = useMemo(() => {
    if (rightDock?.kind !== 'inspector' || !tlq.data) return null;
    return tlq.data.attempts.find((a) => a.attemptId === rightDock.attemptId) ?? null;
  }, [rightDock, tlq.data]);
  const inspectedChildren = useMemo(() => {
    if (!inspectedAttempt || !tlq.data) return EMPTY_CHILDREN;
    return childrenList.filter((c) => resolveChildAnchorAttemptId(c, tlq.data!.attempts) === inspectedAttempt.attemptId);
  }, [inspectedAttempt, tlq.data, childrenList]);

  const childSplitOpen = rightDock?.kind === 'child' && Boolean(activeTaskId);
  const otherRightDockOpen =
    rightDock?.kind === 'desk' ||
    childSplitOpen ||
    (rightDock?.kind === 'inspector' && Boolean(inspectedAttempt));
  const dockOpen =
    otherRightDockOpen || (rightDock?.kind === 'surface' && Boolean(activeTaskId));

  // Report desk/child/inspector occupancy to 6-gate auto-open tracker.
  useLayoutEffect(() => {
    if (!activeTaskId) return;
    htmlSurfaceStore.setRightSlotOccupied(activeTaskId, otherRightDockOpen);
    return () => {
      htmlSurfaceStore.setRightSlotOccupied(activeTaskId, false);
    };
  }, [activeTaskId, otherRightDockOpen]);

  // Synchronize `htmlSurfaceStore` right stage into Hebi8's mutually exclusive RightDock.
  useEffect(() => {
    const manualTriggered = manualRightOpenSeq !== lastManualRightSeqRef.current;
    lastManualRightSeqRef.current = manualRightOpenSeq;
    if (activeRightSurfaceKey) {
      setRightDock((cur) => {
        if (cur?.kind === 'surface' && cur.surfaceKey === activeRightSurfaceKey) return cur;
        if (!manualTriggered && (cur?.kind === 'desk' || cur?.kind === 'child' || cur?.kind === 'inspector')) return cur;
        return { kind: 'surface', surfaceKey: activeRightSurfaceKey };
      });
    } else {
      setRightDock((cur) => (cur?.kind === 'surface' ? null : cur));
    }
  }, [activeRightSurfaceKey, manualRightOpenSeq]);

  const closeRightDock = useCallback(() => {
    setRightDock((cur) => {
      if (cur?.kind === 'surface' && activeTaskId) {
        htmlSurfaceStore.dismissRightStage(activeTaskId, cur.surfaceKey);
      }
      return null;
    });
  }, [activeTaskId]);

  // Escape closes the right dock cleanly (respecting higher-layer popovers)
  useEffect(() => {
    if (!dockOpen) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && !e.isComposing && !e.defaultPrevented) {
        const st = useWorkbenchStore.getState();
        if (st.cmdkOpen || st.machinesOpen || st.filePreview || st.review) return;
        e.preventDefault();
        closeRightDock();
      }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [dockOpen, closeRightDock]);

  const inboxByTask = useMemo(() => indexInboxByTask(boot.openInboxItems), [boot.openInboxItems]);

  const hebi8FileCtx = useMemo(() => {
    const tl = tlq.data;
    const lastAtt = tl?.attempts?.[tl.attempts.length - 1];
    return resolveSessionFileContext({
      task: tl?.task ?? mainTask,
      attempt: lastAtt,
      deliveries: tl?.deliveries,
      machines: boot.machines,
      runtimeConfig: tl?.runtimeConfig,
      activeDutyMachineId: boot.setup?.activeDutyMachineId,
    });
  }, [tlq.data, mainTask, boot.machines, boot.setup?.activeDutyMachineId]);
  const hebi8SshHost = useMdLinkRecommendedSshHost(
    hebi8FileCtx.machineId,
    boot.machines,
    dockOpen && !childSplitOpen && !!hebi8FileCtx.machineId,
    boot.setup?.currentMachineId,
  );

  const hasReadyAgent = useMemo(() => {
    for (const m of boot.machines) {
      if (m.transportMode === 'ssh_outbound' || m.status !== 'online') continue;
      if ((m.agents ?? []).some((a) => a.state === 'ready' && a.enabled) || (m.adapters ?? []).length > 0) {
        return true;
      }
    }
    return false;
  }, [boot.machines]);

  const quickSend = useMutation({
    mutationFn: async (message: string) => {
      if (!activeTaskId) throw new Error(`${companion.displayName} 主对话尚未就绪`);
      return api.followup(activeTaskId, {
        message,
        mode: 'queue',
      });
    },
    onSuccess: (res) => {
      if (res?.pendingInput) {
        toast('已入队 · 等待当前轮结束');
      } else if (res?.dispatched === false) {
        toast('Hub 已入账 · 等待送达 Runner…');
      }
      if (activeTaskId) {
        void qc.invalidateQueries({ queryKey: ['task-timeline', activeTaskId] });
      }
      void qc.invalidateQueries({ queryKey: ['hebi8-main'] });
      void qc.invalidateQueries({ queryKey: ['hebi8-inbox'] });
      void qc.invalidateQueries({ queryKey: ['project-tasks', PA_PROJECT_ID] });
      void qc.invalidateQueries({ queryKey: ['bootstrap'] });
    },
    onError: (e) => toast(errMsg(e), 'err'),
  });

  const foldMut = useMutation({
    mutationFn: () => api.foldHebi8({}),
    onSuccess: (res) => {
      const foldSuffix = res.fold ? `，并合并 ${res.fold.covers?.length ?? 0} 段` : '';
      toast(`已折叠当前段${foldSuffix}`);
      // Update cached Hebi8 main state immediately so HEAD turn count drops to 0 with zero lag.
      qc.setQueryData<Hebi8MainResponse>(['hebi8-main'], (prev) =>
        prev
          ? {
              ...prev,
              nodes: res.nodes,
              pins: res.pins,
              lineSummary: res.lineSummary,
              pendingTurnsSinceLastFold: res.pendingTurnsSinceLastFold,
              pendingCharsSinceLastFold: res.pendingCharsSinceLastFold,
            }
          : prev,
      );
      if (activeTaskId) {
        void qc.cancelQueries({ queryKey: ['task-timeline', activeTaskId] });
        qc.setQueryData<TaskTimelineResponse>(['task-timeline', activeTaskId], (prev) =>
          applyHebi8FoldToTimelineCache(prev),
        );
        void qc.invalidateQueries({ queryKey: ['task-timeline', activeTaskId] });
      }
      void qc.invalidateQueries({ queryKey: ['hebi8-main'] });
      void qc.invalidateQueries({ queryKey: ['hebi8-line'] });
      setSelectedNodeId(res.fold ? res.fold.id : res.segment.id);
    },
    onError: (e) => toast(errMsg(e), 'err'),
  });

  const reviewCovered = useWorkbenchStore((s) => s.review !== null);
  const seenTasks = useWorkbenchStore((s) => s.seenTasks);
  const markTaskSeen = useWorkbenchStore((s) => s.markTaskSeen);
  const liveTask = tlq.data?.task ?? mainTask;
  const currentMark = liveTask ? sessionMark(liveTask, inboxByTask.get(liveTask.taskId) ?? [], seenTasks) : null;

  const liveTaskId = liveTask?.taskId ?? '';
  const liveReadyWatermark = !displayOnly && !tlq.isPlaceholderData && tlq.data?.task ? renderedTimelineWatermark(tlq.data.task) : 0;

  useEffect(() => {
    if (!liveTaskId || liveReadyWatermark <= 0 || reviewCovered) return;
    const markVisible = () => {
      if (typeof document !== 'undefined' && document.visibilityState !== 'visible') return;
      markTaskSeen(liveTaskId, liveReadyWatermark);
    };
    markVisible();
    document.addEventListener('visibilitychange', markVisible);
    return () => document.removeEventListener('visibilitychange', markVisible);
  }, [liveTaskId, liveReadyWatermark, reviewCovered, markTaskSeen]);

  const busy = liveTask ? isTaskBusy(liveTask) : false;
  const nodes = mainQ.data?.nodes ?? [];
  const lineSummary = mainQ.data?.lineSummary ?? {
    totalNodes: 0,
    segmentCount: 0,
    foldCount: 0,
    pinnedCount: 0,
    maxLevel: 0,
  };
  const pendingTurns = mainQ.data?.pendingTurnsSinceLastFold ?? lineSummary.pendingTurns ?? 0;
  const openAlerts = useMemo(
    () => (inboxQ.data?.alerts ?? []).filter((a) => a.open),
    [inboxQ.data?.alerts],
  );
  const inboxBadgeCount = (inboxQ.data?.unreadCount ?? 0) + openAlerts.length;
  const openHopAlertTaskIds = useMemo(() => {
    const ids = new Set<string>();
    for (const a of openAlerts) {
      if (a.reason === 'hop_ttl_circuit_breaker' && a.taskId) ids.add(a.taskId);
    }
    for (const a of busProjection.data?.recentAlerts ?? []) {
      if (a.open && a.reason === 'hop_ttl_circuit_breaker' && a.taskId) ids.add(a.taskId);
    }
    return ids;
  }, [openAlerts, busProjection.data?.recentAlerts]);
  const deskSubMark = useMemo<SessionMark>(() => {
    let best: SessionMark = null;
    for (const c of childrenList) {
      const m = mergeSessionMarks(
        childSessionMark(c, inboxByTask.get(c.taskId), seenTasks),
        openHopAlertTaskIds.has(c.taskId) ? 'needs-you' : null,
      );
      best = mergeSessionMarks(best, m);
    }
    return best;
  }, [childrenList, inboxByTask, seenTasks, openHopAlertTaskIds]);

  const mailboxTasks = useMemo(() => {
    const byId = new Map<string, typeof boot.activeTasks[number]>();
    for (const t of boot.activeTasks) byId.set(t.taskId, t);
    for (const t of recentNonPATasksQ.data ?? []) byId.set(t.taskId, t);
    return [...byId.values()];
  }, [boot.activeTasks, recentNonPATasksQ.data]);

  const resting = useResting();

  const splitGeo = useSplitDrawerGeometry({
    rightSplitOpen: childSplitOpen,
    equalHeightDockOpen: childSplitOpen,
    stageKey: activeTaskId ?? '',
    syncKey: `${activeTaskId ?? ''}:${rightDock?.kind === 'child' ? rightDock.childTaskId : ''}`,
    resting,
  });

  const openFoldNode = (nodeId: string) => {
    if (rightDock?.kind === 'surface' && activeTaskId) {
      htmlSurfaceStore.closeRightStage(activeTaskId);
    }
    setSelectedNodeId(nodeId);
    revealTreeSeqRef.current += 1;
    setRightDock({ kind: 'desk', revealTreeSeq: revealTreeSeqRef.current });
  };

  const handleInspectRun = (attemptId: string) => {
    setRightDock((cur) => {
      if (cur?.kind === 'surface' && activeTaskId) {
        htmlSurfaceStore.closeRightStage(activeTaskId);
      }
      return cur?.kind === 'inspector' && cur.attemptId === attemptId ? null : { kind: 'inspector', attemptId };
    });
  };

  const openChildFromDesk = (childTaskId: string) => {
    if (rightDock?.kind === 'surface' && activeTaskId) {
      htmlSurfaceStore.closeRightStage(activeTaskId);
    }
    setRightDock({ kind: 'child', childTaskId, fromDesk: true });
  };

  const openChildFromInspector = (childTaskId: string) => {
    if (rightDock?.kind === 'surface' && activeTaskId) {
      htmlSurfaceStore.closeRightStage(activeTaskId);
    }
    setRightDock({ kind: 'child', childTaskId, fromDesk: false });
  };

  const emptyWelcome = (
    <div className="h8-empty-stage">
      <div className="pa-badge">
        <CompanionAvatar sha256={companion.avatarSha256} name={companion.displayName} size={15} />
        <span>{companion.displayName}</span>
      </div>
      <h1 className="nt-heading" style={{ marginBottom: 6 }}>
        工作区唯一主对话
      </h1>
      <p className="nt-hint" style={{ marginBottom: 18 }}>
        跨目录个人协调主线，直连本机真实 Agent，支持引用任意项目或对话上下文，并通过纵向 Git-Tree 滚动折叠保持清晰记忆。
      </p>
      {!hasReadyAgent && (
        <div className="nt-no-agent" style={{ marginBottom: 16 }}>
          <span>还没有可用的本地 Agent，无法启动 {companion.displayName} 对话</span>
          <button type="button" className="nt-no-agent-link" onClick={() => navigate(paths.onboarding())}>
            去接入 Agent
          </button>
        </div>
      )}
      <div className="nt-starters" hidden={resting} inert={resting}>
        <div className="nt-starters-lbl">直接开始</div>
        <div className="starter-list">
          {HEBI8_STARTERS.map((s) => (
            <button
              type="button"
              key={s}
              className="starter-btn"
              disabled={displayOnly || !hasReadyAgent || quickSend.isPending}
              onClick={() => quickSend.mutate(s)}
            >
              <span className="ell">{s}</span>
              <ArrowRight size={13} strokeWidth={1.6} className="arr" />
            </button>
          ))}
        </div>
      </div>
    </div>
  );

  return (
    <main className="main">
      <PageHeader
        hideCmdK
        right={
          <button
            type="button"
            className={`ib h8-desk-nav-btn ${rightDock?.kind === 'desk' ? 'on' : ''}`}
            title="书桌"
            aria-label="书桌"
            aria-pressed={rightDock?.kind === 'desk'}
            onClick={() =>
              setRightDock((cur) => {
                if (cur?.kind === 'surface' && activeTaskId) {
                  htmlSurfaceStore.closeRightStage(activeTaskId);
                }
                return cur?.kind === 'desk' ? null : { kind: 'desk' };
              })
            }
          >
            <CardIcon />
            {inboxBadgeCount > 0 ? (
              <span className="h8-inbox-badge mono">
                {inboxBadgeCount > 99 ? '99+' : inboxBadgeCount}
              </span>
            ) : deskSubMark !== null ? (
              <StatusMark mark={deskSubMark} />
            ) : null}
          </button>
        }
      >
        <div className="h8-head-title">
          <CompanionAvatar sha256={companion.avatarSha256} name={companion.displayName} size={18} />
          <span className="ttl">{companion.displayName}</span>
          {currentMark && <StatusMark mark={currentMark} />}
        </div>
      </PageHeader>

      {mainQ.isLoadingError && !tlq.isLoading && !tlq.data ? (
        <div className="empty">载入 {companion.displayName} 主对话失败：{errMsg(mainQ.error)}</div>
      ) : mainTask && !tlq.data && !tlq.isLoadingError ? (
        <div className="sess">
          <div className="session-main-col">
            <LoadingConversation task={mainTask} boot={boot} />
          </div>
        </div>
      ) : (!activeTaskId && mainQ.isPending) || tlq.isLoading || (tlq.isLoadingError && mainQ.isLoading) ? (
        <div className="empty">载入 {companion.displayName} 主对话…</div>
      ) : !activeTaskId ? (
        <div className="empty">载入 {companion.displayName} 主对话失败：{errMsg(mainQ.error || '主对话未就绪')}</div>
      ) : tlq.isLoadingError || !tlq.data ? (
        <div className="empty">载入对话时间线失败：{errMsg(tlq.error)}</div>
      ) : (
        <div ref={splitGeo.setSessNode} className={`sess ${childSplitOpen ? 'has-child-drawer' : ''}`}>
          <div className="session-main-col">
            <SessionConversation
              taskId={activeTaskId}
              tl={tlq.data}
              displayOnly={displayOnly}
              boot={boot}
              extraTasks={recentNonPATasksQ.data}
              emptySlot={emptyWelcome}
              onOpenFoldNode={openFoldNode}
              inspectedAttemptId={rightDock?.kind === 'inspector' ? rightDock.attemptId : null}
              onInspectRun={handleInspectRun}
            />
          </div>

          {childSplitOpen && rightDock?.kind === 'child' ? (
            <>
              <SplitResizeHandle
                ariaLabel="拖拽调整子会话分屏宽度"
                {...splitGeo.handleProps}
              />
              <ChildSessionDrawer
                boot={boot}
                parentTaskId={activeTaskId}
                parentProjectId={PA_PROJECT_ID}
                parentMachineId={hebi8FileCtx.machineId}
                parentWorktreePath={hebi8FileCtx.worktreePath}
                parentIdeScheme={hebi8FileCtx.ideScheme}
                childTaskId={rightDock.childTaskId}
                childrenList={childrenList}
                width={splitGeo.effectiveDrawerWidth}
                onBack={rightDock.fromDesk ? () => setRightDock({ kind: 'desk' }) : undefined}
                backLabel="返回书桌"
                onSelectChild={(cid) =>
                  setRightDock((cur) => ({
                    kind: 'child',
                    childTaskId: cid,
                    fromDesk: cur?.kind === 'child' ? cur.fromDesk : false,
                  }))
                }
                onSelectNativeMember={() => {}}
                onClose={closeRightDock}
              />
            </>
          ) : (
            dockOpen && (
              <div
                className={`dock has-card h8-dock ${rightDock?.kind === 'surface' ? 'h8-surface-dock' : ''} mobile-open`}
                onClick={(e) => {
                  if (e.target === e.currentTarget) closeRightDock();
                }}
              >
                <MdLinkProvider
                  machineId={hebi8FileCtx.machineId}
                  worktreePath={hebi8FileCtx.worktreePath}
                  machines={boot.machines}
                  hubCurrentMachineId={boot.setup?.currentMachineId}
                  ideScheme={hebi8FileCtx.ideScheme}
                  recommendedSshHost={hebi8SshHost}
                >
                  {rightDock?.kind === 'surface' ? (
                    <HtmlSurfaceStage
                      taskId={activeTaskId}
                      surfaceKey={rightDock.surfaceKey}
                      variant="dock"
                      onClose={closeRightDock}
                    />
                  ) : rightDock?.kind === 'inspector' && inspectedAttempt ? (
                    <Hebi8RunInspector
                      taskId={activeTaskId}
                      attempt={inspectedAttempt}
                      tl={tlq.data}
                      dispatchedChildren={inspectedChildren}
                      machines={boot.machines}
                      readOnly={readOnly}
                      onOpenChild={openChildFromInspector}
                      onClose={closeRightDock}
                    />
                  ) : (
                    <Hebi8Desk
                      boot={boot}
                      taskId={activeTaskId}
                      displayOnly={displayOnly}
                      readOnly={readOnly}
                      archived={Boolean(liveTask?.archivedAt)}
                      childrenList={childrenList}
                      inboxByTask={inboxByTask}
                      mailboxTasks={mailboxTasks}
                      inboxQuery={inboxQ}
                      sample={busProjection.data}
                      nodes={nodes}
                      summary={lineSummary}
                      pendingTurns={pendingTurns}
                      busy={displayOnly || busy}
                      folding={foldMut.isPending}
                      selectedNodeId={selectedNodeId}
                      revealTreeSeq={rightDock?.kind === 'desk' ? rightDock.revealTreeSeq : undefined}
                      onSelectNode={setSelectedNodeId}
                      onFold={() => foldMut.mutate()}
                      onOpenChild={openChildFromDesk}
                      onClose={closeRightDock}
                    />
                  )}
                </MdLinkProvider>
              </div>
            )
          )}
        </div>
      )}
    </main>
  );
}
