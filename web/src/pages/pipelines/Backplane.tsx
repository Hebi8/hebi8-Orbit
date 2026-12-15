import { useEffect, useState } from 'react';
import { ChevronRight } from 'lucide-react';
import type { BusWakeTicketView } from '../../generated/protocol';
import { usePageVisible } from '../../hooks/queries';
import { paths } from '../../lib/router';
import { CopyValue, Section, Timestamp, matches, usePipeline } from './shared';
import { TargetLink, Unavailable, type ProjectionProps } from './projection';
import { Relations } from './Relations';
import { Mailboxes } from './Mailboxes';

function Pulse({ sample, filter }: ProjectionProps) {
  const { boot } = usePipeline();
  const { busStatus: status, counts, runnerSpools } = sample;
  return <Section title="总线脉搏条" actions={<span className="pipe-note">采样 <Timestamp ms={sample.sampledAt} /></span>}>
    <div className="pipe-pulse">
      <strong className="mono">h8o-busd</strong>
      <span>{status.enabled ? '已启用' : '未启用'}</span>
      <span>{status.healthy ? '健康' : status.enabled ? '暂不可达' : '—'}</span>
      <span>{status.managed ? '托管' : '外接'}</span>
      <span className="mono">{status.mode ?? '—'}</span>
      <span className="mono">PID {status.pid ?? '—'}</span>
      {status.instanceId && <CopyValue label="复制实例 ID" value={status.instanceId} />}
      <span>{status.fenced == null ? '围栏未知' : status.fenced ? '围栏只读' : '无围栏'}</span>
      {status.error && <span>{status.error}</span>}
    </div>
    <div className="pipe-counts">
      {(['pending', 'leased', 'failed', 'armed'] as const).map((id) =>
        <button type="button" className="mono" key={id}
          onClick={() => document.getElementById('pipe-' + id)?.scrollIntoView({ block: 'start' })}>
          {id} <strong>{counts[id] ?? (status.enabled ? '未知' : '未启用')}</strong>
        </button>)}
    </div>
    <Unavailable sample={sample} part="rss" />
    <h3>Runner 同步</h3>
    {runnerSpools.map((row) => {
      const m = boot.machines.find((machine) => machine.machineId === row.machineId);
      const name = m?.displayAlias || m?.displayName || row.machineId;
      return matches(filter, name, row.machineId) && (
        <a key={row.machineId} className="pipe-spool" href={paths.settings(row.machineId)}>
          <span className="ell">{name}</span>
          <span>Outbox <span className="mono">{row.outboxPending ?? '未上报'}</span></span>
          <span>总线待补传 <span className="mono">{status.enabled ? row.busSpoolPending ?? '未上报' : '未启用'}</span></span>
          <span>{!row.connected && <>离线 · <Timestamp ms={row.sampledAt} empty="未采样" /></>}</span>
          {row.uncertainApprovalCount > 0 && <span className="pipe-uncertain">审批结果未知，需核对 · {row.uncertainApprovalCount}</span>}
        </a>
      );
    })}
    {runnerSpools.length === 0 && <p className="pipe-note">暂无 Runner</p>}
  </Section>;
}

export function countdown(ms: number) {
  const seconds = Math.max(0, Math.ceil(ms / 1000));
  const pad = (n: number) => String(n).padStart(2, '0');
  return (seconds >= 3600 ? `${Math.floor(seconds / 3600)}:` : '') + `${pad(Math.floor(seconds / 60) % 60)}:${pad(seconds % 60)}`;
}

function Ticket({ ticket, now }: { ticket: BusWakeTicketView; now: number }) {
  const [open, setOpen] = useState(false);
  const title = ticket.mailboxId.startsWith('spawn:') ? ticket.projectTitle : ticket.taskTitle;
  const due = ticket.state === 'pending' ? ticket.availableAtMs : ticket.state === 'leased' ? ticket.leaseUntilMs : undefined;
  return <div className="pipe-item">
    <div className="pipe-ticket">
      <button type="button" aria-label={`票据 ${ticket.ticketId}`} aria-expanded={open}
        className="pipe-expand" onClick={() => setOpen(!open)}><ChevronRight size={13} className="pipe-caret" /></button>
      <div className="pipe-summary">
        <TargetLink mailbox={ticket.mailboxId} title={title} />
        {title && <span className="pipe-sub mono ell">{ticket.mailboxId}</span>}
      </div>
      <span className="mono pipe-reason">{ticket.reason}</span>
      <span className="mono">{ticket.priority}</span>
      <span className="mono">{ticket.state}</span>
      <span className="mono">尝试 {ticket.attempts}</span>
      <span className="mono pipe-timer" title={due ? new Date(due).toLocaleString('zh-CN') : undefined}>
        {due != null ? countdown(due - now) : ticket.state === 'failed' ? '隔离死信' : '—'}
      </span>
    </div>
    {open && <div className="pipe-detail">
      <CopyValue label="复制票据 ID" value={ticket.ticketId} />
      <span className="mono">{ticket.mailboxId} · {ticket.reason} · {ticket.priority} · {ticket.state} · 尝试 {ticket.attempts}</span>
      <div>可认领时间 <Timestamp ms={ticket.availableAtMs} /> · 租约到期 <Timestamp ms={ticket.leaseUntilMs} /></div>
      {ticket.lastError && <p>上次错误 · {ticket.lastError}</p>}
    </div>}
  </div>;
}

type TicketProps = ProjectionProps & {
  receivedAt: number; settled: boolean; hasSettledSample: boolean; setSettled: (value: boolean) => void;
};

function Tickets({ sample, receivedAt, filter, settled, hasSettledSample, setSettled }: TicketProps) {
  const { view } = usePipeline();
  const visible = usePageVisible();
  const [local, setLocal] = useState(Date.now);
  useEffect(() => {
    if (!visible || view !== 'backplane') return;
    setLocal(Date.now());
    const timer = window.setInterval(() => setLocal(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, [visible, view]);
  const now = sample.sampledAt + Math.max(0, local - receivedAt);
  return (
    <Section title="在途唤醒票据" actions={<button type="button" className="btn" aria-pressed={settled}
      onClick={() => setSettled(!settled)}>近期已结算</button>}>
      <Unavailable sample={sample} part="wakeTickets" />
      {(['pending', 'leased', 'failed', 'settled'] as const).map((state) => {
        if (state === 'settled' && (!settled || !hasSettledSample)) return null;
        const rows = sample.wakeTickets.filter((t) => state === 'settled' ? ['acked', 'skipped'].includes(t.state) : t.state === state);
        const total = state === 'settled' ? undefined : sample.counts[state];
        const unavailable = sample.unavailable.includes('wakeTickets');
        const count = total != null && total > rows.length ? `${rows.length}/${total}`
          : unavailable ? '—' : state === 'settled' ? `最近 ${rows.length}` : total;
        return (
          <div key={state} id={`pipe-${state}`}>
            <h3 className="mono">{state === 'settled' ? 'acked / skipped' : state} · {count}</h3>
            {rows.map((t) => <div key={t.ticketId}
              hidden={!matches(filter, t.taskTitle, t.projectTitle, t.mailboxId, t.ticketId, t.state, t.reason, t.priority)}>
              <Ticket ticket={t} now={now} />
            </div>)}
          </div>
        );
      })}
    </Section>
  );
}

export function Backplane(props: TicketProps & { jump: string; onJumped: () => void }) {
  return <>
    <Pulse {...props} />
    <Tickets {...props} />
    <Relations {...props} />
    <Mailboxes {...props} />
  </>;
}
