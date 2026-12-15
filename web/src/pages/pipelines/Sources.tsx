import { useState } from 'react';
import { useQueryClient, type UseQueryResult } from '@tanstack/react-query';
import { busScope } from '../../hooks/queries';
import { api, webhookURL } from '../../lib/api';
import { rssConfig, webhookConfig, type RSSPollResult, type RSSSource, type WebhookSource } from '../../lib/bus';
import { AddButton, Confirm, CopyValue, Disclosure, ErrorLine, QueryNote, Section, SpawnInfo, Timestamp, matches, useAction, usePipeline } from './shared';
import { AllSubscriptions, TopicSubscriptions } from './Subscriptions';
import { RSSForm, WebhookForm } from './SourceForms';

type Hooks = { webhooks: WebhookSource[] };
type Feeds = { sources: RSSSource[] };

function SourceSwitch({ enabled, name, disabled, toggle }: {
  enabled: boolean; name: string; disabled: boolean; toggle: () => void;
}) {
  return <button type="button" className="pipe-switch" role="switch" aria-label={`启用 ${name}`}
    aria-checked={enabled} disabled={disabled} onClick={toggle}><span /></button>;
}

function HookRow({ source, open, onToggle, saved }: {
  source: WebhookSource; open: boolean; onToggle: (open: boolean) => void; saved: (item: WebhookSource) => void;
}) {
  const { boot } = usePipeline();
  const id = source.source_id;
  const url = webhookURL(boot, id);
  const topic = source.topic_id || 'webhook:' + id;
  const action = useAction('hook:' + id);
  const [editing, setEditing] = useState(false);
  return <>
    <Disclosure label={`Webhook ${id}`} title={<><span className="pipe-type">Webhook</span>{id}</>}
      sub={url || 'Hub 地址不可用'} value={<span className="ell">{source.mode === 'inbox' ? topic : source.target_mailbox}</span>}
      open={open} onToggle={(value) => { setEditing(false); onToggle(value); }} actions={<>
        <SourceSwitch name={id} enabled={source.enabled} disabled={action.disabled}
          toggle={() => void action.run(() => api.upsertBusWebhook({ ...webhookConfig(source), enabled: !source.enabled }), saved)} />
        <Confirm label="删除" confirm="确认删除" disabled={action.disabled}
          onConfirm={() => void action.run(() => api.deleteBusWebhook(id))} />
      </>}>
      {url && <CopyValue label="复制 Webhook 地址" value={url} />}
      {source.target_mailbox && <span className="mono">{source.target_mailbox}</span>}
      <div className="pipe-inline">
        <span className="pipe-sub">{source.mode} · {source.has_secret ? '已配置密钥' : '未配置密钥'}</span>
        {source.fact_template && <span className="mono">{source.fact_template}</span>}
        <button type="button" disabled={action.disabled} className="btn" onClick={() => setEditing(true)}>编辑</button>
      </div>
      {source.meta?.spawn && <SpawnInfo config={source.meta.spawn} />}
      {editing ? <WebhookForm source={source} close={() => setEditing(false)} saved={(s) => { saved(s); setEditing(false); }} />
        : source.mode === 'inbox' && <TopicSubscriptions topic={topic} />}
    </Disclosure>
    <ErrorLine error={action.error} />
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
      sub={source.title ? source.feed_url : source.topic_id} value={<>
        <span>上次 <Timestamp ms={source.last_polled_at} empty="尚未抓取" /></span>
        <span>连续失败 {source.consecutive_failures} · 下次 {source.enabled ? <Timestamp ms={source.next_poll_at} /> : '已停用'}</span>
      </>} open={open} onToggle={(v) => { setEditing(false); onToggle(v); }} actions={<>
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
        : <TopicSubscriptions topic={source.topic_id} />}
    </Disclosure>
    <ErrorLine error={action.error} />
  </>;
}

function replaceSource<T extends { source_id: string }>(list: T[], source: T) {
  return list.some((s) => s.source_id === source.source_id)
    ? list.map((s) => s.source_id === source.source_id ? source : s) : [source, ...list];
}

export function ExternalSources({ hooks, rss, filter }: {
  hooks: UseQueryResult<Hooks>; rss: UseQueryResult<Feeds>; filter: string;
}) {
  const { boot, locked } = usePipeline();
  const qc = useQueryClient();
  const [open, setOpen] = useState('');
  const creating = open.startsWith('new');
  const saveHook = (item: WebhookSource) => {
    qc.setQueryData<Hooks>([...busScope(boot), 'webhooks'], (old) => ({ webhooks: replaceSource(old?.webhooks ?? [], item) }));
  };
  const saveFeed = (item: RSSSource) => {
    qc.setQueryData<Feeds>([...busScope(boot), 'rss'], (old) => ({ sources: replaceSource(old?.sources ?? [], item) }));
  };
  return <Section title="外部管道源" actions={
    <AddButton label="新建外部管道源" open={creating} onClick={() => setOpen(creating ? '' : 'new')} />
  }>
    {open === 'new' && <div className="pipe-inline pipe-chooser">
      <button type="button" className="btn" disabled={locked} onClick={() => setOpen('new-hook')}>HMAC Webhook</button>
      <button type="button" className="btn" disabled={locked} onClick={() => setOpen('new-rss')}>RSS/Atom</button>
    </div>}
    {open === 'new-hook' && <WebhookForm close={() => setOpen('')} saved={(item) => {
      saveHook(item); setOpen('hook:' + item.source_id);
    }} />}
    {open === 'new-rss' && <RSSForm close={() => setOpen('')} saved={(item) => {
      saveFeed(item); setOpen('rss:' + item.source_id);
    }} />}
    <QueryNote query={hooks} label="Webhook" />
    {hooks.data?.webhooks.map((w) => {
      const key = 'hook:' + w.source_id;
      return <div key={key} hidden={open !== key && !matches(filter, 'webhook', w.source_id, w.mode, w.topic_id, w.target_mailbox)}>
        <HookRow source={w} saved={saveHook} open={open === key} onToggle={(v) => setOpen(v ? key : '')} />
      </div>;
    })}
    <QueryNote query={rss} label="RSS/Atom" />
    {rss.data?.sources.map((s) => {
      const key = 'rss:' + s.source_id;
      return <div key={key} hidden={open !== key && !matches(filter, 'rss atom', s.source_id, s.title, s.feed_url, s.topic_id)}>
        <FeedRow source={s} saved={saveFeed} open={open === key} onToggle={(v) => setOpen(v ? key : '')} />
      </div>;
    })}
    {hooks.data?.webhooks.length === 0 && rss.data?.sources.length === 0 && <p className="pipe-note">尚未接入来源</p>}
    <AllSubscriptions filter={filter} open={open === 'topics'} onToggle={(value) => setOpen(value ? 'topics' : '')} />
  </Section>;
}
