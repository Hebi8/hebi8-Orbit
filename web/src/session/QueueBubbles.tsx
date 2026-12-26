import { useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { ArrowDown, ArrowUp, AudioLines, CornerDownLeft, Pencil, Undo2, Zap } from 'lucide-react';
import type { PendingInput } from '../generated/protocol';
import { SteerIcon } from '../components/Icons';
import { PromptAttachmentList } from '../components/MediaAttachments';
import { api, errMsg } from '../lib/api';
import { STAGE2_LABELS } from '../lib/commandReceipts';
import { sourceLabel } from '../lib/format';
import { extractPromptAttachments } from '../lib/mediaUpload';
import { useResting, toast } from '../store/useWorkbenchStore';

/** Human / Delegated Agent pending inputs rendered at the tail of the conversation. */
export function QueueBubbles({
  taskId,
  items,
  displayOnly = false,
  busy,
  editingId,
  onEdit,
  resolveTaskTitle,
  onOpenTask,
}: {
  taskId: string;
  items: PendingInput[];
  displayOnly?: boolean;
  busy: boolean;
  editingId: string | null;
  onEdit: (item: PendingInput) => void;
  resolveTaskTitle?: (taskId: string) => string;
  onOpenTask?: (taskId: string) => void;
}) {
  const resting = useResting();
  const qc = useQueryClient();
  const [pendingOps, setPendingOps] = useState<Record<string, 'steer' | 'delete' | 'up' | 'down'>>({});
  const refresh = () => {
    void qc.invalidateQueries({ queryKey: ['task-timeline', taskId] });
    void qc.invalidateQueries({ queryKey: ['bootstrap'] });
  };
  const act = useMutation({
    mutationFn: async (v: { op: 'steer' | 'delete' | 'up' | 'down'; item: PendingInput }) => {
      if (v.op === 'steer') return api.steerQueueInput(taskId, v.item.inputId);
      if (v.op === 'delete') return api.deleteQueueInput(taskId, v.item.inputId);
      const ids = items.map((i) => i.inputId);
      const idx = ids.indexOf(v.item.inputId);
      const to = v.op === 'up' ? idx - 1 : idx + 1;
      if (idx < 0 || to < 0 || to >= ids.length) return null;
      [ids[idx], ids[to]] = [ids[to], ids[idx]];
      return api.reorderQueue(taskId, ids);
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

  if (items.length === 0) return null;
  const multi = items.length >= 2 && !items.some((item) => item.inputId.startsWith('optimistic-'));

  return (
    <div className="queue it" aria-label="待发送消息">
      {items.map((it, i) => {
        const sending = it.inputId.startsWith('optimistic-');
        const pendingOp = pendingOps[it.inputId];
        const delegatedFromId =
          typeof it.payload?.delegatedFromTaskId === 'string' ? it.payload.delegatedFromTaskId : '';
        const senderTitle = delegatedFromId
          ? resolveTaskTitle?.(delegatedFromId) || delegatedFromId
          : '';
        const showSource = !delegatedFromId && it.source !== 'human';
        const isInjectPending =
          busy &&
          it.source === 'human' &&
          it.kind === 'followup' &&
          it.payload?.mode === 'inject';
        const isSteeringInFlight =
          isInjectPending &&
          typeof it.payload?.steeringInFlightAttemptId === 'string' &&
          it.payload.steeringInFlightAttemptId.trim() !== '';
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
        return (
          <div
            key={it.inputId}
            data-pending-input-id={it.inputId}
            data-pending-mode={isInjectPending ? 'inject' : 'queue'}
            data-voice-origin={isVoiceOrigin ? 'true' : undefined}
            className={`qb ${delegatedFromId ? 'is-delegated' : ''} ${isInjectPending ? 'is-inject-pending' : ''} ${editingId === it.inputId ? 'editing' : ''}`}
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
            {(() => {
              const pendingAttachments = extractPromptAttachments(it.payload);
              return (
                <>
                  {pendingAttachments.length > 0 && (
                    <PromptAttachmentList attachments={pendingAttachments} align="end" />
                  )}
                  {(editingId === it.inputId || it.body.trim() || pendingAttachments.length === 0) && (
                    <div className="bub">
                      {isVoiceOrigin && editingId !== it.inputId && (
                        <span className="voice-origin-ico" title="语音输入" aria-label="语音输入">
                          <AudioLines size={12.5} strokeWidth={1.85} aria-hidden="true" />
                        </span>
                      )}
                      {editingId === it.inputId ? '正在下方编辑…' : it.body}
                    </div>
                  )}
                </>
              );
            })()}
            <div className="qb-foot">
              <div className="qb-foot-live">
                <span className={`qb-note ${isInjectPending ? 'is-inject-pending' : ''}`}>{noteText}</span>
                {isInjectPending && !sending && !displayOnly && (
                  <button
                    type="button"
                    className="qa steer interrupt-now"
                    disabled={resting || act.isPending || !!pendingOp}
                    onClick={() => act.mutate({ op: 'steer', item: it })}
                    title="立即停止当前工具，硬打断并重发这条消息"
                  >
                    <Zap size={11.5} strokeWidth={2} aria-hidden="true" /> 立即打断
                  </button>
                )}
              </div>
              {!sending && !displayOnly && !isSteeringInFlight && <div className="qacts" inert={resting}>
                {!isInjectPending && (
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
                      disabled={act.isPending || i === 0}
                      onClick={() => act.mutate({ op: 'up', item: it })}
                      title="上移"
                    >
                      <ArrowUp size={12} strokeWidth={1.6} />
                    </button>
                    <button
                      type="button"
                      className="qa"
                      disabled={act.isPending || i === items.length - 1}
                      onClick={() => act.mutate({ op: 'down', item: it })}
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
              </div>}
            </div>
          </div>
        );
      })}
    </div>
  );
}
