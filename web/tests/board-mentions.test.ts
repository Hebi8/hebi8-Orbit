import assert from 'node:assert/strict';
import test from 'node:test';
import { resolveManualBoardMention, type BoardMentionCandidate } from '../src/lib/boardMention.ts';

test('BoardPanel manual @mention resolves full untruncated name by longest complete target and rejects ambiguous/unknown', () => {
  const longTitle = 'A'.repeat(95) + ' Final Architecture Review Worker';
  const truncatedDisplay = `${longTitle.slice(0, 80)}…`;

  const participants: BoardMentionCandidate[] = [
    {
      key: 'child:tsk_long',
      mentionValue: 'tsk_long',
      fullName: longTitle,
      displayLabel: truncatedDisplay,
      taskId: 'tsk_long',
    },
    {
      key: 'child:tsk_short',
      mentionValue: 'tsk_short',
      fullName: 'API',
      displayLabel: 'API',
      taskId: 'tsk_short',
    },
    {
      key: 'child:tsk_longer',
      mentionValue: 'tsk_longer',
      fullName: 'API Gateway Worker',
      displayLabel: 'API Gateway Worker',
      taskId: 'tsk_longer',
    },
    {
      key: 'child:tsk_parent_rev',
      mentionValue: 'tsk_parent_rev',
      fullName: 'Parent Review',
      displayLabel: 'Parent Review',
      taskId: 'tsk_parent_rev',
    },
    {
      key: 'child:tsk_dup_1',
      mentionValue: 'tsk_dup_1',
      fullName: 'Duplicate Worker',
      displayLabel: 'Duplicate Worker',
      taskId: 'tsk_dup_1',
    },
    {
      key: 'child:tsk_dup_2',
      mentionValue: 'tsk_dup_2',
      fullName: 'Duplicate Worker',
      displayLabel: 'Duplicate Worker',
      taskId: 'tsk_dup_2',
    },
  ];

  // 1. Full untruncated >80 char title maps cleanly to child taskId
  const resLong = resolveManualBoardMention(`@${longTitle} please verify schema`, '', participants);
  assert.deepEqual(resLong, { ok: true, target: 'tsk_long', body: 'please verify schema' });

  // 2. Longest-prefix match picks "API Gateway Worker" over shorter prefix "API"
  const resPrefix = resolveManualBoardMention('@API Gateway Worker check TLS', '', participants);
  assert.deepEqual(resPrefix, { ok: true, target: 'tsk_longer', body: 'check TLS' });

  // 3. Longest complete target without body asks for body instead of falling back to shorter "API"
  const resNoBody = resolveManualBoardMention('@API Gateway Worker', '', participants);
  assert.equal(resNoBody.ok, false);
  assert.match(resNoBody.error, /输入消息正文/);

  // 4. Child named "Parent Review" beats reserved keyword "parent" by longest-prefix match
  const resParentRev = resolveManualBoardMention('@Parent Review check PR #42', '', participants);
  assert.deepEqual(resParentRev, { ok: true, target: 'tsk_parent_rev', body: 'check PR #42' });

  // 5. Exact @taskId works even for duplicate-titled children
  const resById = resolveManualBoardMention('@tsk_dup_2 run unit tests', '', participants);
  assert.deepEqual(resById, { ok: true, target: 'tsk_dup_2', body: 'run unit tests' });

  // 6. Duplicate ambiguous name fails inline before sending (does NOT misroute to parent)
  const resDup = resolveManualBoardMention('@Duplicate Worker hello', '', participants);
  assert.equal(resDup.ok, false);
  assert.match(resDup.error, /同名/);

  // 7. Unknown @mention fails inline before sending (does NOT misroute to parent)
  const resUnknown = resolveManualBoardMention('@NonExistentWorker hello', '', participants);
  assert.equal(resUnknown.ok, false);
  assert.match(resUnknown.error, /未找到提及对象/);

  // 8. @all and @parent resolve directly when no longer target matches
  assert.deepEqual(resolveManualBoardMention('@all sync now', '', participants), {
    ok: true,
    target: 'all',
    body: 'sync now',
  });
  assert.deepEqual(resolveManualBoardMention('@parent ready for review', '', participants), {
    ok: true,
    target: 'parent',
    body: 'ready for review',
  });

  // 9. Plain message preserves selected button target (child taskId directly)
  assert.deepEqual(resolveManualBoardMention('looks good', 'tsk_long', participants), {
    ok: true,
    target: 'tsk_long',
    body: 'looks good',
  });
});
