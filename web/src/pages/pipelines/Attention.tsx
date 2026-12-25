import type { UseQueryResult } from '@tanstack/react-query';
import { formatScheduleRuleSummary, type GitHubSource, type RSSSource } from '../../lib/bus';
import { paths } from '../../lib/router';
import { Section, QueryNote, Timestamp, matches, usePipeline } from './shared';
import { TargetLink, Unavailable, targetName, taskPath, wakeReason, type ProjectionProps } from './projection';

type Props = ProjectionProps & {
  rss: UseQueryResult<{ sources: RSSSource[] }>;
  github?: UseQueryResult<{ sources: GitHubSource[] }>;
  openFeed: (id: string) => void;
  openGitHub?: (id: string) => void;
  openRun: (id: string) => void;
};

const ticketStateLabel: Record<string, string> = {
  pending: '等待认领',
  leased: '处理中',
  acked: '已投递',
  skipped: '已跳过',
  failed: '失败',
};

export function Attention({ sample, filter, rss, github, openFeed, openGitHub, openRun }: Props) {
  const { boot } = usePipeline();
  const failed = sample.wakeTickets.filter((t) => t.state === 'failed');
  const ticketIds = new Set(failed.map((t) => t.ticketId));
  const open = sample.recentAlerts.filter((a) => a.open && !(a.ticketId && ticketIds.has(a.ticketId)));
  const feeds = sample.counts.rssFailing === 0 ? [] :
    (rss.data?.sources ?? []).filter((s) => s.enabled && s.consecutive_failures >= 3);
  const ghFeeds = !sample.counts.githubFailing ? [] :
    (github?.data?.sources ?? []).filter((s) => s.enabled && s.consecutive_failures >= 3);
  const title = (id: string) => targetName(boot, id, sample);
  const tickets = failed.filter((t) => matches(filter, title(t.mailboxId), t.mailboxId, t.ticketId, t.lastError,
    t.taskTitle, t.projectTitle, t.reason, wakeReason(t), '投递失败'));
  const alerts = open.filter((a) => matches(filter, a.title, a.summary, a.reason, a.taskId,
    a.ticketId, a.traceId, title('task:' + a.taskId), '自动回传'));
  const sources = feeds.filter((s) => matches(filter, s.source_id, s.title, s.feed_url, s.last_error, 'RSS 抓取失败'));
  const ghSources = ghFeeds.filter((s) => matches(filter, s.source_id, s.repo, s.last_error, 'GitHub 抓取失败'));
  const incomplete = sample.unavailable.includes('wakeTickets') || sample.unavailable.includes('rss') ||
    (sample.counts.rssFailing ?? 0) > feeds.length || (sample.counts.githubFailing ?? 0) > ghFeeds.length ||
    (sample.counts.failed ?? 0) > failed.length;
  const noIssues = !tickets.length && !alerts.length && !sources.length && !ghSources.length;

  const standbySchedules = (sample.schedules ?? []).filter((sc) => sc.state === 'active' &&
    matches(filter, sc.title, sc.body, sc.scheduleId, sc.targetId, sc.taskTitle, sc.projectTitle,
      formatScheduleRuleSummary(sc), title(sc.targetId), '定时'));
  const standbySubs = (sample.subscriptions ?? []).filter((sub) => sub.wakeMode !== 'never' &&
    matches(filter, sub.topicId, sub.mailboxId, sub.wakeFilter, title(sub.mailboxId), '订阅'));
  const standbyGates = (sample.wakeGates ?? []).filter((g) => g.state === 'armed' &&
    matches(filter, g.title, g.gateId, g.targetMailbox, title(g.targetMailbox), ...g.requiredFacts, '门闩'));
  const hasStandby = standbySchedules.length > 0 || standbySubs.length > 0 || standbyGates.length > 0;

  const recentTickets = sample.wakeTickets
    .filter((t) => t.state !== 'failed' &&
      matches(filter, title(t.mailboxId), t.mailboxId, t.ticketId, t.taskTitle, t.projectTitle, t.reason, wakeReason(t)))
    .slice(0, 5);
  const recentFeeds = (sample.recentFeedItems ?? [])
    .filter((it) => matches(filter, it.topicId, it.title, it.severity))
    .slice(0, 5);
  const hasRecent = recentTickets.length > 0 || recentFeeds.length > 0;

  return <>
    <Unavailable sample={sample} part="wakeTickets" />
    <Unavailable sample={sample} part="rss" />
    {!!sample.counts.rssFailing && <QueryNote query={rss} label="异常来源" />}
    {!!sample.counts.githubFailing && github && <QueryNote query={github} label="GitHub 异常来源" />}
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
    {(!!sources.length || !!ghSources.length) && <Section title="来源抓取失败">
      {sources.map((source) => <article className="pipe-issue" key={`rss:${source.source_id}`}>
        <div>
          <div className="pipe-issue-title">{source.title || source.feed_url}</div>
          <div className="pipe-sub">连续失败 {source.consecutive_failures} 次{source.last_error && ' · ' + source.last_error}</div>
        </div>
        <Timestamp ms={source.last_polled_at} />
        <button type="button" className="btn" onClick={() => openFeed(source.source_id)}>检查来源</button>
      </article>)}
      {ghSources.map((source) => <article className="pipe-issue" key={`gh:${source.source_id}`}>
        <div>
          <div className="pipe-issue-title">GitHub · {source.repo}</div>
          <div className="pipe-sub">连续失败 {source.consecutive_failures} 次{source.last_error && ' · ' + source.last_error}</div>
        </div>
        <Timestamp ms={source.last_polled_at} />
        <button type="button" className="btn" onClick={() => openGitHub?.(source.source_id)}>检查来源</button>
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
    {noIssues && (!filter.trim() || (!hasStandby && !hasRecent)) && <p className="pipe-empty">{filter.trim() ? '没有匹配的待处理事项' :
      incomplete ? '当前数据不完整，暂时无法确认全部待处理事项。' : '暂无需要处理的事项'}</p>}

    {hasStandby && <Section title="待命中的定时与唤醒" actions={<a className="pipe-link" href={paths.pipelines('listeners')}>管理全部 →</a>}>
      {standbySchedules.map((sc) => {
        const name = sc.title || sc.body?.split('\n')[0] || sc.scheduleId;
        const targetLabel = sc.targetKind === 'topic' ? '主题 ' + sc.targetId : sc.taskTitle || title(sc.targetId);
        return <article key={`sc:${sc.scheduleId}`} className="pipe-standby-row">
          <div className="pipe-standby-main">
            <div className="pipe-standby-title">
              <span className="pipe-type">定时</span>
              <span>{name}</span>
            </div>
            <div className="pipe-sub">
              {formatScheduleRuleSummary(sc)} → {sc.targetKind === 'direct'
                ? <TargetLink mailbox={sc.targetId} title={targetLabel} />
                : <span className="mono">{sc.targetId}</span>}
            </div>
          </div>
          <span className="pipe-value mono">{sc.nextRunAt ? <>下次 <Timestamp ms={sc.nextRunAt} /></> : '待命'}</span>
          <a className="btn ghost" href={paths.pipelines('listeners')}>管理</a>
        </article>;
      })}
      {standbySubs.map((sub) => <article key={`sub:${sub.mailboxId}:${sub.topicId}`} className="pipe-standby-row">
        <div className="pipe-standby-main">
          <div className="pipe-standby-title">
            <span className="pipe-type">订阅</span>
            <span className="mono">{sub.topicId}</span>
          </div>
          <div className="pipe-sub">
            {sub.wakeMode === 'always' ? '每条都唤醒' : `匹配 ${sub.wakeFilter || '*'}`} → <TargetLink mailbox={sub.mailboxId} title={title(sub.mailboxId)} />
          </div>
        </div>
        <span className="pipe-value mono">{sub.cursorLag > 0 ? `未读 ${sub.cursorLag}` : '已同步'}</span>
        <a className="btn ghost" href={paths.pipelines('listeners')}>管理</a>
      </article>)}
      {standbyGates.map((g) => {
        const done = Object.keys(g.satisfiedFacts ?? {}).length;
        const total = g.requiredFacts?.length ?? 0;
        return <article key={`gate:${g.gateId}`} className="pipe-standby-row">
          <div className="pipe-standby-main">
            <div className="pipe-standby-title">
              <span className="pipe-type">门闩</span>
              <span>{g.title || g.gateId}</span>
            </div>
            <div className="pipe-sub">
              条件 {done}/{total} → <TargetLink mailbox={g.targetMailbox} title={title(g.targetMailbox)} />
            </div>
          </div>
          <span className="pipe-value mono">等待条件</span>
          <a className="btn ghost" href={paths.pipelines('listeners')}>管理</a>
        </article>;
      })}
    </Section>}

    {hasRecent && <Section title="最近唤醒与动态" actions={<a className="pipe-link" href={paths.pipelines('runs')}>查看全部 →</a>}>
      {recentTickets.map((t) => <article key={`rt:${t.ticketId}`} className="pipe-standby-row">
        <div className="pipe-standby-main">
          <div className="pipe-standby-title">
            <span className="pipe-type">{ticketStateLabel[t.state] || t.state}</span>
            <span>{wakeReason(t)} → <TargetLink mailbox={t.mailboxId} title={t.taskTitle || title(t.mailboxId)} /></span>
          </div>
        </div>
        <Timestamp ms={t.updatedAt} />
        <button type="button" className="btn ghost" onClick={() => openRun(t.ticketId)}>详情</button>
      </article>)}
      {recentFeeds.map((it) => <article key={`rf:${it.itemSeq}`} className="pipe-standby-row">
        <div className="pipe-standby-main">
          <div className="pipe-standby-title">
            <span className="pipe-type">入站</span>
            <span>{it.title}</span>
          </div>
          <div className="pipe-sub mono">{it.topicId}</div>
        </div>
        <Timestamp ms={it.publishedAt} />
      </article>)}
    </Section>}

    {!filter.trim() && <div className="pipe-next">
      <a href={paths.pipelines('listeners')}>管理自动化 →</a>
      <a href={paths.pipelines('runs')}>查看运行记录 →</a>
    </div>}
  </>;
}
