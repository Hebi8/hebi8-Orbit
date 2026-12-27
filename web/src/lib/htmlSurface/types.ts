import { workspaceKey } from '../../preview/mode';
import type { ThemeMode } from '../../store/useWorkbenchStore';

export type SurfaceSlot = 'top' | 'right' | 'window';
export type SurfacePreferredSlot = 'top' | 'right';
export type SurfaceLayoutMode = 'top' | 'stage';

export const SURFACE_CHANNEL_NAME = 'orbit.html-surface.v1';
export const SURFACE_STORAGE_KEY_BASE = 'orbit.htmlSurface.v1';
export const SURFACE_MAX_ENTRIES = 64;
export const SURFACE_MAX_STATE_BYTES = 16 * 1024;
export const SURFACE_TOP_HEIGHT_MIN = 120;
export const SURFACE_TOP_HEIGHT_MAX = 640;
export const SURFACE_AUTO_HEIGHT_MAX = 480;
export const SURFACE_MAX_ERRORS = 5;
export const SURFACE_MAX_ERROR_CHARS = 240;
export const SURFACE_MAX_LABEL_CHARS = 160;
export const SURFACE_MAX_SELECTION_TEXT_CHARS = 4000;
export const SURFACE_MIN_AUTO_OPEN_WIDTH = 860;
export const DEFAULT_SURFACE_TITLE = 'HTML 画布';

export const SURFACE_CSP_CONTENT =
  "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data: blob:; media-src data: blob:; font-src data:; connect-src 'none'; frame-src 'none'; child-src 'none'; worker-src 'none'; object-src 'none'; form-action 'none'; base-uri 'none'";

export const VALID_SLUG_RE = /^[A-Za-z0-9._-]+$/;
export const LIVE_EVENT_ID_LIMIT = 512;
export const SURFACE_MAX_RIGHT_TASKS = 8;
export const SURFACE_MAX_WINDOW_KEYS = 16;

export interface OrbitHtmlFenceMeta {
  explicitId?: string;
  blockId: string;
  title: string;
  slot: SurfacePreferredSlot;
  height?: number;
}

export interface ScannedOrbitHtmlFence {
  ordinal: number;
  startLine: number;
  endLine: number;
  closed: boolean;
  infoRest: string;
  meta: OrbitHtmlFenceMeta;
  code: string;
}

export interface SurfaceMessageOrder {
  seq?: number;
  createdAt?: number;
  ordinal?: number;
}

export interface SurfaceRecord {
  surfaceKey: string;
  taskId: string;
  rootMessageId: string;
  blockId: string;
  explicitId?: string;
  title: string;
  preferredSlot: SurfacePreferredSlot;
  height?: number;
  code: string;
  order?: SurfaceMessageOrder;
  revision: number;
  updatedAt: number;
}

export interface SurfaceSelectionCandidate {
  taskId: string;
  surfaceKey: string;
  title: string;
  label: string;
  text: string;
  updatedAt: number;
}

export interface ForegroundGateSnapshot {
  isForeground: boolean;
  atBottom: boolean;
  composerBusy: boolean;
}

export type SurfaceGuestMessage =
  | { type: 'orbit-surface:height'; height: number }
  | { type: 'orbit-surface:state'; state: unknown }
  | { type: 'orbit-surface:selection'; label: string; text: string; hasState: boolean; state?: unknown }
  | { type: 'orbit-surface:error'; message: string };

export interface BuildSurfaceSrcDocOptions {
  code: string;
  mode: ThemeMode;
  vars?: Record<string, string>;
  initialState: unknown;
  layoutMode: SurfaceLayoutMode;
}

export interface SurfaceStoreSnapshot {
  version: number;
  records: Readonly<Record<string, SurfaceRecord>>;
  states: Readonly<Record<string, unknown>>;
  rightStageByTask: Readonly<Record<string, string>>;
  manualRightOpenSeqByTask: Readonly<Record<string, number>>;
  rightSlotOccupiedByTask: Readonly<Record<string, boolean>>;
  windowOpenKeys: Readonly<Record<string, boolean>>;
  selectionByTask: Readonly<Record<string, SurfaceSelectionCandidate>>;
  latestAttemptByTask: Readonly<Record<string, string>>;
  latestTopKeyByTask: Readonly<Record<string, string>>;
  lastHeightByKey: Readonly<Record<string, number>>;
  reclaimedInlineKeys: Readonly<Record<string, boolean>>;
}

export function compareSurfaceOrder(a?: SurfaceMessageOrder, b?: SurfaceMessageOrder): number {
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

export function clampSurfaceTopHeight(raw: number, max = SURFACE_TOP_HEIGHT_MAX): number {
  if (!Number.isFinite(raw)) return SURFACE_TOP_HEIGHT_MIN;
  return Math.min(max, Math.max(SURFACE_TOP_HEIGHT_MIN, Math.round(raw)));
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

export function serializeBoundedJson(value: unknown): string | null {
  if (value === undefined) return null;
  try {
    const encoded = JSON.stringify(value);
    if (typeof encoded !== 'string') return null;
    if (utf8ByteLength(encoded) > SURFACE_MAX_STATE_BYTES) return null;
    return encoded;
  } catch {
    return null;
  }
}

export function makeSurfaceRef(rootMessageId: string, blockId: string): string {
  return `${rootMessageId}:${blockId}`;
}

export function encodeSurfaceRef(rootMessageId: string, blockId: string): string {
  return encodeURIComponent(makeSurfaceRef(rootMessageId, blockId));
}

export function parseSurfaceRef(surfaceRef: string): { rootMessageId: string; blockId: string } | null {
  const raw = surfaceRef.trim();
  const idx = raw.lastIndexOf(':');
  if (idx <= 0 || idx >= raw.length - 1) return null;
  const rootMessageId = raw.slice(0, idx);
  const blockId = raw.slice(idx + 1);
  if (!rootMessageId || !blockId) return null;
  return { rootMessageId, blockId };
}

export function makeSurfaceKey(taskId: string, rootMessageId: string, blockId: string): string {
  return `${workspaceKey('surface')}:${taskId}:${rootMessageId}:${blockId}`;
}

export function surfaceKeyFromRoute(taskId: string, surfaceRef: string): string | null {
  const parsed = parseSurfaceRef(surfaceRef);
  if (!parsed || !taskId) return null;
  return makeSurfaceKey(taskId, parsed.rootMessageId, parsed.blockId);
}

export function makeNamedSurfaceIndexKey(taskId: string, explicitId: string): string {
  return `${workspaceKey('surface')}:${taskId}:${explicitId}`;
}

export type ChannelPacketBody =
  | {
      kind: 'state-update';
      surfaceKey: string;
      taskId: string;
      explicitId?: string;
      state: unknown;
      updatedAt: number;
    }
  | {
      kind: 'selection-update';
      taskId: string;
      selection: SurfaceSelectionCandidate | null;
    }
  | {
      kind: 'code-update';
      record: SurfaceRecord;
    }
  | {
      kind: 'revision-advance';
      taskId: string;
      explicitId: string;
      record: SurfaceRecord;
      state?: unknown;
      hasState?: boolean;
    }
  | {
      kind: 'window-opened';
      taskId: string;
      surfaceKey: string;
    }
  | {
      kind: 'window-closed';
      taskId: string;
      surfaceKey: string;
    }
  | {
      kind: 'slot-transfer';
      taskId: string;
      surfaceKey: string;
      targetSlot: SurfacePreferredSlot;
      record?: SurfaceRecord;
      state?: unknown;
      hasState?: boolean;
    }
  | {
      kind: 'request-snapshot';
      taskId: string;
      surfaceKey: string;
      explicitId?: string;
    }
  | {
      kind: 'snapshot-reply';
      record: SurfaceRecord;
      state?: unknown;
      hasState?: boolean;
    };

export type ChannelPacket = ChannelPacketBody & {
  senderId: string;
  workspaceScope: string;
};

export interface NamedSurfaceEntry {
  value: unknown;
  latestSurfaceKey: string;
  latestOrder?: SurfaceMessageOrder;
  updatedAt: number;
}

export interface PersistedSurfacePayload {
  records: Array<[string, SurfaceRecord]>;
  states: Array<[string, { value: unknown; updatedAt: number }]>;
  namedStates: Array<[string, NamedSurfaceEntry]>;
}

export function lruSet<K, V>(
  map: Map<K, V>,
  key: K,
  value: V,
  limit: number,
  isPinned?: (k: K, v: V) => boolean,
): void {
  map.delete(key);
  map.set(key, value);
  if (map.size <= limit) return;
  for (const [candidateKey, candidateVal] of map) {
    if (map.size <= limit) break;
    if (candidateKey === key) continue;
    if (isPinned?.(candidateKey, candidateVal)) continue;
    map.delete(candidateKey);
  }
  // Enforce hard ceiling unconditionally even if pinned entries would otherwise exceed limit.
  for (const candidateKey of map.keys()) {
    if (map.size <= limit) break;
    if (candidateKey === key) continue;
    map.delete(candidateKey);
  }
}
