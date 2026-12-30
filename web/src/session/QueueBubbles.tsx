import { Fragment, useMemo, useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { ArrowDown, ArrowUp, CornerDownLeft, Pencil, Undo2, Zap } from 'lucide-react';
import type { PendingInput } from '../generated/protocol';
import { SteerIcon } from '../components/Icons';
import { PromptAttachmentList } from '../components/MediaAttachments';
import { api, errMsg } from '../lib/api';
import { STAGE2_LABELS } from '../lib/commandReceipts';
import { hhmm, sourceLabel } from '../lib/format';
import {
  computeBubbleClusters,
  localCalendarDayKey,
  type ClusterNodeInput,
} from '../lib/humanPromptBlocks';
import { extractPromptAttachments } from '../lib/mediaUpload';
import { useResting, toast } from '../store/useWorkbenchStore';
import {
  DateDividerBar,
  HumanBubbleInner,
  MessageReadTick,
  PureUiSubmissionRail,
  clusterPosClass,
  isPureUiSubmissionMessage,
} from './TimelineContextBars';
import {
  isVoicePendingInject,
  isVoicePendingSteeringInFlight,
} from './voiceChatGrouping';

export { MessageReadTick, MessageReadTick as VoiceReadTick };

function reorderPendingIds(
  items: readonly PendingInput[],
  index: number,
  direction: 'up' | 'down',
): string[] | null {
  const target = direction === 'up' ? index - 1 : index + 1;
  if (index < 0 || target < 0 || target >= items.length) return null;
  const next = [...items];
  [next[index], next[target]] = [next[target], next[index]];
  return next.filter((it) => !it.inputId.startsWith('optimistic-')).map((it) => it.inputId);
}

/** Human / Delegated Agent pending inputs rendered independently at the tail of the conversation. */
export function QueueBubbles({
  taskId,
  items,
  displayOnly = false,
  busy,
  editingId,
  onEdit,
  resolveTaskTitle,
  onOpenTask,
  onJumpToAnchor,
  prevDayKey,
}: {
  taskId: string;
  items: PendingInput[];
  displayOnly?: boolean;
  busy: boolean;
  editingId: string | null;
  onEdit: (item: PendingInput) => void;
  resolveTaskTitle?: (taskId: string) => string;
  onOpenTask?: (taskId: string) => void;
  onJumpToAnchor?: (targetRef: string, fromEventId: string) => void;
  prevDayKey?: string;
}) {
  const resting = useResting();
  const qc = useQueryClient();
  const [pendingOps, setPendingOps] = useState<Record<string, 'steer' | 'delete' | 'up' | 'down'>>({});

  const refresh = () => {
    void qc.invalidateQueries({ queryKey: ['task-timeline', taskId] });
    void qc.invalidateQueries({ queryKey: ['bootstrap'] });
  };
  const act = useMutation({
    mutationFn: async (v: { op: 'steer' | 'delete' | 'up' | 'down'; item: PendingInput; itemIndex?: number }) => {
      if (v.op === 'steer') return api.steerQueueInput(taskId, v.item.inputId);
      if (v.op === 'delete') return api.deleteQueueInput(taskId, v.item.inputId);
      const nextIds = reorderPendingIds(items, v.itemIndex ?? -1, v.op);
      if (!nextIds) return null;
      return api.reorderQueue(taskId, nextIds);
    },
    onMutate: (v) => {
      setPendingOps((prev) => ({ ...prev, [v.item.inputId]: v.op }));
    },
    onSuccess: (_r, v) => {
      if (v.op === 'steer') toast(busy ? STAGE2_LABELS.steerQueued : '已提交发送 · 等待执行');
      if (v.op === 'delete') toast('已撤回');
      refresh();
    },
    onError: (e) => toast(errMsg(e), 'err'),
    onSettled: (_d, _e, v) => {
      setPendingOps((prev) => {
        if (!prev[v.item.inputId]) return prev;
        const next = { ...prev };
        delete next[v.item.inputId];
        return next;
      });
    },
  });

  const { dayBreakBefore, clusterMap } = useMemo(() => {
    const breaks = new Map<string, number>();
    const nodes: ClusterNodeInput[] = [];
    let runningDay = prevDayKey ?? '';

    for (const it of items) {
      const day = localCalendarDayKey(it.createdAt);
      const crossed = Boolean(day && runningDay && day !== runningDay);
      if (crossed) {
        breaks.set(it.inputId, it.createdAt);
      }
      if (day) runningDay = day;

      const delegatedFromId =
        typeof it.payload?.delegatedFromTaskId === 'string' ? it.payload.delegatedFromTaskId : '';
      const attachments = extractPromptAttachments(it.payload);
      const pureUi =
        !delegatedFromId && it.source === 'human' && editingId !== it.inputId
          ? isPureUiSubmissionMessage(it.body, attachments)
          : null;
      nodes.push({
        key: it.inputId,
        role: pureUi || delegatedFromId ? 'other' : 'user',
        timestamp: it.createdAt,
        breaksBefore: crossed,
      });
    }
    return {
      dayBreakBefore: breaks,
      clusterMap: computeBubbleClusters(nodes),
    };
  }, [items, prevDayKey, editingId]);

  if (items.length === 0) return null;
  const multi = items.length >= 2 && !items.some((item) => item.inputId.startsWith('optimistic-'));

  return (
    <div className="queue it" aria-label="待发送消息">
      {items.map((it, itemIndex) => {
        const sending = it.inputId.startsWith('optimistic-');
        const pendingOp = pendingOps[it.inputId];
        const delegatedFromId =
          typeof it.payload?.delegatedFromTaskId === 'string' ? it.payload.delegatedFromTaskId : '';
        const senderTitle = delegatedFromId
          ? resolveTaskTitle?.(delegatedFromId) || delegatedFromId
          : '';
        const showSource = !delegatedFromId && it.source !== 'human';
        const isInjectPending = isVoicePendingInject(it, busy);
        const isSteeringInFlight = isVoicePendingSteeringInFlight(it, busy);
        const noteText = sending
          ? '发送中…'
          : pendingOp === 'steer'
            ? '打断中…'
            : pendingOp === 'delete'
              ? '移出中…'
              : pendingOp
                ? '更新中…'
                : isSteeringInFlight
                  ? '并入中…'
                  : isInjectPending
                    ? '待并入…'
                    : '下一轮发出';
        const isVoiceOrigin = it.payload?.voiceMode === true;
        const pendingAttachments = extractPromptAttachments(it.payload);
        const pureUi =
          !delegatedFromId && it.source === 'human' && editingId !== it.inputId
            ? isPureUiSubmissionMessage(it.body, pendingAttachments)
            : null;
        const dayBreakTs = dayBreakBefore.get(it.inputId);
        const cluster = clusterMap.get(it.inputId);

        const actionsEl =
          !sending && !displayOnly && !isSteeringInFlight ? (
            <div
              className="qb-float-acts qacts"
              role="toolbar"
              aria-label="待发送消息操作"
              inert={resting}
            >
              {isInjectPending ? (
                <button
                  type="button"
                  className="qa steer interrupt-now"
                  disabled={resting || act.isPending || !!pendingOp}
                  onClick={() => act.mutate({ op: 'steer', item: it })}
                  title="立即停止当前工具，硬打断并重发这条消息"
                >
                  <Zap size={11.5} strokeWidth={2} aria-hidden="true" /> 立即打断
                </button>
              ) : (
                <button
                  type="button"
                  className="qa steer"
                  disabled={act.isPending || !!pendingOp}
                  onClick={() => act.mutate({ op: 'steer', item: it })}
                  title="打断当前轮，优先执行"
                >
                  <SteerIcon size={12} /> {busy ? '打断并发送' : '立即发'}
                </button>
              )}
              {it.kind === 'followup' && (
                <button
                  type="button"
                  className="qa"
                  disabled={act.isPending || editingId !== null}
                  onClick={() => onEdit(it)}
                  title="编辑"
                >
                  <Pencil size={12} strokeWidth={1.6} /> 编辑
                </button>
              )}
              {multi && (
                <>
                  <button
                    type="button"
                    className="qa"
                    disabled={act.isPending || itemIndex === 0}
                    onClick={() => act.mutate({ op: 'up', item: it, itemIndex })}
                    title="上移"
                  >
                    <ArrowUp size={12} strokeWidth={1.6} />
                  </button>
                  <button
                    type="button"
                    className="qa"
                    disabled={act.isPending || itemIndex === items.length - 1}
                    onClick={() => act.mutate({ op: 'down', item: it, itemIndex })}
                    title="下移"
                  >
                    <ArrowDown size={12} strokeWidth={1.6} />
                  </button>
                </>
              )}
              <button
                type="button"
                className="qa danger"
                disabled={act.isPending || editingId === it.inputId}
                onClick={() => act.mutate({ op: 'delete', item: it })}
                title="撤回"
              >
                <Undo2 size={12} strokeWidth={1.6} /> 撤回
              </button>
            </div>
          ) : null;

        if (pureUi) {
          return (
            <Fragment key={it.inputId}>
              {dayBreakTs !== undefined && <DateDividerBar timestamp={dayBreakTs} />}
              <PureUiSubmissionRail
                ui={pureUi}
                timestamp={it.createdAt}
                receiptState="sent"
                receiptLabel={noteText}
                pendingInputId={it.inputId}
                pendingMode={isInjectPending ? 'inject' : 'queue'}
                pendingStatus={noteText}
                footer={actionsEl}
              />
            </Fragment>
          );
        }

        return (
          <Fragment key={it.inputId}>
            {dayBreakTs !== undefined && <DateDividerBar timestamp={dayBreakTs} />}
            <div
              data-pending-input-id={it.inputId}
              data-pending-mode={isInjectPending ? 'inject' : 'queue'}
              data-pending-status={noteText}
              data-voice-origin={isVoiceOrigin ? 'true' : undefined}
              data-cluster-pos={cluster?.pos ?? 'single'}
              className={`qb ${clusterPosClass(cluster?.pos)} ${isVoiceOrigin ? 'is-voice-qb' : ''} ${delegatedFromId ? 'is-delegated' : ''} ${isInjectPending ? 'is-inject-pending' : ''} ${editingId === it.inputId ? 'editing' : ''}`}
            >
              {delegatedFromId ? (
                <div className="src qb-delegated-src">
                  <CornerDownLeft size={11} strokeWidth={1.8} className="comm-dir-ico is-in" aria-hidden="true" />
                  {onOpenTask ? (
                    <button
                      type="button"
                      className="qb-delegated-link ell"
                      title={senderTitle}
                      onClick={() => onOpenTask(delegatedFromId)}
                    >
                      {senderTitle}
                    </button>
                  ) : (
                    <span className="ell">{senderTitle}</span>
                  )}
                </div>
              ) : showSource ? (
                <div className="src">{sourceLabel(it.source)}</div>
              ) : null}
              {pendingAttachments.length > 0 && (
                <PromptAttachmentList attachments={pendingAttachments} align="end" />
              )}
              {editingId === it.inputId || it.body.trim() || pendingAttachments.length === 0 ? (
                <div className="bub">
                  {editingId === it.inputId ? (
                    <>
                      <span className="bub-body-flow">
                        <span className="bub-prose">正在下方编辑…</span>
                        <span className="bub-meta-spacer" aria-hidden="true" />
                      </span>
                      <span className="bub-inline-meta" data-inline-meta="true">
                        {hhmm(it.createdAt) && <span className="umeta-time mono">{hhmm(it.createdAt)}</span>}
                        <MessageReadTick state="sent" label={noteText} />
                      </span>
                    </>
                  ) : (
                    <HumanBubbleInner
                      rawText={it.body}
                      attachments={pendingAttachments}
                      voiceOrigin={isVoiceOrigin}
                      timestamp={it.createdAt}
                      receiptState="sent"
                      receiptLabel={noteText}
                      sourceId={it.inputId}
                      onJumpToAnchor={onJumpToAnchor}
                    />
                  )}
                </div>
              ) : (
                <div className="umeta is-media-only-meta">
                  <span className="umeta-time mono">{hhmm(it.createdAt)}</span>
                  <MessageReadTick state="sent" label={noteText} />
                </div>
              )}
              {actionsEl}
            </div>
          </Fragment>
        );
      })}
    </div>
  );
}
