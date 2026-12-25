import { useRef, useState } from 'react';
import { ChoiceMenu } from '../../components/ChoiceMenu';
import { api, webhookURL } from '../../lib/api';
import type { GitHubEventKind, GitHubSource, RSSSource, WebhookSource } from '../../lib/bus';
import { CopyValue, Editor, Field, useAction, usePipeline } from './shared';
import { WakeTarget, spawnOptions, targetDraft, targetId } from './WakeTarget';

const validId = (id: string) => /^[A-Za-z0-9._-]+$/.test(id) && id !== '.' && id !== '..';

export function factPreview(template: string, source: string) {
  const values: Record<string, string> = { source: source || 'build', event: 'push', action: 'completed', status: 'passed', fact: 'checks=ok' };
  return template.trim().replace(/\{\{(source|event|action|status|fact)\}\}/g, (_, key) => values[key]);
}

export function WebhookForm({ source, close, saved }: {
  source?: WebhookSource; close: () => void; saved: (item: WebhookSource) => void;
}) {
  const { boot } = usePipeline();
  const action = useAction(source && 'hook:' + source.source_id);
  const [id, setId] = useState(source?.source_id ?? '');
  const [mode, setMode] = useState(source?.mode ?? 'inbox');
  const [topic, setTopic] = useState(source?.topic_id ?? '');
  const [target, setTarget] = useState(() => targetDraft(source?.target_mailbox, source?.meta?.spawn ?? undefined));
  const [template, setTemplate] = useState(source?.fact_template ?? '');
  const password = useRef<HTMLInputElement>(null);
  const url = validId(id) && webhookURL(boot, id);
  const reset = () => { if (password.current) password.current.value = ''; };
  const submit = () => {
    if (!validId(id)) return action.setError('来源 ID 仅限英文字母、数字、点、下划线和短横线，不能为 . 或 ..');
    if (!source?.has_secret && !password.current?.value.trim()) return action.setError('请输入 HMAC 密钥');
    if (mode === 'immediate' && !targetId(target)) return action.setError('请选择直达目标');
    const spawn = spawnOptions(target);
    void action.run(() => api.upsertBusWebhook({
      source_id: id, mode, enabled: source?.enabled ?? true, secret_hmac: password.current?.value.trim() || undefined,
      fact_template: template.trim(),
      ...(mode === 'inbox' ? { topic_id: topic.trim() || 'webhook:' + id }
        : { target_mailbox: targetId(target), ...(target.kind === 'spawn' && { meta: spawn ? { spawn } : {} }) }),
    }), (item) => { reset(); saved(item); });
  };
  return (
    <Editor title={source ? '编辑 HMAC Webhook' : '新建 HMAC Webhook'} action={action} onSubmit={submit}
      onCancel={() => { reset(); close(); }}>
      <Field label="来源 ID"><input aria-label="来源 ID" value={id} readOnly={!!source} placeholder="build"
        onChange={(e) => setId(e.target.value)} /></Field>
      <Field label="HMAC 密钥"><input aria-label="HMAC 密钥" type="password" autoComplete="new-password" ref={password}
        placeholder={source?.has_secret ? '已配置，留空沿用' : '必填'} /></Field>
      {url && <div className="pipe-wide"><CopyValue label="复制 Webhook 地址" value={url} /></div>}
      <Field label="投递模式">
        <ChoiceMenu label="投递模式" value={mode} options={[
          { id: 'inbox', label: '收件箱' }, { id: 'immediate', label: '直达会话' },
        ] as const} onChange={(next) => {
          if (next === mode) return;
          setMode(next); setTopic(''); setTarget(targetDraft());
        }} />
      </Field>
      {mode === 'inbox' ? <>
        <Field label="主题 ID">
          <input aria-label="主题 ID" value={topic} placeholder={`webhook:${id || 'build'}`} onChange={(e) => setTopic(e.target.value)} />
        </Field>
        <span className="pipe-note pipe-wide">收件箱只接收事件，不直接唤醒会话。可配合唤醒规则使用。</span>
      </> : <WakeTarget value={target} onChange={setTarget} />}
      <Field label="事实模板" wide>
        <input aria-label="事实模板" placeholder="ci:{{source}}={{status}}" value={template} onChange={(e) => setTemplate(e.target.value)} />
        <span className="pipe-note mono">{'{{source}} · {{event}} · {{action}} · {{status}} · {{fact}}'}</span>
        <output className="pipe-note">{template.trim() ? '样例 · ' + factPreview(template, id) : '留空时使用入站 JSON 的 fact 字段'}</output>
      </Field>
    </Editor>
  );
}

const GITHUB_EVENT_OPTIONS: readonly { id: GitHubEventKind; label: string }[] = [
  { id: 'workflow_runs', label: 'Actions 运行' },
  { id: 'releases', label: 'Release 发布' },
  { id: 'pulls', label: 'PR 动态' },
];

const validGitHubRepo = (repo: string) => {
  const parts = repo.trim().split('/');
  return parts.length === 2 && validId(parts[0]) && validId(parts[1]);
};

export function GitHubForm({ source, close, saved }: {
  source?: GitHubSource; close: () => void; saved: (item: GitHubSource) => void;
}) {
  const action = useAction(source && 'gh:' + source.source_id);
  const [repo, setRepo] = useState(source?.repo ?? '');
  const [id, setId] = useState(source?.source_id ?? '');
  const [events, setEvents] = useState<GitHubEventKind[]>(source?.events?.length ? source.events : ['workflow_runs', 'releases']);
  const [branchFilter, setBranchFilter] = useState(source?.branch_filter ?? '');
  const [workflowFilter, setWorkflowFilter] = useState(source?.workflow_filter ?? '');
  const [interval, setInterval] = useState(String(source?.poll_interval_sec ?? 30));
  const [mode, setMode] = useState<'inbox' | 'immediate'>(source?.mode ?? 'inbox');
  const [topic, setTopic] = useState(source?.topic_id ?? '');
  const [target, setTarget] = useState(() => targetDraft(source?.target_mailbox, source?.meta?.spawn ?? undefined));
  const [template, setTemplate] = useState(source?.fact_template ?? '');

  const toggleEvent = (ev: GitHubEventKind) => {
    setEvents((prev) => (prev.includes(ev) ? prev.filter((x) => x !== ev) : [...prev, ev]));
  };

  const submit = () => {
    const cleanRepo = repo.trim();
    if (!validGitHubRepo(cleanRepo)) return action.setError('请输入有效的 owner/repo 仓库名');
    if (id.trim() && !validId(id.trim())) return action.setError('来源 ID 仅限英文字母、数字、点、下划线和短横线');
    if (events.length === 0) return action.setError('请至少勾选一种监听事件');
    const seconds = Number(interval);
    if (!Number.isSafeInteger(seconds) || seconds < 15) return action.setError('轮询间隔需为至少 15 秒的整数');
    if (mode === 'immediate' && !targetId(target)) return action.setError('请选择直达目标');
    const spawn = spawnOptions(target);
    void action.run(() => api.upsertBusGitHub({
      source_id: id.trim() || undefined,
      repo: cleanRepo,
      events,
      branch_filter: branchFilter.trim(),
      workflow_filter: workflowFilter.trim(),
      poll_interval_sec: seconds,
      mode,
      fact_template: template.trim(),
      enabled: source?.enabled ?? true,
      ...(mode === 'inbox'
        ? { topic_id: topic.trim() || 'github:' + cleanRepo }
        : { target_mailbox: targetId(target), ...(target.kind === 'spawn' && { meta: spawn ? { spawn } : {} }) }),
    }), ({ source: savedSrc }) => saved(savedSrc));
  };

  return (
    <Editor title={source ? '编辑 GitHub 仓库 (ETag)' : '新建 GitHub 仓库 (ETag)'} action={action} onSubmit={submit} onCancel={close}>
      <Field label="GitHub 仓库 (owner/repo)" wide>
        <input aria-label="GitHub 仓库" value={repo} placeholder="example-org/orbit-app" onChange={(e) => setRepo(e.target.value)} />
      </Field>
      <Field label="来源 ID（可选）">
        <input aria-label="GitHub 来源 ID" value={id} readOnly={!!source} placeholder={repo.trim().toLowerCase().replace('/', '-') || 'orbit-app'}
          onChange={(e) => setId(e.target.value)} />
      </Field>
      <Field label="轮询间隔（秒）">
        <input inputMode="numeric" aria-label="GitHub 轮询间隔" value={interval} onChange={(e) => setInterval(e.target.value)} />
        <span className="pipe-note">使用 ETag 条件请求（304 免配额），默认 30 秒，最低 15 秒；自动复用本机 GITHUB_TOKEN / gh 登录态。</span>
      </Field>
      <Field label="监听事件" wide>
        <div className="pipe-inline" role="group" aria-label="GitHub 监听事件">
          {GITHUB_EVENT_OPTIONS.map((opt) => {
            const checked = events.includes(opt.id);
            return (
              <button
                key={opt.id}
                type="button"
                className="btn"
                aria-pressed={checked}
                onClick={() => toggleEvent(opt.id)}
              >
                {opt.label}
              </button>
            );
          })}
        </div>
      </Field>
      <Field label="分支过滤（可选）">
        <input aria-label="分支过滤" value={branchFilter} placeholder="master" onChange={(e) => setBranchFilter(e.target.value)} />
      </Field>
      <Field label="工作流过滤（可选）">
        <input aria-label="工作流过滤" value={workflowFilter} placeholder="CI" onChange={(e) => setWorkflowFilter(e.target.value)} />
      </Field>
      <Field label="投递模式">
        <ChoiceMenu label="GitHub 投递模式" value={mode} options={[
          { id: 'inbox', label: '收件箱' }, { id: 'immediate', label: '直达会话' },
        ] as const} onChange={(next) => {
          if (next === mode) return;
          setMode(next); setTopic(''); setTarget(targetDraft());
        }} />
      </Field>
      {mode === 'inbox' ? (
        <Field label="主题 ID">
          <input aria-label="GitHub 主题 ID" value={topic} placeholder={`github:${repo.trim() || 'owner/repo'}`} onChange={(e) => setTopic(e.target.value)} />
        </Field>
      ) : (
        <WakeTarget value={target} onChange={setTarget} />
      )}
      <Field label="事实模板（可选）" wide>
        <input aria-label="GitHub 事实模板" placeholder="github:{{source}}:{{event}}={{status}}" value={template} onChange={(e) => setTemplate(e.target.value)} />
        <span className="pipe-note">首次检查仅建立基线游标，不会将历史记录作为新事件轰炸唤醒。</span>
      </Field>
    </Editor>
  );
}

export function RSSForm({ source, close, saved }: {
  source?: RSSSource; close: () => void; saved: (item: RSSSource) => void;
}) {
  const [feed, setFeed] = useState(source?.feed_url ?? '');
  const [title, setTitle] = useState(source?.title ?? '');
  const [interval, setInterval] = useState(String(source?.poll_interval_sec ?? 900));
  const action = useAction(source && 'rss:' + source.source_id);
  const submit = () => {
    const url = feed.trim();
    if (!/^https?:\/\/[^/\s]/i.test(url) || !URL.canParse(url) || !new URL(url).hostname) {
      return action.setError('请输入带主机名的 HTTP 或 HTTPS 地址');
    }
    const seconds = Number(interval);
    if (!Number.isSafeInteger(seconds) || seconds < 60) return action.setError('抓取间隔需为至少 60 秒的整数');
    void action.run(() => api.upsertBusRSS({ source_id: source?.source_id, feed_url: url, title: title.trim(),
      poll_interval_sec: seconds, enabled: source?.enabled ?? true }), ({ source }) => saved(source));
  };
  return (
    <Editor title={source ? '编辑 RSS/Atom' : '新建 RSS/Atom'} action={action} onSubmit={submit} onCancel={close}>
      <Field label="订阅源地址" wide>
        <input type="url" aria-label="订阅源地址" value={feed} placeholder="https://example.com/feed.xml" onChange={(e) => setFeed(e.target.value)} />
      </Field>
      <Field label="标题"><input aria-label="来源标题" value={title} onChange={(e) => setTitle(e.target.value)} /></Field>
      <Field label="抓取间隔（秒）">
        <input inputMode="numeric" aria-label="抓取间隔" value={interval} onChange={(e) => setInterval(e.target.value)} />
      </Field>
    </Editor>
  );
}
