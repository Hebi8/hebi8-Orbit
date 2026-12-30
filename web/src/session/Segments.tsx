import { Fragment, useContext, useMemo, useState, useSyncExternalStore, type ReactNode } from 'react';
import { AudioLines, ChevronDown, ChevronUp } from 'lucide-react';
import { CompanionAvatar, useCompanionIdentity, type CompanionIdentity } from '../components/CompanionIdentity';
import { Md, MdLinkContext, type MdSurfaceContext } from '../components/Md';
import { hhmm, type TurnTokenMeta } from '../lib/format';
import { useHtmlSurfaceSnapshot } from '../lib/htmlSurface';
import {
  buildTurnWorkMap,
  computeTurnSegmentLayout,
  shouldShowQuoteBar,
  type ClusterNodeMeta,
  type TimelineQuoteIndex,
  type TurnSegmentLayout,
} from '../lib/humanPromptBlocks';
import { selectTurnReply, projectTurnMessages, shouldForceDetailSurface, type Segment } from '../lib/segments';
import { voiceCallController } from '../lib/voiceCall';
import { ProcessGroup, ProcessStepsList } from './ProcessSteps';
import {
  BubbleQuoteBar,
  DateDividerBar,
  HumanBubbleInner,
  MessageReadTick,
  PureUiSubmissionRail,
  clusterPosClass,
  isPureUiSubmissionMessage,
} from './TimelineContextBars';
import { useLongPressInspect } from './voiceChatGrouping';

export { ProcessStepsList, MessageReadTick, MessageReadTick as VoiceReadTick };

function DuetSayBubbleBody({
  eventId,
  text,
  spoken,
  taskId,
  phase,
  voiceMode,
  bodyClass,
  surfaceContext,
  quoteEl,
  inlineTimeEl,
  hasEditedTag = false,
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
  quoteEl?: ReactNode;
  inlineTimeEl?: ReactNode;
  hasEditedTag?: boolean;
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
  const inlineCls = `${inlineTimeEl ? ' has-inline-time' : ''}${hasEditedTag ? ' has-edited-tag' : ''}`;

  if (!showVoiceChrome) {
    return (
      <div
        className={`${bodyClass}${inlineCls}`}
        data-long-press-inspect={onLongPressInspect ? 'true' : undefined}
        {...longPressHandlers}
      >
        {quoteEl}
        <Md text={text} surfaceContext={surfaceContext} />
        {inlineTimeEl}
      </div>
    );
  }

  return (
    <div
      className={`${bodyClass} is-duet${inlineCls}`}
      data-has-spoken={hasDistinctSpoken ? 'true' : undefined}
      data-long-press-inspect={onLongPressInspect ? 'true' : undefined}
      {...longPressHandlers}
    >
      {quoteEl}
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
      {inlineTimeEl}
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
  readAnchor,
  readEventId,
  readSeq,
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
  readAnchor?: string;
  readEventId?: string;
  readSeq?: number;
  detailOf?: string;
  interrupted?: boolean;
  header?: ReactNode;
  footer?: ReactNode;
}) {
  const effectiveAnchor = readAnchor || eventId || undefined;
  const effectiveSeq =
    readSeq && readSeq > 0 ? readSeq : busReplySeq && busReplySeq > 0 ? busReplySeq : undefined;
  return (
    <div
      className={`it turn-response-card turn-detail-card${className ? ` ${className}` : ''}`}
      aria-label={ariaLabel}
      data-detail-surface="true"
      data-event-id={eventId || undefined}
      data-event-ids={eventIds || undefined}
      data-bus-reply-seq={busReplySeq}
      data-read-anchor={effectiveAnchor}
      data-read-event-id={readEventId || undefined}
      data-read-seq={effectiveSeq}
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
  clusterMeta,
  companion,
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
  clusterMeta?: ClusterNodeMeta;
  companion: CompanionIdentity;
}) {
  const targetId = segment.targetId;
  const rootMessageId = targetId || segment.messageId || segment.key;
  const eventIdsAttr = segment.eventIds && segment.eventIds.length > 1 ? segment.eventIds.join(' ') : undefined;
  const keySeqMatch = /^m(\d+)$/.exec(segment.key);
  const orderSeq = keySeqMatch ? Number(keySeqMatch[1]) : undefined;
  const effectiveRenderAsSay =
    renderAsSay && (Boolean(segment.late) || !shouldForceDetailSurface(segment.text));
  const readAnchor = targetId || segment.eventIds?.[0] || undefined;
  const readSeq =
    segment.maxSeq && segment.maxSeq > 0
      ? segment.maxSeq
      : segment.seq && segment.seq > 0
        ? segment.seq
        : undefined;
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
    const inlineTimeEl =
      segment.createdAt !== undefined && segment.createdAt > 0 ? (
        <span className="say-msg-time mono">{hhmm(segment.createdAt)}</span>
      ) : null;
    const showAvatar = clusterMeta ? clusterMeta.showAvatar : true;
    const clusterPos = clusterMeta?.pos ?? 'single';
    return (
      <div
        className={`it say-msg ${clusterPosClass(clusterPos)}${showAvatar ? ' has-say-avatar' : ''}${answer ? ' turn-answer' : segment.late ? ' is-late' : ' turn-draft'}`}
        aria-label={segment.late ? '迟到记录' : answer ? '最终答复' : '正在回复'}
        data-cluster-pos={clusterPos}
        data-event-id={targetId || undefined}
        data-event-ids={eventIdsAttr}
        data-read-anchor={readAnchor}
        data-read-seq={readSeq}
      >
        {segment.late && (
          <div className="say-msg-meta">
            <span className="say-late-tag">迟到记录</span>
          </div>
        )}
        <div className="say-msg-row">
          <span className="say-msg-gutter" aria-hidden="true">
            {showAvatar && (
              <CompanionAvatar
                sha256={companion.avatarSha256}
                name={companion.displayName}
                size={28}
                className="say-gutter-avatar"
              />
            )}
          </span>
          <DuetSayBubbleBody
            eventId={targetId || segment.key}
            text={segment.text}
            spoken={segment.spoken}
            taskId={taskId}
            phase={segment.phase}
            voiceMode={voiceMode}
            bodyClass="say-msg-body"
            surfaceContext={surfaceContext}
            inlineTimeEl={inlineTimeEl}
            onLongPressInspect={isVoiceC2C && !isPA ? onInspectAttempt : undefined}
          />
        </div>
        {runTrigger && <div className="say-msg-foot">{runTrigger}</div>}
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
        data-read-anchor={readAnchor}
        data-read-seq={readSeq}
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
      readAnchor={readAnchor}
      readSeq={readSeq}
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
  quoteIndex,
  runTrigger,
  onInspectAttempt,
  taskId,
  streaming,
  isLatestTurn,
  clusterMeta,
  companion,
}: {
  segment: Extract<Segment, { kind: 'busReply' }>;
  answer: boolean;
  isVoiceC2C?: boolean;
  voiceMode?: boolean;
  onJumpToAnchor?: (targetRef: string, fromEventId: string) => void;
  fallbackSummary?: string;
  quoteIndex?: TimelineQuoteIndex;
  runTrigger?: ReactNode;
  onInspectAttempt?: () => void;
  taskId?: string;
  streaming: boolean;
  isLatestTurn: boolean;
  clusterMeta?: ClusterNodeMeta;
  companion: CompanionIdentity;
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
  const hasEditedSuffix = isInterrupted || segment.editedAt !== undefined;
  const editedTime = segment.editedAt !== undefined ? hhmm(segment.editedAt) : '';
  const timeTitle = isInterrupted
    ? (editedTime ? `已打断于 ${editedTime}` : '已打断')
    : segment.editedAt !== undefined
      ? (editedTime ? `已编辑于 ${editedTime}` : '已编辑')
      : undefined;

  const showQuote = shouldShowQuoteBar(segment.replyTo, segment.eventId, quoteIndex);
  const quoteEntry = segment.replyTo ? quoteIndex?.byRef.get(segment.replyTo) : undefined;
  const quoteEl =
    showQuote && segment.replyTo && (Boolean(quoteEntry) || Boolean(fallbackSummary)) ? (
      <BubbleQuoteBar
        replyTo={segment.replyTo}
        fromEventId={segment.eventId}
        quoteEntry={quoteEntry}
        fallbackSummary={fallbackSummary}
        onJumpToAnchor={onJumpToAnchor}
      />
    ) : null;
  const fallbackNoteEl =
    fallbackSummary && (!quoteEl || Boolean(quoteEntry)) ? (
      <div className="bus-reply-ref-fallback" role="note">
        引用摘要：{fallbackSummary}
      </div>
    ) : null;

  const detailTimeEl =
    segment.createdAt > 0 ? (
      <div className="turn-response-time mono" title={timeTitle}>
        {hhmm(segment.createdAt)}
        {isInterrupted ? (
          <span className="say-msg-edited"> · 已打断</span>
        ) : (
          segment.editedAt !== undefined && <span className="say-msg-edited"> · 已编辑</span>
        )}
      </div>
    ) : null;

  const detailHeader =
    segment.late || quoteEl || fallbackNoteEl ? (
      <>
        {segment.late && (
          <div className="say-msg-meta">
            <span className="say-late-tag">迟到记录</span>
          </div>
        )}
        {quoteEl}
        {fallbackNoteEl}
      </>
    ) : null;

  if (!hasText && hasDetail) {
    return (
      <TurnDetailBlock
        className={`bus-reply-seg bus-detail-only${answer ? ' turn-answer' : ''}${segment.late ? ' is-late' : ''}`}
        ariaLabel={segment.late ? '迟到记录' : answer ? '最终答复' : '详细内容'}
        eventId={segment.eventId}
        busReplySeq={segment.seq}
        readAnchor={segment.eventId}
        readSeq={segment.seq > 0 ? segment.seq : undefined}
        interrupted={isInterrupted}
        header={detailHeader}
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
        readAnchor={segment.eventId}
        readSeq={segment.seq > 0 ? segment.seq : undefined}
        interrupted={isInterrupted}
        header={detailHeader}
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
          readAnchor={segment.eventId ? `${segment.eventId}~detail` : undefined}
          readEventId={segment.eventId || undefined}
          readSeq={segment.seq > 0 ? segment.seq : undefined}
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
      </>
    );
  }

  const inlineTimeEl =
    segment.createdAt > 0 ? (
      <span className="say-msg-time mono" title={timeTitle}>
        {hhmm(segment.createdAt)}
        {isInterrupted ? (
          <span className="say-msg-edited"> · 已打断</span>
        ) : (
          segment.editedAt !== undefined && <span className="say-msg-edited"> · 已编辑</span>
        )}
      </span>
    ) : null;
  const showAvatar = clusterMeta ? clusterMeta.showAvatar : true;
  const clusterPos = clusterMeta?.pos ?? 'single';
  const bubbleEl = (
    <div
      className={`it say-msg bus-reply-seg ${clusterPosClass(clusterPos)}${showAvatar ? ' has-say-avatar' : ''}${answer ? ' turn-answer' : ''}${spokenRail ? ' is-spoken-rail' : ''}${segment.late ? ' is-late' : ''}`}
      aria-label={segment.late ? '迟到记录' : answer ? '最终答复' : '会话消息'}
      data-cluster-pos={clusterPos}
      data-event-id={segment.eventId}
      data-bus-reply-seq={segment.seq}
      data-read-anchor={segment.eventId || undefined}
      data-read-seq={segment.seq > 0 ? segment.seq : undefined}
      data-interrupted={isInterrupted ? 'true' : undefined}
      data-duplex-rail={spokenRail ? 'spoken' : undefined}
      data-spoken-seq={spokenRail ? segment.seq : undefined}
    >
      {segment.late && (
        <div className="say-msg-meta">
          <span className="say-late-tag">迟到记录</span>
        </div>
      )}
      <div className="say-msg-row">
        <span className="say-msg-gutter" aria-hidden="true">
          {showAvatar && (
            <CompanionAvatar
              sha256={companion.avatarSha256}
              name={companion.displayName}
              size={28}
              className="say-gutter-avatar"
            />
          )}
        </span>
        <DuetSayBubbleBody
          eventId={segment.eventId}
          text={segment.text}
          spoken={segment.spoken}
          taskId={taskId}
          phase={segment.phase}
          voiceMode={voiceMode}
          bodyClass="say-msg-body bus-reply-body"
          surfaceContext={surfaceContext}
          quoteEl={quoteEl}
          inlineTimeEl={inlineTimeEl}
          hasEditedTag={hasEditedSuffix}
          onLongPressInspect={isVoiceC2C ? onInspectAttempt : undefined}
        />
      </div>
      {fallbackNoteEl}
      {!hasDetail && runTrigger && <div className="say-msg-foot">{runTrigger}</div>}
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
        readAnchor={segment.eventId ? `${segment.eventId}~detail` : undefined}
        readEventId={segment.eventId || undefined}
        readSeq={segment.seq > 0 ? segment.seq : undefined}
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
    </>
  );
}

function tokenCount(value: number): string { return value >= 1000 ? `${Math.round(value / 1000)}K` : String(value); }
function usage(before?: number, after?: number): string { return before !== undefined && after !== undefined ? ` · ${tokenCount(before)} → ${tokenCount(after)}` : ''; }

/** Keep the answer and direct messages visible, with one chronological process disclosure per turn. */
export function Segments({
  segs,
  projectedSegs,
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
  onJumpToAnchor,
  jumpFallbackByEventId,
  quoteIndex,
  companion: companionProp,
  initialDayKey,
  leadingUserTimestamp,
  hasTrailingTypingBubble = false,
  workMap: workMapProp,
  turnLayout: turnLayoutProp,
  turnTokenMeta,
  runInspectorTrigger,
  onInspectAttempt,
}: {
  segs: Segment[];
  projectedSegs?: Segment[];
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
  quoteIndex?: TimelineQuoteIndex;
  companion?: CompanionIdentity;
  initialDayKey?: string;
  leadingUserTimestamp?: number;
  hasTrailingTypingBubble?: boolean;
  workMap?: ReturnType<typeof buildTurnWorkMap>;
  turnLayout?: TurnSegmentLayout;
  turnTokenMeta?: TurnTokenMeta | null;
  runInspectorTrigger?: ReactNode;
  onInspectAttempt?: () => void;
}) {
  const defaultCompanion = useCompanionIdentity();
  const companion = companionProp ?? defaultCompanion;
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
  const lastBubbleKey = useMemo(() => {
    if (!(isPA || effectiveVoiceC2C) || !runInspectorTrigger) return '';
    for (let i = visible.length - 1; i >= 0; i--) {
      const s = visible[i];
      if (s.kind === 'busReply' || s.kind === 'msg') return s.key;
    }
    return '';
  }, [isPA, effectiveVoiceC2C, runInspectorTrigger, visible]);
  const { workByKey, lastWorkKey } = useMemo(
    () => workMapProp ?? buildTurnWorkMap(visible),
    [workMapProp, visible],
  );
  const promotedInputKey = useMemo(() => {
    if (!promoteFirstInput) return '';
    const first = visible.find((s) => s.kind === 'input');
    return first ? first.key : '';
  }, [promoteFirstInput, visible]);
  const hasProcess = useMemo(
    () => Array.from(workByKey.values()).some((g) => g.items.length > 0) || (workByKey.size > 0 && live),
    [workByKey, live],
  );

  const { dayBreakBefore, clusterMap } = useMemo(
    () =>
      turnLayoutProp ??
      computeTurnSegmentLayout({
        visible,
        workByKey,
        reply,
        live,
        hideInlineProcess: effectiveHideProcess,
        renderMsgAsSay: effectiveRenderMsgAsSay,
        attemptFinishedAt,
        initialDayKey,
        leadingUserTimestamp,
        hasTrailingTypingBubble,
      }),
    [
      turnLayoutProp,
      visible,
      workByKey,
      reply,
      live,
      effectiveHideProcess,
      effectiveRenderMsgAsSay,
      attemptFinishedAt,
      initialDayKey,
      leadingUserTimestamp,
      hasTrailingTypingBubble,
    ],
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
      {visible.map((s) => {
        const dayBreakTs = dayBreakBefore.get(s.key);
        const clusterMeta = clusterMap.get(s.key);
        const wrapWithDate = (el: ReactNode) =>
          dayBreakTs !== undefined ? (
            <Fragment key={s.key}>
              <DateDividerBar timestamp={dayBreakTs} />
              {el}
            </Fragment>
          ) : (
            <Fragment key={s.key}>{el}</Fragment>
          );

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
                key={s.key}
                segment={group}
                live={groupLive}
                tokenMeta={isLastGroup ? turnTokenMeta : undefined}
              />
            );
          }
          case 'input': {
            const pureUi = isPureUiSubmissionMessage(s.input.body);
            if (pureUi) {
              return wrapWithDate(
                <PureUiSubmissionRail
                  ui={pureUi}
                  timestamp={s.input.createdAt}
                  receiptState="read"
                  inputId={s.input.inputId}
                />,
              );
            }
            const isPromotedPrimary = Boolean(promotedInputKey && s.key === promotedInputKey);
            const isVoiceStyled = Boolean(isPromotedPrimary || s.input.voiceMode || effectiveVoiceC2C);
            const pos = clusterMeta?.pos ?? 'single';
            return wrapWithDate(
              <div
                className={`it u ${clusterPosClass(pos)}${isVoiceStyled ? '' : ' u-injected'}`}
                data-cluster-pos={pos}
                data-input-id={s.input.inputId}
                data-injected-state={isVoiceStyled ? undefined : 'injected'}
                data-inject-mechanism={isVoiceStyled ? undefined : s.input.mechanism || undefined}
                data-voice-origin={s.input.voiceMode ? 'true' : undefined}
              >
                <div className="ub">
                  <HumanBubbleInner
                    rawText={s.input.body}
                    voiceOrigin={Boolean(s.input.voiceMode)}
                    timestamp={s.input.createdAt}
                    receiptState="read"
                    sourceId={s.input.inputId}
                    onJumpToAnchor={onJumpToAnchor}
                  />
                </div>
              </div>,
            );
          }
          case 'msg':
            return wrapWithDate(
              <MsgSegmentRow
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
                clusterMeta={clusterMeta}
                companion={companion}
              />,
            );
          case 'busReply':
            return wrapWithDate(
              <BusReplyRow
                answer={s === reply}
                segment={s}
                isVoiceC2C={effectiveVoiceC2C}
                voiceMode={voiceMode}
                onJumpToAnchor={onJumpToAnchor}
                fallbackSummary={jumpFallbackByEventId?.[s.eventId]}
                quoteIndex={quoteIndex}
                runTrigger={s.key === lastBubbleKey ? runInspectorTrigger : undefined}
                onInspectAttempt={effectiveVoiceC2C ? onInspectAttempt : undefined}
                taskId={effectiveTaskId}
                streaming={live}
                isLatestTurn={isLatestTurn}
                clusterMeta={clusterMeta}
                companion={companion}
              />,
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
