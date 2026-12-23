import { useRef, useState, type ReactNode } from 'react';
import { ChevronDown, ChevronRight } from 'lucide-react';
import type { Hebi8InboxResponse, TaskSummary } from '../generated/protocol';
import { useAckHebi8Inbox, useHebi8Inbox } from '../hooks/queries';
import { errMsg } from '../lib/api';
import { STAGE2_LABELS } from '../lib/commandReceipts';
import { paths } from '../lib/router';

interface InboxProps {
  readOnly: boolean;
  tasks?: TaskSummary[];
  children: ReactNode;
}

interface PendingAckToken {
  seq: number;
  taskIds?: string[];
}

function InboxBar({ inbox, readOnly, tasks, children }: InboxProps & { inbox: Hebi8InboxResponse }) {
  const [open, setOpen] = useState(false);
  const [ackError, setAckError] = useState('');
  const tokenSeqRef = useRef(0);
  const inFlightAcksRef = useRef(new Map<number, PendingAckToken>());
  const [pendingState, setPendingState] = useState<{ globalMaxSeq: number; byTask: Record<string, number> }>({
    globalMaxSeq: 0,
    byTask: {},
  });
  const ack = useAckHebi8Inbox();

  const recomputePending = () => {
    let globalMaxSeq = 0;
    const byTask: Record<string, number> = {};
    for (const entry of inFlightAcksRef.current.values()) {
      if (!entry.taskIds || entry.taskIds.length === 0) {
        if (entry.seq > globalMaxSeq) globalMaxSeq = entry.seq;
      } else {
        for (const tid of entry.taskIds) {
          if (entry.seq > (byTask[tid] ?? 0)) byTask[tid] = entry.seq;
        }
      }
    }
    setPendingState({ globalMaxSeq, byTask });
  };

  const triggerAck = async (req: { taskIds?: string[]; upToSeq: number }) => {
    if (readOnly) return;
    const token = ++tokenSeqRef.current;
    inFlightAcksRef.current.set(token, { seq: req.upToSeq, taskIds: req.taskIds });
    recomputePending();
    setAckError('');
    try {
      await ack.mutateAsync(req);
    } catch (err) {
      setAckError(errMsg(err));
    } finally {
      inFlightAcksRef.current.delete(token);
      recomputePending();
    }
  };

  const allAcking = pendingState.globalMaxSeq >= inbox.maxEventSeq && inbox.maxEventSeq > 0;
  const lockedAll = readOnly || allAcking;
  return <>
    <div className="h8-inbox-bar">
      <button type="button" className="h8-inbox-toggle" aria-expanded={open} onClick={() => setOpen(!open)}>
        {open ? <ChevronDown size={13} /> : <ChevronRight size={13} />}
        参与信箱 <span className="mono">{inbox.unreadCount}</span>
      </button>
      {children}
    </div>
    {open && <section className="h8-inbox" aria-label="参与信箱">
      <div className="h8-inbox-actions">
        <span className="muted">{inbox.unreadCount} 个会话有更新</span>
        <button type="button" className="btn ghost sm" disabled={lockedAll}
          onClick={() => void triggerAck({ upToSeq: inbox.maxEventSeq })}>
          {allAcking ? STAGE2_LABELS.inboxAcking : '全部已阅'}
        </button>
      </div>
      {ackError && <p className="bad-t" role="alert">{ackError}</p>}
      {inbox.items.map((row) => {
        const globalCovers = pendingState.globalMaxSeq > 0 && row.lastEventSeq <= pendingState.globalMaxSeq;
        const taskSeq = pendingState.byTask[row.taskId] ?? 0;
        const taskCovers = taskSeq > 0 && row.lastEventSeq <= taskSeq;
        const ackingRow = globalCovers || taskCovers;
        return (
          <article className={`h8-inbox-item ${ackingRow ? 'is-acking' : ''}`} key={row.taskId} style={ackingRow ? { opacity: 0.65 } : undefined}>
            <div className="grow">
              <a className="h8-inbox-title" href={paths.session(row.taskId)}>{row.title}</a>
              {row.isChild && <span className="h8-inbox-parent">子会话 · {tasks?.find((t) => t.taskId === row.parentTaskId)?.title || row.parentTaskId}</span>}
              <p>{row.lastSummary}</p>
            </div>
            <button type="button" className="btn ghost sm" disabled={readOnly || ackingRow} title={'标记已阅 · ' + row.title}
              onClick={() => void triggerAck({ taskIds: [row.taskId], upToSeq: row.lastEventSeq })}>
              {ackingRow ? STAGE2_LABELS.inboxAcking : '已阅'}
            </button>
          </article>
        );
      })}
    </section>}
  </>;
}

export function Hebi8Inbox({ readOnly, tasks, children }: InboxProps) {
  const query = useHebi8Inbox();
  if (!query.data?.unreadCount && !children && !query.isError) return null;
  return <div className="h8-prompt-wrap">
    {query.isError && <div className="h8-inbox-actions muted">参与信箱暂不可达
      <button type="button" className="btn ghost sm" onClick={() => void query.refetch()}>重试</button>
    </div>}
    {query.data?.unreadCount
      ? <InboxBar inbox={query.data} readOnly={readOnly || query.isError} tasks={tasks}>{children}</InboxBar>
      : children}
  </div>;
}
