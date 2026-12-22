import assert from 'node:assert/strict';
import test from 'node:test';
import {
  formatSessionResetReason,
  formatTokenUsage,
  formatTurnTokenMeta,
  isUnexpectedSessionReset,
} from '../src/lib/format.ts';

test('formatTokenUsage returns null when tokenUsage is null, undefined, or all-zero', () => {
  assert.equal(formatTokenUsage(undefined), null);
  assert.equal(formatTokenUsage(null), null);
  assert.equal(formatTokenUsage({}), null);
  assert.equal(formatTokenUsage({ input: 0, output: 0, cachedRead: 0, cachedWrite: 0, thought: 0 }), null);
  assert.equal(formatTokenUsage({ input: -5, cachedRead: -2, output: -1 }), null);
});

test('formatTokenUsage renders cachedWrite-only and normalized usage objects with exact tooltip', () => {
  assert.deepEqual(formatTokenUsage({ cachedWrite: 18 }), {
    text: 'in 0 · cache write 18 · out 0',
    title: 'in 0 · cache write 18 · out 0',
  });
  assert.deepEqual(
    formatTokenUsage({
      input: 18400,
      cachedRead: 12000,
      cachedWrite: 500,
      output: 1250,
      thought: 320,
    }),
    {
      text: 'in 18.4k · cache read 12k / write 500 · out 1.3k (320 thought)',
      title: 'in 18400 · cache read 12000 / write 500 · out 1250 (320 thought)',
    },
  );
  assert.deepEqual(
    formatTokenUsage({
      input: 10,
      cachedRead: 15,
      output: 4,
    }),
    {
      text: 'in 10 · cache read 15 · out 4',
      title: 'in 10 · cache read 15 · out 4',
    },
  );
});

test('formatTurnTokenMeta classifies unexpected cold resets separately from intentional session switches', () => {
  assert.equal(formatTurnTokenMeta(null, undefined), null);
  assert.equal(formatTurnTokenMeta({}, undefined), null);

  assert.equal(formatSessionResetReason('resume_fallback'), '冷恢复');
  assert.equal(formatSessionResetReason('worktree_switched'), '目录切换');
  assert.equal(formatSessionResetReason('cross_adapter'), '跨栈接力');
  assert.equal(formatSessionResetReason('rollover'), '上下文换代');
  assert.equal(formatSessionResetReason('new_session'), '新会话');

  assert.equal(isUnexpectedSessionReset('resume_fallback'), true);
  assert.equal(isUnexpectedSessionReset('worktree_switched'), true);
  assert.equal(isUnexpectedSessionReset('cross_adapter'), false);
  assert.equal(isUnexpectedSessionReset('rollover'), false);
  assert.equal(isUnexpectedSessionReset('new_session'), false);

  assert.deepEqual(formatTurnTokenMeta({ input: 95200, output: 820 }, 'resume_fallback'), {
    text: '冷恢复 · in 95.2k · out 820',
    title: '冷恢复 (resume_fallback) · in 95200 · out 820',
    usageText: 'in 95.2k · out 820',
    resetLabel: '冷恢复',
    isAnomaly: true,
  });

  assert.deepEqual(formatTurnTokenMeta(null, 'worktree_switched'), {
    text: '目录切换',
    title: '目录切换 (worktree_switched)',
    usageText: null,
    resetLabel: '目录切换',
    isAnomaly: true,
  });

  assert.deepEqual(formatTurnTokenMeta({ input: 18000, output: 450 }, 'cross_adapter'), {
    text: '跨栈接力 · in 18k · out 450',
    title: '跨栈接力 (cross_adapter) · in 18000 · out 450',
    usageText: 'in 18k · out 450',
    resetLabel: '跨栈接力',
    isAnomaly: false,
  });
});
