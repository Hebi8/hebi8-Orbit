import { useState } from 'react';
import { Search } from 'lucide-react';
import type { BootstrapResponse, BusMailboxView } from '../../generated/protocol';
import { StatusMark } from '../../components/StatusMark';
import { useResolveBusAlert, useWorkReadOnly, type BackplaneSample } from '../../hooks/queries';
import { useMessagePeek } from '../../hooks/useMessagePeek';
import { errMsg } from '../../lib/api';
import type { SessionMark } from '../../lib/format';
import { toast } from '../../store/useWorkbenchStore';
import { CopyValue, Disclosure, ErrorLine, Section, Timestamp, matches, usePipeline } from './shared';
import { TaskLink, Unavailable, taskPath, targetName, type ProjectionProps } from './projection';

function messageStateMark(state: string): SessionMark {
  switch (state.trim().toLowerCase()) {
    case 'unread':
      return 'ready';
    case 'pending':
    case 'armed':
    case 'queued':
      return 'armed';
    case 'failed':
    case 'expired':
    case 'dead':
      return 'failed';
    default:
      return null;
  }
}

function formatMessageSender(
  boot: BootstrapResponse,
  fromMailboxId: string,
  sample?: BackplaneSample,
): { label: string; linkTo?: string } {
  const raw = fromMailboxId.trim();
  if (!raw) return { label: '未知发送方' };
  const lower = raw.toLowerCase();
  if (lower === 'user' || lower === 'human') return { label: '用户' };
  if (lower === 'system' || lower === 'hub' || lower === 'orbit-hub' || lower === 'bus') return { label: '系统' };
  if (raw.startsWith('task:')) {
    const id = raw.slice('task:'.length);
    const resolved = targetName(boot, raw, sample);
    const hasTitle = Boolean(resolved && resolved !== id && resolved !== raw);
    const label = hasTitle ? resolved : (id.startsWith('tsk_') ? `会话 ${id.slice(0, 12)}` : `会话 ${id}`);
    return { label, linkTo: taskPath(boot, id) };
  }
  if (raw.startsWith('spawn:')) {
    return { label: targetName(boot, raw, sample) };
  }
  if (raw.startsWith('schedule:')) return { label: '定时调度' };
  if (raw.startsWith('webhook:')) return { label: `Webhook · ${raw.slice('webhook:'.length)}` };
  if (raw.startsWith('rss:')) return { label: `订阅源 · ${raw.slice('rss:'.length)}` };
  if (raw.startsWith('github:')) return { label: `GitHub · ${raw.slice('github:'.length)}` };
  return { label: raw };
}

function MessagePeek({ mailbox, sample }: { mailbox: BusMailboxView; sample: BackplaneSample }) {
  const { boot } = usePipeline();
  const { unread, rows, open, busy, more, error, load, toggle } = useMessagePeek(mailbox.mailboxId);
  return <>
    <button className="btn" type="button" aria-expanded={open} disabled={busy} onClick={toggle}>{open ? '收起消息' : `查看未读直达 · ${mailbox.unreadDirect}`}</button>
    {open && <section aria-label="只读消息" className="pipe-peek">
      <h3>未读总量 {unread ?? mailbox.unreadDirect} · 只读</h3>
      {rows.map((m) => {
        const sender = formatMessageSender(boot, m.fromMailboxId, sample);
        const mark = messageStateMark(m.state);
        return (
          <article key={m.msgId}>
            <div className="pipe-inline pipe-sub">
              <CopyValue label="复制消息 ID" value={m.msgId} />
              {sender.linkTo ? (
                <a className="pipe-link" href={sender.linkTo} title={m.fromMailboxId}>
                  {sender.label}
                </a>
              ) : (
                <span title={m.fromMailboxId}>{sender.label}</span>
              )}
              {m.noWake && <span>静默</span>}
              <Timestamp ms={m.createdAt} />
              <StatusMark mark={mark} />
            </div>
            {m.replyToMsgId && <p className="pipe-note">回复 {m.replyToMsgId}</p>}
            <p className="pipe-prose">{m.body}</p>
          </article>
        );
      })}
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
  const { boot } = usePipeline();
  const readOnly = useWorkReadOnly();
  const resolveAlert = useResolveBusAlert();
  const [resolvingKeys, setResolvingKeys] = useState<ReadonlySet<string>>(() => new Set());

  const handleResolveAlert = async (alertKey: string) => {
    if (readOnly || resolvingKeys.has(alertKey)) return;
    setResolvingKeys((prev) => new Set(prev).add(alertKey));
    try {
      await resolveAlert.mutateAsync({ alertKey });
      toast('已消除告警');
    } catch (err) {
      toast(errMsg(err), 'err');
    } finally {
      setResolvingKeys((prev) => {
        const next = new Set(prev);
        next.delete(alertKey);
        return next;
      });
    }
  };

  const mailboxes = sample.mailboxes.filter((m) => matches(filter, m.mailboxId, m.title, m.wakePolicy, m.presence));
  const alerts = sample.recentAlerts.filter((a) => matches(filter, a.taskId, a.reason, a.title, a.summary,
    a.ticketId, a.traceId, targetName(boot, 'task:' + a.taskId, sample)));
  return (
    <Section title="信箱与事件">
      <h3>活跃信箱</h3>
      <Unavailable sample={sample} part="mailboxes" />
      <Unavailable sample={sample} part="subscriptions" />
      {sample.mailboxes.map((m) => <div key={m.mailboxId}
        hidden={!mailboxes.includes(m)}>
        <Disclosure label={m.title} title={m.title} sub={`${m.mailboxId} · ${m.presence} · ${m.wakePolicy}`}
          value={<><span>未读直达 {m.unreadDirect}</span>
            <span>订阅 {m.activeSubscriptions ?? '未知'} · 积压 {m.cursorLag ?? '未知'}</span></>}>
          <div className="pipe-inline">
            <CopyValue value={m.mailboxId} label="复制信箱 ID" />
            <MessagePeek mailbox={m} sample={sample} />
          </div>
          {sample.subscriptions.filter((s) => s.mailboxId === m.mailboxId).map((s) => <div className="pipe-inline" key={s.topicId}>
            <span className="mono">{s.topicId}</span>
            <span className="pipe-sub">{s.wakeMode} {s.wakeFilter} · 游标 {s.cursorSeq} · 积压 {s.cursorLag}</span>
          </div>)}
        </Disclosure>
      </div>)}
      {!mailboxes.length && !sample.unavailable.includes('mailboxes') && <p className="pipe-note">暂无匹配的信箱</p>}
      <Feed sample={sample} filter={filter} />
      <h3>投递异常与阻断</h3>
      {alerts.map((alert) => {
        const resolving = resolvingKeys.has(alert.alertKey);
        return (
          <article className="pipe-alert" key={alert.alertKey}>
            <div className="pipe-inline">
              <Timestamp ms={alert.createdAt} />
              <span>{alert.title} · {alert.open ? '未解除' : '已解除'}</span>
              <TaskLink id={alert.taskId} sample={sample} />
              <a className="pipe-link" href={taskPath(boot, alert.taskId)}>查看会话 →</a>
              {alert.open && (
                <button
                  type="button"
                  className="btn ghost sm"
                  disabled={readOnly || resolving}
                  title={`消除告警 · ${alert.title}`}
                  onClick={() => void handleResolveAlert(alert.alertKey)}
                >
                  {resolving ? '消除中…' : '消除'}
                </button>
              )}
            </div>
            <p className="pipe-sub">{alert.summary}</p>
            <div className="pipe-inline mono">
              <span>{alert.reason}</span>
              {alert.ticketId && <CopyValue label="复制票据 ID" value={alert.ticketId} />}
              {alert.autoHopCount != null && <span>跳数 {alert.autoHopCount}</span>}
              {alert.traceId && <CopyValue label="复制 trace ID" value={alert.traceId} />}
            </div>
          </article>
        );
      })}
      {!alerts.length && <p className="pipe-note">暂无匹配的告警</p>}
    </Section>
  );
}
