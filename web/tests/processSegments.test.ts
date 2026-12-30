import assert from 'node:assert/strict';
import { test } from 'vitest';
import type { EventRecord } from '../src/generated/protocol.ts';
import {
  buildSegments,
  extractFallbackToolLocation,
  groupReadSteps,
  inferToolStepKind,
  isSilentTurnCloseText,
  mergeTurnSegmentEvents,
  projectTurnMessages,
  resolveToolStepLocations,
  selectTurnReply,
  shouldForceDetailSurface,
} from '../src/lib/segments.ts';
import { cleanWakeupPrompt } from '../src/lib/wakeup.ts';
import { latestThoughtParagraph, thoughtExcerpt, thoughtParagraphs, validThoughtParagraph } from '../src/lib/thoughtPreview.ts';

function ev(seq: number, kind: string, payload: Record<string, unknown> = {}): EventRecord {
  return { seq, eventId: `e${seq}`, streamId: 's', actorKind: 'agent', actorId: 'a', kind: kind as EventRecord['kind'], visibility: 'raw_acp', payload, createdAt: seq * 1000 };
}

test('agy starter and blank paragraphs are removed, latest valid streaming thought stays stable', () => {
  assert.deepEqual(thoughtParagraphs("I'm thinking through how to approach this.\n\n\nFirst line\nsecond line\n\n  \nLast paragraph"), ['First line\nsecond line', 'Last paragraph']);
  assert.equal(validThoughtParagraph('**Unclosed heading'), null);
  assert.equal(latestThoughtParagraph("First thought\n\nI'm thinking through how to approach this.\n\n**Unclosed heading"), 'First thought');
  assert.equal(latestThoughtParagraph('One line\nsecond line'), 'One line\nsecond line');
  assert.equal(latestThoughtParagraph('**Heading**\n[details](https://example.com/doc)'), 'Heading\ndetails');
  assert.equal(thoughtExcerpt('**Heading\nmore prose'), 'Heading');
});

test('prose stays in chronological position and tool updates keep original step position', () => {
  const segs = buildSegments([
    ev(7, 'acp.tool_call_update', { toolCallId: 't1', status: 'failed' }),
    ev(1, 'acp.thought_batch', { text: 'First thought\n\n\nSecond thought' }),
    ev(2, 'acp.tool_call', { toolCallId: 't1', name: 'read', title: 'a.txt', status: 'in_progress' }),
    ev(3, 'acp.message_batch', { text: 'Progress note' }),
    ev(4, 'acp.thought_batch', { text: "I'm thinking through how to approach this.\n\nAfter note" }),
    ev(5, 'acp.tool_call', { toolCallId: 't2', name: 'read', title: 'b.txt', status: 'completed' }),
    ev(6, 'acp.message_batch', { text: 'Final prose' }),
  ]);
  assert.deepEqual(segs.map((s) => s.kind), ['work', 'msg', 'work', 'msg']);
  if (segs[0].kind === 'work') {
    assert.deepEqual(segs[0].items.map((s) => s.kind), ['thought', 'thought', 'tool']);
    assert.equal(segs[0].items[2].kind === 'tool' && segs[0].items[2].step.status, 'failed');
  }
  assert.equal(segs[1].kind === 'msg' && segs[1].text, 'Progress note');
});

test('completed adjacent reads cluster; a thought or running read breaks cluster', () => {
  const segs = buildSegments([
    ev(1, 'acp.tool_call', { toolCallId: 'r1', name: 'read', title: 'a', status: 'completed' }),
    ev(2, 'acp.tool_call', { toolCallId: 'r2', name: 'read', title: 'b', status: 'completed' }),
    ev(3, 'acp.thought_batch', { text: 'Then decide' }),
    ev(4, 'acp.tool_call', { toolCallId: 'r3', name: 'read', title: 'c', status: 'in_progress' }),
  ]);
  if (segs[0].kind !== 'work') throw Error('missing work');
  assert.deepEqual(groupReadSteps(segs[0].items).map((row) => row.kind), ['read_group', 'thought', 'tool']);
});

test('compact events become quiet chronological segments', () => {
  const segs = buildSegments([
    ev(1, 'acp.message_batch', { text: 'Before' }),
    ev(2, 'acp.compact_done', { status: 'completed', summary: 'Reduced', usedBefore: 120000, usedAfter: 28000 }),
  ]);
  assert.deepEqual(segs.map((s) => s.kind), ['msg', 'compact']);
  if (segs[1].kind === 'compact') assert.deepEqual([segs[1].status, segs[1].usedBefore, segs[1].usedAfter], ['completed', 120000, 28000]);
});

test('partial agy starter keeps a stable live work key and whitespace prose does not split it', () => {
  const first = ev(1, 'acp.thought_batch', { text: "I'm thinking through how to approach thi" });
  const second = ev(2, 'acp.thought_batch', { text: 's.' });
  const third = ev(3, 'acp.message_batch', { text: '  \n' });
  const fourth = ev(4, 'acp.thought_batch', { text: '\n\nReal thought' });
  for (const events of [[first], [first, second], [first, second, third], [first, second, third, fourth]]) {
    const segs = buildSegments(events);
    assert.deepEqual(segs.map((seg) => seg.kind), ['work']);
    assert.equal(segs[0].key, 'w1');
  }
  const seg = buildSegments([first, second, third, fourth])[0];
  if (seg.kind === 'work') assert.deepEqual(seg.items.map((item) => item.kind === 'thought' && item.text), ['Real thought']);
});

test('mergeTurnSegmentEvents uses O(1) fast-path when empty and Set dedupes timeline compact markers', () => {
  const raw = [
    ev(1, 'acp.message_batch', { text: 'Before' }),
    ev(2, 'acp.message_batch', { text: 'After' }),
  ];
  const unrelatedTl: EventRecord[] = [
    { ...ev(3, 'attempt.started'), visibility: 'timeline', attemptId: 'att-1' },
    { ...ev(4, 'acp.compact_done', { status: 'completed' }), visibility: 'timeline', attemptId: 'att-other' },
  ];
  // Fast-path returns exact same array reference when no matching timeline events exist.
  const fast = mergeTurnSegmentEvents(raw, unrelatedTl, 'att-1');
  assert.equal(fast, raw);

  const matchingTl: EventRecord[] = [
    { ...ev(2, 'acp.compact_done', { status: 'completed', summary: 'Dup seq' }), visibility: 'timeline', attemptId: 'att-1' },
    { ...ev(5, 'acp.compact_done', { status: 'completed', summary: 'Compacted' }), visibility: 'timeline', attemptId: 'att-1' },
  ];
  const merged = mergeTurnSegmentEvents(raw, matchingTl, 'att-1');
  assert.deepEqual(merged.map((e) => [e.seq, e.kind]), [
    [1, 'acp.message_batch'],
    [2, 'acp.message_batch'],
    [5, 'acp.compact_done'],
  ]);
});

test('in-turn corrections keep their position between streamed assistant chunks', () => {
  const events = [
    ev(8, 'acp.message_batch', { text: 'Updated reply' }),
    ev(5, 'acp.message_batch', { text: 'Progress' }),
  ];
  const correction = { seq: 7, inputId: 'input-7', attemptId: 'a1', createdAt: 6000, body: 'Use the new draft' };
  const segs = buildSegments(events, [correction]);
  assert.deepEqual(segs.map((s) => s.kind), ['msg', 'input', 'msg']);
  assert.deepEqual(segs[1], { kind: 'input', key: 'input-input-7', input: correction });
});

test('stable message IDs separate adjacent updates and the Hub anchor beats partial history', () => {
  const segs = buildSegments([
    ev(1, 'acp.message_batch', { messageId: 'progress', text: 'Checking' }),
    ev(2, 'acp.message_batch', { messageId: 'answer', text: 'Final ' }),
    ev(3, 'acp.message_batch', { messageId: 'answer', text: 'text' }),
  ]);
  assert.equal(segs.length, 2);
  assert.equal(segs[1].kind === 'msg' && segs[1].text, 'Final text');
  assert.equal(selectTurnReply(segs, false), segs[1]);
  assert.equal(selectTurnReply(segs, true), undefined);
  assert.equal(selectTurnReply(segs, false, 'unloaded'), undefined);
  assert.equal(selectTurnReply(segs, false, 'e2'), segs[1]);
});

test('continuations inherit the phase of a progress message and never become the answer', () => {
  const segs = buildSegments([
    ev(1, 'acp.message_batch', { messageId: 'answer', text: 'All checks passed.' }),
    ev(2, 'acp.message_batch', { messageId: 'note', text: 'Preparing ', phase: 'commentary' }),
    ev(3, 'acp.message_batch', { messageId: 'note', text: 'the log' }),
  ]);
  assert.equal(segs.length, 2);
  assert.equal(selectTurnReply(segs, false), segs[0]);
  assert.equal(selectTurnReply(segs, false, 'e1'), segs[0]);
});

test('unified Say ownership folds trailing raw ACP prose and Done. identically across normal and Hebi8, while preserving historical non-sentinel anchors', () => {
  // 0. Strict silent-close sentinel bounds: only trimmed case-insensitive "done" / "done.".
  for (const s of ['Done.', 'done', '  DONE. \n']) {
    assert.equal(isSilentTurnCloseText(s), true, `expected sentinel: ${s}`);
  }
  for (const s of ['OK', 'Yes', '0', 'Done with phase 1.']) {
    assert.equal(isSilentTurnCloseText(s), false, `must not swallow short real reply: ${s}`);
  }

  // 1. Pre-Say prose must NOT preempt a subsequent bus_say.
  const onlySay = buildSegments([
    ev(1, 'acp.message_batch', { text: 'Let me inspect the files.' }),
    ev(2, 'acp.message_batch', { source: 'bus_say', text: 'Done and verified.' }),
  ]);
  const r1 = selectTurnReply(onlySay, false);
  assert.equal(r1, onlySay[1]);
  for (const isPA of [false, true]) {
    const v1 = projectTurnMessages(onlySay, r1, false, { isPA });
    assert.deepEqual(v1.map((s) => s.kind), ['work', 'busReply']);
  }

  // 2. Non-final bus_say yields to concluding post-work native Detail (live and terminal) across normal and Hebi8,
  //    while work boundaries and in-epoch edit_of clear pre-tool/pre-edit chatter so Done. falls back to Say.
  const sayThenNativeDetail = buildSegments([
    ev(1, 'acp.message_batch', { source: 'bus_say', text: 'Checking logs now.' }),
    ev(2, 'acp.message_batch', { text: 'Pre-tool chatter.' }),
    ev(3, 'acp.tool_call', { toolCallId: 'tc_det', name: 'read', title: 'app.log', status: 'completed' }),
    ev(4, 'acp.message_batch', { messageId: 'detail-out', text: '## Comparison\n| A | B |\n| - | - |' }),
  ]);
  for (const isPA of [false, true]) {
    assert.equal(selectTurnReply(sayThenNativeDetail, true), undefined);
    assert.equal(selectTurnReply(sayThenNativeDetail, false), sayThenNativeDetail[3]);
    for (const live of [true, false]) {
      const v = projectTurnMessages(sayThenNativeDetail, selectTurnReply(sayThenNativeDetail, live), live, { isPA });
      assert.deepEqual(v.map((s) => s.kind), ['busReply', 'work', 'work', 'msg']);
    }
  }
  const sayWorkDone = buildSegments([
    ev(1, 'acp.message_batch', { source: 'bus_say', text: 'Checking logs now.' }),
    ev(2, 'acp.message_batch', { text: 'Running command.' }),
    ev(3, 'acp.tool_call', { toolCallId: 'tc_w', name: 'shell', title: 'go test', status: 'completed' }),
    ev(4, 'acp.message_batch', { messageId: 'tail-done', text: 'Done.' }),
  ]);
  assert.equal(selectTurnReply(sayWorkDone, false), sayWorkDone[0]);
  assert.deepEqual(
    projectTurnMessages(sayWorkDone, selectTurnReply(sayWorkDone, false), false, { isPA: false }).map((s) => s.kind),
    ['busReply', 'work', 'work', 'work'],
  );

  // 3. Historical Done. leak turn (persisted replyEventId pointing to "Done.") recovers bus_say anchor and folds Done.
  const leakedDone = buildSegments([
    ev(1, 'acp.message_batch', { source: 'bus_say', text: 'Silent edit completed.' }),
    ev(2, 'acp.message_batch', { text: 'Done.', phase: 'final_answer' }),
  ]);
  const recovered = selectTurnReply(leakedDone, false, 'e2');
  assert.equal(recovered, leakedDone[0]);
  assert.deepEqual(projectTurnMessages(leakedDone, recovered, false, { isPA: false }).map((s) => s.kind), ['busReply', 'work']);

  // Done.-only turn (zero bus_say) produces undefined reply and folds Done. even with replyEventId.
  const doneOnly = buildSegments([ev(1, 'acp.message_batch', { text: 'Done.' })]);
  assert.equal(selectTurnReply(doneOnly, false), undefined);
  assert.equal(selectTurnReply(doneOnly, false, 'e1'), undefined);
  for (const live of [true, false]) {
    assert.deepEqual(projectTurnMessages(doneOnly, undefined, live, { isPA: false }).map((s) => s.kind), ['work']);
  }

  // 4. Legacy pre-unification turn with explicit persisted non-sentinel replyEventId remains intact.
  const legacyProseAnchor = buildSegments([
    ev(1, 'acp.message_batch', { source: 'bus_say', text: 'Comparison table is below.' }),
    ev(2, 'acp.message_batch', { text: '| A | B |\n| - | - |', phase: 'final_answer' }),
  ]);
  const rLegacy = selectTurnReply(legacyProseAnchor, false, 'e2');
  assert.equal(rLegacy, legacyProseAnchor[1]);
  assert.deepEqual(projectTurnMessages(legacyProseAnchor, rLegacy, false, { isPA: false }).map((s) => s.kind), ['busReply', 'msg']);

  // 5. bus_say(end=true) beats trailing model epilogue in both live and terminal modes.
  const finalSay = buildSegments([
    ev(1, 'acp.message_batch', { source: 'bus_say', phase: 'final_answer', text: 'All green.' }),
    ev(2, 'acp.message_batch', { text: 'I have notified the user.' }),
  ]);
  for (const live of [true, false]) {
    const r3 = selectTurnReply(finalSay, live);
    assert.equal(r3, finalSay[0]);
    const v3 = projectTurnMessages(finalSay, r3, live, { isPA: false });
    assert.deepEqual(v3.map((s) => s.kind), ['busReply', 'work']);
  }
});

test('mid-turn human input starts a fresh reply epoch and falls back only when nothing follows', () => {
  const input = { seq: 3, inputId: 'inp-1', attemptId: 'a1', createdAt: 3000, body: 'Also check dark mode' };
  const noPostReply = buildSegments(
    [ev(1, 'acp.message_batch', { source: 'bus_say', phase: 'final_answer', text: 'Initial wrap-up' })],
    [input],
  );
  // While live right after input, pre-input finalSay must NOT suppress new streaming drafts.
  assert.equal(selectTurnReply(noPostReply, true), undefined);
  // On completion with no post-input reply, fall back to pre-input candidate.
  assert.equal(selectTurnReply(noPostReply, false), noPostReply[0]);

  const withPostReply = buildSegments(
    [
      ev(1, 'acp.message_batch', { source: 'bus_say', phase: 'final_answer', text: 'Initial wrap-up' }),
      ev(4, 'acp.message_batch', { text: 'Dark mode verified too.' }),
    ],
    [input],
  );
  assert.equal(selectTurnReply(withPostReply, false), withPostReply[2]);
  const vLive = projectTurnMessages(withPostReply, selectTurnReply(withPostReply, true), true, { isPA: false });
  assert.deepEqual(vLive.map((s) => s.kind), ['busReply', 'input', 'msg']);

  // Cross-human-input editOf targeting a pre-input bubble (target.seq < epochStartSeq, e.g. ~~strikethrough~~ correction)
  // updates the original bubble in place and refreshes fallback, but MUST NOT claim the post-input epoch or fold post-input replies.
  for (const editPhase of [undefined, 'final_answer'] as const) {
    const crossEdit = buildSegments(
      [
        ev(1, 'acp.message_batch', { source: 'bus_say', text: 'Initial wrap-up' }),
        ev(4, 'acp.message_batch', {
          source: 'bus_say',
          editOf: 'e1',
          text: '~~Initial wrap-up~~ Corrected earlier note',
          ...(editPhase ? { phase: editPhase } : {}),
        }),
        ev(5, 'acp.message_batch', { text: 'Post-input reply for dark mode.', phase: 'final_answer' }),
      ],
      [input],
    );
    assert.deepEqual(crossEdit.map((s) => s.kind), ['busReply', 'input', 'msg']);
    assert.equal(crossEdit[0].kind === 'busReply' && crossEdit[0].eventId, 'e1');
    assert.equal(crossEdit[0].kind === 'busReply' && crossEdit[0].text, '~~Initial wrap-up~~ Corrected earlier note');
    for (const isPA of [false, true]) {
      for (const live of [true, false]) {
        const reply = selectTurnReply(crossEdit, live);
        assert.equal(reply, crossEdit[2], `phase=${editPhase} isPA=${isPA} live=${live}`);
        const projected = projectTurnMessages(crossEdit, reply, live, { isPA });
        assert.deepEqual(projected.map((s) => s.kind), ['busReply', 'input', 'msg']);
      }
    }
  }

  // Cross-input editOf with plain post-input streaming prose (no phase) also keeps prose visible when live=true and wins when live=false,
  // while falling back to the edited pre-input bubble ONLY if zero post-input reply exists on terminal completion.
  const crossEditStreamingProse = buildSegments(
    [
      ev(1, 'acp.message_batch', { source: 'bus_say', text: 'Earlier note' }),
      ev(4, 'acp.message_batch', { source: 'bus_say', editOf: 'e1', text: '~~Earlier note~~ Fixed note' }),
      ev(5, 'acp.message_batch', { text: 'Streaming new answer after input' }),
    ],
    [input],
  );
  assert.equal(selectTurnReply(crossEditStreamingProse, true), undefined);
  assert.equal(selectTurnReply(crossEditStreamingProse, false), crossEditStreamingProse[2]);
  assert.deepEqual(
    projectTurnMessages(crossEditStreamingProse, undefined, true, { isPA: false }).map((s) => s.kind),
    ['busReply', 'input', 'msg'],
  );

  const crossEditNoPostProse = buildSegments(
    [
      ev(1, 'acp.message_batch', { source: 'bus_say', text: 'Earlier note' }),
      ev(4, 'acp.message_batch', { source: 'bus_say', editOf: 'e1', text: '~~Earlier note~~ Fixed note' }),
    ],
    [input],
  );
  assert.equal(selectTurnReply(crossEditNoPostProse, true), undefined);
  assert.equal(selectTurnReply(crossEditNoPostProse, false), crossEditNoPostProse[0]);

  // Cross-input editOf arriving BETWEEN consecutive streamed chunks of the same post-input reply MUST NOT
  // split the reply into separate msg segments (which would fold the first chunk into work).
  const crossEditMidStream = buildSegments(
    [
      ev(1, 'acp.message_batch', { source: 'bus_say', text: 'Earlier note' }),
      ev(4, 'acp.message_batch', { messageId: 'post-1', text: 'Part one, ' }),
      ev(5, 'acp.message_batch', { source: 'bus_say', editOf: 'e1', text: '~~Earlier note~~ Corrected earlier note' }),
      ev(6, 'acp.message_batch', { messageId: 'post-1', text: 'part two.' }),
    ],
    [input],
  );
  assert.deepEqual(crossEditMidStream.map((s) => s.kind), ['busReply', 'input', 'msg']);
  if (crossEditMidStream[2].kind !== 'msg') throw Error('expected merged post-input msg');
  assert.equal(crossEditMidStream[2].text, 'Part one, part two.');
  assert.deepEqual(crossEditMidStream[2].eventIds, ['e4', 'e6']);
  assert.equal(selectTurnReply(crossEditMidStream, false), crossEditMidStream[2]);
  for (const live of [true, false]) {
    const projected = projectTurnMessages(crossEditMidStream, selectTurnReply(crossEditMidStream, live), live, { isPA: false });
    assert.deepEqual(projected.map((s) => s.kind), ['busReply', 'input', 'msg']);
  }

  // Same-epoch editOf with end=true targeting a post-input busReply folds trailing epilogue prose.
  const sameEpochPostInputEdit = buildSegments(
    [
      ev(1, 'acp.message_batch', { source: 'bus_say', text: 'Pre-input note' }),
      ev(4, 'acp.message_batch', { source: 'bus_say', text: 'Post-input draft' }),
      ev(5, 'acp.message_batch', { source: 'bus_say', editOf: 'e4', phase: 'final_answer', text: 'Post-input revised' }),
      ev(6, 'acp.message_batch', { text: 'Trailing raw ACP epilogue.' }),
    ],
    [input],
  );
  assert.equal(selectTurnReply(sameEpochPostInputEdit, false), sameEpochPostInputEdit[2]);
  assert.deepEqual(
    projectTurnMessages(sameEpochPostInputEdit, selectTurnReply(sameEpochPostInputEdit, false), false, { isPA: false }).map((s) => s.kind),
    ['busReply', 'input', 'busReply', 'work'],
  );

  // Subsequent second human input without another edit/bus_say opens a fresh epoch where real prose wins again;
  // without an in-epoch bus_say, a native reply followed by trailing work (e.g. bus_read / h8s_record) stays visible
  // across both live and terminal modes, whereas an in-epoch bus_say causes subsequent work to fold pre-tool chatter.
  const input2 = { seq: 6, inputId: 'inp-2', attemptId: 'a1', createdAt: 6000, body: 'Also check light mode' };
  const secondEpochAfterEdit = buildSegments(
    [
      ev(1, 'acp.message_batch', { source: 'bus_say', text: 'Initial wrap-up' }),
      ev(4, 'acp.message_batch', { source: 'bus_say', editOf: 'e1', text: '~~Initial~~ Corrected', phase: 'final_answer' }),
      ev(5, 'acp.message_batch', { text: 'Intermediate prose before second input.' }),
      ev(7, 'acp.message_batch', { text: 'Light mode verified too.' }),
    ],
    [input, input2],
  );
  assert.equal(selectTurnReply(secondEpochAfterEdit, false), secondEpochAfterEdit[4]);
  assert.deepEqual(
    projectTurnMessages(secondEpochAfterEdit, selectTurnReply(secondEpochAfterEdit, false), false, { isPA: false }).map((s) => s.kind),
    ['busReply', 'input', 'msg', 'input', 'msg'],
  );
  assert.deepEqual(
    projectTurnMessages(secondEpochAfterEdit, selectTurnReply(secondEpochAfterEdit, true), true, { isPA: false }).map((s) => s.kind),
    ['busReply', 'input', 'msg', 'input', 'msg'],
  );

  const input2AfterTool = { seq: 7, inputId: 'inp-2-tool', attemptId: 'a1', createdAt: 7000, body: 'Also check light mode' };
  const secondEpochTrailingWorkPreserved = buildSegments(
    [
      ev(1, 'acp.message_batch', { source: 'bus_say', text: 'Initial wrap-up' }),
      ev(4, 'acp.message_batch', { source: 'bus_say', editOf: 'e1', text: '~~Initial~~ Corrected', phase: 'final_answer' }),
      ev(5, 'acp.message_batch', { text: 'Formal epoch 1 reply before bus_read standby.' }),
      ev(6, 'acp.tool_call', { toolCallId: 'tc_mid', name: 'bus_read', title: 'bus_read', status: 'completed' }),
      ev(8, 'acp.message_batch', { text: 'Light mode verified too.' }),
    ],
    [input, input2AfterTool],
  );
  assert.equal(selectTurnReply(secondEpochTrailingWorkPreserved, false), secondEpochTrailingWorkPreserved[5]);
  for (const live of [false, true]) {
    assert.deepEqual(
      projectTurnMessages(secondEpochTrailingWorkPreserved, selectTurnReply(secondEpochTrailingWorkPreserved, live), live, { isPA: false }).map((s) => s.kind),
      ['busReply', 'input', 'msg', 'work', 'input', 'msg'],
    );
  }

  const input2AfterSayWork = { seq: 8, inputId: 'inp-2-say-tool', attemptId: 'a1', createdAt: 8000, body: 'Also check light mode' };
  const secondEpochInEpochSayPreToolFold = buildSegments(
    [
      ev(1, 'acp.message_batch', { source: 'bus_say', text: 'Initial wrap-up' }),
      ev(4, 'acp.message_batch', { source: 'bus_say', text: 'Checking theme now.' }),
      ev(5, 'acp.message_batch', { text: 'Pre-tool transition note after in-epoch Say.' }),
      ev(6, 'acp.tool_call', { toolCallId: 'tc_mid_say', name: 'read', title: 'theme.css', status: 'completed' }),
      ev(9, 'acp.message_batch', { text: 'Light mode verified too.' }),
    ],
    [input, input2AfterSayWork],
  );
  for (const live of [false, true]) {
    assert.deepEqual(
      projectTurnMessages(secondEpochInEpochSayPreToolFold, selectTurnReply(secondEpochInEpochSayPreToolFold, live), live, { isPA: false }).map((s) => s.kind),
      ['busReply', 'input', 'busReply', 'work', 'work', 'input', 'msg'],
    );
  }

  // Voice interrupt (interrupted=true) on a pre-input bubble after input must NOT claim the post-input epoch.
  const interruptedCrossInput = buildSegments(
    [
      ev(1, 'acp.message_batch', { source: 'bus_say', phase: 'final_answer', text: 'Long spoken bubble' }),
      ev(4, 'acp.message_batch', { source: 'bus_say', editOf: 'e1', phase: 'final_answer', interrupted: true, text: 'Long spoken…' }),
      ev(5, 'acp.message_batch', { text: 'New answer after barge-in.' }),
    ],
    [input],
  );
  assert.equal(selectTurnReply(interruptedCrossInput, false), interruptedCrossInput[2]);
  assert.deepEqual(
    projectTurnMessages(interruptedCrossInput, selectTurnReply(interruptedCrossInput, false), false, { isPA: false }).map((s) => s.kind),
    ['busReply', 'input', 'msg'],
  );

  // Cross-attempt edits (with or without final_answer) targeting a pre-input bubble update it in place without hijacking
  // Attempt A's settled post-input prose answer.
  for (const extra of [{}, { phase: 'final_answer' }]) {
    const crossAttempt = buildSegments(
      [
        ev(1, 'acp.message_batch', { source: 'bus_say', text: 'Attempt A initial note' }),
        ev(4, 'acp.message_batch', { text: 'Attempt A post-input prose answer.' }),
        ev(8, 'acp.message_batch', { source: 'bus_say', editOf: 'e1', editedByAttemptId: 'att_b', text: 'Attempt B revision', ...extra }),
      ],
      [input],
    );
    assert.equal(crossAttempt[0].kind === 'busReply' && crossAttempt[0].text, 'Attempt B revision');
    assert.equal(selectTurnReply(crossAttempt, false), crossAttempt[2]);
    assert.deepEqual(
      projectTurnMessages(crossAttempt, selectTurnReply(crossAttempt, false), false, { isPA: false }).map((s) => s.kind),
      ['busReply', 'input', 'msg'],
    );
  }
});

test('Hebi8 projection shares unified Say + Detail flow, folds silent wakeup epilogues, and folds post-end=true epilogues', () => {
  // Silent non-human wakeup with zero bus_say folds internal epilogue into work.
  const silent = buildSegments([
    ev(1, 'acp.thought_batch', { text: 'CI still queued' }),
    ev(2, 'acp.message_batch', { text: 'No updates yet, staying silent.' }),
  ]);
  const vSilent = projectTurnMessages(silent, selectTurnReply(silent, false), false, { isPA: true, isNonHumanWakeup: true });
  assert.deepEqual(vSilent.map((s) => s.kind), ['work', 'work']);

  // bus_say(end=true) folds trailing epilogue prose in Hebi8.
  const paWithSay = buildSegments([
    ev(1, 'acp.message_batch', { source: 'bus_say', phase: 'final_answer', text: 'Quick update' }),
    ev(2, 'acp.message_batch', { text: 'Internal echo' }),
  ]);
  const vSay = projectTurnMessages(paWithSay, selectTurnReply(paWithSay, false), false, { isPA: true, isNonHumanWakeup: false });
  assert.deepEqual(vSay.map((s) => s.kind), ['busReply', 'work']);

  // Human turn without bus_say keeps the native Detail reply visible.
  const humanFallback = buildSegments([ev(1, 'acp.message_batch', { text: 'Direct fallback answer' })]);
  const rFallback = selectTurnReply(humanFallback, false);
  const vFallback = projectTurnMessages(humanFallback, rFallback, false, { isPA: true, isNonHumanWakeup: false });
  assert.deepEqual(vFallback.map((s) => s.kind), ['msg']);
});

test('cleanWakeupPrompt strips real Hub Subscribed feed alerts header and Direct messages boilerplate', () => {
  const feed = cleanWakeupPrompt(
    '[Bus Wakeup · feed_alert]\n\nSubscribed feed alerts:\n- [orbit-ci][high] deploy-red on main — Check pipeline logs (https://ci.example/1)',
  );
  assert.equal(feed.summary, '[orbit-ci][high] deploy-red on main — Check pipeline logs (https://ci.example/1)');
  assert.equal(feed.bodyMd.includes('Subscribed feed alerts:'), false);

  const dm = cleanWakeupPrompt(
    '[Bus Wakeup · direct_message] [URGENT]\n\nDirect messages:\n- from task:tsk_peer [urgent] (msg_id=msg_42): Review migration script',
  );
  assert.equal(dm.summary, 'Review migration script');
  assert.equal(dm.bodyMd.includes('msg_id='), false);
});

test('bus_say editOf updates an existing bubble in place, deduplicates replays, and anchors orphan edits on editOf', () => {
  const rev2 = ev(4, 'acp.message_batch', {
    source: 'bus_say',
    editOf: 'e1',
    text: 'Revised answer with details\n\n',
    replyTo: 'inp_9',
    phase: 'final_answer',
  });
  const segs = buildSegments([
    ev(1, 'acp.message_batch', { source: 'bus_say', text: 'Checking now...' }),
    ev(2, 'acp.tool_call', { toolCallId: 'tc_1', name: 'read', title: 'status.json', status: 'completed' }),
    rev2,
    { ...rev2, seq: 5 }, // exact eventId replay must be deduplicated
    ev(6, 'acp.message_batch', { source: 'bus_say', editOf: 'e1', text: 'Final polished answer' }),
  ]);

  assert.deepEqual(segs.map((s) => s.kind), ['busReply', 'work']);
  const first = segs[0];
  if (first.kind !== 'busReply') throw Error('expected busReply');
  assert.equal(first.eventId, 'e1');
  assert.equal(first.key, 'br-e1');
  assert.equal(first.createdAt, 1000);
  assert.equal(first.editedAt, 6000);
  assert.equal(first.text, 'Final polished answer');
  assert.equal(first.replyTo, 'inp_9');
  assert.equal(first.phase, 'final_answer');
  assert.equal(selectTurnReply(segs, false, 'e1'), first);

  // Orphan editOf (original event absent) anchors on editOf and chained edits update it in place.
  const orphanSegs = buildSegments([
    ev(10, 'acp.message_batch', { source: 'bus_say', editOf: 'evt_orig_missing', text: 'First orphan edit' }),
    ev(11, 'acp.message_batch', { source: 'bus_say', editOf: 'evt_orig_missing', text: 'Second chained edit' }),
  ]);
  assert.equal(orphanSegs.length, 1);
  if (orphanSegs[0].kind !== 'busReply') throw Error('expected busReply');
  assert.equal(orphanSegs[0].eventId, 'evt_orig_missing');
  assert.equal(orphanSegs[0].text, 'Second chained edit');
  assert.equal(orphanSegs[0].createdAt, 10000);
  assert.equal(orphanSegs[0].editedAt, 11000);
});

test('bus_say detail: multi-detail mid-turn never folds on end=true, detail-only projects, editOf updates/clears, interrupt preserves', () => {
  const segs = buildSegments([
    ev(1, 'acp.message_batch', {
      source: 'bus_say',
      text: 'Comparing two options.',
      detail: '| Option | Latency |\n| --- | --- |\n| A | 10ms |',
    }),
    ev(2, 'acp.tool_call', { toolCallId: 'tc_2', name: 'read', title: 'bench.json', status: 'completed' }),
    ev(3, 'acp.message_batch', {
      source: 'bus_say',
      text: '',
      detail: '```mermaid\ngraph LR\nA-->B\n```',
    }),
    ev(4, 'acp.message_batch', {
      source: 'bus_say',
      text: 'All checks finished.',
      detail: '## Summary\n- Ready to ship',
      phase: 'final_answer',
    }),
    ev(5, 'acp.message_batch', { text: 'Done.' }),
  ]);

  assert.deepEqual(segs.map((s) => s.kind), ['busReply', 'work', 'busReply', 'busReply', 'msg']);
  const reply = selectTurnReply(segs, false);
  assert.equal(reply, segs[3]);

  // Neither normal session nor Hebi8 folds earlier mid-turn detail busReply blocks when end=true is used;
  // only trailing `Done.` folds into work.
  for (const isPA of [false, true]) {
    const visible = projectTurnMessages(segs, reply, false, { isPA });
    assert.deepEqual(visible.map((s) => s.kind), ['busReply', 'work', 'busReply', 'busReply', 'work']);
    const first = visible[0];
    const detOnly = visible[2];
    const last = visible[3];
    if (first.kind !== 'busReply' || detOnly.kind !== 'busReply' || last.kind !== 'busReply') {
      throw Error('expected busReply segments');
    }
    assert.equal(first.text, 'Comparing two options.');
    assert.equal(first.detail, '| Option | Latency |\n| --- | --- |\n| A | 10ms |');
    assert.equal(detOnly.text, '');
    assert.equal(detOnly.detail, '```mermaid\ngraph LR\nA-->B\n```');
    assert.equal(last.text, 'All checks finished.');
    assert.equal(last.detail, '## Summary\n- Ready to ship');
  }

  // editOf preserves existing detail when "detail" key is omitted, replaces when non-empty,
  // clears ONLY when explicit empty/whitespace "detail" is provided, and voice interrupt always preserves detail.
  const editInterrupt = buildSegments([
    ev(10, 'acp.message_batch', { source: 'bus_say', text: 'First beat', detail: 'Original table' }),
    ev(11, 'acp.message_batch', { source: 'bus_say', editOf: 'e10', text: 'First beat…', detail: '', interrupted: true }),
  ]);
  assert.equal(editInterrupt.length, 1);
  if (editInterrupt[0].kind !== 'busReply') throw Error('expected busReply');
  assert.equal(editInterrupt[0].text, 'First beat…');
  assert.equal(editInterrupt[0].detail, 'Original table');
  assert.equal(editInterrupt[0].interrupted, true);

  const editPreserved = buildSegments([
    ev(20, 'acp.message_batch', { source: 'bus_say', text: 'Draft', detail: 'Draft table' }),
    ev(21, 'acp.message_batch', { source: 'bus_say', editOf: 'e20', text: 'Revised', detail: 'New table' }),
    ev(22, 'acp.message_batch', { source: 'bus_say', editOf: 'e20', text: 'Body-only revised' }),
  ]);
  assert.equal(editPreserved.length, 1);
  if (editPreserved[0].kind !== 'busReply') throw Error('expected busReply');
  assert.equal(editPreserved[0].text, 'Body-only revised');
  assert.equal(editPreserved[0].detail, 'New table');

  for (const clearVal of ['', '   \n\t ']) {
    const editCleared = buildSegments([
      ev(30, 'acp.message_batch', { source: 'bus_say', text: 'Draft', detail: 'Draft table' }),
      ev(31, 'acp.message_batch', { source: 'bus_say', editOf: 'e30', text: 'Cleared revised', detail: clearVal }),
    ]);
    assert.equal(editCleared.length, 1);
    if (editCleared[0].kind !== 'busReply') throw Error('expected busReply');
    assert.equal(editCleared[0].text, 'Cleared revised');
    assert.equal(editCleared[0].detail, undefined);
  }
});

test('buildSegments separates mid-turn bus_say into independent chronological busReply deduplicated by eventId and tracks merged prose chunk eventIds', () => {
  const events: EventRecord[] = [
    ev(3, 'acp.message_batch', {
      text: '中途先报个进度：索引已扫完。\n\n',
      source: 'bus_say',
      replyTo: 'msg_ref_42',
    }),
    ev(1, 'acp.thought_batch', { text: '先检查工作树与协议边界。' }),
    ev(2, 'acp.tool_call', {
      toolCallId: 'tc_1',
      name: 'read',
      title: 'internal/hub/server.go',
      status: 'completed',
    }),
    {
      ...ev(3, 'acp.message_batch', {
        text: '中途先报个进度：索引已扫完。\n\n',
        source: 'bus_say',
        replyTo: 'msg_ref_42',
      }),
    },
    ev(4, 'acp.tool_call', {
      toolCallId: 'tc_2',
      name: 'edit',
      title: 'internal/hub/bus_handlers.go',
      status: 'completed',
    }),
    ev(5, 'acp.message_batch', { text: '第一段正式回复。' }),
    ev(6, 'acp.message_batch', { text: '补充结论。' }),
    ev(7, 'acp.message_batch', {
      text: '第二条中途插话。\n\n',
      source: 'bus_say',
    }),
    ev(8, 'acp.message_batch', { text: '收尾段落。' }),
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
  assert.equal(b1.eventId, 'e3');
  assert.equal(b1.replyTo, 'msg_ref_42');
  assert.equal(b1.text, '中途先报个进度：索引已扫完。');

  const m1 = segs[3];
  assert.equal(m1.kind, 'msg');
  assert.equal(m1.targetId, 'e5');
  assert.deepEqual(m1.eventIds, ['e5', 'e6']);
  assert.equal(m1.text, '第一段正式回复。补充结论。');

  const m2 = segs[5];
  assert.equal(m2.kind, 'msg');
  assert.equal(m2.targetId, 'e8');
  assert.deepEqual(m2.eventIds, ['e8']);
  assert.equal(m2.text, '收尾段落。');
});

test('shouldForceDetailSurface enforces deterministic length, line, Markdown, and GenUI boundaries', () => {
  const cases: readonly [string, string, boolean][] = [
    ['empty', '', false],
    ['whitespace only', '   \n\t  \r\n ', false],
    ['short conversational say', '已核对暗色与浅色下的 1px 细边，可以继续下一步。', false],
    ['multi-paragraph short say (3 non-empty lines)', '第一句说明。\n\n第二句补充 `inline` 与 **加粗**。\n\n第三句收尾。', false],
    ['exactly 4 non-empty lines with blank gaps', 'Line 1\n\nLine 2\nLine 3\n\nLine 4', false],
    ['5 non-empty lines', 'Line 1\nLine 2\nLine 3\nLine 4\nLine 5', true],
    ['5 non-empty lines with CRLF', 'A\r\nB\r\nC\r\nD\r\nE', true],
    ['exact 280 ASCII code points', 'a'.repeat(280), false],
    ['280 ASCII code points with surrounding whitespace', `  ${'a'.repeat(280)}\n `, false],
    ['281 ASCII code points', 'a'.repeat(281), true],
    ['exact 280 CJK code points', '汉'.repeat(280), false],
    ['281 CJK code points', '汉'.repeat(281), true],
    ['exact 280 surrogate-pair emoji code points (560 UTF-16 units)', '😀'.repeat(280), false],
    ['281 surrogate-pair emoji code points', '😀'.repeat(281), true],
    ['h1 heading', '# Summary', true],
    ['h2 heading', '## Findings', true],
    ['h3 heading', '### Details', true],
    ['h6 heading', '###### Footnote', true],
    ['indented heading', '   ### Indented', true],
    ['hashtag without space', '#release ready now', false],
    ['7 hashes not a heading', '####### Not a heading', false],
    ['hash with trailing spaces only', '###   ', false],
    ['GFM table separator standard', '| --- | --- |', true],
    ['GFM table separator aligned without outer pipes', ':---: | ---:', true],
    ['GFM table separator 2-dash', '| -- | -- |', true],
    ['GFM consecutive pipe rows', '| A | B |\n| 1 | 2 |', true],
    ['GFM single-dash header + separator rows', '| A | B |\n| - | - |', true],
    ['single pipe row alone', '| single cell |', false],
    ['non-consecutive pipe rows separated by blank line', '| a | b |\n\n| c | d |', false],
    ['backtick code fence', '```ts\nconst x = 1;\n```', true],
    ['backtick orbit-ui fence', '```orbit-ui id="g"\n{"type":"switch","id":"s"}\n```', true],
    ['backtick orbit-html fence', '```orbit-html id="h"\n<div>hi</div>\n```', true],
    ['backtick mermaid fence', '```mermaid\ngraph LR\nA-->B\n```', true],
    ['tilde fence', '~~~\ncode\n~~~', true],
    ['inline backticks stay say', 'Run `pnpm test` and check ``ok``.', false],
    ['horizontal rule dashes', '---', true],
    ['horizontal rule spaced asterisks', '  * * *  ', true],
    ['horizontal rule underscores', '____', true],
    ['two dashes not hr', '--', false],
    ['bold emphasis not hr', '***bold***', false],
    ['3 unordered list items stay say', '- one\n- two\n- three', false],
    ['4 unordered list items promote', '- one\n* two\n+ three\n- four', true],
    ['3 ordered list items stay say', '1. one\n2. two\n3. three', false],
    ['4 ordered dot list items promote', '1. one\n2. two\n3. three\n4. four', true],
    ['4 ordered paren list items promote', '1) one\n2) two\n3) three\n4) four', true],
    ['inline orbit-ui tag promotes', '切换 {{ui:toggle id="pre" label="预取" value=true}}', true],
    ['non-ui curly brace text stays say', 'format {ui:toggle} stays plain text', false],
  ];

  for (const [label, input, expected] of cases) {
    assert.equal(shouldForceDetailSurface(input), expected, label);
  }
});

test('buildSegments merges structured tool call detail fields in place and extracts fallback locations on legacy events', () => {
  const segs = buildSegments([
    ev(1, 'acp.tool_call', {
      toolCallId: 'tc_read_1',
      name: 'read_file',
      title: 'src/editor_panel.ts',
      kind: 'read',
      status: 'completed',
      locations: [{ path: '/repo/src/editor_panel.ts', line: 10, endLine: 45 }],
    }),
    ev(2, 'acp.tool_call', {
      toolCallId: 'tc_read_legacy',
      name: 'read',
      title: 'Read web/src/index.css:12-30',
      status: 'completed',
    }),
    ev(3, 'acp.tool_call', {
      toolCallId: 'tc_edit_1',
      name: 'edit_file',
      title: 'src/app.ts',
      kind: 'edit',
      status: 'in_progress',
      locations: [{ path: '/repo/src/app.ts', line: 5 }],
    }),
    ev(4, 'acp.tool_call_update', {
      toolCallId: 'tc_edit_1',
      status: 'completed',
      diff: '@@ -5,1 +5,2 @@\n-old\n+new1\n+new2',
      diffStats: { added: 2, removed: 1 },
    }),
    ev(5, 'acp.tool_call', {
      toolCallId: 'tc_cmd_1',
      name: 'run_command',
      title: 'Run tests',
      kind: 'execute',
      status: 'in_progress',
      command: 'go test ./internal/runner/...',
    }),
    ev(6, 'acp.tool_call_update', {
      toolCallId: 'tc_cmd_1',
      status: 'completed',
      exitCode: 1,
      output: 'FAIL TestFoo',
    }),
    ev(7, 'acp.tool_call', {
      toolCallId: 'tc_mcp_1',
      name: 'call_mcp_tool',
      title: 'bus_read',
      kind: 'other',
      status: 'completed',
      args: '{\n  "limit": 20\n}',
      output: '{"messages":[]}',
    }),
  ]);

  assert.equal(segs.length, 1);
  if (segs[0].kind !== 'work') throw Error('expected work segment');
  const steps = segs[0].items.map((it) => {
    if (it.kind !== 'tool') throw Error('expected tool item');
    return it.step;
  });

  // Adjacent completed reads (including a filename containing "editor") cluster into one read_group.
  assert.equal(steps[0].kind, 'read');
  assert.equal(steps[0].verb, '读取');
  assert.deepEqual(steps[0].locations, [{ path: '/repo/src/editor_panel.ts', line: 10, endLine: 45 }]);
  assert.deepEqual(steps[1].locations, [{ path: 'web/src/index.css', line: 12, endLine: 30 }]);
  const grouped = groupReadSteps(segs[0].items);
  assert.equal(grouped[0].kind, 'read_group');
  if (grouped[0].kind === 'read_group') {
    assert.equal(grouped[0].steps.length, 2);
  }

  // Edit step merged diff & diffStats in place while preserving locations.
  assert.equal(steps[2].status, 'completed');
  assert.deepEqual(steps[2].diffStats, { added: 2, removed: 1 });
  assert.equal(steps[2].diff, '@@ -5,1 +5,2 @@\n-old\n+new1\n+new2');
  assert.deepEqual(steps[2].locations, [{ path: '/repo/src/app.ts', line: 5 }]);

  // Execute step merged exitCode & output while preserving command.
  assert.equal(steps[3].command, 'go test ./internal/runner/...');
  assert.equal(steps[3].exitCode, 1);
  assert.equal(steps[3].output, 'FAIL TestFoo');

  // MCP tool kept args & output with kind=other.
  assert.equal(steps[4].kind, 'other');
  assert.equal(steps[4].args, '{\n  "limit": 20\n}');
  assert.equal(steps[4].output, '{"messages":[]}');

  // Pure helper checks for fallback path parsing & kind inference.
  assert.deepEqual(extractFallbackToolLocation('src/a.ts:15-40'), { path: 'src/a.ts', line: 15, endLine: 40 });
  assert.deepEqual(extractFallbackToolLocation("Read file 'src/main.ts'"), { path: 'src/main.ts' });
  assert.deepEqual(extractFallbackToolLocation("Read file 'src/main.ts:9-19'"), { path: 'src/main.ts', line: 9, endLine: 19 });
  assert.deepEqual(extractFallbackToolLocation("Read file 'src/main.ts' (lines 9-19)"), { path: 'src/main.ts', line: 9, endLine: 19 });
  assert.deepEqual(extractFallbackToolLocation('Edit README.md#L3-L9'), { path: 'README.md', line: 3, endLine: 9 });
  assert.deepEqual(extractFallbackToolLocation('Makefile'), { path: 'Makefile' });
  assert.equal(extractFallbackToolLocation('Run checks'), undefined);
  assert.equal(extractFallbackToolLocation('https://example.com/doc.md'), undefined);
  assert.equal(inferToolStepKind({ name: 'mcp__orbit__orbit_spawn_child', title: '', verb: '' }), 'collab');
  assert.equal(inferToolStepKind({ name: 'read_file', title: 'src/editor.ts', verb: '' }), 'read');
  assert.equal(inferToolStepKind({ name: 'exec_command', title: "Read file 'src/main.ts'", verb: '' }), 'read');
  assert.deepEqual(
    resolveToolStepLocations({ name: 'edit', title: 'src/legacy.go:42', verb: '编辑' }),
    [{ path: 'src/legacy.go', line: 42 }],
  );

  // Historical Codex Read file + same-path location update without line numbers preserves prior line/endLine.
  const codexSegs = buildSegments([
    ev(10, 'acp.tool_call', {
      toolCallId: 'tc_codex_hist_read',
      name: 'exec_command',
      title: "Read file 'src/main.ts'",
      status: 'completed',
    }),
    ev(11, 'acp.tool_call', {
      toolCallId: 'tc_range_patch',
      name: 'read_file',
      title: 'src/main.ts',
      kind: 'read',
      status: 'in_progress',
      locations: [{ path: '/repo/src/main.ts', line: 9, endLine: 19 }],
    }),
    ev(12, 'acp.tool_call_update', {
      toolCallId: 'tc_range_patch',
      status: 'completed',
      locations: [{ path: '/repo/src/main.ts' }],
    }),
  ]);
  if (codexSegs[0].kind !== 'work') throw Error('expected work');
  const histStep = codexSegs[0].items[0].kind === 'tool' ? codexSegs[0].items[0].step : null;
  const patchStep = codexSegs[0].items[1].kind === 'tool' ? codexSegs[0].items[1].step : null;
  assert.equal(histStep?.verb, '读取');
  assert.deepEqual(histStep?.locations, [{ path: 'src/main.ts' }]);
  assert.deepEqual(patchStep?.locations, [{ path: '/repo/src/main.ts', line: 9, endLine: 19 }]);
});

test('in-flight streaming msg stays visible when mid-turn human inputs or non-blocking segments arrive', () => {
  const input1 = { seq: 4, inputId: 'inp-stream-1', attemptId: 'a1', createdAt: 4000, body: 'Also include latency numbers' };
  const input2 = { seq: 5, inputId: 'inp-stream-2', attemptId: 'a1', createdAt: 5000, body: 'And compare cold start' };
  const baseEvents = [
    ev(1, 'acp.message_batch', { text: 'Let me scan the logs first.' }),
    ev(2, 'acp.tool_call', { toolCallId: 'tc_stream', name: 'read', title: 'metrics.log', status: 'completed' }),
    ev(3, 'acp.message_batch', { messageId: 'detail-1', text: '## Streaming Report\n\n- Throughput: 1200 req/s' }),
  ];

  // Appending 1 or 2 human inputs while streaming must NOT fold the in-flight Detail msg into work.
  for (const inputs of [[], [input1], [input1, input2]]) {
    const segs = buildSegments(baseEvents, inputs);
    for (const isPA of [false, true]) {
      const projected = projectTurnMessages(segs, selectTurnReply(segs, true), true, { isPA });
      const expected = ['work', 'work', 'msg', ...inputs.map(() => 'input')];
      assert.deepEqual(projected.map((s) => s.kind), expected, `inputs=${inputs.length} isPA=${isPA}`);
      assert.equal(projected[2].kind === 'msg' && projected[2].text, '## Streaming Report\n\n- Throughput: 1200 req/s');
    }
  }

  // Non-blocking trailing segments in the current epoch (commentary, note, late busReply) keep the tail live msg open.
  const withTrailingNonBlocking = buildSegments([
    ev(1, 'acp.message_batch', { messageId: 'detail-live', text: '## Live Draft\n\nStill writing...' }),
    ev(2, 'acp.message_batch', { messageId: 'note-c', phase: 'commentary', text: 'internal trace' }),
    ev(3, 'board.member_updated', { state: 'working', currentStep: 'drafting' }),
    ev(4, 'acp.message_batch', { source: 'bus_say', late_arrival: true, text: 'Late note' }),
  ]);
  assert.deepEqual(
    projectTurnMessages(withTrailingNonBlocking, selectTurnReply(withTrailingNonBlocking, true), true, { isPA: false }).map((s) => s.kind),
    ['msg', 'work', 'note', 'busReply'],
  );

  // Newer eligible msg or work in the same epoch still folds the earlier draft, and cleared live msgs stay folded.
  const supersededDraft = buildSegments([
    ev(1, 'acp.message_batch', { messageId: 'draft-a', text: 'First draft' }),
    ev(2, 'acp.message_batch', { messageId: 'draft-b', text: 'Second draft' }),
  ]);
  assert.deepEqual(
    projectTurnMessages(supersededDraft, selectTurnReply(supersededDraft, true), true, { isPA: false }).map((s) => s.kind),
    ['work', 'msg'],
  );

  // Without an in-epoch bus_say, trailing empty thought boundary or standby tool calls (bus_read / h8s_record)
  // MUST keep the formal native reply visible in both live and terminal modes; with an in-epoch bus_say, they fold it.
  const boundaryWithoutSay = buildSegments([
    ev(1, 'acp.message_batch', { text: 'Formal native reply before empty thought' }),
    ev(2, 'acp.thought_batch', { text: '' }),
  ]);
  for (const live of [true, false]) {
    assert.deepEqual(
      projectTurnMessages(boundaryWithoutSay, selectTurnReply(boundaryWithoutSay, live), live, { isPA: false }).map((s) => s.kind),
      ['msg'],
      `boundaryWithoutSay live=${live}`,
    );
  }

  const boundaryWithSay = buildSegments([
    ev(1, 'acp.message_batch', { source: 'bus_say', text: 'Checking status...' }),
    ev(2, 'acp.message_batch', { text: 'Cleared before empty thought' }),
    ev(3, 'acp.thought_batch', { text: '' }),
  ]);
  for (const live of [true, false]) {
    assert.deepEqual(
      projectTurnMessages(boundaryWithSay, selectTurnReply(boundaryWithSay, live), live, { isPA: false }).map((s) => s.kind),
      ['busReply', 'work'],
      `boundaryWithSay live=${live}`,
    );
  }

  const nativeFollowedByStandbyTool = buildSegments([
    ev(1, 'acp.message_batch', { text: '## Complete Analysis\n\nEverything is verified.' }),
    ev(2, 'acp.tool_call', { toolCallId: 'tc_standby', name: 'bus_read', title: 'bus_read(wait_ms=20000)', status: 'in_progress' }),
  ]);
  for (const live of [true, false]) {
    assert.deepEqual(
      projectTurnMessages(nativeFollowedByStandbyTool, selectTurnReply(nativeFollowedByStandbyTool, live), live, { isPA: false }).map((s) => s.kind),
      ['msg', 'work'],
      `nativeFollowedByStandbyTool live=${live}`,
    );
  }

  // Late acp.tool_call_update after upfront bus_say(end=false) + concluding native Detail preserves Detail in live & terminal modes.
  const lateToolUpdatePreservesDetail = buildSegments([
    ev(1, 'acp.tool_call', { toolCallId: 'tc_early', name: 'read_file', title: 'main.go', status: 'in_progress' }),
    ev(2, 'acp.message_batch', { source: 'bus_say', text: 'Checked main.go, writing summary.' }),
    ev(3, 'acp.message_batch', { text: '## Concluding Detail\n\nAll invariants hold.' }),
    ev(4, 'acp.tool_call_update', { toolCallId: 'tc_early', status: 'completed' }),
  ]);
  for (const live of [true, false]) {
    assert.deepEqual(
      projectTurnMessages(lateToolUpdatePreservesDetail, selectTurnReply(lateToolUpdatePreservesDetail, live), live, { isPA: false }).map((s) => s.kind),
      ['work', 'busReply', 'msg'],
      `lateToolUpdatePreservesDetail live=${live}`,
    );
  }
});

test('multi-epoch turns retain prior-epoch formal replies while folding pre-tool chatter, pre-say prose, finalSay epilogues, and Done.', () => {
  const input1 = { seq: 5, inputId: 'inp-e1', attemptId: 'a1', createdAt: 5000, body: 'Now verify the fallback path too' };

  // 1. Two native Detail replies across two epochs (live & terminal): pre-tool transition prose folds, both Details stay visible.
  const dualNative = buildSegments(
    [
      ev(1, 'acp.message_batch', { messageId: 'pre-0', text: 'Checking primary config...' }),
      ev(2, 'acp.tool_call', { toolCallId: 'tc_0', name: 'read', title: 'config.yaml', status: 'completed' }),
      ev(3, 'acp.message_batch', { messageId: 'det-0', text: '## Epoch 0 Detail\n\nPrimary config looks healthy.' }),
      ev(6, 'acp.message_batch', { messageId: 'pre-1', text: 'Inspecting fallback handler...' }),
      ev(7, 'acp.tool_call', { toolCallId: 'tc_1', name: 'read', title: 'fallback.go', status: 'completed' }),
      ev(8, 'acp.message_batch', { messageId: 'det-1', text: '## Epoch 1 Detail\n\nFallback path verified.' }),
    ],
    [input1],
  );
  for (const live of [true, false]) {
    const projected = projectTurnMessages(dualNative, selectTurnReply(dualNative, live), live, { isPA: false });
    assert.deepEqual(projected.map((s) => s.kind), ['work', 'work', 'msg', 'input', 'work', 'work', 'msg'], `dualNative live=${live}`);
    assert.equal(projected[2].kind === 'msg' && projected[2].text, '## Epoch 0 Detail\n\nPrimary config looks healthy.');
    assert.equal(projected[6].kind === 'msg' && projected[6].text, '## Epoch 1 Detail\n\nFallback path verified.');
  }

  // 2. Epoch 0 native Detail + Epoch 1 bus_say(end=true) + Done.: Epoch 0 Detail & Epoch 1 busReply stay visible; pre-tool & Done. fold.
  const detailThenFinalSayDone = buildSegments(
    [
      ev(1, 'acp.message_batch', { messageId: 'pre-0', text: 'Scanning logs...' }),
      ev(2, 'acp.tool_call', { toolCallId: 'tc_0', name: 'read', title: 'app.log', status: 'completed' }),
      ev(3, 'acp.message_batch', { messageId: 'det-0', text: '## First Pass\n\nNo errors in app.log.' }),
      ev(6, 'acp.tool_call', { toolCallId: 'tc_1', name: 'read', title: 'fallback.log', status: 'completed' }),
      ev(7, 'acp.message_batch', { source: 'bus_say', phase: 'final_answer', text: 'Fallback logs are clean as well.' }),
      ev(8, 'acp.message_batch', { messageId: 'close-1', text: 'Done.' }),
    ],
    [input1],
  );
  for (const live of [true, false]) {
    const projected = projectTurnMessages(detailThenFinalSayDone, selectTurnReply(detailThenFinalSayDone, live), live, { isPA: false });
    assert.deepEqual(projected.map((s) => s.kind), ['work', 'work', 'msg', 'input', 'work', 'busReply', 'work'], `detailThenFinalSayDone live=${live}`);
    assert.equal(projected[2].kind === 'msg' && projected[2].text, '## First Pass\n\nNo errors in app.log.');
  }

  // 3. Prior epoch invariants: finalSay (created or edited in-epoch), pre-busSay prose, compact, and in-epoch edit clearing stale draft.
  const priorFinalSayCreated = buildSegments(
    [
      ev(1, 'acp.message_batch', { source: 'bus_say', phase: 'final_answer', text: 'Epoch 0 done via Say.' }),
      ev(2, 'acp.message_batch', { text: 'Trailing epilogue after final Say.' }),
      ev(6, 'acp.message_batch', { text: 'Epoch 1 formal reply.' }),
    ],
    [input1],
  );
  assert.deepEqual(
    projectTurnMessages(priorFinalSayCreated, selectTurnReply(priorFinalSayCreated, false), false, { isPA: false }).map((s) => s.kind),
    ['busReply', 'work', 'input', 'msg'],
  );

  const priorFinalSayEditedInEpoch = buildSegments(
    [
      ev(1, 'acp.message_batch', { source: 'bus_say', text: 'Checking epoch 0...' }),
      ev(2, 'acp.message_batch', { text: 'Stale draft before final edit.' }),
      ev(3, 'acp.message_batch', { source: 'bus_say', editOf: 'e1', phase: 'final_answer', text: 'Epoch 0 finalized.' }),
      ev(4, 'acp.message_batch', { text: 'Trailing epilogue after final edit.' }),
      ev(6, 'acp.message_batch', { text: 'Epoch 1 reply.' }),
    ],
    [input1],
  );
  assert.deepEqual(
    projectTurnMessages(priorFinalSayEditedInEpoch, selectTurnReply(priorFinalSayEditedInEpoch, false), false, { isPA: false }).map((s) => s.kind),
    ['busReply', 'work', 'work', 'input', 'msg'],
  );

  const priorInEpochEditThenDetail = buildSegments(
    [
      ev(1, 'acp.message_batch', { source: 'bus_say', text: 'Working...' }),
      ev(2, 'acp.message_batch', { text: 'Stale draft cleared by edit.' }),
      ev(3, 'acp.message_batch', { source: 'bus_say', editOf: 'e1', text: 'Updated progress.' }),
      ev(4, 'acp.message_batch', { text: '## Fresh Epoch 0 Detail' }),
      ev(6, 'acp.message_batch', { text: '## Epoch 1 Detail' }),
    ],
    [input1],
  );
  assert.deepEqual(
    projectTurnMessages(priorInEpochEditThenDetail, selectTurnReply(priorInEpochEditThenDetail, false), false, { isPA: false }).map((s) => s.kind),
    ['busReply', 'work', 'msg', 'input', 'msg'],
  );

  // Cross-epoch edit of Epoch 0's non-final bus_say arriving AFTER input1 must NOT retroactively swallow Epoch 0's Detail.
  const crossEpochEditPreservesPriorDetail = buildSegments(
    [
      ev(1, 'acp.message_batch', { source: 'bus_say', text: 'Starting check...' }),
      ev(2, 'acp.message_batch', { text: '## Epoch 0 Settled Detail' }),
      ev(6, 'acp.message_batch', { source: 'bus_say', editOf: 'e1', phase: 'final_answer', text: '~~Starting check...~~ Corrected note' }),
      ev(7, 'acp.message_batch', { text: '## Epoch 1 Settled Detail' }),
    ],
    [input1],
  );
  for (const live of [true, false]) {
    assert.deepEqual(
      projectTurnMessages(crossEpochEditPreservesPriorDetail, selectTurnReply(crossEpochEditPreservesPriorDetail, live), live, { isPA: false }).map((s) => s.kind),
      ['busReply', 'msg', 'input', 'msg'],
      `crossEpochEditPreservesPriorDetail live=${live}`,
    );
  }

  // Pre-compact and pre-busSay transition prose in a prior epoch fold cleanly, while an explicit
  // `final_answer` msg before `compact` (with or without a post-compact epilogue) stays visible across inputs.
  const priorCompactFold = buildSegments(
    [
      ev(1, 'acp.message_batch', { text: 'Pre-compact note' }),
      ev(2, 'acp.compact_done', { status: 'completed', summary: 'Compacted' }),
      ev(6, 'acp.message_batch', { text: 'Epoch 1 answer' }),
    ],
    [input1],
  );
  assert.deepEqual(
    projectTurnMessages(priorCompactFold, selectTurnReply(priorCompactFold, false), false, { isPA: false }).map((s) => s.kind),
    ['work', 'compact', 'input', 'msg'],
  );

  const priorFinalAnswerBeforeCompact = buildSegments(
    [
      ev(1, 'acp.message_batch', { messageId: 'fa-0', phase: 'final_answer', text: '## Epoch 0 Formal Answer' }),
      ev(2, 'acp.compact_done', { status: 'completed', summary: 'Compacted' }),
      ev(3, 'acp.message_batch', { messageId: 'ep-0', text: 'Post-compact routine epilogue.' }),
    ],
    [input1],
  );
  for (const live of [true, false]) {
    const proj = projectTurnMessages(priorFinalAnswerBeforeCompact, selectTurnReply(priorFinalAnswerBeforeCompact, live), live, { isPA: false });
    assert.deepEqual(proj.map((s) => s.kind), ['msg', 'compact', 'work', 'input'], `priorFinalAnswerBeforeCompact pre-reply live=${live}`);
  }
  const priorFinalAnswerBeforeCompactWithNextReply = buildSegments(
    [
      ev(1, 'acp.message_batch', { messageId: 'fa-0', phase: 'final_answer', text: '## Epoch 0 Formal Answer' }),
      ev(2, 'acp.compact_done', { status: 'completed', summary: 'Compacted' }),
      ev(3, 'acp.message_batch', { messageId: 'ep-0', text: 'Post-compact routine epilogue.' }),
      ev(6, 'acp.message_batch', { messageId: 'fa-1', text: '## Epoch 1 Answer' }),
    ],
    [input1],
  );
  for (const live of [true, false]) {
    const proj = projectTurnMessages(
      priorFinalAnswerBeforeCompactWithNextReply,
      selectTurnReply(priorFinalAnswerBeforeCompactWithNextReply, live),
      live,
      { isPA: false },
    );
    assert.deepEqual(proj.map((s) => s.kind), ['msg', 'compact', 'work', 'input', 'msg'], `priorFinalAnswerBeforeCompact post-reply live=${live}`);
  }

  const priorPreSayFold = buildSegments(
    [
      ev(1, 'acp.message_batch', { text: 'About to notify user' }),
      ev(2, 'acp.message_batch', { source: 'bus_say', text: 'Quick update' }),
      ev(6, 'acp.message_batch', { text: 'Epoch 1 answer' }),
    ],
    [input1],
  );
  assert.deepEqual(
    projectTurnMessages(priorPreSayFold, selectTurnReply(priorPreSayFold, false), false, { isPA: false }).map((s) => s.kind),
    ['work', 'busReply', 'input', 'msg'],
  );

  // Silent PA background patrols still fold non-bus_say prose, while subscribed_wakeup preserves
  // substantive prose reports and only folds empty / Done. / commentary closes across live & terminal modes.
  const silentWakeSegs = buildSegments([
    ev(1, 'acp.thought_batch', { text: 'Checking feed' }),
    ev(2, 'acp.message_batch', { text: 'Everything quiet, staying silent.' }),
  ]);
  for (const live of [true, false]) {
    const paProjected = projectTurnMessages(silentWakeSegs, selectTurnReply(silentWakeSegs, live), live, {
      isPA: true,
      isNonHumanWakeup: true,
    });
    assert.deepEqual(paProjected.map((s) => s.kind), ['work', 'work']);

    const subProseProjected = projectTurnMessages(silentWakeSegs, selectTurnReply(silentWakeSegs, live), live, {
      isSubscribedWakeup: true,
      isNonHumanWakeup: true,
    });
    assert.deepEqual(subProseProjected.map((s) => s.kind), ['work', 'msg']);
  }

  const subSilentCloseSegs = buildSegments([
    ev(1, 'acp.thought_batch', { text: 'Checking feed' }),
    ev(2, 'acp.message_batch', { text: 'Done.' }),
  ]);
  for (const live of [true, false]) {
    const projected = projectTurnMessages(subSilentCloseSegs, selectTurnReply(subSilentCloseSegs, live), live, {
      isSubscribedWakeup: true,
      isNonHumanWakeup: true,
    });
    assert.deepEqual(projected.map((s) => s.kind), ['work', 'work']);
  }

  const priorDoneFold = buildSegments(
    [
      ev(1, 'acp.message_batch', { text: 'Done.' }),
      ev(6, 'acp.message_batch', { text: 'Followup answer.' }),
    ],
    [input1],
  );
  for (const live of [true, false]) {
    assert.deepEqual(
      projectTurnMessages(priorDoneFold, selectTurnReply(priorDoneFold, live), live, { isPA: false }).map((s) => s.kind),
      ['work', 'input', 'msg'],
    );
  }
});
