import { useContext, useEffect, useMemo, useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Activity, ChevronRight, Square, X } from 'lucide-react';
import type {
  AttemptView,
  ChildResultMeta,
  ChildTaskView,
  MachineView,
  TaskTimelineResponse,
} from '../generated/protocol';
import { useAttemptRaw } from '../hooks/queries';
import { ADAPTER_LABELS } from '../lib/agentCaps';
import { api, errMsg } from '../lib/api';
import {
  attemptStateLabel,
  childSessionMark,
  childStateLabel,
  cleanMachineName,
  formatTurnTokenMeta,
  hhmm,
  isAttemptLive,
  isChildStateLive,
  taskTitle,
} from '../lib/format';
import {
  buildSegments,
  mergeTurnSegmentEvents,
  projectTurnMessages,
  selectTurnReply,
  type WorkItem,
} from '../lib/segments';
import {
  cleanWakeupPrompt,
  indexChildReceiptBodies,
  isNonHumanWakeupAttempt,
  resolveChildReceiptBody,
} from '../lib/wakeup';
import { formatProcessSummary, ProcessStepsList } from '../session/ProcessSteps';
import { toast, useResting } from '../store/useWorkbenchStore';
import { Md, MdLinkContext, MdLinkProvider } from './Md';
import { StatusMark } from './StatusMark';

function formatElapsed(ms: number): string {
  const seconds = Math.max(0, Math.floor(ms / 1000));
  return seconds < 60 ? `${seconds}s` : `${Math.floor(seconds / 60)}m ${seconds % 60}s`;
}

export interface Hebi8RunInspectorProps {
  taskId: string;
  attempt: AttemptView;
  tl: TaskTimelineResponse;
  dispatchedChildren: readonly ChildTaskView[];
  machines?: readonly MachineView[];
  readOnly?: boolean;
  onOpenChild?: (childTaskId: string) => void;
  onClose: () => void;
}

/**
 * On-demand Run Inspector rendered inside PAPage's right dock:
 * keeps Hebi8's main chat stream clean while exposing thoughts, tool calls,
 * inbound background branch receipts, and live hidden sub-tasks with stop controls.
 */
export function Hebi8RunInspector({
  taskId,
  attempt,
  tl,
  dispatchedChildren,
  machines,
  readOnly = false,
  onOpenChild,
  onClose,
}: Hebi8RunInspectorProps) {
  const qc = useQueryClient();
  const resting = useResting();
  const parentLinkCtx = useContext(MdLinkContext);
  const live = isAttemptLive(attempt.state);
  const raw = useAttemptRaw(attempt.attemptId, { enabled: true, live, immutable: !live });
  const [cancellingIds, setCancellingIds] = useState<ReadonlySet<string>>(() => new Set());
  const [now, setNow] = useState(Date.now());

  useEffect(() => {
    if (!live) return;
    const id = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(id);
  }, [live]);

  const savedProse = useMemo(
    () => tl.events.filter((e) => e.attemptId === attempt.attemptId && e.kind === 'acp.message_batch'),
    [tl.events, attempt.attemptId],
  );
  const segs = useMemo(
    () =>
      buildSegments(
        mergeTurnSegmentEvents(raw.data ?? savedProse, tl.events, attempt.attemptId),
        tl.inTurnInputs?.filter((input) => input.attemptId === attempt.attemptId),
      ),
    [raw.data, savedProse, tl.events, tl.inTurnInputs, attempt.attemptId],
  );
  const isNonHumanWakeup = isNonHumanWakeupAttempt(attempt, attempt.promptText);
  const replyEventId = tl.replyEventIds?.[attempt.attemptId];
  const reply = useMemo(() => selectTurnReply(segs, live, replyEventId), [segs, live, replyEventId]);
  const visible = useMemo(
    () =>
      projectTurnMessages(segs, reply, live, {
        isPA: true,
        isNonHumanWakeup,
        isSubscribedWakeup: attempt.turnPresenceMode === 'subscribed_wakeup',
      }),
    [segs, reply, live, isNonHumanWakeup, attempt.turnPresenceMode],
  );

  const workItems = useMemo<WorkItem[]>(
    () => visible.flatMap((s) => (s.kind === 'work' ? s.items : [])),
    [visible],
  );
  const thoughtCount = useMemo(() => workItems.filter((item) => item.kind === 'thought').length, [workItems]);
  const stepCount = useMemo(() => workItems.filter((item) => item.kind === 'tool').length, [workItems]);

  const attemptChildResults = useMemo<ChildResultMeta[]>(() => {
    if (attempt.childResults && attempt.childResults.length > 0) return attempt.childResults;
    if (attempt.childResult) return [attempt.childResult];
    return [];
  }, [attempt.childResults, attempt.childResult]);

  const receiptBodyByKey = useMemo(
    () => (attemptChildResults.length > 0 ? indexChildReceiptBodies(tl.events) : new Map<string, string>()),
    [attemptChildResults.length, tl.events],
  );

  const cancelChildMut = useMutation({
    mutationFn: (childTaskId: string) => api.cancelTask(childTaskId, 'stopped from run inspector'),
    onMutate: (childTaskId) => {
      setCancellingIds((prev) => {
        const next = new Set(prev);
        next.add(childTaskId);
        return next;
      });
    },
    onSuccess: (res) => {
      const immediate = (res as { immediateState?: string } | undefined)?.immediateState;
      toast(immediate === 'cancelled' ? '已停止后台任务' : '已请求停止');
      void qc.invalidateQueries({ queryKey: ['task-timeline', taskId] });
      void qc.invalidateQueries({ queryKey: ['task-children', taskId] });
      void qc.invalidateQueries({ queryKey: ['hebi8-main'] });
      void qc.invalidateQueries({ queryKey: ['bootstrap'] });
    },
    onError: (e) => toast(errMsg(e), 'err'),
    onSettled: (_data, _err, childTaskId) => {
      setCancellingIds((prev) => {
        if (!prev.has(childTaskId)) return prev;
        const next = new Set(prev);
        next.delete(childTaskId);
        return next;
      });
    },
  });

  const turnTokenMeta = useMemo(
    () => formatTurnTokenMeta(attempt.tokenUsage, attempt.sessionResetReason),
    [attempt.tokenUsage, attempt.sessionResetReason],
  );
  const elapsedMs = (live ? now : attempt.finishedAt ?? attempt.startedAt) - attempt.startedAt;
  const stepSummary = formatProcessSummary(thoughtCount, stepCount, workItems.length > 0);

  const fallbackWakeupBody =
    attemptChildResults.length === 0 && attempt.triggerKind === 'child_result' && attempt.promptText?.trim()
      ? cleanWakeupPrompt(attempt.promptText).bodyMd
      : '';

  return (
    <aside className="h8-drawer h8-run-inspector" aria-label="运行详情">
      <div className="h8-drawer-hd">
        <div className="h8-drawer-title">
          <Activity size={13.5} strokeWidth={1.7} />
          <span>运行详情</span>
          <span className="h8-drawer-meta mono">
            #{attempt.attemptNo}
            {attempt.startedAt > 0 ? ` · ${hhmm(attempt.startedAt)}` : ''}
            {elapsedMs > 0 ? ` · ${formatElapsed(elapsedMs)}` : ''}
          </span>
        </div>
        <div className="h8-drawer-hd-acts">
          {live && <span className="h8-drawer-meta">{attemptStateLabel(attempt.state)}</span>}
          <button type="button" className="ib" title="关闭运行详情" aria-label="关闭运行详情" onClick={onClose}>
            <X size={14} strokeWidth={1.7} />
          </button>
        </div>
      </div>

      <div className="h8-run-body">
        {(attemptChildResults.length > 0 || fallbackWakeupBody) && (
          <section className="h8-run-sec" aria-label="后台分支回传">
            <div className="h8-run-sec-hd">
              <span>后台分支回传</span>
              {attemptChildResults.length > 0 && <span className="mono">{attemptChildResults.length}</span>}
            </div>
            {attemptChildResults.length > 0 ? (
              attemptChildResults.map((cr, idx) => {
                const body = resolveChildReceiptBody(cr, receiptBodyByKey);
                return (
                  <div className="h8-run-receipt" key={cr.childAttemptId || `${cr.msgId || cr.childTaskId}:${idx}`}>
                    <div className="h8-run-receipt-hd">
                      <span className="ell">{cr.childTitle || cr.childTaskId || '后台分支'}</span>
                      {cr.childState && (
                        <span className="faint" style={{ fontSize: 11, flex: 'none' }}>
                          {attemptStateLabel(cr.childState)}
                        </span>
                      )}
                    </div>
                    {body && (
                      <div className="h8-run-receipt-body">
                        <Md text={body} />
                      </div>
                    )}
                  </div>
                );
              })
            ) : (
              <div className="h8-run-receipt">
                <div className="h8-run-receipt-body">
                  <Md text={fallbackWakeupBody} />
                </div>
              </div>
            )}
          </section>
        )}

        {dispatchedChildren.length > 0 && (
          <section className="h8-run-sec" aria-label="后台子任务">
            <div className="h8-run-sec-hd">
              <span>后台子任务</span>
              <span className="mono">{dispatchedChildren.length}</span>
            </div>
            <div className="h8-run-children">
              {dispatchedChildren.map((child) => {
                const title = taskTitle(child);
                const childLive = isChildStateLive(child.state);
                const cancelling = cancellingIds.has(child.taskId);
                const mach = machines?.find((m) => m.machineId === child.machineId);
                const machName = mach ? mach.displayAlias?.trim() || cleanMachineName(mach) : child.machineId || '';
                const adpLabel = child.preferredAdapter
                  ? ADAPTER_LABELS[child.preferredAdapter] ?? child.preferredAdapter
                  : '';
                const meta = [
                  childStateLabel(child.state, child.openApprovalCount),
                  machName,
                  adpLabel,
                  child.currentStep?.trim() || '',
                ]
                  .filter(Boolean)
                  .join(' · ');
                return (
                  <div className="h8-run-child" key={child.taskId} data-bg-child-id={child.taskId}>
                    {onOpenChild ? (
                      <button
                        type="button"
                        className="h8-run-child-main h8-run-child-btn"
                        title={child.goal || title}
                        aria-label={`查看后台子任务 ${title}`}
                        onClick={() => onOpenChild(child.taskId)}
                      >
                        <span className="h8-run-child-btn-body">
                          <span className="h8-run-child-top">
                            <StatusMark mark={childSessionMark(child)} />
                            <span className="h8-run-child-ttl ell">{title}</span>
                          </span>
                          <span className="h8-run-child-meta ell">{meta}</span>
                        </span>
                        <ChevronRight size={13} strokeWidth={1.7} className="h8-run-child-chev" aria-hidden="true" />
                      </button>
                    ) : (
                      <div className="h8-run-child-main">
                        <div className="h8-run-child-top">
                          <StatusMark mark={childSessionMark(child)} />
                          <span className="h8-run-child-ttl ell" title={child.goal || title}>
                            {title}
                          </span>
                        </div>
                        <div className="h8-run-child-meta ell">{meta}</div>
                      </div>
                    )}
                    {childLive && (
                      <button
                        type="button"
                        className="btn ghost sm"
                        disabled={readOnly || resting || cancelling}
                        aria-label={`停止后台任务 ${title}`}
                        onClick={() => cancelChildMut.mutate(child.taskId)}
                      >
                        <Square size={10} fill="currentColor" strokeWidth={0} aria-hidden="true" />
                        <span>{cancelling ? '停止中…' : '停止'}</span>
                      </button>
                    )}
                  </div>
                );
              })}
            </div>
          </section>
        )}

        <section className="h8-run-sec" aria-label="执行过程">
          <div className="h8-run-sec-hd">
            <span>执行过程{stepSummary ? ` · ${stepSummary}` : ''}</span>
          </div>

          {raw.isLoading && !raw.data && workItems.length === 0 ? (
            <div className="faint" style={{ fontSize: 12 }}>
              载入执行过程…
            </div>
          ) : workItems.length === 0 ? (
            <div className="faint" style={{ fontSize: 12 }}>
              本轮暂无内部工具或思考步骤
            </div>
          ) : (
            <MdLinkProvider
              taskId={taskId}
              attemptId={attempt.attemptId}
              machineId={attempt.machineId || parentLinkCtx.machineId}
              worktreePath={attempt.worktreePath || parentLinkCtx.worktreePath}
              machines={machines ? [...machines] : parentLinkCtx.machines}
            >
              <ProcessStepsList
                items={workItems}
                tokenMeta={turnTokenMeta}
                resetKey={attempt.attemptId}
              />
            </MdLinkProvider>
          )}
        </section>
      </div>
    </aside>
  );
}
