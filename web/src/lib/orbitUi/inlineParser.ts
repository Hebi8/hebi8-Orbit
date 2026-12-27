import {
  VALID_ID_RE,
  clampStepNumber,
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
