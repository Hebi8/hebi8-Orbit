import { useEffect, useState } from 'react';
import { useQueryClient, type UseQueryResult } from '@tanstack/react-query';
import { busScope } from '../../hooks/queries';
import { api, webhookURL } from '../../lib/api';
import { githubConfig, rssConfig, webhookConfig, type GitHubPollResult, type GitHubSource, type RSSPollResult, type RSSSource, type WebhookSource } from '../../lib/bus';
import { AddButton, Confirm, CopyValue, Disclosure, ErrorLine, QueryNote, Section, SpawnInfo, Timestamp, matches, useAction, usePipeline } from './shared';
import { targetName } from './projection';
import { AllSubscriptions, TopicSubscriptions } from './Subscriptions';
import { GitHubForm, RSSForm, WebhookForm } from './SourceForms';

type Hooks = { webhooks: WebhookSource[] };
type Feeds = { sources: RSSSource[] };
type GitHubFeeds = { sources: GitHubSource[] };

function SourceSwitch({ enabled, name, disabled, toggle }: {
  enabled: boolean; name: string; disabled: boolean; toggle: () => void;
}) {
  return <button type="button" className="pipe-switch" role="switch" aria-label={`启用 ${name}`}
    aria-checked={enabled} disabled={disabled} onClick={toggle}><span /></button>;
}

function HookRow({ source, open, onToggle, saved }: {
  source: WebhookSource; open: boolean; onToggle: (open: boolean) => void; saved: (item: WebhookSource) => void;
}) {
  const { boot, sample } = usePipeline();
  const id = source.source_id;
  const url = webhookURL(boot, id);
  const topic = source.topic_id || 'webhook:' + id;
  const action = useAction('hook:' + id);
  const [editing, setEditing] = useState(false);
  return <>
    <Disclosure label={`Webhook ${id}`} title={<><span className="pipe-type">Webhook</span>{id}</>}
      sub={source.mode === 'inbox' ? '只收集事件' : '收到事件时唤醒'}
      value={<span className="ell">{source.mode === 'inbox' ? topic : targetName(boot, source.target_mailbox ?? '', sample)}</span>}
      open={open} onToggle={onToggle} keepMounted={editing} actions={<>
        <SourceSwitch name={id} enabled={source.enabled} disabled={action.disabled}
          toggle={() => void action.run(() => api.upsertBusWebhook({ ...webhookConfig(source), enabled: !source.enabled }), saved)} />
        <Confirm label="删除" confirm="确认删除" disabled={action.disabled}
          onConfirm={() => void action.run(() => api.deleteBusWebhook(id))} />
      </>}>
      {url && <CopyValue label="复制 Webhook 地址" value={url} />}
      {source.target_mailbox && <span className="mono">{source.target_mailbox}</span>}
      <div className="pipe-inline">
        <span className="pipe-sub">{source.mode === 'inbox' ? '收件箱' : '直达会话'} · {source.has_secret ? '已配置密钥' : '未配置密钥'}</span>
        {source.fact_template && <span className="mono">{source.fact_template}</span>}
        <button type="button" disabled={action.disabled} className="btn" onClick={() => setEditing(true)}>编辑</button>
      </div>
      {source.meta?.spawn && <SpawnInfo config={source.meta.spawn} />}
      {editing ? <WebhookForm source={source} close={() => setEditing(false)} saved={(s) => { saved(s); setEditing(false); }} />
        : source.mode === 'inbox' && <TopicSubscriptions topic={topic} origin={'webhook:' + id} />}
    </Disclosure>
    <ErrorLine error={action.error} phase={action.phase} />
  </>;
}

export function pollMessage(r: RSSPollResult) {
  if (r.error) return '抓取失败 · ' + r.error;
  if (r.not_modified || r.status_code === 304) return '304 · 内容未变化';
  return `抓取 ${r.fetched_items} 条 · 新增 ${r.inserted_items} 条 · 出票 ${r.wake_tickets} 张`;
}

function FeedRow({ source, open, onToggle, saved }: {
  source: RSSSource; open: boolean; onToggle: (open: boolean) => void; saved: (item: RSSSource) => void;
}) {
  const [editing, setEditing] = useState(false);
  const [result, setResult] = useState('');
  const id = source.source_id;
  const action = useAction('rss:' + id);
  const poll = () => {
    setResult('');
    void action.run(() => api.pollBusRSSNow(id), ({ results }) => {
      const row = results.find((r) => r.source_id === id);
      setResult(row ? pollMessage(row) : '未收到该来源的抓取结果');
    });
  };
  return <>
    <Disclosure label={`RSS ${source.title || source.feed_url}`}
      title={<><span className="pipe-type">RSS/Atom</span>{source.title || source.feed_url}</>}
      sub={source.enabled && source.consecutive_failures ? `连续失败 ${source.consecutive_failures} 次 · ${source.last_error ?? '无法读取来源'}`
        : source.last_polled_at ? <>上次抓取 <Timestamp ms={source.last_polled_at} /></> : '尚未抓取'}
      value={source.enabled ? <>下次 <Timestamp ms={source.next_poll_at} /></> : '已停用'}
      open={open} onToggle={onToggle} keepMounted={editing} actions={<>
        <SourceSwitch name={source.title || source.feed_url} enabled={source.enabled} disabled={action.disabled}
          toggle={() => void action.run(() => api.upsertBusRSS({ ...rssConfig(source), enabled: !source.enabled }),
            ({ source }) => saved(source))} />
        <Confirm label="删除" confirm="确认删除" disabled={action.disabled} note="停止抓取并移除来源，保留主题历史和订阅"
          onConfirm={() => void action.run(() => api.deleteBusRSS(id))} />
      </>}>
      <CopyValue value={source.feed_url} label="复制订阅源地址" />
      <div className="pipe-inline">
        <span className="mono">{id} · {source.poll_interval_sec}s</span>
        <button type="button" className="btn" disabled={action.disabled} onClick={() => setEditing(true)}>编辑</button>
        <button type="button" className="btn" disabled={action.disabled} onClick={poll}>立即抓取</button>
        <span className="pipe-note">可能触发订阅</span>
      </div>
      {source.last_error && <div className="pipe-note">上次错误 · {source.last_error}</div>}
      {result && <p role="status" className="pipe-note">{result}</p>}
      {editing ? <RSSForm source={source} close={() => setEditing(false)} saved={(s) => { saved(s); setEditing(false); }} />
        : <TopicSubscriptions topic={source.topic_id} origin={'rss:' + id} />}
    </Disclosure>
    <ErrorLine error={action.error} phase={action.phase} />
  </>;
}

export function githubPollMessage(r: GitHubPollResult) {
  if (r.error) return '检查失败 · ' + r.error;
  if (r.not_modified || r.status_code === 304) return '304 · 内容未变化（0 配额）';
  if (r.baselined && r.emitted_events === 0) return '基线已建立 · 后续新动态将触发事件';
  return `检查完成 · 新增 ${r.emitted_events} 条事件`;
}

const ghEventLabels: Record<string, string> = {
  workflow_runs: 'Actions',
  releases: 'Release',
  pulls: 'PR',
};

function GitHubRow({ source, open, onToggle, saved }: {
  source: GitHubSource; open: boolean; onToggle: (open: boolean) => void; saved: (item: GitHubSource) => void;
}) {
  const { boot, sample } = usePipeline();
  const [editing, setEditing] = useState(false);
  const [result, setResult] = useState('');
  const id = source.source_id;
  const topic = source.topic_id || 'github:' + source.repo;
  const action = useAction('gh:' + id);
  const eventsSummary = source.events.map((e) => ghEventLabels[e] ?? e).join(' · ');
  const poll = () => {
    setResult('');
    void action.run(() => api.pollBusGitHubNow(id), ({ results, source: updated }) => {
      if (updated) saved(updated);
      const row = results.find((r) => r.source_id === id);
      setResult(row ? githubPollMessage(row) : '未收到该仓库的检查结果');
    });
  };
  return <>
    <Disclosure label={`GitHub ${source.repo}`}
      title={<><span className="pipe-type">GitHub</span>{source.repo}</>}
      sub={source.enabled && source.consecutive_failures ? `连续失败 ${source.consecutive_failures} 次 · ${source.last_error ?? '请求失败'}`
        : `${eventsSummary}${source.branch_filter ? ` · ${source.branch_filter}` : ''}${source.last_polled_at ? '' : ' · 尚未检查'}`}
      value={source.enabled ? (source.next_poll_at ? <>下次 <Timestamp ms={source.next_poll_at} /></> : '待命') : '已停用'}
      open={open} onToggle={onToggle} keepMounted={editing} actions={<>
        <SourceSwitch name={source.repo} enabled={source.enabled} disabled={action.disabled}
          toggle={() => void action.run(() => api.upsertBusGitHub({ ...githubConfig(source), enabled: !source.enabled }),
            ({ source: next }) => saved(next))} />
        <Confirm label="删除" confirm="确认删除" disabled={action.disabled}
          onConfirm={() => void action.run(() => api.deleteBusGitHub(id))} />
      </>}>
      <div className="pipe-inline">
        <span className="mono">{id} · {source.poll_interval_sec}s (ETag)</span>
        <span className="pipe-sub">
          {source.mode === 'inbox' ? `收件箱 · ${topic}` : `直达 · ${targetName(boot, source.target_mailbox ?? '', sample)}`}
        </span>
        {source.workflow_filter && <span className="pipe-sub">工作流: {source.workflow_filter}</span>}
        <button type="button" className="btn" disabled={action.disabled} onClick={() => setEditing(true)}>编辑</button>
        <button type="button" className="btn" disabled={action.disabled} onClick={poll}>立即检查</button>
      </div>
      {source.last_polled_at > 0 && <div className="pipe-sub">上次检查 <Timestamp ms={source.last_polled_at} /></div>}
      {source.last_error && <div className="pipe-note">上次错误 · {source.last_error}</div>}
      {result && <p role="status" className="pipe-note">{result}</p>}
      {source.meta?.spawn && <SpawnInfo config={source.meta.spawn} />}
      {editing ? <GitHubForm source={source} close={() => setEditing(false)} saved={(s) => { saved(s); setEditing(false); }} />
        : source.mode === 'inbox' && <TopicSubscriptions topic={topic} origin={'github:' + id} />}
    </Disclosure>
    <ErrorLine error={action.error} phase={action.phase} />
  </>;
}

function replaceSource<T extends { source_id: string }>(list: T[], source: T) {
  return list.some((s) => s.source_id === source.source_id)
    ? list.map((s) => s.source_id === source.source_id ? source : s) : [source, ...list];
}

export type FeedSourceProps = {
  rss: UseQueryResult<Feeds>;
  github?: UseQueryResult<GitHubFeeds>;
  jump: string;
  onJumped: () => void;
};

export function ExternalSources({ hooks, rss, github, filter, jump, onJumped }: FeedSourceProps & {
  hooks: UseQueryResult<Hooks>; filter: string;
}) {
  const { boot, sample, locked, view } = usePipeline();
  const qc = useQueryClient();
  const [open, setOpen] = useState('');
  const [creating, setCreating] = useState<'choose' | 'hook' | 'rss' | 'github'>();
  const matchHook = (w: WebhookSource) => matches(filter, 'webhook', w.source_id, w.mode, w.topic_id,
    w.target_mailbox, w.mode === 'inbox' ? '收件箱 只收集事件' : '直达会话 收到事件时唤醒',
    targetName(boot, w.target_mailbox ?? '', sample));
  const matchFeed = (s: RSSSource) => matches(filter, 'rss atom', s.source_id, s.title, s.feed_url, s.topic_id, s.last_error);
  const matchGitHub = (s: GitHubSource) => matches(filter, 'github etag', s.source_id, s.repo, s.topic_id, s.target_mailbox,
    s.branch_filter, s.workflow_filter, s.last_error, ...s.events);
  useEffect(() => {
    if (!jump || view !== 'listeners') return;
    if (jump.startsWith('gh:')) {
      if (!github?.data) return;
      const ghId = jump.slice(3);
      const source = document.getElementById('pipe-source-gh-' + ghId);
      if (source) setOpen('gh:' + ghId);
      source?.scrollIntoView({ block: 'center' });
      source?.querySelector<HTMLButtonElement>('.pipe-disclosure')?.focus({ preventScroll: true });
      onJumped();
      return;
    }
    if (!rss.data) return;
    const source = document.getElementById('pipe-source-' + jump);
    if (source) setOpen('rss:' + jump);
    source?.scrollIntoView({ block: 'center' });
    source?.querySelector<HTMLButtonElement>('.pipe-disclosure')?.focus({ preventScroll: true });
    onJumped();
  }, [jump, view, rss.data, github?.data, onJumped]);
  const saveHook = (item: WebhookSource) => {
    qc.setQueryData<Hooks>([...busScope(boot), 'webhooks'], (old) => ({ webhooks: replaceSource(old?.webhooks ?? [], item) }));
  };
  const saveFeed = (item: RSSSource) => {
    qc.setQueryData<Feeds>([...busScope(boot), 'rss'], (old) => ({ sources: replaceSource(old?.sources ?? [], item) }));
  };
  const saveGitHub = (item: GitHubSource) => {
    qc.setQueryData<GitHubFeeds>([...busScope(boot), 'github'], (old) => ({ sources: replaceSource(old?.sources ?? [], item) }));
  };
  const ghList = github?.data?.sources ?? [];
  return <Section title="外部来源与订阅" actions={
    <AddButton label="新建外部管道源" open={!!creating} onClick={() => setCreating(creating ? undefined : 'choose')} />
  }>
    {creating === 'choose' && <div className="pipe-inline pipe-chooser">
      <button type="button" className="btn" disabled={locked} onClick={() => setCreating('hook')}>HMAC Webhook</button>
      <button type="button" className="btn" disabled={locked} onClick={() => setCreating('rss')}>RSS/Atom</button>
      <button type="button" className="btn" disabled={locked} onClick={() => setCreating('github')}>GitHub 仓库 (ETag)</button>
    </div>}
    {creating === 'hook' && <WebhookForm close={() => setCreating(undefined)} saved={(item) => {
      saveHook(item); setCreating(undefined); setOpen('hook:' + item.source_id);
    }} />}
    {creating === 'rss' && <RSSForm close={() => setCreating(undefined)} saved={(item) => {
      saveFeed(item); setCreating(undefined); setOpen('rss:' + item.source_id);
    }} />}
    {creating === 'github' && <GitHubForm close={() => setCreating(undefined)} saved={(item) => {
      saveGitHub(item); setCreating(undefined); setOpen('gh:' + item.source_id);
    }} />}
    <QueryNote query={hooks} label="Webhook" />
    {hooks.data?.webhooks.map((w) => {
      const key = 'hook:' + w.source_id;
      return <div key={key} hidden={open !== key && !matchHook(w)}>
        <HookRow source={w} saved={saveHook} open={open === key} onToggle={(v) => setOpen(v ? key : '')} />
      </div>;
    })}
    {github && <QueryNote query={github} label="GitHub" />}
    {ghList.map((g) => {
      const key = 'gh:' + g.source_id;
      return <div id={'pipe-source-gh-' + g.source_id} key={key} hidden={open !== key && !matchGitHub(g)}>
        <GitHubRow source={g} saved={saveGitHub} open={open === key} onToggle={(v) => setOpen(v ? key : '')} />
      </div>;
    })}
    <QueryNote query={rss} label="RSS/Atom" />
    {rss.data?.sources.map((s) => {
      const key = 'rss:' + s.source_id;
      return <div id={'pipe-source-' + s.source_id} key={key} hidden={open !== key && !matchFeed(s)}>
        <FeedRow source={s} saved={saveFeed} open={open === key} onToggle={(v) => setOpen(v ? key : '')} />
      </div>;
    })}
    {hooks.data && rss.data && !open && !hooks.data.webhooks.some(matchHook) && !rss.data.sources.some(matchFeed) && !ghList.some(matchGitHub) &&
      <p className="pipe-note">{filter ? '没有匹配的来源' : '尚未接入来源'}</p>}
    <AllSubscriptions filter={filter} open={open === 'topics'} onToggle={(value) => setOpen(value ? 'topics' : '')} />
  </Section>;
}
