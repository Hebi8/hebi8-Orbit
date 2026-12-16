import { useId, useRef, useState } from 'react';
import { createPortal } from 'react-dom';
import { BookOpen, X } from 'lucide-react';
import type { Adapter, ContextDecision, RecordContextDecisionRequest, WorkingViewResponse } from '../generated/protocol';
import {
  useContextDecisions, useContextInputs, useRecordContextDecision, useWorkingView, useWorkReadOnly,
} from '../hooks/queries';
import { ADAPTER_LABELS } from '../lib/agentCaps';
import { errMsg } from '../lib/api';
import { confirmDecision, decisionKey, humanQuotes, releaseDecision } from '../lib/continuity';
import { useImeGuard } from '../lib/ime';
import { ContextSection } from './ContextSection';

const changes = { set_focus: '当前目标', preserve: '保留', restrict: '限制', replace: '替换', release: '解除' };
const sections: Record<string, string> = {
  focus_and_why: '当前目标与动机', confirmed_boundaries: '已确认的边界', pure_human_verbatim: '人类原话',
  live_working_set: '实时工作集', outcomes_and_gaps: '近期成果与缺口', entrypoints_and_conditions: '入口与条件',
  h8s_subject_snapshot: '主体快照',
};
const skippedReasons: Record<string, string> = {
  native_hook_active: '由适配器原生注入', already_present: '输入已含主体快照', disabled_by_env: '环境设置已停用',
  unavailable: '暂时无法读取', budget_exhausted: '预算已用尽', budget_too_small: '剩余预算不足',
};

function Budget({ view }: { view: WorkingViewResponse }) {
  const { taskUnits, subjectUnits, totalUnits, maxUnits, subjectSkippedReason } = view;
  return <>
    <div className="view-totals">
      <strong className="mono">{totalUnits} / {maxUnits} units</strong>
      <span>任务 {taskUnits} · 主体 {subjectUnits}</span>
    </div>
    <dl className="view-budget">
      {view.sections.map(({ name, units, budget }) => (
        <div key={name}>
          <dt title={name}>{sections[name] ?? name}</dt>
          <dd>
            <span className="unit-rail" aria-hidden="true">
              <span style={{ width: (budget ? units / budget * 100 : 0) + '%' }} />
            </span>
            <span className="mono">{units} / {budget}</span>
          </dd>
        </div>
      ))}
    </dl>
    {subjectSkippedReason && <p className="muted">主体已跳过 · {skippedReasons[subjectSkippedReason]} <span className="mono">{subjectSkippedReason}</span></p>}
    <pre className="view-rendered">{view.rendered}</pre>
  </>;
}

function RuleText({ decision }: { decision: ContextDecision }) {
  const { scope, effect, change, taskId } = decision;
  return <>
    <div className="rule-key">{changes[change]} · <span className="mono">{decision.ruleId}</span></div>
    <div className="rule-scope">{[!scope.task || scope.task === taskId ? '当前任务' : scope.task, scope.artifact, scope.condition]
      .filter(Boolean).join(' / ')}</div>
    {effect.summary && <p>{effect.summary}</p>}
    {effect.requirement && <p>{effect.requirement}</p>}
    {(effect.action || effect.allowed != null) && <p>{effect.allowed == null ? '' : effect.allowed ? '允许' : '禁止'}{effect.action}</p>}
    {effect.why && <p className="muted">原因 · {effect.why}</p>}
  </>;
}

type Action = 'confirm' | 'release';

function DecisionEditor({ decision, action, current, locked, saving, error, onSubmit, onCancel }: {
  decision: ContextDecision;
  action: Action;
  current?: ContextDecision;
  locked: boolean;
  saving: boolean;
  error: string;
  onSubmit: (req: RecordContextDecisionRequest) => void;
  onCancel: () => void;
}) {
  const confirming = action === 'confirm';
  const releases = !confirming || decision.change === 'release';
  const inputs = useContextInputs(decision.taskId, confirming);
  const quotes = humanQuotes(inputs.data?.inputs ?? []);
  const group = useId();
  const [selected, setSelected] = useState('');
  const [summary, setSummary] = useState('');
  const ime = useImeGuard();
  const quoteKey = (q: typeof quotes[number]) => JSON.stringify([q.inputId, q.partId, q.quote.sha256]);
  const source = quotes.find((q) => quoteKey(q) === selected);
  const disabled = locked || saving || (confirming ? !!selected && !source : !summary.trim());
  return (
    <form className="decision-editor" aria-label={confirming ? '确认决策' : '解除决策'} onSubmit={(e) => {
      e.preventDefault();
      if (disabled) return;
      onSubmit(confirming ? confirmDecision(decision, current, source) : releaseDecision(decision, summary));
    }}>
      {current && <div className="rule-impact">
        <strong>{releases ? '同时解除当前规则' : '将取代当前规则'}</strong>
        <RuleText decision={current} />
      </div>}
      {confirming ? (
        <details className="rule-quotes">
          <summary>{source ? '已选引文' : '选择人类引文（可选）'}</summary>
          {inputs.isPending && <div>正在读取原话…</div>}
          {inputs.isError && <div role="alert">{errMsg(inputs.error)} <button type="button" className="lk" onClick={() => void inputs.refetch()}>重试</button></div>}
          {inputs.isSuccess && !quotes.length && <div>暂无已派发的可信人类片段</div>}
          {!!quotes.length && <label>
            <input type="radio" name={group} checked={!selected} disabled={locked || saving} onChange={() => setSelected('')} />
            仅以本次确认为准
          </label>}
          {quotes.map((q) => <label key={quoteKey(q)}>
            <input type="radio" name={group} checked={selected === quoteKey(q)} disabled={locked || saving}
              onChange={() => setSelected(quoteKey(q))} />
            <span>{q.quote.excerpt}<small>{q.quote.ref} · {q.partId}</small></span>
          </label>)}
        </details>
      ) : (
        <textarea className="field" rows={2} placeholder="解除摘要" aria-label="解除摘要" required
          value={summary} onChange={(e) => setSummary(e.target.value)} disabled={locked || saving} {...ime.compositionProps}
          onKeyDown={(e) => { if (ime.isImeEnter(e)) e.stopPropagation(); }} />
      )}
      {error && <div role="alert" className="bad-t">{error}</div>}
      <div className="context-actions">
        <button type="submit" className="btn pri sm" disabled={disabled}>{confirming ? '确认生效' : '确认解除'}</button>
        <button type="button" className="btn ghost sm" disabled={saving} onClick={onCancel}>取消</button>
      </div>
    </form>
  );
}

interface DecisionProps {
  taskId: string;
  adapter: Adapter;
  hebi8?: boolean;
  displayOnly?: boolean;
}

function DecisionLedger({ taskId, adapter, hebi8 = false, displayOnly }: DecisionProps) {
  const decisions = useContextDecisions(taskId, hebi8);
  const locked = useWorkReadOnly(displayOnly) || decisions.isError;
  const [edit, setEdit] = useState<{ id: string; action: Action }>();
  const dialog = useRef<HTMLDialogElement>(null);
  const [viewOpen, setViewOpen] = useState(false);
  const view = useWorkingView(taskId, adapter, viewOpen);
  const record = useRecordContextDecision(taskId, hebi8, view.refetch);

  if (!decisions.data) return <div className="fsub">{decisions.isError ? '暂时无法读取决策' : '正在读取决策…'}
    {decisions.isError && <button className="lk" type="button" onClick={() => void decisions.refetch()}>重试</button>}
  </div>;
  const { continuity, activeDecisions, unverifiedGaps } = decisions.data;
  const active = activeDecisions.filter((d) => d.authority === 'confirmed_human');
  const gaps = (unverifiedGaps ?? []).filter((d) => d.authority === 'candidate_unverified');
  const start = (id: string, action: Action) => {
    record.reset();
    setEdit({ id, action });
  };
  return <div className="decision-ledger">
    <div className="decision-tier">
      <span className="mono">{continuity.promotedFromTier && continuity.promotedFromTier + ' → '}{continuity.tier}</span>
      {continuity.tier === 'worker' && ' · 原生压缩'}
      {continuity.tier === 'hebi8' && ' · 主线折叠'}
    </div>
    <button className="flink" type="button" onClick={() => {
      setViewOpen(true);
      dialog.current?.showModal();
    }}><BookOpen size={13} /> 查看工作视图</button>
    {decisions.isError && <div role="alert">{errMsg(decisions.error)} <button className="lk" type="button" onClick={() => void decisions.refetch()}>重试</button></div>}
    {!active.length && !gaps.length && <p className="fsub">暂无生效决策或待核实项</p>}
    {[...active, ...gaps].map((d) => {
      const candidate = d.authority === 'candidate_unverified';
      const current = candidate ? active.find((rule) => decisionKey(rule) === decisionKey(d)) : undefined;
      return (
        <article className="decision-rule" key={d.id}>
          {candidate && <div className="rule-gap">[UNVERIFIED GAP] 未生效</div>}
          <RuleText decision={d} />
          {d.quote && <details className="rule-quotes">
            <summary>查看引文</summary>
            <blockquote>{d.quote.excerpt}</blockquote>
            <small>{d.quote.ref} {d.quote.rangeBytes && '[' + d.quote.rangeBytes.join(', ') + ')'}</small>
          </details>}
          {edit?.id === d.id ? (
            <DecisionEditor key={edit.action} action={edit.action} decision={d} current={current}
              locked={locked} saving={record.isPending} error={record.isError ? errMsg(record.error) : ''}
              onSubmit={(req) => record.mutate(req, { onSuccess: () => setEdit(undefined) })}
              onCancel={() => setEdit(undefined)} />
          ) : (
            <div className="context-actions">
              {candidate && <button className="btn pri sm" type="button" disabled={locked || record.isPending}
                onClick={() => start(d.id, 'confirm')}>确认</button>}
              <button className="btn ghost sm" type="button" disabled={locked || record.isPending}
                onClick={() => start(d.id, 'release')}>解除</button>
            </div>
          )}
        </article>
      );
    })}
    {createPortal(<dialog className="working-view" aria-label="工作视图" ref={dialog} onClose={() => setViewOpen(false)}
      onKeyDown={(e) => e.stopPropagation()} onClick={(e) => { if (e.target === e.currentTarget) dialog.current?.close(); }}>
      <div className="working-view-body">
        <header>
          <h2>工作视图</h2>
          <span className="muted">{ADAPTER_LABELS[adapter] ?? adapter} · 只读</span>
          <button type="button" className="ib" aria-label="关闭工作视图" onClick={() => dialog.current?.close()}><X size={15} /></button>
        </header>
        {viewOpen && <div className="working-view-scroll">
          {view.isPending && <p>正在读取工作视图…</p>}
          {view.isError && <p role="alert">{errMsg(view.error)} <button type="button" className="lk" onClick={() => void view.refetch()}>重试</button></p>}
          {view.data && <Budget view={view.data} />}
        </div>}
      </div>
    </dialog>, document.body)}
  </div>;
}

export function DecisionSection(props: DecisionProps) {
  const [collapsed, setCollapsed] = useState(true);
  return (
    <ContextSection secKey="decisions" title="生效决策与连续性" collapsed={collapsed} onToggle={() => setCollapsed(!collapsed)}>
      <DecisionLedger {...props} />
    </ContextSection>
  );
}
