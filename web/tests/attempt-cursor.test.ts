import assert from 'node:assert/strict';
import { test } from 'vitest';
import { QueryClient } from '@tanstack/react-query';
import React from 'react';
import type { EventRecord } from '../src/generated/protocol.ts';
import {
  bindAttemptRawSyncToQueryClient,
  createAttemptRawSyncController,
  createAttemptWatchRegistry,
  isStreamableRawACPEvent,
  mergeAttemptRawEvents,
} from '../src/lib/attemptStream.ts';
import { buildSegments } from '../src/lib/segments.ts';

function makeEvent(overrides: Partial<EventRecord> & { seq: number; kind: EventRecord['kind'] }): EventRecord {
  return {
    eventId: `evt_${overrides.seq}`,
    streamId: 'task:tsk_1',
    projectId: 'proj-1',
    taskId: 'tsk_1',
    attemptId: 'att_1',
    actorKind: 'agent',
    actorId: 'agy',
    visibility: 'raw_acp',
    payload: {},
    createdAt: 1000 + overrides.seq,
    ...overrides,
  };
}

test('attemptStream resets httpCursor on React Query cache GC/removal or clear and recovers full history upon reopen', async () => {
  const qc = new QueryClient();
  const bound = bindAttemptRawSyncToQueryClient(qc);

  const serverEvents: EventRecord[] = [];
  for (let s = 1; s <= 101; s++) {
    serverEvents.push(makeEvent({ seq: s, attemptId: 'att_gc', kind: 'acp.message_batch', payload: { text: `m${s}` } }));
  }
  const requestedAfterSeqs: number[] = [];
  const fetchPage = async (_id: string, afterSeq: number, limit: number) => {
    requestedAfterSeqs.push(afterSeq);
    return { events: serverEvents.filter((e) => e.seq > afterSeq).slice(0, limit) };
  };

  // 1. Initial load fetches 1..101 and stores in real QueryClient cache; httpCursor advances to 101
  const initial = await qc.fetchQuery({
    queryKey: ['attempt-raw', 'att_gc'],
    queryFn: async () => (await bound.fetchAndMergePass('att_gc', fetchPage)).merged,
  });
  assert.equal(initial.length, 101);
  assert.equal(bound.controller.getState('att_gc').httpCursor, 101);
  assert.equal(bound.controller.isCaughtUp('att_gc'), true);

  // 2. Simulate 5-minute React Query GC eviction (`removeQueries` emits queryCache `removed` event!)
  qc.removeQueries({ queryKey: ['attempt-raw', 'att_gc'], exact: true });
  assert.equal(qc.getQueryData(['attempt-raw', 'att_gc']), undefined);
  assert.equal(bound.controller.getState('att_gc').httpCursor, 0, 'GC removal MUST reset httpCursor to 0');
  assert.equal(bound.controller.isCaughtUp('att_gc'), false, 'GC removal MUST reset caughtUp to false');

  // 3. Even if a live WS frame seq=102 lands right after reopen BEFORE HTTP runs, httpCursor is already 0!
  const wsEv102 = makeEvent({ seq: 102, attemptId: 'att_gc', kind: 'acp.message_batch', payload: { text: 'live102' } });
  serverEvents.push(wsEv102);
  qc.setQueryData<EventRecord[]>(['attempt-raw', 'att_gc'], (prev) => mergeAttemptRawEvents(prev, [wsEv102]));

  requestedAfterSeqs.length = 0;
  const reopened = await qc.fetchQuery({
    queryKey: ['attempt-raw', 'att_gc'],
    staleTime: 0,
    queryFn: async () => (await bound.fetchAndMergePass('att_gc', fetchPage)).merged,
  });
  assert.deepEqual(requestedAfterSeqs, [0], 'reopen after GC MUST refetch from afterSeq=0');
  assert.equal(reopened.length, 102);
  assert.equal(reopened[0].seq, 1);
  assert.equal(reopened[101].seq, 102);

  // 4. Also verify `resetQueries` (sets cached data to `undefined` WITHOUT emitting `removed`) triggers full re-read from 0!
  await qc.resetQueries({ queryKey: ['attempt-raw', 'att_gc'], exact: true });
  assert.equal(qc.getQueryData(['attempt-raw', 'att_gc']), undefined);
  requestedAfterSeqs.length = 0;
  const afterClear = await qc.fetchQuery({
    queryKey: ['attempt-raw', 'att_gc'],
    staleTime: 0,
    queryFn: async () => (await bound.fetchAndMergePass('att_gc', fetchPage)).merged,
  });
  assert.deepEqual(requestedAfterSeqs, [0], 'undefined cache data MUST reset httpCursor and refetch from 0');
  assert.equal(afterClear.length, 102);

  bound.unsubscribe();
  qc.clear();
});

test('attemptStream closes HTTP=100 / gap=101 / WS=102 window via independent httpCursor and recovers >10,005 frames without drops', async () => {
  // Part A: Gap scenario (HTTP=100, 101 committed in gap, WS pushes 102, watch_ack triggers catchup from httpCursor=100)
  const serverEventsA: EventRecord[] = [
    makeEvent({ seq: 100, kind: 'acp.message_batch', payload: { text: 'a' } }),
  ];
  const ctrlA = createAttemptRawSyncController();
  let cacheA: EventRecord[] | undefined;

  // 1. Initial HTTP pass reads seq=100 -> httpCursor = 100
  const pass1A = await ctrlA.fetchNextPass('att_gap', async (_id, afterSeq, limit) => ({
    events: serverEventsA.filter((e) => e.seq > afterSeq).slice(0, limit),
  }));
  cacheA = mergeAttemptRawEvents(cacheA, pass1A.fetched);
  assert.equal(pass1A.httpCursor, 100);
  assert.equal(pass1A.needsMore, false);
  assert.equal(ctrlA.isCaughtUp('att_gap'), true);

  // 2. Gap event 101 commits before watch took effect; live WS pushes 102 into cache (does NOT advance httpCursor!)
  const ev101 = makeEvent({ seq: 101, kind: 'acp.message_batch', payload: { text: 'b' } });
  const ev102 = makeEvent({ seq: 102, kind: 'acp.message_batch', payload: { text: 'c' } });
  serverEventsA.push(ev101, ev102);
  cacheA = mergeAttemptRawEvents(cacheA, [ev102]);
  assert.deepEqual(
    cacheA.map((e) => e.seq),
    [100, 102],
  );
  assert.equal(ctrlA.getState('att_gap').httpCursor, 100, 'WS push MUST NOT advance httpCursor');

  // 3. watch_ack(seq=101) arrives -> marks catchup needed -> next HTTP pass starts from httpCursor=100 and recovers 101!
  ctrlA.markNeedsCatchup('att_gap', 101);
  assert.equal(ctrlA.isCaughtUp('att_gap'), false);
  const requestedAfterSeqs: number[] = [];
  const pass2A = await ctrlA.fetchNextPass('att_gap', async (_id, afterSeq, limit) => {
    requestedAfterSeqs.push(afterSeq);
    return { events: serverEventsA.filter((e) => e.seq > afterSeq).slice(0, limit) };
  });
  cacheA = mergeAttemptRawEvents(cacheA, pass2A.fetched);
  assert.deepEqual(requestedAfterSeqs, [100]);
  assert.deepEqual(
    cacheA.map((e) => e.seq),
    [100, 101, 102],
  );
  assert.equal(pass2A.httpCursor, 102);
  assert.equal(ctrlA.isCaughtUp('att_gap'), true);

  // Part B: Mid-flight watch_ack arriving while Pass 1 is awaiting HTTP MUST keep needsMore=true
  const ctrlMid = createAttemptRawSyncController();
  const midPass1 = await ctrlMid.fetchNextPass('att_mid', async () => {
    ctrlMid.markNeedsCatchup('att_mid', 250);
    return { events: [makeEvent({ seq: 200, kind: 'acp.message_batch', payload: { text: 'p1' } })] };
  });
  assert.equal(midPass1.needsMore, true);
  assert.equal(ctrlMid.isCaughtUp('att_mid'), false);

  // Part C: Super-long >10,005-frame attempt (>20 pages * 500) + concurrent high-seq WS frame 10006
  const totalHistorical = 10_005;
  const wsTailEvent = makeEvent({ seq: 10_006, kind: 'acp.message_batch', payload: { text: 'tail' } });
  const ctrlLong = createAttemptRawSyncController();
  let cacheLong: EventRecord[] | undefined = mergeAttemptRawEvents(undefined, [wsTailEvent]);

  const fetchLongPage = async (_id: string, afterSeq: number, limit: number) => {
    const start = afterSeq + 1;
    const end = Math.min(totalHistorical, afterSeq + limit);
    const evs: EventRecord[] = [];
    for (let s = start; s <= end; s++) {
      evs.push(makeEvent({ seq: s, kind: 'acp.message_batch', payload: { text: 'x' } }));
    }
    return { events: evs };
  };

  // Pass 1 hits 20-page budget (1..10000) -> MUST NOT mark caughtUp, MUST return needsMore=true!
  const p1 = await ctrlLong.fetchNextPass('att_long', fetchLongPage, { pageSize: 500, maxPages: 20 });
  cacheLong = mergeAttemptRawEvents(cacheLong, p1.fetched);
  assert.equal(p1.fetched.length, 10_000);
  assert.equal(p1.httpCursor, 10_000);
  assert.equal(p1.needsMore, true);
  assert.equal(ctrlLong.isCaughtUp('att_long'), false);

  // Pass 2 continues from httpCursor=10000 (NOT wsTailEvent.seq=10006!) -> reads 10001..10005 (short page) -> caughtUp=true!
  const p2 = await ctrlLong.fetchNextPass('att_long', fetchLongPage, { pageSize: 500, maxPages: 20 });
  cacheLong = mergeAttemptRawEvents(cacheLong, p2.fetched);
  assert.equal(p2.fetched.length, 5);
  assert.equal(p2.httpCursor, 10_005);
  assert.equal(p2.needsMore, false);
  assert.equal(ctrlLong.isCaughtUp('att_long'), true);
  assert.equal(cacheLong.length, 10_006);
  for (let i = 0; i < cacheLong.length; i++) {
    assert.equal(cacheLong[i].seq, i + 1, `missing or out-of-order frame at index ${i}`);
  }
});

test('attemptStream deduplicates events, tracks ref-counted watch sets, and builds segments with tool_call_update', () => {
  const e1 = makeEvent({ seq: 10, kind: 'acp.message_batch', payload: { text: 'Hello ' } });
  const e2 = makeEvent({ seq: 11, kind: 'acp.message_batch', payload: { text: 'world' } });
  const e3 = makeEvent({ seq: 12, kind: 'acp.tool_call', payload: { toolCallId: 'tc1', name: 'read', status: 'in_progress' } });
  const e4 = makeEvent({ seq: 13, kind: 'acp.tool_call_update', payload: { toolCallId: 'tc1', status: 'completed' } });

  assert.equal(isStreamableRawACPEvent(e1), true);
  assert.equal(isStreamableRawACPEvent(e4), true);
  assert.equal(isStreamableRawACPEvent(makeEvent({ seq: 14, kind: 'acp.usage' })), false);

  const m1 = mergeAttemptRawEvents(undefined, [e1, e2]);
  const dup = mergeAttemptRawEvents(m1, [e2]);
  assert.equal(dup, m1);

  const m2 = mergeAttemptRawEvents(m1, [e4, e3, e1]);
  assert.deepEqual(
    m2.map((e) => e.seq),
    [10, 11, 12, 13],
  );

  const segs = buildSegments(m2);
  assert.equal(segs.length, 2);
  if (segs[0].kind === 'msg') assert.equal(segs[0].text, 'Hello world');
  if (segs[1].kind === 'work') {
    assert.equal(segs[1].items.length, 1);
    const item = segs[1].items[0];
    if (item.kind === 'tool') assert.equal(item.step.status, 'completed');
  }

  const reg = createAttemptWatchRegistry();
  const observed: string[][] = [];
  const unsub = reg.subscribe((ids) => observed.push(ids));
  const rel1 = reg.retain('att_a');
  const rel2 = reg.retain('att_a');
  const rel3 = reg.retain('att_b');
  rel1();
  rel2();
  rel3();
  assert.deepEqual(reg.getIds(), ['att_a', 'att_b']);
  reg.forget('att_a');
  reg.forget('att_b');
  unsub();

  assert.deepEqual(observed, [['att_a'], ['att_a', 'att_b'], ['att_b'], []]);
});
