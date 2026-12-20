import { useQueryClient } from '@tanstack/react-query';
import { busScope, type BackplaneSample } from '../../hooks/queries';
import type { BootstrapResponse, BusWakeTicketView } from '../../generated/protocol';
import { paths } from '../../lib/router';
import { Timestamp, usePipeline } from './shared';

export type ProjectionProps = { sample: BackplaneSample; filter: string };

export function Unavailable({ sample, part }: { sample: BackplaneSample; part: string }) {
  const { boot, offline } = usePipeline();
  const qc = useQueryClient();
  if (!sample.unavailable.includes(part)) return null;
  const time = sample.retainedAt?.[part];
  return <p className="pipe-note" role="status">
    {part === 'subscriptions' && '订阅 · '}{part === 'rss' && 'RSS · '}
    {sample.busStatus.enabled ? '暂不可达' : '未启用'}
    {time != null && <> · 上次更新 <Timestamp ms={time} /></>}
    {time == null && !offline && sample.busStatus.enabled && <button type="button" className="btn"
      onClick={() => void qc.invalidateQueries({ queryKey: [...busScope(boot), 'backplane'] })}>刷新采样</button>}
  </p>;
}

export function TaskLink({ id, sample }: { id: string; sample: BackplaneSample }) {
  const { boot } = usePipeline();
  const title = sample.mailboxes.find((m) => m.mailboxId === 'task:' + id)?.title
    ?? boot.activeTasks.find((t) => t.taskId === id)?.title;
  return <a className="pipe-link" title={id} href={taskPath(boot, id)}>{title || id}</a>;
}

export function TargetLink({ mailbox, title }: { mailbox: string; title?: string }) {
  const { boot } = usePipeline();
  const [kind, id] = mailbox.split(':', 2);
  if (!title || !id || (kind !== 'task' && kind !== 'spawn')) return <span className="mono">{mailbox}</span>;
  return <a className="pipe-link ell" href={kind === 'task' ? taskPath(boot, id) : paths.project(id)}
    title={mailbox}>{title}</a>;
}

export function taskPath(boot: BootstrapResponse, id: string) {
  return boot.hebi8MainTaskId === id ? paths.hebi8() : paths.session(id);
}

export function targetName(boot: BootstrapResponse, mailbox: string, sample?: BackplaneSample): string {
  const id = mailbox.slice(mailbox.indexOf(':') + 1);
  if (mailbox.startsWith('spawn:')) {
    return '新建线程 · ' + (boot.projects.find((p) => p.projectId === id)?.displayName ?? id);
  }
  if (!mailbox.startsWith('task:')) return mailbox;
  if (boot.hebi8MainTaskId === id) return 'Hebi8';
  const fromSample = sample?.mailboxes.find((m) => m.mailboxId === mailbox)?.title;
  return (fromSample && fromSample !== mailbox ? fromSample : boot.activeTasks.find((t) => t.taskId === id)?.title) || id;
}

const wakeReasons: Record<string, string> = {
  direct_message: '会话消息', timer: '定时触发', feed_alert: '订阅更新', turn_end_unread: '回合结束时有未读消息',
};

export function wakeReason(ticket: BusWakeTicketView) {
  return ticket.feedTitles?.[0] || wakeReasons[ticket.reason] || ticket.reason;
}

export const gateStates: Record<string, string> = { armed: '等待条件', triggered: '已触发', cancelled: '已取消' };
