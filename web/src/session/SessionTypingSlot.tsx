import { useEffect, useMemo } from 'react';
import type { QueryClient } from '@tanstack/react-query';
import type { ChildTaskView, EventRecord, TaskTimelineResponse } from '../generated/protocol';
import { isAttemptQueuedUndispatched, STAGE2_LABELS } from '../lib/commandReceipts';
import { attemptStateLabel, basename, isAttemptLive, isTaskBusy } from '../lib/format';
import { lastLiveStep } from '../lib/segments';
import { resolveChildAnchorAttemptId } from './Turn';
import { classifyTurnPrompt, isVoiceC2CTurn, projectAttemptSegments } from './voiceChatGrouping';

export interface ActiveTypingStatus {
  label: string;
  attemptId?: string;
  inspectLabel?: string;
  isInspecting?: boolean;
}

function compactToolStatusLabel(verb: string, title: string, name: string): string {
  const cleanTitle = (title || '').trim();
  if (!cleanTitle || cleanTitle === name || cleanTitle === '工具调用') {
    return `${verb}中…`;
  }
  const firstLine = cleanTitle.split(/\r?\n/)[0].trim();
  const display =
    firstLine.includes('/') && !firstLine.includes(' ')
      ? basename(firstLine) || firstLine
      : firstLine;
  const capped = display.length > 34 ? `${display.slice(0, 33)}…` : display;
  return `${verb} · ${capped}`;
}

export function resolveSessionTypingStatus(params: {
  tl: TaskTimelineResponse;
  qc: QueryClient;
  isPacingSay: boolean;
  hiddenSayEventIds: ReadonlySet<string>;
  voiceCallActiveHere: boolean;
  compact: boolean;
  worker?: string;
  hasEmptySlot: boolean;
  childrenList?: readonly ChildTaskView[];
  inspectedAttemptId?: string | null;
  canOpenInspector: boolean;
}): ActiveTypingStatus | null {
  const {
    tl,
    qc,
    isPacingSay,
    hiddenSayEventIds,
    voiceCallActiveHere,
    compact,
    worker,
    hasEmptySlot,
    childrenList,
    inspectedAttemptId,
    canOpenInspector,
  } = params;

  if (worker || tl.task.archivedAt) return null;

  const lastAttempt = tl.attempts[tl.attempts.length - 1];
  if (!lastAttempt) {
    if (!hasEmptySlot && (Boolean(tl.task.goal) || isTaskBusy(tl.task))) {
      return { label: '准备中…' };
    }
    return null;
  }

  const live = isAttemptLive(lastAttempt.state);
  const activeLive =
    live && lastAttempt.state !== 'waiting_approval' && lastAttempt.state !== 'waiting_resource';
  if (!activeLive && !isPacingSay) {
    return null;
  }

  const rawEvents =
    qc.getQueryData<EventRecord[]>(['attempt-raw', lastAttempt.attemptId]) ??
    tl.recentAttemptRaw?.[lastAttempt.attemptId];
  const promptCls = classifyTurnPrompt(lastAttempt, tl);
  const { segs, projectedSegs } = projectAttemptSegments(lastAttempt, tl, rawEvents, promptCls);
  const visibleProjected = hiddenSayEventIds.size > 0
    ? projectedSegs.filter((s) => !(s.kind === 'busReply' && hiddenSayEventIds.has(s.eventId)))
    : projectedSegs;

  const isPA = promptCls.isPA;
  const isVoiceC2C = isVoiceC2CTurn(lastAttempt, segs, {
    isPA,
    voiceCallActiveForTask: voiceCallActiveHere,
  });
  const hideInlineProcess = isPA || isVoiceC2C;

  const hasVisibleBubble = visibleProjected.some((s) => s.kind === 'busReply' || s.kind === 'msg');
  const hasProcessWork = visibleProjected.some((s) => s.kind === 'work' && s.items.length > 0);
  const hasHiddenChildResultInfo =
    promptCls.isPAChildResult &&
    (promptCls.attemptChildResults.length > 0 || Boolean((lastAttempt.promptText ?? '').trim()));
  const pool = childrenList ?? tl.children ?? [];
  const hasDispatchedChildren =
    !tl.task.parentTaskId &&
    pool.some((c) => resolveChildAnchorAttemptId(c, tl.attempts) === lastAttempt.attemptId);

  const canInspectHere =
    hideInlineProcess &&
    !compact &&
    canOpenInspector &&
    !hasVisibleBubble &&
    (hasProcessWork || hasDispatchedChildren || hasHiddenChildResultInfo);

  let label = '正在输入…';
  if (!isPacingSay) {
    if (isAttemptQueuedUndispatched(lastAttempt)) {
      label = STAGE2_LABELS.queuedUndispatched;
    } else if (hideInlineProcess) {
      label = '正在输入…';
    } else if (
      lastAttempt.state === 'leased' ||
      lastAttempt.state === 'preparing' ||
      lastAttempt.state === 'swarm_monitoring'
    ) {
      label = attemptStateLabel(lastAttempt.state);
    } else {
      const step = lastLiveStep(segs);
      if (step && (step.status === 'in_progress' || step.status === 'pending')) {
        label = compactToolStatusLabel(step.verb, step.title, step.name);
      } else {
        label = '正在输入…';
      }
    }
  }

  return {
    label,
    attemptId: lastAttempt.attemptId,
    ...(canInspectHere
      ? {
          inspectLabel: isPA ? '查看运行' : '查看推理',
          isInspecting: inspectedAttemptId === lastAttempt.attemptId,
        }
      : {}),
  };
}

/**
 * Zero-layout-shift Telegram-style micro-typing overlay anchored at the bottom edge of `.stage-shell`
 * (above `.cwrap`), occupying 0px of document flow height so bubbles above never shift by even 1px.
 */
export function SessionTypingSlot({
  tl,
  qc,
  isPacingSay,
  hiddenSayEventIds,
  voiceCallActiveHere,
  compact = false,
  worker,
  hasEmptySlot,
  childrenList,
  inspectedAttemptId,
  onInspectRun,
  onTypingStatusChange,
  rawRev,
}: {
  tl: TaskTimelineResponse;
  qc: QueryClient;
  isPacingSay: boolean;
  hiddenSayEventIds: ReadonlySet<string>;
  voiceCallActiveHere: boolean;
  compact?: boolean;
  worker?: string;
  hasEmptySlot: boolean;
  childrenList?: readonly ChildTaskView[];
  inspectedAttemptId?: string | null;
  onInspectRun?: (attemptId: string) => void;
  onTypingStatusChange?: (status: string | null) => void;
  rawRev: number;
}) {
  const status = useMemo(
    () =>
      resolveSessionTypingStatus({
        tl,
        qc,
        isPacingSay,
        hiddenSayEventIds,
        voiceCallActiveHere,
        compact,
        worker,
        hasEmptySlot,
        childrenList,
        inspectedAttemptId,
        canOpenInspector: Boolean(onInspectRun),
      }),
    [
      tl,
      qc,
      isPacingSay,
      hiddenSayEventIds,
      voiceCallActiveHere,
      compact,
      worker,
      hasEmptySlot,
      childrenList,
      inspectedAttemptId,
      onInspectRun,
      rawRev,
    ],
  );

  const statusLabel = status?.label ?? null;
  useEffect(() => {
    onTypingStatusChange?.(statusLabel);
  }, [onTypingStatusChange, statusLabel]);
  useEffect(() => () => onTypingStatusChange?.(null), [onTypingStatusChange]);

  return (
    <div className="say-typing-slot" data-typing-active={status ? 'true' : 'false'}>
      {status && (
        <div className="say-typing-corridor">
          <div
            className="say-typing-pill"
            role="status"
            aria-live="polite"
            aria-label="正在输入"
            data-typing-indicator="true"
            data-attempt-id={status.attemptId || undefined}
          >
            <span className="say-typing-dots" aria-hidden="true">
              <span />
              <span />
              <span />
            </span>
            <span className="say-typing-label ell">{status.label}</span>
            {status.inspectLabel && status.attemptId && onInspectRun && (
              <button
                type="button"
                className={`pa-run-btn is-typing-slot-btn${status.isInspecting ? ' is-active' : ''}`}
                aria-label={status.inspectLabel}
                aria-pressed={status.isInspecting}
                onClick={() => onInspectRun(status.attemptId!)}
              >
                {status.inspectLabel}
              </button>
            )}
          </div>
        </div>
      )}
    </div>
  );
}
