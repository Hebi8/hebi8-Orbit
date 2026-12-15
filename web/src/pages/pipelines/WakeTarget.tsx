import { useEffect, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { ChoiceMenu } from '../../components/ChoiceMenu';
import { SessionAdapterValues, type BusSpawnOptions, type Hebi8MainResponse, type MachineView, type TaskSummary } from '../../generated/protocol';
import { busScope, useBusQuery } from '../../hooks/queries';
import { api, errMsg } from '../../lib/api';
import { ADAPTER_LABELS, probeEfforts, probeModels } from '../../lib/agentCaps';
import { PA_PROJECT_ID, isVirtualProject, taskTitle } from '../../lib/format';
import { ErrorLine, Field, QueryNote, usePipeline } from './shared';

export interface Target {
  kind: '' | 'task' | 'hebi8' | 'spawn' | 'topic';
  id: string;
  spawn?: BusSpawnOptions;
  tags?: string;
}

export function targetDraft(mailbox = '', spawn?: BusSpawnOptions, topic = false): Target {
  if (topic) return { kind: 'topic', id: mailbox };
  if (mailbox.startsWith('spawn:')) return { kind: 'spawn', id: mailbox.slice(6), spawn, tags: spawn?.tags?.join(', ') };
  return mailbox ? { kind: 'task', id: mailbox.replace(/^task:/, '') } : { kind: '', id: '' };
}

export function targetId(target: Target) {
  const id = target.id.trim();
  if (!id) return '';
  if (target.kind === 'topic') return id;
  return (target.kind === 'spawn' ? 'spawn:' : 'task:') + id;
}

export function spawnOptions(target: Target) {
  if (target.kind !== 'spawn') return;
  const { machineId, adapter, model, effort, title } = target.spawn ?? {};
  const tags = [...new Set((target.tags ?? '').split(/[,，]/).map((tag) => tag.trim()).filter(Boolean))];
  if (!machineId && !adapter && !title?.trim() && !tags.length) return;
  return {
    ...(machineId && { machineId }), ...(adapter && { adapter }), ...(model && { model }), ...(effort && { effort }),
    ...(title?.trim() && { title: title.trim() }), ...(tags.length && { tags }),
  };
}

function canTarget(t: TaskSummary) {
  return !t.archivedAt && t.state !== 'cancelled' && t.projectId !== PA_PROJECT_ID;
}

export function TaskPicker({ value, onChange, label = '既有会话' }: {
  value: string; onChange: (id: string) => void; label?: string;
}) {
  const { boot, view, locked } = usePipeline();
  const [query, setQuery] = useState('');
  const [project, setProject] = useState('');
  const [exact, setExact] = useState<TaskSummary>();
  const [error, setError] = useState('');
  const q = query.trim();
  const latest = useRef(0);
  useEffect(() => () => { latest.current++; }, []);
  const list = useBusQuery([...busScope(boot), 'tasks', project, q], () => api.listAllTasks({
    q, projectId: project, excludeProject: PA_PROJECT_ID, archived: 'active', limit: 200,
  }), view === 'listeners' && !locked, false);
  const projects = boot.projects.filter((p) => !p.archived && p.projectId !== PA_PROJECT_ID);
  const known = new Map(boot.activeTasks.map((t) => [t.taskId, t]));
  for (const task of list.data ?? []) known.set(task.taskId, task);
  if (exact) known.set(exact.taskId, exact);
  const results = [...known.values()].filter((t) => canTarget(t) && (!project || t.projectId === project) &&
    (!q || t.taskId.toLowerCase().includes(q.toLowerCase()) || list.data?.includes(t)));
  const describe = (task: TaskSummary) => {
    const parent = task.parentTaskId && known.get(task.parentTaskId);
    return [projects.find((p) => p.projectId === task.projectId)?.displayName ?? task.projectId,
      parent ? taskTitle(parent) : task.parentTaskId, taskTitle(task), task.taskId].filter(Boolean).join(' / ');
  };
  const lookup = async () => {
    const pass = ++latest.current;
    try {
      const { task } = await api.getTaskTimeline(q);
      if (latest.current !== pass) return;
      if (!canTarget(task) || (project && task.projectId !== project)) return setError('该会话不可用');
      setExact(task);
      onChange(task.taskId);
    } catch {
      if (latest.current === pass) setError('未找到可用会话，请核对完整 ID');
    }
  };
  return <>
    <Field label="项目范围">
      <ChoiceMenu label="项目范围" value={project} options={[{ id: '', label: '全部项目' },
        ...projects.map((p) => ({ id: p.projectId, label: p.displayName }))]}
        onChange={(id) => { latest.current++; setProject(id); onChange(''); setError(''); }} />
    </Field>
    <Field label="搜索会话">
      <input type="search" aria-label="搜索会话" value={query} placeholder="标题或 ID" onChange={(e) => {
        latest.current++; setQuery(e.target.value); setError(''); onChange('');
      }} />
    </Field>
    <Field label={label} wide>
      <ChoiceMenu value={value} label={label} options={[{ id: '', label: '选择会话' },
        ...results.map((t) => ({ id: t.taskId, label: describe(t) }))]}
        onChange={(id) => { latest.current++; setError(''); onChange(id); }} />
      {q && !results.some((t) => t.taskId === q) &&
        <button type="button" className="btn" onClick={() => void lookup()}>按完整 ID 核对</button>}
      {value && <span className="pipe-note">{known.has(value) ? describe(known.get(value)!) : value}</span>}
      <QueryNote query={list} label="会话" />
      <ErrorLine error={error} />
    </Field>
  </>;
}

function sessionAdapters(m: MachineView) {
  return SessionAdapterValues.filter((id) => {
    const probe = m.agents?.find((p) => p.adapter === id);
    return probe ? probe.enabled && probe.state === 'ready' : m.adapters?.includes(id);
  });
}

function SpawnConfig({ value, onChange }: { value: Target; onChange: (v: Target) => void }) {
  const { boot } = usePipeline();
  const machines = boot.machines.filter((m) => m.transportMode !== 'ssh_outbound'
    && !(m.capabilities.length === 1 && m.capabilities.includes('deploy-node')) && sessionAdapters(m).length);
  const config = value.spawn ?? {};
  const choices = config.machineId ? machines.filter((m) => m.machineId === config.machineId) : machines;
  const adapters = [...new Set(choices.flatMap(sessionAdapters))];
  const probes = choices.flatMap((m) => m.agents ?? [])
    .filter((p) => p.adapter === config.adapter && p.enabled && p.state === 'ready');
  const defaults = { id: '', label: '项目默认' };
  const options = (values: string[]) => [defaults, ...[...new Set(values)].map((id) => ({ id, label: id }))];
  const update = (patch: Partial<BusSpawnOptions>) => onChange({ ...value, spawn: { ...config, ...patch } });
  return <>
    <Field label="执行机器">
      <ChoiceMenu label="执行机器" value={config.machineId ?? ''} options={[defaults,
        ...machines.map((m) => ({ id: m.machineId, label: m.displayAlias || m.displayName }))]}
        onChange={(id) => update({ machineId: id || undefined, adapter: undefined, model: undefined, effort: undefined })} />
    </Field>
    <Field label="Agent">
      <ChoiceMenu label="Agent" value={config.adapter ?? ''} options={[{ id: '' as const, label: '项目默认' },
        ...adapters.map((id) => ({ id, label: ADAPTER_LABELS[id] }))]}
        onChange={(id) => update({ adapter: id || undefined, model: undefined, effort: undefined })} />
    </Field>
    <Field label="模型">
      <ChoiceMenu label="模型" value={config.model ?? ''} options={options(probes.flatMap((p) => probeModels(p, p.adapter)))}
        onChange={(id) => update({ model: id || undefined })} />
    </Field>
    <Field label="思考深度">
      <ChoiceMenu label="思考深度" value={config.effort ?? ''} options={options(probes.flatMap((p) => probeEfforts(p)))}
        onChange={(id) => update({ effort: id || undefined })} />
    </Field>
    <Field label="线程标题"><input aria-label="线程标题" value={config.title ?? ''} onChange={(e) => update({ title: e.target.value })} /></Field>
    <Field label="标签"><input aria-label="标签" placeholder="逗号分隔" value={value.tags ?? ''}
      onChange={(e) => onChange({ ...value, tags: e.target.value })} /></Field>
  </>;
}

const kinds = [
  { id: '', label: '选择目标' }, { id: 'hebi8', label: 'Hebi8 主线' }, { id: 'task', label: '既有会话' },
  { id: 'spawn', label: '自动新建项目线程' }, { id: 'topic', label: '发布到主题' },
] as const;

export function WakeTarget({ value, onChange, schedule, subscription }: {
  value: Target; onChange: (v: Target) => void; schedule?: boolean; subscription?: boolean;
}) {
  const { boot, locked } = usePipeline();
  const qc = useQueryClient();
  const [error, setError] = useState('');
  const request = useRef(0);
  useEffect(() => () => { request.current++; }, []);
  const projects = boot.projects.filter((p) => !p.archived && !isVirtualProject(p.projectId));
  const choose = async (kind: Target['kind']) => {
    if (locked) return;
    const pass = ++request.current;
    setError('');
    onChange({ kind, id: '' });
    if (kind !== 'hebi8') return;
    try {
      // This GET can create the singleton. Never attach a polling observer.
      const main = qc.getQueryData<Hebi8MainResponse>(['hebi8-main']) ?? await qc.ensureQueryData<Hebi8MainResponse>({
        queryKey: [...busScope(boot), 'hebi8-main'], queryFn: api.getHebi8Main, retry: false, networkMode: 'always',
      });
      if (request.current === pass) onChange({ kind, id: main.task.taskId });
    } catch (e) {
      if (request.current === pass) setError(errMsg(e));
    }
  };
  return <>
    <Field label="唤醒目标" wide>
      <ChoiceMenu label="唤醒目标" value={value.kind} options={kinds.filter((k) => schedule || k.id !== 'topic')}
        onChange={(kind) => void choose(kind)} />
      {value.kind === 'hebi8' && value.id && <span className="mono">task:{value.id}</span>}
      <ErrorLine error={error} />
    </Field>
    {value.kind === 'task' && <TaskPicker value={value.id} onChange={(id) => onChange({ kind: 'task', id })} />}
    {value.kind === 'topic' && <Field label="主题 ID" wide>
      <input aria-label="主题 ID" value={value.id} onChange={(e) => onChange({ kind: 'topic', id: e.target.value })} />
      <div className="pipe-note">发布到主题后由订阅策略决定是否唤醒。</div>
    </Field>}
    {value.kind === 'spawn' && <>
      <Field label="目标项目" wide>
        <ChoiceMenu label="目标项目" value={value.id} options={[{ id: '', label: '选择项目' },
          ...projects.map((p) => ({ id: p.projectId, label: p.displayName }))]}
          onChange={(id) => onChange({ kind: 'spawn', id })} />
        <span className="pipe-note">每条命中会新建一个顶层线程</span>
      </Field>
      {!subscription && <SpawnConfig value={value} onChange={onChange} />}
    </>}
  </>;
}
