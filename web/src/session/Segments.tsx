import { useEffect, useMemo, useState } from 'react';
import { ChevronRight, CornerUpLeft } from 'lucide-react';
import { Md } from '../components/Md';
import { ReactionBar, useReactionTouchOpen } from '../components/ReactionBar';
import { hhmm, type TurnTokenMeta } from '../lib/format';
import { groupReadSteps, selectTurnReply, projectTurnMessages, type Segment, type TargetReactionSummary, type ToolStep } from '../lib/segments';
import { latestThoughtParagraph, thoughtExcerpt } from '../lib/thoughtPreview';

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
  const [openThoughts, setOpenThoughts] = useState<string[]>([]);
  const [openReads, setOpenReads] = useState<string[]>([]);
  const [now, setNow] = useState(Date.now());
  useEffect(() => {
    if (!live) return;
    const id = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(id);
  }, [live]);

  const thoughts = segment.items.filter((item) => item.kind === 'thought');
  const allThoughtsOpen = thoughts.length > 1 && thoughts.every((item) => openThoughts.includes(item.key));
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
  const rows = groupReadSteps(segment.items);
  const duration = elapsed((live ? now : segment.endedAt) - segment.startedAt);
  const showCollapsedAnomaly = Boolean(tokenMeta?.isAnomaly && !open);
  return (
    <div className={`it proc-details ${open ? 'is-open' : ''}`}>
      <button type="button" className="proc-summary" aria-expanded={open} onClick={() => setOpen((value) => !value)}>
        <span className="proc-heading">
          <ChevronRight size={12} strokeWidth={1.8} className="proc-chev" aria-hidden="true" />
          {live ? (
            <>
              <span className="proc-status ell">{activeStep ? `运行中 ${activeStep.title}` : '思考中'}</span>
              {steps.length > 0 && <span className="proc-counts">{toolCounts(steps)}</span>}
              {showCollapsedAnomaly && tokenMeta && (
                <span
                  className="proc-reset-meta mono"
                  data-token-usage=""
                  title={tokenMeta.title}
                >
                  {tokenMeta.text}
                </span>
              )}
              <span className="proc-timer">{duration}</span>
            </>
          ) : (
            <>
              <span>过程 · {summary}</span>
              {showCollapsedAnomaly && tokenMeta && (
                <span
                  className="proc-reset-meta mono"
                  data-token-usage=""
                  title={tokenMeta.title}
                >
                  {tokenMeta.text}
                </span>
              )}
              {segment.endedAt > segment.startedAt && <span className="proc-timer">{duration}</span>}
            </>
          )}
        </span>
        {live && !open && preview && <span className="proc-preview">{preview}</span>}
      </button>
      {open && (
        <div className="proc-body">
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
                return <li key={row.key} className="proc-read-group">
                  <button type="button" className="proc-step proc-step-button" aria-expanded={expanded} onClick={() => setOpenReads((old) => expanded ? old.filter((key) => key !== row.key) : [...old, row.key])}>
                    <ChevronRight size={11} className={expanded ? 'proc-row-open' : ''} aria-hidden="true" />
                    <span className="proc-step-k">读取</span><span className="proc-step-tg ell">{row.steps.length} 个文件</span>
                  </button>
                  {expanded && <ul className="proc-read-files">{row.steps.map((step) => <li key={step.id} title={step.title}>{step.title}</li>)}</ul>}
                </li>;
              }
              if (row.kind === 'progress') return (
                <li key={row.key} className="proc-progress" data-event-id={row.eventIds?.[0]} data-event-ids={row.eventIds?.join(' ')}>
                  <span className="proc-step-k">进展</span>
                  <span>{row.text}</span>
                </li>
              );
              if (row.kind === 'thought') {
                const expanded = allThoughtsOpen || openThoughts.includes(row.key);
                return <li key={row.key}>
                  <button type="button" className="proc-step proc-step-button" aria-expanded={expanded} onClick={() => setOpenThoughts((old) => old.includes(row.key) ? old.filter((key) => key !== row.key) : [...old, row.key])}>
                    <span className="proc-step-k">思考</span><span className="proc-step-tg ell">{thoughtExcerpt(row.text)}</span>
                  </button>
                  {expanded && <div className="proc-thought-full">{row.text}</div>}
                </li>;
              }
              return <li key={row.key} className="proc-step" title={row.step.title}>
                <span className="proc-step-k">{row.step.verb}</span>
                <span className="proc-step-tg ell">{row.step.title}</span>
                {row.step.status === 'in_progress' && <span className="spin" aria-label="运行中" />}
              </li>;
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
        </div>
      )}
    </div>
  );
}

function MsgSegmentRow({
  segment,
  answer,
  showHeading,
  taskId,
  reactions,
  displayOnly,
}: {
  segment: Extract<Segment, { kind: 'msg' }>;
  answer: boolean;
  showHeading: boolean;
  taskId?: string;
  reactions?: ReadonlyMap<string, TargetReactionSummary>;
  displayOnly?: boolean;
}) {
  const { touchOpen, holdProps } = useReactionTouchOpen();
  const targetId = segment.targetId;
  return (
    <div
      className={answer ? 'it react-host turn-answer' : 'it turn-draft'}
      aria-label={answer ? '最终答复' : segment.late ? '迟到记录' : '正在回复'}
      data-event-id={targetId || undefined}
      data-event-ids={segment.eventIds && segment.eventIds.length > 1 ? segment.eventIds.join(' ') : undefined}
      {...holdProps}
    >
      {answer && showHeading && <div className="turn-answer-heading">答复</div>}
      {segment.late && <div className="turn-answer-heading">迟到记录</div>}
      <Md text={segment.text} />
      {answer && taskId && targetId && (
        <ReactionBar
          taskId={taskId}
          targetId={targetId}
          summary={reactions?.get(targetId)}
          displayOnly={displayOnly}
          touchOpen={touchOpen}
        />
      )}
    </div>
  );
}

function BusReplyRow({
  segment,
  answer,
  taskId,
  reactions,
  displayOnly,
  onJumpToAnchor,
  fallbackSummary,
}: {
  segment: Extract<Segment, { kind: 'busReply' }>;
  answer: boolean;
  taskId?: string;
  reactions?: ReadonlyMap<string, TargetReactionSummary>;
  displayOnly?: boolean;
  onJumpToAnchor?: (targetRef: string, fromEventId: string) => void;
  fallbackSummary?: string;
}) {
  const { touchOpen, holdProps } = useReactionTouchOpen();
  const spokenRail = !answer && !segment.late;
  return (
    <div
      className={`it bus-reply-seg react-host${answer ? ' turn-answer' : ''}${spokenRail ? ' is-spoken-rail' : ''}`}
      aria-label={answer ? '最终答复' : segment.late ? '迟到记录' : '会话消息'}
      data-event-id={segment.eventId}
      data-bus-reply-seq={segment.seq}
      data-duplex-rail={spokenRail ? 'spoken' : undefined}
      data-spoken-seq={spokenRail ? segment.seq : undefined}
      {...holdProps}
    >
      <div className="bus-reply-bubble">
        <div className="bus-reply-hd">
          <span className="bus-reply-time mono">{hhmm(segment.createdAt)}</span>
          {spokenRail && <span className="bus-reply-rail-tag">实时</span>}
          {answer && <span>答复</span>}
          {segment.late && <span>迟到记录</span>}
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
        {fallbackSummary && (
          <div className="bus-reply-ref-fallback" role="note">
            引用摘要：{fallbackSummary}
          </div>
        )}
        <div className="bus-reply-body">
          <Md text={segment.text} />
        </div>
      </div>
      {taskId && segment.eventId && !segment.late && (
        <ReactionBar
          taskId={taskId}
          targetId={segment.eventId}
          summary={reactions?.get(segment.eventId)}
          displayOnly={displayOnly}
          touchOpen={touchOpen}
        />
      )}
    </div>
  );
}

function tokenCount(value: number): string { return value >= 1000 ? `${Math.round(value / 1000)}K` : String(value); }
function usage(before?: number, after?: number): string { return before !== undefined && after !== undefined ? ` · ${tokenCount(before)} → ${tokenCount(after)}` : ''; }

/** Keep the answer and direct messages visible, with one chronological process disclosure per turn. */
export function Segments({
  segs,
  live = false,
  isPA = false,
  replyEventId,
  taskId,
  reactions,
  displayOnly = false,
  onJumpToAnchor,
  jumpFallbackByEventId,
  turnTokenMeta,
}: {
  segs: Segment[];
  live?: boolean;
  isPA?: boolean;
  replyEventId?: string;
  compact?: boolean;
  taskId?: string;
  reactions?: ReadonlyMap<string, TargetReactionSummary>;
  displayOnly?: boolean;
  onJumpToAnchor?: (targetRef: string, fromEventId: string) => void;
  jumpFallbackByEventId?: Readonly<Record<string, string>>;
  turnTokenMeta?: TurnTokenMeta | null;
}) {
  const reply = useMemo(() => selectTurnReply(segs, live, replyEventId), [segs, live, replyEventId]);
  const visible = useMemo(() => projectTurnMessages(segs, reply, live, isPA), [segs, reply, live, isPA]);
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
      {visible.map((s) => {
        switch (s.kind) {
          case 'work': {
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
          case 'input':
            return (
              <div
                className="it u u-injected"
                key={s.key}
                data-input-id={s.input.inputId}
                data-injected-state="injected"
                data-inject-mechanism={s.input.mechanism || undefined}
              >
                <div className="ub">{s.input.body}</div>
                <div className="umeta umeta-injected">
                  <span className="umeta-time mono">{hhmm(s.input.createdAt)}</span>
                  <span className="umeta-sep" aria-hidden="true">·</span>
                  <span className="umeta-injected-mark">已并入</span>
                </div>
              </div>
            );
          case 'msg':
            return (
              <MsgSegmentRow
                key={s.key}
                segment={s}
                answer={s === reply}
                showHeading={hasProcess || visible.some((part) => part.kind === 'busReply')}
                taskId={taskId}
                reactions={reactions}
                displayOnly={displayOnly}
              />
            );
          case 'busReply':
            return (
              <BusReplyRow
                key={s.key}
                answer={s === reply}
                segment={s}
                taskId={taskId}
                reactions={reactions}
                displayOnly={displayOnly}
                onJumpToAnchor={onJumpToAnchor}
                fallbackSummary={jumpFallbackByEventId?.[s.eventId]}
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
          case 'rollover':
            return (
              <div className="it dline faint" key={s.key}>
                已切换新会话节点{s.generation !== undefined ? ` · 第 ${s.generation} 代` : ''}
                {usage(s.usedBefore, s.usedAfter)}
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
