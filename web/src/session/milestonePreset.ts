import type {
  CreateChildTaskRequest,
  EventRecord,
  GoalActiveInterval,
  GoalEntry,
  Hebi8LineNode,
} from '../generated/protocol.ts';

export const MAX_NODE_TAGS = 6;

let milestoneBatchSeq = 0;

/**
 * Deduplicates (case-insensitively, preserving order) and clamps node tags to at most 6 items.
 */
export function clampNodeTags(tags: readonly string[] | undefined): string[] {
  if (!tags || tags.length === 0) return [];
  const seen = new Set<string>();
  const out: string[] = [];
  for (const raw of tags) {
    const clean = raw.trim().replace(/^#+/, '').trim();
    if (!clean) continue;
    const key = clean.toLowerCase();
    if (seen.has(key)) continue;
    seen.add(key);
    out.push(clean);
    if (out.length >= MAX_NODE_TAGS) break;
  }
  return out;
}

/**
 * Builds required_facts for the cross-task "只在里程碑唤醒" WakeGate preset,
 * combining execution success and optional ReviewGate approval without polling timers.
 */
export function buildMilestoneWakeGateFacts(workerTaskId: string, includeReview = true): string[] {
  const id = workerTaskId.trim().replace(/^task:/, '').trim();
  if (!id) return [];
  const facts = [`task:${id}=succeeded`];
  if (includeReview) {
    facts.push(`review:${id}=approved`);
  }
  return facts;
}

/**
 * Builds sibling batch milestone preset fields (`settlePolicy="barrier"`, shared non-empty
 * `barrierGroup`, `notifyParent=true`) ready for `CreateChildTaskRequest` in `RightCard`.
 * An empty `barrierGroup` always allocates a fresh batch identifier so unrelated or
 * previously settled/failed batches are never implicitly coupled.
 */
export function buildSiblingMilestoneBatchPreset(
  barrierGroup: string,
  nowMs?: number,
): Pick<CreateChildTaskRequest, 'settlePolicy' | 'barrierGroup' | 'notifyParent'> {
  const explicit = barrierGroup.trim();
  const group =
    explicit ||
    (typeof nowMs === 'number'
      ? `milestone-${nowMs.toString(36)}`
      : `milestone-${Date.now().toString(36)}-${(++milestoneBatchSeq).toString(36)}`);
  return {
    settlePolicy: 'barrier',
    barrierGroup: group,
    notifyParent: true,
  };
}

function normalizeGoalIntervals(goal: GoalEntry): GoalActiveInterval[] {
  if (goal.activeIntervals && goal.activeIntervals.length > 0) {
    return goal.activeIntervals;
  }
  return [
    {
      fromSeq: goal.startSeq ?? 0,
      toSeq: goal.state === 'active' ? 0 : (goal.endSeq ?? 0),
      fromMs: goal.updatedAt,
      toMs: goal.state === 'active' ? 0 : goal.updatedAt,
    },
  ];
}

function parseNodeTimestampMs(numVal: number | undefined, isoVal: string | undefined): number {
  if (typeof numVal === 'number' && Number.isFinite(numVal) && numVal > 0) return numVal;
  if (isoVal) {
    const parsed = Date.parse(isoVal);
    if (Number.isFinite(parsed) && parsed > 0) return parsed;
  }
  return 0;
}

/**
 * Matches a goal's actual active intervals (preserving disjoint spans across park -> resume)
 * against Hebi8 segment covered ranges and historical `session.rollover` (`status === 'done'`) events.
 */
export function correlateSegmentsForGoal(
  goal: GoalEntry,
  lineNodes?: readonly Hebi8LineNode[],
  events?: readonly EventRecord[],
): string[] {
  const labels: string[] = [];
  const seen = new Set<string>();
  const addLabel = (id: string) => {
    if (!id || seen.has(id)) return;
    seen.add(id);
    labels.push(id);
  };
  const intervals = normalizeGoalIntervals(goal);

  if (lineNodes && lineNodes.length > 0) {
    for (const n of lineNodes) {
      if (n.kind !== 'segment') continue;
      if (goal.inputId && n.humanInputIds?.includes(goal.inputId)) {
        addLabel(n.id);
        continue;
      }
      const segFromMs = parseNodeTimestampMs(n.coversFromMs, n.coversFrom);
      const segToMs = parseNodeTimestampMs(n.coversToMs, n.coversTo) || n.createdAtMs || 0;
      if (segFromMs <= 0 || segToMs <= 0) continue;
      const effSegFrom = Math.min(segFromMs, segToMs);
      const effSegTo = Math.max(segFromMs, segToMs);
      const overlaps = intervals.some((iv) => {
        if (iv.fromMs <= 0) return false;
        const ivEnd = iv.toMs && iv.toMs > 0 ? iv.toMs : Number.POSITIVE_INFINITY;
        return iv.fromMs <= effSegTo && effSegFrom <= ivEnd;
      });
      if (overlaps) {
        addLabel(n.id);
      }
    }
  }

  if (events && events.length > 0) {
    const doneEvents = events
      .filter((ev) => ev.kind === 'session.rollover' && ev.payload?.status === 'done')
      .sort((a, b) => a.seq - b.seq || a.createdAt - b.createdAt);
    let prevEndSeq = 0;
    let prevEndMs = 0;
    for (const ev of doneEvents) {
      const p = ev.payload ?? {};
      const covFromSeq = typeof p.coveredFromSeq === 'number' && p.coveredFromSeq > 0 ? p.coveredFromSeq : prevEndSeq + 1;
      const covToSeq = typeof p.coveredToSeq === 'number' && p.coveredToSeq > 0 ? p.coveredToSeq : ev.seq;
      const covFromMs = typeof p.coveredFromMs === 'number' && p.coveredFromMs > 0 ? p.coveredFromMs : prevEndMs;
      const covToMs = typeof p.coveredToMs === 'number' && p.coveredToMs > 0 ? p.coveredToMs : ev.createdAt;
      const overlaps = intervals.some((iv) => {
        if (iv.fromSeq && iv.fromSeq > 0 && covToSeq > 0 && covFromSeq <= covToSeq) {
          return iv.fromSeq <= covToSeq && covFromSeq <= (iv.toSeq && iv.toSeq > 0 ? iv.toSeq : Number.POSITIVE_INFINITY);
        }
        return iv.fromMs > 0 && covToMs > 0 && iv.fromMs <= covToMs && covFromMs <= (iv.toMs && iv.toMs > 0 ? iv.toMs : Number.POSITIVE_INFINITY);
      });
      if (overlaps) {
        const gen = typeof p.generation === 'number' && p.generation > 0 ? Math.floor(p.generation) : 1;
        addLabel((typeof p.nodeId === 'string' && p.nodeId.trim()) || `n_${String(gen).padStart(4, '0')}`);
      }
      prevEndSeq = Math.max(prevEndSeq, ev.seq, covToSeq);
      prevEndMs = Math.max(prevEndMs, ev.createdAt, covToMs);
    }
  }

  return labels;
}
