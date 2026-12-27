import assert from 'node:assert/strict';
import { test } from 'vitest';
import type { MachineView } from '../src/generated/protocol';
import {
  applyHubMigrationToHandover,
  isSafeMigrationOrigin,
  mapHandoverResultToState,
  reconcileHandoverState,
  resolveActualHubMachine,
  resolveMachineLatency,
} from '../src/lib/v41';
import {
  SETTINGS_SECTIONS,
  resolveExpandedMachineOnInit,
  resolveInitialSettingsSection,
  resolveMachineDeepLinkTransition,
} from '../src/pages/settings/settingsHelpers';

const settingsMachines = [
  { machineId: 'aux-node', status: 'offline' as const },
  { machineId: 'hub-node', status: 'online' as const },
  { machineId: 'mac-node', status: 'online' as const },
];

function makeMachine(overrides: Partial<MachineView> = {}): MachineView {
  return {
    machineId: 'node-1',
    displayName: 'Node 1',
    transportMode: 'remote_ws',
    status: 'online',
    capabilities: ['primary-dev'],
    resources: {},
    updatedAt: Date.now(),
    ...overrides,
  };
}

test('settings sections, initial expansion, and machine deep-link transitions stay consistent', () => {
  assert.deepEqual(
    SETTINGS_SECTIONS.map((s) => s.id),
    ['general', 'network', 'machines', 'updates'],
  );

  assert.equal(resolveInitialSettingsSection(undefined, settingsMachines), 'general');
  assert.equal(resolveInitialSettingsSection('   ', settingsMachines), 'general');
  assert.equal(resolveInitialSettingsSection('mac-node', settingsMachines), 'machines');
  assert.equal(resolveInitialSettingsSection('deleted-node', settingsMachines), 'general');

  assert.equal(resolveExpandedMachineOnInit(settingsMachines, 'mac-node'), 'mac-node');
  assert.equal(resolveExpandedMachineOnInit(settingsMachines, 'missing'), 'hub-node');
  assert.equal(resolveExpandedMachineOnInit(settingsMachines, undefined), 'hub-node');
  assert.equal(resolveExpandedMachineOnInit([{ machineId: 'only', status: 'offline' }], undefined), 'only');
  assert.equal(resolveExpandedMachineOnInit([], undefined), '');

  const first = resolveMachineDeepLinkTransition({
    initialMachineId: 'mac-node',
    consumedInitialId: null,
    machines: settingsMachines,
  });
  assert.deepEqual(first, {
    shouldActivateMachinesSection: true,
    nextExpandedMachine: 'mac-node',
    nextConsumedId: 'mac-node',
    shouldClearUrlParam: false,
  });
  assert.deepEqual(
    resolveMachineDeepLinkTransition({
      initialMachineId: 'mac-node',
      consumedInitialId: 'mac-node',
      machines: settingsMachines,
    }),
    {
      shouldActivateMachinesSection: false,
      nextExpandedMachine: null,
      nextConsumedId: 'mac-node',
      shouldClearUrlParam: false,
    },
  );

  const missing = resolveMachineDeepLinkTransition({
    initialMachineId: 'deleted-node',
    consumedInitialId: null,
    machines: settingsMachines,
  });
  assert.deepEqual(missing, {
    shouldActivateMachinesSection: false,
    nextExpandedMachine: null,
    nextConsumedId: 'deleted-node',
    shouldClearUrlParam: true,
  });
  assert.deepEqual(
    resolveMachineDeepLinkTransition({
      initialMachineId: 'deleted-node',
      consumedInitialId: missing.nextConsumedId,
      machines: [...settingsMachines, { machineId: 'new-node', status: 'online' as const }],
    }),
    {
      shouldActivateMachinesSection: false,
      nextExpandedMachine: null,
      nextConsumedId: 'deleted-node',
      shouldClearUrlParam: false,
    },
  );

  const cleared = resolveMachineDeepLinkTransition({
    initialMachineId: undefined,
    consumedInitialId: 'mac-node',
    machines: settingsMachines,
  });
  assert.deepEqual(cleared, {
    shouldActivateMachinesSection: false,
    nextExpandedMachine: null,
    nextConsumedId: null,
    shouldClearUrlParam: false,
  });
  assert.deepEqual(
    resolveMachineDeepLinkTransition({
      initialMachineId: 'mac-node',
      consumedInitialId: cleared.nextConsumedId,
      machines: settingsMachines,
    }),
    {
      shouldActivateMachinesSection: true,
      nextExpandedMachine: 'mac-node',
      nextConsumedId: 'mac-node',
      shouldClearUrlParam: false,
    },
  );
});

test('machine latency grading maps <60ms green, >=60ms amber, missing online fallback, and offline cleanly', () => {
  assert.deepEqual(resolveMachineLatency(makeMachine({ status: 'online', latencyMs: 12 })), {
    tone: 'good', label: '12ms', latencyMs: 12, hasLatency: true,
  });
  assert.deepEqual(resolveMachineLatency(makeMachine({ status: 'online', latencyMs: 60 })), {
    tone: 'mid', label: '60ms', latencyMs: 60, hasLatency: true,
  });
  assert.deepEqual(resolveMachineLatency(makeMachine({ status: 'online', latencyMs: 148 })), {
    tone: 'mid', label: '148ms', latencyMs: 148, hasLatency: true,
  });
  const degradedFast = resolveMachineLatency(makeMachine({ status: 'degraded', latencyMs: 25 }));
  assert.equal(degradedFast.tone, 'mid');
  assert.equal(degradedFast.label, '25ms');
  assert.deepEqual(resolveMachineLatency(makeMachine({ status: 'online', latencyMs: undefined })), {
    tone: 'good', label: '在线', latencyMs: null, hasLatency: false,
  });
  assert.deepEqual(resolveMachineLatency(makeMachine({ status: 'offline', latencyMs: 9 }), { offlineRelative: false }), {
    tone: 'off', label: '离线', latencyMs: null, hasLatency: false,
  });
});

test('hub handover distinguishes all error kinds, keeps dryRun in confirm, protects WS completed, and resolves actual Hub', () => {
  assert.equal(isSafeMigrationOrigin('https://orbit.example.ts.net'), true);
  assert.equal(isSafeMigrationOrigin('http://127.0.0.1:4310'), true);
  assert.equal(isSafeMigrationOrigin('http://localhost:4310/'), true);
  assert.equal(isSafeMigrationOrigin('http://remote.example.com'), false);
  assert.equal(isSafeMigrationOrigin('https://orbit.example.ts.net/path?x=1'), false);
  assert.equal(isSafeMigrationOrigin('javascript:alert(1)'), false);

  const actualHub = resolveActualHubMachine([
    makeMachine({ machineId: 'mac-node', transportMode: 'remote_ws', role: 'full' }),
    makeMachine({ machineId: 'hub-node', transportMode: 'local_ws', role: 'full' }),
  ]);
  assert.equal(actualHub?.machineId, 'hub-node');
  assert.equal(
    resolveActualHubMachine([
      makeMachine({ machineId: 'mac-node', transportMode: 'remote_ws', role: 'full' }),
      makeMachine({ machineId: 'aux-node', transportMode: 'remote_ws', role: 'full' }),
    ]),
    undefined,
  );

  const base = { fromMachineId: 'hub-node', targetMachineId: 'mac-node' };

  const dryRunOk = mapHandoverResultToState(
    base,
    { ok: true, status: 200, blocked: false, response: { ready: true, targetMachineId: 'mac-node', newHubUrl: 'https://mac-node.orbit.example.ts.net' } },
    { dryRun: true },
  );
  assert.equal(dryRunOk.phase, 'confirm');
  assert.equal(dryRunOk.preflightPassed, true);

  const blocked = mapHandoverResultToState(base, {
    ok: false, status: 409, blocked: true,
    response: { ready: false, targetMachineId: 'mac-node', reason: 'active work', blockers: [{ taskId: 'tsk_1', title: 'Active task', state: 'running' }] },
  });
  assert.equal(blocked.phase, 'blocked');
  assert.equal(blocked.blockers?.length, 1);

  assert.equal(mapHandoverResultToState(base, { ok: false, status: 409, blocked: false, code: 'ERR_HANDOVER_BUSY', message: 'handover in progress' }).phase, 'busy');
  assert.equal(mapHandoverResultToState(base, { ok: false, status: 409, blocked: false, code: 'ERR_HANDOVER_TARGET', message: 'target Runner is offline' }).phase, 'rejected');

  const rolledBack = mapHandoverResultToState(base, {
    ok: false, status: 502, blocked: false, code: 'ERR_HANDOVER_FAILED', message: 'target activate timeout',
  });
  assert.equal(rolledBack.phase, 'rolled_back');
  assert.match(rolledBack.errorDetail ?? '', /ERR_HANDOVER_FAILED: target activate timeout/);

  assert.equal(
    mapHandoverResultToState(base, { ok: false, status: 500, blocked: false, code: 'ERR_HANDOVER_PREFLIGHT', message: 'sqlite busy during preflight' }, { dryRun: true }).phase,
    'rejected',
  );
  assert.equal(mapHandoverResultToState(base, { ok: false, status: 503, blocked: false, message: 'service temporarily unavailable' }).phase, 'unknown');

  const commitPending = mapHandoverResultToState(base, {
    ok: false, status: 503, blocked: false, code: 'ERR_HANDOVER_COMMIT_PENDING', message: 'source fenced pending replay',
  });
  assert.equal(commitPending.phase, 'commit_pending');

  const unknown = mapHandoverResultToState(base, {
    ok: false, status: 0, blocked: false, networkError: true, message: 'Failed to fetch',
  });
  assert.equal(unknown.phase, 'unknown');

  const migrationFrame = {
    handoverId: 'ho_ws_9',
    targetMachineId: 'mac-node',
    newHubUrl: 'https://mac-node.orbit.example.ts.net',
  };
  const convergedFromUnknown = applyHubMigrationToHandover(unknown, migrationFrame);
  assert.equal(convergedFromUnknown?.phase, 'completed');
  assert.equal(convergedFromUnknown?.newHubUrl, 'https://mac-node.orbit.example.ts.net');
  assert.equal(convergedFromUnknown?.handoverId, 'ho_ws_9');
  assert.equal(applyHubMigrationToHandover(commitPending, migrationFrame)?.phase, 'completed');
  assert.equal(applyHubMigrationToHandover(unknown, { ...migrationFrame, targetMachineId: 'other-node' }), unknown);

  const completed = mapHandoverResultToState(base, {
    ok: true, status: 200, blocked: false,
    response: { ready: true, targetMachineId: 'mac-node', handoverId: 'ho_123', newHubUrl: 'https://mac-node.orbit.example.ts.net' },
  });
  assert.equal(completed.phase, 'completed');
  assert.equal(completed.newHubUrl, 'https://mac-node.orbit.example.ts.net');
  assert.equal(completed.handoverId, 'ho_123');
  assert.equal(reconcileHandoverState(completed, unknown), completed);
  assert.equal(reconcileHandoverState(completed, commitPending), completed);
  assert.equal(reconcileHandoverState(completed, rolledBack), completed);
});
