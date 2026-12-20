import { useEffect, useRef, useState } from 'react';
import { ChevronRight } from 'lucide-react';
import type { BusWakeTicketView } from '../../generated/protocol';
import { usePageVisible } from '../../hooks/queries';
import { attemptStateLabel } from '../../lib/format';
import { CopyValue, Section, Timestamp, matches, usePipeline } from './shared';
import { TargetLink, Unavailable, taskPath, targetName, wakeReason, type ProjectionProps } from './projection';
import { Relations } from './Relations';

export function countdown(ms: number) {
  const seconds = Math.max(0, Math.ceil(ms / 1000));
  const pad = (n: number) => String(n).padStart(2, '0');
  return (seconds >= 3600 ? `${Math.floor(seconds / 3600)}:` : '') + `${pad(Math.floor(seconds / 60) % 60)}:${pad(seconds % 60)}`;
}

const stateLabels: Record<string, string> = {
  pending: '等待投递', leased: '投递中', failed: '投递失败', acked: '已投递', skipped: '已跳过',
};

type Props = ProjectionProps & {
  receivedAt: number;
  settled: boolean;
  hasSettledSample: boolean;
  setSettled: (value: boolean) => void;
  jump: string;
  onJumped: () => void;
};

function resultLabel(ticket: BusWakeTicketView) {
  // A fan-out may fail part way through. Its successful runs are still listed in the details.
  if (ticket.state !== 'acked') return stateLabels[ticket.state] ?? ticket.state;
  const runs = ticket.runs ?? [];
  if (runs.length === 1) {
    const state = runs[0].state;
    return state === 'succeeded' ? '执行完成' : state === 'failed' ? '执行失败' :
      state === 'running' ? '执行中' : attemptStateLabel(state);
  }
  if (!runs.length) return stateLabels.acked;
  const failed = runs.filter((run) => run.state === 'failed').length;
  return failed ? `失败 ${failed}/${runs.length}` : `完成 ${runs.filter((run) => run.state === 'succeeded').length}/${runs.length}`;
}

function Ticket({ ticket, now, reveal, onJumped }: {
  ticket: BusWakeTicketView; now: number; reveal: boolean; onJumped: () => void;
}) {
  const { boot } = usePipeline();
  const [open, setOpen] = useState(false);
  const trigger = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (!reveal) return;
    setOpen(true);
    trigger.current?.scrollIntoView({ block: 'nearest' });
    trigger.current?.focus({ preventScroll: true });
    onJumped();
  }, [reveal, onJumped]);
  const spawn = ticket.mailboxId.startsWith('spawn:');
  const title = spawn ? ticket.projectTitle : ticket.taskTitle;
  const due = ticket.state === 'pending' ? ticket.availableAtMs : ticket.state === 'leased' ? ticket.leaseUntilMs : undefined;
  return <div className="pipe-item">
    <div className="pipe-ticket">
      <button ref={trigger} type="button" aria-label={`票据 ${ticket.ticketId}`} aria-expanded={open}
        className="pipe-expand" onClick={() => setOpen(!open)}><ChevronRight size={13} className="pipe-caret" /></button>
      <div className="pipe-summary">
        <span className="pipe-sub ell">{wakeReason(ticket)}{spawn && ' · 新建线程'}</span>
        <TargetLink mailbox={ticket.mailboxId} title={title} />
      </div>
      <span>{resultLabel(ticket)}</span>
      <span className="mono pipe-timer" title={due ? new Date(due).toLocaleString('zh-CN') : undefined}>
        {due == null ? <Timestamp ms={ticket.updatedAt} /> : due > now
          ? <>{ticket.state === 'pending' ? '剩余' : '租约'} {countdown(due - now)}</>
          : ticket.state === 'pending' ? '等待认领' : '租约已到期'}
      </span>
    </div>
    {open && <div className="pipe-detail">
      {ticket.lastError && <p>上次错误 · {ticket.lastError}</p>}
      {ticket.feedTitles && ticket.feedTitles.length > 1 && <p>入站事件 · {ticket.feedTitles.join('、')}</p>}
      {ticket.runs?.map((run) => <a className="pipe-link" key={run.attemptId} href={taskPath(boot, run.taskId)}>
        {run.title || run.taskId} · {attemptStateLabel(run.state)} →</a>)}
      {!ticket.runs?.length && ticket.state === 'acked' && <p>已完成投递，暂无可关联的执行回合。</p>}
      <span className="pipe-sub">{ticket.priority === 'urgent' ? '紧急' : '普通'} · 已尝试 {ticket.attempts} 次 · {stateLabels[ticket.state]}</span>
      <div>可认领时间 <Timestamp ms={ticket.availableAtMs} /> · 租约到期 <Timestamp ms={ticket.leaseUntilMs} /></div>
      <div className="mono pipe-sub">{ticket.mailboxId} · {ticket.reason} · {ticket.state}</div>
      <CopyValue label="复制票据 ID" value={ticket.ticketId} />
    </div>}
  </div>;
}

function Tickets({ sample, receivedAt, filter, settled, hasSettledSample, setSettled, jump, onJumped }: Props) {
  const { view, boot } = usePipeline();
  const visible = usePageVisible();
  const [local, setLocal] = useState(Date.now);
  const [showAll, setShowAll] = useState(false);
  useEffect(() => {
    if (!visible || view !== 'runs') return;
    setLocal(Date.now());
    const timer = window.setInterval(() => setLocal(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, [visible, view]);
  const now = sample.sampledAt + Math.max(0, local - receivedAt);
  const available = !sample.unavailable.includes('wakeTickets');
  const rows = sample.wakeTickets.filter((t) => matches(filter, t.taskTitle, t.projectTitle, t.mailboxId, t.ticketId,
    t.state, t.reason, t.priority, t.lastError, wakeReason(t), resultLabel(t), stateLabels[t.state],
    targetName(boot, t.mailboxId, sample), ...(t.feedTitles ?? []), ...(t.runs ?? []).flatMap((run) =>
      [run.title, run.attemptId, run.taskId, run.state, attemptStateLabel(run.state)])));
  return (
    <Section title="唤醒与投递" actions={<button type="button" className="btn" aria-pressed={settled}
      onClick={() => setSettled(!settled)}>投递历史</button>}>
      <Unavailable sample={sample} part="wakeTickets" />
      {(['pending', 'leased', 'failed', 'settled'] as const).map((state) => {
        if (state === 'settled' && (!settled || !hasSettledSample)) return null;
        const group = rows.filter((t) => state === 'settled' ? ['acked', 'skipped'].includes(t.state) : t.state === state);
        if (!group.length) return null;
        const total = state === 'settled' ? undefined : sample.counts[state];
        const shown = state === 'settled' && !showAll && !filter ? group.slice(0, 5) : group;
        const count = total != null && total > group.length ? `${group.length}/${total}` : group.length;
        return (
          <div key={state} id={`pipe-${state}`}>
            <h3>{state === 'settled' ? '已投递或跳过' : stateLabels[state]} · {count}</h3>
            {shown.map((t) => <Ticket key={t.ticketId} ticket={t} now={now}
              reveal={view === 'runs' && jump === 'ticket-' + t.ticketId} onJumped={onJumped} />)}
            {state === 'settled' && group.length > 5 && !filter && <button className="btn ghost" type="button"
              onClick={() => setShowAll(!showAll)}>{showAll ? '收起' : `查看全部 ${group.length} 条`}</button>}
          </div>
        );
      })}
      {!rows.length && available && <p className="pipe-note">{filter ? '没有匹配的投递记录' : '当前没有投递记录'}</p>}
    </Section>
  );
}

export function Runs(props: Props) {
  return <>
    <Tickets {...props} />
    <Relations {...props} />
  </>;
}
