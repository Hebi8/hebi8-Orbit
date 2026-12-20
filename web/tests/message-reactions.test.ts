import assert from 'node:assert/strict';
import test from 'node:test';
import type { EventRecord } from '../src/generated/protocol.ts';
import { aggregateReactions, buildSegments } from '../src/lib/segments.ts';
import { makeRawEvent } from './support/rawEvent.ts';

test('buildSegments separates mid-turn bus_say into independent chronological busReply deduplicated by eventId and tracks merged prose chunk eventIds', () => {
  const events: EventRecord[] = [
    makeRawEvent(3, 'evt_bus_1', 'acp.message_batch', {
      text: '中途先报个进度：索引已扫完。\n\n',
      source: 'bus_say',
      replyTo: 'msg_ref_42',
    }),
    makeRawEvent(1, 'evt_th_1', 'acp.thought_batch', { text: '先检查工作树与协议边界。' }),
    makeRawEvent(2, 'evt_tc_1', 'acp.tool_call', {
      toolCallId: 'tc_1',
      name: 'read',
      title: 'internal/hub/server.go',
      status: 'completed',
    }),
    makeRawEvent(3, 'evt_bus_1', 'acp.message_batch', {
      text: '中途先报个进度：索引已扫完。\n\n',
      source: 'bus_say',
      replyTo: 'msg_ref_42',
    }),
    makeRawEvent(4, 'evt_tc_2', 'acp.tool_call', {
      toolCallId: 'tc_2',
      name: 'edit',
      title: 'internal/hub/bus_handlers.go',
      status: 'completed',
    }),
    makeRawEvent(5, 'evt_prose_a', 'acp.message_batch', { text: '第一段正式回复。' }),
    makeRawEvent(6, 'evt_prose_b', 'acp.message_batch', { text: '补充结论。' }),
    makeRawEvent(7, 'evt_bus_2', 'acp.message_batch', {
      text: '第二条中途插话。\n\n',
      source: 'bus_say',
    }),
    makeRawEvent(8, 'evt_prose_c', 'acp.message_batch', { text: '收尾段落。' }),
  ];

  const segs = buildSegments(events);
  assert.deepEqual(
    segs.map((s) => s.kind),
    ['work', 'busReply', 'work', 'msg', 'busReply', 'msg'],
  );

  const allTools = segs
    .filter((s): s is Extract<(typeof segs)[number], { kind: 'work' }> => s.kind === 'work')
    .flatMap((s) => s.items.filter((i) => i.kind === 'tool'));
  assert.equal(allTools.length, 2);

  const b1 = segs[1];
  assert.equal(b1.kind, 'busReply');
  assert.equal(b1.eventId, 'evt_bus_1');
  assert.equal(b1.replyTo, 'msg_ref_42');
  assert.equal(b1.text, '中途先报个进度：索引已扫完。');

  const m1 = segs[3];
  assert.equal(m1.kind, 'msg');
  assert.equal(m1.targetId, 'evt_prose_a');
  assert.deepEqual(m1.eventIds, ['evt_prose_a', 'evt_prose_b']);
  assert.equal(m1.text, '第一段正式回复。补充结论。');

  const m2 = segs[5];
  assert.equal(m2.kind, 'msg');
  assert.equal(m2.targetId, 'evt_prose_c');
  assert.deepEqual(m2.eventIds, ['evt_prose_c']);
  assert.equal(m2.text, '收尾段落。');
});

test('aggregateReactions tracks latest (targetId, sender, emoji) state by seq including human undo and agent reverse reaction', () => {
  const mkReact = (seq: number, payload: Record<string, unknown>): EventRecord => ({
    seq,
    eventId: `ev_r_${seq}`,
    streamId: 'task:tsk_1',
    projectId: 'orbit',
    taskId: 'tsk_1',
    actorKind: payload.sender === 'agent' ? 'agent' : 'human',
    actorId: 'owner',
    kind: 'bus.reaction',
    visibility: 'timeline',
    payload,
    createdAt: 1000 + seq,
  });

  const map = aggregateReactions([
    mkReact(10, { targetId: 'evt_1', emoji: '👍', active: true, sender: 'human', actionId: 'a1' }),
    mkReact(12, { targetId: 'evt_1', emoji: '👀', active: true, sender: 'agent', replyToMsgId: 'm1' }),
    mkReact(9, { targetId: 'evt_1', emoji: '👍', active: false, sender: 'human', actionId: 'a0_older_seq' }),
    mkReact(15, { targetId: 'evt_1', emoji: '❌', active: true, sender: 'human', actionId: 'a2' }),
    mkReact(18, { targetId: 'evt_1', emoji: '❌', active: false, sender: 'human', actionId: 'a3_undo' }),
  ]);

  const summary = map.get('evt_1');
  assert.ok(summary);
  assert.deepEqual(summary.humanActive, ['👍']);
  assert.deepEqual(summary.agentActive, ['👀']);
});
