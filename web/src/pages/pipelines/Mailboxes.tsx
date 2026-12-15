import { useState } from 'react';
import { Search } from 'lucide-react';
import type { BusMailboxView, BusMessagePeekView } from '../../generated/protocol';
import { api, errMsg } from '../../lib/api';
import { paths } from '../../lib/router';
import { CopyValue, Disclosure, ErrorLine, Section, Timestamp, matches } from './shared';
import { TaskLink, Unavailable, type ProjectionProps } from './projection';

function MessagePeek({ mailbox }: { mailbox: BusMailboxView }) {
  const [unread, setUnread] = useState(mailbox.unreadDirect);
  const [rows, setRows] = useState<BusMessagePeekView[]>([]);
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const [more, setMore] = useState(false);
  const [error, setError] = useState('');
  // Plaintext belongs only to this explicitly opened panel. No polling, snapshots or read ACK.
  const load = async () => {
    if (busy) return;
    setOpen(true);
    setBusy(true);
    setError('');
    try {
      const afterSeq = rows.at(-1)?.msgSeq ?? 0;
      const { messages, remainingUnread } = await api.peekBusMessages({ mailboxId: mailbox.mailboxId, afterSeq, limit: 20 });
      setRows([...rows, ...messages]);
      setUnread(remainingUnread);
      setMore(messages.length === 20 && rows.length + messages.length < remainingUnread);
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setBusy(false);
    }
  };
  return <>
    <button className="btn" type="button" aria-expanded={open} disabled={busy} onClick={() => {
      if (open) { setOpen(false); setRows([]); setMore(false); }
      else void load();
    }}>{open ? '收起消息' : `查看未读直达 · ${mailbox.unreadDirect}`}</button>
    {open && <section aria-label="只读消息" className="pipe-peek">
      <h3>未读总量 {unread} · 只读</h3>
      {rows.map((m) => <article key={m.msgId}>
        <div className="pipe-inline pipe-sub">
          <CopyValue label="复制消息 ID" value={m.msgId} />
          <span>{m.fromMailboxId} · {m.state}{m.noWake && ' · 静默'}</span>
          <Timestamp ms={m.createdAt} />
        </div>
        {m.replyToMsgId && <p className="pipe-note">回复 {m.replyToMsgId}</p>}
        <p className="pipe-prose">{m.body}</p>
      </article>)}
      <ErrorLine error={error} />
      {busy && <p className="pipe-note">读取中…</p>}
      {!busy && (more || error) && <button className="btn" type="button" onClick={() => void load()}>{error ? '重试' : '下一页'}</button>}
    </section>}
  </>;
}

function Feed({ sample, filter: globalFilter }: ProjectionProps) {
  const [filter, setFilter] = useState('');
  const items = sample.recentFeedItems.filter((i) => [globalFilter, filter].every((q) => matches(q, i.title, i.topicId, i.severity, i.dedupKey)))
    .sort((a, b) => b.itemSeq - a.itemSeq);
  return <>
    <div className="pipe-inline">
      <h3>入站流</h3>
      <label className="pipe-search"><Search size={13} />
        <input type="search" aria-label="筛选入站样本" placeholder="筛选入站样本" value={filter} onChange={(e) => setFilter(e.target.value)} />
      </label>
    </div>
    <Unavailable sample={sample} part="recentFeedItems" />
    {items.map((i) => <div key={i.itemSeq} className="pipe-feed">
      <div className="pipe-summary">
        <span>{i.title}</span>
        <span className="pipe-sub mono">#{i.itemSeq} · {i.topicId} · {i.severity}</span>
      </div>
      <Timestamp ms={i.publishedAt} />
      <CopyValue value={i.dedupKey} label="复制去重键" />
    </div>)}
    {!items.length && !sample.unavailable.includes('recentFeedItems') && <p className="pipe-note">暂无匹配的入站样本</p>}
  </>;
}

export function Mailboxes({ sample, filter }: ProjectionProps) {
  return (
    <Section title="信箱 / 入站流 / 防环告警">
      <h3>活跃信箱</h3>
      <Unavailable sample={sample} part="mailboxes" />
      <Unavailable sample={sample} part="subscriptions" />
      {sample.mailboxes.map((m) => <div key={m.mailboxId}
        hidden={!matches(filter, m.mailboxId, m.title, m.wakePolicy, m.presence)}>
        <Disclosure label={m.title} title={m.title} sub={`${m.mailboxId} · ${m.presence} · ${m.wakePolicy}`}
          value={<><span>未读直达 {m.unreadDirect}</span>
            <span>订阅 {m.activeSubscriptions ?? '未知'} · 积压 {m.cursorLag ?? '未知'}</span></>}>
          <div className="pipe-inline">
            <CopyValue value={m.mailboxId} label="复制信箱 ID" />
            <MessagePeek mailbox={m} />
          </div>
          {sample.subscriptions.filter((s) => s.mailboxId === m.mailboxId).map((s) => <div className="pipe-inline" key={s.topicId}>
            <span className="mono">{s.topicId}</span>
            <span className="pipe-sub">{s.wakeMode} {s.wakeFilter} · 游标 {s.cursorSeq} · 积压 {s.cursorLag}</span>
          </div>)}
        </Disclosure>
      </div>)}
      {!sample.mailboxes.length && !sample.unavailable.includes('mailboxes') && <p className="pipe-note">暂无活跃信箱</p>}
      <Feed sample={sample} filter={filter} />
      <h3>防环告警与死信</h3>
      {sample.recentAlerts.map((alert) => matches(filter, alert.taskId, alert.reason, alert.title, alert.summary, alert.ticketId, alert.traceId) &&
        <article className="pipe-alert" key={alert.alertKey}>
          <div className="pipe-inline">
            <Timestamp ms={alert.createdAt} />
            <span>{alert.title} · {alert.open ? '未解除' : '已解除'}</span>
            <TaskLink id={alert.taskId} sample={sample} />
            <a className="pipe-link" href={paths.session(alert.taskId)}>查看会话 →</a>
          </div>
          <p className="pipe-sub">{alert.summary}</p>
          <div className="pipe-inline mono">
            <span>{alert.reason}</span>
            {alert.ticketId && <CopyValue label="复制票据 ID" value={alert.ticketId} />}
            {alert.autoHopCount != null && <span>跳数 {alert.autoHopCount}</span>}
            {alert.traceId && <CopyValue label="复制 trace ID" value={alert.traceId} />}
          </div>
        </article>)}
      {!sample.recentAlerts.length && <p className="pipe-note">暂无告警</p>}
    </Section>
  );
}
