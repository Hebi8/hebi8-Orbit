import { useContext, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  ArrowUpRight,
  Check,
  ChevronRight,
  CirclePause,
  Globe,
  Laptop,
  Layers,
  Plus,
  RotateCw,
  ShieldCheck,
} from 'lucide-react';
import type { WebTask, WebTaskPreview, WebTaskRequest, WebTaskList } from '../generated/protocol';
import { ChoiceMenu } from '../components/ChoiceMenu';
import { PageHeader } from '../components/PageHeader';
import { StatusMark } from '../components/StatusMark';
import { WorkspaceReady } from '../hooks/queries';
import { apiFetch, errMsg } from '../lib/api';
import { hhmm, type SessionMark } from '../lib/format';
import { navigate, paths } from '../lib/router';
import { isPreview } from '../preview/mode';
import { useResting } from '../store/useWorkbenchStore';
import './webtasks.css';

const policies = [
  { id: 'manual', label: '手动确认' },
  { id: 'review', label: '自动审查' },
  { id: 'all', label: '本任务全同意' },
];
const phase: Record<string, string> = {
  starting: '正在提交',
  running: '正在执行',
  waiting: '等待确认',
  paused: '观察已暂停',
  completed: '已完成',
  uncertain: '需核实提交结果',
  failed: '执行失败',
};
const archive: Record<string, string> = {
  skipped: '账号策略已停用归档',
  off: '未开启 h8c 归档',
  pending: '等待归档回执',
  sent: 'h8c 已确认',
  forgotten: '已遗忘，停止回灌',
};
function mark(t: WebTask): SessionMark {
  if (t.issue || t.phase === 'failed') return 'failed';
  if (t.phase === 'waiting') return 'needs-you';
  if (t.phase === 'running' || t.phase === 'starting') return 'running';
  return null;
}
async function request<T extends WebTaskPreview | WebTask>(q: WebTaskRequest) {
  if (isPreview) return (await import('../preview/webtasks')).simulate(q) as T;
  return apiFetch<T>('/api/webtasks', { method: 'POST', json: q });
}
function control(id: string, label: string, options: string[], change: (v: string) => void) {
  return (
    <ChoiceMenu
      label={label}
      value={id}
      icon={<Laptop size={14} />}
      options={options.map((machine) => ({ id: machine, label: machine }))}
      onChange={change}
    />
  );
}

function CreateTask({
  machines,
  onStart,
  locked,
}: {
  machines: string[];
  onStart: (id: string) => void;
  locked: boolean;
}) {
  const [picked, setPicked] = useState('');
  const [prompt, setPrompt] = useState('');
  const [inject, setInject] = useState(true);
  const [policy, setPolicy] = useState('manual');
  const [confirm, setConfirm] = useState(false);
  const machine = picked || machines[0] || '';
  const [preview, setPreview] = useState<WebTaskPreview>();
  const load = useMutation({
    mutationFn: () => request<WebTaskPreview>({ op: 'preview', machineId: machine, inject }),
    onSuccess: setPreview,
  });
  const send = useMutation({
    mutationFn: () =>
      request<WebTask>({
        op: 'start',
        id: preview!.ticket,
        machineId: machine,
        prompt: prompt.trim(),
        inject,
        policy,
        confirmAll: confirm,
      }),
    onSuccess: (t) => onStart(t.id),
  });
  const busy = load.isPending || send.isPending;
  const change = () => {
    setPreview(undefined);
    setConfirm(false);
    load.reset();
    send.reset();
  };
  const ready = !!machine && machines.includes(machine);
  const show = preview && preview.machineId === machine && ready ? preview : undefined;
  return (
    <section className="wt-compose">
      <div className="wt-kicker">
        <Globe size={15} /> Gemini Task
      </div>
      <h1>交给 Gemini 的任务</h1>
      <p className="wt-sub">由选中的设备打开独立浏览器。关掉日常浏览器后，仍可在这里查看进度。</p>
      <fieldset disabled={busy || locked} inert={busy || locked}>
        <div className="wt-tools">
          {machine ? (
            control(machine, '执行设备', machines, (m) => {
              change();
              setPicked(m);
            })
          ) : (
            <span>暂无在线执行器</span>
          )}
          <button
            className="wt-option"
            aria-pressed={inject}
            onClick={() => {
              change();
              setInject(!inject);
            }}
          >
            <Layers size={14} />
            Spine 开场 {inject && <Check size={13} />}
          </button>
          <ChoiceMenu
            label="权限模式"
            icon={<ShieldCheck size={14} />}
            value={policy}
            options={policies}
            onChange={(v) => {
              setPolicy(v);
              setConfirm(false);
            }}
          />
        </div>
        <textarea
          aria-label="任务正文"
          value={prompt}
          maxLength={8000}
          onChange={(e) => setPrompt(e.target.value)}
          placeholder="描述任务、范围和期望的结果…"
          rows={5}
        />
        {!ready && <p className="wt-sub">请选择已连接 Web 任务进程的设备。无需绑定项目目录。</p>}
        {show && (
          <div className="wt-proof">
            <strong>
              {show.fixture ? '离线演示 · 不连接 Google' : '将发送至 Gemini'} · {machine} · 账号尾号{' '}
              {show.accountHint}
            </strong>
            <span>
              {inject
                ? show.scope + ' · ' + show.characters.toLocaleString() + ' 字 · rev ' + show.rev
                : '不附加开场'}{' '}
              · {show.archive ? '归档至来源设备的 h8c' : '仅在工作台保留'}
            </span>
            {inject && <span>首条消息会附上当前开场，可能含个人偏好、工作进展和规则。</span>}
          </div>
        )}
        {policy === 'review' && (
          <p className="wt-sub">
            {show && !show.reviewer
              ? '未配置审查器，确认卡交给你处理。'
              : '使用本机审查器，无法确定时由你确认。'}
          </p>
        )}
        {policy === 'all' && (
          <label className="wt-consent">
            <input type="checkbox" checked={confirm} onChange={(e) => setConfirm(e.target.checked)} />
            仅此任务自动同意可识别的单次操作。持久授权与原生提示仍由我处理。
          </label>
        )}
        <div className="wt-actions">
          <button className="wt-link" onClick={() => load.mutate()} disabled={!ready || !prompt.trim()}>
            {load.isPending ? '正在核对…' : show ? '刷新预览' : '核对账号和开场'}
          </button>
          <button
            className="wt-button"
            disabled={!show || !prompt.trim() || (policy === 'all' && !confirm)}
            onClick={() => send.mutate()}
          >
            {send.isPending ? '提交中…' : show?.fixture ? '运行演示' : '发送任务'} <ArrowUpRight size={15} />
          </button>
        </div>
      </fieldset>
      {(load.error || send.error) && (
        <p className="wt-error" role="alert">
          {errMsg(load.error || send.error)}
        </p>
      )}
    </section>
  );
}

function Detail({
  task: t,
  machines,
  locked,
  refresh,
}: {
  task: WebTask;
  machines: string[];
  locked: boolean;
  refresh: () => void;
}) {
  const [confirm, setConfirm] = useState(false);
  const change = useMutation({
    mutationFn: (q: WebTaskRequest) => request<WebTask>({ ...q, id: t.id, version: t.version }),
    onSettled: () => {
      setConfirm(false);
      refresh();
    },
  });
  const live = ['starting', 'running', 'waiting'].includes(t.phase);
  const targets = machines.filter((m) => m !== t.machineId);
  return (
    <article className="wt-detail">
      <div className="wt-kicker">
        <Globe size={15} />
        {t.fixture ? '离线演示' : 'Gemini Task'} · {phase[t.phase]}
      </div>
      <h1>{t.prompt}</h1>
      <p className="wt-sub">
        {hhmm(t.createdAt)} · {t.inject ? '含 Spine 开场' : '未注入'} · {archive[t.archive]} · 来源 {t.origin}
      </p>
      {t.thread && !t.fixture && (
        <a
          className="wt-link"
          href={'https://gemini.google.com/app/' + encodeURIComponent(t.thread)}
          target="_blank"
          rel="noopener noreferrer"
        >
          在 Gemini 中打开 <ArrowUpRight size={14} />
        </a>
      )}
      {t.archiveIssue && <p className="wt-sub">{t.archiveIssue}</p>}
      {t.issue && (
        <p role="alert" className="wt-error">
          {t.issue}
        </p>
      )}
      <div inert={change.isPending || locked} className="wt-controls">
        <div className="wt-tools">
          {live && t.bound && targets.length > 0 ? (
            control(t.machineId, '转交观察与审批', targets, (m) =>
              change.mutate({ op: 'move', machineId: m }),
            )
          ) : (
            <span>{t.machineId}</span>
          )}
          {live && (
            <ChoiceMenu
              label="切换权限模式"
              value={t.policy}
              icon={<ShieldCheck size={14} />}
              options={policies}
              onChange={(policy) => {
                if (policy === 'all') {
                  setConfirm(true);
                  return;
                }
                change.mutate({ op: 'mode', policy });
              }}
            />
          )}
          {live && t.bound && (
            <button className="wt-option" onClick={() => change.mutate({ op: 'pause' })}>
              <CirclePause size={14} />
              暂停观察
            </button>
          )}
          {(t.phase === 'paused' || t.phase === 'uncertain') && (
            <button className="wt-option" onClick={() => change.mutate({ op: 'resume' })}>
              <RotateCw size={14} />
              恢复观察
            </button>
          )}
        </div>
        {live && <p className="wt-sub">换机只转交观察与审批，自动恢复手动确认。暂停观察不会停止平台任务。</p>}
        {live && confirm && (
          <div className="wt-proof">
            仅对当前任务自动同意可识别的单次操作，原生权限仍由你确认。
            <div className="wt-actions">
              <button onClick={() => setConfirm(false)}>取消</button>
              <button
                className="wt-button"
                onClick={() => change.mutate({ op: 'mode', policy: 'all', confirmAll: true })}
              >
                确认全同意
              </button>
            </div>
          </div>
        )}
        {t.card && live && (
          <section aria-label="待确认操作" className="wt-card">
            <div className="wt-kicker">
              <ShieldCheck size={15} />
              需要你确认 · {t.machineId}
            </div>
            <p>{t.card.text}</p>
            {t.card.actionable && !t.issue ? (
              <div className="wt-actions">
                <button className="wt-link" onClick={() => change.mutate({ op: 'deny', cardId: t.card!.id })}>
                  拒绝
                </button>
                <button
                  className="wt-button"
                  onClick={() => change.mutate({ op: 'allow', cardId: t.card!.id })}
                >
                  允许一次
                </button>
              </div>
            ) : (
              <p className="wt-sub">请在对应的 Gemini 原生界面处理。这里将继续观察。</p>
            )}
          </section>
        )}
      </div>
      {change.error && (
        <p className="wt-error" role="alert">
          {errMsg(change.error)}
        </p>
      )}
      {t.answer && <div className="wt-answer">{t.answer}</div>}
      {t.events.length > 0 && (
        <details className="wt-history" open={!t.answer}>
          <summary>过程 · {t.events.length} 条记录</summary>
          <ol>
            {t.events.map((e) => (
              <li key={e.id}>
                <time>{hhmm(e.at)}</time>
                <span>{e.text}</span>
              </li>
            ))}
          </ol>
        </details>
      )}
    </article>
  );
}

export function WebTasksPage({ id }: { id?: string }) {
  const ready = useContext(WorkspaceReady);
  const resting = useResting();
  const qc = useQueryClient();
  const key = ['webtasks'];
  const q = useQuery({
    queryKey: key,
    enabled: ready || isPreview,
    refetchInterval: isPreview ? false : 2000,
    queryFn: async ({ signal }) =>
      isPreview
        ? (await import('../preview/webtasks')).listWebTasks()
        : apiFetch<WebTaskList>('/api/webtasks', { signal }),
  });
  const tasks = q.data?.tasks ?? [];
  const machines = q.data?.machines ?? [];
  const task = tasks.find((t) => t.id === id);
  const refresh = () => void qc.invalidateQueries({ queryKey: key });
  const locked = resting || (!isPreview && !ready);
  return (
    <main className="main">
      <PageHeader
        breadcrumb={[
          { label: '新建线程', onClick: () => navigate(paths.newThread()) },
          { label: 'Web 任务' },
        ]}
        right={
          <button className="wt-option" aria-label="刷新 Web 任务" onClick={refresh}>
            <RotateCw size={15} />
          </button>
        }
      />
      <div className="page-scroll">
        <div className="wt-wrap">
          <aside className="wt-list">
            <button className="wt-new" onClick={() => navigate(paths.webtasks())}>
              <Plus size={15} />
              新建 Web 任务
            </button>
            <div className="wt-lanes">
              {tasks.map((t) => (
                <button
                  key={t.id}
                  className={id === t.id ? 'chosen' : ''}
                  aria-current={id === t.id ? 'page' : undefined}
                  onClick={() => navigate(paths.webtasks(t.id))}
                >
                  <div>
                    <div className="ell">{t.prompt}</div>
                    <span>
                      {t.machineId} · {hhmm(t.updatedAt)}
                    </span>
                  </div>
                  <StatusMark mark={mark(t)} reserveSlot />
                </button>
              ))}
            </div>
            {!tasks.length && <p className="wt-sub">任务开始后，可在这里切换会话。</p>}
          </aside>
          <div className="wt-body">
            {locked && (
              <p className="wt-sub">{resting ? '休息中，仍可查看已有任务。' : '正在重新连接工作台…'}</p>
            )}
            {q.error && (
              <p role="alert" className="wt-error">
                {errMsg(q.error)}
              </p>
            )}
            {id ? (
              task ? (
                <Detail key={id} task={task} machines={machines} locked={locked} refresh={refresh} />
              ) : (
                <p>{q.isFetching ? '正在加载…' : '未找到该任务'}</p>
              )
            ) : (
              <CreateTask
                machines={machines}
                locked={locked}
                onStart={(next) => {
                  refresh();
                  navigate(paths.webtasks(next));
                }}
              />
            )}
            <button className="wt-back" onClick={() => navigate(paths.newThread())}>
              返回新建线程 <ChevronRight size={13} />
            </button>
          </div>
        </div>
      </div>
    </main>
  );
}
