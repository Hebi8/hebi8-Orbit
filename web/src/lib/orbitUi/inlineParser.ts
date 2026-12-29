import {
  VALID_ID_RE,
  clampStepNumber,
  normalizeOrbitUiInfo,
  parseBool,
  parseFiniteNum,
  parseMode,
  tokenizeAttributes,
  type OrbitUiInlineSpec,
  type OrbitUiOption,
} from './types';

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
  const rawInfo = attrs.info ?? attrs.description ?? attrs.tooltip;
  const info = rawInfo !== undefined ? normalizeOrbitUiInfo(rawInfo.replace(/\\n/g, '\n')) : undefined;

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
    const explicitVal = attrs.value?.trim() || attrs.defaultvalue?.trim() || attrs.default?.trim();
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
      ...(info ? { info } : {}),
      mode: explicitMode ?? 'async',
    };
  }

  if (kindRaw === 'toggle' || kindRaw === 'switch') {
    const rawVal = attrs.value !== undefined ? attrs.value : (attrs.defaultvalue ?? attrs.default);
    return {
      kind: 'toggle',
      id,
      label: label || id,
      defaultValue: parseBool(rawVal, false),
      ...(info ? { info } : {}),
      mode: explicitMode ?? 'async',
    };
  }

  if (kindRaw === 'num') {
    const min = parseFiniteNum(attrs.min);
    const max = parseFiniteNum(attrs.max);
    const rawStep = parseFiniteNum(attrs.step);
    const step = rawStep !== undefined && rawStep > 0 ? rawStep : 1;
    const rawVal = parseFiniteNum(attrs.value !== undefined ? attrs.value : (attrs.defaultvalue ?? attrs.default));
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
      ...(info ? { info } : {}),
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
      ...(info ? { info } : {}),
      mode: explicitMode ?? 'sync',
    };
  }

  return null;
}

const BLANK_LINE_RE = /\r?\n[ \t]*\r?\n/;

function isEscapedAt(src: string, idx: number): boolean {
  let backslashes = 0;
  let k = idx - 1;
  while (k >= 0 && src[k] === '\\') {
    backslashes += 1;
    k -= 1;
  }
  return backslashes % 2 === 1;
}

function isFollowedByBlankLine(src: string, nlIdx: number): boolean {
  let k = nlIdx + 1;
  const n = src.length;
  while (k < n && (src[k] === ' ' || src[k] === '\t' || src[k] === '\r')) k++;
  return k < n && src[k] === '\n';
}

/**
 * Finds the matching `}}` closing index for a `{{ui:` tag starting at `startIdx`,
 * respecting single/double quoted attribute strings (allowing single newlines inside quotes).
 * Returns `-1` if unclosed, crossing a blank line, or hitting an unescaped backtick outside quotes.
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
      if (ch === '\n' && isFollowedByBlankLine(src, i)) {
        return -1;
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
    if (ch === '`' && !isEscapedAt(src, i)) {
      return -1;
    }
    if (ch === '\n' && isFollowedByBlankLine(src, i)) {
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
      const stripped = line.replace(/^(?: {0,3}> ?)+/, '');
      const afterMarker = stripped.replace(/^(?: {0,3}(?:[-+*]|\d{1,9}[.)])[ \t]+)+/, '');
      if (!inFence) {
        const openMatch = /^ {0,3}(`{3,}|~{3,})([^\r\n]*)$/.exec(afterMarker);
        if (openMatch && !(openMatch[1][0] === '`' && (openMatch[2] ?? '').includes('`'))) {
          inFence = true;
          fenceChar = openMatch[1][0];
          fenceLen = openMatch[1].length;
          i = lineEnd < n ? lineEnd + 1 : n;
          atLineStart = true;
          continue;
        }
      } else {
        const closeMatch = /^ {0,3}(`{3,}|~{3,})\s*$/.exec(afterMarker);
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
    if (ch === '`' && !isEscapedAt(markdown, i)) {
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
          if (!BLANK_LINE_RE.test(markdown.slice(i + ticks, idx))) {
            i = idx + ticks;
            closedSpan = true;
          }
          break;
        }
        let runEnd = idx + ticks;
        while (runEnd < n && markdown[runEnd] === '`') runEnd++;
        search = runEnd;
      }
      if (!closedSpan) {
        const tail = markdown.slice(i + ticks);
        // Inline code spans cannot cross paragraph breaks; if a blank line follows, treat backticks as literal prose.
        if (BLANK_LINE_RE.test(tail)) {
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
  position?: {
    start?: { offset?: number };
    end?: { offset?: number };
  };
}

const HARD_BARRIER_TYPES = new Set(['code', 'inlineCode', 'html', 'image', 'break', 'orbitUiInline']);

function isSafeQuotedInlineCode(node: MdastNodeLike, openQuote: '"' | "'"): boolean {
  if (node.type !== 'inlineCode' || typeof node.value !== 'string') return false;
  return !node.value.includes(openQuote) && !node.value.includes('{{') && !node.value.includes('}}');
}

function openQuoteInIncompleteInlineUiTag(text: string): '"' | "'" | null {
  let cursor = 0;
  let lastUnclosedIdx = -1;
  while (cursor < text.length) {
    const idx = text.indexOf('{{ui:', cursor);
    if (idx === -1) break;
    const end = findInlineUiTagClose(text, idx);
    if (end === -1) {
      lastUnclosedIdx = idx;
      break;
    }
    cursor = end;
  }
  if (lastUnclosedIdx === -1) return null;
  let quote: '"' | "'" | null = null;
  let i = lastUnclosedIdx + 5;
  const n = text.length;
  while (i < n) {
    const ch = text[i];
    if (quote) {
      if (ch === '\\' && i + 1 < n) {
        i += 2;
        continue;
      }
      if (ch === '\n' && isFollowedByBlankLine(text, i)) return null;
      if (ch === quote) quote = null;
      i++;
      continue;
    }
    if (ch === '"' || ch === "'") {
      quote = ch;
      i++;
      continue;
    }
    if ((ch === '`' && !isEscapedAt(text, i)) || (ch === '\n' && isFollowedByBlankLine(text, i))) {
      return null;
    }
    i++;
  }
  return quote;
}

function containsHardBarrier(node: MdastNodeLike, openQuote: '"' | "'" | null): boolean {
  if (node.type === 'inlineCode') {
    return !(openQuote && isSafeQuotedInlineCode(node, openQuote));
  }
  if (HARD_BARRIER_TYPES.has(node.type)) return true;
  if (!Array.isArray(node.children)) return false;
  return node.children.some((c) => containsHardBarrier(c, openQuote));
}

/**
 * Reconstructs the pre-emphasis raw prose string of a non-barrier phrasing AST node
 * using CommonMark `position.offset` delimiters around recursively reconstructed children
 * (preserving `> ` blockquote prefix stripping performed by CommonMark).
 */
function reconstructPhrasingNode(node: MdastNodeLike, rawSrc: string): string {
  if (node.type === 'text') return node.value ?? '';
  if (node.type === 'inlineCode') {
    const startOff = node.position?.start?.offset;
    const endOff = node.position?.end?.offset;
    if (rawSrc.length > 0 && startOff !== undefined && endOff !== undefined) {
      return rawSrc.slice(startOff, endOff);
    }
    return `\`${node.value ?? ''}\``;
  }
  if (!Array.isArray(node.children)) return node.value ?? '';
  const startOff = node.position?.start?.offset;
  const endOff = node.position?.end?.offset;
  const hasSpan = rawSrc.length > 0 && startOff !== undefined && endOff !== undefined;
  if (node.children.length === 0) {
    return hasSpan ? rawSrc.slice(startOff, endOff) : '';
  }
  const firstStart = node.children[0].position?.start?.offset;
  const lastEnd = node.children[node.children.length - 1].position?.end?.offset;
  const openDelim = hasSpan && firstStart !== undefined ? rawSrc.slice(startOff, firstStart) : '';
  const inner = node.children.map((c) => reconstructPhrasingNode(c, rawSrc)).join('');
  const closeDelim = hasSpan && lastEnd !== undefined ? rawSrc.slice(lastEnd, endOff) : '';
  return `${openDelim}${inner}${closeDelim}`;
}

function hasUnclosedInlineUiTag(text: string): boolean {
  let cursor = 0;
  while (cursor < text.length) {
    const idx = text.indexOf('{{ui:', cursor);
    if (idx === -1) return false;
    const end = findInlineUiTagClose(text, idx);
    if (end === -1) return true;
    cursor = end;
  }
  return false;
}

function makeInlineUiNode(spec: OrbitUiInlineSpec): MdastNodeLike {
  return {
    type: 'orbitUiInline',
    data: {
      hName: 'span',
      hProperties: {
        'data-orbit-ui-inline': JSON.stringify(spec),
      },
    },
  };
}

function parseTextWithInlineUi(
  text: string,
  startOrdinal: number,
): { nodes: MdastNodeLike[]; count: number } {
  const nodes: MdastNodeLike[] = [];
  let cursor = 0;
  let ordinal = startOrdinal;
  while (cursor < text.length) {
    const idx = text.indexOf('{{ui:', cursor);
    if (idx === -1) {
      nodes.push({ type: 'text', value: text.slice(cursor) });
      break;
    }
    const end = findInlineUiTagClose(text, idx);
    if (end === -1) {
      nodes.push({ type: 'text', value: text.slice(cursor) });
      break;
    }
    const rawTag = text.slice(idx, end);
    const spec = parseOrbitUiInlineTag(rawTag, ordinal);
    if (!spec) {
      nodes.push({ type: 'text', value: text.slice(cursor, end) });
      cursor = end;
      continue;
    }
    if (idx > cursor) {
      nodes.push({ type: 'text', value: text.slice(cursor, idx) });
    }
    ordinal += 1;
    nodes.push(makeInlineUiNode(spec));
    cursor = end;
  }
  return { nodes, count: ordinal - startOrdinal };
}

/**
 * Custom remark AST transform walking non-code prose nodes ONLY (never `code`, `inlineCode`, or `html`).
 * When CommonMark/GFM splits a `{{ui:...}}` tag across phrasing nodes (e.g. `*`, `_`, `~`, `[...]`, URLs),
 * coalesces the minimal consecutive non-barrier phrasing run back into raw prose and replaces valid closed
 * tags with phrasing `<span data-orbit-ui-inline="...">` nodes in document ordinal order.
 */
export function remarkOrbitUiInline() {
  return (tree: MdastNodeLike, file?: unknown) => {
    const rawSrc =
      typeof file === 'string'
        ? file
        : file && typeof (file as { value?: unknown }).value === 'string'
          ? (file as { value: string }).value
          : String(file ?? '');
    let ordinal = 0;

    const walk = (node: MdastNodeLike) => {
      if (!node || !Array.isArray(node.children)) return;
      if (node.type === 'code' || node.type === 'inlineCode' || node.type === 'html') return;

      const children = node.children;
      const nextChildren: MdastNodeLike[] = [];
      let i = 0;
      while (i < children.length) {
        const child = children[i];
        if (child.type === 'text' && typeof child.value === 'string' && child.value.includes('{{ui:')) {
          if (hasUnclosedInlineUiTag(child.value)) {
            let buf = child.value;
            let j = i;
            while (j + 1 < children.length && hasUnclosedInlineUiTag(buf)) {
              const next = children[j + 1];
              const openQuote = openQuoteInIncompleteInlineUiTag(buf);
              if (containsHardBarrier(next, openQuote)) break;
              j += 1;
              buf += reconstructPhrasingNode(next, rawSrc);
            }
            if (j > i) {
              const parsed = parseTextWithInlineUi(buf, ordinal);
              if (parsed.count > 0) {
                nextChildren.push(...parsed.nodes);
                ordinal += parsed.count;
                i = j + 1;
                continue;
              }
              nextChildren.push(child);
              i += 1;
              continue;
            }
          }
          const parsed = parseTextWithInlineUi(child.value, ordinal);
          nextChildren.push(...parsed.nodes);
          ordinal += parsed.count;
          i += 1;
          continue;
        }
        walk(child);
        nextChildren.push(child);
        i += 1;
      }
      node.children = nextChildren;
    };

    walk(tree);
  };
}
