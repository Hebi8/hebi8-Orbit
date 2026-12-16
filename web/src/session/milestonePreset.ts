import type {
  CreateChildTaskRequest,
  GoalActiveInterval,
  GoalEntry,
  Hebi8LineNode,
  SessionRolloverRunView,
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
 * against Hebi8 segment covered ranges and linear rollover covered work ranges.
 */
export function correlateSegmentsForGoal(
  goal: GoalEntry,
  lineNodes?: readonly Hebi8LineNode[],
  rolloverRuns?: readonly SessionRolloverRunView[],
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

  if (rolloverRuns && rolloverRuns.length > 0) {
    const doneRuns = [...rolloverRuns]
      .filter((r) => r.status === 'done')
      .sort((a, b) => (a.firstSeq || a.lastSeq) - (b.firstSeq || b.lastSeq) || a.anchorCreatedAt - b.anchorCreatedAt);
    let prevEndSeq = 0;
    let prevEndMs = 0;
    for (const r of doneRuns) {
      const hasExplicitRange = Boolean(
        (r.coveredFromSeq && r.coveredFromSeq > 0) || (r.coveredToSeq && r.coveredToSeq > 0),
      );
      const covStartSeq = r.coveredFromSeq && r.coveredFromSeq > 0 ? r.coveredFromSeq : prevEndSeq + 1;
      const covEndSeq =
        r.coveredToSeq && r.coveredToSeq > 0
          ? r.coveredToSeq
          : hasExplicitRange
            ? 0
            : r.firstSeq > 0
              ? r.firstSeq
              : r.lastSeq;
      const covStartMs = r.coveredFromMs && r.coveredFromMs > 0 ? r.coveredFromMs : prevEndMs;
      const covEndMs =
        r.coveredToMs && r.coveredToMs > 0
          ? r.coveredToMs
          : r.anchorCreatedAt > 0
            ? r.anchorCreatedAt
            : r.updatedAt;
      if (covEndSeq > 0 && covStartSeq <= covEndSeq) {
        const overlaps = intervals.some((iv) => {
          if (iv.fromSeq && iv.fromSeq > 0) {
            const ivEndSeq = iv.toSeq && iv.toSeq > 0 ? iv.toSeq : Number.POSITIVE_INFINITY;
            return iv.fromSeq <= covEndSeq && covStartSeq <= ivEndSeq;
          }
          if (iv.fromMs > 0 && covEndMs > 0) {
            const ivEndMs = iv.toMs && iv.toMs > 0 ? iv.toMs : Number.POSITIVE_INFINITY;
            return iv.fromMs <= covEndMs && covStartMs <= ivEndMs;
          }
          return false;
        });
        if (overlaps) {
          addLabel(r.nodeId || `n_${String(r.generation).padStart(4, '0')}`);
        }
      } else if (!hasExplicitRange && covEndMs > 0) {
        const overlaps = intervals.some((iv) => {
          if (iv.fromMs <= 0) return false;
          const ivEndMs = iv.toMs && iv.toMs > 0 ? iv.toMs : Number.POSITIVE_INFINITY;
          return iv.fromMs <= covEndMs && covStartMs <= ivEndMs;
        });
        if (overlaps) {
          addLabel(r.nodeId || `n_${String(r.generation).padStart(4, '0')}`);
        }
      }
      if (r.lastSeq > prevEndSeq) prevEndSeq = r.lastSeq;
      else if (covEndSeq > prevEndSeq) prevEndSeq = covEndSeq;
      if (r.updatedAt > prevEndMs) prevEndMs = r.updatedAt;
      else if (covEndMs > prevEndMs) prevEndMs = covEndMs;
    }
  }

  return labels;
}
