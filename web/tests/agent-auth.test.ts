import assert from 'node:assert/strict';
import test from 'node:test';
import type { AgentAuthSessionView } from '../src/generated/protocol.ts';
import {
  agentAuthSessionKey,
  isAgentAuthTerminal,
  isSafeAuthAuthorizationUrl,
  mergeAgentAuthSession,
  shouldAutoStartAuthAfterInstall,
} from '../src/lib/v41.ts';

test('agent_auth isolates per (machineId, adapter, sessionId), enforces monotonic version, and validates URLs', () => {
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
