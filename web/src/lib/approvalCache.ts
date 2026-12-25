import type { QueryClient } from '@tanstack/react-query';
import type { ApprovalState, ApprovalView, BootstrapResponse, TaskTimelineResponse } from '../generated/protocol';

const APPROVAL_STATE_RANK: Record<ApprovalState, number> = {
  pending: 0,
  approved_pending_delivery: 1,
  rejected_pending_delivery: 1,
  uncertain: 2,
  consumed_allowed: 3,
  consumed_rejected: 3,
  expired: 3,
};

export function approvalStateRank(state: ApprovalState | string | undefined | null): number {
  if (!state) return -1;
  return APPROVAL_STATE_RANK[state as ApprovalState] ?? -1;
}

export function isApprovalTerminal(state: ApprovalState | string | undefined | null): boolean {
  return approvalStateRank(state) >= 3;
}

export function isApprovalPendingDelivery(state: ApprovalState | string | undefined | null): boolean {
  return approvalStateRank(state) === 1;
}

export function isApprovalUncertain(state: ApprovalState | string | undefined | null): boolean {
  return state === 'uncertain';
}

export function isApprovalAwaitingOutcome(state: ApprovalState | string | undefined | null): boolean {
  const rank = approvalStateRank(state);
  return rank === 1 || rank === 2;
}

/**
 * Monotonically merges an incoming approval view over the current cached view.
 * Terminal WS states (`consumed_allowed`, `consumed_rejected`, `expired`) are never
 * overwritten by `uncertain`, `*_pending_delivery`, or `pending`, and `uncertain` is
 * never regressed back to `*_pending_delivery` or `pending`.
 */
export function mergeApprovalMonotonic(current: ApprovalView | undefined, incoming: ApprovalView): ApprovalView {
  if (!current) return incoming;
  const curRank = approvalStateRank(current.state);
  const incRank = approvalStateRank(incoming.state);
  if (incRank < curRank) {
    return current;
  }
  if (incRank === curRank && isApprovalTerminal(current.state)) {
    return {
      ...incoming,
      state: current.state,
      selectedOptionId: current.selectedOptionId || incoming.selectedOptionId,
      elicitation: current.elicitation ?? incoming.elicitation,
    };
  }
  return {
    ...incoming,
    selectedOptionId: incoming.selectedOptionId || current.selectedOptionId,
    elicitation: incoming.elicitation ?? current.elicitation,
  };
}

export function findCachedApproval(qc: QueryClient, taskId: string, approvalId: string): ApprovalView | undefined {
  let best: ApprovalView | undefined;
  const consider = (candidate: ApprovalView | undefined) => {
    if (!candidate) return;
    best = best ? mergeApprovalMonotonic(best, candidate) : candidate;
  };
  if (taskId) {
    const tl = qc.getQueryData<TaskTimelineResponse>(['task-timeline', taskId]);
    consider(tl?.approvals.find((a) => a.approvalId === approvalId));
  }
  for (const [, list] of qc.getQueriesData<ApprovalView[]>({ queryKey: ['approvals'] })) {
    consider(list?.find((a) => a.approvalId === approvalId));
  }
  return best;
}

/** Monotonically merges a list of approvals fetched via GET against all currently cached states. */
export function mergeApprovalsListMonotonic(
  qc: QueryClient,
  taskId: string | undefined,
  incoming: ApprovalView[],
): ApprovalView[] {
  return incoming.map((item) => {
    const cached = findCachedApproval(qc, taskId ?? item.taskId, item.approvalId);
    return mergeApprovalMonotonic(cached, item);
  });
}

export function patchApproval(
  qc: QueryClient,
  taskId: string,
  approvalId: string,
  update: (approval: ApprovalView) => ApprovalView,
) {
  const match = (a: ApprovalView) => a.approvalId === approvalId;
  const patch = (list: ApprovalView[]) => list.map((a) => (match(a) ? update(a) : a));
  qc.setQueryData<TaskTimelineResponse>(['task-timeline', taskId], (tl) =>
    tl?.approvals.some(match) ? { ...tl, approvals: patch(tl.approvals) } : undefined,
  );
  qc.setQueriesData<ApprovalView[]>({ queryKey: ['approvals'] }, (list) =>
    list?.some(match) ? patch(list) : undefined,
  );
}

/**
 * Merges a server-confirmed or WS-received approval into all caches monotonically and returns
 * the winning post-merge ApprovalView so callers can inspect the true state before toasting.
 */
export function applyAuthoritativeApproval(qc: QueryClient, incoming: ApprovalView): ApprovalView {
  const current = findCachedApproval(qc, incoming.taskId, incoming.approvalId);
  const merged = mergeApprovalMonotonic(current, incoming);
  patchApproval(qc, incoming.taskId, incoming.approvalId, (a) => mergeApprovalMonotonic(a, merged));
  if (merged.state !== 'pending') {
    qc.setQueryData<BootstrapResponse>(['bootstrap'], (boot) => {
      if (!boot) return boot;
      if (!boot.openInboxItems.some((i) => i.refId === merged.approvalId)) return boot;
      return { ...boot, openInboxItems: boot.openInboxItems.filter((i) => i.refId !== merged.approvalId) };
    });
  }
  return merged;
}

/**
 * Cancels competing refetches while submitting an approval decision without faking a client-only
 * `'decided'` state. The approval stays `pending` (with inline submitting UI) until the Hub responds
 * or a WS `approval.*` event advances it.
 */
export function prepareApprovalSubmit(qc: QueryClient, approval: ApprovalView) {
  const { taskId, approvalId } = approval;
  for (const queryKey of [['task-timeline', taskId], ['approvals'], ['bootstrap']]) {
    void qc.cancelQueries({ queryKey, predicate: (q) => q.state.data !== undefined });
  }
  return () => {
    const current = findCachedApproval(qc, taskId, approvalId);
    if (current && current.state !== 'pending') return;
    patchApproval(qc, taskId, approvalId, (a) => (a.state === 'pending' ? approval : a));
  };
}
