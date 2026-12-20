import type { WebTask, WebTaskList, WebTaskPreview, WebTaskRequest } from '../generated/protocol';

const now = Date.now();
const tasks: WebTaskList = {
  machines: ['studio', 'notebook'],
  tasks: [
    {
      id: 'preview-1',
      origin: 'studio',
      machineId: 'studio',
      prompt: '核对星图里的图例，给出一份修订清单。',
      inject: true,
      policy: 'manual',
      phase: 'waiting',
      version: 1,
      createdAt: now - 85000,
      updatedAt: now,
      events: [
        { id: 's', kind: 'step', text: '已读取本次任务的说明', at: now - 82000 },
        { id: 'p', kind: 'permission', text: '读取公开样例图例', at: now },
      ],
      card: { id: 'sample', text: '读取公开样例图例', actionable: true, auto: true },
      archive: 'sent',
      fixture: true,
      bound: true,
    },
  ],
};
export function listWebTasks(): WebTaskList {
  return structuredClone(tasks);
}
export function simulate(q: WebTaskRequest): WebTask | WebTaskPreview {
  if (q.op === 'preview')
    return {
      ticket: crypto.randomUUID(),
      machineId: q.machineId!,
      scope: 'workspace:general',
      characters: q.inject ? 1460 : 0,
      rev: 71,
      accountHint: 'demo',
      archive: true,
      reviewer: true,
      fixture: true,
    };
  if (q.op === 'start') {
    const t: WebTask = {
      id: q.id!,
      origin: q.machineId!,
      machineId: q.machineId!,
      prompt: q.prompt!,
      inject: !!q.inject,
      policy: q.policy!,
      phase: 'waiting',
      version: 1,
      createdAt: Date.now(),
      updatedAt: Date.now(),
      events: [],
      archive: 'pending',
      fixture: true,
      bound: true,
      card: { id: 'demo', text: '读取公开样例图例', actionable: true, auto: true },
    };
    tasks.tasks.unshift(t);
    return structuredClone(t);
  }
  const task = tasks.tasks.find((t) => t.id === q.id);
  if (!task || task.version !== q.version) throw new Error('状态已更新');
  if (q.op === 'move') {
    task.machineId = q.machineId!;
    task.policy = 'manual';
  }
  if (q.op === 'mode') task.policy = q.policy!;
  if (q.op === 'pause') task.phase = 'paused';
  if (q.op === 'resume') task.phase = 'waiting';
  if (q.op === 'allow' || q.op === 'deny') {
    task.phase = 'completed';
    task.card = null;
    task.archive = 'sent';
    task.answer = q.op === 'allow' ? '样例图例已核对。' : '已拒绝，未执行。';
  }
  task.version++;
  task.updatedAt = Date.now();
  return structuredClone(task);
}
