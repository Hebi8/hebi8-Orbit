import { useEffect, useMemo, useState } from 'react';
import { ChevronRight, CornerUpLeft } from 'lucide-react';
import { Md } from '../components/Md';
import { ReactionBar, useReactionTouchOpen } from '../components/ReactionBar';
import { hhmm } from '../lib/format';
import { groupReadSteps, type Segment, type TargetReactionSummary, type ToolStep } from '../lib/segments';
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

function ProcessGroup({ segment, live }: { segment: Extract<Segment, { kind: 'work' }>; live: boolean }) {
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
  const summary = thoughts.length && steps.length ? `思考与 ${steps.length} 步调用` : steps.length ? `${steps.length} 步调用` : '思考';
  const rows = groupReadSteps(segment.items);
  const duration = elapsed((live ? now : segment.endedAt) - segment.startedAt);
  return (
    <div className={`it proc-details ${open ? 'is-open' : ''}`}>
      <button type="button" className="proc-summary" aria-expanded={open} onClick={() => setOpen((value) => !value)}>
        <span className="proc-heading">
          <ChevronRight size={12} strokeWidth={1.8} className="proc-chev" aria-hidden="true" />
          {live ? (
            <>
              <span className="proc-status ell">{activeStep ? `运行中 ${activeStep.title}` : '思考中'}</span>
              {steps.length > 0 && <span className="proc-counts">{toolCounts(steps)}</span>}
              <span className="proc-timer">{duration}</span>
            </>
          ) : (
            <><span>过程 · {summary}</span>{segment.endedAt > segment.startedAt && <span className="proc-timer">{duration}</span>}</>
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
        </div>
      )}
    </div>
  );
}

function MsgSegmentRow({
  segment,
  taskId,
  reactions,
  displayOnly,
}: {
  segment: Extract<Segment, { kind: 'msg' }>;
  taskId?: string;
  reactions?: ReadonlyMap<string, TargetReactionSummary>;
  displayOnly?: boolean;
}) {
  const { touchOpen, holdProps } = useReactionTouchOpen();
  const targetId = segment.targetId;
  return (
    <div
      className="it react-host"
      data-event-id={targetId || undefined}
      data-event-ids={segment.eventIds && segment.eventIds.length > 1 ? segment.eventIds.join(' ') : undefined}
      {...holdProps}
    >
      <Md text={segment.text} />
      {taskId && targetId && (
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
  taskId,
  reactions,
  displayOnly,
  onJumpToAnchor,
  fallbackSummary,
}: {
  segment: Extract<Segment, { kind: 'busReply' }>;
  taskId?: string;
  reactions?: ReadonlyMap<string, TargetReactionSummary>;
  displayOnly?: boolean;
  onJumpToAnchor?: (targetRef: string, fromEventId: string) => void;
  fallbackSummary?: string;
}) {
  const { touchOpen, holdProps } = useReactionTouchOpen();
  return (
    <div
      className="it bus-reply-seg react-host"
      data-event-id={segment.eventId}
      data-bus-reply-seq={segment.seq}
      {...holdProps}
    >
      <div className="bus-reply-bubble">
        <div className="bus-reply-hd">
          <span className="bus-reply-time mono">{hhmm(segment.createdAt)}</span>
          {segment.replyTo && (
            <button
              type="button"
              className="bus-reply-anchor"
              title={`定位引用 ${segment.replyTo}（不发送、不标读）`}
              onClick={() => onJumpToAnchor?.(segment.replyTo!, segment.eventId)}
            >
              <CornerUpLeft size={11} strokeWidth={1.75} aria-hidden="true" />
              <span className="mono ell">回复 {segment.replyTo}</span>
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
      {taskId && segment.eventId && (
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

/** Keep prose in order, render mid-turn busReply bubbles distinctly, and expose one chronological process disclosure per turn. */
export function Segments({
  segs,
  live = false,
  taskId,
  reactions,
  displayOnly = false,
  onJumpToAnchor,
  jumpFallbackByEventId,
}: {
  segs: Segment[];
  live?: boolean;
  compact?: boolean;
  taskId?: string;
  reactions?: ReadonlyMap<string, TargetReactionSummary>;
  displayOnly?: boolean;
  onJumpToAnchor?: (targetRef: string, fromEventId: string) => void;
  jumpFallbackByEventId?: Readonly<Record<string, string>>;
}) {
  const process = useMemo(() => {
    const groups = segs.filter((s) => s.kind === 'work');
    if (groups.length < 2) return groups[0];
    return { ...groups[0], items: groups.flatMap((s) => s.items), endedAt: groups[groups.length - 1].endedAt };
  }, [segs]);
  return <>{segs.map((s) => {
    switch (s.kind) {
      case 'work': return process.key === s.key && (process.items.length > 0 || live)
        ? <ProcessGroup key={s.key} segment={process} live={live && segs.at(-1)?.kind === 'work'} />
        : null;
      case 'input': return (
        <div className="it u" key={s.key} data-input-id={s.input.inputId}>
          <div className="ub">{s.input.body}</div>
          <div className="umeta hover-meta">{hhmm(s.input.createdAt)} · 本轮已接收</div>
        </div>
      );
      case 'msg': return <MsgSegmentRow key={s.key} segment={s} taskId={taskId} reactions={reactions} displayOnly={displayOnly} />;
      case 'busReply': return (
        <BusReplyRow
          key={s.key}
          segment={s}
          taskId={taskId}
          reactions={reactions}
          displayOnly={displayOnly}
          onJumpToAnchor={onJumpToAnchor}
          fallbackSummary={jumpFallbackByEventId?.[s.eventId]}
        />
      );
      case 'compact': return <div className="it dline faint" key={s.key}>{s.status === 'failed' ? '上下文压缩未完成' : '已压缩上下文'}{usage(s.usedBefore, s.usedAfter)}{s.summary && <span> · {s.summary}</span>}</div>;
      case 'rollover': return <div className="it dline faint" key={s.key}>已切换新会话节点{s.generation !== undefined ? ` · 第 ${s.generation} 代` : ''}{usage(s.usedBefore, s.usedAfter)}</div>;
      case 'board': return <div className="it bm" key={s.key} style={{ padding: '4px 0' }}><span className="seq mono">#{s.seq}</span><div style={{ minWidth: 0 }}><span className={`who ${s.author === 'human' || s.author === 'user' ? 'you' : ''}`}>{s.author === 'human' ? '你' : s.author}</span>{s.mention && <span className="men">@{s.mention}</span>}<div className="body2 bm-body"><Md text={s.body} /></div></div></div>;
      case 'note': return <div className="it dline faint" key={s.key}>{s.text}</div>;
    }
  })}</>;
}
