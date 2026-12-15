import { useEffect, useState } from 'react';
import { Check, Minus } from 'lucide-react';
import type { BusWakeGateView } from '../../generated/protocol';
import { api } from '../../lib/api';
import { toast } from '../../store/useWorkbenchStore';
import { CancelGate } from './Gates';
import { CopyValue, Disclosure, ErrorLine, Section, Timestamp, matches, presenceLabels, useAction, usePipeline } from './shared';
import { TaskLink, type ProjectionProps } from './projection';

function Signal({ fact, gates }: { fact: string; gates: BusWakeGateView[] }) {
  const [evidence, setEvidence] = useState('');
  const action = useAction('signal:' + fact);
  // A repeated fact also updates evidence on an armed gate where it was already present.
  const affected = gates.filter((g) => g.state === 'armed' && g.requiredFacts.includes(fact));
  const send = () => {
    if (Array.from(evidence).length > 500) return action.setError('证据最多 500 字');
    void action.run(() => api.signalBusGate({ fact, evidence: evidence.trim() || undefined }), (result) => {
      toast(`已更新 ${result.updated} 扇门闩 · 触发 ${result.triggered.length} 扇`);
    });
  };
  return <div className="pipe-signal">
    <details>
      <summary>影响 {affected.length} 扇门闩 · 核对目标与证据</summary>
      {affected.map((g) => <p key={g.gateId}>{g.title} → <span className="mono">{g.targetMailbox}</span></p>)}
      <textarea aria-label="手动满足证据" placeholder="证据（可选，最多 500 字）" value={evidence} rows={2}
        disabled={action.disabled} onChange={(e) => setEvidence(e.target.value)} />
    </details>
    <button type="button" className="btn" disabled={action.disabled} onClick={send}>手动满足 (Signal)</button>
    <ErrorLine error={action.error} />
  </div>;
}

function GateStatus({ gate, sample, jump, onJumped }: {
  gate: BusWakeGateView; sample: ProjectionProps['sample']; jump: boolean; onJumped: () => void;
}) {
  const { view } = usePipeline();
  const [open, setOpen] = useState(false);
  const id = 'pipe-gate-' + gate.gateId;
  useEffect(() => {
    if (!jump || view !== 'backplane') return;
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
      <Disclosure label={gate.title} title={gate.title} sub={gate.targetMailbox}
        value={`${count}/${gate.requiredFacts.length} · ${gate.state}`} open={open} onToggle={setOpen}
        actions={gate.state === 'armed' && <CancelGate id={gate.gateId} />}>
        <div className="pipe-inline">
          <CopyValue label="复制门闩 ID" value={gate.gateId} />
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
      {gate.state === 'triggered' && !gate.busDelivered && <p className="pipe-note pipe-indent">已触发 · 等待总线桥接</p>}
    </div>
  );
}

export function Relations({ sample, filter, jump, onJumped }: ProjectionProps & { jump: string; onJumped: () => void }) {
  const task = (id: string) => <TaskLink id={id} sample={sample} />;
  return (
    <Section title="活跃门闩与协作关系" id="pipe-armed">
      {sample.wakeGates.map((gate) => <div key={gate.gateId}
        hidden={!matches(filter, gate.gateId, gate.title, gate.state, gate.targetMailbox, ...gate.requiredFacts)}>
        <GateStatus gate={gate} sample={sample} jump={gate.gateId === jump} onJumped={onJumped} />
      </div>)}
      {!sample.wakeGates.length && <p className="pipe-note">暂无活跃或近期触发的门闩</p>}
      <h3>审查 · ReviewGate</h3>
      {sample.reviewGates.map((g) => matches(filter, g.parentTaskId, g.workerTaskId, g.reviewerTaskId, g.state, g.lastVerdictSummary) &&
        <div key={g.workerTaskId} className="pipe-relation">
          <div>{task(g.workerTaskId)} ↔ {g.reviewerTaskId && task(g.reviewerTaskId)}</div>
          <span className="mono">{g.adapter} · {g.currentRound}/{g.maxRounds} · {g.state}</span>
          {g.lastVerdictSummary && <span className="pipe-sub">{g.lastVerdictSummary}</span>}
        </div>)}
      <h3>汇合 · Barrier</h3>
      {sample.barriers.map((b) => matches(filter, b.parentTaskId, b.barrierGroup, ...b.inFlightTaskIds) &&
        <div key={b.parentTaskId + ':' + b.barrierGroup} className="pipe-relation">
          <div>{task(b.parentTaskId)} / {b.barrierGroup}</div>
          <span className="mono">{b.totalCount - b.inFlightCount}/{b.totalCount} · {b.shortCircuit ? '短路' : '未短路'} · {b.ready ? '已就绪' : '未就绪'}</span>
          {!!b.inFlightTaskIds.length && <span className="pipe-sub">未收敛
            {b.inFlightTaskIds.map((id) => <span key={id}> · {task(id)}</span>)}
          </span>}
        </div>)}
      <h3>唤醒方向 · WakeupEdge</h3>
      {sample.wakeupEdges.map((edge) => matches(filter, edge.kind, edge.fromTaskId, edge.toTaskId, edge.policy) &&
        <div key={edge.edgeId} className="pipe-relation">
          <div>{task(edge.fromTaskId)} {edge.policy === 'bidirectional' ? '↔' : '→'} {task(edge.toTaskId)}</div>
          <span className="mono">{edge.kind} · {edge.policy}</span>
        </div>)}
    </Section>
  );
}
