import assert from 'node:assert/strict';
import test from 'node:test';
import { resolveAgentQuota } from '../src/lib/quota.ts';
import type { MachineView } from '../src/generated/protocol.ts';

test('Claude clamps shared+model 7d to tightest limit while Codex independent groups stay isolated', () => {
  const reset5h = Date.UTC(2026, 10, 28, 5, 0, 0);
  const resetShared7d = Date.UTC(2026, 10, 30, 0, 0, 0);
  const resetSonnet7d = Date.UTC(2026, 11, 2, 0, 0, 0);

  const makeMachine = (shared7dRem: number, sonnet7dRem: number): MachineView => ({
    machineId: 'hub-node',
    displayName: 'Hub',
    transportMode: 'local_ws',
    status: 'online',
    capabilities: ['primary-dev'],
    adapters: ['claude', 'codex'],
    resources: {},
    agents: [
      {
        adapter: 'claude',
        enabled: true,
        state: 'ready',
        source: 'path',
        quota: {
          adapter: 'claude',
          available: true,
          fetchedAt: Date.UTC(2026, 10, 27, 12, 0, 0),
          windows: [
            { window: '5h', label: '5h', usedPercent: 20, remainingPercent: 80, resetsAt: reset5h },
            { window: '7d', label: '7d', usedPercent: 100 - shared7dRem, remainingPercent: shared7dRem, resetsAt: resetShared7d },
            {
              window: '7d',
              label: '7d Sonnet',
              group: 'Sonnet',
              modelHints: ['sonnet'],
              usedPercent: 100 - sonnet7dRem,
              remainingPercent: sonnet7dRem,
              resetsAt: resetSonnet7d,
            },
          ],
        },
      },
      {
        adapter: 'codex',
        enabled: true,
        state: 'ready',
        source: 'path',
        quota: {
          adapter: 'codex',
          available: true,
          fetchedAt: Date.UTC(2026, 10, 27, 12, 0, 0),
          windows: [
            { window: '5h', label: '5h', usedPercent: 100, remainingPercent: 0, resetsAt: reset5h },
            { window: '7d', label: '7d', usedPercent: 100, remainingPercent: 0, resetsAt: resetShared7d },
            {
              window: '5h',
              label: 'Codex Spark 5h',
              group: 'Codex Spark',
              modelHints: ['gpt-5.3-codex-spark'],
              usedPercent: 15,
              remainingPercent: 85,
              resetsAt: reset5h,
            },
            {
              window: '7d',
              label: 'Codex Spark 7d',
              group: 'Codex Spark',
              modelHints: ['gpt-5.3-codex-spark'],
              usedPercent: 10,
              remainingPercent: 90,
              resetsAt: resetSonnet7d,
            },
          ],
        },
      },
    ],
    updatedAt: Date.UTC(2026, 10, 27, 12, 0, 0),
  });

  // Claude: 5h=80%, shared 7d=0%, Sonnet 7d=75% -> BOTH primary badge and 7d show 0% with shared 7d reset!
  const exhaustedShared = resolveAgentQuota({
    machines: [makeMachine(0, 75)],
    machineId: 'hub-node',
    adapter: 'claude',
    model: 'claude-sonnet-4-5',
  });
  assert.equal(exhaustedShared.available, true);
  assert.equal(exhaustedShared.primaryRemainingPercent, 0);
  assert.equal(exhaustedShared.win5h?.remainingPercent, 80);
  assert.equal(exhaustedShared.win7d?.remainingPercent, 0);
  assert.equal(exhaustedShared.win7d?.resetsAt, resetShared7d);

  // Claude converse: 5h=80%, shared 7d=60%, Sonnet 7d=12% -> Sonnet 7d is tighter -> 12% with Sonnet 7d reset!
  const tighterSonnet = resolveAgentQuota({
    machines: [makeMachine(60, 12)],
    machineId: 'hub-node',
    adapter: 'claude',
    model: 'claude-sonnet-4-5',
  });
  assert.equal(tighterSonnet.primaryRemainingPercent, 12);
  assert.equal(tighterSonnet.win7d?.remainingPercent, 12);
  assert.equal(tighterSonnet.win7d?.resetsAt, resetSonnet7d);

  // Codex independent pool: default codex is 0%, Codex Spark is 85%/90% -> Spark MUST stay 85% (not clamped to 0%)!
  const codexSpark = resolveAgentQuota({
    machines: [makeMachine(0, 75)],
    machineId: 'hub-node',
    adapter: 'codex',
    model: 'gpt-5.3-codex-spark',
  });
  assert.equal(codexSpark.available, true);
  assert.equal(codexSpark.group, 'Codex Spark');
  assert.equal(codexSpark.primaryRemainingPercent, 85);
  assert.equal(codexSpark.win5h?.remainingPercent, 85);
  assert.equal(codexSpark.win7d?.remainingPercent, 90);
});
