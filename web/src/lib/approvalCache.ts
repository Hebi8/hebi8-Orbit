import type { QueryClient } from '@tanstack/react-query';
import type { ApprovalView, BootstrapResponse, TaskTimelineResponse } from '../generated/protocol';

// "decided" only exists in the display cache until the Hub provides a delivery state.
type DisplayApproval = Omit<ApprovalView, 'state'> & { state: ApprovalView['state'] | 'decided' };
type DisplayTimeline = Omit<TaskTimelineResponse, 'approvals'> & { approvals: DisplayApproval[] };

export function patchApproval(
  qc: QueryClient, taskId: string, approvalId: string,
  update: (approval: DisplayApproval) => DisplayApproval,
) {
  const match = (a: DisplayApproval) => a.approvalId === approvalId;
  const patch = (list: DisplayApproval[]) => list.map((a) => match(a) ? update(a) : a);
  qc.setQueryData<DisplayTimeline>(['task-timeline', taskId], (tl) =>
    tl?.approvals.some(match) ? { ...tl, approvals: patch(tl.approvals) } : undefined);
  qc.setQueriesData<DisplayApproval[]>({ queryKey: ['approvals'] }, (list) =>
    list?.some(match) ? patch(list) : undefined);
}

export function previewApproval(qc: QueryClient, approval: ApprovalView, optionId: string) {
  const { taskId, approvalId } = approval;
  const key = ['task-timeline', taskId];
  for (const queryKey of [key, ['approvals'], ['bootstrap']]) {
    void qc.cancelQueries({ queryKey, predicate: (q) => q.state.data !== undefined });
  }
  const boot = qc.getQueryData<BootstrapResponse>(['bootstrap']);
  const index = boot?.openInboxItems.findIndex((item) => item.refId === approvalId) ?? -1;
  const item = boot?.openInboxItems[index];
  patchApproval(qc, taskId, approvalId, (a) => ({ ...a, state: 'decided', selectedOptionId: optionId }));
  if (boot && item) qc.setQueryData(['bootstrap'], {
    ...boot, openInboxItems: boot.openInboxItems.filter((i) => i.refId !== approvalId),
  });

  // Roll back just this decision. Another decision or an authoritative WS event
  // may already have changed the same list while the HTTP request was in flight.
  return () => {
    const current = qc.getQueryData<DisplayTimeline>(key)?.approvals.find((a) => a.approvalId === approvalId)
      ?? qc.getQueriesData<DisplayApproval[]>({ queryKey: ['approvals'] })
        .flatMap(([, list]) => list ?? []).find((a) => a.approvalId === approvalId);
    if (current && current.state !== 'decided' && current.state !== 'pending') return;
    patchApproval(qc, taskId, approvalId, (a) => a.state === 'decided' ? approval : a);
    if (item) qc.setQueryData<BootstrapResponse>(['bootstrap'], (latest) => {
      if (!latest || latest.openInboxItems.some((i) => i.refId === approvalId)) return;
      const openInboxItems = [...latest.openInboxItems];
      openInboxItems.splice(index, 0, item);
      return { ...latest, openInboxItems };
    });
  };
}
