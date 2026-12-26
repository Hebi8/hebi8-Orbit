import { useEffect, useId, useMemo, useRef, useState } from 'react';
import { createPortal } from 'react-dom';
import { BookOpen, Plus, X } from 'lucide-react';
import type {
  Adapter, ContextDecision, ContextDecisionChange, RecordContextDecisionRequest, WorkingViewResponse,
} from '../generated/protocol';
import {
  useContextDecisions, useContextInputs, useRecordContextDecision, useWorkingView, useWorkReadOnly,
} from '../hooks/queries';
import { ADAPTER_LABELS } from '../lib/agentCaps';
import { errMsg } from '../lib/api';
import { confirmDecision, decisionKey, humanQuotes, releaseDecision } from '../lib/continuity';
import { useImeGuard } from '../lib/ime';
import { ChoiceMenu } from './ChoiceMenu';
import { ContextSection } from './ContextSection';

type CreatableDecisionChange = Exclude<ContextDecisionChange, 'release'>;

const changes = { set_focus: '当前目标', preserve: '保留', restrict: '限制', replace: '替换', release: '解除' };
const CREATE_CHANGES: readonly {
  id: CreatableDecisionChange;
  label: string;
  title: string;
  placeholder: string;
}[] = [
  { id: 'restrict', label: '限制', title: '限制 / 红线', placeholder: '输入禁止项或红线边界…' },
  { id: 'preserve', label: '保留', title: '保留基线', placeholder: '输入不可退化的保留基线…' },
  { id: 'set_focus', label: '焦点', title: '当前焦点', placeholder: '输入当前阶段焦点…' },
  { id: 'replace', label: '替换', title: '替换既有生效规则', placeholder: '输入替代目标规则的新内容…' },
];
const sections: Record<string, string> = {
  focus_and_why: '当前目标与动机', confirmed_boundaries: '已确认的边界', pure_human_verbatim: '人类原话',
  live_working_set: '实时工作集', outcomes_and_gaps: '近期成果与缺口', entrypoints_and_conditions: '入口与条件',
  h8s_subject_snapshot: '主体快照',
};
const skippedReasons: Record<string, string> = {
  native_hook_active: '由适配器原生注入', already_present: '输入已含主体快照', disabled_by_env: '环境设置已停用',
  unavailable: '暂时无法读取', budget_exhausted: '预算已用尽', budget_too_small: '剩余预算不足',
};

function quoteKey(q: ReturnType<typeof humanQuotes>[number]) {
  return JSON.stringify([q.inputId, q.partId, q.quote.sha256]);
}

function buildAutoRuleId(
  change: Exclude<CreatableDecisionChange, 'replace'>,
  summary: string,
  usedRuleIds: ReadonlySet<string>,
): string {
  const prefix = change === 'set_focus' ? 'focus' : change;
  const slug = summary
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, 20)
    .replace(/-+$/g, '');
  const base = slug ? `rule-${prefix}-${slug}` : `rule-${prefix}-${Date.now().toString(36)}`;
  let candidate = base;
  for (let n = 2; usedRuleIds.has(candidate.toLowerCase()); n += 1) {
    candidate = `${base}-${n}`;
  }
  return candidate;
}

function decisionOptionLabel(d: ContextDecision): string {
  const detail = d.effect.summary || d.effect.requirement
    || (d.effect.action ? `${d.effect.allowed == null ? '' : d.effect.allowed ? '允许' : '禁止'}${d.effect.action}` : '');
  return detail ? `${changes[d.change]} · ${d.ruleId} · ${detail}` : `${changes[d.change]} · ${d.ruleId}`;
}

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

function HumanQuotePicker({
  inputs,
  quotes,
  selected,
  onSelect,
  locked,
  saving,
  summarySelected,
  summaryEmpty,
  noneLabel,
}: {
  inputs: ReturnType<typeof useContextInputs>;
  quotes: ReturnType<typeof humanQuotes>;
  selected: string;
  onSelect: (key: string) => void;
  locked: boolean;
  saving: boolean;
  summarySelected: string;
  summaryEmpty: string;
  noneLabel: string;
}) {
  const group = useId();
  const hasSelection = quotes.some((q) => quoteKey(q) === selected);
  return (
    <details className="rule-quotes">
      <summary>{hasSelection ? summarySelected : summaryEmpty}</summary>
      {inputs.isPending && <div>正在读取原话…</div>}
      {inputs.isError && <div role="alert">{errMsg(inputs.error)} <button type="button" className="lk" onClick={() => void inputs.refetch()}>重试</button></div>}
      {inputs.isSuccess && !quotes.length && <div>暂无已派发的可信人类片段</div>}
      {!!quotes.length && <label>
        <input type="radio" name={group} checked={!selected} disabled={locked || saving} onChange={() => onSelect('')} />
        {noneLabel}
      </label>}
      {quotes.map((q) => <label key={quoteKey(q)}>
        <input type="radio" name={group} checked={selected === quoteKey(q)} disabled={locked || saving}
          onChange={() => onSelect(quoteKey(q))} />
        <span>{q.quote.excerpt}<small>{q.quote.ref} · {q.partId}</small></span>
      </label>)}
    </details>
  );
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
  const [selected, setSelected] = useState('');
  const [summary, setSummary] = useState('');
  const ime = useImeGuard();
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
        <HumanQuotePicker
          inputs={inputs}
          quotes={quotes}
          selected={selected}
          onSelect={setSelected}
          locked={locked}
          saving={saving}
          summarySelected="已选引文"
          summaryEmpty="选择人类引文（可选）"
          noneLabel="仅以本次确认为准"
        />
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

function DecisionCreateForm({ taskId, active, usedRuleIds, locked, saving, error, onSubmit, onCancel }: {
  taskId: string;
  active: readonly ContextDecision[];
  usedRuleIds: ReadonlySet<string>;
  locked: boolean;
  saving: boolean;
  error: string;
  onSubmit: (req: RecordContextDecisionRequest) => void;
  onCancel: () => void;
}) {
  const [change, setChange] = useState<CreatableDecisionChange>('restrict');
  const [replaceTargetId, setReplaceTargetId] = useState(() => active[0]?.id ?? '');
  const [summary, setSummary] = useState('');
  const [why, setWhy] = useState('');
  const [ruleId, setRuleId] = useState('');
  const [selected, setSelected] = useState('');
  const inputs = useContextInputs(taskId, true);
  const quotes = humanQuotes(inputs.data?.inputs ?? []);
  const ime = useImeGuard();
  const source = quotes.find((q) => quoteKey(q) === selected);
  const activeOpt = CREATE_CHANGES.find((opt) => opt.id === change) ?? CREATE_CHANGES[0];
  const replacing = change === 'replace';
  const replaceTarget = replacing ? active.find((r) => r.id === replaceTargetId) : undefined;
  const replaceOptions = useMemo(
    () => active.map((r) => ({ id: r.id, label: decisionOptionLabel(r) })),
    [active],
  );
  const disabled = locked || saving || !summary.trim() || (!!selected && !source) || (replacing && !replaceTarget);

  return (
    <form
      className="decision-editor decision-create-form"
      aria-label="添加生效决策"
      {...ime.compositionProps}
      onKeyDownCapture={(e) => {
        if (!ime.isImeEnter(e)) return;
        if (e.key === 'Enter' && !e.nativeEvent.isComposing) e.preventDefault();
        e.stopPropagation();
      }}
      onSubmit={(e) => {
        e.preventDefault();
        if (disabled) return;
        const trimmedSummary = summary.trim();
        const trimmedWhy = why.trim();
        const effect = { summary: trimmedSummary, ...(trimmedWhy ? { why: trimmedWhy } : {}) };
        if (replacing) {
          if (!replaceTarget) return;
          onSubmit({
            ruleId: replaceTarget.ruleId,
            scope: replaceTarget.scope,
            change: 'replace',
            effect,
            replaces: [replaceTarget.id],
            ...source,
          });
          return;
        }
        onSubmit({
          ruleId: ruleId.trim() || buildAutoRuleId(change, trimmedSummary, usedRuleIds),
          scope: { task: taskId },
          change,
          effect,
          ...source,
        });
      }}
    >
      <fieldset disabled={locked || saving}>
        <div className="decision-kind-seg" role="radiogroup" aria-label="规则类型">
          {CREATE_CHANGES.map((opt) => {
            const noReplaceTarget = opt.id === 'replace' && active.length === 0;
            return (
              <button
                key={opt.id}
                type="button"
                role="radio"
                aria-checked={change === opt.id}
                className={`decision-kind-btn ${change === opt.id ? 'on' : ''}`}
                title={noReplaceTarget ? '暂无可替换的生效规则' : opt.title}
                disabled={locked || saving || noReplaceTarget}
                onClick={() => {
                  setChange(opt.id);
                  if (opt.id === 'replace' && (!replaceTargetId || !active.some((r) => r.id === replaceTargetId))) {
                    setReplaceTargetId(active[0]?.id ?? '');
                  }
                }}
              >
                {opt.label}
              </button>
            );
          })}
        </div>
        {replacing && (
          <div className="decision-replace-target">
            {replaceOptions.length > 0 && (
              <ChoiceMenu
                label="替换目标规则"
                value={replaceTarget?.id ?? ''}
                options={replaceOptions}
                onChange={setReplaceTargetId}
              />
            )}
            {replaceTarget ? (
              <div className="rule-impact">
                <strong>将取代当前规则</strong>
                <RuleText decision={replaceTarget} />
              </div>
            ) : (
              <p className="warn-t">原目标规则已失效，请重新选择或切换规则类型</p>
            )}
          </div>
        )}
        <textarea
          className="field"
          rows={2}
          aria-label="规则摘要"
          placeholder={activeOpt.placeholder}
          required
          autoFocus
          value={summary}
          onChange={(e) => setSummary(e.target.value)}
        />
        <input
          type="text"
          className="field"
          aria-label="动机说明（可选）"
          placeholder="动机说明（可选）"
          value={why}
          onChange={(e) => setWhy(e.target.value)}
        />
        {!replacing && (
          <input
            type="text"
            className="field mono"
            aria-label="规则标识（可选）"
            placeholder="规则标识 ruleId（可选，留空自动生成）"
            value={ruleId}
            onChange={(e) => setRuleId(e.target.value)}
          />
        )}
        <HumanQuotePicker
          inputs={inputs}
          quotes={quotes}
          selected={selected}
          onSelect={setSelected}
          locked={locked}
          saving={saving}
          summarySelected="已选人类引文"
          summaryEmpty="绑定人类原话引文（可选）"
          noneLabel="仅以本次提交为准"
        />
      </fieldset>
      {error && <div role="alert" className="bad-t">{error}</div>}
      <div className="context-actions">
        <button type="submit" className="btn pri sm" disabled={disabled}>
          {saving ? '保存中…' : '保存规则'}
        </button>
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

function DecisionLedger({
  taskId,
  adapter,
  displayOnly,
  decisions,
  view,
  viewOpen,
  setViewOpen,
  record,
  creating,
  onCloseCreate,
}: DecisionProps & {
  decisions: ReturnType<typeof useContextDecisions>;
  view: ReturnType<typeof useWorkingView>;
  viewOpen: boolean;
  setViewOpen: (open: boolean) => void;
  record: ReturnType<typeof useRecordContextDecision>;
  creating: boolean;
  onCloseCreate: () => void;
}) {
  const locked = useWorkReadOnly(displayOnly) || decisions.isError;
  const [edit, setEdit] = useState<{ id: string; action: Action }>();
  const dialog = useRef<HTMLDialogElement>(null);

  useEffect(() => {
    if (creating) setEdit(undefined);
  }, [creating]);

  if (!decisions.data) return <div className="fsub">{decisions.isError ? '暂时无法读取决策' : '正在读取决策…'}
    {decisions.isError && <button className="lk" type="button" onClick={() => void decisions.refetch()}>重试</button>}
  </div>;
  const { continuity, activeDecisions, unverifiedGaps } = decisions.data;
  const active = activeDecisions.filter((d) => d.authority === 'confirmed_human');
  const gaps = (unverifiedGaps ?? []).filter((d) => d.authority === 'candidate_unverified');
  const usedRuleIds = new Set([...active, ...gaps].map((d) => d.ruleId.trim().toLowerCase()));
  const start = (id: string, action: Action) => {
    if (record.isPending) return;
    onCloseCreate();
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
    {creating && (
      <DecisionCreateForm
        taskId={taskId}
        active={active}
        usedRuleIds={usedRuleIds}
        locked={locked}
        saving={record.isPending}
        error={record.isError ? errMsg(record.error) : ''}
        onSubmit={(req) => {
          if (record.isPending) return;
          record.mutate(req, { onSuccess: () => onCloseCreate() });
        }}
        onCancel={() => {
          if (record.isPending) return;
          record.reset();
          onCloseCreate();
        }}
      />
    )}
    {!active.length && !gaps.length && !creating && <p className="fsub">暂无生效决策或待核实项</p>}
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
              onSubmit={(req) => {
                if (record.isPending) return;
                record.mutate(req, { onSuccess: () => setEdit(undefined) });
              }}
              onCancel={() => {
                if (record.isPending) return;
                record.reset();
                setEdit(undefined);
              }} />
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
  const { taskId, adapter, hebi8 = false, displayOnly } = props;
  const decisions = useContextDecisions(taskId, hebi8);
  const readOnly = useWorkReadOnly(displayOnly);
  const [manualCollapsed, setManualCollapsed] = useState<boolean | null>(null);
  const [creating, setCreating] = useState(false);
  const [viewOpen, setViewOpen] = useState(false);
  const view = useWorkingView(taskId, adapter, viewOpen);
  const record = useRecordContextDecision(taskId, hebi8, view.refetch);

  const activeCount = (decisions.data?.activeDecisions ?? []).filter((d) => d.authority === 'confirmed_human').length;
  const gapCount = (decisions.data?.unverifiedGaps ?? []).filter((d) => d.authority === 'candidate_unverified').length;
  const totalCount = activeCount + gapCount;
  const collapsed = manualCollapsed !== null ? manualCollapsed : totalCount === 0;

  return (
    <ContextSection
      secKey="decisions"
      title="生效决策与连续性"
      count={totalCount > 0 ? totalCount : undefined}
      collapsed={collapsed}
      onToggle={() => {
        if (record.isPending) return;
        const nextCollapsed = !collapsed;
        setManualCollapsed(nextCollapsed);
        if (nextCollapsed) setCreating(false);
      }}
      action={!readOnly && (
        <button
          type="button"
          className="ib fsec-add-btn"
          title="添加生效决策或边界"
          aria-label="添加生效决策或边界"
          aria-expanded={creating && !collapsed}
          disabled={decisions.isError || record.isPending}
          onClick={() => {
            if (record.isPending) return;
            record.reset();
            if (collapsed) {
              setManualCollapsed(false);
              setCreating(true);
            } else {
              setCreating((v) => !v);
            }
          }}
        >
          <Plus size={12} strokeWidth={1.7} />
        </button>
      )}
    >
      <DecisionLedger
        {...props}
        decisions={decisions}
        view={view}
        viewOpen={viewOpen}
        setViewOpen={setViewOpen}
        record={record}
        creating={creating}
        onCloseCreate={() => setCreating(false)}
      />
    </ContextSection>
  );
}
