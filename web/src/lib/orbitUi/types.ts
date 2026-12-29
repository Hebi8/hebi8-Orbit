import { workspaceKey } from '../../preview/mode';

export type OrbitUiMode = 'async' | 'sync' | 'inbox';
export type OrbitUiDeliveryChannel = 'sync' | 'inbox';
export type OrbitUiValue = string | number | boolean | string[];

export const ORBIT_UI_STORAGE_KEY_BASE = 'orbit.ui.v1';
export const ORBIT_UI_MAX_ENTRIES = 128;
export const ORBIT_UI_MAX_BYTES = 16 * 1024;
export const ORBIT_UI_MAX_VALUE_BYTES = 4096;
export const ORBIT_UI_MAX_INFO_BYTES = 1024;
export const ORBIT_UI_MAX_CONTROLS_PER_BLOCK = 24;
export const ORBIT_UI_MAX_EXPR_LENGTH = 512;
export const ORBIT_UI_MAX_EXPR_TOKENS = 128;
export const ORBIT_UI_MAX_EXPR_DEPTH = 32;

export const ORBIT_UI_ACTION_COALESCE_MS = 250;
export const ORBIT_UI_DISCRETE_DEBOUNCE_MS = 900;
export const ORBIT_UI_CONTINUOUS_DEBOUNCE_MS = 1200;

export const VALID_ID_RE = /^[A-Za-z0-9._-]+$/;

export interface OrbitUiMessageOrder {
  seq?: number;
  createdAt?: number;
  ordinal?: number;
}

export interface OrbitUiOption {
  value: string;
  label: string;
  sub?: string;
  info?: string;
}

export type OrbitUiInlineSpec =
  | {
      kind: 'seg';
      id: string;
      label?: string;
      options: OrbitUiOption[];
      defaultValue: string;
      info?: string;
      mode: OrbitUiMode;
    }
  | {
      kind: 'toggle';
      id: string;
      label: string;
      defaultValue: boolean;
      info?: string;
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
      info?: string;
      mode: OrbitUiMode;
    }
  | {
      kind: 'action';
      id: string;
      label: string;
      payload?: string;
      info?: string;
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
      info?: string;
      mode: OrbitUiMode;
    }
  | {
      type: 'switch';
      id: string;
      label: string;
      sub?: string;
      defaultValue: boolean;
      info?: string;
      mode: OrbitUiMode;
    }
  | {
      type: 'checks';
      id: string;
      label: string;
      options: OrbitUiOption[];
      defaultValue: string[];
      info?: string;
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
      info?: string;
      mode: OrbitUiMode;
    }
  | {
      type: 'input';
      id: string;
      label: string;
      placeholder?: string;
      defaultValue: string;
      info?: string;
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
      info?: string;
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

export function utf8ByteLength(input: string): number {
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

export function truncateUtf8Bytes(input: string, maxBytes: number): string {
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

export function clampOrbitUiValueBytes(value: OrbitUiValue, maxBytes = ORBIT_UI_MAX_VALUE_BYTES): OrbitUiValue {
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

export function normalizeOrbitUiInfo(raw: unknown): string | undefined {
  if (typeof raw !== 'string') return undefined;
  const normalized = raw.replace(/\r\n?/g, '\n').trim();
  if (!normalized) return undefined;
  const clamped = truncateUtf8Bytes(normalized, ORBIT_UI_MAX_INFO_BYTES).trim();
  return clamped || undefined;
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

export function parseMode(raw: unknown): OrbitUiMode | undefined {
  if (typeof raw !== 'string') return undefined;
  const v = raw.trim().toLowerCase();
  if (v === 'async' || v === 'sync' || v === 'inbox') return v;
  return undefined;
}

export function parseBool(raw: unknown, fallback = false): boolean {
  if (typeof raw === 'boolean') return raw;
  if (typeof raw === 'number') return raw !== 0;
  if (typeof raw === 'string') {
    const v = raw.trim().toLowerCase();
    if (v === 'true' || v === '1' || v === 'yes' || v === 'on') return true;
    if (v === 'false' || v === '0' || v === 'no' || v === 'off') return false;
  }
  return fallback;
}

export function parseFiniteNum(raw: unknown): number | undefined {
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

export function tokenizeAttributes(src: string): Array<{ key?: string; value: string }> {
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
