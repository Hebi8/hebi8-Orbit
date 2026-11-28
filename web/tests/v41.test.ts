import assert from 'node:assert/strict';
import test from 'node:test';
import type { AgentAuthSessionView, InboxItemView, MachineView, TaskSummary } from '../src/generated/protocol.ts';
import { PA_PROJECT_ID, hasUrgentSession } from '../src/lib/format.ts';
import {
  agentAuthSessionKey,
  applyHubMigrationToHandover,
  buildDesktopHelperEndpoint,
  filterNonHebi8Inbox,
  filterNonHebi8Tasks,
  isAgentAuthTerminal,
  isHebi8Project,
  isSafeAuthAuthorizationUrl,
  isSafeMigrationOrigin,
  mapHandoverResultToState,
  mergeAgentAuthSession,
  parseDesktopHelperPort,
  parseLocalCoreHelperResponse,
  pickNewerTaskSnapshot,
  reconcileHandoverState,
  resolveActualHubMachine,
  resolveHebi8NavMark,
  resolveMachineLatency,
  shouldAutoStartAuthAfterInstall,
} from '../src/lib/v41.ts';

function makeTask(overrides: Partial<TaskSummary> & { taskId: string }): TaskSummary {
  return {
    projectId: 'proj-1',
    title: overrides.taskId,
    goal: 'goal',
    requiredCapability: 'primary-dev',
    preferredAdapter: 'agy',
    state: 'done',
    openAnnotationCount: 0,
    deliveryCount: 0,
    queuedInputCount: 0,
    workerCount: 0,
    version: 1,
    readyVersion: 1,
    createdBy: 'human',
    createdAt: 1000,
    updatedAt: 1000,
    ...overrides,
  };
}

function makeInbox(overrides: Partial<InboxItemView> & { inboxId: string; taskId?: string }): InboxItemView {
  return {
    projectId: 'proj-1',
    readyVersion: 1,
    category: 'delivery_review',
    refId: 'dlv_1',
    title: 'Review ready',
    summary: '',
    priority: 1,
    state: 'open',
    createdAt: 1500,
    updatedAt: 1500,
    ...overrides,
  };
}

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

test('#8: Home filtering excludes Hebi8 (_pa) tasks/inbox, Hebi8 nav mark merges snapshots by version, and tracks unread blue dot cleanly', () => {
  const paTask = makeTask({
    taskId: 'tsk_pa_main',
    projectId: PA_PROJECT_ID,
    state: 'in_review',
    version: 5,
    readyVersion: 5,
    updatedAt: 5000,
  });
  const projTask = makeTask({
    taskId: 'tsk_proj_1',
    projectId: 'proj-1',
    state: 'in_review',
    readyVersion: 2,
  });
  const paInbox = makeInbox({
    inboxId: 'inb_pa',
    projectId: PA_PROJECT_ID,
    taskId: 'tsk_pa_main',
    category: 'approval_pending',
    readyVersion: 5,
  });
  const projInbox = makeInbox({
    inboxId: 'inb_proj',
    projectId: 'proj-1',
    taskId: 'tsk_proj_1',
    category: 'delivery_review',
    readyVersion: 2,
  });

  assert.equal(isHebi8Project(PA_PROJECT_ID), true);
  assert.equal(isHebi8Project('proj-1'), false);

  assert.deepEqual(
    filterNonHebi8Tasks([paTask, projTask]).map((t) => t.taskId),
    ['tsk_proj_1'],
  );
  assert.deepEqual(
    filterNonHebi8Inbox([paInbox, projInbox]).map((i) => i.inboxId),
    ['inb_proj'],
  );

  // Mobile Home tab urgent indicator ignores _pa approval_pending items
  assert.equal(hasUrgentSession([paInbox], [paTask]), false);
  assert.equal(
    hasUrgentSession([paInbox], [paTask, makeTask({ taskId: 'tsk_fail', projectId: 'proj-1', state: 'failed' })]),
    true,
  );

  // Version-aware merge: stale hebi8-main cache (running, v3) MUST NOT overwrite newer bootstrap (in_review, v5)
  const staleRunningPA = makeTask({
    taskId: 'tsk_pa_main',
    projectId: PA_PROJECT_ID,
    state: 'running',
    version: 3,
    readyVersion: 4,
    updatedAt: 3000,
  });
  assert.equal(pickNewerTaskSnapshot(paTask, staleRunningPA), paTask);
  assert.equal(pickNewerTaskSnapshot(staleRunningPA, paTask), paTask);

  const boot = { activeTasks: [paTask, projTask], openInboxItems: [projInbox] };
  assert.equal(
    resolveHebi8NavMark(boot, { tsk_pa_main: 4 }, { hebi8MainTask: staleRunningPA, isViewingHebi8: false }),
    'ready',
  );

  // Newer hebi8MainTask (v6, in_review) wins over stale bootstrap (v4, running)
  const newerPA = { ...paTask, version: 6, readyVersion: 6, updatedAt: 6000 };
  assert.equal(
    resolveHebi8NavMark(
      { activeTasks: [staleRunningPA, projTask], openInboxItems: [projInbox] },
      { tsk_pa_main: 5 },
      { hebi8MainTask: newerPA, isViewingHebi8: false },
    ),
    'ready',
  );

  // Viewing Hebi8 immediately suppresses unread ready blue dot
  assert.equal(resolveHebi8NavMark(boot, {}, { isViewingHebi8: true }), null);

  // Persisted seenTasks at readyVersion 5 clears ready dot even when away from Hebi8
  assert.equal(resolveHebi8NavMark(boot, { tsk_pa_main: 5 }, { isViewingHebi8: false }), null);

  // New readyVersion 6 re-lights unread blue dot
  const bootUpdated = {
    activeTasks: [{ ...paTask, version: 6, readyVersion: 6 }, projTask],
    openInboxItems: [projInbox],
  };
  assert.equal(resolveHebi8NavMark(bootUpdated, { tsk_pa_main: 5 }, { isViewingHebi8: false }), 'ready');

  // Priority: failed > needs-you > running > ready
  assert.equal(
    resolveHebi8NavMark(
      { activeTasks: [{ ...paTask, state: 'running' }], openInboxItems: [] },
      { tsk_pa_main: 99 },
      { isViewingHebi8: false },
    ),
    'running',
  );
  assert.equal(
    resolveHebi8NavMark(
      { activeTasks: [paTask], openInboxItems: [paInbox] },
      { tsk_pa_main: 99 },
      { isViewingHebi8: true },
    ),
    'needs-you',
  );
  assert.equal(
    resolveHebi8NavMark(
      { activeTasks: [{ ...paTask, state: 'failed' }], openInboxItems: [paInbox] },
      { tsk_pa_main: 99 },
      { isViewingHebi8: false },
    ),
    'failed',
  );
});

test('#10: agent_auth isolates per (machineId, adapter, sessionId), enforces monotonic version, and validates URLs', () => {
  assert.equal(agentAuthSessionKey('mac-node', 'claude', 'auth_1'), 'mac-node::claude::auth_1');

  // Safe authorization URLs: https:// and controlled loopback http:// only
  assert.equal(isSafeAuthAuthorizationUrl('https://console.anthropic.com/oauth/authorize?code=1'), true);
  assert.equal(isSafeAuthAuthorizationUrl('http://127.0.0.1:43123/callback'), true);
  assert.equal(isSafeAuthAuthorizationUrl('http://localhost:8765/auth'), true);
  assert.equal(isSafeAuthAuthorizationUrl('http://[::1]:8765/auth'), true);

  // Unsafe URLs must be rejected
  assert.equal(isSafeAuthAuthorizationUrl('http://example.com/oauth'), false);
  assert.equal(isSafeAuthAuthorizationUrl('javascript:alert(1)'), false);
  assert.equal(isSafeAuthAuthorizationUrl('data:text/html,<script>alert(1)</script>'), false);
  assert.equal(isSafeAuthAuthorizationUrl('https://user:pass@example.com/oauth'), false);
  assert.equal(isSafeAuthAuthorizationUrl(''), false);

  const s1: AgentAuthSessionView = {
    sessionId: 'auth_1',
    machineId: 'mac-node',
    adapter: 'codex',
    status: 'auth_methods',
    version: 1,
    updatedAt: 1000,
  };
  const s2: AgentAuthSessionView = {
    ...s1,
    status: 'authorization',
    version: 2,
    authorizationUrl: 'https://auth.openai.com/device',
    userCode: 'ABCD-1234',
    updatedAt: 2000,
  };
  const staleV1: AgentAuthSessionView = {
    ...s1,
    status: 'starting',
    version: 1,
    updatedAt: 2500,
  };
  const otherClientSess: AgentAuthSessionView = {
    ...s1,
    sessionId: 'auth_other_client',
    status: 'error',
    version: 99,
    updatedAt: 3000,
  };

  assert.equal(mergeAgentAuthSession(null, s1), s1);
  assert.equal(mergeAgentAuthSession(s1, s2), s2);
  // Out-of-order / duplicate versions for the same sessionId are ignored
  assert.equal(mergeAgentAuthSession(s2, staleV1), s2);
  assert.equal(mergeAgentAuthSession(s2, { ...s2 }), s2);
  // Different sessionId (e.g. another client broadcast) MUST NOT overwrite this session slot
  assert.equal(mergeAgentAuthSession(s2, otherClientSess), s2);

  // Post-install auto-auth guard: strictly requires mounted + matching opSeq + matching machine/adapter + needs_login
  assert.equal(
    shouldAutoStartAuthAfterInstall({
      mounted: true,
      installOpSeq: 1,
      currentOpSeq: 1,
      installMachineId: 'mac-node',
      currentMachineId: 'mac-node',
      installAdapter: 'claude',
      currentAdapter: 'claude',
      probeState: 'needs_login',
    }),
    true,
  );
  assert.equal(
    shouldAutoStartAuthAfterInstall({
      mounted: false,
      installOpSeq: 1,
      currentOpSeq: 1,
      installMachineId: 'mac-node',
      currentMachineId: 'mac-node',
      installAdapter: 'claude',
      currentAdapter: 'claude',
      probeState: 'needs_login',
    }),
    false,
  );
  assert.equal(
    shouldAutoStartAuthAfterInstall({
      mounted: true,
      installOpSeq: 1,
      currentOpSeq: 2,
      installMachineId: 'mac-node',
      currentMachineId: 'mac-node',
      installAdapter: 'claude',
      currentAdapter: 'claude',
      probeState: 'needs_login',
    }),
    false,
  );
  assert.equal(
    shouldAutoStartAuthAfterInstall({
      mounted: true,
      installOpSeq: 1,
      currentOpSeq: 1,
      installMachineId: 'mac-node',
      currentMachineId: 'other-node',
      installAdapter: 'claude',
      currentAdapter: 'claude',
      probeState: 'needs_login',
    }),
    false,
  );

  assert.equal(isAgentAuthTerminal('starting'), false);
  assert.equal(isAgentAuthTerminal('auth_methods'), false);
  assert.equal(isAgentAuthTerminal('authorization'), false);
  assert.equal(isAgentAuthTerminal('input_required'), false);
  assert.equal(isAgentAuthTerminal('authenticated'), true);
  assert.equal(isAgentAuthTerminal('cancelled'), true);
  assert.equal(isAgentAuthTerminal('error'), true);
});

test('#3a: machine latency grading maps <60ms green, >=60ms amber, missing online fallback, and offline cleanly', () => {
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

test('#3b: hub handover distinguishes all error kinds, keeps dryRun in confirm, protects WS completed, and resolves actual Hub', () => {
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

test('#6+#7: desktop helper strict port validation, endpoint builder, and local core response parser', () => {
  assert.equal(parseDesktopHelperPort('49123'), 49123);
  assert.equal(parseDesktopHelperPort('1'), 1);
  assert.equal(parseDesktopHelperPort('65535'), 65535);
  // Reject trailing garbage, signs, whitespace, zero, and >65535
  assert.equal(parseDesktopHelperPort('4310abc'), null);
  assert.equal(parseDesktopHelperPort('+4310'), null);
  assert.equal(parseDesktopHelperPort(' 4310'), null);
  assert.equal(parseDesktopHelperPort('0'), null);
  assert.equal(parseDesktopHelperPort('65536'), null);
  assert.equal(parseDesktopHelperPort(''), null);
  assert.equal(parseDesktopHelperPort(null), null);

  assert.equal(buildDesktopHelperEndpoint(49123, '/api/local-core'), 'http://127.0.0.1:49123/api/local-core');
  assert.equal(buildDesktopHelperEndpoint(49123, '/api/local-core/stop'), 'http://127.0.0.1:49123/api/local-core/stop');
  assert.equal(buildDesktopHelperEndpoint(49123, '/api/install-cli'), 'http://127.0.0.1:49123/api/install-cli');
  assert.equal(buildDesktopHelperEndpoint(0, '/api/local-core'), null);
  assert.equal(buildDesktopHelperEndpoint(70000, '/api/local-core'), null);

  const parsed = parseLocalCoreHelperResponse({
    running: true,
    hubRunning: true,
    runnerRunning: false,
    cliInstalled: true,
    cliPath: '/home/orbit/.local/bin/h8o',
    cliVersion: '0.3.1',
  });
  assert.deepEqual(parsed, {
    running: true,
    hubRunning: true,
    runnerRunning: false,
    cliInstalled: true,
    cliPath: '/home/orbit/.local/bin/h8o',
    cliVersion: '0.3.1',
  });
});
