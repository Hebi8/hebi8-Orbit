import { useContext, useEffect, useMemo, useState, useSyncExternalStore, type ReactNode } from 'react';
import { AudioLines, ChevronDown, ChevronRight, ChevronUp, CornerUpLeft } from 'lucide-react';
import type { PendingInput } from '../generated/protocol';
import { Md, MdLinkContext, type MdSurfaceContext } from '../components/Md';
import { hhmm, type TurnTokenMeta } from '../lib/format';
import { useHtmlSurfaceSnapshot } from '../lib/htmlSurface';
import { groupReadSteps, selectTurnReply, projectTurnMessages, shouldForceDetailSurface, type Segment, type ToolStep, type WorkItem } from '../lib/segments';
import { latestThoughtParagraph, thoughtExcerpt } from '../lib/thoughtPreview';
import { voiceCallController } from '../lib/voiceCall';
import { VoicePendingActions, VoiceReadTick } from './QueueBubbles';
import { buildVoiceTimelinePlan, useLongPressInspect, type RenderableSegment } from './voiceChatGrouping';

export { VoiceReadTick };

function elapsed(ms: number): string {
  const seconds = Math.max(0, Math.floor(ms / 1000));
  return seconds < 60 ? `${seconds}s` : `${Math.floor(seconds / 60)}m ${seconds % 60}s`;
}

function toolCounts(steps: ToolStep[]): string {
  const labels: Record<string, string> = { '读取': '读', '编辑': '改', '运行': '命令', '搜索': '搜', '获取': '取', '协作': '协作', '工具': '工具' };
  const order = ['读取', '编辑', '运行', '搜索', '获取', '协作', '工具'];
  return order.map((verb) => {
    const count = steps.filter((step) => step.verb === verb).length;
    return count ? `${labels[verb]} ${count}` : '';
  }).filter(Boolean).join(' · ');
}

export function ProcessStepsList({
  items,
  tokenMeta,
  resetKey,
  open = true,
  className,
}: {
  items: readonly WorkItem[];
  tokenMeta?: TurnTokenMeta | null;
  resetKey?: string;
  open?: boolean;
  className?: string;
}) {
  const [openThoughts, setOpenThoughts] = useState<string[]>([]);
  const [openReads, setOpenReads] = useState<string[]>([]);

  useEffect(() => {
    if (resetKey === undefined) return;
    setOpenThoughts([]);
    setOpenReads([]);
  }, [resetKey]);

  const thoughts = useMemo(() => (open ? items.filter((item) => item.kind === 'thought') : []), [open, items]);
  const allThoughtsOpen = thoughts.length > 1 && thoughts.every((item) => openThoughts.includes(item.key));
  const rows = useMemo(() => (open ? groupReadSteps([...items]) : []), [open, items]);

  if (!open) return null;

  const content = (
    <>
      {thoughts.length > 1 && (
        <div className="proc-directory-head">
          <button type="button" onClick={() => setOpenThoughts(allThoughtsOpen ? [] : thoughts.map((item) => item.key))}>
            {allThoughtsOpen ? '收起全部思考' : '展开全部思考'}
          </button>
        </div>
      )}
      <ul className="proc-steps">
        {rows.map((row) => {
          if (row.kind === 'read_group') {
            const expanded = openReads.includes(row.key);
            return (
              <li key={row.key} className="proc-read-group">
                <button
                  type="button"
                  className="proc-step proc-step-button"
                  aria-expanded={expanded}
                  onClick={() => setOpenReads((old) => (expanded ? old.filter((key) => key !== row.key) : [...old, row.key]))}
                >
                  <ChevronRight size={11} className={expanded ? 'proc-row-open' : ''} aria-hidden="true" />
                  <span className="proc-step-k">读取</span>
                  <span className="proc-step-tg ell">{row.steps.length} 个文件</span>
                </button>
                {expanded && (
                  <ul className="proc-read-files">
                    {row.steps.map((step) => (
                      <li key={step.id} title={step.title}>{step.title}</li>
                    ))}
                  </ul>
                )}
              </li>
            );
          }
          if (row.kind === 'progress') {
            return (
              <li key={row.key} className="proc-progress" data-event-id={row.eventIds?.[0]} data-event-ids={row.eventIds?.join(' ')}>
                <span className="proc-step-k">进展</span>
                <span>{row.text}</span>
              </li>
            );
          }
          if (row.kind === 'thought') {
            const expanded = allThoughtsOpen || openThoughts.includes(row.key);
            return (
              <li key={row.key}>
                <button
                  type="button"
                  className="proc-step proc-step-button"
                  aria-expanded={expanded}
                  onClick={() => setOpenThoughts((old) => (old.includes(row.key) ? old.filter((key) => key !== row.key) : [...old, row.key]))}
                >
                  <span className="proc-step-k">思考</span>
                  <span className="proc-step-tg ell">{thoughtExcerpt(row.text)}</span>
                </button>
                {expanded && <div className="proc-thought-full">{row.text}</div>}
              </li>
            );
          }
          return (
            <li key={row.key} className="proc-step" title={row.step.title}>
              <span className="proc-step-k">{row.step.verb}</span>
              <span className="proc-step-tg ell">{row.step.title}</span>
              {row.step.status === 'in_progress' && <span className="spin" aria-label="运行中" />}
            </li>
          );
        })}
      </ul>
      {tokenMeta && (
        <div
          className={`proc-token-meta mono${tokenMeta.isAnomaly ? ' is-anomaly' : ''}`}
          data-token-usage=""
          title={tokenMeta.title}
        >
          {tokenMeta.text}
        </div>
      )}
    </>
  );

  return className ? <div className={className}>{content}</div> : content;
}

function ProcessGroup({
  segment,
  live,
  tokenMeta,
}: {
  segment: Extract<Segment, { kind: 'work' }>;
  live: boolean;
  tokenMeta?: TurnTokenMeta | null;
}) {
  const [open, setOpen] = useState(false);
  const [now, setNow] = useState(Date.now());
  useEffect(() => {
    if (!live) return;
    const id = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(id);
  }, [live]);

  const thoughts = segment.items.filter((item) => item.kind === 'thought');
  const steps = segment.items.filter((item): item is Extract<(typeof segment.items)[number], { kind: 'tool' }> => item.kind === 'tool').map((item) => item.step);
  const preview = useMemo(() => {
    for (let i = thoughts.length - 1; i >= 0; i--) {
      const valid = latestThoughtParagraph(thoughts[i].text);
      if (valid) return valid;
    }
    return null;
  }, [thoughts]);
  const activeStep = [...steps].reverse().find((step) => step.status === 'in_progress' || step.status === 'pending');
  const summary = thoughts.length && steps.length ? `思考与 ${steps.length} 步调用`
    : steps.length ? `${steps.length} 步调用` : thoughts.length ? '思考' : '进展';
  const duration = elapsed((live ? now : segment.endedAt) - segment.startedAt);
  const showCollapsedAnomaly = Boolean(tokenMeta?.isAnomaly && !open);
  return (
    <div className={`it proc-details ${open ? 'is-open' : ''}`}>
      <button type="button" className="proc-summary" aria-expanded={open} onClick={() => setOpen((value) => !value)}>
        <span className="proc-heading">
          {live ? (
            <>
              <span className="proc-status ell">{activeStep ? `运行中 ${activeStep.title}` : '思考中'}</span>
              {steps.length > 0 && <span className="proc-counts">{toolCounts(steps)}</span>}
              <span className="proc-trail">
                {showCollapsedAnomaly && tokenMeta && (
                  <span
                    className="proc-reset-meta mono"
                    data-token-usage=""
                    title={tokenMeta.title}
                  >
                    {tokenMeta.text}
                  </span>
                )}
                <span className="proc-timer mono">{duration}</span>
                <span className="proc-chev" aria-hidden="true">
                  <ChevronRight size={12} strokeWidth={1.7} />
                </span>
              </span>
            </>
          ) : (
            <>
              <span className="proc-status ell">过程 · {summary}</span>
              <span className="proc-trail">
                {showCollapsedAnomaly && tokenMeta && (
                  <span
                    className="proc-reset-meta mono"
                    data-token-usage=""
                    title={tokenMeta.title}
                  >
                    {tokenMeta.text}
                  </span>
                )}
                {segment.endedAt > segment.startedAt && <span className="proc-timer mono">{duration}</span>}
                <span className="proc-chev" aria-hidden="true">
                  <ChevronRight size={12} strokeWidth={1.7} />
                </span>
              </span>
            </>
          )}
        </span>
        {live && !open && preview && <span className="proc-preview">{preview}</span>}
      </button>
      <ProcessStepsList items={segment.items} tokenMeta={tokenMeta} open={open} className="proc-body" />
    </div>
  );
}

function DuetSayBubbleBody({
  eventId,
  text,
  spoken,
  taskId,
  phase,
  voiceMode,
  bodyClass,
  surfaceContext,
  onLongPressInspect,
}: {
  eventId: string;
  text: string;
  spoken?: string;
  taskId?: string;
  phase?: 'commentary' | 'final_answer';
  voiceMode?: boolean;
  bodyClass: string;
  surfaceContext?: MdSurfaceContext;
  onLongPressInspect?: () => void;
}) {
  const [spokenOpen, setSpokenOpen] = useState(false);
  const callSnap = useSyncExternalStore(
    voiceCallController.subscribe,
    voiceCallController.getSnapshot,
  );
  const longPressHandlers = useLongPressInspect(onLongPressInspect);
  const isSpeaking = Boolean(eventId) && callSnap.speakingEventId === eventId;
  const trimmedSpoken = spoken?.trim() ?? '';
  const hasDistinctSpoken = Boolean(trimmedSpoken && trimmedSpoken !== text.trim());
  const showVoiceChrome = Boolean(trimmedSpoken) || Boolean(voiceMode) || isSpeaking;

  if (!showVoiceChrome) {
    return (
      <div
        className={bodyClass}
        data-long-press-inspect={onLongPressInspect ? 'true' : undefined}
        {...longPressHandlers}
      >
        <Md text={text} surfaceContext={surfaceContext} />
      </div>
    );
  }

  return (
    <div
      className={`${bodyClass} is-duet`}
      data-has-spoken={hasDistinctSpoken ? 'true' : undefined}
      data-long-press-inspect={onLongPressInspect ? 'true' : undefined}
      {...longPressHandlers}
    >
      <div className="say-duet-main">
        <button
          type="button"
          className={`say-voice-play ${isSpeaking ? 'is-speaking' : ''}`}
          aria-label={isSpeaking ? '停止语音播报' : '播放语音'}
          aria-pressed={isSpeaking}
          title={isSpeaking ? '停止语音播报' : '播放语音'}
          onClick={() =>
            voiceCallController.toggleSpeakMessage({
              eventId,
              text,
              spoken: trimmedSpoken || undefined,
              taskId,
              phase,
            })
          }
        >
          <AudioLines size={13} strokeWidth={1.85} aria-hidden="true" />
        </button>
        <div className="say-duet-text">
          <Md text={text} surfaceContext={surfaceContext} />
        </div>
        {hasDistinctSpoken && (
          <button
            type="button"
            className={`say-spoken-toggle ${spokenOpen ? 'is-open' : ''}`}
            aria-expanded={spokenOpen}
            aria-label={spokenOpen ? '收起语音台词' : '展开语音台词'}
            title={spokenOpen ? '收起语音台词' : '查看语音台词'}
            onClick={() => setSpokenOpen((v) => !v)}
          >
            {spokenOpen ? (
              <ChevronUp size={12} strokeWidth={1.9} aria-hidden="true" />
            ) : (
              <ChevronDown size={12} strokeWidth={1.9} aria-hidden="true" />
            )}
          </button>
        )}
      </div>
      {hasDistinctSpoken && spokenOpen && (
        <div className="say-spoken-sub" data-spoken-subtitle="true">
          {trimmedSpoken}
        </div>
      )}
    </div>
  );
}

function TurnDetailBlock({
  text,
  surfaceContext,
  className = '',
  ariaLabel,
  eventId,
  eventIds,
  busReplySeq,
  detailOf,
  interrupted,
  header,
  footer,
}: {
  text: string;
  surfaceContext?: MdSurfaceContext;
  className?: string;
  ariaLabel?: string;
  eventId?: string;
  eventIds?: string;
  busReplySeq?: number;
  detailOf?: string;
  interrupted?: boolean;
  header?: ReactNode;
  footer?: ReactNode;
}) {
  return (
    <div
      className={`it turn-response-card turn-detail-card${className ? ` ${className}` : ''}`}
      aria-label={ariaLabel}
      data-detail-surface="true"
      data-event-id={eventId || undefined}
      data-event-ids={eventIds || undefined}
      data-bus-reply-seq={busReplySeq}
      data-detail-of={detailOf || undefined}
      data-interrupted={interrupted ? 'true' : undefined}
    >
      {header}
      <Md text={text} surfaceContext={surfaceContext} />
      {footer}
    </div>
  );
}

function MsgSegmentRow({
  segment,
  answer,
  isPA,
  isVoiceC2C,
  renderAsSay,
  voiceMode,
  attemptFinishedAt,
  runTrigger,
  onInspectAttempt,
  taskId,
  streaming,
  isLatestTurn,
}: {
  segment: Extract<Segment, { kind: 'msg' }>;
  answer: boolean;
  isPA: boolean;
  isVoiceC2C?: boolean;
  renderAsSay: boolean;
  voiceMode?: boolean;
  attemptFinishedAt?: number | null;
  runTrigger?: ReactNode;
  onInspectAttempt?: () => void;
  taskId?: string;
  streaming: boolean;
  isLatestTurn: boolean;
}) {
  const targetId = segment.targetId;
  const rootMessageId = targetId || segment.messageId || segment.key;
  const eventIdsAttr = segment.eventIds && segment.eventIds.length > 1 ? segment.eventIds.join(' ') : undefined;
  const keySeqMatch = /^m(\d+)$/.exec(segment.key);
  const orderSeq = keySeqMatch ? Number(keySeqMatch[1]) : undefined;
  const effectiveRenderAsSay =
    renderAsSay && (Boolean(segment.late) || !shouldForceDetailSurface(segment.text));
  const surfaceContext = useMemo<MdSurfaceContext | undefined>(
    () =>
      taskId
        ? {
            taskId,
            rootMessageId,
            eventIds: segment.eventIds,
            isBubble: effectiveRenderAsSay,
            streaming,
            isLatestTurn,
            orderSeq,
            createdAt: segment.createdAt,
          }
        : undefined,
    [taskId, rootMessageId, segment.eventIds, effectiveRenderAsSay, streaming, isLatestTurn, orderSeq, segment.createdAt],
  );
  if (effectiveRenderAsSay) {
    const timeEl =
      segment.createdAt !== undefined && segment.createdAt > 0 ? (
        <div className="say-msg-time mono">{hhmm(segment.createdAt)}</div>
      ) : null;
    return (
      <div
        className={`it say-msg${answer ? ' turn-answer' : segment.late ? ' is-late' : ' turn-draft'}`}
        aria-label={segment.late ? '迟到记录' : answer ? '最终答复' : '正在回复'}
        data-event-id={targetId || undefined}
        data-event-ids={eventIdsAttr}
      >
        {segment.late && (
          <div className="say-msg-meta">
            <span className="say-late-tag">迟到记录</span>
          </div>
        )}
        <DuetSayBubbleBody
          eventId={targetId || segment.key}
          text={segment.text}
          spoken={segment.spoken}
          taskId={taskId}
          phase={segment.phase}
          voiceMode={voiceMode}
          bodyClass="say-msg-body"
          surfaceContext={surfaceContext}
          onLongPressInspect={isVoiceC2C && !isPA ? onInspectAttempt : undefined}
        />
        {runTrigger ? (
          <div className="say-msg-foot">
            {timeEl}
            {runTrigger}
          </div>
        ) : (
          timeEl
        )}
      </div>
    );
  }
  if (segment.late) {
    return (
      <div
        className="it turn-late"
        aria-label="迟到记录"
        data-event-id={targetId || undefined}
        data-event-ids={eventIdsAttr}
      >
        <div className="turn-answer-heading">迟到记录</div>
        <Md text={segment.text} surfaceContext={surfaceContext} />
        {runTrigger && <div className="turn-detail-foot is-with-action">{runTrigger}</div>}
      </div>
    );
  }
  const timeMs = (answer && attemptFinishedAt ? attemptFinishedAt : segment.createdAt) || segment.createdAt || attemptFinishedAt || 0;
  const detailTimeEl = timeMs > 0 ? <div className="turn-response-time mono">{hhmm(timeMs)}</div> : null;
  return (
    <TurnDetailBlock
      className={answer ? 'turn-answer' : 'turn-draft is-draft'}
      ariaLabel={answer ? '最终答复' : '正在回复'}
      eventId={targetId}
      eventIds={eventIdsAttr}
      text={segment.text}
      surfaceContext={surfaceContext}
      footer={
        runTrigger ? (
          <div className="turn-detail-foot is-with-action">
            {runTrigger}
            {detailTimeEl}
          </div>
        ) : (
          detailTimeEl
        )
      }
    />
  );
}

function BusReplyRow({
  segment,
  answer,
  isVoiceC2C,
  voiceMode,
  onJumpToAnchor,
  fallbackSummary,
  runTrigger,
  onInspectAttempt,
  taskId,
  streaming,
  isLatestTurn,
}: {
  segment: Extract<Segment, { kind: 'busReply' }>;
  answer: boolean;
  isVoiceC2C?: boolean;
  voiceMode?: boolean;
  onJumpToAnchor?: (targetRef: string, fromEventId: string) => void;
  fallbackSummary?: string;
  runTrigger?: ReactNode;
  onInspectAttempt?: () => void;
  taskId?: string;
  streaming: boolean;
  isLatestTurn: boolean;
}) {
  const hasText = segment.text.trim().length > 0;
  const detailText = segment.detail?.trim() ?? '';
  const hasDetail = detailText.length > 0;
  const forceBodyDetail = hasText && shouldForceDetailSurface(segment.text);
  const spokenRail = !answer && !segment.late;
  const isEdited = segment.editedAt !== undefined;
  const surfaceContext = useMemo<MdSurfaceContext | undefined>(
    () =>
      taskId
        ? {
            taskId,
            rootMessageId: segment.eventId,
            eventIds: [segment.eventId],
            isBubble: !forceBodyDetail,
            streaming,
            isLatestTurn,
            isEdited,
            orderSeq: segment.seq > 0 ? segment.seq : undefined,
            createdAt: segment.createdAt,
          }
        : undefined,
    [taskId, segment.eventId, forceBodyDetail, streaming, isLatestTurn, isEdited, segment.seq, segment.createdAt],
  );
  const detailSurfaceContext = useMemo<MdSurfaceContext | undefined>(
    () =>
      taskId && hasDetail
        ? {
            taskId,
            rootMessageId: `${segment.eventId}~detail`,
            eventIds: [segment.eventId],
            isBubble: false,
            streaming,
            isLatestTurn,
            isEdited,
            orderSeq: segment.seq > 0 ? segment.seq : undefined,
            createdAt: segment.createdAt,
          }
        : undefined,
    [taskId, hasDetail, segment.eventId, streaming, isLatestTurn, isEdited, segment.seq, segment.createdAt],
  );
  const isInterrupted = segment.interrupted === true;
  const editedTime = segment.editedAt !== undefined ? hhmm(segment.editedAt) : '';
  const timeTitle = isInterrupted
    ? (editedTime ? `已打断于 ${editedTime}` : '已打断')
    : segment.editedAt !== undefined
      ? (editedTime ? `已编辑于 ${editedTime}` : '已编辑')
      : undefined;
  const metaHeader = (segment.late || segment.replyTo || fallbackSummary) ? (
    <>
      {(segment.late || segment.replyTo) && (
        <div className="say-msg-meta">
          {segment.late && <span className="say-late-tag">迟到记录</span>}
          {segment.replyTo && (
            <button
              type="button"
              className="bus-reply-anchor"
              title={`定位引用 ${segment.replyTo}（不发送、不标读）`}
              onClick={() => onJumpToAnchor?.(segment.replyTo!, segment.eventId)}
            >
              <CornerUpLeft size={11} strokeWidth={1.75} aria-hidden="true" />
              <span className="ell">查看引用</span>
            </button>
          )}
        </div>
      )}
      {fallbackSummary && (
        <div className="bus-reply-ref-fallback" role="note">
          引用摘要：{fallbackSummary}
        </div>
      )}
    </>
  ) : null;

  const detailTimeEl = (
    <div className="turn-response-time mono" title={timeTitle}>
      {hhmm(segment.createdAt)}
      {isInterrupted ? (
        <span className="say-msg-edited"> · 已打断</span>
      ) : (
        segment.editedAt !== undefined && <span className="say-msg-edited"> · 已编辑</span>
      )}
    </div>
  );

  if (!hasText && hasDetail) {
    return (
      <TurnDetailBlock
        className={`bus-reply-seg bus-detail-only${answer ? ' turn-answer' : ''}${segment.late ? ' is-late' : ''}`}
        ariaLabel={segment.late ? '迟到记录' : answer ? '最终答复' : '详细内容'}
        eventId={segment.eventId}
        busReplySeq={segment.seq}
        interrupted={isInterrupted}
        header={metaHeader}
        text={detailText}
        surfaceContext={detailSurfaceContext}
        footer={
          runTrigger ? (
            <div className="turn-detail-foot is-with-action">
              {runTrigger}
              {detailTimeEl}
            </div>
          ) : (
            detailTimeEl
          )
        }
      />
    );
  }

  if (forceBodyDetail) {
    const primaryDetailEl = (
      <TurnDetailBlock
        className={`bus-reply-seg bus-detail-only${answer ? ' turn-answer' : ''}${segment.late ? ' is-late' : ''}`}
        ariaLabel={segment.late ? '迟到记录' : answer ? '最终答复' : '详细内容'}
        eventId={segment.eventId}
        busReplySeq={segment.seq}
        interrupted={isInterrupted}
        header={metaHeader}
        text={segment.text}
        surfaceContext={surfaceContext}
        footer={
          !hasDetail && runTrigger ? (
            <div className="turn-detail-foot is-with-action">
              {runTrigger}
              {detailTimeEl}
            </div>
          ) : (
            detailTimeEl
          )
        }
      />
    );
    if (!hasDetail) {
      return primaryDetailEl;
    }
    return (
      <>
        {primaryDetailEl}
        <TurnDetailBlock
          className={`is-attached${segment.late ? ' is-late' : ''}`}
          ariaLabel="详细内容"
          detailOf={segment.eventId}
          text={detailText}
          surfaceContext={detailSurfaceContext}
          footer={runTrigger ? <div className="turn-detail-foot">{runTrigger}</div> : null}
        />
      </>
    );
  }

  const timeEl = (
    <div className="say-msg-time mono" title={timeTitle}>
      {hhmm(segment.createdAt)}
      {isInterrupted ? (
        <span className="say-msg-edited"> · 已打断</span>
      ) : (
        segment.editedAt !== undefined && <span className="say-msg-edited"> · 已编辑</span>
      )}
    </div>
  );
  const bubbleEl = (
    <div
      className={`it say-msg bus-reply-seg${answer ? ' turn-answer' : ''}${spokenRail ? ' is-spoken-rail' : ''}${segment.late ? ' is-late' : ''}`}
      aria-label={segment.late ? '迟到记录' : answer ? '最终答复' : '会话消息'}
      data-event-id={segment.eventId}
      data-bus-reply-seq={segment.seq}
      data-interrupted={isInterrupted ? 'true' : undefined}
      data-duplex-rail={spokenRail ? 'spoken' : undefined}
      data-spoken-seq={spokenRail ? segment.seq : undefined}
    >
      {metaHeader}
      <DuetSayBubbleBody
        eventId={segment.eventId}
        text={segment.text}
        spoken={segment.spoken}
        taskId={taskId}
        phase={segment.phase}
        voiceMode={voiceMode}
        bodyClass="say-msg-body bus-reply-body"
        surfaceContext={surfaceContext}
        onLongPressInspect={isVoiceC2C ? onInspectAttempt : undefined}
      />
      {!hasDetail && runTrigger ? (
        <div className="say-msg-foot">
          {timeEl}
          {runTrigger}
        </div>
      ) : (
        timeEl
      )}
    </div>
  );
  if (!hasDetail) {
    return bubbleEl;
  }
  return (
    <>
      {bubbleEl}
      <TurnDetailBlock
        className={`is-attached${segment.late ? ' is-late' : ''}`}
        ariaLabel="详细内容"
        detailOf={segment.eventId}
        text={detailText}
        surfaceContext={detailSurfaceContext}
        footer={runTrigger ? <div className="turn-detail-foot">{runTrigger}</div> : null}
      />
    </>
  );
}

function tokenCount(value: number): string { return value >= 1000 ? `${Math.round(value / 1000)}K` : String(value); }
function usage(before?: number, after?: number): string { return before !== undefined && after !== undefined ? ` · ${tokenCount(before)} → ${tokenCount(after)}` : ''; }

/** Keep the answer and direct messages visible, with one chronological process disclosure per turn. */
export function Segments({
  segs,
  projectedSegs,
  renderSegs,
  turnReply,
  live = false,
  isPA = false,
  isVoiceC2C = false,
  hideInlineProcess,
  renderMsgAsSay,
  voiceMode = false,
  isNonHumanWakeup = false,
  isSubscribedWakeup = false,
  promoteFirstInput = false,
  attemptFinishedAt,
  replyEventId,
  taskId,
  displayOnly = false,
  onJumpToAnchor,
  jumpFallbackByEventId,
  turnTokenMeta,
  runInspectorTrigger,
  onInspectAttempt,
  editingPendingId,
  onEditPending,
}: {
  segs: Segment[];
  projectedSegs?: Segment[];
  renderSegs?: readonly RenderableSegment[];
  turnReply?: Extract<Segment, { kind: 'msg' | 'busReply' }>;
  live?: boolean;
  isPA?: boolean;
  isVoiceC2C?: boolean;
  hideInlineProcess?: boolean;
  renderMsgAsSay?: boolean;
  voiceMode?: boolean;
  isNonHumanWakeup?: boolean;
  isSubscribedWakeup?: boolean;
  promoteFirstInput?: boolean;
  attemptFinishedAt?: number | null;
  replyEventId?: string;
  compact?: boolean;
  taskId?: string;
  displayOnly?: boolean;
  onJumpToAnchor?: (targetRef: string, fromEventId: string) => void;
  jumpFallbackByEventId?: Readonly<Record<string, string>>;
  turnTokenMeta?: TurnTokenMeta | null;
  runInspectorTrigger?: ReactNode;
  onInspectAttempt?: () => void;
  editingPendingId?: string | null;
  onEditPending?: (item: PendingInput) => void;
}) {
  const mdLinkCtx = useContext(MdLinkContext);
  const surfaceSnap = useHtmlSurfaceSnapshot();
  const effectiveTaskId = taskId || mdLinkCtx.taskId;
  const latestAttemptId = effectiveTaskId ? surfaceSnap.latestAttemptByTask[effectiveTaskId] : undefined;
  const isLatestTurn = !mdLinkCtx.attemptId || !latestAttemptId || mdLinkCtx.attemptId === latestAttemptId;
  const reply = useMemo(
    () => (projectedSegs !== undefined ? turnReply : selectTurnReply(segs, live, replyEventId)),
    [projectedSegs, turnReply, segs, live, replyEventId],
  );
  const visible = useMemo(
    () => projectedSegs ?? projectTurnMessages(segs, reply, live, { isPA, isNonHumanWakeup, isSubscribedWakeup }),
    [projectedSegs, segs, reply, live, isPA, isNonHumanWakeup, isSubscribedWakeup],
  );
  const effectiveVoiceC2C = Boolean(isVoiceC2C);
  const effectiveHideProcess = Boolean(hideInlineProcess ?? (isPA || effectiveVoiceC2C));
  const effectiveRenderMsgAsSay = renderMsgAsSay ?? Boolean(effectiveVoiceC2C && !isNonHumanWakeup);
  const effectiveVoiceChat = useMemo(
    () =>
      Boolean(
        effectiveVoiceC2C ||
          voiceMode ||
          visible.some((s) => s.kind === 'input' && s.input.voiceMode === true),
      ),
    [effectiveVoiceC2C, voiceMode, visible],
  );
  const displaySegs = useMemo<readonly RenderableSegment[]>(() => {
    if (renderSegs) return renderSegs;
    if (!effectiveVoiceChat) return visible;
    return buildVoiceTimelinePlan({
      projectedSegs: visible,
      isVoiceChat: true,
      hasInitialHumanBubble: false,
      initialPromptText: '',
      initialStartedAt: 0,
      initialVoiceMode: Boolean(voiceMode),
      fusedPendingInputs: [],
    }).renderSegs;
  }, [renderSegs, effectiveVoiceChat, visible, voiceMode]);
  const lastBubbleKey = useMemo(() => {
    if (!(isPA || effectiveVoiceC2C) || !runInspectorTrigger) return '';
    for (let i = displaySegs.length - 1; i >= 0; i--) {
      const s = displaySegs[i];
      if (s.kind === 'busReply' || s.kind === 'msg') return s.key;
    }
    return '';
  }, [isPA, effectiveVoiceC2C, runInspectorTrigger, displaySegs]);
  const { workByKey, lastWorkKey } = useMemo(() => {
    const byKey = new Map<string, Extract<Segment, { kind: 'work' }>>();
    let current: Extract<Segment, { kind: 'work' }> | null = null;
    let lastKey = '';
    for (const s of visible) {
      if (s.kind === 'input') {
        current = null;
        continue;
      }
      if (s.kind !== 'work') continue;
      if (!current) {
        current = { ...s, items: [...s.items] };
        byKey.set(s.key, current);
        lastKey = s.key;
      } else {
        current.items.push(...s.items);
        current.endedAt = s.endedAt;
      }
    }
    return { workByKey: byKey, lastWorkKey: lastKey };
  }, [visible]);
  const promotedInputKey = useMemo(() => {
    if (!promoteFirstInput) return '';
    const first = displaySegs.find((s) => s.kind === 'input');
    return first ? first.key : '';
  }, [promoteFirstInput, displaySegs]);
  const hasProcess = useMemo(
    () => Array.from(workByKey.values()).some((g) => g.items.length > 0) || (workByKey.size > 0 && live),
    [workByKey, live],
  );
  return (
    <>
      {!hasProcess && turnTokenMeta?.isAnomaly && (
        <div
          className="it turn-token-anomaly mono"
          data-token-usage=""
          title={turnTokenMeta.title}
        >
          {turnTokenMeta.text}
        </div>
      )}
      {displaySegs.map((s) => {
        switch (s.kind) {
          case 'work': {
            if (effectiveHideProcess) return null;
            const group = workByKey.get(s.key);
            if (!group || (group.items.length === 0 && !live)) return null;
            const isLastGroup = s.key === lastWorkKey;
            const hasRunningStep = group.items.some(
              (item) => item.kind === 'tool' && (item.step.status === 'in_progress' || item.step.status === 'pending'),
            );
            const groupLive = live && isLastGroup && (visible.at(-1)?.kind === 'work' || hasRunningStep);
            return (
              <ProcessGroup
                key={`${s.key}-${groupLive ? 'live' : 'done'}`}
                segment={group}
                live={groupLive}
                tokenMeta={isLastGroup ? turnTokenMeta : undefined}
              />
            );
          }
          case 'voiceInputGroup': {
            const receiptState: 'sent' | 'read' = s.hasFusedPending ? 'sent' : 'read';
            const hasFused = s.fusedPending.length > 0;
            return (
              <div
                className={`it u${hasFused ? ' has-voice-pending-acts' : ''}`}
                key={s.key}
                data-input-id={s.inputIds[0]}
                data-input-ids={s.inputIds.length > 1 ? s.inputIds.join(' ') : undefined}
                data-pending-input-ids={hasFused ? s.fusedPending.map((p) => p.inputId).join(' ') : undefined}
                data-voice-origin={s.voiceOrigin || effectiveVoiceC2C ? 'true' : undefined}
              >
                <div className="ub">
                  {s.voiceOrigin && (
                    <span className="voice-origin-ico" title="语音输入" aria-label="语音输入">
                      <AudioLines size={12.5} strokeWidth={1.85} aria-hidden="true" />
                    </span>
                  )}
                  {s.body}
                </div>
                <div className="umeta is-voice-meta">
                  {hasFused && effectiveTaskId && (
                    <VoicePendingActions
                      taskId={effectiveTaskId}
                      pendingItems={s.fusedPending}
                      busy={live}
                      displayOnly={displayOnly}
                      editingId={editingPendingId}
                      onEdit={onEditPending}
                    />
                  )}
                  <span className="umeta-time mono">{hhmm(s.createdAt)}</span>
                  <VoiceReadTick state={receiptState} />
                </div>
              </div>
            );
          }
          case 'input': {
            const isPromotedPrimary = Boolean(promotedInputKey && s.key === promotedInputKey);
            if (isPromotedPrimary) {
              return (
                <div
                  className="it u"
                  key={s.key}
                  data-input-id={s.input.inputId}
                  data-voice-origin={s.input.voiceMode ? 'true' : undefined}
                >
                  <div className="ub">
                    {s.input.voiceMode && (
                      <span className="voice-origin-ico" title="语音输入" aria-label="语音输入">
                        <AudioLines size={12.5} strokeWidth={1.85} aria-hidden="true" />
                      </span>
                    )}
                    {s.input.body}
                  </div>
                  <div className="umeta hover-meta">{hhmm(s.input.createdAt)}</div>
                </div>
              );
            }
            return (
              <div
                className="it u u-injected"
                key={s.key}
                data-input-id={s.input.inputId}
                data-injected-state="injected"
                data-inject-mechanism={s.input.mechanism || undefined}
                data-voice-origin={s.input.voiceMode ? 'true' : undefined}
              >
                <div className="ub">
                  {s.input.voiceMode && (
                    <span className="voice-origin-ico" title="语音输入" aria-label="语音输入">
                      <AudioLines size={12.5} strokeWidth={1.85} aria-hidden="true" />
                    </span>
                  )}
                  {s.input.body}
                </div>
                <div className="umeta umeta-injected">
                  <span className="umeta-time mono">{hhmm(s.input.createdAt)}</span>
                  <span className="umeta-sep" aria-hidden="true">·</span>
                  <span className="umeta-injected-mark">已并入</span>
                </div>
              </div>
            );
          }
          case 'msg':
            return (
              <MsgSegmentRow
                key={s.key}
                segment={s}
                answer={s === reply}
                isPA={isPA}
                isVoiceC2C={effectiveVoiceC2C}
                renderAsSay={effectiveRenderMsgAsSay}
                voiceMode={voiceMode}
                attemptFinishedAt={attemptFinishedAt}
                runTrigger={s.key === lastBubbleKey ? runInspectorTrigger : undefined}
                onInspectAttempt={effectiveVoiceC2C ? onInspectAttempt : undefined}
                taskId={effectiveTaskId}
                streaming={live}
                isLatestTurn={isLatestTurn}
              />
            );
          case 'busReply':
            return (
              <BusReplyRow
                key={s.key}
                answer={s === reply}
                segment={s}
                isVoiceC2C={effectiveVoiceC2C}
                voiceMode={voiceMode}
                onJumpToAnchor={onJumpToAnchor}
                fallbackSummary={jumpFallbackByEventId?.[s.eventId]}
                runTrigger={s.key === lastBubbleKey ? runInspectorTrigger : undefined}
                onInspectAttempt={effectiveVoiceC2C ? onInspectAttempt : undefined}
                taskId={effectiveTaskId}
                streaming={live}
                isLatestTurn={isLatestTurn}
              />
            );
          case 'compact':
            return (
              <div className="it dline faint" key={s.key}>
                {s.status === 'failed' ? '上下文压缩未完成' : '已压缩上下文'}
                {usage(s.usedBefore, s.usedAfter)}
                {s.summary && <span> · {s.summary}</span>}
              </div>
            );
          case 'board':
            return (
              <div className="it bm" key={s.key} style={{ padding: '4px 0' }}>
                <span className="seq mono">#{s.seq}</span>
                <div style={{ minWidth: 0 }}>
                  <span className={`who ${s.author === 'human' || s.author === 'user' ? 'you' : ''}`}>
                    {s.author === 'human' ? '你' : s.author}
                  </span>
                  {s.mention && <span className="men">@{s.mention}</span>}
                  <div className="body2 bm-body">
                    <Md text={s.body} />
                  </div>
                </div>
              </div>
            );
          case 'note':
            return (
              <div className="it dline faint" key={s.key}>
                {s.text}
              </div>
            );
        }
      })}
      {!hasProcess && turnTokenMeta && !turnTokenMeta.isAnomaly && (
        <div
          className="turn-token-hover umeta hover-meta mono"
          data-token-usage=""
          title={turnTokenMeta.title}
        >
          <span>{turnTokenMeta.text}</span>
        </div>
      )}
    </>
  );
}
