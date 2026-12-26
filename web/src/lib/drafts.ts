import { workspaceKey } from '../preview/mode.ts';
import {
  TaskSourceKindValues,
  type CreateTaskSourceInput,
  type PromptAttachment,
  type TaskSourceKind,
} from '../generated/protocol';

interface SourceFields {
  sources: CreateTaskSourceInput[];
  srcKind: TaskSourceKind;
  srcUri: string;
  srcLabel: string;
}
export interface ComposerDraft {
  text: string;
  refIds: string[];
  mcps?: string[];
  attachments?: PromptAttachment[];
  fields?: SourceFields;
}

const PREFIX = workspaceKey('orbit.draft.v1.');
const MAX_CHARS = 200_000;
const MAX_ENTRIES = 100;
const drafts = new Map<string, ComposerDraft>();
const empty: ComposerDraft = { text: '', refIds: [] };
const listeners = new Set<(key: string) => void>();

function cacheDraft(key: string, draft: ComposerDraft) {
  drafts.delete(key);
  drafts.set(key, draft);
  if (drafts.size > MAX_ENTRIES) drafts.delete(drafts.keys().next().value!);
}

function isKind(value: unknown): value is TaskSourceKind {
  return TaskSourceKindValues.some((kind) => kind === value);
}

// Older drafts can also have an unfinished legacy reference in the editor.
// Keep it alongside attached references until the user explicitly replaces or removes it.
export function restoreSourceFields(fields?: SourceFields) {
  const sources = [...(fields?.sources ?? [])];
  if (fields?.srcKind === 'nmem') {
    if (fields.srcUri || fields.srcLabel) {
      sources.push({ kind: 'nmem', label: fields.srcLabel || fields.srcUri, uriOrRef: fields.srcUri });
    }
    return { sources, srcKind: 'link' as const, srcUri: '', srcLabel: '' };
  }
  return {
    sources,
    srcKind: fields?.srcKind ?? 'link' as const,
    srcUri: fields?.srcUri ?? '',
    srcLabel: fields?.srcLabel ?? '',
  };
}

const SHA256_HEX = /^[0-9a-f]{64}$/;

function decodeAttachments(raw: unknown): PromptAttachment[] | undefined {
  if (!Array.isArray(raw) || raw.length === 0) return undefined;
  const out: PromptAttachment[] = [];
  for (const item of raw) {
    if (!item || typeof item !== 'object') continue;
    const a = item as Record<string, unknown>;
    if (
      typeof a.sha256 === 'string' &&
      SHA256_HEX.test(a.sha256.toLowerCase()) &&
      typeof a.name === 'string' &&
      typeof a.mimeType === 'string' &&
      typeof a.sizeBytes === 'number' &&
      Number.isFinite(a.sizeBytes) &&
      a.sizeBytes >= 0
    ) {
      out.push({
        sha256: a.sha256.toLowerCase(),
        name: a.name,
        mimeType: a.mimeType,
        sizeBytes: a.sizeBytes,
      });
    }
  }
  return out.length > 0 ? out : undefined;
}

function decodeMcps(raw: unknown): string[] | undefined {
  if (!Array.isArray(raw) || raw.length === 0) return undefined;
  const seen = new Set<string>();
  const out: string[] = [];
  for (const item of raw) {
    if (typeof item !== 'string') continue;
    const trimmed = item.trim();
    if (!trimmed || seen.has(trimmed)) continue;
    seen.add(trimmed);
    out.push(trimmed);
  }
  out.sort();
  return out.length > 0 ? out : undefined;
}

function normalizeDraft(draft: ComposerDraft): ComposerDraft {
  const attachments = decodeAttachments(draft.attachments);
  const mcps = decodeMcps(draft.mcps);
  const out: ComposerDraft = {
    text: draft.text,
    refIds: draft.refIds,
  };
  if (mcps) out.mcps = mcps;
  if (attachments) out.attachments = attachments;
  if (draft.fields) out.fields = draft.fields;
  return out;
}

function decode(raw: string): ComposerDraft {
  const { draft } = JSON.parse(raw);
  if (!draft || typeof draft.text !== 'string' || !Array.isArray(draft.refIds)) return empty;
  const result: ComposerDraft = { text: draft.text, refIds: draft.refIds.filter((id: unknown) => typeof id === 'string') };
  const mcps = decodeMcps(draft.mcps);
  if (mcps) result.mcps = mcps;
  const attachments = decodeAttachments(draft.attachments);
  if (attachments) result.attachments = attachments;
  const f = draft.fields;
  if (f && Array.isArray(f.sources)) {
    result.fields = {
      sources: f.sources.filter((s: CreateTaskSourceInput) => s && isKind(s.kind) && typeof s.label === 'string' && typeof s.uriOrRef === 'string'),
      srcKind: isKind(f.srcKind) ? f.srcKind : 'link',
      srcUri: typeof f.srcUri === 'string' ? f.srcUri : '',
      srcLabel: typeof f.srcLabel === 'string' ? f.srcLabel : '',
    };
  }
  return result;
}

export const composerDrafts = {
  subscribe(key: string, notify: () => void) {
    const listener = (changed: string) => { if (changed === key) notify(); };
    listeners.add(listener);
    return () => { listeners.delete(listener); };
  },
  get(key: string): ComposerDraft {
    const cached = drafts.get(key);
    if (cached) return cached;
    try {
      const raw = localStorage.getItem(PREFIX + key);
      if (raw && raw.length <= MAX_CHARS) {
        const draft = decode(raw);
        cacheDraft(key, draft);
        return draft;
      }
    } catch { /* Storage can be disabled or contain invalid JSON. */ }
    return empty;
  },
  set(key: string, draft: ComposerDraft) {
    const normalized = normalizeDraft(draft);
    const f = normalized.fields;
    if (
      !normalized.text &&
      !normalized.refIds.length &&
      !(normalized.mcps && normalized.mcps.length) &&
      !(normalized.attachments && normalized.attachments.length) &&
      !(f && (f.sources.length || f.srcUri || f.srcLabel || f.srcKind !== 'link'))
    ) {
      this.clear(key);
      return;
    }
    cacheDraft(key, normalized);
    for (const listener of listeners) listener(key);
    try {
      const storageKey = PREFIX + key;
      const raw = JSON.stringify({ updatedAt: Date.now(), draft: normalized });
      if (raw.length > MAX_CHARS) {
        localStorage.removeItem(storageKey);
        return;
      }
      // Separate keys prevent one tab saving its draft over another task's draft.
      const others: { key: string; size: number; at: number }[] = [];
      let total = raw.length;
      for (let i = 0; i < localStorage.length; i++) {
        const k = localStorage.key(i);
        if (!k?.startsWith(PREFIX) || k === storageKey) continue;
        const v = localStorage.getItem(k) ?? '';
        // The timestamp is the first field so trimming never parses another draft's body.
        const at = Number(/^\{"updatedAt":(\d+)/.exec(v)?.[1] ?? 0);
        others.push({ key: k, size: v.length, at });
        total += v.length;
      }
      others.sort((a, b) => a.at - b.at);
      for (const [i, old] of others.entries()) {
        if (others.length - i < MAX_ENTRIES && total <= MAX_CHARS) break;
        localStorage.removeItem(old.key);
        total -= old.size;
      }
      localStorage.setItem(storageKey, raw);
    } catch { /* Preserve this tab's in-memory draft when storage is unavailable. */ }
  },
  clearSubmitted(key: string, submitted: ComposerDraft | undefined): boolean {
    if (!submitted || JSON.stringify(this.get(key)) !== JSON.stringify(submitted)) return false;
    this.clear(key);
    return true;
  },
  clear(key: string) {
    drafts.delete(key);
    try { localStorage.removeItem(PREFIX + key); } catch { /* Storage disabled. */ }
    for (const listener of listeners) listener(key);
  },
};
