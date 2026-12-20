import type { EventRecord } from '../../src/generated/protocol.ts';

export function makeRawEvent(
  seq: number,
  eventId: string,
  kind: EventRecord['kind'],
  payload: Record<string, unknown>,
  createdAt = 1_700_000_000_000 + seq * 1000,
): EventRecord {
  return {
    seq,
    eventId,
    streamId: 'task:tsk_session',
    projectId: '_pa',
    taskId: 'tsk_session',
    attemptId: 'att_1',
    actorKind: 'agent',
    actorId: 'agy',
    kind,
    visibility: 'raw_acp',
    payload,
    createdAt,
  };
}
