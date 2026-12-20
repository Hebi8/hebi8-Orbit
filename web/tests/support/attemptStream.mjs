import { createRoot } from 'react-dom/client';
import { QueryClient } from '@tanstack/react-query';
import { afterEach, beforeEach, vi } from 'vitest';
import { api } from '../../src/lib/api';
import { forbidNetwork } from './noNetwork.mjs';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;
forbidNetwork();

// These observers mount alongside a conversation and are independent of raw streaming.
beforeEach(() => {
  vi.spyOn(api, 'getTaskGoals').mockResolvedValue({ goalTrail: [] });
  vi.spyOn(api, 'getHebi8Inbox').mockResolvedValue({ items: [], unreadCount: 0, maxEventSeq: 0 });
  vi.spyOn(api, 'markTasksSeen').mockResolvedValue({ seenTasks: {} });
});
afterEach(() => vi.restoreAllMocks());

export function streamView(queries = {}) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, ...queries } } });
  const host = document.createElement('div');
  return { client, host, root: createRoot(host) };
}

export function streamTimeline(fields) {
  return {
    deliveries: [], annotations: [], pendingInputs: [], approvals: [], sources: [], boardMembers: [], events: [],
    ...fields,
  };
}

export function streamAttempt(fields) {
  return {
    projectId: 'orbit', machineId: 'hub-node', adapter: 'agy', state: 'succeeded',
    triggerKind: fields.attemptNo === 1 ? 'initial' : 'followup',
    ...fields,
  };
}

export function streamMessage(fields) {
  return {
    streamId: fields.attemptId, actorKind: 'runner', actorId: 'hub-node',
    kind: 'acp.message_batch', visibility: 'raw_acp', createdAt: fields.seq,
    ...fields,
  };
}
