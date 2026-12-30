import type { AssistantPhase, EventRecord, InTurnInput } from '../generated/protocol.ts';
import { toolVerb } from './format.ts';
import { thoughtParagraphs } from './thoughtPreview.ts';

export type ToolStepKind = 'read' | 'edit' | 'execute' | 'search' | 'fetch' | 'collab' | 'other';

export interface ToolLocation {
  path: string;
  line?: number;
  endLine?: number;
}

export interface ToolDiffStats {
  added: number;
  removed: number;
}

export interface ToolStep {
  id: string;
  name: string;
  title: string;
  status: string;
  verb: string;
  seq: number;
  kind?: ToolStepKind;
  locations?: ToolLocation[];
  command?: string;
  exitCode?: number;
  diff?: string;
  diffStats?: ToolDiffStats;
  output?: string;
  args?: string;
}

const VALID_TOOL_KINDS = new Set<ToolStepKind>(['read', 'edit', 'execute', 'search', 'fetch', 'collab', 'other']);

const KIND_TO_VERB: Record<ToolStepKind, string> = {
  read: '读取',
  edit: '编辑',
  execute: '运行',
  search: '搜索',
  fetch: '获取',
  collab: '协作',
  other: '工具',
};

const VERB_TO_KIND: Record<string, ToolStepKind> = {
  读取: 'read',
  编辑: 'edit',
  运行: 'execute',
  搜索: 'search',
  获取: 'fetch',
  协作: 'collab',
  工具: 'other',
};

function parseToolKind(raw: unknown): ToolStepKind | undefined {
  if (typeof raw !== 'string') return undefined;
  const k = raw.trim().toLowerCase() as ToolStepKind;
  return VALID_TOOL_KINDS.has(k) ? k : undefined;
}

function parsePositiveInt(raw: unknown): number | undefined {
  if (typeof raw !== 'number' || !Number.isFinite(raw)) return undefined;
  const n = Math.trunc(raw);
  return n > 0 ? n : undefined;
}

function parseToolLocations(raw: unknown): ToolLocation[] | undefined {
  if (!Array.isArray(raw) || raw.length === 0) return undefined;
  const out: ToolLocation[] = [];
  for (const item of raw) {
    if (!item || typeof item !== 'object') continue;
    const obj = item as Record<string, unknown>;
    const path = typeof obj.path === 'string' ? obj.path.trim() : '';
    if (!path) continue;
    const line = parsePositiveInt(obj.line);
    const endLineRaw = parsePositiveInt(obj.endLine);
    const endLine = line && endLineRaw && endLineRaw >= line ? endLineRaw : undefined;
    out.push({
      path,
      ...(line !== undefined ? { line } : {}),
      ...(endLine !== undefined ? { endLine } : {}),
    });
    if (out.length >= 8) break;
  }
  return out.length > 0 ? out : undefined;
}

function parseToolDiffStats(raw: unknown): ToolDiffStats | undefined {
  if (!raw || typeof raw !== 'object') return undefined;
  const obj = raw as Record<string, unknown>;
  const added = typeof obj.added === 'number' && Number.isFinite(obj.added) ? Math.max(0, Math.trunc(obj.added)) : undefined;
  const removed = typeof obj.removed === 'number' && Number.isFinite(obj.removed) ? Math.max(0, Math.trunc(obj.removed)) : undefined;
  if (added === undefined && removed === undefined) return undefined;
  return { added: added ?? 0, removed: removed ?? 0 };
}

function mergeToolLocations(
  existing: readonly ToolLocation[] | undefined,
  incoming: ToolLocation[],
): ToolLocation[] {
  if (!existing || existing.length === 0) return incoming;
  const norm = (p: string) => p.trim().replace(/\/+$/, '');
  const merged = incoming.map((loc) => {
    const key = norm(loc.path);
    const prev = existing.find((e) => norm(e.path) === key);
    if (!prev) return loc;
    if (loc.line === undefined && prev.line !== undefined) {
      return {
        ...loc,
        line: prev.line,
        ...(prev.endLine !== undefined ? { endLine: prev.endLine } : {}),
      };
    }
    if (loc.line !== undefined && loc.line === prev.line && loc.endLine === undefined && prev.endLine !== undefined) {
      return { ...loc, endLine: prev.endLine };
    }
    return loc;
  });
  return merged.slice(0, 8);
}

function classifyToolKindByName(name: string): ToolStepKind | undefined {
  const lower = name.trim().toLowerCase();
  if (!lower) return undefined;
  if (/(orbit_spawn_child|orbit_send_child|orbit_list_children|orbit_read_child|orbit_cancel_child|invoke_subagent|manage_subagents|post_message|board_post|read_board|send_message|\bswarm\b)/.test(lower)) {
    return 'collab';
  }
  if (/^(?:call_mcp_tool|mcp__|mcp_|bus_|h8s_|h8c_|orbit_)/.test(lower)) {
    return 'other';
  }
  if (/(edit|write|patch|replace|create_file|apply_patch|delete_file|notebook_edit)/.test(lower)) return 'edit';
  if (/^(?:read|read_file|view_file|view_file_outline|view_code_item|open_file|cat|read_resource)$/.test(lower) || /read_file|view_file/.test(lower)) return 'read';
  if (/(grep|search_files|find_by_name|find_files|glob|list_dir|list_directory|ripgrep|\brg\b|\bsearch\b)/.test(lower)) return 'search';
  if (/(fetch|web_search|search_web|read_url|http|browse)/.test(lower)) return 'fetch';
  if (/(run_command|bash|shell|exec|terminal|command)/.test(lower)) return 'execute';
  return undefined;
}

/** Resolves the normalized kind of a ToolStep, supporting both new structured payloads and legacy events. */
export function inferToolStepKind(
  step: Pick<ToolStep, 'kind' | 'name' | 'title' | 'verb' | 'command' | 'diff'>,
): ToolStepKind {
  if (step.kind && VALID_TOOL_KINDS.has(step.kind)) return step.kind;
  if (step.diff) return 'edit';
  if (step.command) return 'execute';
  // Legacy codex-acp events persisted name="exec_command" alongside semantic titles like "Read file 'src/main.ts'".
  const titleTrim = (step.title || '').trim();
  if (/^read\s+file\b/i.test(titleTrim)) return 'read';
  if (/^(?:edit|write)\s+file\b/i.test(titleTrim)) return 'edit';
  const fromName = classifyToolKindByName(step.name || '');
  if (fromName) return fromName;
  if (step.verb && VERB_TO_KIND[step.verb]) return VERB_TO_KIND[step.verb];
  const fallbackVerb = toolVerb(step.name || '', step.title || '');
  return VERB_TO_KIND[fallbackVerb] ?? 'other';
}

const KNOWN_EXTENSIONLESS_FILES = new Set([
  'makefile', 'gnumakefile', 'dockerfile', 'justfile', 'gemfile', 'podfile', 'rakefile',
  'cmakelists.txt', 'license', 'readme', 'changelog',
]);

const LEADING_FILE_VERB_RE = /^(?:(?:read|reading|view|viewing|open|edit|editing|write|writing|create|update|patch)(?:\s+file)?|读取|查看|编辑|修改|写入)\s+/i;
const PAREN_LINES_RE = /\s*\((?:lines?\s*)?L?([1-9]\d*)(?:\s*[-–]\s*L?([1-9]\d*))?\)\s*$/i;
const HASH_LINES_RE = /^(.*?)#L([1-9]\d*)(?:C[1-9]\d*)?(?:-L?([1-9]\d*)(?:C[1-9]\d*)?)?$/i;
const COLON_LINES_RE = /^(.*?):L?([1-9]\d*)(?::([1-9]\d*)|-L?([1-9]\d*))?$/;
const BARE_FILENAME_EXT_RE = /^\.?[^\s/:?#<>\\"`|*]+\.[A-Za-z0-9_-]{1,16}$/;

function unwrapMatchedQuotes(raw: string): string {
  const s = raw.trim();
  if (
    s.length >= 2 &&
    ((s.startsWith('`') && s.endsWith('`')) ||
      (s.startsWith('"') && s.endsWith('"')) ||
      (s.startsWith("'") && s.endsWith("'")))
  ) {
    return s.slice(1, -1).trim();
  }
  return s;
}

function looksLikeFilePathCandidate(p: string): boolean {
  if (!p || /[\x00-\x1f\x7f<>\\"`|*?]/u.test(p)) return false;
  if (/^(?:https?|mailto|javascript|data|blob|file):/i.test(p)) return false;
  if (p === '/' || p === '.' || p === '..' || p === '~' || p === '~/') return false;
  if (p.endsWith('/')) return false;
  if (p.startsWith('/') || p.startsWith('~/') || p.startsWith('./') || p.startsWith('../')) {
    return p.length > 2;
  }
  if (p.includes('/')) {
    if (!/\s/.test(p)) return true;
    const base = p.slice(p.lastIndexOf('/') + 1);
    return BARE_FILENAME_EXT_RE.test(base);
  }
  return BARE_FILENAME_EXT_RE.test(p) || KNOWN_EXTENSIONLESS_FILES.has(p.toLowerCase());
}

/** Parses a clean fallback file path (+ optional line/endLine) from legacy read/edit tool titles. */
export function extractFallbackToolLocation(title: string): ToolLocation | undefined {
  let raw = (title ?? '').trim();
  if (!raw || raw.includes('\n')) return undefined;
  raw = raw.replace(LEADING_FILE_VERB_RE, '').trim();
  if (!raw) return undefined;

  let line: number | undefined;
  let endLine: number | undefined;

  const parenMatch = PAREN_LINES_RE.exec(raw);
  if (parenMatch) {
    line = Number.parseInt(parenMatch[1], 10);
    if (parenMatch[2]) endLine = Number.parseInt(parenMatch[2], 10);
    raw = raw.slice(0, parenMatch.index).trim();
  }
  raw = unwrapMatchedQuotes(raw);
  if (line === undefined) {
    const hashMatch = HASH_LINES_RE.exec(raw);
    if (hashMatch && hashMatch[1]) {
      raw = unwrapMatchedQuotes(hashMatch[1]);
      line = Number.parseInt(hashMatch[2], 10);
      if (hashMatch[3]) endLine = Number.parseInt(hashMatch[3], 10);
    }
  }
  if (line === undefined) {
    const colonMatch = COLON_LINES_RE.exec(raw);
    if (colonMatch && colonMatch[1]) {
      raw = unwrapMatchedQuotes(colonMatch[1]);
      line = Number.parseInt(colonMatch[2], 10);
      if (colonMatch[4]) endLine = Number.parseInt(colonMatch[4], 10);
    }
  }
  raw = unwrapMatchedQuotes(raw);

  if (!looksLikeFilePathCandidate(raw)) return undefined;
  const safeLine = line && Number.isSafeInteger(line) && line > 0 ? line : undefined;
  const safeEnd = endLine && Number.isSafeInteger(endLine) && safeLine && endLine >= safeLine ? endLine : undefined;
  return {
    path: raw,
    ...(safeLine !== undefined ? { line: safeLine } : {}),
    ...(safeEnd !== undefined ? { endLine: safeEnd } : {}),
  };
}

/** Returns explicit locations or a parsed fallback file location for read/edit steps. */
export function resolveToolStepLocations(
  step: Pick<ToolStep, 'kind' | 'name' | 'title' | 'verb' | 'locations' | 'command' | 'diff'>,
): ToolLocation[] {
  if (step.locations && step.locations.length > 0) return step.locations;
  const kind = inferToolStepKind(step);
  if (kind === 'read' || kind === 'edit') {
    const fallback = extractFallbackToolLocation(step.title);
    if (fallback) return [fallback];
  }
  return [];
}

export type WorkItem =
  | { kind: 'thought'; key: string; text: string }
  | { kind: 'progress'; key: string; text: string; eventIds?: string[] }
  | { kind: 'tool'; key: string; step: ToolStep };

export interface BusReplyEditMark {
  seq: number;
  phase?: AssistantPhase;
  crossAttempt?: boolean;
}

export type Segment =
  | { kind: 'work'; key: string; items: WorkItem[]; startedAt: number; endedAt: number }
  | { kind: 'input'; key: string; input: InTurnInput }
  | { kind: 'msg'; key: string; seq?: number; maxSeq?: number; text: string; spoken?: string; targetId?: string; eventIds?: string[];
      messageId?: string; phase?: AssistantPhase; createdAt?: number; unsolicited?: boolean; late?: boolean;
      boundaryAfterSeq?: number }
  | { kind: 'busReply'; key: string; eventId: string; seq: number; text: string; detail?: string; spoken?: string; createdAt: number; editedAt?: number; edits?: BusReplyEditMark[]; initialPhase?: AssistantPhase | null; interrupted?: boolean; replyTo?: string; phase?: AssistantPhase; late?: boolean }
  | { kind: 'compact'; key: string; status: string; summary: string; usedBefore?: number; usedAfter?: number }
  | { kind: 'board'; key: string; author: string; mention: string; body: string; seq: number }
  | { kind: 'note'; key: string; text: string };

const str = (v: unknown) => (typeof v === 'string' ? v : '');
const num = (v: unknown) => (typeof v === 'number' && Number.isFinite(v) ? v : undefined);

const HEADING_LINE_RE = /^\s*#{1,6}\s+\S/;
const TABLE_SEP_LINE_RE = /^\s*\|?(?:\s*:?-{2,}:?\s*\|)+\s*(?::?-{2,}:?\s*)?$/;
const TABLE_ROW_LINE_RE = /^\s*\|.+\|\s*$/;
const FENCE_LINE_RE = /^\s*(?:`{3,}|~{3,})/;
const HR_LINE_RE = /^[ \t]*(?:(?:\*[ \t]*){3,}|(?:-[ \t]*){3,}|(?:_[ \t]*){3,})$/;
const LIST_ITEM_LINE_RE = /^\s*(?:[-*+]|\d+[.)])\s+\S/;
const INLINE_UI_RE = /\{\{ui:/;
const MAX_SAY_CODE_POINTS = 280;
const MIN_DETAIL_NON_EMPTY_LINES = 5;
const MIN_DETAIL_LIST_ITEMS = 4;

/**
 * Deterministic promotion gate forcing long prose or block-level structured Markdown / GenUI
 * out of narrow `.say-msg` bubbles onto full-width `TurnDetailBlock` surfaces.
 */
export function shouldForceDetailSurface(text: string): boolean {
  const trimmed = text.trim();
  if (!trimmed) return false;
  if (INLINE_UI_RE.test(trimmed)) return true;
  if (
    trimmed.length > MAX_SAY_CODE_POINTS * 2 ||
    (trimmed.length > MAX_SAY_CODE_POINTS && Array.from(trimmed).length > MAX_SAY_CODE_POINTS)
  ) {
    return true;
  }

  const lines = trimmed.split(/\r?\n/);
  let nonEmptyLines = 0;
  let listItems = 0;
  let prevWasTableRow = false;

  for (const line of lines) {
    if (line.trim().length > 0) {
      nonEmptyLines += 1;
      if (nonEmptyLines >= MIN_DETAIL_NON_EMPTY_LINES) return true;
    }
    if (
      HEADING_LINE_RE.test(line) ||
      TABLE_SEP_LINE_RE.test(line) ||
      FENCE_LINE_RE.test(line) ||
      HR_LINE_RE.test(line)
    ) {
      return true;
    }
    const isTableRow = TABLE_ROW_LINE_RE.test(line);
    if (isTableRow && prevWasTableRow) return true;
    prevWasTableRow = isTableRow;

    if (LIST_ITEM_LINE_RE.test(line)) {
      listItems += 1;
      if (listItems >= MIN_DETAIL_LIST_ITEMS) return true;
    }
  }
  return false;
}

/** Consecutive completed reads become one directory row, retaining stable first-step identity. */
export function groupReadSteps(items: WorkItem[]): (WorkItem | { kind: 'read_group'; key: string; steps: ToolStep[] })[] {
  const rows: (WorkItem | { kind: 'read_group'; key: string; steps: ToolStep[] })[] = [];
  const isCompletedRead = (item: WorkItem): item is Extract<WorkItem, { kind: 'tool' }> =>
    item.kind === 'tool' && inferToolStepKind(item.step) === 'read' && item.step.status === 'completed';
  for (let i = 0; i < items.length;) {
    const item = items[i];
    if (!isCompletedRead(item)) {
      rows.push(item); i++; continue;
    }
    const steps: ToolStep[] = [];
    while (i < items.length) {
      const next = items[i];
      if (!isCompletedRead(next)) break;
      steps.push(next.step); i++;
    }
    if (steps.length > 1) rows.push({ kind: 'read_group', key: `reads-${steps[0].id}`, steps });
    else rows.push(item);
  }
  return rows;
}

function isAttemptTimelineBoundaryEvent(event: EventRecord): boolean {
  if (event.payload?.late_arrival === true) return false;
  if (event.kind === 'acp.compact_done' || event.kind === 'attempt.input_injected') return true;
  if (event.kind === 'queue.updated') {
    const consumed = event.payload?.consumedInTurn;
    return consumed === true || consumed === 1;
  }
  return false;
}

/**
 * Merges attempt-scoped timeline boundary markers (`acp.compact_done`, `attempt.input_injected`,
 * and in-turn `queue.updated`) with raw ACP frames in O(N) time, with a zero-allocation
 * fast-path when no matching timeline events exist.
 */
export function mergeTurnSegmentEvents(
  rawEvents: readonly EventRecord[] | undefined,
  timelineEvents: readonly EventRecord[],
  attemptId: string,
): EventRecord[] {
  const base = rawEvents ?? [];
  let extra: EventRecord[] | null = null;
  for (const event of timelineEvents) {
    if (event.attemptId !== attemptId || !isAttemptTimelineBoundaryEvent(event)) continue;
    if (extra === null) extra = [event];
    else extra.push(event);
  }
  if (extra === null) {
    return base as EventRecord[];
  }
  if (base.length === 0) {
    return extra;
  }
  const seen = new Set<number>();
  const merged: EventRecord[] = [];
  for (const event of base) {
    if (seen.has(event.seq)) continue;
    seen.add(event.seq);
    merged.push(event);
  }
  for (const event of extra) {
    if (seen.has(event.seq)) continue;
    seen.add(event.seq);
    merged.push(event);
  }
  return merged;
}

/** Merge tool updates into their original position while preserving ACP event order and separating mid-turn bus_say replies. */
export function buildSegments(events: EventRecord[], inputs: readonly InTurnInput[] = []): Segment[] {
  const segs: Segment[] = [];
  const stepById = new Map<string, ToolStep>();
  const explicitLocationsIds = new Set<string>();
  const seenBusReplyIds = new Set<string>();
  const humanInputSeqs = new Set<number>();
  const humanInputIds = new Set<string>();
  for (const inp of inputs) {
    humanInputSeqs.add(inp.seq);
    if (inp.inputId) humanInputIds.add(inp.inputId);
  }
  let msgBreak = false;
  let epochStartSeq = -Infinity;
  const sorted = [...events, ...inputs].sort((a, b) => a.seq - b.seq);
  const markWorkBoundary = (boundarySeq: number) => {
    msgBreak = true;
    for (let i = segs.length - 1; i >= 0; i--) {
      const prev = segs[i];
      if (prev.kind === 'input' || prev.kind === 'work' || prev.kind === 'compact' || prev.kind === 'busReply') break;
      if (prev.kind === 'msg' && !prev.late && prev.boundaryAfterSeq === undefined) {
        prev.boundaryAfterSeq = boundarySeq;
      }
    }
  };
  const work = (ev: EventRecord) => {
    msgBreak = false;
    const last = segs[segs.length - 1];
    if (last?.kind === 'work') { last.endedAt = ev.createdAt; return last; }
    const next: Extract<Segment, { kind: 'work' }> = { kind: 'work', key: `w${ev.seq}`, items: [], startedAt: ev.createdAt, endedAt: ev.createdAt };
    segs.push(next);
    return next;
  };
  for (const ev of sorted) {
    if ('inputId' in ev) {
      epochStartSeq = ev.seq;
      msgBreak = false;
      segs.push({ kind: 'input', key: 'input-' + ev.inputId, input: ev });
      continue;
    }
    const p = ev.payload ?? {};
    const last = segs[segs.length - 1];
    switch (ev.kind as string) {
      case 'acp.thought_batch': {
        const t = str(p.text);
        if (!t) {
          if (p.late_arrival !== true) markWorkBoundary(ev.seq);
          break;
        }
        const group = work(ev);
        const tail = group.items[group.items.length - 1];
        if (tail?.kind === 'thought') tail.text += t;
        else group.items.push({ kind: 'thought', key: `th${ev.seq}`, text: t });
        break;
      }
      case 'acp.message_batch': {
        const t = str(p.text);
        const phase = p.phase === 'final_answer' || p.phase === 'commentary' ? p.phase : undefined;
        const late = p.late_arrival === true;
        if (str(p.source) === 'bus_say') {
          const trimmed = t.trim();
          const trimmedDetail = str(p.detail).trim() || undefined;
          if (!trimmed && !trimmedDetail) break;
          const evId = (ev.eventId ?? '').trim();
          if (evId) {
            if (seenBusReplyIds.has(evId)) break;
            seenBusReplyIds.add(evId);
          }
          const replyTo = str(p.replyTo).trim() || undefined;
          const spoken = str(p.spoken).trim() || undefined;
          const interrupted = p.interrupted === true;
          const editOf = str(p.editOf).trim();
          if (editOf) {
            const existing = segs.find(
              (s): s is Extract<Segment, { kind: 'busReply' }> => s.kind === 'busReply' && s.eventId === editOf,
            );
            if (existing) {
              existing.text = trimmed;
              if (!interrupted && Object.prototype.hasOwnProperty.call(p, 'detail')) {
                existing.detail = trimmedDetail;
              }
              existing.editedAt = ev.createdAt;
              existing.interrupted = interrupted;
              if (spoken) existing.spoken = spoken;
              if (replyTo) existing.replyTo = replyTo;
              const crossAttempt = Boolean(str(p.editedByAttemptId).trim());
              if (phase && !late && (!crossAttempt || phase === 'final_answer')) {
                if (existing.initialPhase === undefined) existing.initialPhase = existing.phase ?? null;
                existing.phase = phase;
              }
              if (!late && !interrupted && (!crossAttempt || phase === 'final_answer')) {
                (existing.edits ??= []).push({
                  seq: ev.seq,
                  ...(phase ? { phase } : {}),
                  ...(crossAttempt ? { crossAttempt: true } : {}),
                });
                if (!crossAttempt && existing.seq >= epochStartSeq) msgBreak = true;
              }
            } else {
              msgBreak = false;
              segs.push({
                kind: 'busReply',
                key: `br-${editOf}`,
                eventId: editOf,
                seq: ev.seq,
                text: trimmed,
                ...(trimmedDetail ? { detail: trimmedDetail } : {}),
                ...(spoken ? { spoken } : {}),
                createdAt: ev.createdAt,
                editedAt: ev.createdAt,
                ...(interrupted ? { interrupted: true } : {}),
                replyTo,
                phase,
                late,
              });
            }
            break;
          }
          msgBreak = false;
          segs.push({
            kind: 'busReply',
            key: evId ? `br-${evId}` : `br${ev.seq}`,
            eventId: evId || `br-${ev.seq}`,
            seq: ev.seq,
            text: trimmed,
            ...(trimmedDetail ? { detail: trimmedDetail } : {}),
            ...(spoken ? { spoken } : {}),
            createdAt: ev.createdAt,
            ...(interrupted ? { interrupted: true } : {}),
            replyTo, phase, late,
          });
          break;
        }
        const chunkId = (ev.eventId ?? '').trim();
        const messageId = str(p.messageId) || undefined;
        const spoken = str(p.spoken).trim() || undefined;
        const unsolicited = p.unsolicited === true;
        if (unsolicited && !t.trim()) {
          msgBreak = true;
          break;
        }
        if (!msgBreak && last?.kind === 'msg' && last.unsolicited === unsolicited && last.late === late &&
            (!messageId || last.messageId === messageId) && (!phase || last.phase === phase)) {
          last.text += t;
          if (ev.seq > (last.maxSeq ?? last.seq ?? 0)) last.maxSeq = ev.seq;
          if (spoken && !last.spoken) last.spoken = spoken;
          if (!last.targetId && chunkId) last.targetId = chunkId;
          if (chunkId) {
            if (!last.eventIds) last.eventIds = [chunkId];
            else if (!last.eventIds.includes(chunkId)) last.eventIds.push(chunkId);
          }
        } else if (t.trim()) {
          msgBreak = false;
          segs.push({
            kind: 'msg',
            key: `m${ev.seq}`,
            seq: ev.seq,
            maxSeq: ev.seq,
            text: t, ...(spoken ? { spoken } : {}), messageId, phase, unsolicited, late, createdAt: ev.createdAt,
            targetId: chunkId || undefined,
            eventIds: chunkId ? [chunkId] : undefined,
          });
        }
        break;
      }
      case 'acp.tool_call':
      case 'acp.tool_call_update': {
        const id = str(p.toolCallId) || `anon${ev.seq}`;
        const parsedKind = parseToolKind(p.kind);
        const parsedLocs = parseToolLocations(p.locations);
        const parsedCmd = str(p.command);
        const parsedExit = num(p.exitCode);
        const parsedDiff = str(p.diff);
        const parsedDiffStats = parseToolDiffStats(p.diffStats);
        const parsedOut = str(p.output);
        const parsedArgs = str(p.args);

        const applyDetails = (step: ToolStep) => {
          if (parsedKind) step.kind = parsedKind;
          if (parsedLocs) {
            step.locations = mergeToolLocations(step.locations, parsedLocs);
            explicitLocationsIds.add(id);
          }
          if (parsedCmd) step.command = parsedCmd;
          if (parsedExit !== undefined) step.exitCode = Math.trunc(parsedExit);
          if (parsedDiff) step.diff = parsedDiff;
          if (parsedDiffStats) step.diffStats = parsedDiffStats;
          if (parsedOut) step.output = parsedOut;
          if (parsedArgs) step.args = parsedArgs;
          const resolvedKind = inferToolStepKind(step);
          step.verb = KIND_TO_VERB[resolvedKind];
          if (!explicitLocationsIds.has(id)) {
            if (resolvedKind === 'read' || resolvedKind === 'edit') {
              const fb = extractFallbackToolLocation(step.title);
              step.locations = fb ? [fb] : undefined;
            } else {
              step.locations = undefined;
            }
          }
        };

        const existing = stepById.get(id);
        if (existing) {
          if (last?.kind === 'work') last.endedAt = ev.createdAt;
          if (str(p.name)) existing.name = str(p.name);
          if (str(p.title)) existing.title = str(p.title);
          if (str(p.status)) existing.status = str(p.status);
          applyDetails(existing);
          if (ev.kind === 'acp.tool_call' && p.late_arrival !== true) markWorkBoundary(ev.seq);
          break;
        }
        const initName = str(p.name);
        const initTitle = str(p.title) || initName || '工具调用';
        const step: ToolStep = {
          id,
          name: initName,
          title: initTitle,
          status: str(p.status) || 'pending',
          verb: toolVerb(initName, initTitle),
          seq: ev.seq,
        };
        applyDetails(step);
        stepById.set(id, step);
        work(ev).items.push({ kind: 'tool', key: `tc${ev.seq}`, step });
        break;
      }
      case 'attempt.input_injected': {
        if (p.late_arrival === true) break;
        const inputId = str(p.inputId);
        if (humanInputSeqs.has(ev.seq) || (inputId && humanInputIds.has(inputId))) break;
        markWorkBoundary(ev.seq);
        break;
      }
      case 'queue.updated': {
        if (p.late_arrival === true) break;
        if (p.consumedInTurn !== true && p.consumedInTurn !== 1) break;
        const inputId = str(p.inputId);
        if (humanInputSeqs.has(ev.seq) || (inputId && humanInputIds.has(inputId))) break;
        markWorkBoundary(ev.seq);
        break;
      }
      case 'acp.compact_done':
        segs.push({ kind: 'compact', key: `c${ev.seq}`, status: str(p.status), summary: str(p.summary), usedBefore: num(p.usedBefore), usedAfter: num(p.usedAfter) });
        break;
      case 'board.message_posted':
        segs.push({ kind: 'board', key: `b${ev.seq}`, author: str(p.authorName) || ev.actorId, mention: str(p.targetMention), body: str(p.body), seq: num(p.seq) ?? ev.seq });
        break;
      case 'board.member_updated': {
        const step = str(p.currentStep); const st = str(p.state);
        segs.push({ kind: 'note', key: `n${ev.seq}`, text: `${st || '状态更新'}${step ? ` · ${step}` : ''}` });
        break;
      }
    }
  }
  // Split complete thought text only after neighboring streaming chunks have been joined.
  for (const seg of segs) if (seg.kind === 'work') {
    const split: WorkItem[] = [];
    for (const item of seg.items) {
      if (item.kind === 'thought') thoughtParagraphs(item.text).forEach((text, i) => split.push({ kind: 'thought', key: `${item.key}-${i}`, text }));
      else split.push(item);
    }
    seg.items = split;
  }
  return segs;
}

export function lastLiveStep(segs: Segment[]): ToolStep | null {
  for (let i = segs.length - 1; i >= 0; i--) {
    const s = segs[i];
    if (s.kind === 'work') {
      const steps = s.items.filter((item): item is Extract<WorkItem, { kind: 'tool' }> => item.kind === 'tool').map((item) => item.step);
      return [...steps].reverse().find((step) => step.status === 'in_progress' || step.status === 'pending') ?? steps[steps.length - 1] ?? null;
    }
  }
  return null;
}

type Reply = Extract<Segment, { kind: 'msg' | 'busReply' }>;

export interface ProjectTurnMessagesOptions {
  isPA?: boolean;
  isNonHumanWakeup?: boolean;
  isSubscribedWakeup?: boolean;
}

export function isSilentTurnCloseText(text: string): boolean {
  const t = text.trim().toLowerCase();
  return t === 'done' || t === 'done.';
}

function segmentSeq(s: Segment, fallbackIndex: number): number {
  if (s.kind === 'input') return s.input.seq;
  if (s.kind === 'busReply') return s.seq;
  if (s.kind === 'msg') {
    if (s.seq !== undefined) return s.seq;
    const m = /^m(\d+)$/.exec(s.key);
    return m ? Number(m[1]) : fallbackIndex;
  }
  if (s.kind === 'work') {
    let maxSeq = -Infinity;
    const wm = /^w(\d+)$/.exec(s.key);
    if (wm) maxSeq = Number(wm[1]);
    for (const item of s.items) {
      if (item.kind === 'tool' && Number.isFinite(item.step.seq)) {
        if (item.step.seq > maxSeq) maxSeq = item.step.seq;
      } else if (item.kind === 'thought') {
        const tm = /^th(\d+)/.exec(item.key);
        if (tm) {
          const n = Number(tm[1]);
          if (n > maxSeq) maxSeq = n;
        }
      }
    }
    return Number.isFinite(maxSeq) ? maxSeq : fallbackIndex;
  }
  if (s.kind === 'compact') {
    const cm = /^c(\d+)$/.exec(s.key);
    return cm ? Number(cm[1]) : fallbackIndex;
  }
  return fallbackIndex;
}

/** The Hub records the result anchor at completion. Older history and in-flight
 * replies use the same order as the Store. Don't promote a partially loaded
 * prefix if the known answer has not been hydrated yet. */
export function selectTurnReply(segs: readonly Segment[], live: boolean, replyEventId?: string): Reply | undefined {
  let finalSay: Reply | undefined;
  let finalText: Reply | undefined;
  let prose: Reply | undefined;
  let say: Reply | undefined;
  let fallback: Reply | undefined;
  let matchedSilentAnchor = false;
  let epochStartSeq = -Infinity;

  const hasEdits = segs.some((s) => s.kind === 'busReply' && !s.late && Boolean(s.edits?.length));

  const visitSegment = (s: Segment): Reply | undefined => {
    if (s.kind === 'input') {
      const prev = finalSay ?? finalText ?? prose ?? say;
      if (prev) fallback = prev;
      epochStartSeq = s.input.seq;
      finalSay = undefined;
      finalText = undefined;
      prose = undefined;
      say = undefined;
      return undefined;
    }
    if (s.kind === 'work' || s.kind === 'compact') {
      if (say) {
        prose = undefined;
        finalText = undefined;
      }
      return undefined;
    }
    if (s.kind === 'busReply' && !s.late) {
      if (s.eventId === replyEventId && replyEventId) return s;
      prose = undefined;
      finalText = undefined;
      const createdPhase = hasEdits && s.initialPhase !== undefined ? (s.initialPhase ?? undefined) : s.phase;
      if (createdPhase === 'final_answer') finalSay = s;
      say = s;
      return undefined;
    }
    if (s.kind === 'msg' && !s.late && !s.unsolicited && s.phase !== 'commentary') {
      const isSilentClose = isSilentTurnCloseText(s.text);
      if (replyEventId && (s.targetId === replyEventId || s.eventIds?.includes(replyEventId))) {
        if (isSilentClose) {
          matchedSilentAnchor = true;
          return undefined;
        }
        return s;
      }
      if (isSilentClose) return undefined;
      if (s.phase === 'final_answer') finalText = s;
      else prose = s;
      if (s.boundaryAfterSeq !== undefined && say) {
        prose = undefined;
        finalText = undefined;
      }
    }
    return undefined;
  };

  if (!hasEdits) {
    for (const s of segs) {
      const matched = visitSegment(s);
      if (matched) return matched;
    }
  } else {
    type TimelineStep =
      | { seq: number; order: number; seg: Segment; editTarget?: undefined; editPhase?: undefined; crossAttempt?: undefined }
      | { seq: number; order: number; seg?: undefined; editTarget: Extract<Segment, { kind: 'busReply' }>; editPhase?: AssistantPhase; crossAttempt?: boolean };
    const steps: TimelineStep[] = [];
    let order = 0;
    for (let i = 0; i < segs.length; i++) {
      const s = segs[i];
      if (s.kind === 'input' || s.kind === 'busReply' || s.kind === 'msg' || s.kind === 'work' || s.kind === 'compact') {
        steps.push({ seq: segmentSeq(s, i), order: order++, seg: s });
      }
      if (s.kind === 'busReply' && !s.late && s.edits?.length) {
        for (const ed of s.edits) {
          steps.push({ seq: ed.seq, order: order++, editTarget: s, editPhase: ed.phase, crossAttempt: ed.crossAttempt });
        }
      }
    }
    steps.sort((a, b) => a.seq - b.seq || a.order - b.order);
    for (const step of steps) {
      if (step.editTarget) {
        const target = step.editTarget;
        if (fallback?.kind === 'busReply' && fallback.eventId === target.eventId) {
          fallback = target;
        }
        if (target.seq < epochStartSeq) {
          continue;
        }
        if (finalSay?.kind === 'busReply' && finalSay.eventId === target.eventId) {
          finalSay = target;
        } else if (!step.crossAttempt && step.editPhase === 'final_answer') {
          finalSay = target;
        }
        if (say?.kind === 'busReply' && say.eventId === target.eventId) {
          say = target;
        } else if (!say && !step.crossAttempt) {
          say = target;
        }
        if (!step.crossAttempt) {
          prose = undefined;
          finalText = undefined;
        }
        continue;
      }
      const matched = visitSegment(step.seg);
      if (matched) return matched;
    }
  }
  if (replyEventId && !matchedSilentAnchor) return undefined;
  return finalSay ?? finalText ?? (live ? undefined : prose ?? say ?? fallback);
}

/** Keep human inputs, intentional Say bubbles, prior-epoch formal replies, and the live/final answer
 * in the transcript. Retain all other prose inside chronological process disclosures. */
export function projectTurnMessages(
  segs: readonly Segment[],
  reply: Reply | undefined,
  live: boolean,
  options: boolean | ProjectTurnMessagesOptions = false,
): Segment[] {
  const isPA = typeof options === 'boolean' ? options : Boolean(options.isPA);
  const isNonHumanWakeup = typeof options === 'boolean' ? false : Boolean(options.isNonHumanWakeup);
  const isSubscribedWakeup = typeof options === 'boolean' ? false : Boolean(options.isSubscribedWakeup);
  const hasSay = segs.some((s) => s.kind === 'busReply' && !s.late);
  const hasHumanInput = segs.some((s) => s.kind === 'input');
  const silentBackgroundWakeup = (isPA || isSubscribedWakeup) && isNonHumanWakeup && !hasSay && !hasHumanInput;

  const foldMsg = (s: Extract<Segment, { kind: 'msg' }>): Extract<Segment, { kind: 'work' }> => {
    const time = s.createdAt ?? 0;
    return {
      kind: 'work', key: s.key, startedAt: time, endedAt: time,
      items: [{ kind: 'progress', key: s.key, text: s.text, eventIds: s.eventIds }],
    };
  };

  const isEligibleMsg = (s: Segment): s is Extract<Segment, { kind: 'msg' }> =>
    s.kind === 'msg' &&
    !s.late &&
    !s.unsolicited &&
    s.phase !== 'commentary' &&
    !isSilentTurnCloseText(s.text);

  const isClearedLiveMsg = (
    s: Extract<Segment, { kind: 'msg' }>,
    idx: number,
    epochStartIdx: number,
    epochEndIdx: number,
    epochEndSeq: number,
  ): boolean => {
    if (s.boundaryAfterSeq !== undefined) return true;
    const msgSeq = segmentSeq(s, idx);
    for (let i = epochStartIdx; i <= epochEndIdx; i++) {
      const seg = segs[i];
      if (
        seg.kind === 'busReply' &&
        !seg.late &&
        seg.edits?.some((ed) => !ed.crossAttempt && ed.seq > msgSeq && ed.seq < epochEndSeq)
      ) {
        return true;
      }
    }
    return false;
  };

  const inputIndices: number[] = [];
  for (let i = 0; i < segs.length; i++) {
    if (segs[i].kind === 'input') inputIndices.push(i);
  }
  const lastEpochStart = inputIndices.length === 0 ? 0 : inputIndices[inputIndices.length - 1] + 1;

  // Retain each prior epoch's formal reply (`finalSay > finalText > prose`), clearing earlier
  // transition prose on any subsequent work, compact, or in-epoch busReply / non-crossAttempt edit.
  const keptPriorMsgs = new Set<Extract<Segment, { kind: 'msg' }>>();
  if (!silentBackgroundWakeup && inputIndices.length > 0) {
    for (let e = 0; e < inputIndices.length; e++) {
      const startIdx = e === 0 ? 0 : inputIndices[e - 1] + 1;
      const nextInputIdx = inputIndices[e];
      const endIdx = nextInputIdx - 1;
      if (startIdx > endIdx) continue;
      const nextInputSeg = segs[nextInputIdx];
      const epochEndSeq =
        nextInputSeg.kind === 'input' && Number.isFinite(nextInputSeg.input.seq)
          ? nextInputSeg.input.seq
          : Infinity;

      let hasInEpochSay = false;
      let hasFinalSay = false;
      let finalText: Extract<Segment, { kind: 'msg' }> | undefined;
      let prose: Extract<Segment, { kind: 'msg' }> | undefined;

      let hasInEpochEdits = false;
      for (let i = startIdx; i <= endIdx; i++) {
        const seg = segs[i];
        if (
          seg.kind === 'busReply' &&
          !seg.late &&
          seg.edits?.some((ed) => !ed.crossAttempt && ed.seq < epochEndSeq)
        ) {
          hasInEpochEdits = true;
          break;
        }
      }

      const clearCandidates = () => {
        finalText = undefined;
        prose = undefined;
      };

      const visitPriorSeg = (seg: Segment) => {
        if (seg.kind === 'work') {
          clearCandidates();
          return;
        }
        if (seg.kind === 'compact') {
          if (hasInEpochSay) clearCandidates();
          else prose = undefined;
          return;
        }
        if (seg.kind === 'busReply' && !seg.late) {
          hasInEpochSay = true;
          clearCandidates();
          const createdPhase = seg.initialPhase !== undefined ? (seg.initialPhase ?? undefined) : seg.phase;
          if (createdPhase === 'final_answer') hasFinalSay = true;
          return;
        }
        if (seg.kind === 'msg' && !seg.late) {
          if (seg.boundaryAfterSeq !== undefined) {
            clearCandidates();
            return;
          }
          if (isEligibleMsg(seg)) {
            if (seg.phase === 'final_answer') finalText = seg;
            else prose = seg;
          }
        }
      };

      if (!hasInEpochEdits) {
        for (let i = startIdx; i <= endIdx; i++) {
          visitPriorSeg(segs[i]);
        }
      } else {
        type EpochStep =
          | { seq: number; order: number; seg: Segment; editPhase?: undefined }
          | { seq: number; order: number; seg?: undefined; editPhase?: AssistantPhase };
        const steps: EpochStep[] = [];
        let order = 0;
        for (let i = startIdx; i <= endIdx; i++) {
          const seg = segs[i];
          if (seg.kind === 'work' || seg.kind === 'compact' || seg.kind === 'busReply' || seg.kind === 'msg') {
            steps.push({ seq: segmentSeq(seg, i), order: order++, seg });
          }
          if (seg.kind === 'busReply' && !seg.late && seg.edits?.length) {
            for (const ed of seg.edits) {
              if (!ed.crossAttempt && ed.seq < epochEndSeq) {
                steps.push({ seq: ed.seq, order: order++, editPhase: ed.phase });
              }
            }
          }
        }
        steps.sort((a, b) => a.seq - b.seq || a.order - b.order);
        for (const step of steps) {
          if (step.seg === undefined) {
            hasInEpochSay = true;
            if (step.editPhase === 'final_answer') hasFinalSay = true;
            clearCandidates();
            continue;
          }
          visitPriorSeg(step.seg);
        }
      }

      if (!hasFinalSay) {
        const winner = finalText ?? prose;
        if (winner) keptPriorMsgs.add(winner);
      }
    }
  }

  const isTailLiveMsg = (idx: number): boolean => {
    for (let j = idx + 1; j < segs.length; j++) {
      const after = segs[j];
      if (
        after.kind === 'work' ||
        after.kind === 'compact' ||
        (after.kind === 'busReply' && !after.late) ||
        (after.kind === 'msg' && !after.late && after.boundaryAfterSeq !== undefined) ||
        isEligibleMsg(after)
      ) {
        return false;
      }
    }
    return true;
  };

  return segs.map((s, idx) => {
    if (s.kind !== 'msg' || s.late) return s;
    if (silentBackgroundWakeup || isSilentTurnCloseText(s.text)) return foldMsg(s);
    if (s === reply || keptPriorMsgs.has(s)) return s;
    if (
      live &&
      !reply &&
      idx >= lastEpochStart &&
      isEligibleMsg(s) &&
      isTailLiveMsg(idx) &&
      !isClearedLiveMsg(s, idx, lastEpochStart, segs.length - 1, Infinity)
    ) {
      return s;
    }
    return foldMsg(s);
  });
}
