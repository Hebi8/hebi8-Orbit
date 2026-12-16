import type { Hebi8InboxAckRequest, Hebi8InboxItem, Hebi8InboxResponse, TaskTimelineResponse } from '../generated/protocol';
import { ApiError } from '../lib/api';

export function previewParticipation(timelines: Map<string, TaskTimelineResponse>) {
  const events: { taskId: string; seq: number; summary: string }[] = [];
  const watermarks = new Map<string, number>();
  let prefix = 0;
  const activeTask = (taskId: string) => {
    const task = timelines.get(taskId)?.task;
    return task && !task.archivedAt && task.projectId !== '_pa' ? task : undefined;
  };
  const observe = (taskId: string, summary: string) => {
    events.push({ taskId, summary, seq: 170 + events.length });
  };
  observe('cache', '完成第一轮缓存回读。');
  observe('tides', '采样点已核对，等待确认写入汇总表。');
  observe('lunar', '漫游设计稿和阅读笔记已交付。');
  observe('cache', '两次读取命中同一份图片，等待交叉审查。');

  function snapshot(): Hebi8InboxResponse {
    const latest = new Map(events.map((e) => [e.taskId, e]));
    const items: Hebi8InboxItem[] = [];
    for (const { taskId, seq, summary } of latest.values()) {
      const task = activeTask(taskId);
      const hebi8AckSeq = watermarks.get(taskId) ?? 0;
      if (!task || seq <= hebi8AckSeq) continue;
      items.push({
        taskId, projectId: task.projectId, title: task.title, state: task.state,
        isChild: !!task.parentTaskId, parentTaskId: task.parentTaskId, latestDeliveryId: task.latestDeliveryId,
        lastSummary: summary, lastEventSeq: seq, lastHumanAt: task.createdAt, hebi8AckSeq,
      });
    }
    const rank = (i: Hebi8InboxItem) => ['waiting_approval', 'waiting_resource', 'failed'].includes(i.state) ? 0
      : i.state === 'in_review' ? (i.latestDeliveryId ? 1 : 2) : 3;
    items.sort((a, b) => rank(a) - rank(b) || b.lastEventSeq - a.lastEventSeq);
    return { items, unreadCount: items.length, maxEventSeq: Math.max(0, ...items.map((i) => i.lastEventSeq)) };
  }

  function ack({ taskIds, upToSeq, all }: Hebi8InboxAckRequest) {
    if (!all && !taskIds?.length && !upToSeq) throw new ApiError(400, 'ERR_INVALID_INPUT', '缺少已阅范围');
    let ackedCount = 0;
    for (const item of snapshot().items) {
      if (taskIds?.length && !taskIds.includes(item.taskId)) continue;
      const next = Math.min(item.lastEventSeq, upToSeq || item.lastEventSeq);
      if (next <= item.hebi8AckSeq) continue;
      watermarks.set(item.taskId, next);
      ackedCount++;
    }
    const maxAcked = Math.max(0, ...[...watermarks].filter(([id]) => activeTask(id)).map(([, seq]) => seq));
    const limit = taskIds?.length ? maxAcked : Math.max(maxAcked, upToSeq || events.at(-1)!.seq);
    // Only an ACK advances the subscription. Restoring a task cannot rewind it.
    while (prefix < events.length) {
      const { taskId, seq } = events[prefix];
      if (seq > limit || (activeTask(taskId) && seq > (watermarks.get(taskId) ?? 0))) break;
      prefix++;
    }
    return { ackedCount, upToSeq: limit, unreadCount: snapshot().unreadCount };
  }

  function mirror() {
    return { cursor_seq: 42 + prefix, unread: events.length - prefix };
  }

  return { snapshot, observe, ack, mirror };
}
