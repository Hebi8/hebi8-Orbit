import { useQueryClient } from '@tanstack/react-query';
import { busScope, type BackplaneSample } from '../../hooks/queries';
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
  return <a className="pipe-link" title={id} href={paths.session(id)}>{title || id}</a>;
}

export function TargetLink({ mailbox, title }: { mailbox: string; title?: string }) {
  const [kind, id] = mailbox.split(':', 2);
  if (!title || !id || (kind !== 'task' && kind !== 'spawn')) return <span className="mono">{mailbox}</span>;
  return <a className="pipe-link ell" href={kind === 'task' ? paths.session(id) : paths.project(id)}
    title={mailbox}>{title}</a>;
}
