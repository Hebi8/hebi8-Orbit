import type { ThemeMode } from '../../store/useWorkbenchStore';
import {
  SURFACE_CSP_CONTENT,
  SURFACE_MAX_ERRORS,
  SURFACE_MAX_ERROR_CHARS,
  SURFACE_MAX_LABEL_CHARS,
  SURFACE_MAX_SELECTION_TEXT_CHARS,
  SURFACE_TOP_HEIGHT_MAX,
  clampSurfaceTopHeight,
  encodeSurfaceRef,
  serializeBoundedJson,
  type BuildSurfaceSrcDocOptions,
  type SurfaceGuestMessage,
} from './types';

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
