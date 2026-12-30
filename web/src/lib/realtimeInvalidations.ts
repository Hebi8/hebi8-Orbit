import type { QueryClient } from '@tanstack/react-query';
import { ApprovalStateValues } from '../generated/protocol';
import type {
  BootstrapResponse,
  EventRecord,
  Hebi8MainResponse,
  ListChildrenResponse,
  TaskSummary,
  TaskTimelineResponse,
} from '../generated/protocol';
import { applyAuthoritativeApproval, findCachedApproval } from './approvalCache';
import { isStreamableRawACPEvent } from './attemptStream';
import { isTerminalAttemptState, isTerminalTaskState, recordAttemptTerminated } from './commandReceipts';
import { useWorkbenchStore } from '../store/useWorkbenchStore';
import { BUS_KEY, getAttemptRawSyncController, noteTaskTimelineRequiredSeq } from '../hooks/queries';

export const strField = (payload: Record<string, unknown> | undefined, key: string): string => {
  const v = payload?.[key];
  return typeof v === 'string' ? v : '';
};

export const strListField = (payload: Record<string, unknown> | undefined, key: string): string[] => {
  const v = payload?.[key];
  if (!Array.isArray(v)) return [];
  return v.filter((item): item is string => typeof item === 'string' && item.length > 0);
};

export function findCachedParentTaskId(queryClient: QueryClient | undefined, taskId: string): string {
  if (!queryClient || !taskId) return '';
  const tl = queryClient.getQueryData<TaskTimelineResponse>(['task-timeline', taskId]);
  if (tl?.task?.parentTaskId) return tl.task.parentTaskId;
  if (tl?.parentSummary?.taskId) return tl.parentSummary.taskId;

  const boot = queryClient.getQueryData<BootstrapResponse>(['bootstrap']);
  const fromBoot = boot?.activeTasks?.find((t) => t.taskId === taskId);
  if (fromBoot?.parentTaskId) return fromBoot.parentTaskId;

  const childQueries = queryClient.getQueriesData<ListChildrenResponse>({ queryKey: ['task-children'] });
  for (const [, data] of childQueries) {
    if (data?.children?.some((c) => c.taskId === taskId)) {
      return data.parentTaskId;
    }
  }

  const allTaskQueries = queryClient.getQueriesData<TaskSummary[]>({ queryKey: ['all-tasks'] });
  for (const [, list] of allTaskQueries) {
    const match = list?.find((t) => t.taskId === taskId);
    if (match?.parentTaskId) return match.parentTaskId;
  }

  const projTaskQueries = queryClient.getQueriesData<TaskSummary[]>({ queryKey: ['project-tasks'] });
  for (const [, list] of projTaskQueries) {
    const match = list?.find((t) => t.taskId === taskId);
    if (match?.parentTaskId) return match.parentTaskId;
  }

  return '';
}

/**
 * Patches `seenReadyVersion` (and `bootstrap.seenTasks`) across all cached task list views
 * (`['bootstrap']`, `['project-tasks']`, `['all-tasks']`) so remote and local reads converge
 * immediately without waiting for a manual refresh.
 */
export function patchSeenTasksAcrossCaches(
  queryClient: QueryClient,
  entries: ReadonlyArray<{ taskId: string; watermark?: number; seenEventSeq?: number; seenEventId?: string }>,
): void {
  if (!entries || entries.length === 0) return;
  const delta = new Map<string, number>();
  const deltaEvents = new Map<string, { seq: number; eventId?: string }>();
  for (const { taskId, watermark, seenEventSeq, seenEventId } of entries) {
    if (!taskId) continue;
    if (typeof watermark === 'number' && Number.isFinite(watermark) && watermark > 0 && watermark > (delta.get(taskId) ?? 0)) {
      delta.set(taskId, watermark);
    }
    if (typeof seenEventSeq === 'number' && Number.isFinite(seenEventSeq) && seenEventSeq > 0) {
      const seq = Math.trunc(seenEventSeq);
      const cleanId = seenEventId?.trim() || undefined;
      const prev = deltaEvents.get(taskId);
      if (!prev || seq > prev.seq) {
        deltaEvents.set(taskId, { seq, ...(cleanId ? { eventId: cleanId } : {}) });
      } else if (seq === prev.seq && !prev.eventId && cleanId) {
        deltaEvents.set(taskId, { seq, eventId: cleanId });
      }
    }
  }
  if (delta.size === 0 && deltaEvents.size === 0) return;

  const patchTaskFields = <T extends { taskId: string; seenReadyVersion?: number; seenEventSeq?: number; seenEventId?: string }>(
    t: T,
  ): T => {
    let next = t;
    const w = delta.get(t.taskId);
    if (w !== undefined && w > (next.seenReadyVersion ?? 0)) {
      next = { ...next, seenReadyVersion: w };
    }
    const ev = deltaEvents.get(t.taskId);
    if (ev && (ev.seq > (next.seenEventSeq ?? 0) || (ev.seq === (next.seenEventSeq ?? 0) && ev.eventId && !next.seenEventId))) {
      next = {
        ...next,
        seenEventSeq: ev.seq,
        ...(ev.eventId ? { seenEventId: ev.eventId } : {}),
      };
    }
    return next;
  };

  const bootState = queryClient.getQueryState(['bootstrap']);
  if (bootState?.status === 'success') {
    const prev = queryClient.getQueryData<BootstrapResponse>(['bootstrap']);
    if (prev) {
      const nextSeen = { ...(prev.seenTasks ?? {}) };
      const nextSeenEvents = { ...(prev.seenEvents ?? {}) };
      let changed = false;
      for (const [taskId, watermark] of delta) {
        if (watermark > (nextSeen[taskId] ?? 0)) {
          nextSeen[taskId] = watermark;
          changed = true;
        }
      }
      for (const [taskId, ev] of deltaEvents) {
        const cur = nextSeenEvents[taskId];
        if (!cur || ev.seq > cur.seq || (ev.seq === cur.seq && ev.eventId && !cur.eventId)) {
          nextSeenEvents[taskId] = { seq: ev.seq, ...(ev.eventId ? { eventId: ev.eventId } : {}) };
          changed = true;
        }
      }
      let listChanged = false;
      const activeTasks = prev.activeTasks.map((t) => {
        const next = patchTaskFields(t);
        if (next !== t) listChanged = true;
        return next;
      });
      if (changed || listChanged) {
        queryClient.setQueryData<BootstrapResponse>(['bootstrap'], {
          ...prev,
          seenTasks: nextSeen,
          seenEvents: nextSeenEvents,
          activeTasks: listChanged ? activeTasks : prev.activeTasks,
        });
      }
    }
  }

  const patchTaskListQuery = (rootKey: string) => {
    for (const [key, list] of queryClient.getQueriesData<TaskSummary[]>({ queryKey: [rootKey] })) {
      if (queryClient.getQueryState(key)?.status !== 'success') continue;
      if (!Array.isArray(list) || list.length === 0) continue;
      let changed = false;
      const next = list.map((t) => {
        const updated = patchTaskFields(t);
        if (updated !== t) changed = true;
        return updated;
      });
      if (changed) {
        queryClient.setQueryData<TaskSummary[]>(key, next);
      }
    }
  };

  patchTaskListQuery('project-tasks');
  patchTaskListQuery('all-tasks');

  for (const [taskId] of deltaEvents) {
    const tlKey = ['task-timeline', taskId];
    if (queryClient.getQueryState(tlKey)?.status !== 'success') continue;
    const tl = queryClient.getQueryData<TaskTimelineResponse>(tlKey);
    if (tl?.task) {
      const nextTask = patchTaskFields(tl.task);
      if (nextTask !== tl.task) {
        queryClient.setQueryData<TaskTimelineResponse>(tlKey, { ...tl, task: nextTask });
      }
    }
  }
}

export interface HumanNotifyCachePatch {
  taskId: string;
  humanSubscribed: boolean;
  humanUnread: boolean;
  humanAckSeq?: number;
  humanNotifySeq?: number;
  humanNotifyKind?: string;
  humanNotifySummary?: string;
  clearedActionSeq?: number;
}

/**
 * Patches human subscription and unread notification fields across cached task lists,
 * child lists, and open timelines so bell buttons and sidebar unread dots converge immediately.
 * Strictly monotonic on `humanNotifySeq`: a delayed response for an older seq never regresses
 * a newer WS notification or clears unread unless muted or `humanAckSeq` covers the cached seq.
 */
export function patchHumanNotifyAcrossCaches(
  queryClient: QueryClient,
  patch: HumanNotifyCachePatch,
): void {
  if (!patch.taskId) return;
  const applyFields = <
    T extends {
      taskId: string;
      humanSubscribed?: boolean;
      humanUnread?: boolean;
      humanNotifySeq?: number;
      humanNotifyKind?: string;
      humanNotifySummary?: string;
    },
  >(
    row: T,
  ): T => {
    const rowSeq = row.humanNotifySeq ?? 0;
    const patchSeq = patch.humanNotifySeq ?? 0;
    const replacesClearedAction =
      row.humanNotifyKind === 'action_required' &&
      typeof patch.clearedActionSeq === 'number' &&
      patch.clearedActionSeq >= rowSeq;
    const isStaleSeq = !replacesClearedAction && patchSeq > 0 && rowSeq > patchSeq;
    const nextSeq = replacesClearedAction ? patchSeq : Math.max(rowSeq, patchSeq);
    const nextKind = isStaleSeq
      ? row.humanNotifyKind
      : patch.humanNotifyKind !== undefined
        ? patch.humanNotifyKind
        : row.humanNotifyKind;
    const nextSummary = isStaleSeq
      ? row.humanNotifySummary
      : patch.humanNotifySummary !== undefined
        ? patch.humanNotifySummary
        : row.humanNotifySummary;
    const ackCoversRow = typeof patch.humanAckSeq === 'number' && patch.humanAckSeq >= rowSeq;
    const nextUnread = !patch.humanSubscribed
      ? false
      : replacesClearedAction
        ? Boolean(patch.humanUnread)
        : isStaleSeq && !ackCoversRow
          ? Boolean(row.humanUnread)
          : Boolean(patch.humanUnread);
    if (
      Boolean(row.humanSubscribed) === patch.humanSubscribed &&
      Boolean(row.humanUnread) === nextUnread &&
      rowSeq === nextSeq &&
      (row.humanNotifyKind ?? '') === (nextKind ?? '') &&
      (row.humanNotifySummary ?? '') === (nextSummary ?? '')
    ) {
      return row;
    }
    return {
      ...row,
      humanSubscribed: patch.humanSubscribed,
      humanUnread: nextUnread,
      humanNotifySeq: nextSeq,
      humanNotifyKind: nextKind,
      humanNotifySummary: nextSummary,
    };
  };

  if (queryClient.getQueryState(['bootstrap'])?.status === 'success') {
    const prev = queryClient.getQueryData<BootstrapResponse>(['bootstrap']);
    if (prev?.activeTasks.some((t) => t.taskId === patch.taskId)) {
      let changed = false;
      const activeTasks = prev.activeTasks.map((t) => {
        if (t.taskId !== patch.taskId) return t;
        const next = applyFields(t);
        if (next !== t) changed = true;
        return next;
      });
      if (changed) {
        queryClient.setQueryData<BootstrapResponse>(['bootstrap'], { ...prev, activeTasks });
      }
    }
  }

  for (const rootKey of ['project-tasks', 'all-tasks', 'archived-tasks']) {
    for (const [key, list] of queryClient.getQueriesData<TaskSummary[]>({ queryKey: [rootKey] })) {
      if (queryClient.getQueryState(key)?.status !== 'success') continue;
      if (!Array.isArray(list) || !list.some((t) => t.taskId === patch.taskId)) continue;
      let changed = false;
      const nextList = list.map((t) => {
        if (t.taskId !== patch.taskId) return t;
        const next = applyFields(t);
        if (next !== t) changed = true;
        return next;
      });
      if (changed) {
        queryClient.setQueryData<TaskSummary[]>(key, nextList);
      }
    }
  }

  for (const [key, data] of queryClient.getQueriesData<ListChildrenResponse>({ queryKey: ['task-children'] })) {
    if (queryClient.getQueryState(key)?.status !== 'success' || !data) continue;
    if (!data.children.some((c) => c.taskId === patch.taskId)) continue;
    let changed = false;
    const nextChildren = data.children.map((c) => {
      if (c.taskId !== patch.taskId) return c;
      const next = applyFields(c);
      if (next !== c) changed = true;
      return next;
    });
    if (changed) {
      queryClient.setQueryData<ListChildrenResponse>(key, { ...data, children: nextChildren });
    }
  }

  const tlKey = ['task-timeline', patch.taskId];
  if (queryClient.getQueryState(tlKey)?.status === 'success') {
    const tl = queryClient.getQueryData<TaskTimelineResponse>(tlKey);
    if (tl?.task) {
      const nextTask = applyFields(tl.task);
      if (nextTask !== tl.task) {
        queryClient.setQueryData<TaskTimelineResponse>(tlKey, { ...tl, task: nextTask });
      }
    }
  }

  if (queryClient.getQueryState(['hebi8-main'])?.status === 'success') {
    const prev = queryClient.getQueryData<Hebi8MainResponse>(['hebi8-main']);
    if (prev?.task && prev.task.taskId === patch.taskId) {
      const nextTask = applyFields(prev.task);
      if (nextTask !== prev.task) {
        queryClient.setQueryData<Hebi8MainResponse>(['hebi8-main'], { ...prev, task: nextTask });
      }
    }
  }
}

/**
 * Immediately patches a renamed task's title across cached lists and open timelines
 * so sidebar rows, headers, and child drawers update without waiting for refetch.
 */
export function patchTaskTitleAcrossCaches(
  queryClient: QueryClient,
  taskId: string,
  title: string,
): void {
  const clean = title.trim();
  if (!taskId || !clean) return;

  if (queryClient.getQueryState(['bootstrap'])?.status === 'success') {
    const prev = queryClient.getQueryData<BootstrapResponse>(['bootstrap']);
    if (prev?.activeTasks.some((t) => t.taskId === taskId && t.title !== clean)) {
      queryClient.setQueryData<BootstrapResponse>(['bootstrap'], {
        ...prev,
        activeTasks: prev.activeTasks.map((t) => (t.taskId === taskId ? { ...t, title: clean } : t)),
      });
    }
  }

  for (const rootKey of ['project-tasks', 'all-tasks', 'archived-tasks']) {
    for (const [key, list] of queryClient.getQueriesData<TaskSummary[]>({ queryKey: [rootKey] })) {
      if (queryClient.getQueryState(key)?.status !== 'success') continue;
      if (!Array.isArray(list) || !list.some((t) => t.taskId === taskId && t.title !== clean)) continue;
      queryClient.setQueryData<TaskSummary[]>(
        key,
        list.map((t) => (t.taskId === taskId ? { ...t, title: clean } : t)),
      );
    }
  }

  for (const [key, data] of queryClient.getQueriesData<ListChildrenResponse>({ queryKey: ['task-children'] })) {
    if (queryClient.getQueryState(key)?.status !== 'success' || !data) continue;
    if (!data.children.some((c) => c.taskId === taskId && c.title !== clean)) continue;
    queryClient.setQueryData<ListChildrenResponse>(key, {
      ...data,
      children: data.children.map((c) => (c.taskId === taskId ? { ...c, title: clean } : c)),
    });
  }

  for (const [key, tl] of queryClient.getQueriesData<TaskTimelineResponse>({ queryKey: ['task-timeline'] })) {
    if (queryClient.getQueryState(key)?.status !== 'success' || !tl) continue;
    const matchSelf = tl.task?.taskId === taskId && tl.task.title !== clean;
    const matchParent = tl.parentSummary?.taskId === taskId && tl.parentSummary.title !== clean;
    if (!matchSelf && !matchParent) continue;
    queryClient.setQueryData<TaskTimelineResponse>(key, {
      ...tl,
      task: matchSelf ? { ...tl.task, title: clean } : tl.task,
      parentSummary: matchParent && tl.parentSummary ? { ...tl.parentSummary, title: clean } : tl.parentSummary,
    });
  }
}

/**
 * Maps a batch of committed events to the precise set of TanStack Query keys that must be refreshed.
 * Exported separately so the mapping stays a pure function of the event list (with optional parent resolver).
 */
export function collectInvalidations(
  events: EventRecord[],
  resolveParentTaskId?: (taskId: string) => string,
): unknown[][] {
  const keys = new Map<string, unknown[]>();
  const add = (...key: unknown[]) => {
    if (key.some((k) => k === '' || k === undefined)) return;
    keys.set(JSON.stringify(key), key);
  };

  for (const ev of events) {
    const pid = ev.projectId ?? '';
    const tid = ev.taskId ?? '';
    const aid = ev.attemptId ?? '';
    const p = ev.payload ?? {};
    const kind = ev.kind;
    if (ev.visibility === 'inbox') add('bootstrap');

    if (kind === 'task.seen_updated') {
      continue;
    }
    if (kind === 'task.human_notify_updated') {
      add('hebi8-inbox');
      add('hebi8-main');
      continue;
    }
    if (kind === 'hebi8.inbox_acked') {
      add('hebi8-inbox');
      add('hebi8-main');
      add('bootstrap');
      continue;
    }
    if (kind === 'bus.state_changed') {
      add(BUS_KEY);
      add('hebi8-inbox');
      add('hebi8-main');
      if (p.alertResolved === true) {
        add('bootstrap');
      }
      continue;
    }
    if (kind === 'task.child_receipt') {
      add('task-timeline', tid);
      add(BUS_KEY);
      continue;
    }

    // Streaming frames never need a parent lookup through the task lists.
    if (kind.startsWith('acp.')) {
      const streamable = isStreamableRawACPEvent(ev);
      if (kind === 'acp.usage' || kind === 'acp.commands_update' || kind === 'acp.compact_done') {
        add('task-timeline', tid);
      } else if (!streamable) {
        add('attempt-raw', aid);
      }
      if (strField(p, 'workerName') || !streamable) add('worker-stream', tid);
      continue;
    }

    const deliveryId = strField(p, 'deliveryId');
    const childTaskId = strField(p, 'childTaskId');
    const parentTaskId = strField(p, 'parentTaskId') || (tid && resolveParentTaskId ? resolveParentTaskId(tid) : '');

    if (
      kind === 'task.child_updated' &&
      ev.visibility !== 'inbox' &&
      (p.state === 'running' || p.state === 'queued' || (!p.state && p.currentStep)) &&
      !p.openApprovalCount
    ) {
      add('task-timeline', tid || parentTaskId);
      add('task-children', tid || parentTaskId);
      continue;
    }

    if (/^(bus|task|attempt|approval|delivery)\./.test(kind)) add(BUS_KEY);

    if (kind === 'attempt.started') {
      add('task-goals', tid);
    }
    if (
      kind === 'attempt.finished' ||
      kind === 'attempt.state_changed' ||
      kind === 'delivery.published' ||
      kind === 'queue.updated' ||
      kind.startsWith('approval.') ||
      kind.startsWith('task.')
    ) {
      add('hebi8-inbox');
      add('hebi8-main');
    }

    if (kind === 'task.child_spawned' || kind === 'task.child_updated') {
      add('task-timeline', tid);
      add('task-children', tid);
      if (childTaskId) {
        add('task-timeline', childTaskId);
        add('task-children', childTaskId);
      }
      if (parentTaskId) {
        add('task-timeline', parentTaskId);
        add('task-children', parentTaskId);
      }
      add('hebi8-main');
      add('all-tasks');
      add('project-tasks');
      add('bootstrap');
      continue;
    }

    if (kind.startsWith('arm.')) {
      add('machines');
      continue;
    }

    if (kind.startsWith('task.')) {
      add('task-timeline', tid);
      add('task-children', tid);
      if (parentTaskId) {
        add('task-timeline', parentTaskId);
        add('task-children', parentTaskId);
      }
      if (kind === 'task.source_added' || kind === 'task.source_removed') continue;
      add('hebi8-main');
      add('bootstrap');
      add('project-tasks', pid);
      add('all-tasks');
      add('archived-tasks');
      add('global-artifacts');
      if (kind === 'task.project_bound') {
        add('project-tasks', strField(p, 'fromProjectId'));
        add('project-tasks', strField(p, 'toProjectId'));
      }
      continue;
    }
    if (kind.startsWith('attempt.')) {
      add('task-timeline', tid);
      add('task-review', tid);
      add('task-review-diff', tid);
      add('task-children', tid);
      add('attempt-raw', aid);
      add('project-tasks', pid);
      add('all-tasks');
      if (parentTaskId) {
        add('task-timeline', parentTaskId);
        add('task-children', parentTaskId);
      }
      add('hebi8-main');
      add('bootstrap');
      if (kind === 'attempt.started') {
        add('delivery');
      }
      for (const did of strListField(p, 'deliveryIds')) add('delivery', did);
      for (const did of strListField(p, 'revertedDeliveryIds')) add('delivery', did);
      continue;
    }
    if (kind.startsWith('resource.')) {
      add('bootstrap');
      add('task-timeline', tid);
      add('project-tasks', pid);
      if (parentTaskId) {
        add('task-timeline', parentTaskId);
        add('task-children', parentTaskId);
      }
      continue;
    }
    if (kind === 'delegation.sent') {
      add('task-timeline', tid);
      const targetTaskId = strField(p, 'targetTaskId');
      if (targetTaskId) add('task-timeline', targetTaskId);
      continue;
    }
    if (kind === 'delivery.review_reopened' || kind === 'delivery.review_completed') {
      if (deliveryId) add('delivery', deliveryId);
      else add('delivery');
      add('task-timeline', tid);
      add('task-review', tid);
      add('task-review-diff', tid);
      if (parentTaskId) {
        add('task-timeline', parentTaskId);
        add('task-children', parentTaskId);
      }
      add('project-tasks', pid);
      add('all-tasks');
      add('hebi8-main');
      add('bootstrap');
      continue;
    }
    if (kind.startsWith('delivery.')) {
      add('delivery', deliveryId);
      add('task-timeline', tid);
      add('task-review', tid);
      add('task-review-diff', tid);
      if (parentTaskId) {
        add('task-timeline', parentTaskId);
        add('task-children', parentTaskId);
      }
      add('project-tasks', pid);
      add('all-tasks');
      add('global-artifacts');
      add('hebi8-main');
      add('bootstrap');
      continue;
    }
    if (
      kind === 'machine.state_changed' ||
      kind === 'machine.agents_updated' ||
      kind === 'agent.auth_updated' ||
      kind === 'pairing.updated'
    ) {
      add('bootstrap');
      add('machines');
      if (kind === 'machine.agents_updated') {
        const mid = strField(p, 'machineId');
        if (mid) add('machine-mcps', mid);
      }
      if (kind === 'machine.state_changed') add('fleet-updates');
      continue;
    }
    if (kind === 'project.changed' || kind === 'network.settings_changed') {
      add('bootstrap');
      add('network-settings');
      continue;
    }
    if (kind === 'voice.settings_changed') {
      add('bootstrap');
      add('voice-settings');
      continue;
    }
    if (kind === 'settings.companion_changed') {
      add('bootstrap');
      add('companion-settings');
      continue;
    }
    if (kind.startsWith('annotation.')) {
      add('delivery', deliveryId);
      add('delivery', strField(p, 'resolutionDeliveryId'));
      for (const did of strListField(p, 'deliveryIds')) add('delivery', did);
      add('task-timeline', tid);
      add('task-review', tid);
      add('task-review-diff', tid);
      add('project-tasks', pid);
      add('global-artifacts');
      add('bootstrap');
      continue;
    }
    if (kind.startsWith('approval.')) {
      add('approvals');
      add('task-timeline', tid);
      add('task-children', tid);
      add('project-tasks', pid);
      add('all-tasks');
      if (parentTaskId) {
        add('task-timeline', parentTaskId);
        add('task-children', parentTaskId);
      }
      add('hebi8-main');
      add('bootstrap');
      continue;
    }
    if (kind.startsWith('deploy.')) {
      add('task-timeline', tid);
      add('bootstrap');
      continue;
    }
    if (kind === 'queue.updated') {
      add('task-timeline', tid);
      add('task-review', tid);
      add('project-tasks', pid);
      add('bootstrap');
      const action = strField(p, 'action');
      if (action === 'enqueued' || action === 'steered' || action === 'annotation_batch_queued') {
        add('delivery');
      }
      for (const did of strListField(p, 'deliveryIds')) add('delivery', did);
      const dispatchedAttempt = strField(p, 'dispatchedAttemptId');
      if (dispatchedAttempt) add('attempt-raw', dispatchedAttempt);
      continue;
    }
    if (kind === 'board.message_posted') {
      add('task-timeline', tid);
      if (parentTaskId) {
        add('task-timeline', parentTaskId);
      }
      add('worker-stream', tid);
      continue;
    }
    if (kind === 'board.member_updated') {
      add('task-timeline', tid);
      add('task-children', tid);
      add('worker-stream', tid);
      add('project-tasks', pid);
      add('bootstrap');
      continue;
    }
    if (kind === 'pa.turn' || kind === 'pa.thread_created' || kind === 'pa.action_executed') {
      add('pa-threads');
      add('pa-thread');
      add('bootstrap');
      continue;
    }
    if (kind === 'hebi8.folded') {
      add('task-timeline', tid);
      add('hebi8-main');
      add('hebi8-line');
      add('bootstrap');
      continue;
    }
    if (kind === 'context.goal') {
      add('task-goals', tid);
      continue;
    }
  }
  return [...keys.values()];
}

export function applyApprovalEvent(qc: QueryClient, ev: EventRecord): void {
  if (!ev.taskId || !['approval.decided', 'approval.consumed', 'approval.expired'].includes(ev.kind)) return;
  const approvalId = strField(ev.payload, 'approvalId');
  if (!approvalId) return;
  const state = ApprovalStateValues.find((s) => s === (ev.payload.state ?? ev.payload.newState));
  if (!state) return;
  const option = strField(ev.payload, 'selectedOptionId');
  const existing = findCachedApproval(qc, ev.taskId, approvalId);
  if (!existing) return;
  const rawElicitation = ev.payload.elicitation;
  const elicitation =
    rawElicitation && typeof rawElicitation === 'object' && !Array.isArray(rawElicitation)
      ? (rawElicitation as typeof existing.elicitation)
      : undefined;
  applyAuthoritativeApproval(qc, {
    ...existing,
    taskId: existing.taskId || ev.taskId,
    state,
    selectedOptionId: option || existing.selectedOptionId,
    elicitation: elicitation ?? existing.elicitation,
  });
}

export function applyArmEvent(qc: QueryClient, ev: EventRecord): boolean {
  if (typeof ev.kind !== 'string' || !ev.kind.startsWith('arm.')) return false;
  void qc.invalidateQueries({ queryKey: ['machines'] });
  if (typeof window !== 'undefined') {
    window.dispatchEvent(new CustomEvent('orbit:arm-updated', { detail: ev }));
  }
  return true;
}

export function clearStoppingIfTerminalEvent(ev: EventRecord): void {
  if (!ev.taskId) return;
  const state = strField(ev.payload, 'state') || strField(ev.payload, 'newState');
  const evAttemptId = ev.attemptId || strField(ev.payload, 'attemptId');
  if (ev.kind === 'attempt.finished' || (ev.kind === 'attempt.state_changed' && isTerminalAttemptState(state))) {
    recordAttemptTerminated(evAttemptId);
    useWorkbenchStore.getState().setTaskStopping(ev.taskId, false, evAttemptId || undefined);
  } else if (ev.kind.startsWith('task.') && ev.kind !== 'task.child_updated' && isTerminalTaskState(state)) {
    useWorkbenchStore.getState().setTaskStopping(ev.taskId, false);
  }
}

export function batchInvalidations(queryClient: QueryClient) {
  const pending = new Map<string, unknown[]>();
  const maxSeqByKey = new Map<string, number>();
  let timer: number | undefined;
  const flushInternal = (): { flushedRoots: Set<string>; promises: Promise<unknown>[] } => {
    window.clearTimeout(timer);
    timer = undefined;
    const flushedRoots = new Set<string>();
    const promises: Promise<unknown>[] = [];
    for (const [serialized, queryKey] of pending.entries()) {
      if (queryKey.length > 1 && pending.has(JSON.stringify([queryKey[0]]))) continue;
      if (
        queryKey[0] === 'attempt-raw' &&
        typeof queryKey[1] === 'string' &&
        getAttemptRawSyncController(queryClient).isSettled(queryKey[1])
      ) {
        continue;
      }
      if (queryKey[0] === 'task-timeline' && queryKey.length === 2 && typeof queryKey[1] === 'string') {
        const reqSeq = maxSeqByKey.get(serialized) ?? 0;
        const cachedTl = reqSeq > 0 ? queryClient.getQueryData<TaskTimelineResponse>(queryKey) : undefined;
        if (typeof cachedTl?.snapshotSeq === 'number' && cachedTl.snapshotSeq >= reqSeq) continue;
      }
      // Only mark a root as fully flushed when the entire root family was invalidated (not a single child key).
      if (queryKey.length === 1 && typeof queryKey[0] === 'string') flushedRoots.add(queryKey[0]);
      promises.push(queryClient.invalidateQueries({ queryKey }, { cancelRefetch: queryKey[0] !== 'attempt-raw' }));
    }
    pending.clear();
    maxSeqByKey.clear();
    return { flushedRoots, promises };
  };
  const flush = (): Set<string> => flushInternal().flushedRoots;
  const flushWithPromises = () => flushInternal();
  const enqueue = (keys: unknown[][], targetSeq = 0) => {
    for (const key of keys) {
      if (key[0] === 'attempt-raw' && typeof key[1] === 'string') {
        getAttemptRawSyncController(queryClient).markNeedsCatchup(key[1], targetSeq);
      } else if (key[0] === 'task-timeline' && typeof key[1] === 'string' && targetSeq > 0) {
        noteTaskTimelineRequiredSeq(queryClient, key[1], targetSeq);
      }
      const serialized = JSON.stringify(key);
      pending.set(serialized, key);
      if (targetSeq > (maxSeqByKey.get(serialized) ?? 0)) {
        maxSeqByKey.set(serialized, targetSeq);
      }
    }
    if (pending.size && timer === undefined) timer = window.setTimeout(flush, 120);
  };
  return { enqueue, flush, flushWithPromises };
}
