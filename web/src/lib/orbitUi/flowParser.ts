import {
  ORBIT_UI_MAX_CONTROLS_PER_BLOCK,
  VALID_ID_RE,
  clampStepNumber,
  normalizeOrbitUiInfo,
  parseBool,
  parseFiniteNum,
  parseMode,
  tokenizeAttributes,
  type OrbitUiFenceMeta,
  type OrbitUiFlowItem,
  type OrbitUiMetricEntry,
  type OrbitUiMode,
  type OrbitUiOption,
  type ParsedOrbitUiFlow,
  type ScannedOrbitUiFence,
} from './types';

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
      const label =
        (typeof o.label === 'string' && o.label.trim()) ||
        (typeof o.title === 'string' && o.title.trim()) ||
        value;
      const sub = typeof o.sub === 'string' && o.sub.trim() ? o.sub.trim() : undefined;
      const info = normalizeOrbitUiInfo(o.info) ?? normalizeOrbitUiInfo(o.tooltip);
      opts.push({ value, label, ...(sub ? { sub } : {}), ...(info ? { info } : {}) });
    }
  }
  return opts;
}

function canonicalFlowType(typeRaw: string): string {
  switch (typeRaw) {
    case 'seg':
    case 'choice':
    case 'select':
    case 'radio':
    case 'radiogroup':
      return 'seg';
    case 'switch':
    case 'toggle':
      return 'switch';
    case 'checks':
    case 'checkbox':
    case 'checkboxes':
    case 'multiselect':
      return 'checks';
    case 'slider':
    case 'number':
    case 'range':
      return 'slider';
    case 'input':
    case 'text':
      return 'input';
    case 'metric':
      return 'metric';
    case 'action':
    case 'button':
    case 'submit':
      return 'action';
    default:
      return typeRaw;
  }
}

interface FlowCandidate {
  raw: unknown;
  defaultMode: OrbitUiMode;
  explicitMode?: OrbitUiMode;
}

function expandFlowCandidate(
  raw: unknown,
  defaultMode: OrbitUiMode,
  explicitBlockMode?: OrbitUiMode,
  depth = 0,
): FlowCandidate[] {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return [];
  const obj = raw as Record<string, unknown>;
  const typeRaw = typeof obj.type === 'string' ? obj.type.trim().toLowerCase() : '';
  if (depth < 2 && (typeRaw === 'form' || typeRaw === 'group' || typeRaw === 'panel')) {
    const innerRaw = Array.isArray(obj.fields)
      ? obj.fields
      : Array.isArray(obj.items)
        ? obj.items
        : Array.isArray(obj.controls)
          ? obj.controls
          : null;
    if (!innerRaw) return [];
    const wrapperMode = parseMode(obj.mode);
    const effDefault = wrapperMode ?? defaultMode;
    const effExplicit = wrapperMode ?? explicitBlockMode;
    const out: FlowCandidate[] = [];
    for (const child of innerRaw) {
      if (out.length >= ORBIT_UI_MAX_CONTROLS_PER_BLOCK) break;
      const expanded = expandFlowCandidate(child, effDefault, effExplicit, depth + 1);
      for (const entry of expanded) {
        if (out.length >= ORBIT_UI_MAX_CONTROLS_PER_BLOCK) break;
        out.push(entry);
      }
    }
    const submitLabel =
      (typeof obj.submitLabel === 'string' && obj.submitLabel.trim()) ||
      (typeof obj.actionLabel === 'string' && obj.actionLabel.trim()) ||
      '';
    if (submitLabel && out.length < ORBIT_UI_MAX_CONTROLS_PER_BLOCK) {
      const hasAction = out.some((entry) => {
        if (!entry.raw || typeof entry.raw !== 'object' || Array.isArray(entry.raw)) return false;
        const t = typeof (entry.raw as Record<string, unknown>).type === 'string'
          ? ((entry.raw as Record<string, unknown>).type as string).trim().toLowerCase()
          : '';
        return canonicalFlowType(t) === 'action';
      });
      if (!hasAction) {
        out.push({
          raw: { type: 'action', label: submitLabel },
          defaultMode: effDefault,
          explicitMode: effExplicit,
        });
      }
    }
    return out;
  }
  return [{ raw, defaultMode, explicitMode: explicitBlockMode }];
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
  const type = canonicalFlowType(typeRaw);

  const rawId = typeof obj.id === 'string' ? obj.id.trim() : '';
  const rawName = typeof obj.name === 'string' ? obj.name.trim() : '';
  const fallbackId = blockOrdinal === 0 ? `row-${idx}` : `b${blockOrdinal}-row-${idx}`;
  const id = (rawId && VALID_ID_RE.test(rawId) ? rawId : '') || (rawName && VALID_ID_RE.test(rawName) ? rawName : '') || fallbackId;
  const itemMode = parseMode(obj.mode);
  const resolvedMode = itemMode ?? defaultMode;
  const label =
    (typeof obj.label === 'string' && obj.label.trim()) ||
    (typeof obj.title === 'string' && obj.title.trim()) ||
    '';
  const rawValue =
    obj.value !== undefined
      ? obj.value
      : obj.defaultValue !== undefined
        ? obj.defaultValue
        : obj.default;
  const info =
    normalizeOrbitUiInfo(obj.info) ??
    normalizeOrbitUiInfo(obj.description) ??
    normalizeOrbitUiInfo(obj.tooltip);

  if (type === 'seg') {
    const options = normalizeOptions(obj.options);
    if (options.length === 0) return null;
    const rawVal =
      typeof rawValue === 'string'
        ? rawValue.trim()
        : typeof rawValue === 'number' && Number.isFinite(rawValue)
          ? String(rawValue)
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
      ...(info ? { info } : {}),
      mode: resolvedMode,
    };
  }

  if (type === 'switch') {
    const sub = typeof obj.sub === 'string' && obj.sub.trim() ? obj.sub.trim() : undefined;
    return {
      type: 'switch',
      id,
      label: label || id,
      ...(sub ? { sub } : {}),
      defaultValue: parseBool(rawValue, false),
      ...(info ? { info } : {}),
      mode: resolvedMode,
    };
  }

  if (type === 'checks') {
    const options = normalizeOptions(obj.options);
    if (options.length === 0) return null;
    const validSet = new Set(options.map((o) => o.value));
    const defaultValue = Array.isArray(rawValue)
      ? rawValue
          .map((x) => (typeof x === 'string' ? x.trim() : typeof x === 'number' ? String(x) : ''))
          .filter((x) => x && validSet.has(x))
      : [];
    return {
      type: 'checks',
      id,
      label: label || id,
      options,
      defaultValue: [...new Set(defaultValue)],
      ...(info ? { info } : {}),
      mode: resolvedMode,
    };
  }

  if (type === 'slider') {
    const min = parseFiniteNum(obj.min) ?? 0;
    const rawMax = parseFiniteNum(obj.max) ?? 100;
    const max = rawMax > min ? rawMax : min + 1;
    const rawStep = parseFiniteNum(obj.step);
    const step = rawStep !== undefined && rawStep > 0 ? rawStep : 1;
    const rawVal = parseFiniteNum(rawValue);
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
      ...(info ? { info } : {}),
      mode: resolvedMode,
    };
  }

  if (type === 'input') {
    const placeholder = typeof obj.placeholder === 'string' ? obj.placeholder.trim() : undefined;
    const defaultValue =
      typeof rawValue === 'string'
        ? rawValue
        : typeof rawValue === 'number' && Number.isFinite(rawValue)
          ? String(rawValue)
          : '';
    return {
      type: 'input',
      id,
      label: label || id,
      ...(placeholder ? { placeholder } : {}),
      defaultValue,
      ...(info ? { info } : {}),
      mode: resolvedMode,
    };
  }

  if (type === 'metric') {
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

  if (type === 'action') {
    const payload = typeof obj.payload === 'string' && obj.payload.trim() ? obj.payload.trim() : undefined;
    const actionMode = itemMode ?? explicitBlockMode ?? 'sync';
    return {
      type: 'action',
      id,
      label: label || id,
      ...(payload ? { payload } : {}),
      ...(info ? { info } : {}),
      mode: actionMode,
    };
  }

  return null;
}

function normalizeFlowCandidates(
  rawObjects: readonly unknown[],
  blockOrdinal: number,
  defaultMode: OrbitUiMode,
  explicitBlockMode?: OrbitUiMode,
): OrbitUiFlowItem[] {
  const items: OrbitUiFlowItem[] = [];
  for (const raw of rawObjects) {
    if (items.length >= ORBIT_UI_MAX_CONTROLS_PER_BLOCK) break;
    const candidates = expandFlowCandidate(raw, defaultMode, explicitBlockMode);
    for (const candidate of candidates) {
      if (items.length >= ORBIT_UI_MAX_CONTROLS_PER_BLOCK) break;
      const norm = normalizeFlowObject(
        candidate.raw,
        items.length,
        blockOrdinal,
        candidate.defaultMode,
        candidate.explicitMode,
      );
      if (norm) items.push(norm);
    }
  }
  return items;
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
        return {
          items: normalizeFlowCandidates(whole, blockOrdinal, defaultMode, explicitBlockMode),
          hasPendingTail: false,
        };
      }
      if (whole && typeof whole === 'object') {
        return {
          items: normalizeFlowCandidates([whole], blockOrdinal, defaultMode, explicitBlockMode),
          hasPendingTail: false,
        };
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

  return {
    items: normalizeFlowCandidates(rawObjects, blockOrdinal, defaultMode, explicitBlockMode),
    hasPendingTail,
  };
}
