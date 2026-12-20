import type { UseQueryResult } from '@tanstack/react-query';
import type { RSSSource } from '../../lib/bus';
import { paths } from '../../lib/router';
import { Section, QueryNote, Timestamp, matches, usePipeline } from './shared';
import { Unavailable, targetName, taskPath, wakeReason, type ProjectionProps } from './projection';

type Props = ProjectionProps & {
  rss: UseQueryResult<{ sources: RSSSource[] }>;
  openFeed: (id: string) => void;
  openRun: (id: string) => void;
};

export function Attention({ sample, filter, rss, openFeed, openRun }: Props) {
  const { boot } = usePipeline();
  const failed = sample.wakeTickets.filter((t) => t.state === 'failed');
  const ticketIds = new Set(failed.map((t) => t.ticketId));
  const open = sample.recentAlerts.filter((a) => a.open && !(a.ticketId && ticketIds.has(a.ticketId)));
  const feeds = sample.counts.rssFailing === 0 ? [] :
    (rss.data?.sources ?? []).filter((s) => s.enabled && s.consecutive_failures >= 3);
  const title = (id: string) => targetName(boot, id, sample);
  const tickets = failed.filter((t) => matches(filter, title(t.mailboxId), t.mailboxId, t.ticketId, t.lastError,
    t.taskTitle, t.projectTitle, t.reason, wakeReason(t), '投递失败'));
  const alerts = open.filter((a) => matches(filter, a.title, a.summary, a.reason, a.taskId,
    a.ticketId, a.traceId, title('task:' + a.taskId), '自动回传'));
  const sources = feeds.filter((s) => matches(filter, s.source_id, s.title, s.feed_url, s.last_error, 'RSS 抓取失败'));
  const incomplete = sample.unavailable.includes('wakeTickets') || sample.unavailable.includes('rss') ||
    (sample.counts.rssFailing ?? 0) > feeds.length || (sample.counts.failed ?? 0) > failed.length;
  const empty = !tickets.length && !alerts.length && !sources.length;
  return <>
    <Unavailable sample={sample} part="wakeTickets" />
    <Unavailable sample={sample} part="rss" />
    {!!sample.counts.rssFailing && <QueryNote query={rss} label="异常来源" />}
    {!!tickets.length && <Section title="未能送达">
      {tickets.map((t) => <article key={t.ticketId} className="pipe-issue">
        <div>
          <div className="pipe-issue-title">{wakeReason(t)} → {t.taskTitle || title(t.mailboxId)}</div>
          <div className="pipe-sub">{t.lastError || '重试次数已用尽'} · 已尝试 {t.attempts} 次</div>
        </div>
        <Timestamp ms={t.updatedAt} />
        <button type="button" className="btn" onClick={() => openRun(t.ticketId)}>查看记录</button>
      </article>)}
    </Section>}
    {(sample.counts.failed ?? 0) > failed.length &&
      <p className="pipe-note">共 {sample.counts.failed} 条投递失败，当前仅列出最近 {failed.length} 条。</p>}
    {!!sources.length && <Section title="来源抓取失败">
      {sources.map((source) => <article className="pipe-issue" key={source.source_id}>
        <div>
          <div className="pipe-issue-title">{source.title || source.feed_url}</div>
          <div className="pipe-sub">连续失败 {source.consecutive_failures} 次{source.last_error && ' · ' + source.last_error}</div>
        </div>
        <Timestamp ms={source.last_polled_at} />
        <button type="button" className="btn" onClick={() => openFeed(source.source_id)}>检查来源</button>
      </article>)}
    </Section>}
    {(sample.counts.rssFailing ?? 0) > feeds.length &&
      <p className="pipe-note">共 {sample.counts.rssFailing} 个来源抓取失败，当前已加载 {feeds.length} 个。</p>}
    {!!alerts.length && <Section title="需要核对的会话">
      {alerts.map((a) => <article className="pipe-issue" key={a.alertKey}>
        <div>
          <div className="pipe-issue-title">{title('task:' + a.taskId)} · {a.title}</div>
          <div className="pipe-sub">{a.summary || '请检查会话的自动回传条件。'}</div>
        </div>
        <Timestamp ms={a.createdAt} />
        <a className="btn" href={taskPath(boot, a.taskId)}>查看会话</a>
      </article>)}
    </Section>}
    {empty && <p className="pipe-empty">{filter.trim() ? '没有匹配的待处理事项' :
      incomplete ? '当前数据不完整，暂时无法确认全部待处理事项。' : '暂无需要处理的事项'}</p>}
    {!filter.trim() && <div className="pipe-next">
      <a href={paths.pipelines('listeners')}>管理自动化 →</a>
      <a href={paths.pipelines('runs')}>查看运行记录 →</a>
    </div>}
  </>;
}
