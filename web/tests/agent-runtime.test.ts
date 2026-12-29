// @vitest-environment happy-dom
import assert from 'node:assert/strict';
import { beforeEach, expect, test } from 'vitest';
import type { AgentAuthSessionView, AgentProbe, MachineView } from '../src/generated/protocol';
import { agentDisplayName, loginCommandFor } from '../src/components/AgentAuthCard';
import {
  ADAPTER_LABELS,
  classifyPermissionMode,
  defaultModeFor,
  effortLabel,
  isSingleTrackAdapter,
  probeEfforts,
  validateAgentEnvKey,
} from '../src/lib/agentCaps';
import {
  loadComposerPrefs,
  pickRememberedAdapter,
  pickRememberedRuntime,
  updateComposerPrefs,
} from '../src/lib/composerPrefs';
import { resolveAgentQuota } from '../src/lib/quota';
import {
  agentAuthSessionKey,
  isAgentAuthTerminal,
  isSafeAuthAuthorizationUrl,
  mergeAgentAuthSession,
  shouldAutoStartAuthAfterInstall,
} from '../src/lib/v41';

beforeEach(() => {
  localStorage.clear();
});

test('agent_auth isolates per (machineId, adapter, sessionId), enforces monotonic version, and validates URLs', () => {
  assert.equal(agentAuthSessionKey('mac-node', 'claude', 'auth_1'), 'mac-node::claude::auth_1');

  assert.equal(isSafeAuthAuthorizationUrl('https://console.anthropic.com/oauth/authorize?code=1'), true);
  assert.equal(isSafeAuthAuthorizationUrl('http://127.0.0.1:43123/callback'), true);
  assert.equal(isSafeAuthAuthorizationUrl('http://localhost:8765/auth'), true);
  assert.equal(isSafeAuthAuthorizationUrl('http://[::1]:8765/auth'), true);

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
  const staleV1: AgentAuthSessionView = { ...s1, status: 'starting', version: 1, updatedAt: 2500 };
  const otherClientSess: AgentAuthSessionView = { ...s1, sessionId: 'auth_other_client', status: 'error', version: 99, updatedAt: 3000 };

  assert.equal(mergeAgentAuthSession(null, s1), s1);
  assert.equal(mergeAgentAuthSession(s1, s2), s2);
  assert.equal(mergeAgentAuthSession(s2, staleV1), s2);
  assert.equal(mergeAgentAuthSession(s2, { ...s2 }), s2);
  assert.equal(mergeAgentAuthSession(s2, otherClientSess), s2);

  const baseGuard = {
    mounted: true,
    installOpSeq: 1,
    currentOpSeq: 1,
    installMachineId: 'mac-node',
    currentMachineId: 'mac-node',
    installAdapter: 'claude' as const,
    currentAdapter: 'claude' as const,
    probeState: 'needs_login' as const,
  };
  assert.equal(shouldAutoStartAuthAfterInstall(baseGuard), true);
  assert.equal(shouldAutoStartAuthAfterInstall({ ...baseGuard, mounted: false }), false);
  assert.equal(shouldAutoStartAuthAfterInstall({ ...baseGuard, currentOpSeq: 2 }), false);
  assert.equal(shouldAutoStartAuthAfterInstall({ ...baseGuard, currentMachineId: 'other-node' }), false);

  for (const s of ['starting', 'auth_methods', 'authorization', 'input_required'] as const) {
    assert.equal(isAgentAuthTerminal(s), false);
  }
  for (const s of ['authenticated', 'cancelled', 'error'] as const) {
    assert.equal(isAgentAuthTerminal(s), true);
  }
});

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

  const tighterSonnet = resolveAgentQuota({
    machines: [makeMachine(60, 12)],
    machineId: 'hub-node',
    adapter: 'claude',
    model: 'claude-sonnet-4-5',
  });
  assert.equal(tighterSonnet.primaryRemainingPercent, 12);
  assert.equal(tighterSonnet.win7d?.remainingPercent, 12);
  assert.equal(tighterSonnet.win7d?.resetsAt, resetSonnet7d);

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

test('Codex advertises Persistent without changing its wire ID or adding it to other probes', () => {
  const efforts = probeEfforts({ efforts: ['medium', 'high', 'persistent'] } as AgentProbe);
  expect(efforts.map(effortLabel)).toEqual(['Medium', 'High', 'Persistent']);
  expect(effortLabel('persistent')).toBe('Persistent');
  expect(efforts.at(-1)).toBe('persistent');
  expect(probeEfforts({ efforts: ['medium'] } as AgentProbe)).toEqual(['medium']);
});

test('composerPrefs persists lastAdapter and per-adapter model/effort/mode across reloads', () => {
  let prefs = loadComposerPrefs();
  expect(prefs).toEqual({ byAdapter: {} });

  prefs = updateComposerPrefs(prefs, 'codex', { model: 'gpt-6.3-astra', effort: 'high', mode: 'full' });
  prefs = updateComposerPrefs(prefs, 'agy', { model: 'gemini-4-neon', effort: 'xhigh', mode: 'yolo' });

  const reloaded = loadComposerPrefs();
  expect(reloaded.lastAdapter).toBe('agy');
  expect(reloaded.byAdapter.codex).toEqual({ model: 'gpt-6.3-astra', effort: 'high', mode: 'full' });
  expect(reloaded.byAdapter.agy).toEqual({ model: 'gemini-4-neon', effort: 'xhigh', mode: 'yolo' });

  expect(pickRememberedAdapter(reloaded, ['codex', 'agy'], '', 'codex')).toBe('agy');
  expect(pickRememberedAdapter(reloaded, ['codex', 'agy'], 'codex', 'agy')).toBe('codex');
  expect(pickRememberedAdapter(reloaded, ['codex', 'claude'], '', 'claude')).toBe('claude');

  const codexProbe: AgentProbe = {
    adapter: 'codex',
    state: 'ready',
    enabled: true,
    models: ['gpt-6.3-astra', 'gpt-6.0-mini'],
    defaultModel: 'gpt-6.0-mini',
    efforts: ['low', 'high'],
    modes: [{ id: 'auto', name: 'Auto' }, { id: 'full', name: 'Full' }],
    defaultMode: 'auto',
  };
  expect(pickRememberedRuntime(reloaded, 'codex', codexProbe)).toEqual({
    model: 'gpt-6.3-astra',
    effort: 'high',
    mode: 'full',
  });

  const narrowProbe: AgentProbe = { ...codexProbe, models: ['gpt-6.0-mini'], efforts: ['low'] };
  expect(pickRememberedRuntime(reloaded, 'codex', narrowProbe)).toEqual({
    model: '',
    effort: '',
    mode: 'full',
  });
});

test('opencode and pi labels, login commands, permission mode classification, and env key validation work cleanly', () => {
  expect(ADAPTER_LABELS.opencode).toBe('OpenCode');
  expect(ADAPTER_LABELS.pi).toBe('Pi');
  expect(agentDisplayName('opencode')).toBe('OpenCode');
  expect(agentDisplayName('pi')).toBe('Pi');
  expect(loginCommandFor('opencode')).toBe('opencode auth login');
  expect(loginCommandFor('pi')).toBe('pi-acp --terminal-login');
  expect(isSingleTrackAdapter('agy')).toBe(true);
  expect(isSingleTrackAdapter('opencode')).toBe(true);
  expect(isSingleTrackAdapter('claude')).toBe(false);
  expect(isSingleTrackAdapter('codex')).toBe(false);
  expect(isSingleTrackAdapter('pi')).toBe(false);

  expect(classifyPermissionMode('policy')).toBe('ask');
  expect(classifyPermissionMode('readonly')).toBe('plan');
  expect(classifyPermissionMode('build')).toBe('auto');
  expect(classifyPermissionMode('yolo')).toBe('yolo');

  const opencodeProbe: AgentProbe = {
    adapter: 'opencode',
    state: 'ready',
    enabled: true,
    modes: [{ id: 'plan', name: 'Plan' }, { id: 'build', name: 'Build' }],
  };
  const piProbe: AgentProbe = {
    adapter: 'pi',
    state: 'ready',
    enabled: true,
    modes: [{ id: 'readonly', name: 'Read-only' }, { id: 'policy', name: 'Policy' }, { id: 'yolo', name: 'YOLO' }],
  };
  expect(defaultModeFor(opencodeProbe, 'opencode', true)).toBe('build');
  expect(defaultModeFor(opencodeProbe, 'opencode', false)).toBe('');
  expect(defaultModeFor(piProbe, 'pi', true)).toBe('policy');
  expect(defaultModeFor(piProbe, 'pi', false)).toBe('');

  for (const okKey of ['OLLAMA_HOST', 'ANTHROPIC_BASE_URL', '_CUSTOM_KEY_1', 'a']) {
    expect(validateAgentEnvKey(okKey)).toBeNull();
  }
  for (const badKey of [
    '',
    '123_BAD',
    'FOO-BAR',
    'A'.repeat(129),
    'PATH',
    'path',
    'ORBIT_TOKEN',
    'orbit_mcp_profile',
    'LD_PRELOAD',
    'LD_LIBRARY_PATH',
    'DYLD_INSERT_LIBRARIES',
    'dyld_library_path',
    'NODE_OPTIONS',
    'BASH_ENV',
    'ENV',
    'ZDOTDIR',
  ]) {
    expect(validateAgentEnvKey(badKey)).not.toBeNull();
  }
});
