import { useState, type ReactNode } from 'react';
import { ChevronDown, ChevronRight } from 'lucide-react';
import type { Hebi8InboxResponse, TaskSummary } from '../generated/protocol';
import { useAckHebi8Inbox, useHebi8Inbox } from '../hooks/queries';
import { errMsg } from '../lib/api';
import { paths } from '../lib/router';

interface InboxProps {
  readOnly: boolean;
  tasks?: TaskSummary[];
  children: ReactNode;
}

function InboxBar({ inbox, readOnly, tasks, children }: InboxProps & { inbox: Hebi8InboxResponse }) {
  const [open, setOpen] = useState(false);
  const ack = useAckHebi8Inbox();
  const locked = readOnly || ack.isPending;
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
        <button type="button" className="btn ghost sm" disabled={locked}
          onClick={() => ack.mutate({ upToSeq: inbox.maxEventSeq })}>全部已阅</button>
      </div>
      {ack.isError && <p className="bad-t" role="alert">{errMsg(ack.error)}</p>}
      {inbox.items.map((row) => (
        <article className="h8-inbox-item" key={row.taskId}>
          <div className="grow">
            <a className="h8-inbox-title" href={paths.session(row.taskId)}>{row.title}</a>
            {row.isChild && <span className="h8-inbox-parent">子会话 · {tasks?.find((t) => t.taskId === row.parentTaskId)?.title || row.parentTaskId}</span>}
            <p>{row.lastSummary}</p>
          </div>
          <button type="button" className="btn ghost sm" disabled={locked} title={'标记已阅 · ' + row.title}
            onClick={() => ack.mutate({ taskIds: [row.taskId], upToSeq: row.lastEventSeq })}>已阅</button>
        </article>
      ))}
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
