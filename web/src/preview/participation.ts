import type {
  BusAlertView,
  Hebi8InboxAckRequest,
  Hebi8InboxItem,
  Hebi8InboxResponse,
  TaskTimelineResponse,
} from '../generated/protocol';
import { ApiError } from '../lib/api';

export function previewParticipation(timelines: Map<string, TaskTimelineResponse>) {
  const events: { taskId: string; seq: number; summary: string }[] = [];
  const watermarks = new Map<string, number>();
  let prefix = 0;
  let getOpenAlerts: () => BusAlertView[] = () => [];

  const activeTask = (taskId: string) => {
    const task = timelines.get(taskId)?.task;
    return task && !task.archivedAt && !task.parentTaskId && task.projectId !== '_pa' && Boolean(task.humanSubscribed)
      ? task
      : undefined;
  };
  const observe = (taskId: string, summary: string) => {
    if (!activeTask(taskId)) return;
    events.push({ taskId, summary, seq: 170 + events.length });
  };

  // Seed top-level subscribed sessions only (unsubscribed child `cache` is excluded):
  // `context` starts as recent read; `tides`, `lunar`, `field` start unread.
  observe('context', '主干 CI 回归已通过，可继续下一步验证。');
  observe('tides', '采样点已核对，等待确认写入汇总表。');
  observe('lunar', '漫游设计稿和阅读笔记已交付。');
  observe('field', '沿岸观测手记与潮位数据已整理完成。');
  watermarks.set('context', 170);
  prefix = 1;

  function setAlertsSource(source: () => BusAlertView[]) {
    getOpenAlerts = source;
  }

  function snapshot(includeRead = false): Hebi8InboxResponse {
    const latest = new Map(events.map((e) => [e.taskId, e]));
    const unread: Hebi8InboxItem[] = [];
    const read: Hebi8InboxItem[] = [];
    for (const { taskId, seq, summary } of latest.values()) {
      const task = activeTask(taskId);
      if (!task) continue;
      const hebi8AckSeq = watermarks.get(taskId) ?? 0;
      const item: Hebi8InboxItem = {
        taskId,
        projectId: task.projectId,
        title: task.title,
        state: task.state,
        isChild: false,
        latestDeliveryId: task.latestDeliveryId,
        lastSummary: summary,
        lastEventSeq: seq,
        lastHumanAt: task.createdAt,
        hebi8AckSeq,
      };
      if (seq > hebi8AckSeq) unread.push(item);
      else if (includeRead) read.push(item);
    }
    const rank = (i: Hebi8InboxItem) => ['waiting_approval', 'waiting_resource', 'failed'].includes(i.state) ? 0
      : i.state === 'in_review' ? (i.latestDeliveryId ? 1 : 2) : 3;
    unread.sort((a, b) => rank(a) - rank(b) || b.lastEventSeq - a.lastEventSeq);
    read.sort((a, b) => b.lastEventSeq - a.lastEventSeq || b.lastHumanAt - a.lastHumanAt);
    const items = includeRead ? [...unread, ...read.slice(0, 30)] : unread;
    const alerts = getOpenAlerts().filter((a) => a.open);
    return {
      items,
      ...(alerts.length > 0 ? { alerts } : {}),
      unreadCount: unread.length,
      maxEventSeq: Math.max(0, ...items.map((i) => i.lastEventSeq)),
    };
  }

  function ack({ taskIds, upToSeq, all }: Hebi8InboxAckRequest) {
    if (!all && !taskIds?.length && !upToSeq) throw new ApiError(400, 'ERR_INVALID_INPUT', '缺少已阅范围');
    let ackedCount = 0;
    for (const item of snapshot(false).items) {
      if (taskIds?.length && !taskIds.includes(item.taskId)) continue;
      const next = Math.min(item.lastEventSeq, upToSeq || item.lastEventSeq);
      if (next <= item.hebi8AckSeq) continue;
      watermarks.set(item.taskId, next);
      ackedCount++;
    }
    const maxAcked = Math.max(0, ...[...watermarks].filter(([id]) => activeTask(id)).map(([, seq]) => seq));
    const limit = taskIds?.length ? maxAcked : Math.max(maxAcked, upToSeq || events.at(-1)?.seq || 0);
    // Only an ACK advances the subscription. Restoring a task cannot rewind it.
    while (prefix < events.length) {
      const { taskId, seq } = events[prefix];
      if (seq > limit || (activeTask(taskId) && seq > (watermarks.get(taskId) ?? 0))) break;
      prefix++;
    }
    return { ackedCount, upToSeq: limit, unreadCount: snapshot(false).unreadCount };
  }

  function mirror() {
    return { cursor_seq: 42 + prefix, unread: events.length - prefix };
  }

  return { snapshot, observe, ack, mirror, setAlertsSource };
}
