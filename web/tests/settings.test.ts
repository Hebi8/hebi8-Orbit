import assert from 'node:assert/strict';
import test from 'node:test';
import {
  SETTINGS_SECTIONS,
  resolveExpandedMachineOnInit,
  resolveInitialSettingsSection,
  resolveMachineDeepLinkTransition,
} from '../src/pages/settings/settingsHelpers.ts';

const machines = [
  { machineId: 'aux-node', status: 'offline' as const },
  { machineId: 'hub-node', status: 'online' as const },
  { machineId: 'mac-node', status: 'online' as const },
];

test('settings sections keep the navigation order', () => {
  assert.deepEqual(
    SETTINGS_SECTIONS.map((s) => s.id),
    ['general', 'network', 'machines', 'session', 'updates'],
  );
});

test('initial settings expand the linked machine or the first available machine', () => {
  assert.equal(resolveInitialSettingsSection(undefined, machines), 'general');
  assert.equal(resolveInitialSettingsSection('   ', machines), 'general');
  assert.equal(resolveInitialSettingsSection('mac-node', machines), 'machines');
  // Deleted / missing target machine must NOT force initial section to `machines`.
  assert.equal(resolveInitialSettingsSection('deleted-node', machines), 'general');

  assert.equal(resolveExpandedMachineOnInit(machines, 'mac-node'), 'mac-node');
  assert.equal(resolveExpandedMachineOnInit(machines, 'missing'), 'hub-node');
  assert.equal(resolveExpandedMachineOnInit(machines, undefined), 'hub-node');
  assert.equal(resolveExpandedMachineOnInit([{ machineId: 'only', status: 'offline' }], undefined), 'only');
  assert.equal(resolveExpandedMachineOnInit([], undefined), '');
});

test('machine deep links are consumed once and clear a deleted machine from the URL', () => {
  const first = resolveMachineDeepLinkTransition({
    initialMachineId: 'mac-node',
    consumedInitialId: null,
    machines,
  });
  assert.deepEqual(first, {
    shouldActivateMachinesSection: true,
    nextExpandedMachine: 'mac-node',
    nextConsumedId: 'mac-node',
    shouldClearUrlParam: false,
  });

  const alreadyConsumed = resolveMachineDeepLinkTransition({
    initialMachineId: 'mac-node',
    consumedInitialId: 'mac-node',
    machines,
  });
  assert.deepEqual(alreadyConsumed, {
    shouldActivateMachinesSection: false,
    nextExpandedMachine: null,
    nextConsumedId: 'mac-node',
    shouldClearUrlParam: false,
  });

  // Deleted / non-existent machine never activates `machines`, marks consumed, and clears `?machine=`.
  const missing = resolveMachineDeepLinkTransition({
    initialMachineId: 'deleted-node',
    consumedInitialId: null,
    machines,
  });
  assert.deepEqual(missing, {
    shouldActivateMachinesSection: false,
    nextExpandedMachine: null,
    nextConsumedId: 'deleted-node',
    shouldClearUrlParam: true,
  });

  // Subsequent machine list refresh with same deleted ID stays a no-op (never bounces user back).
  const missingRefresh = resolveMachineDeepLinkTransition({
    initialMachineId: 'deleted-node',
    consumedInitialId: missing.nextConsumedId,
    machines: [...machines, { machineId: 'new-node', status: 'online' as const }],
  });
  assert.deepEqual(missingRefresh, {
    shouldActivateMachinesSection: false,
    nextExpandedMachine: null,
    nextConsumedId: 'deleted-node',
    shouldClearUrlParam: false,
  });

  // Clearing URL param resets consumed state so clicking the same machine again from popover re-triggers.
  const cleared = resolveMachineDeepLinkTransition({
    initialMachineId: undefined,
    consumedInitialId: 'mac-node',
    machines,
  });
  assert.deepEqual(cleared, {
    shouldActivateMachinesSection: false,
    nextExpandedMachine: null,
    nextConsumedId: null,
    shouldClearUrlParam: false,
  });

  const reclickedSameMachine = resolveMachineDeepLinkTransition({
    initialMachineId: 'mac-node',
    consumedInitialId: cleared.nextConsumedId,
    machines,
  });
  assert.deepEqual(reclickedSameMachine, {
    shouldActivateMachinesSection: true,
    nextExpandedMachine: 'mac-node',
    nextConsumedId: 'mac-node',
    shouldClearUrlParam: false,
  });
});
