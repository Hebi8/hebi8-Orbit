import type { ApprovalView, ElicitationDecision } from '../generated/protocol';

export const CODEX_OTHER_OPTION_VALUE = 'None of the above';

export interface ElicitationOption {
  value: string;
  label: string;
  description?: string;
}

export interface ElicitationCodexMeta {
  isOther?: boolean;
  isSecret?: boolean;
  questionId?: string;
  role?: string;
}

export interface ElicitationField {
  name: string;
  type: 'string' | 'array' | 'boolean' | 'integer' | 'number';
  title: string;
  description?: string;
  required: boolean;
  options?: ElicitationOption[];
  defaultValue?: unknown;
  minLength?: number;
  maxLength?: number;
  minimum?: number;
  maximum?: number;
  minItems?: number;
  maxItems?: number;
  codexMeta?: ElicitationCodexMeta;
}

export interface ElicitationQuestion {
  field: ElicitationField;
  noteField?: ElicitationField;
  otherOptionValue?: string;
}

export interface ParsedElicitationPayload {
  message: string;
  title?: string;
  description?: string;
  questions: ElicitationQuestion[];
  allFields: ElicitationField[];
}

export interface ElicitationDraft {
  values: Record<string, unknown>;
}

const asRec = (v: unknown): Record<string, unknown> | null =>
  v && typeof v === 'object' && !Array.isArray(v) ? (v as Record<string, unknown>) : null;
const asStr = (v: unknown): string | undefined => (typeof v === 'string' && v.length > 0 ? v : undefined);
const asNum = (v: unknown): number | undefined => (typeof v === 'number' && Number.isFinite(v) ? v : undefined);

function parseField(raw: unknown): ElicitationField | null {
  const obj = asRec(raw);
  const name = asStr(obj?.name);
  const type = asStr(obj?.type);
  if (!obj || !name || !type) return null;
  if (type !== 'string' && type !== 'array' && type !== 'boolean' && type !== 'integer' && type !== 'number') {
    return null;
  }
  const options: ElicitationOption[] = [];
  if (Array.isArray(obj.options)) {
    for (const item of obj.options) {
      const rec = asRec(item);
      const value = typeof rec?.value === 'string' ? rec.value : '';
      if (!rec || !value) continue;
      options.push({ value, label: asStr(rec.label) || value, description: asStr(rec.description) });
    }
  }
  const rawMeta = asRec(obj.codexMeta);
  return {
    name,
    type,
    title: asStr(obj.title) || asStr(obj.description) || name,
    description: asStr(obj.description),
    required: obj.required === true,
    options: options.length > 0 ? options : undefined,
    defaultValue: obj.default,
    minLength: asNum(obj.minLength),
    maxLength: asNum(obj.maxLength),
    minimum: asNum(obj.minimum),
    maximum: asNum(obj.maximum),
    minItems: asNum(obj.minItems),
    maxItems: asNum(obj.maxItems),
    codexMeta: rawMeta
      ? {
          isOther: rawMeta.isOther === true,
          isSecret: rawMeta.isSecret === true,
          questionId: asStr(rawMeta.questionId),
          role: asStr(rawMeta.role),
        }
      : undefined,
  };
}

/**
 * Parses an ApprovalView.payload produced by Runner's ACP elicitation/create handler,
 * pairing Codex `_meta.codex.role === "user_note"` fields directly with their parent question.
 */
export function parseElicitationPayload(payload: Record<string, unknown> | undefined | null): ParsedElicitationPayload {
  const rec = asRec(payload) ?? {};
  const allFields = (Array.isArray(rec.fields) ? rec.fields : [])
    .map(parseField)
    .filter((f): f is ElicitationField => f !== null);
  const fieldNames = new Set(allFields.map((f) => f.name));
  const noteByQuestionId = new Map<string, ElicitationField>();
  const pairedNoteNames = new Set<string>();
  for (const f of allFields) {
    if (f.codexMeta?.role === 'user_note' && f.codexMeta.questionId && fieldNames.has(f.codexMeta.questionId)) {
      noteByQuestionId.set(f.codexMeta.questionId, f);
      pairedNoteNames.add(f.name);
    }
  }
  const questions: ElicitationQuestion[] = allFields
    .filter((f) => !pairedNoteNames.has(f.name))
    .map((field) => ({
      field,
      noteField: noteByQuestionId.get(field.name),
      otherOptionValue: field.options?.some((o) => o.value === CODEX_OTHER_OPTION_VALUE)
        ? CODEX_OTHER_OPTION_VALUE
        : undefined,
    }));
  return {
    message: asStr(rec.message) ?? '',
    title: asStr(rec.title),
    description: asStr(rec.description),
    questions,
    allFields,
  };
}

export function createInitialElicitationDraft(questions: readonly ElicitationQuestion[]): ElicitationDraft {
  const values: Record<string, unknown> = {};
  for (const q of questions) {
    const f = q.field;
    values[f.name] = f.defaultValue !== undefined ? f.defaultValue : f.type === 'array' ? [] : f.type === 'boolean' ? undefined : '';
    if (q.noteField) {
      values[q.noteField.name] = typeof q.noteField.defaultValue === 'string' ? q.noteField.defaultValue : '';
    }
  }
  return { values };
}

export function validateElicitationDraft(
  questions: readonly ElicitationQuestion[],
  draft: ElicitationDraft,
): { valid: boolean; error?: string } {
  for (const q of questions) {
    const f = q.field;
    const val = draft.values[f.name];
    if (f.type === 'string') {
      const str = typeof val === 'string' ? val.trim() : '';
      if (f.required && !str) return { valid: false, error: `请先回答「${f.title}」` };
      if (q.otherOptionValue && str === q.otherOptionValue && q.noteField) {
        const note = typeof draft.values[q.noteField.name] === 'string' ? (draft.values[q.noteField.name] as string).trim() : '';
        if (!note) return { valid: false, error: `请填写「${f.title}」的自定义内容` };
      }
      if (str && f.minLength !== undefined && str.length < f.minLength) return { valid: false, error: `「${f.title}」至少需要 ${f.minLength} 个字符` };
      if (str && f.maxLength !== undefined && str.length > f.maxLength) return { valid: false, error: `「${f.title}」不能超过 ${f.maxLength} 个字符` };
    } else if (f.type === 'array') {
      const arr = Array.isArray(val) ? val.filter((x): x is string => typeof x === 'string' && x.length > 0) : [];
      if (arr.length === 0) {
        if (f.required) return { valid: false, error: `「${f.title}」至少选择 ${Math.max(1, f.minItems ?? 1)} 项` };
        continue;
      }
      if (f.minItems !== undefined && arr.length < f.minItems) return { valid: false, error: `「${f.title}」至少选择 ${f.minItems} 项` };
      if (f.maxItems !== undefined && arr.length > f.maxItems) return { valid: false, error: `「${f.title}」最多选择 ${f.maxItems} 项` };
    } else if (f.type === 'boolean') {
      if (f.required && typeof val !== 'boolean') return { valid: false, error: `请选择「${f.title}」` };
    } else if (f.type === 'integer' || f.type === 'number') {
      const rawStr = typeof val === 'number' ? String(val) : typeof val === 'string' ? val.trim() : '';
      if (!rawStr) {
        if (f.required) return { valid: false, error: `请填写「${f.title}」` };
        continue;
      }
      const num = Number(rawStr);
      if (!Number.isFinite(num)) return { valid: false, error: `「${f.title}」需要输入有效数字` };
      if (f.type === 'integer' && !Number.isInteger(num)) return { valid: false, error: `「${f.title}」需要输入整数` };
      if (f.minimum !== undefined && num < f.minimum) return { valid: false, error: `「${f.title}」不能小于 ${f.minimum}` };
      if (f.maximum !== undefined && num > f.maximum) return { valid: false, error: `「${f.title}」不能大于 ${f.maximum}` };
    }
  }
  return { valid: true };
}

export function buildElicitationContent(questions: readonly ElicitationQuestion[], draft: ElicitationDraft): Record<string, unknown> {
  const content: Record<string, unknown> = {};
  for (const q of questions) {
    const f = q.field;
    const val = draft.values[f.name];
    if (f.type === 'string') {
      const str = typeof val === 'string' ? val.trim() : '';
      if (str) content[f.name] = str;
    } else if (f.type === 'array') {
      const arr = Array.isArray(val) ? val.filter((x): x is string => typeof x === 'string' && x.length > 0) : [];
      if (arr.length > 0) content[f.name] = arr;
    } else if (f.type === 'boolean') {
      if (typeof val === 'boolean') content[f.name] = val;
    } else if (f.type === 'integer' || f.type === 'number') {
      const rawStr = typeof val === 'number' ? String(val) : typeof val === 'string' ? val.trim() : '';
      const num = rawStr ? Number(rawStr) : NaN;
      if (Number.isFinite(num)) content[f.name] = f.type === 'integer' ? Math.trunc(num) : num;
    }
    if (q.noteField) {
      const note = typeof draft.values[q.noteField.name] === 'string' ? (draft.values[q.noteField.name] as string).trim() : '';
      if (note) content[q.noteField.name] = note;
    }
  }
  return content;
}

export function summarizeElicitationAnswer(approval: ApprovalView): {
  statusLabel: string;
  summary: string;
  items: { label: string; answer: string }[];
} {
  const parsed = parseElicitationPayload(approval.payload);
  const decision: ElicitationDecision | undefined | null = approval.elicitation;
  const action = decision?.action || (approval.selectedOptionId as ElicitationDecision['action'] | '');
  const firstTitle = parsed.questions[0]?.field.title || approval.actionName;
  if (approval.state === 'expired') return { statusLabel: '已过期', summary: firstTitle, items: [] };
  if (action === 'decline' || (approval.state === 'consumed_rejected' && action !== 'cancel')) {
    return { statusLabel: '已跳过', summary: firstTitle, items: [] };
  }
  if (action === 'cancel') return { statusLabel: '已取消', summary: firstTitle, items: [] };

  const content = asRec(decision?.content) ?? {};
  const items: { label: string; answer: string }[] = [];
  for (const q of parsed.questions) {
    const f = q.field;
    const rawVal = content[f.name];
    const noteVal = q.noteField ? asStr(content[q.noteField.name]) : undefined;
    const isSecret = f.codexMeta?.isSecret === true || q.noteField?.codexMeta?.isSecret === true;
    const mask = (s: string) => (isSecret ? '••••••' : s);
    let display = '';
    if (typeof rawVal === 'string') {
      if (q.otherOptionValue && rawVal === q.otherOptionValue) {
        display = noteVal ? mask(noteVal) : '其他';
      } else {
        const opt = f.options?.find((o) => o.value === rawVal);
        const mainText = mask(opt?.label ?? rawVal);
        display = noteVal ? `${mainText}（${mask(noteVal)}）` : mainText;
      }
    } else if (Array.isArray(rawVal)) {
      display = rawVal.filter((x): x is string => typeof x === 'string').map((v) => f.options?.find((o) => o.value === v)?.label ?? v).join('、');
    } else if (typeof rawVal === 'boolean') {
      display = rawVal ? '是' : '否';
    } else if (typeof rawVal === 'number') {
      display = String(rawVal);
    } else if (noteVal) {
      display = mask(noteVal);
    }
    if (display) items.push({ label: f.description || f.title, answer: display });
  }
  return {
    statusLabel: '已回答',
    summary: items.length > 0 ? items.map((it) => it.answer).join(' · ') : approval.actionName || '已提交回答',
    items,
  };
}
