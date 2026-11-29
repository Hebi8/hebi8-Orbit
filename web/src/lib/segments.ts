import type { EventRecord } from '../generated/protocol';
import { toolVerb } from './format.ts';
import { thoughtParagraphs } from './thoughtPreview.ts';

export interface ToolStep {
  id: string;
  name: string;
  title: string;
  status: string;
  verb: string;
  seq: number;
}

export type WorkItem =
  | { kind: 'thought'; key: string; text: string }
  | { kind: 'tool'; key: string; step: ToolStep };

export type Segment =
  | { kind: 'work'; key: string; items: WorkItem[]; startedAt: number; endedAt: number }
  | { kind: 'msg'; key: string; text: string }
  | { kind: 'compact'; key: string; status: string; summary: string; usedBefore?: number; usedAfter?: number }
  | { kind: 'rollover'; key: string; generation?: number; usedBefore?: number; usedAfter?: number }
  | { kind: 'board'; key: string; author: string; mention: string; body: string; seq: number }
  | { kind: 'note'; key: string; text: string };

const str = (v: unknown) => (typeof v === 'string' ? v : '');
const num = (v: unknown) => (typeof v === 'number' && Number.isFinite(v) ? v : undefined);

/** Consecutive completed reads become one directory row, retaining stable first-step identity. */
export function groupReadSteps(items: WorkItem[]): (WorkItem | { kind: 'read_group'; key: string; steps: ToolStep[] })[] {
  const rows: (WorkItem | { kind: 'read_group'; key: string; steps: ToolStep[] })[] = [];
  for (let i = 0; i < items.length;) {
    const item = items[i];
    if (item.kind !== 'tool' || item.step.verb !== '读取' || item.step.status !== 'completed') {
      rows.push(item); i++; continue;
    }
    const steps: ToolStep[] = [];
    while (i < items.length) {
      const next = items[i];
      if (next.kind !== 'tool' || next.step.verb !== '读取' || next.step.status !== 'completed') break;
      steps.push(next.step); i++;
    }
    if (steps.length > 1) rows.push({ kind: 'read_group', key: `reads-${steps[0].id}`, steps });
    else rows.push(item);
  }
  return rows;
}

const ATTEMPT_TIMELINE_SEGMENT_KINDS = new Set<string>([
  'acp.compact_done',
  'session.rollover',
  'session_context_rollover',
]);

/**
 * Merges attempt-scoped timeline compact/rollover markers with raw ACP frames in O(N) time,
 * with a zero-allocation fast-path when no matching timeline events exist for the attempt.
 */
export function mergeTurnSegmentEvents(
  rawEvents: readonly EventRecord[] | undefined,
  timelineEvents: readonly EventRecord[],
  attemptId: string,
): EventRecord[] {
  const base = rawEvents ?? [];
  let extra: EventRecord[] | null = null;
  for (const event of timelineEvents) {
    if (event.attemptId === attemptId && ATTEMPT_TIMELINE_SEGMENT_KINDS.has(event.kind)) {
      if (extra === null) extra = [event];
      else extra.push(event);
    }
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

/** Merge tool updates into their original position while preserving ACP event order. */
export function buildSegments(events: EventRecord[]): Segment[] {
  const segs: Segment[] = [];
  const stepById = new Map<string, ToolStep>();
  const sorted = [...events].sort((a, b) => a.seq - b.seq);
  const work = (ev: EventRecord) => {
    const last = segs[segs.length - 1];
    if (last?.kind === 'work') { last.endedAt = ev.createdAt; return last; }
    const next: Extract<Segment, { kind: 'work' }> = { kind: 'work', key: `w${ev.seq}`, items: [], startedAt: ev.createdAt, endedAt: ev.createdAt };
    segs.push(next);
    return next;
  };
  for (const ev of sorted) {
    const p = ev.payload ?? {};
    const last = segs[segs.length - 1];
    switch (ev.kind as string) {
      case 'acp.thought_batch': {
        const t = str(p.text);
        if (!t) break;
        const group = work(ev);
        const tail = group.items[group.items.length - 1];
        if (tail?.kind === 'thought') tail.text += t;
        else group.items.push({ kind: 'thought', key: `th${ev.seq}`, text: t });
        break;
      }
      case 'acp.message_batch': {
        const t = str(p.text);
        if (!t.trim() && last?.kind !== 'msg') break;
        if (last?.kind === 'msg') last.text += t;
        else segs.push({ kind: 'msg', key: `m${ev.seq}`, text: t });
        break;
      }
      case 'acp.tool_call':
      case 'acp.tool_call_update': {
        const id = str(p.toolCallId) || `anon${ev.seq}`;
        const existing = stepById.get(id);
        if (existing) {
          if (last?.kind === 'work') last.endedAt = ev.createdAt;
          if (str(p.name)) existing.name = str(p.name);
          if (str(p.title)) existing.title = str(p.title);
          if (str(p.status)) existing.status = str(p.status);
          existing.verb = toolVerb(existing.name, existing.title);
          break;
        }
        const step: ToolStep = { id, name: str(p.name), title: str(p.title) || str(p.name) || '工具调用', status: str(p.status) || 'pending', verb: toolVerb(str(p.name), str(p.title)), seq: ev.seq };
        stepById.set(id, step);
        work(ev).items.push({ kind: 'tool', key: `tc${ev.seq}`, step });
        break;
      }
      case 'acp.compact_done':
        segs.push({ kind: 'compact', key: `c${ev.seq}`, status: str(p.status), summary: str(p.summary), usedBefore: num(p.usedBefore), usedAfter: num(p.usedAfter) });
        break;
      case 'session.rollover':
      case 'session_context_rollover':
        segs.push({ kind: 'rollover', key: `r${ev.seq}`, generation: num(p.generation) ?? num(p.newGeneration), usedBefore: num(p.usedBefore) ?? num(p.tokensBefore), usedAfter: num(p.usedAfter) ?? num(p.tokensAfter) });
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
