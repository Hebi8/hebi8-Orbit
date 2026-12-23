import { useEffect, useState } from 'react';
import { Check, Minus } from 'lucide-react';
import type { BusWakeGateView } from '../../generated/protocol';
import { api } from '../../lib/api';
import { toast } from '../../store/useWorkbenchStore';
import { CancelGate } from './Gates';
import { CopyValue, Disclosure, ErrorLine, Section, Timestamp, matches, presenceLabels, useAction, usePipeline } from './shared';
import { gateStates, targetName, TaskLink, type ProjectionProps } from './projection';

function Signal({ fact, gates }: { fact: string; gates: BusWakeGateView[] }) {
  const [evidence, setEvidence] = useState('');
  const action = useAction('signal:' + fact);
  // A repeated fact also updates evidence on an armed gate where it was already present.
  const affected = gates.filter((g) => g.state === 'armed' && g.requiredFacts.includes(fact));
  const send = () => {
    if (Array.from(evidence).length > 500) return action.setError('证据最多 500 字');
    void action.run(() => api.signalBusGate({ fact, evidence: evidence.trim() || undefined }), (result) => {
      toast(`已更新 ${result.updated} 条规则 · 触发 ${result.triggered.length} 条`);
    });
  };
  return <div className="pipe-signal">
    <details>
      <summary>影响 {affected.length} 条规则 · 核对目标与证据</summary>
      {affected.map((g) => <p key={g.gateId}>{g.title} → <span className="mono">{g.targetMailbox}</span></p>)}
      <textarea aria-label="手动满足证据" placeholder="证据（可选，最多 500 字）" value={evidence} rows={2}
        disabled={action.disabled} onChange={(e) => setEvidence(e.target.value)} />
    </details>
    <button type="button" className="btn" disabled={action.disabled} onClick={send}>手动满足条件</button>
    <ErrorLine error={action.error} phase={action.phase} />
  </div>;
}

function GateStatus({ gate, sample, jump, onJumped }: {
  gate: BusWakeGateView; sample: ProjectionProps['sample']; jump: boolean; onJumped: () => void;
}) {
  const { view, boot } = usePipeline();
  const [open, setOpen] = useState(false);
  const id = 'pipe-gate-' + gate.gateId;
  useEffect(() => {
    if (!jump || view !== 'runs') return;
    setOpen(true);
    const el = document.getElementById(id);
    el?.scrollIntoView({ block: 'start' });
    el?.querySelector<HTMLButtonElement>('.pipe-disclosure')?.focus({ preventScroll: true });
    onJumped();
  }, [jump, id, onJumped, view]);
  const has = (fact: string) => Object.prototype.hasOwnProperty.call(gate.satisfiedFacts, fact);
  const count = gate.requiredFacts.filter(has).length;
  const state = sample.presence.status;
  const waiting = gate.state === 'armed' && count === gate.requiredFacts.length && gate.notDuringPresence.includes(state);
  return (
    <div id={id}>
      <Disclosure label={gate.title} title={gate.title} sub={targetName(boot, gate.targetMailbox, sample)}
        value={`${count}/${gate.requiredFacts.length} · ${gateStates[gate.state] ?? gate.state}`} open={open} onToggle={setOpen}
        actions={gate.state === 'armed' && <CancelGate id={gate.gateId} />}>
        <div className="pipe-inline">
          <CopyValue label="复制规则 ID" value={gate.gateId} />
          <span className="mono">{gate.targetMailbox}</span>
          {gate.triggeredAt && <span>触发于 <Timestamp ms={gate.triggeredAt} /></span>}
        </div>
        {gate.requiredFacts.map((fact) => (
          <div className="pipe-fact" key={fact}>
            {has(fact) ? <details>
              <summary><Check size={13} /> <span className="mono">{fact}</span> · 已满足</summary>
              <p className="pipe-prose">证据 · {gate.satisfiedFacts[fact] || '—'}</p>
            </details> : <>
              <div><Minus size={13} /> <span className="mono">{fact}</span> · 未满足</div>
              {gate.state === 'armed' && <Signal fact={fact} gates={sample.wakeGates} />}
            </>}
          </div>
        ))}
      </Disclosure>
      {waiting && <p className="pipe-note pipe-indent">全部条件已满足 · 等待离开{presenceLabels[state]}状态后放行</p>}
      {gate.state === 'triggered' && !gate.busDelivered && <p className="pipe-note pipe-indent">条件已满足 · 等待投递</p>}
    </div>
  );
}

export function Relations({ sample, filter, jump, onJumped }: ProjectionProps & { jump: string; onJumped: () => void }) {
  const { boot } = usePipeline();
  const task = (id: string) => <TaskLink id={id} sample={sample} />;
  const name = (id?: string) => id ? targetName(boot, 'task:' + id, sample) : '';
  const reviewNames: Record<string, string> = { active: '等待审查', in_review: '审查中', revising: '修订中', approved: '已通过', escalated: '需要介入' };
  const edgeNames: Record<string, string> = { delegation: '任务委派', pipeline: '按顺序执行', root_return: '向主线回传', review: '交叉审查' };
  const gates = sample.wakeGates.filter((g) => matches(filter, g.gateId, g.title, g.state, gateStates[g.state],
    g.targetMailbox, targetName(boot, g.targetMailbox, sample), ...g.requiredFacts));
  const reviews = sample.reviewGates.filter((g) => matches(filter, g.parentTaskId, g.workerTaskId,
    g.reviewerTaskId, name(g.workerTaskId), name(g.reviewerTaskId), g.state, reviewNames[g.state], g.lastVerdictSummary));
  const batches = sample.barriers.filter((b) => matches(filter, b.parentTaskId, name(b.parentTaskId), b.barrierGroup,
    ...b.inFlightTaskIds, ...b.inFlightTaskIds.map(name)));
  const edges = sample.wakeupEdges.filter((e) => matches(filter, e.kind, edgeNames[e.kind], e.fromTaskId,
    e.toTaskId, name(e.fromTaskId), name(e.toTaskId), e.policy));
  const hidden = !!filter.trim() && !gates.length && !reviews.length && !batches.length && !edges.length;
  return (
    <Section title="条件与协作进度" id="pipe-armed" hidden={hidden}>
      {sample.wakeGates.map((gate) => <div key={gate.gateId} hidden={!gates.includes(gate)}>
        <GateStatus gate={gate} sample={sample} jump={'gate-' + gate.gateId === jump} onJumped={onJumped} />
      </div>)}
      {!filter && !sample.wakeGates.length && <p className="pipe-note">暂无等待或近期触发的规则</p>}
      {!!reviews.length && <h3>交叉审查</h3>}
      {reviews.map((g) => <div key={g.workerTaskId} className="pipe-relation">
        <div>{task(g.workerTaskId)}{g.reviewerTaskId && <> ↔ {task(g.reviewerTaskId)}</>}</div>
        <span title={g.state}>{g.adapter} · 第 {g.currentRound}/{g.maxRounds} 轮 · {reviewNames[g.state] ?? g.state}</span>
        {g.lastVerdictSummary && <span className="pipe-sub">{g.lastVerdictSummary}</span>}
      </div>)}
      {!!batches.length && <h3>批次汇合</h3>}
      {batches.map((b) => <div key={b.parentTaskId + ':' + b.barrierGroup} className="pipe-relation">
        <div>{task(b.parentTaskId)} / {b.barrierGroup}</div>
        <span>{b.totalCount - b.inFlightCount}/{b.totalCount} · {b.shortCircuit ? '已提前回传' : b.ready ? '已就绪' : '等待其他会话'}</span>
        {!!b.inFlightTaskIds.length && <span className="pipe-sub">仍在执行
          {b.inFlightTaskIds.map((id) => <span key={id}> · {task(id)}</span>)}
        </span>}
      </div>)}
      {!!edges.length && <h3>唤醒方向</h3>}
      {edges.map((edge) => <div key={edge.edgeId} className="pipe-relation">
        <div>{task(edge.fromTaskId)} {edge.policy === 'bidirectional' ? '↔' : '→'} {task(edge.toTaskId)}</div>
        <span title={edge.kind + ' · ' + edge.policy}>{edgeNames[edge.kind] ?? edge.kind} · {edge.policy === 'bidirectional' ? '双向' : '单向'}</span>
      </div>)}
    </Section>
  );
}
