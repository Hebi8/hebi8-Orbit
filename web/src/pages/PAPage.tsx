import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { ArrowRight, GitBranch, X, Zap } from 'lucide-react';
import type { BootstrapResponse, Hebi8MainResponse, TaskTimelineResponse } from '../generated/protocol';
import { applyHebi8FoldToTimelineCache } from '../lib/contextUsage';
import { CompanionAvatar, useCompanionIdentity } from '../components/CompanionIdentity';
import { Hebi8LineDrawer } from '../components/Hebi8LineDrawer';
import { Hebi8Inbox } from '../components/Hebi8Inbox';
import { Hebi8RunInspector } from '../components/Hebi8RunInspector';
import { HtmlSurfaceStage } from '../components/HtmlSurface';
import { MdLinkProvider } from '../components/Md';
import { PageHeader } from '../components/PageHeader';
import { StatusMark } from '../components/StatusMark';
import { useAllTasks, useHebi8Main, useMdLinkRecommendedSshHost, useTimeline, useWorkReadOnly } from '../hooks/queries';
import { api, errMsg } from '../lib/api';
import { PA_PROJECT_ID, renderedTimelineWatermark, indexInboxByTask, isTaskBusy, sessionMark } from '../lib/format';
import {
  htmlSurfaceStore,
  useActiveRightSurface,
  useManualRightOpenSeq,
} from '../lib/htmlSurface';
import { resolveSessionFileContext } from '../lib/ide';
import { navigate, paths } from '../lib/router';
import { LoadingConversation, SessionConversation } from '../session/SessionConversation';
import { SessionPage } from '../session/SessionPage';
import { resolveChildAnchorAttemptId } from '../session/Turn';
import { useResting, toast, useWorkbenchStore } from '../store/useWorkbenchStore';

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
  const recentNonPATasksQ = useAllTasks({ excludeProject: PA_PROJECT_ID, limit: 80, enabled: !!activeTaskId });

  type RightDock =
    | null
    | { kind: 'tree' }
    | { kind: 'inspector'; attemptId: string }
    | { kind: 'surface'; surfaceKey: string };
  const [rightDock, setRightDock] = useState<RightDock>(null);
  const [selectedNodeId, setSelectedNodeId] = useState<string | null>(null);
  const [dismissedAtCount, setDismissedAtCount] = useState<number | null>(null);
  const activeRightSurfaceKey = useActiveRightSurface(activeTaskId);
  const manualRightOpenSeq = useManualRightOpenSeq(activeTaskId);
  const lastManualRightSeqRef = useRef(manualRightOpenSeq);

  const inspectedAttempt = useMemo(() => {
    if (rightDock?.kind !== 'inspector' || !tlq.data) return null;
    return tlq.data.attempts.find((a) => a.attemptId === rightDock.attemptId) ?? null;
  }, [rightDock, tlq.data]);
  const inspectedChildren = useMemo(() => {
    if (!inspectedAttempt || !tlq.data) return [];
    const pool = tlq.data.children ?? [];
    return pool.filter((c) => resolveChildAnchorAttemptId(c, tlq.data!.attempts) === inspectedAttempt.attemptId);
  }, [inspectedAttempt, tlq.data]);
  const otherRightDockOpen =
    rightDock?.kind === 'tree' || (rightDock?.kind === 'inspector' && Boolean(inspectedAttempt));
  const dockOpen =
    otherRightDockOpen || (rightDock?.kind === 'surface' && Boolean(activeTaskId));

  // Report tree/inspector occupancy to 6-gate auto-open tracker.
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
        if (!manualTriggered && (cur?.kind === 'tree' || cur?.kind === 'inspector')) return cur;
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
    dockOpen && !!hebi8FileCtx.machineId,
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
  const updatedTopLevelCount = mainQ.data?.updatedTopLevelTaskCount ?? 0;

  // Reset dismissal when updated count drops to 0 so future updates can surface naturally
  useEffect(() => {
    if (updatedTopLevelCount === 0 && dismissedAtCount !== null) {
      setDismissedAtCount(null);
    }
  }, [updatedTopLevelCount, dismissedAtCount]);

  const resting = useResting();
  const showQuickBrief = !resting && updatedTopLevelCount > 0 && dismissedAtCount !== updatedTopLevelCount;
  const quickBriefPrompt = `请帮我快速汇总当前 ${updatedTopLevelCount} 个有更新的参与会话进展、待确认审批与阻塞项，并按优先级给出接下来的建议。`;

  const openFoldNode = (nodeId: string) => {
    if (rightDock?.kind === 'surface' && activeTaskId) {
      htmlSurfaceStore.closeRightStage(activeTaskId);
    }
    setSelectedNodeId(nodeId);
    setRightDock({ kind: 'tree' });
  };

  const handleInspectRun = (attemptId: string) => {
    setRightDock((cur) => {
      if (cur?.kind === 'surface' && activeTaskId) {
        htmlSurfaceStore.closeRightStage(activeTaskId);
      }
      return cur?.kind === 'inspector' && cur.attemptId === attemptId ? null : { kind: 'inspector', attemptId };
    });
  };

  const quickBriefSlot = (appendDraft?: (text: string) => void) => showQuickBrief ? (
    <div className="h8-prompt-bar" role="region" aria-label="快速汇总建议">
      <button
        type="button"
        className="h8-prompt-chip"
        title={appendDraft ? '将汇总请求追加到草稿' : '编辑完成后可追加汇总请求'}
        disabled={!appendDraft}
        onClick={() => appendDraft?.(quickBriefPrompt)}
      >
        <span className="h8-prompt-ico" aria-hidden="true">
          <Zap size={12.5} strokeWidth={1.8} />
        </span>
        <span>快速汇总 {updatedTopLevelCount} 个未读会话的新进展与阻塞项</span>
      </button>
      <button
        type="button"
        className="h8-prompt-send"
        title="立即发送汇总请求"
        disabled={readOnly || !hasReadyAgent || busy || quickSend.isPending || !activeTaskId}
        onClick={() => {
          setDismissedAtCount(updatedTopLevelCount);
          quickSend.mutate(quickBriefPrompt);
        }}
      >
        {quickSend.isPending ? '发送中…' : '直接发送'}
      </button>
      <button
        type="button"
        className="ib h8-prompt-dismiss"
        title="暂不需要"
        aria-label="关闭快速汇总建议"
        onClick={() => setDismissedAtCount(updatedTopLevelCount)}
      >
        <X size={12.5} strokeWidth={1.8} />
      </button>
    </div>
  ) : null;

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
            className={`ib ${rightDock?.kind === 'tree' ? 'on' : ''}`}
            title="上下文节点树"
            aria-label="上下文节点树"
            aria-pressed={rightDock?.kind === 'tree'}
            onClick={() =>
              setRightDock((cur) => {
                if (cur?.kind === 'surface' && activeTaskId) {
                  htmlSurfaceStore.closeRightStage(activeTaskId);
                }
                return cur?.kind === 'tree' ? null : { kind: 'tree' };
              })
            }
          >
            <GitBranch size={15} strokeWidth={1.7} />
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
        <div className="sess"><LoadingConversation task={mainTask} boot={boot} /></div>
      ) : (!activeTaskId && mainQ.isPending) || tlq.isLoading || (tlq.isLoadingError && mainQ.isLoading) ? (
        <div className="empty">载入 {companion.displayName} 主对话…</div>
      ) : !activeTaskId ? (
        <div className="empty">载入 {companion.displayName} 主对话失败：{errMsg(mainQ.error || '主对话未就绪')}</div>
      ) : tlq.isLoadingError || !tlq.data ? (
        <div className="empty">载入对话时间线失败：{errMsg(tlq.error)}</div>
      ) : (
        <div className="sess">
          <SessionConversation
            taskId={activeTaskId}
            tl={tlq.data}
            displayOnly={displayOnly}
            boot={boot}
            extraTasks={recentNonPATasksQ.data}
            emptySlot={emptyWelcome}
            composerTopSlot={(appendDraft) => (
              <Hebi8Inbox readOnly={readOnly} tasks={recentNonPATasksQ.data}>{quickBriefSlot(appendDraft)}</Hebi8Inbox>
            )}
            onOpenFoldNode={openFoldNode}
            inspectedAttemptId={rightDock?.kind === 'inspector' ? rightDock.attemptId : null}
            onInspectRun={handleInspectRun}
          />
          {dockOpen && (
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
                    onClose={closeRightDock}
                  />
                ) : (
                  <Hebi8LineDrawer
                    taskId={activeTaskId}
                    displayOnly={displayOnly}
                    nodes={nodes}
                    summary={lineSummary}
                    pendingTurns={pendingTurns}
                    busy={displayOnly || busy}
                    folding={foldMut.isPending}
                    selectedNodeId={selectedNodeId}
                    onSelectNode={setSelectedNodeId}
                    onFold={() => foldMut.mutate()}
                    onClose={closeRightDock}
                  />
                )}
              </MdLinkProvider>
            </div>
          )}
        </div>
      )}
    </main>
  );
}
