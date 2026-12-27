import { memo, useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { AlertCircle, Check, Copy } from 'lucide-react';
import type { RenderOptions } from 'beautiful-mermaid';
import { copyTextToClipboard } from '../lib/clipboard';

type MermaidRenderer = (text: string, options?: RenderOptions) => string;

let mermaidModulePromise: Promise<MermaidRenderer> | null = null;
let cachedMermaidRenderer: MermaidRenderer | null = null;

function loadMermaidRenderer(): Promise<MermaidRenderer> {
  if (cachedMermaidRenderer) return Promise.resolve(cachedMermaidRenderer);
  if (!mermaidModulePromise) {
    mermaidModulePromise = import('beautiful-mermaid')
      .then((mod) => {
        cachedMermaidRenderer = mod.renderMermaidSVG;
        return mod.renderMermaidSVG;
      })
      .catch((err) => {
        mermaidModulePromise = null;
        throw err;
      });
  }
  return mermaidModulePromise;
}

const MERMAID_RENDER_OPTIONS: RenderOptions = {
  bg: 'var(--mmd-bg)',
  fg: 'var(--mmd-fg)',
  line: 'var(--mmd-line)',
  accent: 'var(--mmd-accent)',
  muted: 'var(--mmd-muted)',
  surface: 'var(--mmd-surface)',
  border: 'var(--mmd-border)',
  transparent: true,
  font: 'inherit',
  padding: 20,
};

const FORBIDDEN_TAG_RE = /<(?:script|foreignObject|iframe|object|embed)\b/i;
const FORBIDDEN_TAG_NAMES = new Set(['script', 'foreignobject', 'iframe', 'object', 'embed']);
const URL_ATTR_NAMES = new Set(['href', 'xlink:href', 'src', 'action', 'formaction', 'data', 'poster']);
const ATTR_RE = /([a-zA-Z_:][\w:.-]*)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>`]+)))?/g;

function decodeSafeCodePoint(cp: number): string {
  return Number.isFinite(cp) && cp >= 0 && cp <= 0x10ffff ? String.fromCodePoint(cp) : '';
}

function decodeBasicEntities(val: string): string {
  return val
    .replace(/&#x([0-9a-f]+);?/gi, (_, hex: string) => decodeSafeCodePoint(parseInt(hex, 16)))
    .replace(/&#([0-9]+);?/g, (_, dec: string) => decodeSafeCodePoint(parseInt(dec, 10)))
    .replace(/&colon;/gi, ':')
    .replace(/&tab;|&newline;/gi, '');
}

function decodeCssEscapes(val: string): string {
  return val
    .replace(/\\([0-9a-f]{1,6})\s?/gi, (_, hex: string) => decodeSafeCodePoint(parseInt(hex, 16)))
    .replace(/\\([^\r\n])/g, '$1');
}

function isDangerousUrlValue(raw: string): boolean {
  const normalized = decodeBasicEntities(raw).replace(/[\u0000-\u0020]+/g, '').toLowerCase();
  return (
    normalized.startsWith('javascript:')
    || normalized.startsWith('vbscript:')
    || normalized.startsWith('data:text/html')
    || normalized.startsWith('data:image/svg+xml')
  );
}

function hasUnsafeCssUrl(raw: string): boolean {
  const decoded = decodeCssEscapes(decodeBasicEntities(raw)).replace(/\/\*[\s\S]*?\*\//g, '');
  const compact = decoded.replace(/[\u0000-\u0020]+/g, '').toLowerCase();
  if (
    compact.includes('javascript:')
    || compact.includes('vbscript:')
    || compact.includes('data:text/html')
    || compact.includes('data:image/svg+xml')
  ) {
    return true;
  }
  const urlRe = /url\s*\(([^)]*)\)/gi;
  let m: RegExpExecArray | null;
  while ((m = urlRe.exec(decoded)) !== null) {
    const target = m[1].trim().replace(/^['"]|['"]$/g, '').trim();
    if (!target.startsWith('#')) return true;
  }
  return false;
}

/**
 * Strips `@import ...;` statements while respecting single/double quotes and `(...)`
 * nesting so HTML-encoded query parameters like `&amp;display=swap` inside `url('...')`
 * never truncate the match early and leave broken CSS behind.
 */
function stripCssAtImports(css: string): string {
  let out = '';
  let i = 0;
  const n = css.length;
  while (i < n) {
    if (css[i] === '/' && css[i + 1] === '*') {
      const end = css.indexOf('*/', i + 2);
      if (end === -1) {
        out += css.slice(i);
        break;
      }
      out += css.slice(i, end + 2);
      i = end + 2;
      continue;
    }
    if (css[i] === '@' && /^@import(?=[\s('"])/i.test(css.slice(i))) {
      let quote: string | null = null;
      let parenDepth = 0;
      i += 7;
      while (i < n) {
        const ch = css[i];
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
        if (ch === '(') {
          parenDepth++;
          i++;
          continue;
        }
        if (ch === ')' && parenDepth > 0) {
          parenDepth--;
          i++;
          continue;
        }
        if ((ch === ';' || ch === '\n') && parenDepth === 0) {
          i++;
          break;
        }
        i++;
      }
      continue;
    }
    out += css[i++];
  }
  return out;
}

function prefixSelectorList(rawSelectors: string): string {
  const parts: string[] = [];
  let cur = '';
  let quote: string | null = null;
  let parenDepth = 0;
  let bracketDepth = 0;
  for (let i = 0; i < rawSelectors.length; i++) {
    const ch = rawSelectors[i];
    if (quote) {
      cur += ch;
      if (ch === '\\' && i + 1 < rawSelectors.length) {
        cur += rawSelectors[++i];
      } else if (ch === quote) {
        quote = null;
      }
      continue;
    }
    if (ch === '"' || ch === "'") {
      quote = ch;
      cur += ch;
      continue;
    }
    if (ch === '(') parenDepth++;
    else if (ch === ')' && parenDepth > 0) parenDepth--;
    else if (ch === '[') bracketDepth++;
    else if (ch === ']' && bracketDepth > 0) bracketDepth--;
    if (ch === ',' && parenDepth === 0 && bracketDepth === 0) {
      parts.push(cur);
      cur = '';
      continue;
    }
    cur += ch;
  }
  parts.push(cur);
  return parts
    .map((part) => {
      const trimmed = part.trim();
      if (!trimmed) return part;
      if (trimmed.startsWith('.md-mermaid-stage')) return trimmed;
      return `.md-mermaid-stage ${trimmed}`;
    })
    .join(', ');
}

/**
 * Prefixes every CSS rule selector inside an inline SVG `<style>` block with
 * `.md-mermaid-stage ` so diagram rules (`text`, `.mono`, `svg`, `.xychart-*`)
 * never leak to outside workbench elements.
 */
function scopeCssToMermaidStage(css: string): string {
  let out = '';
  let i = 0;
  const n = css.length;
  let prelude = '';
  while (i < n) {
    if (css[i] === '/' && css[i + 1] === '*') {
      const end = css.indexOf('*/', i + 2);
      if (end === -1) {
        prelude += css.slice(i);
        break;
      }
      if (!prelude.trim()) {
        out += css.slice(i, end + 2);
      } else {
        prelude += css.slice(i, end + 2);
      }
      i = end + 2;
      continue;
    }
    if (css[i] === '{') {
      const trimmedPrelude = prelude.trim();
      const leadWs = prelude.slice(0, prelude.indexOf(trimmedPrelude));
      prelude = '';
      let depth = 1;
      let j = i + 1;
      let quote: string | null = null;
      while (j < n && depth > 0) {
        const ch = css[j];
        if (quote) {
          if (ch === '\\' && j + 1 < n) {
            j += 2;
            continue;
          }
          if (ch === quote) quote = null;
          j++;
          continue;
        }
        if (ch === '/' && css[j + 1] === '*') {
          const end = css.indexOf('*/', j + 2);
          if (end === -1) {
            j = n;
            break;
          }
          j = end + 2;
          continue;
        }
        if (ch === '"' || ch === "'") {
          quote = ch;
        } else if (ch === '{') {
          depth++;
        } else if (ch === '}') {
          depth--;
        }
        j++;
      }
      const blockBody = depth === 0 ? css.slice(i + 1, j - 1) : css.slice(i + 1);
      if (trimmedPrelude.startsWith('@')) {
        const isNested = /^@(?:media|supports|layer|container|document)\b/i.test(trimmedPrelude);
        out += `${leadWs}${trimmedPrelude} {${isNested ? scopeCssToMermaidStage(blockBody) : blockBody}${depth === 0 ? '}' : ''}`;
      } else if (trimmedPrelude) {
        out += `${leadWs}${prefixSelectorList(trimmedPrelude)} {${blockBody}${depth === 0 ? '}' : ''}`;
      } else {
        out += `{${blockBody}${depth === 0 ? '}' : ''}`;
      }
      i = j;
      continue;
    }
    prelude += css[i++];
  }
  return out + prelude;
}

function scanAndValidateSvgTags(svg: string): boolean {
  let i = 0;
  const n = svg.length;
  while (i < n) {
    const lt = svg.indexOf('<', i);
    if (lt === -1) break;
    if (svg.startsWith('<!--', lt)) {
      const end = svg.indexOf('-->', lt + 4);
      if (end === -1) return false;
      i = end + 3;
      continue;
    }
    if (svg.startsWith('</', lt) || svg.startsWith('<?', lt) || svg.startsWith('<!', lt)) {
      const gt = svg.indexOf('>', lt + 2);
      if (gt === -1) return false;
      i = gt + 1;
      continue;
    }
    let j = lt + 1;
    while (j < n && /[a-zA-Z0-9_:-]/.test(svg[j])) j++;
    const tagName = svg.slice(lt + 1, j).toLowerCase();
    if (!tagName || FORBIDDEN_TAG_NAMES.has(tagName)) return false;

    let quote: string | null = null;
    let endTag = -1;
    let k = j;
    while (k < n) {
      const ch = svg[k];
      if (quote) {
        if (ch === quote) quote = null;
      } else if (ch === '"' || ch === "'") {
        quote = ch;
      } else if (ch === '>') {
        endTag = k;
        break;
      }
      k++;
    }
    if (endTag === -1) return false;

    const attrs = svg.slice(j, endTag).replace(/\/$/, '');
    if (attrs.trim()) {
      ATTR_RE.lastIndex = 0;
      let attrMatch: RegExpExecArray | null;
      while ((attrMatch = ATTR_RE.exec(attrs)) !== null) {
        const name = attrMatch[1].toLowerCase();
        const val = attrMatch[2] ?? attrMatch[3] ?? attrMatch[4] ?? '';
        if (/^on[a-z]+$/.test(name)) return false;
        if (URL_ATTR_NAMES.has(name) && isDangerousUrlValue(val)) return false;
        if (!name.startsWith('data-') && hasUnsafeCssUrl(val)) return false;
        if (name === 'style') {
          const decoded = decodeCssEscapes(decodeBasicEntities(val)).toLowerCase();
          if (decoded.includes('expression(') || decoded.includes('@import')) {
            return false;
          }
        }
      }
    }

    i = endTag + 1;
    if (tagName === 'style') {
      const closeStyle = svg.toLowerCase().indexOf('</style>', i);
      if (closeStyle === -1) return false;
      i = closeStyle + 8;
    }
  }
  return true;
}

/**
 * Defense-in-depth validation and scoping for rendered Mermaid SVGs:
 * - Requires a single `<svg ...>...</svg>` root
 * - Rejects `<script>`, `<foreignObject>`, `<iframe>`, inline `on*=` event handlers,
 *   and unsafe URLs in link/paint/presentation/style attributes (`fill`, `stroke`, `filter`, `clip-path`, `mask`, `marker-*`, etc.)
 * - Fully strips external `@import` font rules and scopes all `<style>` selectors to `.md-mermaid-stage`
 */
export function sanitizeMermaidSvg(raw: string): string | null {
  const trimmed = raw.trim();
  if (!/^<svg\b/i.test(trimmed) || !/<\/svg>$/i.test(trimmed)) return null;
  if (FORBIDDEN_TAG_RE.test(trimmed)) return null;
  if (!scanAndValidateSvgTags(trimmed)) return null;

  let unsafeStyle = false;
  const scoped = trimmed.replace(/<style\b[^>]*>([\s\S]*?)<\/style>/gi, (_full, cssBody: string) => {
    const cleaned = stripCssAtImports(cssBody);
    const lower = decodeCssEscapes(decodeBasicEntities(cleaned)).toLowerCase();
    if (
      hasUnsafeCssUrl(cleaned)
      || /expression\s*\(/.test(lower)
      || /@import\b/.test(lower)
    ) {
      unsafeStyle = true;
      return '';
    }
    return `<style>${scopeCssToMermaidStage(cleaned)}</style>`;
  });

  return unsafeStyle ? null : scoped;
}

type CopyState = 'idle' | 'copied' | 'failed';
type MermaidView = 'diagram' | 'source';

export interface MdMermaidBlockProps {
  code: string;
  closed: boolean;
  streaming: boolean;
}

export const MdMermaidBlock = memo(function MdMermaidBlock({ code, closed, streaming }: MdMermaidBlockProps) {
  const isWaitingForClose = streaming && !closed;
  const hasCode = code.trim().length > 0;
  const shouldLoad = !isWaitingForClose && hasCode;

  const [renderer, setRenderer] = useState<MermaidRenderer | null>(() => cachedMermaidRenderer);
  const [loadFailed, setLoadFailed] = useState(false);
  const [view, setView] = useState<MermaidView>('diagram');
  const [copyState, setCopyState] = useState<CopyState>('idle');
  const timerRef = useRef<number | null>(null);

  useEffect(() => {
    return () => {
      if (timerRef.current !== null) window.clearTimeout(timerRef.current);
    };
  }, []);

  useEffect(() => {
    if (!shouldLoad || renderer) return;
    let cancelled = false;
    setLoadFailed(false);
    void loadMermaidRenderer()
      .then((fn) => {
        if (!cancelled) setRenderer(() => fn);
      })
      .catch(() => {
        if (!cancelled) setLoadFailed(true);
      });
    return () => {
      cancelled = true;
    };
  }, [shouldLoad, renderer]);

  const renderedSvg = useMemo<string | null>(() => {
    if (!shouldLoad || !renderer) return null;
    try {
      const rawSvg = renderer(code, MERMAID_RENDER_OPTIONS);
      return sanitizeMermaidSvg(rawSvg);
    } catch {
      return null;
    }
  }, [shouldLoad, renderer, code]);

  const handleCopy = useCallback(() => {
    void copyTextToClipboard(code).then((ok) => {
      setCopyState(ok ? 'copied' : 'failed');
      if (timerRef.current !== null) window.clearTimeout(timerRef.current);
      timerRef.current = window.setTimeout(() => {
        timerRef.current = null;
        setCopyState('idle');
      }, ok ? 1500 : 2200);
    });
  }, [code]);

  if (isWaitingForClose) {
    return (
      <div className="md-codeblock md-mermaid-block">
        <div className="md-code-hd">
          <span className="md-code-lang">mermaid · 生成中…</span>
        </div>
        <div className="md-mermaid-status">等待图表生成完成…</div>
      </div>
    );
  }

  const copyLabel = copyState === 'copied' ? '已复制' : copyState === 'failed' ? '复制失败' : '复制';
  const copyButton = (
    <button
      type="button"
      className={`md-code-copy ${copyState === 'copied' ? 'is-copied' : copyState === 'failed' ? 'is-failed' : ''}`}
      title={copyState === 'idle' ? '复制代码' : copyLabel}
      aria-label={copyState === 'idle' ? '复制代码' : copyLabel}
      onClick={handleCopy}
    >
      {copyState === 'copied' ? (
        <Check size={11.5} strokeWidth={2} />
      ) : copyState === 'failed' ? (
        <AlertCircle size={11.5} strokeWidth={1.8} />
      ) : (
        <Copy size={11.5} strokeWidth={1.7} />
      )}
      <span>{copyLabel}</span>
    </button>
  );

  if (shouldLoad && !renderer && !loadFailed) {
    return (
      <div className="md-codeblock md-mermaid-block">
        <div className="md-code-hd">
          <span className="md-code-lang">mermaid</span>
          <div className="md-code-actions">{copyButton}</div>
        </div>
        <div className="md-mermaid-status">加载图表中…</div>
      </div>
    );
  }

  if (!renderedSvg) {
    return (
      <div className="md-codeblock md-mermaid-block">
        <div className="md-code-hd">
          <span className="md-code-lang">mermaid</span>
          <div className="md-code-actions">{copyButton}</div>
        </div>
        <pre className="md-code-pre">
          <code className="language-mermaid">{code}</code>
        </pre>
      </div>
    );
  }

  return (
    <div className="md-codeblock md-mermaid-block">
      <div className="md-code-hd">
        <span className="md-code-lang">mermaid</span>
        <div className="md-code-actions">
          <button
            type="button"
            className={`md-mermaid-tab ${view === 'diagram' ? 'is-on' : ''}`}
            aria-pressed={view === 'diagram'}
            onClick={() => setView('diagram')}
          >
            图形
          </button>
          <button
            type="button"
            className={`md-mermaid-tab ${view === 'source' ? 'is-on' : ''}`}
            aria-pressed={view === 'source'}
            onClick={() => setView('source')}
          >
            源码
          </button>
          {copyButton}
        </div>
      </div>
      {view === 'diagram' ? (
        <div
          className="md-mermaid-stage"
          role="img"
          aria-label="Mermaid diagram"
          dangerouslySetInnerHTML={{ __html: renderedSvg }}
        />
      ) : (
        <pre className="md-code-pre">
          <code className="language-mermaid">{code}</code>
        </pre>
      )}
    </div>
  );
});
