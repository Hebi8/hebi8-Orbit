import { useSyncExternalStore } from 'react';
import { isPreview, workspaceKey } from '../preview/mode';
import { ApiError, api, assertWorkWrite, errMsg } from './api';
import { toast } from '../store/useWorkbenchStore';

export type OrbitUiMode = 'async' | 'sync' | 'inbox';
export type OrbitUiDeliveryChannel = 'sync' | 'inbox';
export type OrbitUiValue = string | number | boolean | string[];

export const ORBIT_UI_STORAGE_KEY_BASE = 'orbit.ui.v1';
export const ORBIT_UI_MAX_ENTRIES = 128;
export const ORBIT_UI_MAX_BYTES = 16 * 1024;
export const ORBIT_UI_MAX_VALUE_BYTES = 4096;
export const ORBIT_UI_MAX_CONTROLS_PER_BLOCK = 24;
export const ORBIT_UI_MAX_EXPR_LENGTH = 512;
export const ORBIT_UI_MAX_EXPR_TOKENS = 128;
export const ORBIT_UI_MAX_EXPR_DEPTH = 32;

export const ORBIT_UI_ACTION_COALESCE_MS = 250;
export const ORBIT_UI_DISCRETE_DEBOUNCE_MS = 900;
export const ORBIT_UI_CONTINUOUS_DEBOUNCE_MS = 1200;

const VALID_ID_RE = /^[A-Za-z0-9._-]+$/;
const STATUS_FADE_MS = 2400;
const STATUS_ERROR_FADE_MS = 3500;

export interface OrbitUiMessageOrder {
  seq?: number;
  createdAt?: number;
  ordinal?: number;
}

export interface OrbitUiOption {
  value: string;
  label: string;
  sub?: string;
}

export type OrbitUiInlineSpec =
  | {
      kind: 'seg';
      id: string;
      label?: string;
      options: OrbitUiOption[];
      defaultValue: string;
      mode: OrbitUiMode;
    }
  | {
      kind: 'toggle';
      id: string;
      label: string;
      defaultValue: boolean;
      mode: OrbitUiMode;
    }
  | {
      kind: 'num';
      id: string;
      label?: string;
      min?: number;
      max?: number;
      step: number;
      defaultValue: number;
      unit?: string;
      mode: OrbitUiMode;
    }
  | {
      kind: 'action';
      id: string;
      label: string;
      payload?: string;
      mode: OrbitUiMode;
    };

export interface OrbitUiMetricEntry {
  label: string;
  expr: string;
  unit?: string;
}

export type OrbitUiFlowItem =
  | {
      type: 'seg';
      id: string;
      label: string;
      options: OrbitUiOption[];
      defaultValue: string;
      variant: 'pills' | 'rows';
      mode: OrbitUiMode;
    }
  | {
      type: 'switch';
      id: string;
      label: string;
      sub?: string;
      defaultValue: boolean;
      mode: OrbitUiMode;
    }
  | {
      type: 'checks';
      id: string;
      label: string;
      options: OrbitUiOption[];
      defaultValue: string[];
      mode: OrbitUiMode;
    }
  | {
      type: 'slider';
      id: string;
      label: string;
      min: number;
      max: number;
      step: number;
      defaultValue: number;
      unit?: string;
      mode: OrbitUiMode;
    }
  | {
      type: 'input';
      id: string;
      label: string;
      placeholder?: string;
      defaultValue: string;
      mode: OrbitUiMode;
    }
  | {
      type: 'metric';
      id: string;
      items: OrbitUiMetricEntry[];
      mode: OrbitUiMode;
    }
  | {
      type: 'action';
      id: string;
      label: string;
      payload?: string;
      mode: OrbitUiMode;
    };

export interface OrbitUiFenceMeta {
  groupId?: string;
  blockId: string;
  mode: OrbitUiMode;
  explicitMode?: OrbitUiMode;
}

export interface ScannedOrbitUiFence {
  ordinal: number;
  startLine: number;
  endLine: number;
  closed: boolean;
  infoRest: string;
  meta: OrbitUiFenceMeta;
  body: string;
}

export interface ParsedOrbitUiFlow {
  items: OrbitUiFlowItem[];
  hasPendingTail: boolean;
}

export interface StagedOrbitUiAdjustment {
  taskId: string;
  rootMessageId: string;
  controlId: string;
  label: string;
  displayValue: string;
  rawValue: OrbitUiValue;
  updatedAt: number;
  stageSeq?: number;
}

export interface OrbitUiDeliveryStatus {
  phase: 'armed' | 'sending' | 'synced' | 'error';
  channel: OrbitUiDeliveryChannel;
  text: string;
  updatedAt: number;
}

export interface OrbitUiTaskChannel {
  isBusy: () => boolean;
  canInjectInTurn: () => boolean;
  isReadOnly?: () => boolean;
  onDelivered?: () => void;
}

export interface OrbitUiValueConstraint {
  min?: number;
  max?: number;
  step?: number;
  options?: readonly OrbitUiOption[];
}

export interface OrbitUiStoreSnapshot {
  version: number;
  messageValues: Readonly<Record<string, Readonly<Record<string, OrbitUiValue>>>>;
  groupValues: Readonly<Record<string, Readonly<Record<string, OrbitUiValue>>>>;
  stagedByTask: Readonly<Record<string, readonly StagedOrbitUiAdjustment[]>>;
  statusByScope: Readonly<Record<string, OrbitUiDeliveryStatus>>;
}

interface StoredScopeEntry {
  values: Record<string, OrbitUiValue>;
  latestOrder?: OrbitUiMessageOrder;
  updatedAt: number;
}

interface PendingDeliveryEntry {
  controlId: string;
  label: string;
  displayValue: string;
  rawValue?: OrbitUiValue;
  updatedAt: number;
}

interface PendingDeliveryBucket {
  taskId: string;
  rootMessageId: string;
  channel: OrbitUiDeliveryChannel;
  entries: Map<string, PendingDeliveryEntry>;
  actionNote?: { label: string; payload?: string };
  contextSnapshot?: PendingDeliveryEntry[];
  timer: ReturnType<typeof setTimeout> | null;
}

function utf8ByteLength(input: string): number {
  if (typeof TextEncoder !== 'undefined') {
    return new TextEncoder().encode(input).byteLength;
  }
  let bytes = 0;
  for (let i = 0; i < input.length; i++) {
    const code = input.charCodeAt(i);
    if (code < 0x80) bytes += 1;
    else if (code < 0x800) bytes += 2;
    else if (code >= 0xd800 && code <= 0xdbff) {
      bytes += 4;
      i += 1;
    } else bytes += 3;
  }
  return bytes;
}

function truncateUtf8Bytes(input: string, maxBytes: number): string {
  if (maxBytes <= 0) return '';
  if (utf8ByteLength(input) <= maxBytes) return input;
  let used = 0;
  let end = 0;
  for (let i = 0; i < input.length; ) {
    const cp = input.codePointAt(i)!;
    const step = cp > 0xffff ? 2 : 1;
    const charBytes = cp < 0x80 ? 1 : cp < 0x800 ? 2 : cp < 0x10000 ? 3 : 4;
    if (used + charBytes > maxBytes) break;
    used += charBytes;
    i += step;
    end = i;
  }
  return input.slice(0, end);
}

function clampOrbitUiValueBytes(value: OrbitUiValue, maxBytes = ORBIT_UI_MAX_VALUE_BYTES): OrbitUiValue {
  if (typeof value === 'string') {
    return truncateUtf8Bytes(value, maxBytes);
  }
  if (Array.isArray(value)) {
    const out: string[] = [];
    let remaining = maxBytes;
    for (const item of value) {
      if (remaining <= 0) break;
      const clamped = truncateUtf8Bytes(item, remaining);
      const b = utf8ByteLength(clamped);
      if (b === 0 && item.length > 0) break;
      out.push(clamped);
      remaining -= b + 3;
    }
    return out;
  }
  return value;
}

export function compareOrbitUiOrder(a?: OrbitUiMessageOrder, b?: OrbitUiMessageOrder): number {
  const aSeq = a?.seq !== undefined && Number.isFinite(a.seq) && a.seq > 0 ? a.seq : 0;
  const bSeq = b?.seq !== undefined && Number.isFinite(b.seq) && b.seq > 0 ? b.seq : 0;
  if (aSeq > 0 && bSeq > 0) {
    return aSeq !== bSeq ? aSeq - bSeq : (a?.ordinal ?? 0) - (b?.ordinal ?? 0);
  }
  const aTime = a?.createdAt !== undefined && Number.isFinite(a.createdAt) && a.createdAt > 0 ? a.createdAt : 0;
  const bTime = b?.createdAt !== undefined && Number.isFinite(b.createdAt) && b.createdAt > 0 ? b.createdAt : 0;
  if (aTime > 0 && bTime > 0) {
    return aTime !== bTime ? aTime - bTime : (a?.ordinal ?? 0) - (b?.ordinal ?? 0);
  }
  return 0;
}

export function makeOrbitUiControlKey(taskId: string, rootMessageId: string, controlId: string): string {
  return `${workspaceKey('ui')}:${taskId}:${rootMessageId}:${controlId}`;
}

export function makeOrbitUiMessageScopeKey(taskId: string, rootMessageId: string): string {
  return `${workspaceKey('ui')}:${taskId}:${rootMessageId}`;
}

export function makeOrbitUiGroupScopeKey(taskId: string, groupId: string): string {
  return `${workspaceKey('ui')}:group:${taskId}:${groupId}`;
}

export function makeOrbitUiDeliveryScopeKey(
  taskId: string,
  rootMessageId: string,
  channel: OrbitUiDeliveryChannel,
): string {
  return `${taskId}:${rootMessageId}:${channel}`;
}

function parseMode(raw: unknown): OrbitUiMode | undefined {
  if (typeof raw !== 'string') return undefined;
  const v = raw.trim().toLowerCase();
  if (v === 'async' || v === 'sync' || v === 'inbox') return v;
  return undefined;
}

function parseBool(raw: unknown, fallback = false): boolean {
  if (typeof raw === 'boolean') return raw;
  if (typeof raw === 'number') return raw !== 0;
  if (typeof raw === 'string') {
    const v = raw.trim().toLowerCase();
    if (v === 'true' || v === '1' || v === 'yes' || v === 'on') return true;
    if (v === 'false' || v === '0' || v === 'no' || v === 'off') return false;
  }
  return fallback;
}

function parseFiniteNum(raw: unknown): number | undefined {
  if (typeof raw === 'number') return Number.isFinite(raw) ? raw : undefined;
  if (typeof raw === 'string' && raw.trim() !== '') {
    const n = Number(raw.trim());
    return Number.isFinite(n) ? n : undefined;
  }
  return undefined;
}

export function clampStepNumber(val: number, min?: number, max?: number, step?: number): number {
  let next = Number.isFinite(val) ? val : (min ?? 0);
  if (min !== undefined && Number.isFinite(min)) next = Math.max(min, next);
  if (max !== undefined && Number.isFinite(max)) next = Math.min(max, next);
  if (step !== undefined && Number.isFinite(step) && step > 0) {
    const base = min !== undefined && Number.isFinite(min) ? min : 0;
    const steps = Math.round((next - base) / step);
    const snapped = base + steps * step;
    const dec = step.toString().includes('.') ? step.toString().split('.')[1].length : 0;
    next = Number(snapped.toFixed(Math.min(6, dec)));
    if (min !== undefined && Number.isFinite(min)) next = Math.max(min, next);
    if (max !== undefined && Number.isFinite(max)) next = Math.min(max, next);
  }
  return next;
}

function tokenizeAttributes(src: string): Array<{ key?: string; value: string }> {
  const tokens: Array<{ key?: string; value: string }> = [];
  let i = 0;
  const n = src.length;
  while (i < n) {
    while (i < n && /\s/.test(src[i])) i++;
    if (i >= n) break;
    const start = i;
    while (i < n && !/[\s=]/.test(src[i])) i++;
    const head = src.slice(start, i);
    if (i < n && src[i] === '=') {
      i++;
      let val = '';
      if (i < n && (src[i] === '"' || src[i] === "'")) {
        const quote = src[i++];
        const valStart = i;
        while (i < n && src[i] !== quote) {
          if (src[i] === '\\' && i + 1 < n) i += 2;
          else i++;
        }
        val = src.slice(valStart, i).replace(/\\(["'\\])/g, '$1');
        if (i < n && src[i] === quote) i++;
      } else {
        const valStart = i;
        while (i < n && !/\s/.test(src[i])) i++;
        val = src.slice(valStart, i);
      }
      tokens.push({ key: head.toLowerCase(), value: val });
    } else if (head) {
      tokens.push({ value: head });
    }
  }
  return tokens;
}

export function parseOrbitUiInlineTag(rawTag: string, ordinal: number): OrbitUiInlineSpec | null {
  if (!rawTag.startsWith('{{ui:') || !rawTag.endsWith('}}')) return null;
  const inner = rawTag.slice(5, -2).trim();
  if (!inner) return null;
  const spIdx = inner.search(/\s/);
  const kindRaw = (spIdx >= 0 ? inner.slice(0, spIdx) : inner).toLowerCase();
  const attrSrc = spIdx >= 0 ? inner.slice(spIdx + 1).trim() : '';
  const tokens = tokenizeAttributes(attrSrc);
  const attrs: Record<string, string> = {};
  for (const tok of tokens) {
    if (tok.key) {
      attrs[tok.key] = tok.value;
    }
  }

  const rawId = attrs.id?.trim() ?? '';
  const id = rawId && VALID_ID_RE.test(rawId) ? rawId : `inl-${ordinal}`;
  const label = attrs.label?.trim() || undefined;
  const explicitMode = parseMode(attrs.mode);

  if (kindRaw === 'seg') {
    const rawOpts = attrs.options?.trim() ?? '';
    if (!rawOpts) return null;
    let starredValue: string | undefined;
    const options: OrbitUiOption[] = [];
    for (const part of rawOpts.split('|')) {
      let item = part.trim();
      if (!item) continue;
      let isDefault = false;
      if (item.endsWith('*') && item.length > 1) {
        isDefault = true;
        item = item.slice(0, -1).trim();
      }
      if (!item) continue;
      if (isDefault && starredValue === undefined) starredValue = item;
      options.push({ value: item, label: item });
    }
    if (options.length === 0) return null;
    const explicitVal = attrs.value?.trim() || attrs.default?.trim();
    const defaultValue =
      explicitVal && options.some((o) => o.value === explicitVal)
        ? explicitVal
        : (starredValue ?? options[0].value);
    return {
      kind: 'seg',
      id,
      ...(label ? { label } : {}),
      options,
      defaultValue,
      mode: explicitMode ?? 'async',
    };
  }

  if (kindRaw === 'toggle' || kindRaw === 'switch') {
    const rawVal = attrs.value !== undefined ? attrs.value : attrs.default;
    return {
      kind: 'toggle',
      id,
      label: label || id,
      defaultValue: parseBool(rawVal, false),
      mode: explicitMode ?? 'async',
    };
  }

  if (kindRaw === 'num') {
    const min = parseFiniteNum(attrs.min);
    const max = parseFiniteNum(attrs.max);
    const rawStep = parseFiniteNum(attrs.step);
    const step = rawStep !== undefined && rawStep > 0 ? rawStep : 1;
    const rawVal = parseFiniteNum(attrs.value !== undefined ? attrs.value : attrs.default);
    const defaultValue = clampStepNumber(rawVal ?? min ?? 0, min, max, step);
    const unit = attrs.unit?.trim() || undefined;
    return {
      kind: 'num',
      id,
      ...(label ? { label } : {}),
      ...(min !== undefined ? { min } : {}),
      ...(max !== undefined ? { max } : {}),
      step,
      defaultValue,
      ...(unit ? { unit } : {}),
      mode: explicitMode ?? 'async',
    };
  }

  if (kindRaw === 'action') {
    const payload = attrs.payload?.trim() || undefined;
    return {
      kind: 'action',
      id,
      label: label || id,
      ...(payload ? { payload } : {}),
      mode: explicitMode ?? 'sync',
    };
  }

  return null;
}

/**
 * Finds the matching `}}` closing index for a `{{ui:` tag starting at `startIdx`,
 * respecting single/double quoted attribute strings. Returns `-1` if unclosed.
 */
function findInlineUiTagClose(src: string, startIdx: number): number {
  let i = startIdx + 5; // after "{{ui:"
  const n = src.length;
  let quote: string | null = null;
  while (i < n) {
    const ch = src[i];
    if (quote) {
      if (ch === '\\' && i + 1 < n) {
        i += 2;
        continue;
      }
      if (ch === quote) quote = null;
      i++;
      continue;
    }
    if (ch === '"' || ch === "'") {
      quote = ch;
      i++;
      continue;
    }
    if (ch === '\n' && i + 1 < n && src[i + 1] === '\n') {
      return -1;
    }
    if (ch === '}' && i + 1 < n && src[i + 1] === '}') {
      return i + 2;
    }
    i++;
  }
  return -1;
}

/**
 * Strips any unclosed trailing `{{ui:...` tag (outside fenced code blocks and inline backtick code spans)
 * while streaming so partial inline markup never flashes raw syntax before `}}` arrives.
 */
export function stripStreamingIncompleteOrbitUiTail(markdown: string): string {
  if (!markdown || !markdown.includes('{{')) return markdown;
  const n = markdown.length;
  let i = 0;
  let atLineStart = true;
  let inFence = false;
  let fenceChar = '';
  let fenceLen = 0;
  let unclosedStart = -1;

  while (i < n) {
    if (atLineStart) {
      let lineEnd = markdown.indexOf('\n', i);
      if (lineEnd === -1) lineEnd = n;
      const line = markdown.slice(i, lineEnd).replace(/\r$/, '');
      if (!inFence) {
        const openMatch = /^ {0,3}(`{3,}|~{3,})([^\r\n]*)$/.exec(line);
        if (openMatch && !(openMatch[1][0] === '`' && (openMatch[2] ?? '').includes('`'))) {
          inFence = true;
          fenceChar = openMatch[1][0];
          fenceLen = openMatch[1].length;
          i = lineEnd < n ? lineEnd + 1 : n;
          atLineStart = true;
          continue;
        }
      } else {
        const closeMatch = /^ {0,3}(`{3,}|~{3,})\s*$/.exec(line);
        if (closeMatch && closeMatch[1][0] === fenceChar && closeMatch[1].length >= fenceLen) {
          inFence = false;
          fenceChar = '';
          fenceLen = 0;
        }
        i = lineEnd < n ? lineEnd + 1 : n;
        atLineStart = true;
        continue;
      }
    }

    const ch = markdown[i];
    if (ch === '\n') {
      atLineStart = true;
      i++;
      continue;
    }
    atLineStart = false;

    // Skip inline backtick code spans; protect an unclosed code span in the trailing streaming paragraph
    // so half-streamed code examples like `` `{{ui:action ...}} `` never momentarily mount as live controls.
    if (ch === '`') {
      let ticks = 0;
      while (i + ticks < n && markdown[i + ticks] === '`') ticks++;
      const delim = '`'.repeat(ticks);
      let search = i + ticks;
      let closedSpan = false;
      while (search < n) {
        const idx = markdown.indexOf(delim, search);
        if (idx === -1) break;
        const beforeOk = idx === 0 || markdown[idx - 1] !== '`';
        const afterOk = idx + ticks >= n || markdown[idx + ticks] !== '`';
        if (beforeOk && afterOk) {
          i = idx + ticks;
          closedSpan = true;
          break;
        }
        search = idx + 1;
      }
      if (!closedSpan) {
        const tail = markdown.slice(i + ticks);
        // Inline code spans cannot cross paragraph breaks; if a blank line follows, treat backticks as literal prose.
        if (/\r?\n[ \t]*\r?\n/.test(tail)) {
          i += ticks;
          continue;
        }
        if (tail.includes('{{')) {
          let trailingTicks = 0;
          while (trailingTicks < tail.length && tail[tail.length - 1 - trailingTicks] === '`') {
            trailingTicks++;
          }
          const need = trailingTicks > 0 && trailingTicks < ticks ? ticks - trailingTicks : ticks;
          return `${markdown}${trailingTicks >= ticks ? ' ' : ''}${'`'.repeat(need)}`;
        }
        return markdown;
      }
      continue;
    }

    if (ch === '{' && markdown[i + 1] === '{') {
      const rest = markdown.slice(i);
      if (rest.startsWith('{{ui:')) {
        const end = findInlineUiTagClose(markdown, i);
        if (end !== -1) {
          i = end;
          continue;
        }
        unclosedStart = i;
        break;
      }
      // Hide tiny incomplete prefix right at EOF (`{{u` or `{{ui`).
      if (rest === '{{u' || rest === '{{ui') {
        unclosedStart = i;
        break;
      }
    }
    i++;
  }

  if (unclosedStart >= 0) {
    return markdown.slice(0, unclosedStart);
  }
  return markdown;
}

interface MdastNodeLike {
  type: string;
  value?: string;
  children?: MdastNodeLike[];
  data?: Record<string, unknown>;
}

/**
 * Custom remark AST transform walking `text` nodes ONLY (never `code`, `inlineCode`, or `html`)
 * to replace closed `{{ui:...}}` tags with phrasing `<span data-orbit-ui-inline="...">` nodes.
 */
export function remarkOrbitUiInline() {
  return (tree: MdastNodeLike) => {
    let ordinal = 0;
    const walk = (node: MdastNodeLike) => {
      if (!node || !Array.isArray(node.children)) return;
      if (node.type === 'code' || node.type === 'inlineCode' || node.type === 'html') return;

      const nextChildren: MdastNodeLike[] = [];
      for (const child of node.children) {
        if (child.type === 'text' && typeof child.value === 'string' && child.value.includes('{{ui:')) {
          const text = child.value;
          let cursor = 0;
          let replaced = false;
          while (cursor < text.length) {
            const idx = text.indexOf('{{ui:', cursor);
            if (idx === -1) {
              if (cursor < text.length) {
                nextChildren.push({ type: 'text', value: text.slice(cursor) });
              }
              break;
            }
            const end = findInlineUiTagClose(text, idx);
            if (end === -1) {
              nextChildren.push({ type: 'text', value: text.slice(cursor) });
              break;
            }
            const rawTag = text.slice(idx, end);
            const spec = parseOrbitUiInlineTag(rawTag, ordinal);
            if (!spec) {
              // Invalid tag stays literal text.
              nextChildren.push({ type: 'text', value: text.slice(cursor, end) });
              cursor = end;
              continue;
            }
            if (idx > cursor) {
              nextChildren.push({ type: 'text', value: text.slice(cursor, idx) });
            }
            ordinal += 1;
            replaced = true;
            nextChildren.push({
              type: 'orbitUiInline',
              data: {
                hName: 'span',
                hProperties: {
                  'data-orbit-ui-inline': JSON.stringify(spec),
                },
              },
            });
            cursor = end;
          }
          if (!replaced && cursor === 0) {
            nextChildren.push(child);
          }
        } else {
          walk(child);
          nextChildren.push(child);
        }
      }
      node.children = nextChildren;
    };
    walk(tree);
  };
}

export function parseOrbitUiFenceInfo(infoRest: string, ordinal: number): OrbitUiFenceMeta {
  const tokens = tokenizeAttributes(infoRest.trim());
  let groupId: string | undefined;
  let explicitMode: OrbitUiMode | undefined;
  for (const tok of tokens) {
    if (!tok.key) {
      const m = parseMode(tok.value);
      if (m) explicitMode = m;
      continue;
    }
    if (tok.key === 'id') {
      const candidate = tok.value.trim();
      if (candidate && VALID_ID_RE.test(candidate)) {
        groupId = candidate;
      }
    } else if (tok.key === 'mode') {
      const m = parseMode(tok.value);
      if (m) explicitMode = m;
    }
  }
  return {
    ...(groupId ? { groupId } : {}),
    blockId: groupId ?? `ui-${ordinal}`,
    mode: explicitMode ?? 'async',
    ...(explicitMode ? { explicitMode } : {}),
  };
}

/**
 * Scans CommonMark fenced `orbit-ui` blocks (ignoring nested fences inside markdown examples).
 */
export function scanOrbitUiFences(markdown: string): ScannedOrbitUiFence[] {
  const results: ScannedOrbitUiFence[] = [];
  if (!markdown || !markdown.includes('orbit-ui')) return results;

  const lines = markdown.split(/\r?\n/);
  let inFence = false;
  let openChar = '';
  let openLen = 0;
  let isOrbitUi = false;
  let startLine = 0;
  let infoRest = '';
  let bodyLines: string[] = [];
  let ordinal = 0;

  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    if (!inFence) {
      const m = /^ {0,3}(`{3,}|~{3,})([^\r\n]*)$/.exec(line);
      if (!m) continue;
      const marker = m[1];
      const info = m[2] ?? '';
      if (marker[0] === '`' && info.includes('`')) continue;
      inFence = true;
      openChar = marker[0];
      openLen = marker.length;
      const trimmedInfo = info.trim();
      const spIdx = trimmedInfo.search(/\s/);
      const lang = (spIdx >= 0 ? trimmedInfo.slice(0, spIdx) : trimmedInfo).toLowerCase();
      isOrbitUi = lang === 'orbit-ui';
      startLine = i + 1;
      infoRest = spIdx >= 0 ? trimmedInfo.slice(spIdx + 1).trim() : '';
      bodyLines = [];
      continue;
    }

    const closeMatch = /^ {0,3}(`{3,}|~{3,})\s*$/.exec(line);
    if (closeMatch && closeMatch[1][0] === openChar && closeMatch[1].length >= openLen) {
      if (isOrbitUi) {
        results.push({
          ordinal,
          startLine,
          endLine: i + 1,
          closed: true,
          infoRest,
          meta: parseOrbitUiFenceInfo(infoRest, ordinal),
          body: bodyLines.join('\n'),
        });
        ordinal += 1;
      }
      inFence = false;
      openChar = '';
      openLen = 0;
      isOrbitUi = false;
      bodyLines = [];
      continue;
    }

    if (isOrbitUi) {
      bodyLines.push(line);
    }
  }

  if (inFence && isOrbitUi) {
    results.push({
      ordinal,
      startLine,
      endLine: lines.length,
      closed: false,
      infoRest,
      meta: parseOrbitUiFenceInfo(infoRest, ordinal),
      body: bodyLines.join('\n'),
    });
  }

  return results;
}

function normalizeOptions(raw: unknown): OrbitUiOption[] {
  if (!Array.isArray(raw)) return [];
  const opts: OrbitUiOption[] = [];
  for (const entry of raw) {
    if (typeof entry === 'string') {
      const v = entry.trim();
      if (v) opts.push({ value: v, label: v });
    } else if (typeof entry === 'number' && Number.isFinite(entry)) {
      const v = String(entry);
      opts.push({ value: v, label: v });
    } else if (entry && typeof entry === 'object' && !Array.isArray(entry)) {
      const o = entry as Record<string, unknown>;
      const value = typeof o.value === 'string'
        ? o.value.trim()
        : typeof o.value === 'number' && Number.isFinite(o.value)
          ? String(o.value)
          : '';
      if (!value) continue;
      const label = typeof o.label === 'string' && o.label.trim() ? o.label.trim() : value;
      const sub = typeof o.sub === 'string' && o.sub.trim() ? o.sub.trim() : undefined;
      opts.push({ value, label, ...(sub ? { sub } : {}) });
    }
  }
  return opts;
}

function normalizeFlowObject(
  raw: unknown,
  idx: number,
  blockOrdinal: number,
  defaultMode: OrbitUiMode,
  explicitBlockMode?: OrbitUiMode,
): OrbitUiFlowItem | null {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return null;
  const obj = raw as Record<string, unknown>;
  const typeRaw = typeof obj.type === 'string' ? obj.type.trim().toLowerCase() : '';
  if (!typeRaw) return null;

  const rawId = typeof obj.id === 'string' ? obj.id.trim() : '';
  const fallbackId = blockOrdinal === 0 ? `row-${idx}` : `b${blockOrdinal}-row-${idx}`;
  const id = rawId && VALID_ID_RE.test(rawId) ? rawId : fallbackId;
  const itemMode = parseMode(obj.mode);
  const resolvedMode = itemMode ?? defaultMode;
  const label = typeof obj.label === 'string' ? obj.label.trim() : '';

  if (typeRaw === 'seg' || typeRaw === 'choice') {
    const options = normalizeOptions(obj.options);
    if (options.length === 0) return null;
    const rawVal =
      typeof obj.value === 'string'
        ? obj.value.trim()
        : typeof obj.value === 'number' && Number.isFinite(obj.value)
          ? String(obj.value)
          : '';
    const defaultValue = options.some((o) => o.value === rawVal) ? rawVal : options[0].value;
    const rawVariant = typeof obj.variant === 'string' ? obj.variant.trim().toLowerCase() : '';
    const variant: 'pills' | 'rows' =
      rawVariant === 'rows' || rawVariant === 'pills'
        ? rawVariant
        : options.some((o) => Boolean(o.sub))
          ? 'rows'
          : 'pills';
    return {
      type: 'seg',
      id,
      label: label || id,
      options,
      defaultValue,
      variant,
      mode: resolvedMode,
    };
  }

  if (typeRaw === 'switch' || typeRaw === 'toggle') {
    const sub = typeof obj.sub === 'string' && obj.sub.trim() ? obj.sub.trim() : undefined;
    const rawVal = obj.value !== undefined ? obj.value : obj.default;
    return {
      type: 'switch',
      id,
      label: label || id,
      ...(sub ? { sub } : {}),
      defaultValue: parseBool(rawVal, false),
      mode: resolvedMode,
    };
  }

  if (typeRaw === 'checks') {
    const options = normalizeOptions(obj.options);
    if (options.length === 0) return null;
    const validSet = new Set(options.map((o) => o.value));
    const defaultValue = Array.isArray(obj.value)
      ? obj.value
          .map((x) => (typeof x === 'string' ? x.trim() : typeof x === 'number' ? String(x) : ''))
          .filter((x) => x && validSet.has(x))
      : [];
    return {
      type: 'checks',
      id,
      label: label || id,
      options,
      defaultValue: [...new Set(defaultValue)],
      mode: resolvedMode,
    };
  }

  if (typeRaw === 'slider') {
    const min = parseFiniteNum(obj.min) ?? 0;
    const rawMax = parseFiniteNum(obj.max) ?? 100;
    const max = rawMax > min ? rawMax : min + 1;
    const rawStep = parseFiniteNum(obj.step);
    const step = rawStep !== undefined && rawStep > 0 ? rawStep : 1;
    const rawVal = parseFiniteNum(obj.value !== undefined ? obj.value : obj.default);
    const defaultValue = clampStepNumber(rawVal ?? min, min, max, step);
    const unit = typeof obj.unit === 'string' && obj.unit.trim() ? obj.unit.trim() : undefined;
    return {
      type: 'slider',
      id,
      label: label || id,
      min,
      max,
      step,
      defaultValue,
      ...(unit ? { unit } : {}),
      mode: resolvedMode,
    };
  }

  if (typeRaw === 'input') {
    const placeholder = typeof obj.placeholder === 'string' ? obj.placeholder.trim() : undefined;
    const defaultValue = typeof obj.value === 'string' ? obj.value : '';
    return {
      type: 'input',
      id,
      label: label || id,
      ...(placeholder ? { placeholder } : {}),
      defaultValue,
      mode: resolvedMode,
    };
  }

  if (typeRaw === 'metric') {
    const rawItems = Array.isArray(obj.items) ? obj.items : [];
    const items: OrbitUiMetricEntry[] = [];
    for (const entry of rawItems) {
      if (items.length >= 12) break;
      if (!entry || typeof entry !== 'object' || Array.isArray(entry)) continue;
      const m = entry as Record<string, unknown>;
      const mLabel = typeof m.label === 'string' ? m.label.trim() : '';
      const expr = typeof m.expr === 'string' ? m.expr.trim() : '';
      if (!mLabel || !expr) continue;
      const unit = typeof m.unit === 'string' && m.unit.trim() ? m.unit.trim() : undefined;
      items.push({ label: mLabel, expr, ...(unit ? { unit } : {}) });
    }
    if (items.length === 0) return null;
    return {
      type: 'metric',
      id,
      items,
      mode: resolvedMode,
    };
  }

  if (typeRaw === 'action') {
    const payload = typeof obj.payload === 'string' && obj.payload.trim() ? obj.payload.trim() : undefined;
    const actionMode = itemMode ?? explicitBlockMode ?? 'sync';
    return {
      type: 'action',
      id,
      label: label || id,
      ...(payload ? { payload } : {}),
      mode: actionMode,
    };
  }

  return null;
}

/**
 * Progressive streaming parser supporting NDJSON (1 JSON object per line),
 * closed or streaming JSON arrays `[...]`, and single/multi-line JSON objects.
 * Silently ignores any incomplete trailing JSON line/object while `streaming === true`.
 */
export function parseOrbitUiFlowBody(
  body: string,
  defaultMode: OrbitUiMode,
  streaming: boolean,
  blockOrdinal = 0,
  explicitBlockMode?: OrbitUiMode,
): ParsedOrbitUiFlow {
  const trimmed = body.trim();
  if (!trimmed) {
    return { items: [], hasPendingTail: streaming };
  }

  const rawObjects: unknown[] = [];
  let hasPendingTail = false;

  // Fast path for a complete single JSON array or single JSON object.
  if (trimmed.startsWith('[') || trimmed.startsWith('{')) {
    try {
      const whole = JSON.parse(trimmed) as unknown;
      if (Array.isArray(whole)) {
        for (const el of whole) {
          if (rawObjects.length >= ORBIT_UI_MAX_CONTROLS_PER_BLOCK) break;
          rawObjects.push(el);
        }
        const items: OrbitUiFlowItem[] = [];
        for (let i = 0; i < rawObjects.length; i++) {
          const norm = normalizeFlowObject(rawObjects[i], items.length, blockOrdinal, defaultMode, explicitBlockMode);
          if (norm) items.push(norm);
        }
        return { items, hasPendingTail: false };
      }
      if (whole && typeof whole === 'object') {
        const norm = normalizeFlowObject(whole, 0, blockOrdinal, defaultMode, explicitBlockMode);
        return { items: norm ? [norm] : [], hasPendingTail: false };
      }
    } catch {
      // Fall through to streaming object/NDJSON extraction.
    }
  }

  // Extract balanced top-level JSON objects (`{...}`) progressively across NDJSON lines or partial JSON arrays.
  let i = 0;
  const n = body.length;
  let inArrayWrapper = false;
  while (i < n && /\s/.test(body[i])) i++;
  if (i < n && body[i] === '[') {
    inArrayWrapper = true;
    i++;
  }

  while (i < n && rawObjects.length < ORBIT_UI_MAX_CONTROLS_PER_BLOCK) {
    while (i < n && (/[\s,]/.test(body[i]) || (inArrayWrapper && body[i] === ']'))) {
      i++;
    }
    if (i >= n) break;

    if (body[i] !== '{') {
      // Skip malformed line to keep valid subsequent NDJSON lines mounting cleanly.
      const nl = body.indexOf('\n', i);
      if (nl === -1) {
        hasPendingTail = streaming;
        break;
      }
      i = nl + 1;
      continue;
    }

    const start = i;
    let depth = 0;
    let inString = false;
    let escaped = false;
    let end = -1;

    while (i < n) {
      const ch = body[i];
      if (inString) {
        if (escaped) {
          escaped = false;
        } else if (ch === '\\') {
          escaped = true;
        } else if (ch === '"') {
          inString = false;
        }
      } else {
        if (ch === '"') {
          inString = true;
        } else if (ch === '{') {
          depth += 1;
        } else if (ch === '}') {
          depth -= 1;
          if (depth === 0) {
            end = i + 1;
            i = end;
            break;
          }
        }
      }
      i++;
    }

    if (end === -1) {
      // Incomplete trailing JSON object at EOF.
      hasPendingTail = streaming;
      break;
    }

    const slice = body.slice(start, end);
    try {
      const parsed = JSON.parse(slice) as unknown;
      rawObjects.push(parsed);
    } catch {
      // Ignore invalid JSON object chunk without breaking surrounding items.
    }
  }

  const items: OrbitUiFlowItem[] = [];
  for (let idx = 0; idx < rawObjects.length && items.length < ORBIT_UI_MAX_CONTROLS_PER_BLOCK; idx++) {
    const norm = normalizeFlowObject(rawObjects[idx], items.length, blockOrdinal, defaultMode, explicitBlockMode);
    if (norm) items.push(norm);
  }
  return { items, hasPendingTail };
}

// ============================================================================
// Pure Bounded Recursive-Descent Arithmetic Parser (Zero dynamic code execution)
// ============================================================================

type ExprToken =
  | { kind: 'num'; value: number }
  | { kind: 'var'; name: string }
  | { kind: 'ident'; name: string }
  | { kind: 'op'; value: string }
  | { kind: 'punct'; value: '(' | ')' | ',' | '?' | ':' };

const ALLOWED_EXPR_FUNCS = new Set(['min', 'max', 'round', 'floor', 'ceil', 'abs']);

function tokenizeExpr(
  src: string,
  lookup: (controlId: string) => OrbitUiValue | undefined,
): ExprToken[] | null {
  if (!src || src.length > ORBIT_UI_MAX_EXPR_LENGTH) return null;
  const tokens: ExprToken[] = [];
  let i = 0;
  const n = src.length;

  while (i < n) {
    while (i < n && /\s/.test(src[i])) i++;
    if (i >= n) break;
    if (tokens.length >= ORBIT_UI_MAX_EXPR_TOKENS) return null;

    const ch = src[i];
    const next = i + 1 < n ? src[i + 1] : '';

    // Two-character comparison operators
    if (
      (ch === '<' && next === '=') ||
      (ch === '>' && next === '=') ||
      (ch === '=' && next === '=') ||
      (ch === '!' && next === '=')
    ) {
      tokens.push({ kind: 'op', value: ch + next });
      i += 2;
      continue;
    }

    if (ch === '+' || ch === '-' || ch === '*' || ch === '/' || ch === '%' || ch === '<' || ch === '>') {
      tokens.push({ kind: 'op', value: ch });
      i++;
      continue;
    }

    if (ch === '(' || ch === ')' || ch === ',' || ch === '?' || ch === ':') {
      tokens.push({ kind: 'punct', value: ch });
      i++;
      continue;
    }

    // Numeric literal
    if (/[0-9]/.test(ch) || (ch === '.' && /[0-9]/.test(next))) {
      const start = i;
      let sawDot = false;
      while (i < n) {
        const c = src[i];
        if (c === '.') {
          if (sawDot) return null;
          sawDot = true;
          i++;
        } else if (/[0-9]/.test(c)) {
          i++;
        } else {
          break;
        }
      }
      const val = Number(src.slice(start, i));
      if (!Number.isFinite(val)) return null;
      tokens.push({ kind: 'num', value: val });
      continue;
    }

    // Variable reference: $controlId (supports hyphenated IDs like `$row-0` while preserving tight subtraction `$mem-64`).
    if (ch === '$') {
      i++;
      const start = i;
      if (i >= n || !/[A-Za-z0-9._]/.test(src[i])) return null;
      let baseEnd = i;
      while (baseEnd < n && /[A-Za-z0-9._]/.test(src[baseEnd])) baseEnd++;
      let fullEnd = baseEnd;
      while (fullEnd < n && /[A-Za-z0-9._-]/.test(src[fullEnd])) fullEnd++;
      while (fullEnd > baseEnd && src[fullEnd - 1] === '-') fullEnd--;

      let chosenEnd = baseEnd;
      if (fullEnd > baseEnd) {
        let probeEnd = fullEnd;
        while (probeEnd > baseEnd) {
          const candidate = src.slice(start, probeEnd);
          if (lookup(candidate) !== undefined) {
            chosenEnd = probeEnd;
            break;
          }
          const prevDash = src.lastIndexOf('-', probeEnd - 1);
          if (prevDash <= baseEnd) break;
          probeEnd = prevDash;
        }
      }
      tokens.push({ kind: 'var', name: src.slice(start, chosenEnd) });
      i = chosenEnd;
      continue;
    }

    // Function identifier
    if (/[A-Za-z_]/.test(ch)) {
      const start = i;
      while (i < n && /[A-Za-z0-9_]/.test(src[i])) i++;
      const name = src.slice(start, i);
      if (!ALLOWED_EXPR_FUNCS.has(name)) return null;
      tokens.push({ kind: 'ident', name });
      continue;
    }

    return null;
  }

  return tokens;
}

export function coerceOrbitUiNumericValue(val: OrbitUiValue | undefined): number {
  if (typeof val === 'number') return Number.isFinite(val) ? val : NaN;
  if (typeof val === 'boolean') return val ? 1 : 0;
  if (typeof val === 'string') {
    const trimmed = val.trim();
    if (!trimmed) return 0;
    const n = Number(trimmed);
    return Number.isFinite(n) ? n : NaN;
  }
  if (Array.isArray(val)) return val.length;
  return NaN;
}

/**
 * Evaluates a bounded arithmetic expression using a pure recursive-descent parser.
 * Supports numeric literals, `$controlId` lookups, `+ - * / %`, `( )`,
 * `< <= > >= == !=`, ternary `? :`, and `min/max/round/floor/ceil/abs`.
 */
export function evaluateOrbitUiExpr(
  expr: string,
  lookup: (controlId: string) => OrbitUiValue | undefined,
): number | null {
  const tokens = tokenizeExpr(expr, lookup);
  if (!tokens || tokens.length === 0) return null;

  let pos = 0;
  let depth = 0;
  let failed = false;

  const peek = (): ExprToken | undefined => tokens[pos];
  const consume = (): ExprToken | undefined => tokens[pos++];

  const enter = (): boolean => {
    depth += 1;
    if (depth > ORBIT_UI_MAX_EXPR_DEPTH) {
      failed = true;
      return false;
    }
    return true;
  };
  const leave = () => {
    depth -= 1;
  };

  const parseTernary = (): number => {
    if (!enter()) return NaN;
    const cond = parseEquality();
    const t = peek();
    if (!failed && t?.kind === 'punct' && t.value === '?') {
      consume();
      const thenVal = parseTernary();
      const colon = consume();
      if (!colon || colon.kind !== 'punct' || colon.value !== ':') {
        failed = true;
        leave();
        return NaN;
      }
      const elseVal = parseTernary();
      leave();
      if (failed || !Number.isFinite(cond)) return NaN;
      return cond !== 0 ? thenVal : elseVal;
    }
    leave();
    return cond;
  };

  const parseEquality = (): number => {
    let left = parseComparison();
    while (!failed) {
      const t = peek();
      if (t?.kind === 'op' && (t.value === '==' || t.value === '!=')) {
        consume();
        const right = parseComparison();
        if (!Number.isFinite(left) || !Number.isFinite(right)) return NaN;
        left = t.value === '==' ? (left === right ? 1 : 0) : (left !== right ? 1 : 0);
      } else {
        break;
      }
    }
    return left;
  };

  const parseComparison = (): number => {
    let left = parseAdditive();
    while (!failed) {
      const t = peek();
      if (t?.kind === 'op' && (t.value === '<' || t.value === '<=' || t.value === '>' || t.value === '>=')) {
        consume();
        const right = parseAdditive();
        if (!Number.isFinite(left) || !Number.isFinite(right)) return NaN;
        if (t.value === '<') left = left < right ? 1 : 0;
        else if (t.value === '<=') left = left <= right ? 1 : 0;
        else if (t.value === '>') left = left > right ? 1 : 0;
        else left = left >= right ? 1 : 0;
      } else {
        break;
      }
    }
    return left;
  };

  const parseAdditive = (): number => {
    let left = parseMultiplicative();
    while (!failed) {
      const t = peek();
      if (t?.kind === 'op' && (t.value === '+' || t.value === '-')) {
        consume();
        const right = parseMultiplicative();
        left = t.value === '+' ? left + right : left - right;
      } else {
        break;
      }
    }
    return left;
  };

  const parseMultiplicative = (): number => {
    let left = parseUnary();
    while (!failed) {
      const t = peek();
      if (t?.kind === 'op' && (t.value === '*' || t.value === '/' || t.value === '%')) {
        consume();
        const right = parseUnary();
        if (t.value === '*') left = left * right;
        else if (t.value === '/') left = right === 0 ? NaN : left / right;
        else left = right === 0 ? NaN : left % right;
      } else {
        break;
      }
    }
    return left;
  };

  const parseUnary = (): number => {
    if (!enter()) return NaN;
    const t = peek();
    if (t?.kind === 'op' && (t.value === '+' || t.value === '-')) {
      consume();
      const val = parseUnary();
      leave();
      return t.value === '+' ? +val : -val;
    }
    const res = parsePrimary();
    leave();
    return res;
  };

  const parsePrimary = (): number => {
    const t = peek();
    if (!t) {
      failed = true;
      return NaN;
    }
    if (t.kind === 'num') {
      consume();
      return t.value;
    }
    if (t.kind === 'var') {
      consume();
      return coerceOrbitUiNumericValue(lookup(t.name));
    }
    if (t.kind === 'punct' && t.value === '(') {
      consume();
      const val = parseTernary();
      const close = consume();
      if (!close || close.kind !== 'punct' || close.value !== ')') {
        failed = true;
        return NaN;
      }
      return val;
    }
    if (t.kind === 'ident') {
      consume();
      const open = consume();
      if (!open || open.kind !== 'punct' || open.value !== '(') {
        failed = true;
        return NaN;
      }
      const args: number[] = [];
      if (peek()?.kind !== 'punct' || (peek() as { value?: string })?.value !== ')') {
        while (!failed) {
          args.push(parseTernary());
          const sep = peek();
          if (sep?.kind === 'punct' && sep.value === ',') {
            consume();
            if (args.length >= 16) {
              failed = true;
              return NaN;
            }
            continue;
          }
          break;
        }
      }
      const close = consume();
      if (!close || close.kind !== 'punct' || close.value !== ')') {
        failed = true;
        return NaN;
      }
      if (args.length === 0 || args.some((a) => !Number.isFinite(a))) return NaN;
      switch (t.name) {
        case 'min':
          return Math.min(...args);
        case 'max':
          return Math.max(...args);
        case 'round':
          if (args.length === 1) return Math.round(args[0]);
          if (args.length === 2) {
            const digits = Math.min(6, Math.max(0, Math.round(args[1])));
            const factor = 10 ** digits;
            return Math.round(args[0] * factor) / factor;
          }
          failed = true;
          return NaN;
        case 'floor':
          if (args.length !== 1) {
            failed = true;
            return NaN;
          }
          return Math.floor(args[0]);
        case 'ceil':
          if (args.length !== 1) {
            failed = true;
            return NaN;
          }
          return Math.ceil(args[0]);
        case 'abs':
          if (args.length !== 1) {
            failed = true;
            return NaN;
          }
          return Math.abs(args[0]);
        default:
          failed = true;
          return NaN;
      }
    }
    failed = true;
    return NaN;
  };

  const result = parseTernary();
  if (failed || pos !== tokens.length || !Number.isFinite(result)) return null;
  return result;
}

// ============================================================================
// Formatting Helpers
// ============================================================================

export function formatOrbitUiValue(
  value: OrbitUiValue,
  opts?: { unit?: string; options?: readonly OrbitUiOption[] },
): string {
  if (typeof value === 'boolean') return value ? '开启' : '关闭';
  if (typeof value === 'number') {
    return opts?.unit ? `${value} ${opts.unit}` : String(value);
  }
  if (Array.isArray(value)) {
    if (value.length === 0) return '无';
    const labelMap = new Map(opts?.options?.map((o) => [o.value, o.label]) ?? []);
    return value.map((v) => labelMap.get(v) ?? v).join('、');
  }
  const matched = opts?.options?.find((o) => o.value === value);
  return matched ? matched.label : value;
}

export function formatStagedOrbitUiAdjustments(items: readonly StagedOrbitUiAdjustment[]): string {
  if (items.length === 0) return '';
  const lines = items.map((item) => `- ${item.label}: ${item.displayValue}`);
  return `[界面交互调整]\n${lines.join('\n')}`;
}

function formatDeliveryPayload(
  entries: readonly PendingDeliveryEntry[],
  actionNote?: { label: string; payload?: string },
): string {
  const lines = entries.map((e) => `- ${e.label}: ${e.displayValue}`);
  if (actionNote) {
    const head =
      actionNote.payload && actionNote.payload !== actionNote.label
        ? `[界面交互操作] ${actionNote.label}（${actionNote.payload}）`
        : `[界面交互操作] ${actionNote.label}`;
    return lines.length > 0 ? `${head}\n${lines.join('\n')}` : head;
  }
  if (lines.length === 0) return '';
  return `[界面交互调整]\n${lines.join('\n')}`;
}

export function resolveConstrainedValue<T extends OrbitUiValue>(
  candidate: OrbitUiValue | undefined,
  defaultValue: T,
  constraint?: OrbitUiValueConstraint,
): T | undefined {
  if (candidate === undefined) return undefined;
  if (typeof defaultValue === 'boolean') {
    return typeof candidate === 'boolean' ? (candidate as T) : undefined;
  }
  if (typeof defaultValue === 'number') {
    if (typeof candidate !== 'number' || !Number.isFinite(candidate)) return undefined;
    if (
      constraint?.min !== undefined ||
      constraint?.max !== undefined ||
      constraint?.step !== undefined
    ) {
      return clampStepNumber(candidate, constraint.min, constraint.max, constraint.step) as T;
    }
    return candidate as T;
  }
  if (Array.isArray(defaultValue)) {
    if (!Array.isArray(candidate)) return undefined;
    const options = constraint?.options;
    if (!options) return [...candidate] as T;
    const valid = new Set(options.map((o) => o.value));
    const filtered = candidate.filter((v) => typeof v === 'string' && valid.has(v));
    return [...new Set(filtered)] as T;
  }
  if (typeof defaultValue === 'string') {
    if (typeof candidate !== 'string') return undefined;
    const options = constraint?.options;
    if (options && options.length > 0) {
      return options.some((o) => o.value === candidate) ? (candidate as T) : undefined;
    }
    return candidate as T;
  }
  return undefined;
}

const NON_FALLBACK_INJECT_CODES = new Set([
  'CURFEW_ACTIVE',
  'OFFLINE',
  'ERR_TASK_ARCHIVED',
  'ERR_VERIFICATION_REQUIRED',
  'ERR_TASK_CANCELLED',
]);

function isInjectRaceFallbackError(err: unknown): boolean {
  if (!(err instanceof ApiError)) return false;
  if (err.status !== 400 && err.status !== 409) return false;
  return !NON_FALLBACK_INJECT_CODES.has(err.code);
}

// ============================================================================
// Bounded LRU Host Store + Continuous Async / Sync / Inbox Delivery Engine
// ============================================================================

interface PersistedOrbitUiPayload {
  v: 1;
  messages: Record<string, StoredScopeEntry>;
  groups: Record<string, StoredScopeEntry>;
}

const EMPTY_STAGED: readonly StagedOrbitUiAdjustment[] = [];

function createOrbitUiStore() {
  const messageEntries = new Map<string, StoredScopeEntry>();
  const groupEntries = new Map<string, StoredScopeEntry>();
  const defaultsByScope = new Map<string, Record<string, OrbitUiValue>>();
  const stagedByTask = new Map<string, Map<string, StagedOrbitUiAdjustment>>();
  const statusByScope = new Map<string, OrbitUiDeliveryStatus>();
  const statusTimers = new Map<string, ReturnType<typeof setTimeout>>();
  const pendingDeliveries = new Map<string, PendingDeliveryBucket>();
  const taskChannels = new Map<string, OrbitUiTaskChannel>();
  const listeners = new Set<() => void>();

  let version = 0;
  let stageSeqCounter = 0;
  let hydrated = false;
  let cachedSnapshot: OrbitUiStoreSnapshot | null = null;

  const storageKey = () => workspaceKey(ORBIT_UI_STORAGE_KEY_BASE);

  const emit = () => {
    version += 1;
    cachedSnapshot = null;
    for (const fn of listeners) fn();
  };

  const serializeState = (): string => {
    const payload: PersistedOrbitUiPayload = {
      v: 1,
      messages: Object.fromEntries(messageEntries),
      groups: Object.fromEntries(groupEntries),
    };
    return JSON.stringify(payload);
  };

  const evictOldestEntry = (skipKeys?: ReadonlySet<string>): boolean => {
    let oldestKey: string | undefined;
    let oldestKind: 'msg' | 'grp' | null = null;
    let oldestTime = Infinity;
    for (const [k, entry] of messageEntries) {
      if (skipKeys?.has(k)) continue;
      if (entry.updatedAt < oldestTime) {
        oldestTime = entry.updatedAt;
        oldestKey = k;
        oldestKind = 'msg';
      }
    }
    for (const [k, entry] of groupEntries) {
      if (skipKeys?.has(k)) continue;
      if (entry.updatedAt < oldestTime) {
        oldestTime = entry.updatedAt;
        oldestKey = k;
        oldestKind = 'grp';
      }
    }
    if (!oldestKey || !oldestKind) return false;
    if (oldestKind === 'msg') messageEntries.delete(oldestKey);
    else groupEntries.delete(oldestKey);
    return true;
  };

  const enforceBudget = (protectedKeys?: ReadonlySet<string>): string => {
    while (messageEntries.size + groupEntries.size > ORBIT_UI_MAX_ENTRIES) {
      if (!evictOldestEntry(protectedKeys) && !evictOldestEntry()) break;
    }
    let raw = serializeState();
    while (utf8ByteLength(raw) > ORBIT_UI_MAX_BYTES && evictOldestEntry(protectedKeys)) {
      raw = serializeState();
    }
    return raw;
  };

  const persist = (serialized?: string) => {
    if (isPreview || typeof sessionStorage === 'undefined') return;
    try {
      const raw = serialized ?? enforceBudget();
      if (utf8ByteLength(raw) <= ORBIT_UI_MAX_BYTES) {
        sessionStorage.setItem(storageKey(), raw);
      } else {
        sessionStorage.removeItem(storageKey());
      }
    } catch {
      // ignore storage quota errors
    }
  };

  const hydrate = () => {
    if (hydrated) return;
    hydrated = true;
    if (isPreview || typeof sessionStorage === 'undefined') return;
    try {
      const raw = sessionStorage.getItem(storageKey());
      if (!raw || utf8ByteLength(raw) > ORBIT_UI_MAX_BYTES * 2) return;
      const parsed = JSON.parse(raw) as Partial<PersistedOrbitUiPayload>;
      if (!parsed || parsed.v !== 1) return;
      if (parsed.messages && typeof parsed.messages === 'object') {
        for (const [k, v] of Object.entries(parsed.messages)) {
          if (v && typeof v === 'object' && v.values && typeof v.values === 'object') {
            messageEntries.set(k, { values: { ...v.values }, updatedAt: v.updatedAt ?? Date.now() });
          }
        }
      }
      if (parsed.groups && typeof parsed.groups === 'object') {
        for (const [k, v] of Object.entries(parsed.groups)) {
          if (v && typeof v === 'object' && v.values && typeof v.values === 'object') {
            groupEntries.set(k, {
              values: { ...v.values },
              ...(v.latestOrder ? { latestOrder: v.latestOrder } : {}),
              updatedAt: v.updatedAt ?? Date.now(),
            });
          }
        }
      }
      enforceBudget();
    } catch {
      // ignore malformed storage
    }
  };

  const touchMessageEntry = (scopeKey: string): StoredScopeEntry => {
    const existing = messageEntries.get(scopeKey);
    if (existing) {
      messageEntries.delete(scopeKey);
      existing.updatedAt = Date.now();
      messageEntries.set(scopeKey, existing);
      return existing;
    }
    const created: StoredScopeEntry = { values: {}, updatedAt: Date.now() };
    messageEntries.set(scopeKey, created);
    return created;
  };

  const setDeliveryStatus = (
    deliveryKey: string,
    status: OrbitUiDeliveryStatus | null,
    autoFadeMs?: number,
  ) => {
    const prevTimer = statusTimers.get(deliveryKey);
    if (prevTimer !== undefined) {
      clearTimeout(prevTimer);
      statusTimers.delete(deliveryKey);
    }
    if (!status) {
      if (statusByScope.delete(deliveryKey)) emit();
      return;
    }
    statusByScope.set(deliveryKey, status);
    if (autoFadeMs && autoFadeMs > 0) {
      const timer = setTimeout(() => {
        statusTimers.delete(deliveryKey);
        const cur = statusByScope.get(deliveryKey);
        if (cur && cur.updatedAt === status.updatedAt) {
          statusByScope.delete(deliveryKey);
          emit();
        }
      }, autoFadeMs);
      statusTimers.set(deliveryKey, timer);
    }
    emit();
  };

  const clearCommittedStagedRefs = (
    taskId: string,
    refs: readonly { stageKey: string; stageSeq: number }[],
  ) => {
    if (refs.length === 0) return;
    const taskStage = stagedByTask.get(taskId);
    if (!taskStage) return;
    let removed = false;
    for (const ref of refs) {
      const cur = taskStage.get(ref.stageKey);
      if (cur && (cur.stageSeq ?? 0) === ref.stageSeq) {
        taskStage.delete(ref.stageKey);
        removed = true;
      }
    }
    if (taskStage.size === 0) stagedByTask.delete(taskId);
    if (removed) emit();
  };

  const executeDeliveryBucket = async (bucket: PendingDeliveryBucket) => {
    const deliveryKey = makeOrbitUiDeliveryScopeKey(bucket.taskId, bucket.rootMessageId, bucket.channel);
    const channelBinding = taskChannels.get(bucket.taskId);
    if (channelBinding?.isReadOnly?.()) {
      setDeliveryStatus(deliveryKey, null);
      return;
    }

    // For actions, merge current group context snapshot with dirty pending entries by controlId
    // so mixed async + sync controls in the same block are never dropped.
    let entries: PendingDeliveryEntry[];
    if (bucket.actionNote) {
      const merged = new Map<string, PendingDeliveryEntry>();
      for (const snapEntry of bucket.contextSnapshot ?? []) {
        merged.set(snapEntry.controlId, snapEntry);
      }
      for (const dirtyEntry of bucket.entries.values()) {
        merged.set(dirtyEntry.controlId, dirtyEntry);
      }
      entries = [...merged.values()];
    } else {
      entries = [...bucket.entries.values()];
    }
    const message = formatDeliveryPayload(entries, bucket.actionNote);
    if (!message) {
      setDeliveryStatus(deliveryKey, null);
      return;
    }

    // Snapshot matching staged refs strictly for controls present in the final outgoing payload.
    const committedRefs: Array<{ stageKey: string; stageSeq: number }> = [];
    if (bucket.actionNote) {
      const taskStage = stagedByTask.get(bucket.taskId);
      if (taskStage && taskStage.size > 0) {
        for (const entry of entries) {
          const stageKey = `${bucket.rootMessageId}:${entry.controlId}`;
          const staged = taskStage.get(stageKey);
          if (staged) {
            committedRefs.push({ stageKey, stageSeq: staged.stageSeq ?? 0 });
          }
        }
      }
    }

    setDeliveryStatus(deliveryKey, {
      phase: 'sending',
      channel: bucket.channel,
      text: bucket.channel === 'inbox' ? '写入信箱…' : '同步中…',
      updatedAt: Date.now(),
    });

    try {
      assertWorkWrite(true);

      if (isPreview) {
        // Pure in-memory completion with zero network requests in preview mode.
        clearCommittedStagedRefs(bucket.taskId, committedRefs);
        setDeliveryStatus(
          deliveryKey,
          {
            phase: 'synced',
            channel: bucket.channel,
            text: bucket.channel === 'inbox' ? '已入信箱' : '已同步',
            updatedAt: Date.now(),
          },
          STATUS_FADE_MS,
        );
        return;
      }

      if (bucket.channel === 'inbox') {
        await api.busSay({
          to: `task:${bucket.taskId}`,
          body: message,
          priority: 'normal',
          wake: false,
          meta: { no_wake: true },
        });
        clearCommittedStagedRefs(bucket.taskId, committedRefs);
        setDeliveryStatus(
          deliveryKey,
          {
            phase: 'synced',
            channel: 'inbox',
            text: '已入信箱',
            updatedAt: Date.now(),
          },
          STATUS_FADE_MS,
        );
        return;
      }

      // channel === 'sync': mid-turn inject when busy, immediate lightweight wakeup queue when idle.
      const isBusy = channelBinding ? channelBinding.isBusy() : false;
      const canInject = channelBinding ? channelBinding.canInjectInTurn() : true;
      if (isBusy) {
        if (canInject) {
          try {
            await api.followup(bucket.taskId, { message, mode: 'inject' });
          } catch (err) {
            // Only fall back to queue on an explicit Hub inject-race rejection (400/409),
            // never on ambiguous network errors where the first request may already have landed.
            if (!isInjectRaceFallbackError(err)) {
              throw err;
            }
            await api.followup(bucket.taskId, { message, mode: 'queue' });
          }
        } else {
          await api.followup(bucket.taskId, { message, mode: 'queue', deferToNextTurn: true });
        }
      } else {
        await api.followup(bucket.taskId, { message, mode: 'queue' });
      }
      clearCommittedStagedRefs(bucket.taskId, committedRefs);
      channelBinding?.onDelivered?.();
      setDeliveryStatus(
        deliveryKey,
        {
          phase: 'synced',
          channel: 'sync',
          text: '已同步',
          updatedAt: Date.now(),
        },
        STATUS_FADE_MS,
      );
    } catch (err) {
      setDeliveryStatus(
        deliveryKey,
        {
          phase: 'error',
          channel: bucket.channel,
          text: '同步失败',
          updatedAt: Date.now(),
        },
        STATUS_ERROR_FADE_MS,
      );
      toast(errMsg(err), 'err');
    }
  };

  const flushBucket = (deliveryKey: string) => {
    const bucket = pendingDeliveries.get(deliveryKey);
    if (!bucket) return;
    if (bucket.timer !== null) {
      clearTimeout(bucket.timer);
      bucket.timer = null;
    }
    pendingDeliveries.delete(deliveryKey);
    void executeDeliveryBucket(bucket);
  };

  return {
    subscribe(listener: () => void): () => void {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },

    getSnapshot(): OrbitUiStoreSnapshot {
      hydrate();
      if (cachedSnapshot) return cachedSnapshot;
      const messageValues: Record<string, Readonly<Record<string, OrbitUiValue>>> = {};
      for (const [k, entry] of messageEntries) {
        messageValues[k] = { ...entry.values };
      }
      const groupValues: Record<string, Readonly<Record<string, OrbitUiValue>>> = {};
      for (const [k, entry] of groupEntries) {
        groupValues[k] = { ...entry.values };
      }
      const stagedSnap: Record<string, readonly StagedOrbitUiAdjustment[]> = {};
      for (const [tid, map] of stagedByTask) {
        if (map.size > 0) {
          stagedSnap[tid] = [...map.values()];
        }
      }
      const statusSnap: Record<string, OrbitUiDeliveryStatus> = {};
      for (const [k, st] of statusByScope) {
        statusSnap[k] = st;
      }
      cachedSnapshot = {
        version,
        messageValues,
        groupValues,
        stagedByTask: stagedSnap,
        statusByScope: statusSnap,
      };
      return cachedSnapshot;
    },

    bindTaskChannel(taskId: string, channel: OrbitUiTaskChannel): () => void {
      if (!taskId) return () => {};
      taskChannels.set(taskId, channel);
      return () => {
        if (taskChannels.get(taskId) === channel) {
          taskChannels.delete(taskId);
        }
      };
    },

    registerDefaults(taskId: string, rootMessageId: string, defaults: Record<string, OrbitUiValue>): void {
      if (!taskId || !rootMessageId) return;
      const scopeKey = makeOrbitUiMessageScopeKey(taskId, rootMessageId);
      const existing = defaultsByScope.get(scopeKey);
      let changed = false;
      const next: Record<string, OrbitUiValue> = existing ? { ...existing } : {};
      // First-wins population: never overwrite existing keys so duplicate control IDs across
      // sibling blocks in the same message cannot ping-pong emit() in a render loop.
      for (const [id, val] of Object.entries(defaults)) {
        if (!(id in next)) {
          next[id] = val;
          changed = true;
        }
      }
      if (changed) {
        defaultsByScope.set(scopeKey, next);
        while (defaultsByScope.size > ORBIT_UI_MAX_ENTRIES) {
          const oldest = defaultsByScope.keys().next().value;
          if (oldest === undefined) break;
          defaultsByScope.delete(oldest);
        }
        emit();
      }
    },

    resolveControlValue<T extends OrbitUiValue>(params: {
      taskId: string;
      rootMessageId: string;
      controlId: string;
      defaultValue: T;
      groupId?: string;
      constraint?: OrbitUiValueConstraint;
    }): T {
      hydrate();
      const { taskId, rootMessageId, controlId, defaultValue, groupId, constraint } = params;
      const msgScope = makeOrbitUiMessageScopeKey(taskId, rootMessageId);
      const msgEntry = messageEntries.get(msgScope);
      if (msgEntry) {
        const resolved = resolveConstrainedValue(msgEntry.values[controlId], defaultValue, constraint);
        if (resolved !== undefined) return resolved;
      }
      if (groupId) {
        const grpScope = makeOrbitUiGroupScopeKey(taskId, groupId);
        const grpEntry = groupEntries.get(grpScope);
        const resolved = resolveConstrainedValue(grpEntry?.values[controlId], defaultValue, constraint);
        if (resolved !== undefined) return resolved;
      }
      return defaultValue;
    },

    lookupMetricVar(params: {
      taskId: string;
      rootMessageId: string;
      controlId: string;
      groupId?: string;
      resolvedLocalValues?: Readonly<Record<string, OrbitUiValue>>;
    }): OrbitUiValue | undefined {
      hydrate();
      const { taskId, rootMessageId, controlId, groupId, resolvedLocalValues } = params;
      if (resolvedLocalValues && controlId in resolvedLocalValues) {
        return resolvedLocalValues[controlId];
      }
      const msgScope = makeOrbitUiMessageScopeKey(taskId, rootMessageId);
      const msgEntry = messageEntries.get(msgScope);
      if (msgEntry && controlId in msgEntry.values) {
        return msgEntry.values[controlId];
      }
      if (groupId) {
        const grpEntry = groupEntries.get(makeOrbitUiGroupScopeKey(taskId, groupId));
        if (grpEntry && controlId in grpEntry.values) {
          return grpEntry.values[controlId];
        }
      }
      const scopeDefaults = defaultsByScope.get(msgScope);
      if (scopeDefaults && controlId in scopeDefaults) {
        return scopeDefaults[controlId];
      }
      return undefined;
    },

    setControlValue(params: {
      taskId: string;
      rootMessageId: string;
      controlId: string;
      label: string;
      value: OrbitUiValue;
      displayValue: string;
      mode: OrbitUiMode;
      groupId?: string;
      order?: OrbitUiMessageOrder;
      debounceMs?: number;
      deferDelivery?: boolean;
    }): void {
      hydrate();
      const {
        taskId,
        rootMessageId,
        controlId,
        label,
        value,
        displayValue,
        mode,
        groupId,
        order,
        debounceMs,
        deferDelivery = false,
      } = params;
      const boundedValue = clampOrbitUiValueBytes(Array.isArray(value) ? [...value] : value);
      const msgScope = makeOrbitUiMessageScopeKey(taskId, rootMessageId);
      const entry = touchMessageEntry(msgScope);
      entry.values[controlId] = Array.isArray(boundedValue) ? [...boundedValue] : boundedValue;

      const protectedKeys = new Set<string>([msgScope]);
      if (groupId) {
        const grpScope = makeOrbitUiGroupScopeKey(taskId, groupId);
        protectedKeys.add(grpScope);
        const existingGrp = groupEntries.get(grpScope);
        const orderCmp = existingGrp?.latestOrder && order
          ? compareOrbitUiOrder(order, existingGrp.latestOrder)
          : 1;
        if (!existingGrp) {
          groupEntries.set(grpScope, {
            values: { [controlId]: Array.isArray(boundedValue) ? [...boundedValue] : boundedValue },
            latestOrder: order,
            updatedAt: Date.now(),
          });
        } else if (orderCmp >= 0) {
          groupEntries.delete(grpScope);
          existingGrp.values[controlId] = Array.isArray(boundedValue) ? [...boundedValue] : boundedValue;
          if (order) existingGrp.latestOrder = order;
          existingGrp.updatedAt = Date.now();
          groupEntries.set(grpScope, existingGrp);
        }
      }

      const serialized = enforceBudget(protectedKeys);
      const finalStoredValue = entry.values[controlId] ?? boundedValue;
      const effectiveDisplay =
        typeof finalStoredValue === 'string' && finalStoredValue !== value
          ? (finalStoredValue || '（空）')
          : displayValue;

      if (mode === 'async') {
        let taskStage = stagedByTask.get(taskId);
        if (!taskStage) {
          taskStage = new Map();
          stagedByTask.set(taskId, taskStage);
        }
        const stageKey = `${rootMessageId}:${controlId}`;
        taskStage.set(stageKey, {
          taskId,
          rootMessageId,
          controlId,
          label,
          displayValue: effectiveDisplay,
          rawValue: Array.isArray(finalStoredValue) ? [...finalStoredValue] : finalStoredValue,
          updatedAt: Date.now(),
          stageSeq: ++stageSeqCounter,
        });
        persist(serialized);
        emit();
        return;
      }

      persist(serialized);
      emit();

      if (deferDelivery) {
        // Keep local value & live derived metrics updated while user is actively dragging a slider.
        return;
      }

      this.queueControlDelivery({
        taskId,
        rootMessageId,
        controlId,
        label,
        displayValue: effectiveDisplay,
        channel: mode,
        debounceMs: debounceMs ?? ORBIT_UI_DISCRETE_DEBOUNCE_MS,
      });
    },

    accelerateDelivery(
      taskId: string,
      rootMessageId: string,
      channel: OrbitUiDeliveryChannel,
      delayMs: number,
    ): void {
      const deliveryKey = makeOrbitUiDeliveryScopeKey(taskId, rootMessageId, channel);
      const bucket = pendingDeliveries.get(deliveryKey);
      if (!bucket || bucket.timer === null) return;
      clearTimeout(bucket.timer);
      bucket.timer = setTimeout(() => flushBucket(deliveryKey), Math.max(0, delayMs));
    },

    pauseDelivery(taskId: string, rootMessageId: string, channel: OrbitUiDeliveryChannel): void {
      const deliveryKey = makeOrbitUiDeliveryScopeKey(taskId, rootMessageId, channel);
      const bucket = pendingDeliveries.get(deliveryKey);
      if (!bucket || bucket.timer === null) return;
      clearTimeout(bucket.timer);
      bucket.timer = null;
    },

    resumeDelivery(
      taskId: string,
      rootMessageId: string,
      channel: OrbitUiDeliveryChannel,
      delayMs: number,
    ): void {
      const deliveryKey = makeOrbitUiDeliveryScopeKey(taskId, rootMessageId, channel);
      const bucket = pendingDeliveries.get(deliveryKey);
      if (!bucket || bucket.timer !== null) return;
      bucket.timer = setTimeout(() => flushBucket(deliveryKey), Math.max(0, delayMs));
    },

    queueControlDelivery(params: {
      taskId: string;
      rootMessageId: string;
      controlId: string;
      label: string;
      displayValue: string;
      channel: OrbitUiDeliveryChannel;
      debounceMs: number;
    }): void {
      const { taskId, rootMessageId, controlId, label, displayValue, channel, debounceMs } = params;
      const channelBinding = taskChannels.get(taskId);
      if (channelBinding?.isReadOnly?.()) return;

      const deliveryKey = makeOrbitUiDeliveryScopeKey(taskId, rootMessageId, channel);
      let bucket = pendingDeliveries.get(deliveryKey);
      if (!bucket) {
        bucket = {
          taskId,
          rootMessageId,
          channel,
          entries: new Map(),
          timer: null,
        };
        pendingDeliveries.set(deliveryKey, bucket);
      }
      bucket.entries.set(controlId, {
        controlId,
        label,
        displayValue,
        updatedAt: Date.now(),
      });
      if (bucket.timer !== null) {
        clearTimeout(bucket.timer);
      }
      const delay = Math.max(0, debounceMs);
      bucket.timer = setTimeout(() => flushBucket(deliveryKey), delay);

      setDeliveryStatus(deliveryKey, {
        phase: 'armed',
        channel,
        text: channel === 'inbox' ? '待入信箱' : '待同步',
        updatedAt: Date.now(),
      });
    },

    triggerAction(params: {
      taskId: string;
      rootMessageId: string;
      controlId: string;
      label: string;
      payload?: string;
      mode: OrbitUiMode;
      contextEntries?: readonly PendingDeliveryEntry[];
    }): void {
      const { taskId, rootMessageId, controlId, label, payload, mode, contextEntries } = params;
      if (mode === 'async') {
        let taskStage = stagedByTask.get(taskId);
        if (!taskStage) {
          taskStage = new Map();
          stagedByTask.set(taskId, taskStage);
        }
        // Stage untouched group control entries before the action so Composer receives both
        // group parameters and the triggered action, without overwriting already-staged edits.
        for (const ce of contextEntries ?? []) {
          const ceStageKey = `${rootMessageId}:${ce.controlId}`;
          if (!taskStage.has(ceStageKey)) {
            const rawVal = ce.rawValue !== undefined
              ? (Array.isArray(ce.rawValue) ? [...ce.rawValue] : ce.rawValue)
              : ce.displayValue;
            taskStage.set(ceStageKey, {
              taskId,
              rootMessageId,
              controlId: ce.controlId,
              label: ce.label,
              displayValue: ce.displayValue,
              rawValue: rawVal,
              updatedAt: Date.now(),
              stageSeq: ++stageSeqCounter,
            });
          }
        }
        const stageKey = `${rootMessageId}:${controlId}`;
        taskStage.set(stageKey, {
          taskId,
          rootMessageId,
          controlId,
          label: '执行操作',
          displayValue: payload && payload !== label ? `${label}（${payload}）` : label,
          rawValue: payload || label,
          updatedAt: Date.now(),
          stageSeq: ++stageSeqCounter,
        });
        emit();
        return;
      }

      const channelBinding = taskChannels.get(taskId);
      if (channelBinding?.isReadOnly?.()) return;

      const deliveryKey = makeOrbitUiDeliveryScopeKey(taskId, rootMessageId, mode);
      const existing = pendingDeliveries.get(deliveryKey);
      const hadSiblingTimer = Boolean(existing && existing.timer !== null);

      const bucket: PendingDeliveryBucket = existing ?? {
        taskId,
        rootMessageId,
        channel: mode,
        entries: new Map(),
        timer: null,
      };
      bucket.actionNote = { label, payload };
      if (contextEntries && contextEntries.length > 0) {
        bucket.contextSnapshot = [...contextEntries];
      }

      if (bucket.timer !== null) {
        clearTimeout(bucket.timer);
        bucket.timer = null;
      }
      pendingDeliveries.set(deliveryKey, bucket);

      if (hadSiblingTimer) {
        bucket.timer = setTimeout(() => flushBucket(deliveryKey), ORBIT_UI_ACTION_COALESCE_MS);
        setDeliveryStatus(deliveryKey, {
          phase: 'armed',
          channel: mode,
          text: mode === 'inbox' ? '待入信箱' : '待同步',
          updatedAt: Date.now(),
        });
      } else {
        flushBucket(deliveryKey);
      }
    },

    flushNow(taskId: string, rootMessageId: string, channel: OrbitUiDeliveryChannel): void {
      const deliveryKey = makeOrbitUiDeliveryScopeKey(taskId, rootMessageId, channel);
      flushBucket(deliveryKey);
    },

    getStaged(taskId: string): readonly StagedOrbitUiAdjustment[] {
      const map = stagedByTask.get(taskId);
      if (!map || map.size === 0) return EMPTY_STAGED;
      return [...map.values()];
    },

    clearStaged(taskId: string): void {
      if (stagedByTask.delete(taskId)) {
        emit();
      }
    },

    restoreStaged(taskId: string, items: readonly StagedOrbitUiAdjustment[]): void {
      if (!taskId || items.length === 0) return;
      let taskStage = stagedByTask.get(taskId);
      if (!taskStage) {
        taskStage = new Map();
        stagedByTask.set(taskId, taskStage);
      }
      let changed = false;
      for (const item of items) {
        const key = `${item.rootMessageId}:${item.controlId}`;
        if (!taskStage.has(key)) {
          taskStage.set(key, item);
          changed = true;
        }
      }
      if (changed) emit();
    },

    resetForTests(): void {
      for (const bucket of pendingDeliveries.values()) {
        if (bucket.timer !== null) clearTimeout(bucket.timer);
      }
      pendingDeliveries.clear();
      for (const timer of statusTimers.values()) {
        clearTimeout(timer);
      }
      statusTimers.clear();
      statusByScope.clear();
      messageEntries.clear();
      groupEntries.clear();
      defaultsByScope.clear();
      stagedByTask.clear();
      taskChannels.clear();
      hydrated = true;
      if (!isPreview && typeof sessionStorage !== 'undefined') {
        try {
          sessionStorage.removeItem(storageKey());
        } catch {
          // ignore
        }
      }
      emit();
    },
  };
}

export const orbitUiStore = createOrbitUiStore();

export function useOrbitUiSnapshot(): OrbitUiStoreSnapshot {
  return useSyncExternalStore(orbitUiStore.subscribe, orbitUiStore.getSnapshot);
}

export function useStagedOrbitUiAdjustments(taskId: string | undefined): readonly StagedOrbitUiAdjustment[] {
  const snap = useOrbitUiSnapshot();
  if (!taskId) return EMPTY_STAGED;
  return snap.stagedByTask[taskId] ?? EMPTY_STAGED;
}
