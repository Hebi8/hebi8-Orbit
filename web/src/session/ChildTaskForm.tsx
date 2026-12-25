import { useState } from 'react';
import { useQueries } from '@tanstack/react-query';
import { ChoiceMenu } from '../components/ChoiceMenu';
import type {
  BootstrapResponse, BusReviewGateView, ChildTaskView, ReviewGateSpec, SessionAdapter, TaskSummary,
} from '../generated/protocol';
import { useSpawnChild } from '../hooks/queries';
import { ADAPTER_LABELS, findAgentProbe, probeEfforts, probeModels, sessionAdapters } from '../lib/agentCaps';
import { loadComposerPrefs, pickRememberedAdapter, pickRememberedRuntime } from '../lib/composerPrefs';
import { api, errMsg } from '../lib/api';
import { cleanMachineName, isVirtualProject, taskTitle } from '../lib/format';
import { useImeGuard } from '../lib/ime';
import { buildSiblingMilestoneBatchPreset } from './milestonePreset';

function usePredecessors(parentId: string, siblings: ChildTaskView[], gates: BusReviewGateView[] | undefined) {
  const eligible = siblings.filter((child) =>
    gates && child.parentTaskId === parentId && !child.archivedAt &&
    child.state !== 'failed' && child.state !== 'cancelled' &&
    !gates.some((g) => g.workerTaskId === child.taskId && g.state === 'escalated'));
  // An idle in_review task can mean either success or needs_verification.
  // Read just the latest business turn while editing, and cache only its state.
  const ambiguous = eligible.filter((child) => child.state === 'in_review' && !child.activeAttemptId);
  const checks = useQueries({
    queries: ambiguous.map(({ taskId, version }) => ({
      queryKey: ['child-attempt-state', taskId, version],
      queryFn: () => api.getLatestAttemptState(taskId),
      staleTime: Infinity,
    })),
  });
  return eligible.filter((child) => {
    const index = ambiguous.indexOf(child);
    return index === -1 || checks[index].data === 'succeeded';
  });
}

function Choice<T extends string>({ label, value, options, onChange }: {
  label: string;
  value: T;
  options: { id: T; label: string }[];
  onChange: (value: T) => void;
}) {
  return <div className="child-choice">
    <span>{label}</span>
    <ChoiceMenu label={label} value={value} options={options} align="right" onChange={onChange} />
  </div>;
}

const agents = (adapters: SessionAdapter[]) => adapters.map((id) => ({ id, label: ADAPTER_LABELS[id] }));
const options = (values: string[]) => [{ id: '', label: '默认' }, ...values.map((id) => ({ id, label: id }))];
const rounds = ['1', '2', '3'].map((id) => ({ id, label: id + ' 轮' }));

export function ChildTaskForm({ boot, parent, siblings, gates, readOnly, onClose }: {
  boot: BootstrapResponse;
  parent: TaskSummary;
  siblings: ChildTaskView[];
  gates?: BusReviewGateView[];
  readOnly: boolean;
  onClose: () => void;
}) {
  const spawn = useSpawnChild(parent.taskId);
  const ime = useImeGuard();
  const [goal, setGoal] = useState('');
  const [projectId, setProjectId] = useState(parent.projectId);
  const [machineId, setMachineId] = useState('');
  const [worker, setWorker] = useState<SessionAdapter>();
  const [afterTaskId, setAfterTaskId] = useState('');
  const [gate, setGate] = useState<ReviewGateSpec>();
  const [milestoneOnly, setMilestoneOnly] = useState(false);
  const [milestoneGroup, setMilestoneGroup] = useState('');
  const projects = boot.projects.filter((p) => !p.archived &&
    (p.projectId === parent.projectId || !isVirtualProject(p.projectId)));
  const project = projects.find((p) => p.projectId === projectId);
  const locations = project?.parts?.flatMap((p) => p.locations) ?? [];
  const machines = boot.machines.filter((m) =>
    m.status === 'online' && m.transportMode !== 'ssh_outbound' &&
    !(m.capabilities.length === 1 && m.capabilities.includes('deploy-node')) && sessionAdapters(m).length &&
    (!locations.length || locations.some((loc) => loc.machineId === m.machineId)));
  const defaultMachine = locations.find((loc) => loc.isDefault)?.machineId ??
    project?.anchors[project.defaultCapability]?.machine;
  const machine = machineId ? machines.find((m) => m.machineId === machineId)
    : machines.find((m) => m.machineId === defaultMachine) ?? machines[0];
  const adapters = machine ? sessionAdapters(machine) : [];
  const prefs = loadComposerPrefs();
  const adapter = pickRememberedAdapter(prefs, adapters, worker, project?.defaultAdapter) || adapters[0];
  const workerProbe = findAgentProbe(machines, machine?.machineId, adapter);
  const workerRuntime = pickRememberedRuntime(prefs, adapter ?? '', workerProbe);
  const reviewers = [...new Set(machines.flatMap(sessionAdapters))];
  const reviewer = gate?.adapter ?? adapter;
  const probe = findAgentProbe(machines, undefined, reviewer);
  const predecessors = usePredecessors(parent.taskId, siblings, gates);
  const predecessor = predecessors.find((c) => c.taskId === afterTaskId);
  const activeBarrierGroups = (() => {
    const byGroup = new Map<string, ChildTaskView[]>();
    for (const s of siblings) {
      if (s.archivedAt || s.settlePolicy !== 'barrier' || !s.barrierGroup?.trim()) continue;
      const g = s.barrierGroup.trim();
      const list = byGroup.get(g);
      if (list) list.push(s);
      else byGroup.set(g, [s]);
    }
    const eligible: string[] = [];
    for (const [g, members] of byGroup) {
      const hasFailedOrEscalated = members.some((s) =>
        s.state === 'failed' ||
        s.state === 'cancelled' ||
        gates?.some((rg) => rg.workerTaskId === s.taskId && rg.state === 'escalated'));
      if (hasFailedOrEscalated) continue;
      const hasInFlight = members.some((s) =>
        Boolean(s.activeAttemptId) ||
        s.state === 'queued' ||
        s.state === 'running' ||
        s.state === 'waiting_approval' ||
        s.state === 'waiting_resource' ||
        gates?.some((rg) => rg.workerTaskId === s.taskId &&
          (rg.state === 'active' || rg.state === 'in_review' || rg.state === 'revising')));
      if (hasInFlight) eligible.push(g);
    }
    return eligible;
  })();
  const locked = readOnly || spawn.isPending;
  const disabled = locked || !goal.trim() || !project || !machine || !adapters.includes(adapter) ||
    !!(gate && !reviewers.some((id) => id === reviewer)) || (!!afterTaskId && !predecessor);
  const resetAgent = (next?: SessionAdapter) => {
    setWorker(next);
    if (gate && (!next || !gate.adapter)) setGate({ maxRounds: gate.maxRounds, rubric: gate.rubric });
  };

  return <form className="child-form" aria-label="新建协作子会话" {...ime.compositionProps}
    onKeyDownCapture={(e) => {
      if (!ime.isImeEnter(e)) return;
      if (e.key === 'Enter' && !e.nativeEvent.isComposing) e.preventDefault();
      e.stopPropagation();
    }}
    onSubmit={(e) => {
      e.preventDefault();
      if (disabled) return;
      const milestonePreset = milestoneOnly
        ? buildSiblingMilestoneBatchPreset(milestoneGroup.trim())
        : undefined;
      const childCfg: Record<string, string> = {};
      if (workerRuntime.model) childCfg.model = workerRuntime.model;
      if (workerRuntime.effort) childCfg.thought_level = workerRuntime.effort;
      spawn.mutate({
        goal: goal.trim(), projectId, machineId: machine.machineId, adapter,
        ...(Object.keys(childCfg).length > 0 && { config: childCfg }),
        ...(afterTaskId && { afterTaskId }),
        ...(milestonePreset && milestonePreset),
        ...(gate && { reviewGate: {
          adapter: reviewer, maxRounds: gate.maxRounds,
          ...(gate.model && { model: gate.model }), ...(gate.effort && { effort: gate.effort }),
          ...(gate.rubric?.trim() && { rubric: gate.rubric.trim() }),
        } }),
      }, { onSuccess: onClose });
    }}>
    <fieldset disabled={locked}>
      <textarea className="field" rows={3} required autoFocus aria-label="子会话目标"
        placeholder="要完成的目标…" value={goal} onChange={(e) => setGoal(e.target.value)} />
      <Choice label="项目" value={projectId} options={projects.map((p) => ({ id: p.projectId, label: p.displayName }))}
        onChange={(id) => { setProjectId(id); setMachineId(''); resetAgent(); }} />
      {!!machines.length && <Choice label="执行机器" value={machine?.machineId ?? ''}
        options={machines.map((m) => ({ id: m.machineId, label: m.displayAlias || cleanMachineName(m) }))}
        onChange={(id) => { setMachineId(id); resetAgent(); }} />}
      {adapters.length ? <Choice label="Agent" value={adapter} options={agents(adapters)} onChange={resetAgent} />
        : <p className="muted">当前项目没有可用的执行 Agent</p>}
      {!!siblings.length && <Choice label="前置会话" value={afterTaskId}
        options={[{ id: '', label: '无前置' }, ...predecessors.map((c) => ({ id: c.taskId, label: taskTitle(c) }))]}
        onChange={setAfterTaskId} />}
      {afterTaskId && !predecessor && <p className="warn-t">前置会话暂不可用，请重新选择</p>}
      {predecessor && predecessor.projectId !== projectId && <p className="muted">跨项目仅传递上下文</p>}
      <label className="child-review-toggle">
        <input type="checkbox" checked={!!gate} onChange={(e) => setGate(e.target.checked ? { maxRounds: 2 } : undefined)} />
        启用审查门
      </label>
      {gate && reviewer && <div className="child-gate">
        <Choice label="审查 Agent" value={gate.adapter ?? ''}
          options={[{ id: '', label: '跟随 · ' + ADAPTER_LABELS[adapter] }, ...agents(reviewers)]}
          onChange={(id) => setGate({ adapter: id || undefined, maxRounds: gate.maxRounds, rubric: gate.rubric })} />
        <Choice label="审查模型" value={gate.model ?? ''} options={options(probeModels(probe, reviewer))}
          onChange={(model) => setGate({ ...gate, model })} />
        <Choice label="思考深度" value={gate.effort ?? ''} options={options(probeEfforts(probe))}
          onChange={(effort) => setGate({ ...gate, effort })} />
        <Choice label="最多轮数" value={String(gate.maxRounds)} options={rounds}
          onChange={(value) => setGate({ ...gate, maxRounds: Number(value) })} />
        <textarea className="field" rows={2} placeholder="审查标准（可选）" aria-label="审查标准"
          value={gate.rubric ?? ''} onChange={(e) => setGate({ ...gate, rubric: e.target.value })} />
      </div>}
      <label className="child-milestone-toggle">
        <input type="checkbox" checked={milestoneOnly} onChange={(e) => setMilestoneOnly(e.target.checked)} />
        只在里程碑唤醒（同批屏障汇总）
      </label>
      {milestoneOnly && <div className="child-gate">
        <input type="text" className="field" placeholder="批次组标识（留空新建独立批次）" aria-label="里程碑批次组"
          value={milestoneGroup} onChange={(e) => setMilestoneGroup(e.target.value)} />
        {activeBarrierGroups.length > 0 && <div className="context-actions" aria-label="可加入的进行中批次">
          {activeBarrierGroups.map((g) => (
            <button key={g} type="button" className="btn ghost sm" onClick={() => setMilestoneGroup(g)}>
              加入 {g}
            </button>
          ))}
        </div>}
      </div>}
    </fieldset>
    {spawn.isError && <p className="bad-t" role="alert">{errMsg(spawn.error)}</p>}
    <div className="context-actions">
      <button type="submit" className="btn pri sm" disabled={disabled}>{spawn.isPending ? '创建中…' : '创建子会话'}</button>
      <button type="button" className="btn ghost sm" disabled={spawn.isPending} onClick={onClose}>取消</button>
    </div>
  </form>;
}
