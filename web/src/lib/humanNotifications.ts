import type { EventRecord, TaskSummary } from '../generated/protocol';
import { workspaceKey } from '../preview/mode';
import { hasDesktopBridge, showDesktopNotification, type DesktopNotificationRequest } from './api';
import { PA_PROJECT_ID } from './format';
import { navigate, parseHash, paths } from './router';
import { useWorkbenchStore } from '../store/useWorkbenchStore';

export interface HumanNotifySnapshot {
  taskId: string;
  projectId?: string;
  title?: string;
  humanSubscribed: boolean;
  humanUnread: boolean;
  humanAckSeq?: number;
  humanNotifySeq: number;
  humanNotifyKind?: string;
  humanNotifySummary?: string;
  clearedActionSeq?: number;
}

export interface NativeNotificationHandle {
  onclick: ((ev: Event) => unknown) | null;
  close?: () => void;
}

export interface HumanNotificationDeps {
  storage?: Pick<Storage, 'getItem' | 'setItem'> | null;
  storageKey?: string;
  isDesktopEnabled: () => boolean;
  hasDesktopBridge?: () => boolean;
  showDesktopNotification?: (req: DesktopNotificationRequest) => Promise<boolean> | boolean;
  getActiveTaskIds: () => readonly string[];
  isViewingProject?: (projectId: string) => boolean;
  isDocumentHidden: () => boolean;
  hasDocumentFocus: () => boolean;
  navigateToTask: (taskId: string, projectId?: string) => void;
  focusWindow: () => void;
  createNativeNotification: (title: string, options: NotificationOptions) => NativeNotificationHandle | null;
}

const DEFAULT_STORAGE_KEY = 'orbit.humanNotifyMaxSeq.v1';
const MAX_STORED_TASKS = 400;

export function formatHumanNotifyBody(kind?: string, summary?: string): string {
  const clean = (summary ?? '').replace(/\s+/g, ' ').trim();
  switch (kind) {
    case 'action_required':
      return clean || '需要审批或确认';
    case 'failed':
      return clean || '本轮执行失败';
    case 'completed':
      return clean || '已完成本轮回复';
    case 'reply':
      return clean || '有新回复';
    default:
      return clean || '有新进展';
  }
}

export function parseHumanNotifyEvent(ev: EventRecord): HumanNotifySnapshot | null {
  if (ev.kind !== 'task.human_notify_updated') return null;
  const p = ev.payload ?? {};
  const taskId = typeof p.taskId === 'string' && p.taskId ? p.taskId : ev.taskId ?? '';
  if (!taskId) return null;
  const humanNotifySeq = typeof p.humanNotifySeq === 'number' && Number.isFinite(p.humanNotifySeq) ? p.humanNotifySeq : 0;
  const humanAckSeq = typeof p.humanAckSeq === 'number' && Number.isFinite(p.humanAckSeq) ? p.humanAckSeq : undefined;
  const clearedActionSeq =
    typeof p.clearedActionSeq === 'number' && Number.isFinite(p.clearedActionSeq) ? p.clearedActionSeq : undefined;
  return {
    taskId,
    projectId: typeof p.projectId === 'string' ? p.projectId : ev.projectId,
    title: typeof p.title === 'string' ? p.title : undefined,
    humanSubscribed: Boolean(p.humanSubscribed),
    humanUnread: Boolean(p.humanUnread),
    humanAckSeq,
    humanNotifySeq,
    humanNotifyKind: typeof p.humanNotifyKind === 'string' ? p.humanNotifyKind : '',
    humanNotifySummary: typeof p.humanNotifySummary === 'string' ? p.humanNotifySummary : '',
    clearedActionSeq,
  };
}

/**
 * Coalesces a chronological batch of WS/replay events into the final per-task notification
 * snapshots and filters out any `action_required` snapshot whose specific blocking approval was
 * expired, decided, or ended by `attempt.finished` later in the same batch (rolling back to an
 * earlier still-live approval or unread reply in the batch when one exists).
 */
export function collectEffectiveHumanNotifySnapshots(events: readonly EventRecord[]): {
  active: HumanNotifySnapshot[];
  suppressed: Array<{ taskId: string; seq: number }>;
} {
  const historyByTask = new Map<string, HumanNotifySnapshot[]>();
  const openApprovalsInBatch = new Map<string, Set<string>>();
  const approvalIdByReqSeq = new Map<string, string>();
  const settledSeqByApproval = new Map<string, number>();
  const latestApprovalReqSeq = new Map<string, number>();
  const latestApprovalSettledSeq = new Map<string, number>();
  const latestAttemptFinishedSeq = new Map<string, number>();

  for (const ev of events) {
    if (ev.kind === 'task.human_notify_updated') {
      const snap = parseHumanNotifyEvent(ev);
      if (snap) {
        let list = historyByTask.get(snap.taskId);
        if (!list) {
          list = [];
          historyByTask.set(snap.taskId, list);
        }
        list.push(snap);
      }
      continue;
    }
    const tid = ev.taskId ?? '';
    if (!tid) continue;
    const p = ev.payload ?? {};
    const approvalId = typeof p.approvalId === 'string' ? p.approvalId : '';
    if (ev.kind === 'approval.requested') {
      if (ev.seq > (latestApprovalReqSeq.get(tid) ?? 0)) {
        latestApprovalReqSeq.set(tid, ev.seq);
      }
      if (approvalId) {
        approvalIdByReqSeq.set(`${tid}:${ev.seq}`, approvalId);
        let set = openApprovalsInBatch.get(tid);
        if (!set) {
          set = new Set<string>();
          openApprovalsInBatch.set(tid, set);
        }
        set.add(approvalId);
      }
    } else if (ev.kind === 'approval.expired' || ev.kind === 'approval.decided') {
      if (ev.seq > (latestApprovalSettledSeq.get(tid) ?? 0)) {
        latestApprovalSettledSeq.set(tid, ev.seq);
      }
      if (approvalId) {
        openApprovalsInBatch.get(tid)?.delete(approvalId);
        const key = `${tid}:${approvalId}`;
        if (ev.seq > (settledSeqByApproval.get(key) ?? 0)) {
          settledSeqByApproval.set(key, ev.seq);
        }
      }
    } else if (ev.kind === 'attempt.finished') {
      if (ev.seq > (latestAttemptFinishedSeq.get(tid) ?? 0)) {
        latestAttemptFinishedSeq.set(tid, ev.seq);
      }
      openApprovalsInBatch.delete(tid);
    }
  }

  const isActionSnapshotRetired = (snap: HumanNotifySnapshot): boolean => {
    if (!snap.humanUnread || snap.humanNotifyKind !== 'action_required') return false;
    const reqSeq = latestApprovalReqSeq.get(snap.taskId) ?? 0;
    const settledSeq = latestApprovalSettledSeq.get(snap.taskId) ?? 0;
    const finishedSeq = latestAttemptFinishedSeq.get(snap.taskId) ?? 0;
    if (finishedSeq > snap.humanNotifySeq && finishedSeq > reqSeq) {
      return true;
    }
    const approvalId = approvalIdByReqSeq.get(`${snap.taskId}:${snap.humanNotifySeq}`);
    if (approvalId) {
      const aprSettledSeq = settledSeqByApproval.get(`${snap.taskId}:${approvalId}`) ?? 0;
      if (aprSettledSeq > snap.humanNotifySeq) {
        return true;
      }
      return false;
    }
    const stillOpenCount = openApprovalsInBatch.get(snap.taskId)?.size ?? 0;
    return settledSeq > snap.humanNotifySeq && settledSeq > reqSeq && stillOpenCount === 0;
  };

  const active: HumanNotifySnapshot[] = [];
  const suppressed: Array<{ taskId: string; seq: number }> = [];
  for (const [taskId, history] of historyByTask) {
    const latest = history[history.length - 1];
    if (!latest) continue;
    if (!isActionSnapshotRetired(latest)) {
      active.push(latest);
      continue;
    }
    const ackFloor = latest.humanAckSeq ?? 0;
    let fallback: HumanNotifySnapshot | undefined;
    for (let i = history.length - 2; i >= 0; i--) {
      const cand = history[i];
      if (!cand.humanSubscribed || !cand.humanUnread || cand.humanNotifySeq <= ackFloor) {
        break;
      }
      if (!isActionSnapshotRetired(cand)) {
        fallback = cand;
        break;
      }
    }
    if (fallback) {
      active.push(fallback);
    } else if (latest.humanNotifySeq > 0) {
      suppressed.push({ taskId, seq: latest.humanNotifySeq });
    }
  }
  return { active, suppressed };
}

function readStoredMaxSeqs(
  storage: Pick<Storage, 'getItem' | 'setItem'> | null | undefined,
  key: string,
): Map<string, number> {
  const map = new Map<string, number>();
  if (!storage) return map;
  try {
    const raw = storage.getItem(key);
    if (!raw) return map;
    const parsed = JSON.parse(raw) as unknown;
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return map;
    for (const [k, v] of Object.entries(parsed as Record<string, unknown>)) {
      if (typeof v === 'number' && Number.isFinite(v) && v > 0) {
        map.set(k, Math.trunc(v));
      }
    }
  } catch {
    // ignore storage errors
  }
  return map;
}

function writeStoredMaxSeqs(
  storage: Pick<Storage, 'getItem' | 'setItem'> | null | undefined,
  key: string,
  map: Map<string, number>,
) {
  if (!storage) return;
  try {
    while (map.size > MAX_STORED_TASKS) {
      const oldest = map.keys().next().value;
      if (oldest === undefined) break;
      map.delete(oldest);
    }
    const obj: Record<string, number> = {};
    for (const [k, v] of map.entries()) obj[k] = v;
    storage.setItem(key, JSON.stringify(obj));
  } catch {
    // ignore storage quota errors
  }
}

export function createHumanNotificationDispatcher(deps: HumanNotificationDeps) {
  const storageKey = deps.storageKey ?? DEFAULT_STORAGE_KEY;
  let hydrated = false;
  let seeded = false;
  let baselineHubSeq = 0;
  let notifiedSeqByTask = new Map<string, number>();

  const ensureHydrated = () => {
    if (hydrated) return;
    hydrated = true;
    notifiedSeqByTask = readStoredMaxSeqs(deps.storage, storageKey);
  };

  const recordSeq = (taskId: string, seq: number) => {
    if (!taskId || !Number.isFinite(seq) || seq <= 0) return;
    ensureHydrated();
    const prev = notifiedSeqByTask.get(taskId) ?? 0;
    if (seq <= prev) return;
    notifiedSeqByTask.delete(taskId);
    notifiedSeqByTask.set(taskId, Math.trunc(seq));
    writeStoredMaxSeqs(deps.storage, storageKey, notifiedSeqByTask);
  };

  const seedBaseline = (
    snapshotSeq: number,
    tasks?: ReadonlyArray<Pick<TaskSummary, 'taskId' | 'humanNotifySeq'>>,
  ) => {
    ensureHydrated();
    seeded = true;
    if (Number.isFinite(snapshotSeq) && snapshotSeq > baselineHubSeq) {
      baselineHubSeq = Math.trunc(snapshotSeq);
    }
    if (tasks) {
      for (const t of tasks) {
        if (t.taskId && typeof t.humanNotifySeq === 'number' && t.humanNotifySeq > 0) {
          recordSeq(t.taskId, t.humanNotifySeq);
        }
      }
    }
  };

  const observe = (snap: HumanNotifySnapshot): { notified: boolean } => {
    ensureHydrated();
    if (!snap.taskId) return { notified: false };
    const seq = Number.isFinite(snap.humanNotifySeq) ? Math.trunc(snap.humanNotifySeq) : 0;

    // When a task is acknowledged or muted, record its current watermark silently so stale caches never alert later.
    if (!snap.humanSubscribed || !snap.humanUnread || seq <= 0) {
      if (seq > 0 && !snap.humanUnread) {
        recordSeq(snap.taskId, seq);
      }
      return { notified: false };
    }

    // Never fire notifications for pre-bootstrap historical watermarks.
    if (!seeded || seq <= baselineHubSeq) {
      recordSeq(snap.taskId, seq);
      return { notified: false };
    }

    const prevNotified = notifiedSeqByTask.get(snap.taskId) ?? 0;
    if (seq <= prevNotified) {
      return { notified: false };
    }

    recordSeq(snap.taskId, seq);

    const activeIds = deps.getActiveTaskIds();
    const isViewingTask =
      activeIds.includes(snap.taskId) ||
      Boolean(snap.projectId && deps.isViewingProject?.(snap.projectId));
    const hidden = deps.isDocumentHidden();
    const focused = deps.hasDocumentFocus();
    const title = snap.title?.trim() || snap.taskId;
    const body = formatHumanNotifyBody(snap.humanNotifyKind, snap.humanNotifySummary);
    const tag = `orbit-task-${snap.taskId}`;

    if ((isViewingTask && !hidden && focused) || !deps.isDesktopEnabled()) {
      return { notified: false };
    }

    const fireWebNotification = (): boolean => {
      const handle = deps.createNativeNotification(title, { body, tag });
      if (!handle) return false;
      handle.onclick = () => {
        deps.focusWindow();
        deps.navigateToTask(snap.taskId, snap.projectId);
        handle.close?.();
      };
      return true;
    };

    if (deps.hasDesktopBridge?.() && deps.showDesktopNotification) {
      try {
        const res = deps.showDesktopNotification({
          id: tag,
          taskId: snap.taskId,
          projectId: snap.projectId,
          title,
          body,
        });
        if (typeof res === 'boolean') {
          return { notified: res ? true : fireWebNotification() };
        }
        void res.then(
          (ok) => {
            if (!ok) fireWebNotification();
          },
          () => {
            fireWebNotification();
          },
        );
        return { notified: true };
      } catch {
        return { notified: fireWebNotification() };
      }
    }

    return { notified: fireWebNotification() };
  };

  const observeTaskSnapshots = (
    tasks: ReadonlyArray<
      Pick<
        TaskSummary,
        'taskId' | 'projectId' | 'title' | 'humanSubscribed' | 'humanUnread' | 'humanNotifySeq' | 'humanNotifyKind' | 'humanNotifySummary'
      >
    >,
  ) => {
    for (const t of tasks) {
      observe({
        taskId: t.taskId,
        projectId: t.projectId,
        title: t.title,
        humanSubscribed: Boolean(t.humanSubscribed),
        humanUnread: Boolean(t.humanUnread),
        humanNotifySeq: t.humanNotifySeq ?? 0,
        humanNotifyKind: t.humanNotifyKind,
        humanNotifySummary: t.humanNotifySummary,
      });
    }
  };

  const reset = () => {
    hydrated = false;
    seeded = false;
    baselineHubSeq = 0;
    notifiedSeqByTask = new Map<string, number>();
  };

  return {
    seedBaseline,
    observe,
    observeTaskSnapshots,
    markNotified: recordSeq,
    reset,
    getBaselineHubSeq: () => baselineHubSeq,
    getNotifiedSeq: (taskId: string) => {
      ensureHydrated();
      return notifiedSeqByTask.get(taskId) ?? 0;
    },
  };
}

function browserSessionStorage(): Pick<Storage, 'getItem' | 'setItem'> | null {
  try {
    return typeof sessionStorage !== 'undefined' ? sessionStorage : null;
  } catch {
    return null;
  }
}

export const humanNotifications = createHumanNotificationDispatcher({
  get storage() {
    return browserSessionStorage();
  },
  storageKey: workspaceKey(DEFAULT_STORAGE_KEY),
  isDesktopEnabled: () => useWorkbenchStore.getState().desktopNotificationsEnabled,
  hasDesktopBridge: () => hasDesktopBridge(),
  showDesktopNotification: (req) => showDesktopNotification(req),
  getActiveTaskIds: () => {
    if (typeof window === 'undefined') return [];
    const route = parseHash(window.location.hash);
    if (route.name === 'session') {
      return route.childId ? [route.taskId, route.childId] : [route.taskId];
    }
    if (route.name === 'pa') {
      const ids: string[] = [];
      if (route.threadId) ids.push(route.threadId);
      if (route.childId) ids.push(route.childId);
      return ids;
    }
    return [];
  },
  isViewingProject: (projectId) => {
    if (typeof window === 'undefined' || projectId !== PA_PROJECT_ID) return false;
    const route = parseHash(window.location.hash);
    return route.name === 'pa' && !route.childId && !route.threadId;
  },
  isDocumentHidden: () => (typeof document !== 'undefined' ? document.hidden : false),
  hasDocumentFocus: () =>
    typeof document !== 'undefined' && typeof document.hasFocus === 'function' ? document.hasFocus() : true,
  navigateToTask: (taskId, projectId) =>
    navigate(projectId === PA_PROJECT_ID ? paths.pa() : paths.session(taskId)),
  focusWindow: () => {
    if (typeof window !== 'undefined' && typeof window.focus === 'function') {
      try {
        window.focus();
      } catch {
        // ignore focus restriction
      }
    }
  },
  createNativeNotification: (title, options) => {
    if (typeof Notification === 'undefined' || Notification.permission !== 'granted') {
      return null;
    }
    try {
      return new Notification(title, options);
    } catch {
      return null;
    }
  },
});
