import assert from 'node:assert/strict';
import test from 'node:test';
import { formatTokenUsage } from '../src/lib/format.ts';

test('formatTokenUsage returns null only when tokenUsage is null or undefined', () => {
  assert.equal(formatTokenUsage(undefined), null);
  assert.equal(formatTokenUsage(null), null);
});

test('formatTokenUsage renders explicit zero and cachedWrite-only usage objects', () => {
  assert.deepEqual(formatTokenUsage({}), {
    text: 'in 0 · out 0',
    title: 'in 0 · out 0',
  });
  assert.deepEqual(formatTokenUsage({ cachedWrite: 18 }), {
    text: 'in 0 · cache write 18 · out 0',
    title: 'in 0 · cache write 18 · out 0',
  });
});

test('formatTokenUsage renders raw input, cache read/write, and non-additive thought with exact title', () => {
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
  // Preserves raw input even when cachedRead > input (input already excludes cachedRead)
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
  // Clamps negative values defensively
  assert.deepEqual(
    formatTokenUsage({
      input: -5,
      cachedRead: -2,
      output: -1,
    }),
    {
      text: 'in 0 · out 0',
      title: 'in 0 · out 0',
    },
  );
});
