import type { ChildTaskView, InboxItemView, TaskSummary } from '../../src/generated/protocol.ts';

export function makeTask(overrides: Partial<TaskSummary> & { taskId: string }): TaskSummary {
  return {
    projectId: 'proj-1',
    title: overrides.taskId,
    goal: 'goal',
    requiredCapability: 'primary-dev',
    preferredAdapter: 'agy',
    state: 'done',
    openAnnotationCount: 0,
    deliveryCount: 0,
    queuedInputCount: 0,
    workerCount: 0,
    version: 1,
    readyVersion: 1,
    createdBy: 'human',
    createdAt: 1000,
    updatedAt: 1000,
    ...overrides,
  };
}

export function makeChild(overrides: Partial<ChildTaskView> & { taskId: string; parentTaskId: string }): ChildTaskView {
  return {
    projectId: 'proj-1',
    title: overrides.taskId,
    goal: 'child goal',
    state: 'in_review',
    deliveryCount: 0,
    attemptCount: 1,
    openApprovalCount: 0,
    version: 1,
    readyVersion: 1,
    createdAt: 1000,
    updatedAt: 1000,
    ...overrides,
  };
}

export function makeInbox(overrides: Partial<InboxItemView> & { inboxId: string; taskId: string }): InboxItemView {
  return {
    projectId: 'proj-1',
    readyVersion: 1,
    category: 'delivery_review',
    refId: 'dlv_1',
    title: 'Review ready',
    summary: '',
    priority: 1,
    state: 'open',
    createdAt: 1500,
    updatedAt: 1500,
    ...overrides,
  };
}
