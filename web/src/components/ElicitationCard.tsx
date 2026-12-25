import { useEffect, useMemo, useRef, useState } from 'react';
import { Check, ChevronRight, CircleHelp, SendHorizontal } from 'lucide-react';
import type { ApprovalView, ElicitationAction } from '../generated/protocol';
import { isApprovalAwaitingOutcome, isApprovalTerminal } from '../lib/approvalCache';
import { STAGE2_LABELS } from '../lib/commandReceipts';
import {
  CODEX_OTHER_OPTION_VALUE,
  buildElicitationContent,
  createInitialElicitationDraft,
  parseElicitationPayload,
  summarizeElicitationAnswer,
  validateElicitationDraft,
  type ElicitationQuestion,
} from '../lib/elicitation';
import { useImeGuard } from '../lib/ime';
import { useResting } from '../store/useWorkbenchStore';
import { useDecideApproval } from './ApprovalNotice';

function QuestionFieldControl({
  question,
  index,
  total,
  values,
  disabled,
  onChange,
  onSubmitShortcut,
}: {
  question: ElicitationQuestion;
  index: number;
  total: number;
  values: Record<string, unknown>;
  disabled: boolean;
  onChange: (fieldName: string, value: unknown) => void;
  onSubmitShortcut: () => void;
}) {
  const ime = useImeGuard();
  const { field, noteField, otherOptionValue } = question;
  const val = values[field.name];
  const noteVal = noteField && typeof values[noteField.name] === 'string' ? (values[noteField.name] as string) : '';
  const isSecret = field.codexMeta?.isSecret === true;
  const isSingleSelect = field.type === 'string' && (field.options?.length ?? 0) > 0;
  const isMultiSelect = field.type === 'array' && (field.options?.length ?? 0) > 0;
  const selectedOther = isSingleSelect && otherOptionValue && val === otherOptionValue;
  const headerTag = field.description && field.description !== field.title ? field.description : undefined;

  return (
    <div className="elicit-q">
      <div className="elicit-q-hd">
        {total > 1 && <span className="elicit-q-num mono">{index + 1}/{total}</span>}
        {headerTag && <span className="elicit-q-tag">{headerTag}</span>}
        <span className="elicit-q-title">{field.title}</span>
        {field.required && <span className="elicit-q-req" aria-label="必填">*</span>}
      </div>

      {isSingleSelect && field.options && (
        <div className="elicit-opts" role="radiogroup" aria-label={field.title}>
          {field.options.map((opt) => {
            const isOtherOpt = opt.value === CODEX_OTHER_OPTION_VALUE;
            const checked = val === opt.value;
            return (
              <button
                key={opt.value}
                type="button"
                role="radio"
                aria-checked={checked}
                className={`elicit-opt ${checked ? 'is-selected' : ''}`}
                disabled={disabled}
                onClick={() => onChange(field.name, opt.value)}
              >
                <span className={`elicit-radio ${checked ? 'is-selected' : ''}`} aria-hidden="true" />
                <span className="elicit-opt-body">
                  <span className="elicit-opt-lbl">{isOtherOpt ? '其他（自定义输入）' : opt.label}</span>
                  {(isOtherOpt ? '在下方输入自定义回答' : opt.description) && (
                    <span className="elicit-opt-desc">{isOtherOpt ? '在下方输入自定义回答' : opt.description}</span>
                  )}
                </span>
              </button>
            );
          })}
        </div>
      )}

      {isMultiSelect && field.options && (
        <div className="elicit-opts" role="group" aria-label={field.title}>
          {field.options.map((opt) => {
            const arr = Array.isArray(val) ? (val as string[]) : [];
            const checked = arr.includes(opt.value);
            return (
              <button
                key={opt.value}
                type="button"
                role="checkbox"
                aria-checked={checked}
                className={`elicit-opt ${checked ? 'is-selected' : ''}`}
                disabled={disabled}
                onClick={() => onChange(field.name, checked ? arr.filter((x) => x !== opt.value) : [...arr, opt.value])}
              >
                <span className={`elicit-chk ${checked ? 'is-selected' : ''}`} aria-hidden="true">
                  {checked && <Check size={10} strokeWidth={2.5} />}
                </span>
                <span className="elicit-opt-body">
                  <span className="elicit-opt-lbl">{opt.label}</span>
                  {opt.description && <span className="elicit-opt-desc">{opt.description}</span>}
                </span>
              </button>
            );
          })}
        </div>
      )}

      {field.type === 'string' && !isSingleSelect && (
        <input
          type={isSecret ? 'password' : 'text'}
          className="field elicit-input"
          value={typeof val === 'string' ? val : ''}
          placeholder={isSecret ? '输入内容…' : '请输入回答…'}
          disabled={disabled}
          onChange={(e) => onChange(field.name, e.target.value)}
          {...ime.compositionProps}
          onKeyDown={(e) => {
            if (ime.isImeEnter(e)) return;
            if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
              e.preventDefault();
              onSubmitShortcut();
            }
          }}
        />
      )}

      {field.type === 'boolean' && (
        <div className="elicit-bool" role="radiogroup" aria-label={field.title}>
          {[{ v: true, label: '是' }, { v: false, label: '否' }].map((item) => (
            <button
              key={String(item.v)}
              type="button"
              role="radio"
              aria-checked={val === item.v}
              className={`elicit-bool-btn ${val === item.v ? 'is-selected' : ''}`}
              disabled={disabled}
              onClick={() => onChange(field.name, item.v)}
            >
              {item.label}
            </button>
          ))}
        </div>
      )}

      {(field.type === 'integer' || field.type === 'number') && (
        <input
          type="number"
          step={field.type === 'integer' ? '1' : 'any'}
          min={field.minimum}
          max={field.maximum}
          className="field mono elicit-input"
          value={typeof val === 'number' ? String(val) : typeof val === 'string' ? val : ''}
          placeholder={field.type === 'integer' ? '请输入整数…' : '请输入数字…'}
          disabled={disabled}
          onChange={(e) => onChange(field.name, e.target.value)}
          onKeyDown={(e) => {
            if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
              e.preventDefault();
              onSubmitShortcut();
            }
          }}
        />
      )}

      {noteField && (
        <div className={`elicit-note-wrap ${selectedOther ? 'is-required' : ''}`}>
          <input
            type={noteField.codexMeta?.isSecret ? 'password' : 'text'}
            className="field elicit-input"
            value={noteVal}
            autoFocus={Boolean(selectedOther)}
            placeholder={selectedOther ? '请输入自定义回答（必填）…' : '补充说明（可选）…'}
            disabled={disabled}
            onChange={(e) => onChange(noteField.name, e.target.value)}
            {...ime.compositionProps}
            onKeyDown={(e) => {
              if (ime.isImeEnter(e)) return;
              if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
                e.preventDefault();
                onSubmitShortcut();
              }
            }}
          />
        </div>
      )}
    </div>
  );
}

/**
 * Interactive ACP elicitation card (Codex request_user_input & generic ACP form elicitation).
 */
export function ElicitationCard({ approval, displayOnly = false }: { approval: ApprovalView; displayOnly?: boolean }) {
  const resting = useResting();
  const decide = useDecideApproval();
  const parsed = useMemo(() => parseElicitationPayload(approval.payload), [approval.payload]);
  const formKey = `${approval.approvalId}:${approval.payloadSha256}`;
  const lastFormKeyRef = useRef(formKey);
  const [draft, setDraft] = useState(() => createInitialElicitationDraft(parsed.questions));

  useEffect(() => {
    if (lastFormKeyRef.current === formKey) return;
    lastFormKeyRef.current = formKey;
    setDraft(createInitialElicitationDraft(parsed.questions));
  }, [formKey, parsed.questions]);

  if (isApprovalTerminal(approval.state)) {
    const sum = summarizeElicitationAnswer(approval);
    return (
      <details className="elicit-done">
        <summary className="elicit-done-sum">
          <ChevronRight size={12} strokeWidth={1.8} className="proc-chev" aria-hidden="true" />
          <CircleHelp size={12.5} strokeWidth={1.7} className="faint" aria-hidden="true" />
          <span className="elicit-done-st">{sum.statusLabel}</span>
          <span className="elicit-done-txt ell" title={sum.summary}>{sum.summary}</span>
        </summary>
        {sum.items.length > 0 && (
          <div className="elicit-done-body">
            {sum.items.map((it, i) => (
              <div className="elicit-done-row" key={`${it.label}:${i}`}>
                <span className="elicit-done-q">{it.label}</span>
                <span className="elicit-done-a">{it.answer}</span>
              </div>
            ))}
          </div>
        )}
      </details>
    );
  }

  const awaitingOutcome = isApprovalAwaitingOutcome(approval.state);
  const disabled = displayOnly || resting || decide.isPending || awaitingOutcome;
  const validation = validateElicitationDraft(parsed.questions, draft);

  const submitAction = (action: ElicitationAction) => {
    if (disabled || (action === 'accept' && !validation.valid)) return;
    const content = action === 'accept' ? buildElicitationContent(parsed.questions, draft) : undefined;
    decide.mutate({ approval, optionId: action, elicitation: { action, content } });
  };

  const heading =
    parsed.title || (parsed.questions.length > 1 ? `需要你的选择（${parsed.questions.length} 题）` : '需要你的确认与选择');

  return (
    <div
      className={`elicit-card ${awaitingOutcome ? 'is-pending-delivery' : ''}`}
      role="region"
      aria-label="Agent 交互提问"
      data-elicitation-id={approval.approvalId}
    >
      <div className="elicit-hd">
        <CircleHelp size={14} strokeWidth={1.8} className="elicit-ico" aria-hidden="true" />
        <span className="elicit-hd-title">{heading}</span>
        {parsed.message && parsed.message !== 'Codex needs your input to continue.' && (
          <span className="elicit-hd-msg ell" title={parsed.message}>{parsed.message}</span>
        )}
      </div>
      {parsed.description && <div className="elicit-desc">{parsed.description}</div>}
      <div className="elicit-body">
        {parsed.questions.map((q, idx) => (
          <QuestionFieldControl
            key={q.field.name}
            question={q}
            index={idx}
            total={parsed.questions.length}
            values={draft.values}
            disabled={disabled}
            onChange={(name, value) => setDraft((prev) => ({ values: { ...prev.values, [name]: value } }))}
            onSubmitShortcut={() => submitAction('accept')}
          />
        ))}
      </div>
      {approval.state === 'pending' ? (
        <div className="elicit-ft">
          <button
            type="button"
            className="btn pri sm"
            disabled={disabled || !validation.valid}
            title={validation.error || '提交回答 (⌘↵)'}
            onClick={() => submitAction('accept')}
          >
            <SendHorizontal size={12} strokeWidth={1.8} />
            <span>{decide.isPending ? '提交中…' : '提交回答'}</span>
          </button>
          <button type="button" className="btn ghost sm" disabled={disabled} onClick={() => submitAction('decline')}>
            跳过
          </button>
          <button type="button" className="btn ghost sm" disabled={disabled} onClick={() => submitAction('cancel')}>
            取消
          </button>
        </div>
      ) : (
        <div className="receipt-stage2" role="status">
          {approval.state === 'uncertain' ? STAGE2_LABELS.approvalUncertain : '已提交回答，等待 Agent 接收…'}
        </div>
      )}
    </div>
  );
}
