import { useMemo, useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { ArrowDown, ArrowUp, AudioLines, Check, CheckCheck, CornerDownLeft, Pencil, Undo2, Zap } from 'lucide-react';
import type { PendingInput } from '../generated/protocol';
import { SteerIcon } from '../components/Icons';
import { PromptAttachmentList } from '../components/MediaAttachments';
import { api, errMsg } from '../lib/api';
import { STAGE2_LABELS } from '../lib/commandReceipts';
import { hhmm, sourceLabel } from '../lib/format';
import { extractPromptAttachments } from '../lib/mediaUpload';
import { useResting, toast } from '../store/useWorkbenchStore';
import {
  computeReorderedPendingIds,
  groupQueueVoiceBubbles,
  isVoicePendingInject,
  isVoicePendingSteeringInFlight,
  resolveActionableVoicePendingItems,
} from './voiceChatGrouping';

/** Telegram-style single/double check receipt indicator for voice human bubbles. */
export function VoiceReadTick({ state }: { state: 'sent' | 'read' }) {
  if (state === 'sent') {
    return (
      <span
        className="voice-read-tick is-sent"
        data-read-receipt="sent"
        role="img"
        aria-label="已发送，等待模型读取"
        title="已发送，等待模型读取"
      >
        <Check size={13} strokeWidth={2} aria-hidden="true" />
      </span>
    );
  }
  return (
    <span
      className="voice-read-tick is-read"
      data-read-receipt="read"
      role="img"
      aria-label="模型已读"
      title="模型已读"
    >
      <CheckCheck size={13.5} strokeWidth={2} aria-hidden="true" />
    </span>
  );
}

/**
 * Shared hover pending-input action bar for voice bubbles (both unfused solid QueueBubbles
 * and trailing pending voice clauses fused into the active turn's open `.it.u` bubble).
 * Filters per-item eligibility so one steering-in-flight or optimistic item never locks out sibling items.
 */
export function VoicePendingActions({
  taskId,
  pendingItems,
  busy,
  displayOnly = false,
  editingId = null,
  onEdit,
  reorder,
}: {
  taskId: string;
  pendingItems: readonly PendingInput[];
  busy: boolean;
  displayOnly?: boolean;
  editingId?: string | null;
  onEdit?: (item: PendingInput) => void;
  reorder?: {
    canUp: boolean;
    canDown: boolean;
    busy: boolean;
    onUp: () => void;
    onDown: () => void;
  };
}) {
  const resting = useResting();
  const qc = useQueryClient();
  const [pendingOp, setPendingOp] = useState<'steer' | 'delete' | null>(null);

  const act = useMutation({
    mutationFn: async (v: { op: 'steer' | 'delete'; targets: PendingInput[] }) => {
      if (v.op === 'steer') return api.steerQueueInput(taskId, v.targets[0].inputId);
      return Promise.all(v.targets.map((target) => api.deleteQueueInput(taskId, target.inputId)));
    },
    onMutate: (v) => setPendingOp(v.op),
    onSuccess: (_r, v) => {
      if (v.op === 'steer') toast(busy ? STAGE2_LABELS.steerQueued : '已提交发送 · 等待执行');
      if (v.op === 'delete') toast('已撤回');
      void qc.invalidateQueries({ queryKey: ['task-timeline', taskId] });
      void qc.invalidateQueries({ queryKey: ['bootstrap'] });
    },
    onError: (e) => toast(errMsg(e), 'err'),
    onSettled: () => setPendingOp(null),
  });

  const actionable = useMemo(
    () => resolveActionableVoicePendingItems(pendingItems, busy),
    [pendingItems, busy],
  );
  if (displayOnly || actionable.length === 0) return null;

  const steerTarget = actionable[0];
  const steerIsInject = isVoicePendingInject(steerTarget, busy);
  const editTarget = [...actionable].reverse().find((x) => x.kind === 'followup') ?? null;
  const opBusy = act.isPending || !!pendingOp || Boolean(reorder?.busy);

  return (
    <div className="qacts" inert={resting}>
      {steerIsInject ? (
        <button
          type="button"
          className="qa steer interrupt-now"
          disabled={opBusy}
          onClick={() => act.mutate({ op: 'steer', targets: [steerTarget] })}
          title="立即停止当前工具，硬打断并重发这条消息"
        >
          <Zap size={11.5} strokeWidth={2} aria-hidden="true" /> 立即打断
        </button>
      ) : (
        <button
          type="button"
          className="qa steer"
          disabled={opBusy}
          onClick={() => act.mutate({ op: 'steer', targets: [steerTarget] })}
          title="打断当前轮，优先执行"
        >
          <SteerIcon size={12} /> {busy ? '打断并发送' : '立即发'}
        </button>
      )}
      {editTarget && onEdit && (
        <button
          type="button"
          className="qa"
          disabled={opBusy || editingId !== null}
          onClick={() => onEdit(editTarget)}
          title="编辑"
        >
          <Pencil size={12} strokeWidth={1.6} /> 编辑
        </button>
      )}
      {reorder && (
        <>
          <button
            type="button"
            className="qa"
            disabled={opBusy || !reorder.canUp}
            onClick={reorder.onUp}
            title="上移"
          >
            <ArrowUp size={12} strokeWidth={1.6} />
          </button>
          <button
            type="button"
            className="qa"
            disabled={opBusy || !reorder.canDown}
            onClick={reorder.onDown}
            title="下移"
          >
            <ArrowDown size={12} strokeWidth={1.6} />
          </button>
        </>
      )}
      <button
        type="button"
        className="qa danger"
        disabled={opBusy}
        onClick={() => act.mutate({ op: 'delete', targets: actionable })}
        title="撤回"
      >
        <Undo2 size={12} strokeWidth={1.6} /> 撤回
      </button>
    </div>
  );
}

/** Human / Delegated Agent pending inputs rendered at the tail of the conversation. */
export function QueueBubbles({
  taskId,
  items,
  allItems,
  displayOnly = false,
  busy,
  editingId,
  onEdit,
  resolveTaskTitle,
  onOpenTask,
}: {
  taskId: string;
  items: PendingInput[];
  allItems?: readonly PendingInput[];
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
  const entries = useMemo(() => groupQueueVoiceBubbles(items, editingId), [items, editingId]);
  const fullItems = allItems ?? items;
  const refresh = () => {
    void qc.invalidateQueries({ queryKey: ['task-timeline', taskId] });
    void qc.invalidateQueries({ queryKey: ['bootstrap'] });
  };
  const act = useMutation({
    mutationFn: async (v: { op: 'steer' | 'delete' | 'up' | 'down'; item: PendingInput; entryIndex?: number }) => {
      if (v.op === 'steer') return api.steerQueueInput(taskId, v.item.inputId);
      if (v.op === 'delete') return api.deleteQueueInput(taskId, v.item.inputId);
      const nextIds = computeReorderedPendingIds(entries, fullItems, v.entryIndex ?? -1, v.op);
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

  if (items.length === 0) return null;
  const multi = entries.length >= 2 && !fullItems.some((item) => item.inputId.startsWith('optimistic-'));

  return (
    <div className="queue it" aria-label="待发送消息">
      {entries.map((entry, entryIndex) => {
        if (entry.kind === 'voiceGroup') {
          const first = entry.items[0];
          const last = entry.items[entry.items.length - 1];
          const isInjectPending = entry.items.some((it) => isVoicePendingInject(it, busy));
          const allMovable =
            multi && entry.items.every((it) => !it.inputId.startsWith('optimistic-') && !isVoicePendingSteeringInFlight(it, busy));
          const reorderOp = entry.items.some((it) => Boolean(pendingOps[it.inputId]));
          return (
            <div
              key={first.inputId}
              data-pending-input-id={first.inputId}
              data-pending-input-ids={entry.items.length > 1 ? entry.items.map((x) => x.inputId).join(' ') : undefined}
              data-pending-mode={isInjectPending ? 'inject' : 'queue'}
              data-voice-origin="true"
              className={`qb is-voice-qb ${isInjectPending ? 'is-inject-pending' : ''}`}
            >
              {entry.attachments.length > 0 && (
                <PromptAttachmentList attachments={entry.attachments} align="end" />
              )}
              {(entry.body || entry.attachments.length === 0) && (
                <div className="bub is-voice-solid">
                  <span className="voice-origin-ico" title="语音输入" aria-label="语音输入">
                    <AudioLines size={12.5} strokeWidth={1.85} aria-hidden="true" />
                  </span>
                  {entry.body}
                </div>
              )}
              <div className="qb-foot is-voice-foot">
                <VoicePendingActions
                  taskId={taskId}
                  pendingItems={entry.items}
                  busy={busy}
                  displayOnly={displayOnly}
                  editingId={editingId}
                  onEdit={onEdit}
                  reorder={
                    allMovable
                      ? {
                          canUp: entryIndex > 0,
                          canDown: entryIndex < entries.length - 1,
                          busy: act.isPending || reorderOp,
                          onUp: () => act.mutate({ op: 'up', item: first, entryIndex }),
                          onDown: () => act.mutate({ op: 'down', item: first, entryIndex }),
                        }
                      : undefined
                  }
                />
                <div className="qb-foot-live">
                  <span className="umeta-time mono">{hhmm(last.createdAt)}</span>
                  <VoiceReadTick state="sent" />
                </div>
              </div>
            </div>
          );
        }

        const it = entry.item;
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
                      disabled={act.isPending || entryIndex === 0}
                      onClick={() => act.mutate({ op: 'up', item: it, entryIndex })}
                      title="上移"
                    >
                      <ArrowUp size={12} strokeWidth={1.6} />
                    </button>
                    <button
                      type="button"
                      className="qa"
                      disabled={act.isPending || entryIndex === entries.length - 1}
                      onClick={() => act.mutate({ op: 'down', item: it, entryIndex })}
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
