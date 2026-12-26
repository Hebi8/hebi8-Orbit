import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { createPortal } from 'react-dom';
import { ChevronDown, Layers, Maximize2, MessageSquare, Minimize2, X } from 'lucide-react';
import type { BootstrapResponse } from '../generated/protocol';
import { DiffIcon } from '../components/Icons';
import { MdLinkProvider } from '../components/Md';
import { StatusMark } from '../components/StatusMark';
import { useMdLinkRecommendedSshHost, useTimeline } from '../hooks/queries';
import { collectSessionArtifacts } from '../lib/artifacts';
import { artifactShortLabel, renderedTimelineWatermark, indexInboxByTask, sessionMark, taskTitle } from '../lib/format';
import { collectProjectMachineRoots } from '../lib/fileLinks';
import { resolveSessionFileContext } from '../lib/ide';
import { useAnchoredPopover } from '../lib/popover';
import { SessionConversation } from '../session/SessionConversation';
import { useWorkbenchStore } from '../store/useWorkbenchStore';
import { ArtifactsPane } from './ArtifactsPane';
import { CodeReviewPane } from './CodeReviewPane';

const CODE_KINDS = new Set(['code_diff', 'mixed', 'workspace_snapshot']);

/**
 * Fixed centered split overlay (Orbit v4):
 *   - Left pane: Single-title dropdown switcher + Source Review (Unified/Split + revocable Checkpoint) or Artifact viewer
 *   - Right pane: Compact live Session conversation with intuitive `×` close button returning to full-width session
 */
export function ReviewOverlay({ boot }: { boot: BootstrapResponse }) {
  const review = useWorkbenchStore((s) => s.review);
  const reviewRatios = useWorkbenchStore((s) => s.reviewRatios);
  const setRatio = useWorkbenchStore((s) => s.setReviewRatio);
  const wide = useWorkbenchStore((s) => s.reviewSessionHidden && s.review?.tab === 'art');
  const setWide = useWorkbenchStore((s) => s.setReviewSessionHidden);
  const close = useWorkbenchStore((s) => s.closeReview);
  const openReview = useWorkbenchStore((s) => s.openReview);
  const setCodeScope = useWorkbenchStore((s) => s.setReviewCodeScope);
  const seenTasks = useWorkbenchStore((s) => s.seenTasks);
  const markTaskSeen = useWorkbenchStore((s) => s.markTaskSeen);

  const [mobilePane, setMobilePane] = useState<'artifact' | 'session'>('artifact');
  const [switcherOpen, setSwitcherOpen] = useState(false);
  const switcherBtnRef = useRef<HTMLButtonElement | null>(null);
  const switcherMenuRef = useRef<HTMLDivElement | null>(null);
  const bodyRef = useRef<HTMLDivElement | null>(null);
  const sessionPaneRef = useRef<HTMLDivElement | null>(null);
  const closeSwitcher = useCallback(() => setSwitcherOpen(false), []);

  const tlq = useTimeline(review?.taskId);
  const tl = tlq.data;
  const sessionArtifacts = useMemo(() => collectSessionArtifacts(tl), [tl]);
  const inboxByTask = useMemo(() => indexInboxByTask(boot.openInboxItems), [boot.openInboxItems]);

  useEffect(() => {
    setMobilePane('artifact');
    setSwitcherOpen(false);
  }, [review?.taskId, review?.tab, review?.artifactId]);

  const switcherStyle = useAnchoredPopover({
    open: switcherOpen && !!review,
    anchorRef: switcherBtnRef,
    popRef: switcherMenuRef,
    width: 296,
    align: 'left',
    placement: 'down',
    gap: 6,
    onClose: closeSwitcher,
  });

  const reviewTask = tl?.task;
  const activeArtifact = useMemo(
    () =>
      review?.tab === 'art'
        ? sessionArtifacts.find((a) => a.artifactId === review.artifactId) ??
          sessionArtifacts.find((a) => a.deliveryId === review.deliveryId) ??
          sessionArtifacts[0]
        : undefined,
    [review?.tab, review?.artifactId, review?.deliveryId, sessionArtifacts],
  );
  const activeDeliveryId = (review?.tab === 'art' ? activeArtifact?.deliveryId : undefined) ?? review?.deliveryId;
  const reviewProject = useMemo(
    () => (reviewTask ? boot.projects.find((p) => p.projectId === reviewTask.projectId) : undefined),
    [boot.projects, reviewTask],
  );
  const reviewFileCtx = useMemo(
    () =>
      resolveSessionFileContext({
        task: reviewTask,
        attempts: tl?.attempts,
        deliveryId: activeDeliveryId,
        deliveries: tl?.deliveries,
        project: reviewProject,
        machines: boot.machines,
        runtimeConfig: tl?.runtimeConfig,
        activeDutyMachineId: boot.setup?.activeDutyMachineId,
      }),
    [reviewTask, tl?.attempts, activeDeliveryId, tl?.deliveries, tl?.runtimeConfig, reviewProject, boot.machines, boot.setup?.activeDutyMachineId],
  );
  const reviewProjectRoots = useMemo(
    () => collectProjectMachineRoots(reviewProject, reviewFileCtx.machineId),
    [reviewProject, reviewFileCtx.machineId],
  );
  const reviewWorkspaceRoot = reviewFileCtx.worktreePath || reviewProjectRoots[0] || undefined;
  const reviewSshHost = useMdLinkRecommendedSshHost(
    reviewFileCtx.machineId,
    boot.machines,
    !!review && review.tab === 'art' && !!reviewFileCtx.machineId,
    boot.setup?.currentMachineId,
  );
  const reviewTaskId = review && reviewTask && !tlq.isPlaceholderData ? reviewTask.taskId : '';
  const reviewReadyWatermark =
    review && reviewTask && !tlq.isPlaceholderData ? renderedTimelineWatermark(reviewTask) : 0;

  useEffect(() => {
    if (!reviewTaskId || reviewReadyWatermark <= 0 || wide) return;
    const isConversationPaneVisible = () => {
      if (typeof window !== 'undefined' && typeof window.matchMedia === 'function') {
        if (window.matchMedia('(max-width: 860px)').matches && mobilePane !== 'session') {
          return false;
        }
      }
      const el = sessionPaneRef.current;
      if (!el) return false;
      if (typeof window !== 'undefined' && typeof window.getComputedStyle === 'function') {
        const st = window.getComputedStyle(el);
        if (st.display === 'none' || st.visibility === 'hidden') {
          return false;
        }
      }
      return true;
    };
    const markVisible = () => {
      if (typeof document !== 'undefined' && document.visibilityState !== 'visible') return;
      if (!isConversationPaneVisible()) return;
      markTaskSeen(reviewTaskId, reviewReadyWatermark);
    };
    markVisible();
    document.addEventListener('visibilitychange', markVisible);
    window.addEventListener('resize', markVisible);
    return () => {
      document.removeEventListener('visibilitychange', markVisible);
      window.removeEventListener('resize', markVisible);
    };
  }, [reviewTaskId, reviewReadyWatermark, wide, mobilePane, markTaskSeen]);

  if (!review) return null;

  const task = tl?.task;
  const isChildSession = !!task?.parentTaskId;
  const taskMark = task ? sessionMark(task, inboxByTask.get(task.taskId) ?? [], seenTasks) : null;
  const deliveries = tl?.deliveries ?? [];
  const formalCode = deliveries.filter((d) => !d.lateArrival && CODE_KINDS.has(d.kind));
  const latestCode =
    formalCode.find((d) => d.deliveryId === task?.latestDeliveryId) ??
    formalCode[formalCode.length - 1];
  const cr = tl?.codeReview ?? undefined;
  const hasCodeReview = cr ? cr.available : !!latestCode;
  const codeIns = cr ? (isChildSession ? cr.totalInsertions : cr.stepInsertions) : (latestCode?.manifest.insertions ?? 0);
  const codeDel = cr ? (isChildSession ? cr.totalDeletions : cr.stepDeletions) : (latestCode?.manifest.deletions ?? 0);

  const openDiffComments = (tl?.annotations ?? []).filter((a) => a.status === 'open' && a.source !== 'ryugi').length;

  const ratio = reviewRatios[review.tab];

  const fromPointer = (clientX: number) => {
    const rect = bodyRef.current?.getBoundingClientRect();
    if (rect && rect.width > 0) setRatio(review.tab, ((clientX - rect.left) / rect.width) * 100);
  };

  const currentTitle = review.tab === 'code' ? 'Source Review' : activeArtifact?.title ?? 'Artifacts';
  const canSwitch = (hasCodeReview ? 1 : 0) + sessionArtifacts.length > 1 || (review.tab === 'art' && hasCodeReview);

  const titleSwitcher = (
    <div className="ov-switcher-wrap">
      <button
        ref={switcherBtnRef}
        type="button"
        className={`ov-switcher-btn ${switcherOpen ? 'open' : ''}`}
        aria-haspopup={canSwitch ? 'menu' : undefined}
        aria-expanded={canSwitch ? switcherOpen : undefined}
        onClick={() => canSwitch && setSwitcherOpen((v) => !v)}
        style={!canSwitch ? { cursor: 'default' } : undefined}
      >
        {review.tab === 'code' ? <DiffIcon size={14} /> : <Layers size={14} strokeWidth={1.7} />}
        <span className="ov-switcher-title">{currentTitle}</span>
        {canSwitch && <ChevronDown size={13} strokeWidth={1.7} className="faint" />}
      </button>

      {switcherOpen &&
        canSwitch &&
        switcherStyle &&
        createPortal(
          <div ref={switcherMenuRef} className="ov-switcher-menu ov-switcher-portal" style={switcherStyle} role="menu">
            {hasCodeReview && (
              <>
                <div className="ov-menu-sec">代码</div>
                <button
                  type="button"
                  role="menuitem"
                  className={`ov-menu-item ${review.tab === 'code' ? 'active' : ''}`}
                  onClick={() => {
                    closeSwitcher();
                    openReview('code', review.taskId, undefined, undefined, isChildSession ? 'total' : 'step');
                  }}
                >
                  <DiffIcon size={13} />
                  <span className="ell grow">Source Review</span>
                  <span className="mono" style={{ fontSize: 11 }}>
                    <span className="add">+{codeIns}</span>{' '}
                    <span className="del">−{codeDel}</span>
                  </span>
                  {openDiffComments > 0 && (
                    <span className="ov-menu-badge">
                      <MessageSquare size={10} strokeWidth={1.8} />
                      {openDiffComments}
                    </span>
                  )}
                </button>
              </>
            )}

            {sessionArtifacts.length > 0 && (
              <>
                <div className="ov-menu-sec">Artifacts</div>
                {sessionArtifacts.map((art) => {
                  const isOn = review.tab === 'art' && activeArtifact?.artifactId === art.artifactId;
                  return (
                    <button
                      type="button"
                      role="menuitem"
                      key={art.artifactId}
                      className={`ov-menu-item ${isOn ? 'active' : ''}`}
                      onClick={() => {
                        closeSwitcher();
                        openReview('art', review.taskId, art.deliveryId, art.artifactId);
                      }}
                    >
                      <span className="dlv-kind-tag">{artifactShortLabel(art.kind)}</span>
                      <span className="ell grow">{art.title}</span>
                      {art.openAnnotations > 0 && (
                        <span className="ov-menu-badge">
                          <MessageSquare size={10} strokeWidth={1.8} />
                          {art.openAnnotations}
                        </span>
                      )}
                    </button>
                  );
                })}
              </>
            )}
          </div>,
          document.body,
        )}
    </div>
  );

  const leftHeaderEnd = (
    <>
      {review.tab === 'art' && (
        <button type="button" className="ib no-mobile" aria-label={wide ? '显示会话' : '全宽预览'}
          title={wide ? '显示会话' : '全宽预览'} onClick={() => setWide(!wide)}>
          {wide ? <Minimize2 size={14} /> : <Maximize2 size={14} />}
        </button>
      )}
      {wide && (
        <button type="button" className="ib no-mobile" aria-label="关闭审阅返回会话" onClick={close}>
          <X size={14} />
        </button>
      )}
      <div className="seg only-mobile">
        <button type="button" className={mobilePane === 'artifact' ? 'on' : ''} onClick={() => setMobilePane('artifact')}>
          审阅
        </button>
        <button type="button" className={mobilePane === 'session' ? 'on' : ''} onClick={() => setMobilePane('session')}>
          会话
        </button>
      </div>
      <button type="button" className="ib only-mobile" title="关闭审阅返回会话" aria-label="关闭审阅返回会话" onClick={close}>
        <X size={14} strokeWidth={1.6} />
      </button>
    </>
  );

  return (
    <div className="rev-layer" role="presentation">
      <div className="rev-scrim" onClick={close} />
      <section className="rev-dialog" role="dialog" aria-modal="true" aria-label="审阅浮层" data-review-overlay="true">
        <div
          ref={bodyRef}
          className={`rev-grid mobile-${mobilePane}${wide ? ' session-hidden' : ''}`}
          style={{ gridTemplateColumns: `minmax(360px, ${ratio}fr) 1px minmax(340px, ${100 - ratio}fr)` }}
        >
          {/* Left: Source Review or Artifacts */}
          <div className="rev-pane rev-left">
            {review.tab === 'code' ? (
              <CodeReviewPane
                taskId={review.taskId}
                displayOnly={tlq.isPlaceholderData}
                codeScope={review.codeScope}
                onChangeCodeScope={setCodeScope}
                tl={tl}
                boot={boot}
                onClose={close}
                titleSwitcher={titleSwitcher}
                headerEnd={leftHeaderEnd}
              />
            ) : (
              <MdLinkProvider
                taskId={review.taskId}
                machineId={reviewFileCtx.machineId}
                worktreePath={reviewFileCtx.worktreePath}
                workspaceRoot={reviewWorkspaceRoot}
                projectRoots={reviewProjectRoots}
                machines={boot.machines}
                hubCurrentMachineId={boot.setup?.currentMachineId}
                ideScheme={reviewFileCtx.ideScheme}
                recommendedSshHost={reviewSshHost}
              >
                <ArtifactsPane
                  taskId={review.taskId}
                  displayOnly={tlq.isPlaceholderData}
                  deliveryId={activeArtifact?.deliveryId ?? review.deliveryId ?? ''}
                  artifactId={activeArtifact?.artifactId ?? review.artifactId}
                  artifacts={sessionArtifacts}
                  tl={tl}
                  titleSwitcher={titleSwitcher}
                  headerEnd={leftHeaderEnd}
                />
              </MdLinkProvider>
            )}
          </div>

          {/* Resizable 1px split divider */}
          <div className="rev-div no-mobile">
            <div
              role="separator"
              aria-orientation="vertical"
              aria-label="调整审阅与会话比例"
              aria-valuemin={36}
              aria-valuemax={78}
              aria-valuenow={Math.round(ratio)}
              tabIndex={0}
              className="rev-handle"
              onPointerDown={(e) => {
                if (e.button !== 0) return;
                e.preventDefault();
                e.currentTarget.setPointerCapture(e.pointerId);
              }}
              onPointerMove={(e) => {
                if (e.currentTarget.hasPointerCapture(e.pointerId)) fromPointer(e.clientX);
              }}
              onPointerUp={(e) => {
                if (e.currentTarget.hasPointerCapture(e.pointerId)) e.currentTarget.releasePointerCapture(e.pointerId);
              }}
              onKeyDown={(e) => {
                const step = e.key === 'ArrowLeft' ? -4 : e.key === 'ArrowRight' ? 4 : 0;
                if (step === 0) return;
                e.preventDefault();
                setRatio(review.tab, ratio + step);
              }}
            />
          </div>

          {/* Right: Live Session */}
          <div ref={sessionPaneRef} className="rev-pane rev-right">
            <div className="rev-h">
              <div className="rev-sttl-wrap">
                <span className="rev-sttl ell" title={task?.goal}>
                  {task ? taskTitle(task) : '会话'}
                </span>
                {taskMark && <StatusMark mark={taskMark} />}
              </div>

              <div className="seg only-mobile" style={{ marginLeft: 'auto' }}>
                <button type="button" className={mobilePane === 'artifact' ? 'on' : ''} onClick={() => setMobilePane('artifact')}>
                  审阅
                </button>
                <button type="button" className={mobilePane === 'session' ? 'on' : ''} onClick={() => setMobilePane('session')}>
                  会话
                </button>
              </div>

              <div className="rev-h-acts">
                <button
                  type="button"
                  className="ib"
                  title="关闭审阅返回会话 (Esc)"
                  aria-label="关闭审阅返回会话"
                  onClick={close}
                >
                  <X size={14} strokeWidth={1.7} />
                </button>
              </div>
            </div>

            {tl ? (
              <SessionConversation taskId={review.taskId} tl={tl} boot={boot} compact displayOnly={tlq.isPlaceholderData} />
            ) : (
              <div className="empty">载入会话…</div>
            )}
          </div>
        </div>
      </section>
    </div>
  );
}
