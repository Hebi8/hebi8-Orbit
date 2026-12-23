import { useState } from 'react';
import type { UseQueryResult } from '@tanstack/react-query';
import { X } from 'lucide-react';
import { ChoiceMenu } from '../../components/ChoiceMenu';
import type { WorkspacePresenceStatus } from '../../generated/protocol';
import { api } from '../../lib/api';
import type { WakeGate } from '../../lib/bus';
import { buildMilestoneWakeGateFacts } from '../../session/milestonePreset';
import { toast } from '../../store/useWorkbenchStore';
import { AddButton, Confirm, CopyValue, Disclosure, Editor, ErrorLine, Field, QueryNote, Section,
  SpawnInfo, Timestamp, matches, presenceLabels, priorities, useAction, usePipeline } from './shared';
import { gateStates, targetName } from './projection';
import { TaskPicker, WakeTarget, spawnOptions, targetDraft, targetId } from './WakeTarget';

const presets = [
  { id: 'custom', label: '自定义事实' },
  { id: 'task', label: '执行成功' },
  { id: 'review', label: '审查通过' },
  { id: 'milestone', label: '只在里程碑唤醒' },
] as const;

export function CancelGate({ id }: { id: string }) {
  const action = useAction('gate:' + id);
  return <>
    <Confirm label="取消唤醒规则" confirm="确认取消" disabled={action.disabled} onConfirm={() => {
      void action.run(() => api.deleteBusGate(id), (gate) => {
        if (gate.state === 'cancelled') toast('唤醒规则已取消');
        if (gate.state === 'triggered') toast('唤醒规则已触发，无法取消');
      });
    }} />
    <ErrorLine error={action.error} phase={action.phase} />
  </>;
}

function GateForm({ source, close }: { source?: WakeGate; close: () => void }) {
  const [title, setTitle] = useState(source?.title ?? '');
  const [prompt, setPrompt] = useState(source?.wake_prompt ?? '');
  const [facts, setFacts] = useState(source?.required_facts ?? []);
  const [preset, setPreset] = useState<typeof presets[number]['id']>(
    source?.meta?.milestone_preset ? 'milestone' : 'custom',
  );
  const [fact, setFact] = useState('');
  const [milestoneWithReview, setMilestoneWithReview] = useState(true);
  const [suppressSingleReturn, setSuppressSingleReturn] = useState(
    Boolean(source?.meta?.suppress_single_return ?? source?.meta?.milestone_preset),
  );
  const [excluded, setExcluded] = useState<WorkspacePresenceStatus[]>(source?.not_during_presence ?? []);
  const [target, setTarget] = useState(() => targetDraft(source?.target_mailbox, source?.meta?.spawn));
  const [priority, setPriority] = useState(source?.meta?.priority ?? 'normal');
  const action = useAction();
  const addFact = () => {
    const value = fact.trim();
    if (!value) return action.setError(preset === 'custom' ? '请输入事实' : '请选择会话');
    if (preset === 'milestone') {
      const additions = buildMilestoneWakeGateFacts(value, milestoneWithReview);
      setFacts([...new Set([...facts, ...additions])]);
      setSuppressSingleReturn(true);
      setFact('');
      action.setError('');
      return;
    }
    const key = preset === 'task' ? `task:${value}=succeeded` : preset === 'review' ? `review:${value}=approved` : value;
    setFacts([...new Set([...facts, key])]);
    setFact('');
    action.setError('');
  };
  const submit = () => {
    if (fact.trim()) return action.setError('请先添加正在编辑的事实');
    if (!facts.length) return action.setError('请至少添加一个条件');
    if (!targetId(target)) return action.setError('请选择直达目标');
    if (!prompt.trim()) return action.setError('请填写唤醒提示');
    const spawn = spawnOptions(target);
    void action.run(() => api.createBusGate({
      title: title.trim(), required_facts: facts, target_mailbox: targetId(target), wake_prompt: prompt.trim(),
      not_during_presence: excluded,
      meta: {
        priority,
        ...(spawn && { spawn }),
        ...(suppressSingleReturn && { suppress_single_return: true, milestone_preset: true }),
      },
    }), close);
  };
  return <Editor title="新建唤醒规则" action={action} onSubmit={submit} onCancel={close} save="创建唤醒规则">
    <Field label="标题（可选）" wide>
      <input aria-label="唤醒规则标题" value={title} onChange={(e) => setTitle(e.target.value)} />
    </Field>
    <Field label="全部条件均须满足" wide>
      <div className="pipe-inline">
        {facts.map((f) => <button type="button" className="btn pipe-chip" key={f} aria-label={`移除 ${f}`}
          onClick={() => setFacts(facts.filter((v) => v !== f))}>{f}<X size={12} /></button>)}
      </div>
      <ChoiceMenu
        label="条件预设"
        value={preset}
        options={presets}
        onChange={(id) => {
          setPreset(id);
          setFact('');
          if (id === 'milestone') setSuppressSingleReturn(true);
        }}
      />
    </Field>
    {preset === 'custom' ? <Field label="自定义事实" wide>
      <input aria-label="自定义事实" value={fact} placeholder="ci:build=passed" onChange={(e) => setFact(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === 'Enter') { e.preventDefault(); addFact(); }
        }} />
    </Field> : <TaskPicker label={preset === 'review' ? '被审查会话' : preset === 'milestone' ? '里程碑关联会话' : '执行会话'} value={fact} onChange={setFact} />}
    {preset === 'milestone' && (
      <div className="pipe-inline pipe-wide">
        <label className="chk">
          <input
            type="checkbox"
            checked={milestoneWithReview}
            onChange={(e) => setMilestoneWithReview(e.target.checked)}
          />
          同时要求审查通过（review:approved）
        </label>
      </div>
    )}
    <div className="pipe-inline pipe-wide">
      <button className="btn" type="button" onClick={addFact}>添加条件</button>
      <span className="pipe-note">只接收新信号。已有的事实可到「运行记录 → 条件与协作进度」手动满足。</span>
    </div>
    <div className="pipe-inline pipe-wide">
      <label className="chk">
        <input
          type="checkbox"
          checked={suppressSingleReturn}
          onChange={(e) => setSuppressSingleReturn(e.target.checked)}
        />
        关闭同一目标重复的单条回传（普通进度只入流，保留紧急与审批通道，不启用定时轮询）
      </label>
    </div>
    <Field label="以下状态暂缓放行" wide>
      <div className="pipe-inline">
        {(['sleeping', 'focus', 'away'] as const).map((id) => <button type="button" key={id}
          className="btn" aria-pressed={excluded.includes(id)}
          onClick={() => setExcluded(excluded.includes(id) ? excluded.filter((v) => v !== id) : [...excluded, id])}>
          {presenceLabels[id]}
        </button>)}
      </div>
    </Field>
    <WakeTarget value={target} onChange={setTarget} />
    <Field label="唤醒提示" wide>
      <textarea aria-label="唤醒提示" rows={3} value={prompt} onChange={(e) => setPrompt(e.target.value)} />
    </Field>
    <Field label="优先级"><ChoiceMenu label="优先级" value={priority} options={priorities} onChange={setPriority} /></Field>
  </Editor>;
}

export function Gates({ query, filter, jumpToGate }: {
  query: UseQueryResult<{ gates: WakeGate[] }>; filter: string; jumpToGate: (id: string) => void;
}) {
  const { boot, sample, locked } = usePipeline();
  const [draft, setDraft] = useState<WakeGate | 'new'>();
  const gates = query.data?.gates.filter((g) => matches(filter, g.title, g.gate_id, g.state, gateStates[g.state], g.target_mailbox, targetName(boot, g.target_mailbox, sample), ...g.required_facts));
  return (
    <Section title="条件唤醒" actions={
      <AddButton label="新建唤醒规则" open={!!draft} onClick={() => setDraft(draft ? undefined : 'new')} />
    }>
      {draft && <GateForm key={draft === 'new' ? draft : draft.gate_id} source={draft === 'new' ? undefined : draft}
        close={() => setDraft(undefined)} />}
      <QueryNote query={query} label="唤醒规则" />
      {gates?.length === 0 && <p className="pipe-note">暂无匹配的唤醒规则</p>}
      {gates?.map((g) => {
        const excluded = g.not_during_presence?.map((id) => presenceLabels[id]).join('、');
        const done = g.required_facts.filter((f) => Object.hasOwn(g.satisfied_facts, f)).length;
        return (
          <Disclosure key={g.gate_id} label={g.title} title={`${g.title} → ${targetName(boot, g.target_mailbox, sample)}`}
            sub={<>{excluded ? `${excluded}时暂缓` : '不限状态'}{g.meta?.suppress_single_return ? ' · 合并回传' : ''} · {new Date(g.created_at).toLocaleString('zh-CN')}</>}
            value={`${done}/${g.required_facts.length} · ${gateStates[g.state] ?? g.state}`}
            actions={g.state === 'armed' && <CancelGate id={g.gate_id} />}>
            <CopyValue label="复制唤醒规则 ID" value={g.gate_id} />
            <p className="mono">{g.required_facts.join(' ∧ ')}</p>
            <p className="pipe-prose">{g.wake_prompt}</p>
            <div className="pipe-sub">{g.target_mailbox} · {g.meta?.priority ?? 'normal'}{g.meta?.suppress_single_return ? ' · 关闭重复单条回传' : ''} · 创建于 <Timestamp ms={g.created_at} /></div>
            {g.meta?.spawn && <SpawnInfo config={g.meta.spawn} />}
            <div className="pipe-inline">
              {sample?.wakeGates.some((row) => row.gateId === g.gate_id) &&
                <button className="btn" type="button" onClick={() => jumpToGate(g.gate_id)}>查看条件进度 →</button>}
              <button className="btn" type="button" disabled={locked || !!draft}
                title={draft ? '请先保存或取消当前规则草稿' : undefined} onClick={() => setDraft(g)}>复制为新草稿</button>
            </div>
          </Disclosure>
        );
      })}
    </Section>
  );
}
