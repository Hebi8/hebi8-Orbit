import {
  DEFAULT_SURFACE_TITLE,
  SURFACE_TOP_HEIGHT_MAX,
  VALID_SLUG_RE,
  clampSurfaceTopHeight,
  type OrbitHtmlFenceMeta,
  type ScannedOrbitHtmlFence,
  type SurfacePreferredSlot,
} from './types';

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
