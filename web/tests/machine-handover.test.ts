import assert from 'node:assert/strict';
import test from 'node:test';
import type { MachineView } from '../src/generated/protocol.ts';
import {
  applyHubMigrationToHandover,
  isSafeMigrationOrigin,
  mapHandoverResultToState,
  reconcileHandoverState,
  resolveActualHubMachine,
  resolveMachineLatency,
} from '../src/lib/v41.ts';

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

test('machine latency grading maps <60ms green, >=60ms amber, missing online fallback, and offline cleanly', () => {
  const fast = resolveMachineLatency(makeMachine({ status: 'online', latencyMs: 12 }));
  assert.deepEqual(fast, { tone: 'good', label: '12ms', latencyMs: 12, hasLatency: true });

  const boundary = resolveMachineLatency(makeMachine({ status: 'online', latencyMs: 60 }));
  assert.deepEqual(boundary, { tone: 'mid', label: '60ms', latencyMs: 60, hasLatency: true });

  const slow = resolveMachineLatency(makeMachine({ status: 'online', latencyMs: 148 }));
  assert.deepEqual(slow, { tone: 'mid', label: '148ms', latencyMs: 148, hasLatency: true });

  const degradedFast = resolveMachineLatency(makeMachine({ status: 'degraded', latencyMs: 25 }));
  assert.equal(degradedFast.tone, 'mid');
  assert.equal(degradedFast.label, '25ms');

  const unmeasured = resolveMachineLatency(makeMachine({ status: 'online', latencyMs: undefined }));
  assert.deepEqual(unmeasured, { tone: 'good', label: '在线', latencyMs: null, hasLatency: false });

  const offline = resolveMachineLatency(makeMachine({ status: 'offline', latencyMs: 9 }), {
    offlineRelative: false,
  });
  assert.deepEqual(offline, { tone: 'off', label: '离线', latencyMs: null, hasLatency: false });
});

test('hub handover distinguishes all error kinds, keeps dryRun in confirm, protects WS completed, and resolves actual Hub', () => {
  assert.equal(isSafeMigrationOrigin('https://orbit.example.ts.net'), true);
  assert.equal(isSafeMigrationOrigin('http://127.0.0.1:4310'), true);
  assert.equal(isSafeMigrationOrigin('http://localhost:4310/'), true);
  assert.equal(isSafeMigrationOrigin('http://remote.example.com'), false);
  assert.equal(isSafeMigrationOrigin('https://orbit.example.ts.net/path?x=1'), false);
  assert.equal(isSafeMigrationOrigin('javascript:alert(1)'), false);

  // Actual Hub resolution uses transportMode === 'local_ws' regardless of dutyPriority order;
  // when no local_ws machine exists, returns undefined (never impersonates another node as Hub).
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

  // Preflight dryRun passing returns to confirm (NOT completed / NOT auto-committing)
  const dryRunOk = mapHandoverResultToState(
    base,
    {
      ok: true,
      status: 200,
      blocked: false,
      response: {
        ready: true,
        targetMachineId: 'mac-node',
        newHubUrl: 'https://mac-node.orbit.example.ts.net',
      },
    },
    { dryRun: true },
  );
  assert.equal(dryRunOk.phase, 'confirm');
  assert.equal(dryRunOk.preflightPassed, true);

  // Active tasks blocker -> blocked
  const blocked = mapHandoverResultToState(base, {
    ok: false,
    status: 409,
    blocked: true,
    response: {
      ready: false,
      targetMachineId: 'mac-node',
      reason: 'active work',
      blockers: [{ taskId: 'tsk_1', title: 'Active task', state: 'running' }],
    },
  });
  assert.equal(blocked.phase, 'blocked');
  assert.equal(blocked.blockers?.length, 1);

  // 409 ERR_HANDOVER_BUSY -> busy (not rolled_back)
  const busy = mapHandoverResultToState(base, {
    ok: false,
    status: 409,
    blocked: false,
    code: 'ERR_HANDOVER_BUSY',
    message: 'handover in progress',
  });
  assert.equal(busy.phase, 'busy');

  // 400 / 409 validation error -> rejected (never entered handover)
  const rejected = mapHandoverResultToState(base, {
    ok: false,
    status: 409,
    blocked: false,
    code: 'ERR_HANDOVER_TARGET',
    message: 'target Runner is offline',
  });
  assert.equal(rejected.phase, 'rejected');

  // Explicit server rollback -> rolled_back
  const rolledBack = mapHandoverResultToState(base, {
    ok: false,
    status: 502,
    blocked: false,
    code: 'ERR_HANDOVER_FAILED',
    message: 'target activate timeout',
  });
  assert.equal(rolledBack.phase, 'rolled_back');
  assert.match(rolledBack.errorDetail ?? '', /ERR_HANDOVER_FAILED: target activate timeout/);

  // Preflight 500 ERR_HANDOVER_PREFLIGHT (dryRun: true) -> rejected (never rolled_back!)
  const preflightErr = mapHandoverResultToState(
    base,
    {
      ok: false,
      status: 500,
      blocked: false,
      code: 'ERR_HANDOVER_PREFLIGHT',
      message: 'sqlite busy during preflight',
    },
    { dryRun: true },
  );
  assert.equal(preflightErr.phase, 'rejected');

  // Plain 503 without ERR_HANDOVER_COMMIT_PENDING / ERR_HANDOVER_FENCED -> unknown (not commit_pending)
  const plain503 = mapHandoverResultToState(base, {
    ok: false,
    status: 503,
    blocked: false,
    message: 'service temporarily unavailable',
  });
  assert.equal(plain503.phase, 'unknown');

  // 503 ERR_HANDOVER_COMMIT_PENDING -> commit_pending (MUST NOT claim safe rollback)
  const commitPending = mapHandoverResultToState(base, {
    ok: false,
    status: 503,
    blocked: false,
    code: 'ERR_HANDOVER_COMMIT_PENDING',
    message: 'source fenced pending replay',
  });
  assert.equal(commitPending.phase, 'commit_pending');

  // Network disconnect / timeout -> unknown (MUST NOT claim safe rollback)
  const unknown = mapHandoverResultToState(base, {
    ok: false,
    status: 0,
    blocked: false,
    networkError: true,
    message: 'Failed to fetch',
  });
  assert.equal(unknown.phase, 'unknown');

  // Late WS hub.migrated converges transferring, unknown, AND commit_pending -> completed
  const migrationFrame = {
    handoverId: 'ho_ws_9',
    targetMachineId: 'mac-node',
    newHubUrl: 'https://mac-node.orbit.example.ts.net',
  };
  const convergedFromUnknown = applyHubMigrationToHandover(unknown, migrationFrame);
  assert.equal(convergedFromUnknown?.phase, 'completed');
  assert.equal(convergedFromUnknown?.newHubUrl, 'https://mac-node.orbit.example.ts.net');
  assert.equal(convergedFromUnknown?.handoverId, 'ho_ws_9');

  const convergedFromPending = applyHubMigrationToHandover(commitPending, migrationFrame);
  assert.equal(convergedFromPending?.phase, 'completed');

  // Mismatched targetMachineId migration frame does NOT converge this handover panel
  assert.equal(
    applyHubMigrationToHandover(unknown, { ...migrationFrame, targetMachineId: 'other-node' }),
    unknown,
  );

  // Completed handover
  const completed = mapHandoverResultToState(base, {
    ok: true,
    status: 200,
    blocked: false,
    response: {
      ready: true,
      targetMachineId: 'mac-node',
      handoverId: 'ho_123',
      newHubUrl: 'https://mac-node.orbit.example.ts.net',
    },
  });
  assert.equal(completed.phase, 'completed');
  assert.equal(completed.newHubUrl, 'https://mac-node.orbit.example.ts.net');
  assert.equal(completed.handoverId, 'ho_123');

  // Late HTTP failure (e.g. network drop or 503) MUST NOT overwrite WS-confirmed `completed`
  assert.equal(reconcileHandoverState(completed, unknown), completed);
  assert.equal(reconcileHandoverState(completed, commitPending), completed);
  assert.equal(reconcileHandoverState(completed, rolledBack), completed);
});
