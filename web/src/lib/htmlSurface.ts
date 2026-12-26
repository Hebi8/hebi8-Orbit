import { useSyncExternalStore } from 'react';
import type { EventRecord } from '../generated/protocol';
import { isPreview, workspaceKey } from '../preview/mode';
import { useWorkbenchStore, type ThemeMode } from '../store/useWorkbenchStore';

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

const VALID_SLUG_RE = /^[A-Za-z0-9._-]+$/;
const LIVE_EVENT_ID_LIMIT = 512;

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

type ChannelPacketBody =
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

type ChannelPacket = ChannelPacketBody & {
  senderId: string;
  workspaceScope: string;
};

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

function serializeBoundedJson(value: unknown): string | null {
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

export function parseOrbitHtmlInfo(infoRest: string, ordinal: number): OrbitHtmlFenceMeta {
  const tokens: Array<{ key?: string; value: string }> = [];
  const src = infoRest.trim();
  let i = 0;
  while (i < src.length) {
    while (i < src.length && /\s/.test(src[i])) i++;
    if (i >= src.length) break;
    const start = i;
    while (i < src.length && !/[\s=]/.test(src[i])) i++;
    const head = src.slice(start, i);
    if (i < src.length && src[i] === '=') {
      i++; // consume '='
      let val = '';
      if (i < src.length && (src[i] === '"' || src[i] === "'")) {
        const quote = src[i++];
        const valStart = i;
        while (i < src.length && src[i] !== quote) {
          if (src[i] === '\\' && i + 1 < src.length) i += 2;
          else i++;
        }
        val = src.slice(valStart, i).replace(/\\(["'\\])/g, '$1');
        if (i < src.length && src[i] === quote) i++;
      } else {
        const valStart = i;
        while (i < src.length && !/\s/.test(src[i])) i++;
        val = src.slice(valStart, i);
      }
      tokens.push({ key: head.toLowerCase(), value: val });
    } else if (head) {
      tokens.push({ value: head });
    }
  }

  let explicitId: string | undefined;
  let explicitTitle = '';
  let slot: SurfacePreferredSlot = 'top';
  let height: number | undefined;

  for (const tok of tokens) {
    if (!tok.key) {
      const bare = tok.value.toLowerCase();
      if (bare === 'right') slot = 'right';
      else if (bare === 'top') slot = 'top';
      continue;
    }
    switch (tok.key) {
      case 'id': {
        const candidate = tok.value.trim();
        if (candidate && VALID_SLUG_RE.test(candidate)) {
          explicitId = candidate;
        }
        break;
      }
      case 'title': {
        const t = tok.value.trim();
        if (t) explicitTitle = t;
        break;
      }
      case 'slot': {
        const s = tok.value.trim().toLowerCase();
        if (s === 'right') slot = 'right';
        else if (s === 'top') slot = 'top';
        break;
      }
      case 'height': {
        const cleaned = tok.value.trim().replace(/px$/i, '');
        const n = Number(cleaned);
        if (Number.isFinite(n) && n > 0) {
          height = clampSurfaceTopHeight(n, SURFACE_TOP_HEIGHT_MAX);
        }
        break;
      }
    }
  }

  const blockId = explicitId ?? `blk-${ordinal}`;
  const title = explicitTitle || explicitId || DEFAULT_SURFACE_TITLE;
  return {
    ...(explicitId ? { explicitId } : {}),
    blockId,
    title,
    slot,
    ...(height !== undefined ? { height } : {}),
  };
}

/**
 * Scans raw Markdown lines using CommonMark fenced code block rules so that:
 * 1. `orbit-html` fences nested inside other code fences (e.g. ````markdown) are ignored.
 * 2. Trailing unclosed `orbit-html` fences during streaming are flagged `closed: false`.
 */
export function scanOrbitHtmlFences(markdown: string): ScannedOrbitHtmlFence[] {
  const results: ScannedOrbitHtmlFence[] = [];
  if (!markdown || !markdown.includes('orbit-html')) return results;

  const lines = markdown.split(/\r?\n/);
  let inFence = false;
  let openChar = '';
  let openLen = 0;
  let isOrbitHtml = false;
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
      // Per CommonMark, backtick fence info strings cannot contain backticks.
      if (marker[0] === '`' && info.includes('`')) continue;
      inFence = true;
      openChar = marker[0];
      openLen = marker.length;
      const trimmedInfo = info.trim();
      const spIdx = trimmedInfo.search(/\s/);
      const lang = (spIdx >= 0 ? trimmedInfo.slice(0, spIdx) : trimmedInfo).toLowerCase();
      isOrbitHtml = lang === 'orbit-html';
      startLine = i + 1;
      infoRest = spIdx >= 0 ? trimmedInfo.slice(spIdx + 1).trim() : '';
      bodyLines = [];
      continue;
    }

    const closeMatch = /^ {0,3}(`{3,}|~{3,})\s*$/.exec(line);
    if (closeMatch && closeMatch[1][0] === openChar && closeMatch[1].length >= openLen) {
      if (isOrbitHtml) {
        const meta = parseOrbitHtmlInfo(infoRest, ordinal);
        results.push({
          ordinal,
          startLine,
          endLine: i + 1,
          closed: true,
          infoRest,
          meta,
          code: bodyLines.join('\n'),
        });
        ordinal += 1;
      }
      inFence = false;
      openChar = '';
      openLen = 0;
      isOrbitHtml = false;
      bodyLines = [];
      continue;
    }

    if (isOrbitHtml) {
      bodyLines.push(line);
    }
  }

  if (inFence && isOrbitHtml) {
    const meta = parseOrbitHtmlInfo(infoRest, ordinal);
    results.push({
      ordinal,
      startLine,
      endLine: lines.length,
      closed: false,
      infoRest,
      meta,
      code: bodyLines.join('\n'),
    });
  }

  return results;
}

/** Fallback closure verification for fences nested inside blockquotes or list items. */
export function isFenceClosedInSource(markdown: string, startOffset?: number, endOffset?: number): boolean {
  if (startOffset === undefined || endOffset === undefined || startOffset < 0 || endOffset <= startOffset) {
    return true;
  }
  const slice = markdown.slice(startOffset, endOffset);
  const lines = slice.split(/\r?\n/);
  if (lines.length < 2) return false;
  const openMatch = /^(?: {0,3}|(?:\s*>\s*)+)(`{3,}|~{3,})/.exec(lines[0]);
  if (!openMatch) return true;
  const openChar = openMatch[1][0];
  const openLen = openMatch[1].length;
  const lastLine = lines[lines.length - 1];
  const closeMatch = /^(?: {0,3}|(?:\s*>\s*)+)(`{3,}|~{3,})\s*$/.exec(lastLine);
  return Boolean(closeMatch && closeMatch[1][0] === openChar && closeMatch[1].length >= openLen);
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

const DEFAULT_DARK_VARS: Readonly<Record<string, string>> = {
  '--bg': '#10141c',
  '--bg-elev': '#161d29',
  '--paper': '#151b26',
  '--fg': '#e7edf6',
  '--muted': '#6c798e',
  '--faint': '#485466',
  '--line': 'rgba(216, 226, 240, 0.12)',
  '--acc': '#9ab3d4',
  '--ok': '#8ec2b4',
  '--warn': '#d4a56a',
  '--bad': '#d98276',
  '--sans':
    '"Inter", -apple-system, BlinkMacSystemFont, "Segoe UI", "PingFang SC", "Hiragino Sans GB", "Noto Sans CJK SC", "Microsoft YaHei", sans-serif',
  '--mono': '"JetBrains Mono", "SF Mono", ui-monospace, Menlo, Consolas, monospace',
};

const DEFAULT_LIGHT_VARS: Readonly<Record<string, string>> = {
  '--bg': '#f5f7fa',
  '--bg-elev': '#ffffff',
  '--paper': '#ffffff',
  '--fg': '#131822',
  '--muted': '#637289',
  '--faint': '#8290a4',
  '--line': 'rgba(42, 62, 90, 0.12)',
  '--acc': '#4f6b8a',
  '--ok': '#357568',
  '--warn': '#946325',
  '--bad': '#ac5146',
  '--sans':
    '"Inter", -apple-system, BlinkMacSystemFont, "Segoe UI", "PingFang SC", "Hiragino Sans GB", "Noto Sans CJK SC", "Microsoft YaHei", sans-serif',
  '--mono': '"JetBrains Mono", "SF Mono", ui-monospace, Menlo, Consolas, monospace',
};

export function readHostSurfaceThemeVars(mode: ThemeMode): Record<string, string> {
  const base = mode === 'light' ? { ...DEFAULT_LIGHT_VARS } : { ...DEFAULT_DARK_VARS };
  if (typeof window === 'undefined' || typeof document === 'undefined' || typeof getComputedStyle !== 'function') {
    return base;
  }
  const docMode = document.documentElement.getAttribute('data-mode');
  // Only read live computed CSS vars if document matches requested mode.
  if (docMode && docMode !== mode) return base;
  try {
    const cs = getComputedStyle(document.documentElement);
    const pick = (name: string, fallback: string) => cs.getPropertyValue(name).trim() || fallback;
    base['--bg'] = pick('--bg', base['--bg']);
    base['--bg-elev'] = pick('--raised', base['--bg-elev']);
    base['--paper'] = pick('--raised', base['--paper']);
    base['--fg'] = pick('--fg', base['--fg']);
    base['--muted'] = pick('--muted', base['--muted']);
    base['--faint'] = pick('--faint', base['--faint']);
    base['--line'] = pick('--line2', pick('--line', base['--line']));
    base['--acc'] = pick('--accent', base['--acc']);
    base['--ok'] = pick('--ok', base['--ok']);
    base['--warn'] = pick('--warn', base['--warn']);
    base['--bad'] = pick('--bad', base['--bad']);
  } catch {
    // ignore computed style errors in non-visual test environments
  }
  return base;
}

function escapeJsonForScript(value: unknown): string {
  const raw = JSON.stringify(value ?? null);
  return (raw === undefined ? 'null' : raw)
    .replace(/</g, '\\u003c')
    .replace(/>/g, '\\u003e')
    .replace(/&/g, '\\u0026')
    .replace(/\u2028/g, '\\u2028')
    .replace(/\u2029/g, '\\u2029');
}

function splitModelHtmlDocument(rawCode: string): { headHtml: string; bodyHtml: string } {
  // Neutralize any <base> tag defensively alongside base-uri 'none'.
  const sanitized = rawCode.replace(/<base\b[^>]*>/gi, '');
  const hasDocTags = /<(?:!doctype|html|head|body)\b/i.test(sanitized);
  if (!hasDocTags) {
    return { headHtml: '', bodyHtml: sanitized };
  }

  let headHtml = '';
  let bodyHtml = '';
  const headMatch = /<head\b[^>]*>([\s\S]*?)<\/head>/i.exec(sanitized);
  if (headMatch) {
    headHtml = headMatch[1];
  }
  const bodyMatch = /<body\b[^>]*>([\s\S]*?)<\/body>/i.exec(sanitized);
  if (bodyMatch) {
    bodyHtml = bodyMatch[1];
  } else {
    bodyHtml = sanitized
      .replace(/<!doctype\b[^>]*>/gi, '')
      .replace(/<\/?html\b[^>]*>/gi, '')
      .replace(/<head\b[^>]*>[\s\S]*?<\/head>/gi, '')
      .replace(/<\/?head\b[^>]*>/gi, '')
      .replace(/<\/?body\b[^>]*>/gi, '');
  }
  return { headHtml, bodyHtml };
}

function formatCssVarsBlock(vars: Record<string, string>): string {
  return Object.entries(vars)
    .map(([k, v]) => `  ${k}: ${v};`)
    .join('\n');
}

/**
 * Builds a hardened `srcdoc` HTML shell with strict leading CSP, Lunar Umbra theme tokens,
 * live theme/state postMessage bridge, link/form navigation guards, error capture,
 * and ergonomic `window.orbit` / `window.orbitSurface` guest helpers.
 */
export function buildSurfaceSrcDoc({
  code,
  mode,
  vars,
  initialState,
  layoutMode,
}: BuildSurfaceSrcDocOptions): string {
  const themeVars = vars ?? readHostSurfaceThemeVars(mode);
  const { headHtml, bodyHtml } = splitModelHtmlDocument(code);
  const safeInitialState = escapeJsonForScript(initialState ?? null);
  const safeLayoutMode = escapeJsonForScript(layoutMode);

  const layoutCss =
    layoutMode === 'stage'
      ? `html, body { min-height: 100%; margin: 0; padding: 0; background: var(--bg); color: var(--fg); font-family: var(--sans); font-size: 13px; line-height: 1.5; -webkit-font-smoothing: antialiased; }`
      : `html, body { margin: 0; padding: 0; background: var(--bg); color: var(--fg); font-family: var(--sans); font-size: 13px; line-height: 1.5; -webkit-font-smoothing: antialiased; }`;

  const guestRuntimeScript = `(function(){
  var _state = ${safeInitialState};
  var _layoutMode = ${safeLayoutMode};
  var _listeners = [];
  var _errCount = 0;
  var MAX_ERR = ${SURFACE_MAX_ERRORS};
  var MAX_ERR_CHARS = ${SURFACE_MAX_ERROR_CHARS};

  function post(msg) {
    try { window.parent.postMessage(msg, '*'); } catch (e) {}
  }

  function reportError(raw) {
    if (_errCount >= MAX_ERR) return;
    _errCount += 1;
    var text = String(raw || 'Unknown error').replace(/\\s+/g, ' ').trim().slice(0, MAX_ERR_CHARS);
    if (text) post({ type: 'orbit-surface:error', message: text });
  }

  window.addEventListener('error', function(ev) {
    var msg = (ev && ev.message) || (ev && ev.error && ev.error.message) || 'Script error';
    reportError(msg);
  });

  window.addEventListener('unhandledrejection', function(ev) {
    var r = ev && ev.reason;
    var msg = (r && typeof r === 'object' && 'message' in r) ? r.message : String(r || 'Unhandled rejection');
    reportError(msg);
  });

  document.addEventListener('click', function(ev) {
    var el = ev.target;
    while (el && el.nodeType === 1 && el.tagName !== 'A') el = el.parentElement;
    if (!el || el.tagName !== 'A') return;
    var href = el.getAttribute('href');
    if (!href) return;
    ev.preventDefault();
    ev.stopPropagation();
    if (href.charAt(0) === '#' && href.length > 1) {
      var target = document.getElementById(href.slice(1));
      if (target && target.scrollIntoView) target.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
    }
  }, true);

  document.addEventListener('submit', function(ev) {
    ev.preventDefault();
  }, true);

  function applyTheme(mode, vars) {
    var root = document.documentElement;
    if (mode === 'dark' || mode === 'light') {
      root.setAttribute('data-mode', mode);
      root.style.colorScheme = mode;
    }
    if (vars && typeof vars === 'object') {
      Object.keys(vars).forEach(function(k) {
        if (k.indexOf('--') === 0 && typeof vars[k] === 'string') {
          root.style.setProperty(k, vars[k]);
        }
      });
    }
  }

  window.addEventListener('message', function(ev) {
    var d = ev && ev.data;
    if (!d || typeof d !== 'object') return;
    if (d.type === 'orbit-surface:theme') {
      applyTheme(d.mode, d.vars);
      return;
    }
    if (d.type === 'orbit-surface:state') {
      _state = d.state === undefined ? null : d.state;
      _listeners.slice().forEach(function(fn) {
        try { fn(_state); } catch (e) { reportError(e && e.message ? e.message : e); }
      });
    }
  });

  function doSelect(payload) {
    var label = '';
    var text = '';
    var hasState = false;
    var nextState;
    if (typeof payload === 'string') {
      label = payload.slice(0, 60);
      text = payload;
    } else if (payload && typeof payload === 'object') {
      label = typeof payload.label === 'string' ? payload.label : '';
      text = typeof payload.text === 'string' ? payload.text : label;
      if (!label && text) label = text.slice(0, 60);
      if ('state' in payload && payload.state !== undefined) {
        hasState = true;
        nextState = payload.state;
        _state = nextState;
      }
    }
    if (!text) return;
    var msg = { type: 'orbit-surface:selection', label: label, text: text };
    if (hasState) msg.state = nextState;
    post(msg);
  }

  var api = {
    getState: function() { return _state; },
    setState: function(next) {
      _state = next === undefined ? null : next;
      post({ type: 'orbit-surface:state', state: _state });
    },
    onState: function(fn) {
      if (typeof fn !== 'function') return function() {};
      _listeners.push(fn);
      return function() {
        var idx = _listeners.indexOf(fn);
        if (idx >= 0) _listeners.splice(idx, 1);
      };
    },
    select: doSelect,
    setSelection: doSelect
  };

  window.orbit = api;
  window.orbitSurface = api;

  if (_layoutMode === 'top') {
    var lastH = 0;
    var raf = 0;
    function measureAndPost() {
      raf = 0;
      if (!document.body) return;
      var h = Math.ceil(Math.max(document.body.scrollHeight || 0, document.body.offsetHeight || 0));
      if (h > 0 && h !== lastH) {
        lastH = h;
        post({ type: 'orbit-surface:height', height: h });
      }
    }
    function scheduleMeasure() {
      if (raf) return;
      raf = window.requestAnimationFrame ? window.requestAnimationFrame(measureAndPost) : window.setTimeout(measureAndPost, 16);
    }
    function initResize() {
      scheduleMeasure();
      if (typeof ResizeObserver === 'function' && document.body) {
        var ro = new ResizeObserver(scheduleMeasure);
        ro.observe(document.body);
      }
    }
    if (document.readyState === 'loading') {
      document.addEventListener('DOMContentLoaded', initResize, { once: true });
    } else {
      initResize();
    }
    window.addEventListener('load', scheduleMeasure, { once: true });
  }
})();`;

  return `<!doctype html>
<html data-mode="${mode}">
<head>
<meta charset="utf-8">
<meta http-equiv="Content-Security-Policy" content="${SURFACE_CSP_CONTENT}">
<meta name="viewport" content="width=device-width, initial-scale=1">
<style data-orbit-surface-base="1">
:root {
  color-scheme: ${mode};
${formatCssVarsBlock(themeVars)}
}
*, *::before, *::after { box-sizing: border-box; }
${layoutCss}
button, input, select, textarea { font: inherit; color: inherit; }
</style>
<script data-orbit-surface-runtime="1">${guestRuntimeScript}</script>
${headHtml}
</head>
<body>
${bodyHtml}
</body>
</html>`;
}

export function parseSurfaceGuestMessage(raw: unknown): SurfaceGuestMessage | null {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return null;
  // Enforce the 16 KB UTF-8 byte ceiling on the complete incoming payload before parsing fields.
  if (serializeBoundedJson(raw) === null) return null;
  const obj = raw as Record<string, unknown>;
  const type = obj.type;
  if (typeof type !== 'string') return null;

  switch (type) {
    case 'orbit-surface:height': {
      const h = obj.height;
      if (typeof h !== 'number' || !Number.isFinite(h) || h <= 0) return null;
      return { type, height: clampSurfaceTopHeight(h, SURFACE_TOP_HEIGHT_MAX) };
    }
    case 'orbit-surface:state': {
      const encoded = serializeBoundedJson(obj.state);
      if (encoded === null) return null;
      return { type, state: JSON.parse(encoded) as unknown };
    }
    case 'orbit-surface:selection': {
      const rawLabel = typeof obj.label === 'string' ? obj.label.trim() : '';
      const rawText = typeof obj.text === 'string' ? obj.text.trim() : '';
      if (!rawText) return null;
      const text = rawText.slice(0, SURFACE_MAX_SELECTION_TEXT_CHARS);
      const label = (rawLabel || text).slice(0, SURFACE_MAX_LABEL_CHARS);
      let hasState = false;
      let state: unknown;
      if ('state' in obj && obj.state !== undefined) {
        const encoded = serializeBoundedJson(obj.state);
        if (encoded === null) return null;
        hasState = true;
        state = JSON.parse(encoded) as unknown;
      }
      return { type, label, text, hasState, ...(hasState ? { state } : {}) };
    }
    case 'orbit-surface:error': {
      const rawMsg = typeof obj.message === 'string' ? obj.message.replace(/\s+/g, ' ').trim() : '';
      if (!rawMsg) return null;
      return { type, message: rawMsg.slice(0, SURFACE_MAX_ERROR_CHARS) };
    }
    default:
      return null;
  }
}

interface NamedSurfaceEntry {
  value: unknown;
  latestSurfaceKey: string;
  latestOrder?: SurfaceMessageOrder;
  updatedAt: number;
}

interface PersistedSurfacePayload {
  records: Array<[string, SurfaceRecord]>;
  states: Array<[string, { value: unknown; updatedAt: number }]>;
  namedStates: Array<[string, NamedSurfaceEntry]>;
}

const SURFACE_MAX_RIGHT_TASKS = 8;
const SURFACE_MAX_WINDOW_KEYS = 16;

function lruSet<K, V>(
  map: Map<K, V>,
  key: K,
  value: V,
  limit: number,
  isPinned?: (k: K, v: V) => boolean,
) {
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

function createHtmlSurfaceStore() {
  const senderId = `orb-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 8)}`;
  const records = new Map<string, SurfaceRecord>();
  const states = new Map<string, { value: unknown; updatedAt: number }>();
  const namedStates = new Map<string, NamedSurfaceEntry>();

  let rightStageByTask: Record<string, string> = {};
  let activeRightTaskId = '';
  let manualRightOpenSeqByTask: Record<string, number> = {};
  let rightSlotOccupiedByTask: Record<string, boolean> = {};
  let windowOpenKeys: Record<string, boolean> = {};
  let selectionByTask: Record<string, SurfaceSelectionCandidate> = {};
  let latestAttemptByTask: Record<string, string> = {};
  let latestTopKeyByTask: Record<string, string> = {};
  let lastHeightByKey: Record<string, number> = {};
  let reclaimedInlineKeys: Record<string, boolean> = {};

  const liveEventIdsByTask = new Map<string, Set<string>>();
  const autoOpenSettledKeys = new Set<string>();
  const dismissedKeys = new Set<string>();
  const foregroundGates = new Map<string, () => ForegroundGateSnapshot>();
  const externalStateListeners = new Map<string, Set<(state: unknown) => void>>();
  const slotTransferListeners = new Set<(pkt: Extract<ChannelPacket, { kind: 'slot-transfer' }>) => void>();
  const revisionAdvanceListeners = new Set<(pkt: Extract<ChannelPacket, { kind: 'revision-advance' }>) => void>();

  const listeners = new Set<() => void>();
  let version = 0;
  let hydrated = false;
  let channel: BroadcastChannel | null = null;
  let snapshot: SurfaceStoreSnapshot = buildSnapshot();

  function setRightStageForTask(taskId: string, surfaceKey: string) {
    const next: Record<string, string> = {};
    for (const [tid, sk] of Object.entries(rightStageByTask)) {
      if (tid !== taskId) next[tid] = sk;
    }
    next[taskId] = surfaceKey;
    activeRightTaskId = taskId;
    const keys = Object.keys(next);
    if (keys.length > SURFACE_MAX_RIGHT_TASKS) {
      for (const tid of keys) {
        if (Object.keys(next).length <= SURFACE_MAX_RIGHT_TASKS) break;
        if (tid === taskId || foregroundGates.has(tid)) continue;
        delete next[tid];
      }
      for (const tid of Object.keys(next)) {
        if (Object.keys(next).length <= SURFACE_MAX_RIGHT_TASKS) break;
        if (tid === taskId) continue;
        delete next[tid];
      }
    }
    rightStageByTask = next;
  }

  function addWindowOpenKey(surfaceKey: string) {
    const next: Record<string, boolean> = {};
    for (const k of Object.keys(windowOpenKeys)) {
      if (k !== surfaceKey) next[k] = true;
    }
    next[surfaceKey] = true;
    for (const k of Object.keys(next)) {
      if (Object.keys(next).length <= SURFACE_MAX_WINDOW_KEYS) break;
      if (k === surfaceKey) continue;
      delete next[k];
    }
    windowOpenKeys = next;
  }

  function isPinnedSurfaceKey(surfaceKey: string): boolean {
    if (!surfaceKey) return false;
    if (windowOpenKeys[surfaceKey]) return true;
    if (foregroundGates.size > 0) {
      for (const fgTaskId of foregroundGates.keys()) {
        if (rightStageByTask[fgTaskId] === surfaceKey) return true;
      }
      return false;
    }
    return Boolean(activeRightTaskId && rightStageByTask[activeRightTaskId] === surfaceKey);
  }

  function isPinnedNamedEntry(_idxKey: string, entry: NamedSurfaceEntry): boolean {
    return isPinnedSurfaceKey(entry.latestSurfaceKey);
  }

  function currentWorkspaceScope(): string {
    return workspaceKey('surface');
  }

  function buildSnapshot(): SurfaceStoreSnapshot {
    const recObj: Record<string, SurfaceRecord> = {};
    for (const [k, v] of records) recObj[k] = v;
    const stateObj: Record<string, unknown> = {};
    for (const [k, v] of states) stateObj[k] = v.value;
    return {
      version,
      records: recObj,
      states: stateObj,
      rightStageByTask: { ...rightStageByTask },
      manualRightOpenSeqByTask: { ...manualRightOpenSeqByTask },
      rightSlotOccupiedByTask: { ...rightSlotOccupiedByTask },
      windowOpenKeys: { ...windowOpenKeys },
      selectionByTask: { ...selectionByTask },
      latestAttemptByTask: { ...latestAttemptByTask },
      latestTopKeyByTask: { ...latestTopKeyByTask },
      lastHeightByKey: { ...lastHeightByKey },
      reclaimedInlineKeys: { ...reclaimedInlineKeys },
    };
  }

  function emit() {
    version += 1;
    snapshot = buildSnapshot();
    for (const fn of listeners) fn();
  }

  function storageKey(): string {
    return workspaceKey(SURFACE_STORAGE_KEY_BASE);
  }

  function persist() {
    if (isPreview || typeof sessionStorage === 'undefined') return;
    try {
      const payload: PersistedSurfacePayload = {
        records: [...records.entries()],
        states: [...states.entries()],
        namedStates: [...namedStates.entries()],
      };
      sessionStorage.setItem(storageKey(), JSON.stringify(payload));
    } catch {
      // ignore storage quota errors
    }
  }

  function hydrate() {
    if (hydrated) return;
    hydrated = true;
    if (isPreview || typeof sessionStorage === 'undefined') return;
    try {
      const raw = sessionStorage.getItem(storageKey());
      if (!raw) return;
      const parsed = JSON.parse(raw) as Partial<PersistedSurfacePayload>;
      if (Array.isArray(parsed.records)) {
        for (const entry of parsed.records) {
          if (!Array.isArray(entry) || entry.length !== 2) continue;
          const [k, rec] = entry;
          if (typeof k === 'string' && rec && typeof rec === 'object' && typeof rec.code === 'string') {
            lruSet(records, k, rec, SURFACE_MAX_ENTRIES, (sk) => isPinnedSurfaceKey(sk));
          }
        }
      }
      if (Array.isArray(parsed.states)) {
        for (const entry of parsed.states) {
          if (!Array.isArray(entry) || entry.length !== 2) continue;
          const [k, st] = entry;
          if (typeof k === 'string' && st && typeof st === 'object' && serializeBoundedJson(st.value) !== null) {
            lruSet(
              states,
              k,
              { value: st.value, updatedAt: Number(st.updatedAt) || 0 },
              SURFACE_MAX_ENTRIES,
              (sk) => isPinnedSurfaceKey(sk),
            );
          }
        }
      }
      if (Array.isArray(parsed.namedStates)) {
        for (const entry of parsed.namedStates) {
          if (!Array.isArray(entry) || entry.length !== 2) continue;
          const [k, st] = entry;
          if (typeof k === 'string' && st && typeof st === 'object' && serializeBoundedJson(st.value) !== null) {
            lruSet(
              namedStates,
              k,
              {
                value: st.value,
                latestSurfaceKey: typeof st.latestSurfaceKey === 'string' ? st.latestSurfaceKey : '',
                ...(st.latestOrder ? { latestOrder: st.latestOrder } : {}),
                updatedAt: Number(st.updatedAt) || 0,
              },
              SURFACE_MAX_ENTRIES,
              isPinnedNamedEntry,
            );
          }
        }
      }
      snapshot = buildSnapshot();
    } catch {
      // ignore corrupted sessionStorage
    }
  }

  function notifyExternalState(surfaceKey: string, value: unknown) {
    const subs = externalStateListeners.get(surfaceKey);
    if (!subs) return;
    for (const fn of subs) fn(value);
  }

  function ensureChannel(): BroadcastChannel | null {
    if (channel) return channel;
    if (typeof BroadcastChannel === 'undefined') return null;
    try {
      channel = new BroadcastChannel(SURFACE_CHANNEL_NAME);
      channel.onmessage = (ev: MessageEvent) => {
        const pkt = ev.data as ChannelPacket | undefined;
        if (!pkt || typeof pkt !== 'object' || pkt.senderId === senderId) return;
        // Isolate preview, direct-Hub, and desktop-gateway workspaces sharing the same origin.
        if (pkt.workspaceScope !== currentWorkspaceScope()) return;
        handleChannelPacket(pkt);
      };
    } catch {
      channel = null;
    }
    return channel;
  }

  function postChannel(pkt: ChannelPacketBody) {
    const ch = ensureChannel();
    if (!ch) return;
    try {
      const full: ChannelPacket = {
        ...pkt,
        senderId,
        workspaceScope: currentWorkspaceScope(),
      };
      ch.postMessage(full);
    } catch {
      // ignore closed or non-cloneable channel errors
    }
  }

  function applyStateInternal(
    surfaceKey: string,
    taskId: string,
    explicitId: string | undefined,
    nextState: unknown,
    updatedAt: number,
    broadcast: boolean,
    notifyLocal = false,
  ): boolean {
    hydrate();
    const encoded = serializeBoundedJson(nextState);
    if (encoded === null) return false;
    const normalized = JSON.parse(encoded) as unknown;
    lruSet(states, surfaceKey, { value: normalized, updatedAt }, SURFACE_MAX_ENTRIES, (sk) => isPinnedSurfaceKey(sk));
    if (explicitId) {
      const idxKey = makeNamedSurfaceIndexKey(taskId, explicitId);
      const prevNamed = namedStates.get(idxKey);
      const rec = records.get(surfaceKey);
      const isOlderThanNamed = Boolean(
        prevNamed &&
          prevNamed.latestSurfaceKey &&
          prevNamed.latestSurfaceKey !== surfaceKey &&
          compareSurfaceOrder(rec?.order, prevNamed.latestOrder) < 0,
      );
      if (!isOlderThanNamed) {
        lruSet(
          namedStates,
          idxKey,
          {
            value: normalized,
            latestSurfaceKey: prevNamed?.latestSurfaceKey || surfaceKey,
            latestOrder: rec?.order ?? prevNamed?.latestOrder,
            updatedAt,
          },
          SURFACE_MAX_ENTRIES,
          isPinnedNamedEntry,
        );
      }
    }
    persist();
    emit();
    if (notifyLocal) {
      notifyExternalState(surfaceKey, normalized);
    }
    if (broadcast) {
      postChannel({
        kind: 'state-update',
        surfaceKey,
        taskId,
        ...(explicitId ? { explicitId } : {}),
        state: normalized,
        updatedAt,
      });
    }
    return true;
  }

  function handleChannelPacket(pkt: ChannelPacket) {
    hydrate();
    switch (pkt.kind) {
      case 'state-update': {
        applyStateInternal(pkt.surfaceKey, pkt.taskId, pkt.explicitId, pkt.state, pkt.updatedAt, false, true);
        break;
      }
      case 'selection-update': {
        if (pkt.selection) {
          selectionByTask = { ...selectionByTask, [pkt.taskId]: pkt.selection };
        } else if (selectionByTask[pkt.taskId]) {
          const next = { ...selectionByTask };
          delete next[pkt.taskId];
          selectionByTask = next;
        }
        emit();
        break;
      }
      case 'code-update': {
        if (pkt.record?.surfaceKey) {
          lruSet(records, pkt.record.surfaceKey, pkt.record, SURFACE_MAX_ENTRIES, (sk) => isPinnedSurfaceKey(sk));
          persist();
          emit();
        }
        break;
      }
      case 'revision-advance': {
        if (pkt.record?.surfaceKey) {
          const idxKey = makeNamedSurfaceIndexKey(pkt.taskId, pkt.explicitId);
          const prevNamed = namedStates.get(idxKey);
          const isOlder = Boolean(
            prevNamed &&
              prevNamed.latestSurfaceKey !== pkt.record.surfaceKey &&
              compareSurfaceOrder(pkt.record.order, prevNamed.latestOrder) < 0,
          );
          lruSet(records, pkt.record.surfaceKey, pkt.record, SURFACE_MAX_ENTRIES, (sk) => isPinnedSurfaceKey(sk));
          if (!isOlder && pkt.hasState && serializeBoundedJson(pkt.state) !== null) {
            lruSet(
              states,
              pkt.record.surfaceKey,
              { value: pkt.state, updatedAt: pkt.record.updatedAt },
              SURFACE_MAX_ENTRIES,
              (sk) => isPinnedSurfaceKey(sk),
            );
          }
          persist();
          emit();
          if (!isOlder) {
            for (const fn of revisionAdvanceListeners) fn(pkt);
          }
        }
        break;
      }
      case 'window-opened': {
        addWindowOpenKey(pkt.surfaceKey);
        if (rightStageByTask[pkt.taskId] === pkt.surfaceKey) {
          const nextRight = { ...rightStageByTask };
          delete nextRight[pkt.taskId];
          rightStageByTask = nextRight;
        }
        emit();
        break;
      }
      case 'window-closed': {
        if (windowOpenKeys[pkt.surfaceKey]) {
          const nextWin = { ...windowOpenKeys };
          delete nextWin[pkt.surfaceKey];
          windowOpenKeys = nextWin;
          emit();
        }
        break;
      }
      case 'slot-transfer': {
        if (pkt.record?.surfaceKey) {
          lruSet(records, pkt.record.surfaceKey, pkt.record, SURFACE_MAX_ENTRIES, (sk) => isPinnedSurfaceKey(sk));
        }
        if (pkt.hasState && serializeBoundedJson(pkt.state) !== null) {
          lruSet(
            states,
            pkt.surfaceKey,
            { value: pkt.state, updatedAt: Date.now() },
            SURFACE_MAX_ENTRIES,
            (sk) => isPinnedSurfaceKey(sk),
          );
        }
        if (pkt.targetSlot === 'right') {
          const nextWin = { ...windowOpenKeys };
          delete nextWin[pkt.surfaceKey];
          windowOpenKeys = nextWin;
          setRightStageForTask(pkt.taskId, pkt.surfaceKey);
          manualRightOpenSeqByTask = {
            ...manualRightOpenSeqByTask,
            [pkt.taskId]: (manualRightOpenSeqByTask[pkt.taskId] ?? 0) + 1,
          };
          dismissedKeys.delete(pkt.surfaceKey);
          persist();
          emit();
        } else if (pkt.targetSlot === 'top') {
          const nextWin = { ...windowOpenKeys };
          delete nextWin[pkt.surfaceKey];
          windowOpenKeys = nextWin;
          if (rightStageByTask[pkt.taskId] === pkt.surfaceKey) {
            const nextRight = { ...rightStageByTask };
            delete nextRight[pkt.taskId];
            rightStageByTask = nextRight;
          }
          reclaimedInlineKeys = { ...reclaimedInlineKeys, [pkt.surfaceKey]: true };
          persist();
          emit();
        }
        for (const fn of slotTransferListeners) fn(pkt);
        break;
      }
      case 'request-snapshot': {
        let rec = records.get(pkt.surfaceKey);
        if (!rec && pkt.explicitId) {
          const idx = namedStates.get(makeNamedSurfaceIndexKey(pkt.taskId, pkt.explicitId));
          if (idx?.latestSurfaceKey) {
            rec = records.get(idx.latestSurfaceKey);
          }
        }
        if (rec) {
          const st = states.get(rec.surfaceKey);
          postChannel({
            kind: 'snapshot-reply',
            record: rec,
            ...(st ? { state: st.value, hasState: true } : {}),
          });
        }
        break;
      }
      case 'snapshot-reply': {
        if (pkt.record?.surfaceKey) {
          lruSet(records, pkt.record.surfaceKey, pkt.record, SURFACE_MAX_ENTRIES, (sk) => isPinnedSurfaceKey(sk));
          if (pkt.hasState && !states.has(pkt.record.surfaceKey) && serializeBoundedJson(pkt.state) !== null) {
            lruSet(
              states,
              pkt.record.surfaceKey,
              { value: pkt.state, updatedAt: pkt.record.updatedAt },
              SURFACE_MAX_ENTRIES,
              (sk) => isPinnedSurfaceKey(sk),
            );
          }
          persist();
          emit();
        }
        break;
      }
    }
  }

  return {
    subscribe(fn: () => void): () => void {
      hydrate();
      ensureChannel();
      listeners.add(fn);
      return () => {
        listeners.delete(fn);
      };
    },

    getSnapshot(): SurfaceStoreSnapshot {
      hydrate();
      return snapshot;
    },

    subscribeExternalState(surfaceKey: string, fn: (state: unknown) => void): () => void {
      ensureChannel();
      let set = externalStateListeners.get(surfaceKey);
      if (!set) {
        set = new Set();
        externalStateListeners.set(surfaceKey, set);
      }
      set.add(fn);
      return () => {
        const cur = externalStateListeners.get(surfaceKey);
        if (!cur) return;
        cur.delete(fn);
        if (cur.size === 0) externalStateListeners.delete(surfaceKey);
      };
    },

    subscribeSlotTransfer(fn: (pkt: Extract<ChannelPacket, { kind: 'slot-transfer' }>) => void): () => void {
      ensureChannel();
      slotTransferListeners.add(fn);
      return () => {
        slotTransferListeners.delete(fn);
      };
    },

    subscribeRevisionAdvance(fn: (pkt: Extract<ChannelPacket, { kind: 'revision-advance' }>) => void): () => void {
      ensureChannel();
      revisionAdvanceListeners.add(fn);
      return () => {
        revisionAdvanceListeners.delete(fn);
      };
    },

    registerSurface(input: {
      taskId: string;
      rootMessageId: string;
      blockId: string;
      explicitId?: string;
      title: string;
      preferredSlot: SurfacePreferredSlot;
      height?: number;
      code: string;
      order?: SurfaceMessageOrder;
    }): SurfaceRecord {
      hydrate();
      ensureChannel();
      const surfaceKey = makeSurfaceKey(input.taskId, input.rootMessageId, input.blockId);
      const existing = records.get(surfaceKey);
      const now = Date.now();
      const effectiveOrder = input.order ?? existing?.order;

      if (
        existing &&
        existing.code === input.code &&
        existing.title === input.title &&
        existing.preferredSlot === input.preferredSlot &&
        existing.height === input.height &&
        existing.explicitId === input.explicitId &&
        compareSurfaceOrder(effectiveOrder, existing.order) === 0
      ) {
        return existing;
      }

      const isCodeChanged = Boolean(existing && existing.code !== input.code);
      const record: SurfaceRecord = {
        surfaceKey,
        taskId: input.taskId,
        rootMessageId: input.rootMessageId,
        blockId: input.blockId,
        ...(input.explicitId ? { explicitId: input.explicitId } : {}),
        title: input.title,
        preferredSlot: input.preferredSlot,
        ...(input.height !== undefined ? { height: input.height } : {}),
        ...(effectiveOrder ? { order: effectiveOrder } : {}),
        code: input.code,
        revision: existing ? (isCodeChanged ? existing.revision + 1 : existing.revision) : 1,
        updatedAt: now,
      };

      lruSet(records, surfaceKey, record, SURFACE_MAX_ENTRIES, (sk) => isPinnedSurfaceKey(sk));

      let hasSeededState = false;
      let advancedNamed = false;

      if (input.explicitId) {
        const idxKey = makeNamedSurfaceIndexKey(input.taskId, input.explicitId);
        const priorNamed = namedStates.get(idxKey);
        const activeRightKey = rightStageByTask[input.taskId];
        const activeRec = activeRightKey ? records.get(activeRightKey) : undefined;

        const isOlderThanNamed = Boolean(
          priorNamed &&
            priorNamed.latestSurfaceKey &&
            priorNamed.latestSurfaceKey !== surfaceKey &&
            compareSurfaceOrder(effectiveOrder, priorNamed.latestOrder) < 0,
        );
        const isOlderThanActiveRight = Boolean(
          activeRec &&
            activeRec.surfaceKey !== surfaceKey &&
            activeRec.explicitId === input.explicitId &&
            compareSurfaceOrder(effectiveOrder, activeRec.order) < 0,
        );
        const isHistoricalBackfill = isOlderThanNamed || isOlderThanActiveRight;

        if (!isHistoricalBackfill) {
          // Seed initial state for a newer turn emitting the same explicit ID.
          if (!states.has(surfaceKey) && priorNamed) {
            lruSet(
              states,
              surfaceKey,
              { value: priorNamed.value, updatedAt: now },
              SURFACE_MAX_ENTRIES,
              (sk) => isPinnedSurfaceKey(sk),
            );
            hasSeededState = true;
          }

          const currentStateEntry = states.get(surfaceKey);
          const latestStateValue = currentStateEntry ? currentStateEntry.value : priorNamed?.value;
          lruSet(
            namedStates,
            idxKey,
            {
              value: latestStateValue ?? null,
              latestSurfaceKey: surfaceKey,
              ...(effectiveOrder ? { latestOrder: effectiveOrder } : {}),
              updatedAt: now,
            },
            SURFACE_MAX_ENTRIES,
            isPinnedNamedEntry,
          );

          // If Right Stage is currently open on an older revision of this explicitId in the same task,
          // smoothly advance the active right stage to the new revision while preserving state.
          if (activeRightKey && activeRightKey !== surfaceKey && activeRec?.explicitId === input.explicitId) {
            if (!states.has(surfaceKey) && states.has(activeRightKey)) {
              const carried = states.get(activeRightKey)!;
              lruSet(
                states,
                surfaceKey,
                { value: carried.value, updatedAt: now },
                SURFACE_MAX_ENTRIES,
                (sk) => isPinnedSurfaceKey(sk),
              );
              hasSeededState = true;
            }
            setRightStageForTask(input.taskId, surfaceKey);
            autoOpenSettledKeys.add(surfaceKey);
            advancedNamed = true;
          }

          // Notify any pop-out window watching this (taskId, explicitId) to advance smoothly.
          if (!existing) {
            const carriedState = states.get(surfaceKey);
            postChannel({
              kind: 'revision-advance',
              taskId: input.taskId,
              explicitId: input.explicitId,
              record,
              ...(carriedState ? { state: carriedState.value, hasState: true } : {}),
            });
          }
        }
      }

      if (isCodeChanged) {
        postChannel({ kind: 'code-update', record });
      }

      if (input.preferredSlot === 'top') {
        const curLatestTopKey = latestTopKeyByTask[input.taskId];
        const curLatestTopRec = curLatestTopKey ? records.get(curLatestTopKey) : undefined;
        if (!curLatestTopRec || compareSurfaceOrder(effectiveOrder, curLatestTopRec.order) >= 0) {
          latestTopKeyByTask = { ...latestTopKeyByTask, [input.taskId]: surfaceKey };
        }
      }

      if (hasSeededState || advancedNamed || !existing || isCodeChanged) {
        persist();
        emit();
      }
      return record;
    },

    getRecord(surfaceKey: string): SurfaceRecord | undefined {
      hydrate();
      return records.get(surfaceKey);
    },

    getState(surfaceKey: string): unknown {
      hydrate();
      const hit = states.get(surfaceKey);
      return hit ? hit.value : null;
    },

    setState(surfaceKey: string, nextState: unknown, opts?: { broadcast?: boolean }): boolean {
      hydrate();
      const rec = records.get(surfaceKey);
      return applyStateInternal(
        surfaceKey,
        rec?.taskId ?? '',
        rec?.explicitId,
        nextState,
        Date.now(),
        opts?.broadcast !== false,
        false,
      );
    },

    setSelection(candidate: Omit<SurfaceSelectionCandidate, 'updatedAt'>): void {
      hydrate();
      const entry: SurfaceSelectionCandidate = {
        ...candidate,
        updatedAt: Date.now(),
      };
      selectionByTask = { ...selectionByTask, [candidate.taskId]: entry };
      emit();
      postChannel({ kind: 'selection-update', taskId: candidate.taskId, selection: entry });
    },

    clearSelection(taskId: string): void {
      if (!selectionByTask[taskId]) return;
      const next = { ...selectionByTask };
      delete next[taskId];
      selectionByTask = next;
      emit();
      postChannel({ kind: 'selection-update', taskId, selection: null });
    },

    setLastHeight(surfaceKey: string, height: number): void {
      const clamped = clampSurfaceTopHeight(height, SURFACE_TOP_HEIGHT_MAX);
      if (lastHeightByKey[surfaceKey] === clamped) return;
      lastHeightByKey = { ...lastHeightByKey, [surfaceKey]: clamped };
      emit();
    },

    setTaskLatestAttempt(taskId: string, attemptId: string | undefined): void {
      if (!taskId || !attemptId) return;
      if (latestAttemptByTask[taskId] === attemptId) return;
      latestAttemptByTask = { ...latestAttemptByTask, [taskId]: attemptId };
      emit();
    },

    setRightSlotOccupied(taskId: string, occupied: boolean): void {
      if (!taskId) return;
      if (Boolean(rightSlotOccupiedByTask[taskId]) === occupied) return;
      rightSlotOccupiedByTask = { ...rightSlotOccupiedByTask, [taskId]: occupied };
      emit();
    },

    openInRightStage(taskId: string, surfaceKey: string, opts?: { manual?: boolean }): void {
      hydrate();
      if (!taskId || !surfaceKey) return;
      const manual = opts?.manual !== false;
      const wasWindow = Boolean(windowOpenKeys[surfaceKey]);
      if (wasWindow) {
        const nextWin = { ...windowOpenKeys };
        delete nextWin[surfaceKey];
        windowOpenKeys = nextWin;
      }
      if (reclaimedInlineKeys[surfaceKey]) {
        const nextInline = { ...reclaimedInlineKeys };
        delete nextInline[surfaceKey];
        reclaimedInlineKeys = nextInline;
      }
      setRightStageForTask(taskId, surfaceKey);
      if (manual) {
        dismissedKeys.delete(surfaceKey);
        manualRightOpenSeqByTask = {
          ...manualRightOpenSeqByTask,
          [taskId]: (manualRightOpenSeqByTask[taskId] ?? 0) + 1,
        };
      }
      emit();
      if (wasWindow) {
        const rec = records.get(surfaceKey);
        const st = states.get(surfaceKey);
        postChannel({
          kind: 'slot-transfer',
          taskId,
          surfaceKey,
          targetSlot: 'right',
          ...(rec ? { record: rec } : {}),
          ...(st ? { state: st.value, hasState: true } : {}),
        });
      }
    },

    closeRightStage(taskId: string): void {
      if (!taskId || !rightStageByTask[taskId]) return;
      const next = { ...rightStageByTask };
      delete next[taskId];
      rightStageByTask = next;
      emit();
    },

    dismissRightStage(taskId: string, surfaceKey?: string): void {
      const targetKey = surfaceKey ?? rightStageByTask[taskId];
      if (targetKey) {
        dismissedKeys.add(targetKey);
      }
      if (rightStageByTask[taskId]) {
        const next = { ...rightStageByTask };
        delete next[taskId];
        rightStageByTask = next;
        emit();
      }
    },

    reclaimToInline(taskId: string, surfaceKey: string): void {
      hydrate();
      const wasWindow = Boolean(windowOpenKeys[surfaceKey]);
      if (wasWindow) {
        const nextWin = { ...windowOpenKeys };
        delete nextWin[surfaceKey];
        windowOpenKeys = nextWin;
      }
      if (rightStageByTask[taskId] === surfaceKey) {
        const nextRight = { ...rightStageByTask };
        delete nextRight[taskId];
        rightStageByTask = nextRight;
        dismissedKeys.add(surfaceKey);
      }
      reclaimedInlineKeys = { ...reclaimedInlineKeys, [surfaceKey]: true };
      emit();
      if (wasWindow) {
        postChannel({
          kind: 'slot-transfer',
          taskId,
          surfaceKey,
          targetSlot: 'top',
        });
      }
    },

    clearReclaimedInline(surfaceKey: string): void {
      if (!reclaimedInlineKeys[surfaceKey]) return;
      const next = { ...reclaimedInlineKeys };
      delete next[surfaceKey];
      reclaimedInlineKeys = next;
      emit();
    },

    markWindowOpened(taskId: string, surfaceKey: string, broadcast = true): void {
      hydrate();
      addWindowOpenKey(surfaceKey);
      if (rightStageByTask[taskId] === surfaceKey) {
        const nextRight = { ...rightStageByTask };
        delete nextRight[taskId];
        rightStageByTask = nextRight;
      }
      persist();
      emit();
      if (broadcast) {
        postChannel({ kind: 'window-opened', taskId, surfaceKey });
      }
    },

    markWindowClosed(taskId: string, surfaceKey: string, broadcast = true): void {
      if (windowOpenKeys[surfaceKey]) {
        const nextWin = { ...windowOpenKeys };
        delete nextWin[surfaceKey];
        windowOpenKeys = nextWin;
        emit();
      }
      if (broadcast) {
        postChannel({ kind: 'window-closed', taskId, surfaceKey });
      }
    },

    transferFromWindowToRight(taskId: string, surfaceKey: string): void {
      hydrate();
      const rec = records.get(surfaceKey);
      const st = states.get(surfaceKey);
      if (windowOpenKeys[surfaceKey]) {
        const nextWin = { ...windowOpenKeys };
        delete nextWin[surfaceKey];
        windowOpenKeys = nextWin;
      }
      persist();
      emit();
      postChannel({
        kind: 'slot-transfer',
        taskId,
        surfaceKey,
        targetSlot: 'right',
        ...(rec ? { record: rec } : {}),
        ...(st ? { state: st.value, hasState: true } : {}),
      });
    },

    requestSnapshot(taskId: string, surfaceKey: string, explicitId?: string): void {
      ensureChannel();
      postChannel({
        kind: 'request-snapshot',
        taskId,
        surfaceKey,
        ...(explicitId ? { explicitId } : {}),
      });
    },

    hasForegroundGate(taskId: string): boolean {
      return Boolean(taskId && foregroundGates.has(taskId));
    },

    markLiveEventId(eventId: string, taskId?: string): void {
      const trimmed = eventId.trim();
      const tid = taskId?.trim() ?? '';
      if (!trimmed || !tid) return;
      // Scope live auto-open eligibility strictly to an active foreground session mount.
      if (!foregroundGates.has(tid)) return;
      if (typeof document !== 'undefined' && document.visibilityState !== 'visible') return;
      let set = liveEventIdsByTask.get(tid);
      if (!set) {
        set = new Set<string>();
        liveEventIdsByTask.set(tid, set);
      }
      set.delete(trimmed);
      set.add(trimmed);
      while (set.size > LIVE_EVENT_ID_LIMIT) {
        const oldest = set.values().next().value;
        if (oldest === undefined) break;
        set.delete(oldest);
      }
    },

    clearLiveEventIdsForTask(taskId: string): void {
      if (!taskId) return;
      liveEventIdsByTask.delete(taskId);
    },

    isLiveArrivedMessage(taskId: string, rootMessageId: string, eventIds?: readonly string[]): boolean {
      const set = liveEventIdsByTask.get(taskId);
      if (!set || set.size === 0) return false;
      if (rootMessageId && set.has(rootMessageId)) return true;
      if (eventIds) {
        for (const id of eventIds) {
          if (id && set.has(id)) return true;
        }
      }
      return false;
    },

    registerForegroundGate(taskId: string, probe: () => ForegroundGateSnapshot): () => void {
      foregroundGates.set(taskId, probe);
      return () => {
        if (foregroundGates.get(taskId) === probe) {
          foregroundGates.delete(taskId);
          liveEventIdsByTask.delete(taskId);
        }
      };
    },

    /**
     * Evaluates all 6 non-intrusive auto-open gates AT MOST ONCE when a closed `slot="right"` surface
     * becomes ready. Never queues a delayed popup if any gate fails, and never triggers on `editOf`.
     */
    tryAutoOpenRightStage(params: {
      taskId: string;
      surfaceKey: string;
      preferredSlot: SurfacePreferredSlot;
      rootMessageId: string;
      eventIds?: readonly string[];
      isEdited?: boolean;
    }): boolean {
      hydrate();
      const { taskId, surfaceKey, preferredSlot, rootMessageId, eventIds, isEdited } = params;

      // Gate 1: Block explicitly requests slot="right".
      if (preferredSlot !== 'right') return false;

      // Never trigger auto-open from an in-place bus_say editOf update.
      if (isEdited) {
        autoOpenSettledKeys.add(surfaceKey);
        return false;
      }

      // Gate 6: Never auto-open twice or after manual user dismissal.
      if (autoOpenSettledKeys.has(surfaceKey) || dismissedKeys.has(surfaceKey)) {
        return false;
      }

      // Mark settled immediately so failed gates never queue a delayed popup.
      autoOpenSettledKeys.add(surfaceKey);

      // Gate 2: Message event ID must have arrived live during the current foreground session mount.
      if (!this.isLiveArrivedMessage(taskId, rootMessageId, eventIds)) return false;

      // Gate 3: Foreground visible, at bottom, and not actively typing / IME-composing / editing queue.
      const gateProbe = foregroundGates.get(taskId);
      if (!gateProbe) return false;
      const fg = gateProbe();
      if (!fg.isForeground || !fg.atBottom || fg.composerBusy) return false;

      // Gate 4: Right slot is not occupied by ChildSessionDrawer, Hebi8 docks, ReviewOverlay, or another open surface.
      if (useWorkbenchStore.getState().review !== null) return false;
      if (rightSlotOccupiedByTask[taskId]) return false;
      if (rightStageByTask[taskId] && rightStageByTask[taskId] !== surfaceKey) return false;
      if (windowOpenKeys[surfaceKey]) return false;

      // Gate 5: Desktop viewport width >= 860.
      const viewportW = typeof window !== 'undefined' ? window.innerWidth : 0;
      if (viewportW < SURFACE_MIN_AUTO_OPEN_WIDTH) return false;

      setRightStageForTask(taskId, surfaceKey);
      emit();
      return true;
    },

    isDismissed(surfaceKey: string): boolean {
      return dismissedKeys.has(surfaceKey);
    },

    resetForTests(): void {
      records.clear();
      states.clear();
      namedStates.clear();
      rightStageByTask = {};
      activeRightTaskId = '';
      manualRightOpenSeqByTask = {};
      rightSlotOccupiedByTask = {};
      windowOpenKeys = {};
      selectionByTask = {};
      latestAttemptByTask = {};
      latestTopKeyByTask = {};
      lastHeightByKey = {};
      reclaimedInlineKeys = {};
      liveEventIdsByTask.clear();
      autoOpenSettledKeys.clear();
      dismissedKeys.clear();
      foregroundGates.clear();
      externalStateListeners.clear();
      slotTransferListeners.clear();
      revisionAdvanceListeners.clear();
      hydrated = true;
      if (channel) {
        try {
          channel.close();
        } catch {
          // ignore
        }
        channel = null;
      }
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

export const htmlSurfaceStore = createHtmlSurfaceStore();

/**
 * Called ONLY from `useRealtimeSync` in the non-replaying `msg.type === 'event'` branch.
 * Stamps newly arrived assistant prose event IDs strictly for the active foreground session
 * (excluding `editOf` in-place edits).
 */
export function stampLiveHtmlSurfaceEvent(ev: EventRecord): void {
  if (!ev || ev.kind !== 'acp.message_batch' || !ev.eventId || !ev.taskId) return;
  const editOf = typeof ev.payload?.editOf === 'string' ? ev.payload.editOf.trim() : '';
  if (editOf) return;
  htmlSurfaceStore.markLiveEventId(ev.eventId, ev.taskId);
}

export function useHtmlSurfaceSnapshot(): SurfaceStoreSnapshot {
  return useSyncExternalStore(htmlSurfaceStore.subscribe, htmlSurfaceStore.getSnapshot);
}

export function useActiveRightSurface(taskId: string | undefined): string | null {
  const snap = useHtmlSurfaceSnapshot();
  if (!taskId) return null;
  return snap.rightStageByTask[taskId] ?? null;
}

export function useManualRightOpenSeq(taskId: string | undefined): number {
  const snap = useHtmlSurfaceSnapshot();
  if (!taskId) return 0;
  return snap.manualRightOpenSeqByTask[taskId] ?? 0;
}

export function buildSurfacePopoutUrl(taskId: string, rootMessageId: string, blockId: string): string {
  const ref = encodeSurfaceRef(rootMessageId, blockId);
  const hash = `#/surface/${encodeURIComponent(taskId)}/${ref}`;
  if (typeof window === 'undefined') return hash;
  try {
    const u = new URL(window.location.href);
    u.hash = hash;
    return u.toString();
  } catch {
    return `${window.location.origin}${window.location.pathname}${window.location.search}${hash}`;
  }
}
